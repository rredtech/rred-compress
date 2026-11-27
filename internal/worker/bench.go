package worker

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"text/tabwriter"
	"time"

	"rred-compress/internal/config"
	"rred-compress/internal/encode"
	"rred-compress/internal/store"
)

type benchGroup struct {
	name  string
	mimes []string
}

// Originals are the old full-size downloads; previews are rred's newer 1080 px WebP copies.
var benchGroups = []benchGroup{
	{"originals", []string{"image/jpeg", "image/png"}},
	{"previews", []string{"image/webp"}},
}

type BenchRow struct {
	Group, Format            string
	Quality, Effort, MaxSide int
	Files, Skipped, Failed   int
	OrigBytes, NewBytes      int64 // NewBytes applies the skip rule: skipped files keep their size
	RawNewBytes              int64
	P50, P95                 time.Duration
	MegaPixels               float64 // mean input size
}

// Bench encodes a sample per group and format on one goroutine and writes a table to w. It writes nothing
// to disk or the databases.
func Bench(ctx context.Context, cfg config.Config, r *store.Rred, n int, formats []string, w io.Writer) ([]BenchRow, error) {
	var rows []BenchRow
	for _, g := range benchGroups {
		sample, err := r.Sample(ctx, g.mimes, cfg.MinBytes, n)
		if err != nil {
			return nil, err
		}
		if len(sample) == 0 {
			fmt.Fprintf(w, "%s: no uncompressed files of %v >= %d bytes\n", g.name, g.mimes, cfg.MinBytes)
			continue
		}
		for _, f := range formats {
			o := encode.Options{Format: f, Quality: cfg.Quality, Effort: cfg.Effort, MaxSide: cfg.MaxSide,
				SkipAnimated: cfg.SkipAnimated}
			if f != cfg.Format {
				o.Quality, o.Effort = config.DefaultQuality(f), config.DefaultEffort(f)
			}
			row := BenchRow{Group: g.name, Format: f, Quality: o.Quality, Effort: o.Effort, MaxSide: o.MaxSide}
			var times []time.Duration
			var mp float64
			for _, c := range sample {
				if ctx.Err() != nil {
					return rows, ctx.Err()
				}
				res, err := encode.File(filepath.Join(cfg.MediaDir(), c.Path), o)
				row.Files++
				row.OrigBytes += c.Bytes
				if err != nil {
					row.Failed++
					row.NewBytes += c.Bytes
					row.RawNewBytes += c.Bytes
					continue
				}
				times = append(times, res.Elapsed)
				nb := int64(len(res.Data))
				row.RawNewBytes += nb
				if encode.WorthIt(c.Bytes, nb, cfg.MinSavings) {
					row.NewBytes += nb
				} else {
					row.Skipped++
					row.NewBytes += c.Bytes
				}
				mp += inputMegaPixels(filepath.Join(cfg.MediaDir(), c.Path))
			}
			if len(times) > 0 {
				slices.Sort(times)
				row.P50 = times[len(times)/2]
				row.P95 = times[min(len(times)-1, len(times)*95/100)]
				row.MegaPixels = mp / float64(len(times))
			}
			rows = append(rows, row)
		}
	}
	printBench(w, rows)
	return rows, nil
}

func printBench(w io.Writer, rows []BenchRow) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "group\tformat\tq\teffort\tmax side\tfiles\tavg MP\torig MB\tnew MB\tsaving\traw saving\tskipped\tfailed\tp50 ms\tp95 ms\t")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%.1f\t%.2f\t%.2f\t%.1f%%\t%.1f%%\t%d\t%d\t%d\t%d\t\n",
			r.Group, r.Format, r.Quality, r.Effort, r.MaxSide, r.Files, r.MegaPixels,
			float64(r.OrigBytes)/1e6, float64(r.NewBytes)/1e6, pct(r.OrigBytes, r.NewBytes),
			pct(r.OrigBytes, r.RawNewBytes), r.Skipped, r.Failed, r.P50.Milliseconds(), r.P95.Milliseconds())
	}
	tw.Flush()
	fmt.Fprintln(w, "saving applies COMPRESS_MIN_SAVINGS (skipped files keep their size); raw saving does not. Times are single-core.")
}

func inputMegaPixels(path string) float64 {
	w, h, err := encode.InputSize(path)
	if err != nil {
		return 0
	}
	return float64(w) * float64(h) / 1e6
}

func pct(orig, nw int64) float64 {
	if orig == 0 {
		return 0
	}
	return 100 * (1 - float64(nw)/float64(orig))
}
