// Command rred-compress shrinks images in rred's media cache in place, talking to rred only via /data.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"rred-compress/internal/config"
	"rred-compress/internal/encode"
	"rred-compress/internal/httpx"
	"rred-compress/internal/store"
	"rred-compress/internal/worker"
)

const usage = `usage: rred-compress <command> [flags]

commands:
  run [--once] [--dry-run]       compress continuously (default); --once drains the backlog and exits
  stats                          counts by status, bytes saved, media-compressed size
  bench [-n 20] [-formats list]  encode a sample with current settings and print a size/time table

Settings come from COMPRESS_* environment variables (see README.md).
`

// rred's own busy_timeout is 10 s; matching it keeps the sidecar from giving up before rred would.
const busyTimeout = 10 * time.Second

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "run":
		err = runCmd(args)
	case "stats":
		err = statsCmd(args)
	case "bench":
		err = benchCmd(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		slog.Error(cmd+" failed", "err", err)
		os.Exit(1)
	}
}

func loadConfig() (config.Config, error) {
	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		return cfg, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func runCmd(args []string) error {
	fl := flag.NewFlagSet("run", flag.ExitOnError)
	once := fl.Bool("once", false, "drain the backlog, then exit")
	dry := fl.Bool("dry-run", false, "encode and report savings but change nothing")
	fl.Parse(args)
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	cfg.DryRun = cfg.DryRun || *dry

	if err := encode.Startup(); err != nil {
		return fmt.Errorf("libvips: %w", err)
	}
	defer encode.Shutdown()
	if err := encode.CheckFormat(cfg.Format); err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	rred, err := openRredWhenReady(ctx, cfg.RredDB(), cfg.DryRun)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if err != nil {
		return err
	}
	defer rred.Close()
	state, err := store.OpenState(cfg.StateDB(), cfg.DryRun)
	if err != nil {
		return err
	}
	defer state.Close()

	metrics := httpx.NewMetrics()
	if cfg.HTTPAddr != "" && !*once {
		if err := httpx.Serve(ctx, cfg.HTTPAddr, metrics); err != nil {
			return fmt.Errorf("http %s: %w", cfg.HTTPAddr, err)
		}
	}
	slog.Info("rred-compress starting", "once", *once, "dry_run", cfg.DryRun, "format", cfg.Format,
		"quality", cfg.Quality, "effort", cfg.Effort, "max_side", cfg.MaxSide, "min_savings", cfg.MinSavings,
		"min_bytes", cfg.MinBytes, "workers", cfg.Workers, "data_dir", cfg.DataDir, "http", cfg.HTTPAddr)
	return worker.New(cfg, rred, state, metrics).Run(ctx, *once)
}

// openRredWhenReady waits for rred to create its database, since both containers start together on first run.
func openRredWhenReady(ctx context.Context, path string, readOnly bool) (*store.Rred, error) {
	logged := false
	for {
		r, err := store.OpenRred(path, readOnly, busyTimeout)
		if !errors.Is(err, store.ErrNotReady) {
			return r, err
		}
		if !logged {
			slog.Info("waiting for rred to create its database", "reason", err)
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func statsCmd(args []string) error {
	fl := flag.NewFlagSet("stats", flag.ExitOnError)
	fl.Parse(args)
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx := context.Background()
	rred, err := store.OpenRred(cfg.RredDB(), true, busyTimeout)
	if err != nil {
		return err
	}
	defer rred.Close()
	t, err := rred.Totals(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "rred media rows\t%d\t%.1f MB\n", t.Files, float64(t.Bytes)/1e6)
	fmt.Fprintf(w, "  compressed\t%d\t%.1f MB\n", t.CompressedFiles, float64(t.CompressedBytes)/1e6)
	files, size := dirSize(cfg.CompressedDir())
	fmt.Fprintf(w, "media-compressed on disk\t%d files\t%.1f MB\n", files, float64(size)/1e6)
	if files, size = dirSize(cfg.OriginalsDir()); files > 0 {
		fmt.Fprintf(w, "media-originals on disk\t%d files\t%.1f MB\n", files, float64(size)/1e6)
	}
	state, err := store.OpenStateReadOnly(cfg.StateDB())
	if err != nil {
		return err
	}
	if state == nil {
		fmt.Fprintln(w, "compress.db\tnot created yet")
		return w.Flush()
	}
	defer state.Close()
	sum, pending, err := state.Summary(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "\nstatus\tcount\torig MB\tnew MB\tsaved MB\tavg encode ms")
	for _, s := range sum {
		saved := 0.0
		if s.Status == store.StatusDone {
			saved = float64(s.OrigBytes-s.NewBytes) / 1e6
		}
		fmt.Fprintf(w, "%s\t%d\t%.1f\t%.1f\t%.1f\t%.0f\n", s.Status, s.Count,
			float64(s.OrigBytes)/1e6, float64(s.NewBytes)/1e6, saved, s.AvgEncodeMillis)
	}
	fmt.Fprintf(w, "\noriginals pending deletion\t%d\n", pending)
	return w.Flush()
}

func dirSize(root string) (files int, size int64) {
	filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			files++
			size += info.Size()
		}
		return nil
	})
	return files, size
}

func benchCmd(args []string) error {
	fl := flag.NewFlagSet("bench", flag.ExitOnError)
	n := fl.Int("n", 20, "sample size per group")
	formatsFlag := fl.String("formats", "", "comma-separated formats (default: webp,avif when AVIF is available)")
	fl.Parse(args)
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := encode.Startup(); err != nil {
		return fmt.Errorf("libvips: %w", err)
	}
	defer encode.Shutdown()

	var formats []string
	if *formatsFlag == "" {
		formats = []string{"webp"}
		if err := encode.CheckFormat("avif"); err == nil {
			formats = append(formats, "avif")
		} else {
			fmt.Println("note: AVIF not available in this build, benchmarking WebP only")
		}
	} else {
		for _, f := range strings.Split(*formatsFlag, ",") {
			f = strings.TrimSpace(strings.ToLower(f))
			if err := encode.CheckFormat(f); err != nil {
				return err
			}
			formats = append(formats, f)
		}
	}
	rred, err := store.OpenRred(cfg.RredDB(), true, busyTimeout)
	if err != nil {
		return err
	}
	defer rred.Close()
	ctx, stop := signalContext()
	defer stop()
	_, err = worker.Bench(ctx, cfg, rred, *n, formats, os.Stdout)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
