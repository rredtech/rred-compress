// Package worker runs the compression loop: select candidates, encode in parallel, repoint rows one at a
// time, retire originals and keep the sidecar's files tidy.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rred-compress/internal/config"
	"rred-compress/internal/encode"
	"rred-compress/internal/httpx"
	"rred-compress/internal/store"
)

const (
	BatchSize        = 200
	HousekeepEvery   = time.Hour
	LeftoverMaxAge   = time.Hour
	compressedTmpDir = "tmp"
)

type Processor struct {
	Cfg     config.Config
	Rred    *store.Rred
	State   *store.State
	Metrics *httpx.Metrics
	Encode  func(path string, o encode.Options) (*encode.Result, error)
	Now     func() time.Time

	exclude  map[string]int64 // sha -> unix time it becomes eligible again
	deferred map[string]bool  // busy this round; retried on the next poll
	lastHK   time.Time
}

func New(cfg config.Config, r *store.Rred, s *store.State, m *httpx.Metrics) *Processor {
	return &Processor{Cfg: cfg, Rred: r, State: s, Metrics: m, Encode: encode.File, Now: time.Now}
}

func (p *Processor) options() encode.Options {
	return encode.Options{Format: p.Cfg.Format, Quality: p.Cfg.Quality, Effort: p.Cfg.Effort,
		MaxSide: p.Cfg.MaxSide, SkipAnimated: p.Cfg.SkipAnimated}
}

type BatchStats struct {
	Selected, Done, Skipped, Gone, Failed, Deferred int
	OrigBytes, NewBytes                             int64 // of done items
	Elapsed                                         time.Duration
	Queue                                           int // eligible before this batch
}

func (b BatchStats) Saved() int64 { return b.OrigBytes - b.NewBytes }

// Run processes batches until ctx ends. With once it stops when no candidates are left.
func (p *Processor) Run(ctx context.Context, once bool) error {
	n, err := p.State.ResetSkippedOnChange(ctx, p.Cfg.EncodeFingerprint())
	if err != nil {
		return fmt.Errorf("check encode settings: %w", err)
	}
	if n > 0 {
		slog.Info("encode settings changed; retrying previously skipped images", "count", n)
	}
	if err := p.loadExclusions(ctx); err != nil {
		return err
	}
	if !p.Cfg.DryRun {
		if err := p.Housekeep(ctx); err != nil {
			slog.Error("housekeeping failed", "err", err)
		}
	}
	var total BatchStats
	for {
		st, err := p.RunBatch(ctx)
		p.Metrics.RunFinished(p.Now(), err)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			slog.Error("batch failed", "err", err)
		}
		total = addStats(total, st)
		if !p.Cfg.DryRun {
			p.retireDue(ctx)
			if p.Now().Sub(p.lastHK) >= HousekeepEvery {
				if err := p.Housekeep(ctx); err != nil {
					slog.Error("housekeeping failed", "err", err)
				}
			}
		}
		if ctx.Err() != nil {
			break
		}
		if st.Selected > 0 && err == nil {
			continue // keep draining the backlog without waiting
		}
		if once {
			break
		}
		clear(p.deferred)
		select {
		case <-ctx.Done():
		case <-time.After(p.Cfg.Poll):
		}
		if ctx.Err() != nil {
			break
		}
	}
	if once {
		p.finishOnce(ctx, total)
	}
	return nil
}

func addStats(a, b BatchStats) BatchStats {
	a.Selected += b.Selected
	a.Done += b.Done
	a.Skipped += b.Skipped
	a.Gone += b.Gone
	a.Failed += b.Failed
	a.Deferred += b.Deferred
	a.OrigBytes += b.OrigBytes
	a.NewBytes += b.NewBytes
	a.Elapsed += b.Elapsed
	return a
}

// finishOnce waits out the delete grace so a one-off backfill actually frees the disk before exiting.
func (p *Processor) finishOnce(ctx context.Context, total BatchStats) {
	if !p.Cfg.DryRun {
		if due, err := p.State.LastPendingDue(ctx); err == nil && due > 0 {
			if wait := time.Until(time.Unix(due, 0)); wait > 0 {
				slog.Info("waiting for delete grace before retiring originals", "seconds", int(wait.Seconds()+0.5))
				select {
				case <-ctx.Done():
				case <-time.After(wait + 100*time.Millisecond):
				}
			}
			p.retireDue(ctx)
		}
	}
	rate := 0.0
	if total.Elapsed > 0 {
		rate = float64(total.Selected) / total.Elapsed.Seconds()
	}
	slog.Info("once: finished", "dry_run", p.Cfg.DryRun, "processed", total.Selected, "done", total.Done,
		"skipped", total.Skipped, "gone", total.Gone, "failed", total.Failed, "deferred", total.Deferred,
		"orig_mb", mb(total.OrigBytes), "new_mb", mb(total.NewBytes), "saved_mb", mb(total.Saved()),
		"images_per_s", fmt.Sprintf("%.1f", rate), "peak_rss_mb", PeakRSSMB())
}

func (p *Processor) loadExclusions(ctx context.Context) error {
	ex, err := p.State.Exclusions(ctx, p.Now().Unix())
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	p.exclude = ex
	p.deferred = map[string]bool{}
	return nil
}

func (p *Processor) eligible(sha string, now int64) bool {
	if p.deferred[sha] {
		return false
	}
	until, ok := p.exclude[sha]
	if ok && until <= now {
		delete(p.exclude, sha)
		return true
	}
	return !ok
}

// selectBatch returns up to BatchSize eligible candidates and the total number eligible.
func (p *Processor) selectBatch(ctx context.Context) ([]store.Candidate, int, error) {
	now := p.Now().Unix()
	var batch []store.Candidate
	queue := 0
	err := p.Rred.ScanCandidates(ctx, p.Cfg.MinBytes, func(c store.Candidate) bool {
		if p.eligible(c.Sha, now) {
			queue++
			if len(batch) < BatchSize {
				batch = append(batch, c)
			}
		}
		return true
	})
	return batch, queue, err
}

type job struct {
	c   store.Candidate
	res *encode.Result
	tmp string // written file, renamed into place
	dst string
	err error
}

// RunBatch selects one batch, encodes it with the worker pool and applies results serially.
func (p *Processor) RunBatch(ctx context.Context) (BatchStats, error) {
	start := p.Now()
	batch, queue, err := p.selectBatch(ctx)
	p.Metrics.SetQueue(queue)
	st := BatchStats{Selected: len(batch), Queue: queue}
	if err != nil || len(batch) == 0 {
		return st, err
	}
	jobs := make(chan store.Candidate)
	results := make(chan job)
	var wg sync.WaitGroup
	for range min(p.Cfg.Workers, len(batch)) {
		wg.Go(func() {
			for c := range jobs {
				results <- p.encodeOne(c)
			}
		})
	}
	go func() {
		defer close(jobs)
		for _, c := range batch {
			select {
			case jobs <- c:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()

	var firstErr error
	for j := range results {
		if err := p.apply(context.WithoutCancel(ctx), j, &st); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	st.Elapsed = p.Now().Sub(start)
	p.Metrics.SetQueue(max(0, queue-st.Selected+st.Deferred))
	slog.Info("batch", "dry_run", p.Cfg.DryRun, "selected", st.Selected, "done", st.Done, "skipped", st.Skipped,
		"gone", st.Gone, "failed", st.Failed, "deferred", st.Deferred, "saved_mb", mb(st.Saved()),
		"images_per_s", fmt.Sprintf("%.1f", float64(st.Selected)/max(st.Elapsed.Seconds(), 1e-9)),
		"queue_left", max(0, queue-st.Selected))
	return st, firstErr
}

// encodeOne runs on a worker goroutine: encode, check savings, write the file atomically.
func (p *Processor) encodeOne(c store.Candidate) job {
	j := job{c: c}
	if !filepath.IsLocal(c.Path) {
		j.err = fmt.Errorf("refusing unsafe media path %q", c.Path)
		return j
	}
	src := filepath.Join(p.Cfg.MediaDir(), c.Path)
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		j.err = fs.ErrNotExist
		return j
	}
	j.res, j.err = p.Encode(src, p.options())
	if j.err != nil || !encode.WorthIt(c.Bytes, int64(len(j.res.Data)), p.Cfg.MinSavings) || p.Cfg.DryRun {
		return j
	}
	j.dst = filepath.Join(p.Cfg.MediaDir(), store.CompressedPath(c.Sha, j.res.Ext))
	j.tmp, j.err = writeTemp(filepath.Join(p.Cfg.CompressedDir(), compressedTmpDir), c.Sha, j.res.Data)
	if j.err == nil {
		if err := os.MkdirAll(filepath.Dir(j.dst), 0o755); err != nil {
			j.err = err
		} else if err := os.Rename(j.tmp, j.dst); err != nil {
			j.err = err
		}
		if j.err != nil {
			os.Remove(j.tmp)
		}
	}
	j.res.Data = nil // free the buffer before the coordinator gets to it
	return j
}

func writeTemp(dir, sha string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, sha+".*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// apply runs on the coordinator only, so rred.db and compress.db writes are serialized.
func (p *Processor) apply(ctx context.Context, j job, st *BatchStats) error {
	c := j.c
	now := p.Now().Unix()
	rec := store.Record{OrigBytes: c.Bytes}
	if j.res != nil {
		rec.EncodeMs = j.res.Elapsed.Milliseconds()
		p.Metrics.ObserveEncode(j.res.Elapsed)
	}
	switch {
	case errors.Is(j.err, fs.ErrNotExist) && j.res == nil:
		rec.Status = store.StatusGone
	case errors.Is(j.err, encode.ErrAnimated):
		rec.Status, rec.Error = store.StatusSkipped, "animated"
	case j.err != nil:
		rec.Status, rec.Error = store.StatusFailed, j.err.Error()
		slog.Warn("compress failed", "sha", c.Sha, "path", c.Path, "err", j.err)
	case j.dst == "" && !p.Cfg.DryRun:
		rec.Status, rec.NewBytes = store.StatusSkipped, int64(len(j.res.Data))
	case p.Cfg.DryRun:
		rec.NewBytes = int64(len(j.res.Data))
		rec.Status = store.StatusDone
		if !encode.WorthIt(c.Bytes, rec.NewBytes, p.Cfg.MinSavings) {
			rec.Status = store.StatusSkipped
		}
	default:
		size, err := fileSize(j.dst)
		if err != nil {
			rec.Status, rec.Error = store.StatusFailed, err.Error()
			break
		}
		rec.NewBytes = size
		newPath := store.CompressedPath(c.Sha, j.res.Ext)
		ok, err := p.Rred.Repoint(ctx, c.Sha, c.Path, store.Update{
			Path: newPath, Mime: j.res.Mime, Ext: j.res.Ext, Bytes: size, Width: j.res.Width, Height: j.res.Height})
		switch {
		case store.IsBusy(err):
			os.Remove(j.dst)
			p.deferred[c.Sha] = true
			st.Deferred++
			slog.Warn("rred.db busy; will retry next round", "sha", c.Sha)
			return nil
		case err != nil:
			os.Remove(j.dst)
			rec.Status, rec.Error = store.StatusFailed, "repoint: "+err.Error()
		case !ok:
			os.Remove(j.dst) // row pruned or changed meanwhile
			rec.Status = store.StatusGone
		default:
			rec.Status = store.StatusDone
			if err := p.State.AddPendingDelete(ctx, c.Path, now+int64(p.Cfg.DeleteGrace.Seconds())); err != nil {
				slog.Error("queue original for deletion", "path", c.Path, "err", err)
			}
		}
	}
	attempts, err := p.State.Put(ctx, c.Sha, rec, now)
	if until := store.ExcludedUntil(rec.Status, attempts, now, p.Cfg.DryRun); until > now {
		p.exclude[c.Sha] = until
	}
	saved := int64(0)
	switch rec.Status {
	case store.StatusDone:
		st.Done++
		st.OrigBytes += rec.OrigBytes
		st.NewBytes += rec.NewBytes
		saved = rec.OrigBytes - rec.NewBytes
	case store.StatusSkipped:
		st.Skipped++
	case store.StatusGone:
		st.Gone++
	case store.StatusFailed:
		st.Failed++
	}
	p.Metrics.Processed(rec.Status, saved)
	if err != nil {
		return fmt.Errorf("record state: %w", err)
	}
	return nil
}

func fileSize(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// retireDue deletes (or moves aside) originals whose grace period has passed.
func (p *Processor) retireDue(ctx context.Context) {
	paths, err := p.State.DuePendingDeletes(ctx, p.Now().Unix())
	if err != nil {
		slog.Error("read pending deletes", "err", err)
		return
	}
	for _, rel := range paths {
		if err := p.retire(ctx, rel); err != nil {
			slog.Error("retire original", "path", rel, "err", err)
			continue
		}
		if err := p.State.RemovePendingDelete(ctx, rel); err != nil {
			slog.Error("clear pending delete", "path", rel, "err", err)
		}
	}
}

func (p *Processor) retire(ctx context.Context, rel string) error {
	if !filepath.IsLocal(rel) {
		return nil // never touch anything outside /data/media; just drop the entry
	}
	// rred may have pruned and re-downloaded the same file since; then it is live again.
	if ref, err := p.Rred.PathReferenced(ctx, rel); err != nil || ref {
		return err
	}
	src := filepath.Join(p.Cfg.MediaDir(), rel)
	if p.Cfg.KeepOriginals {
		dst := filepath.Join(p.Cfg.OriginalsDir(), rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.Remove(src); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Housekeep forgets state for rows rred deleted and removes crash leftovers from media-compressed.
func (p *Processor) Housekeep(ctx context.Context) error {
	p.lastHK = p.Now()
	p.retireDue(ctx)

	media, err := p.Rred.MediaShas(ctx)
	if err != nil {
		return err
	}
	shas, err := p.State.Shas(ctx)
	if err != nil {
		return err
	}
	var stale []string
	for _, s := range shas {
		if _, ok := media[s]; !ok {
			stale = append(stale, s)
			delete(p.exclude, s)
		}
	}
	if err := p.State.Delete(ctx, stale); err != nil {
		return err
	}

	referenced, err := p.Rred.CompressedPaths(ctx)
	if err != nil {
		return err
	}
	root := p.Cfg.CompressedDir()
	cutoff := p.Now().Add(-LeftoverMaxAge)
	removed := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		inTmp := strings.HasPrefix(rel, compressedTmpDir+"/")
		if _, ok := referenced[store.CompressedPrefix+rel]; inTmp || !ok {
			if os.Remove(path) == nil {
				removed++
			}
		}
		return nil
	})
	slog.Info("housekeeping", "forgotten_state", len(stale), "removed_leftovers", removed)
	return err
}

func mb(b int64) string { return fmt.Sprintf("%.1f", float64(b)/1e6) }

// PeakRSSMB reads VmHWM from /proc; 0 when unavailable.
func PeakRSSMB() int {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			var kb int
			fmt.Sscanf(strings.TrimSpace(rest), "%d", &kb)
			return kb / 1024
		}
	}
	return 0
}
