// Package store holds all SQLite access: rred's media table (guarded, minimal) and the sidecar's own state.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

// CompressedPrefix is how rred's media.path points from /data/media into /data/media-compressed.
const CompressedPrefix = "../media-compressed/"

// MediaColumns is the media table contract with rred; anything else means rred changed and we must stop.
var MediaColumns = []string{"sha256", "path", "mime", "ext", "bytes", "created", "width", "height"}

var ErrSchema = errors.New("rred media schema mismatch")

// ErrNotReady means rred has not created rred.db or its tables yet, as on a first start.
var ErrNotReady = errors.New("rred database not ready")

// CompressedPath is the media.path value for an optimized file, relative to /data/media.
func CompressedPath(sha, ext string) string {
	return CompressedPrefix + sha[:2] + "/" + sha + ext
}

type Candidate struct {
	Sha     string
	Path    string
	Mime    string
	Ext     string
	Bytes   int64
	Created int64
}

type Update struct {
	Path   string
	Mime   string
	Ext    string
	Bytes  int64
	Width  int
	Height int
}

type Rred struct {
	db       *sql.DB
	ReadOnly bool
	// Retries and RetryDelay bound the extra attempts after SQLITE_BUSY outlasts busy_timeout.
	Retries    int
	RetryDelay time.Duration
}

func dsn(path string, readOnly bool, busy time.Duration) string {
	q := url.Values{}
	q.Set("_busy_timeout", fmt.Sprint(busy.Milliseconds()))
	q.Set("_txlock", "immediate")
	if !readOnly {
		q.Set("mode", "rw") // never create rred.db; that is rred's job
	} else {
		q.Set("mode", "ro")
		// Without a live WAL (rred stopped), even a read-only open would leave -wal/-shm files behind.
		if _, err := os.Stat(path + "-wal"); errors.Is(err, os.ErrNotExist) {
			q.Set("immutable", "1")
		}
	}
	return "file:" + path + "?" + q.Encode()
}

// OpenRred opens rred.db and verifies the media schema. Read-only mode never writes or checkpoints the file.
// It returns ErrNotReady while rred has not created its database yet.
func OpenRred(path string, readOnly bool, busy time.Duration) (*Rred, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s does not exist yet", ErrNotReady, path)
	}
	db, err := sql.Open("sqlite3", dsn(path, readOnly, busy))
	if err != nil {
		return nil, err
	}
	// One connection: all rred.db access is serialized through the coordinator anyway.
	db.SetMaxOpenConns(1)
	r := &Rred{db: db, ReadOnly: readOnly, Retries: 5, RetryDelay: 200 * time.Millisecond}
	if err := r.CheckSchema(); err != nil {
		db.Close()
		return nil, err
	}
	return r, nil
}

func (r *Rred) Close() error { return r.db.Close() }

func (r *Rred) CheckSchema() error {
	rows, err := r.db.Query("SELECT name FROM pragma_table_info('media')")
	if err != nil {
		return fmt.Errorf("read media schema: %w", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return err
		}
		got = append(got, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(got) == 0 {
		return fmt.Errorf("%w: rred.db has no media table yet", ErrNotReady)
	}
	want := slices.Sorted(slices.Values(MediaColumns))
	slices.Sort(got)
	if !slices.Equal(got, want) {
		return fmt.Errorf("%w: media columns are [%s], expected [%s]; refusing to run against an unknown rred version",
			ErrSchema, strings.Join(got, ", "), strings.Join(want, ", "))
	}
	return nil
}

var candidateMimes = []string{"image/jpeg", "image/png", "image/webp"}

// ScanCandidates streams compressible rows newest first. fn returns false to stop early.
func (r *Rred) ScanCandidates(ctx context.Context, minBytes int64, fn func(Candidate) bool) error {
	rows, err := r.db.QueryContext(ctx,
		`SELECT sha256, path, mime, COALESCE(ext, ''), bytes, created FROM media
		 WHERE mime IN (?, ?, ?) AND path NOT LIKE '../media-compressed/%' AND bytes >= ?
		 ORDER BY created DESC, sha256 DESC`,
		candidateMimes[0], candidateMimes[1], candidateMimes[2], minBytes)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.Sha, &c.Path, &c.Mime, &c.Ext, &c.Bytes, &c.Created); err != nil {
			return err
		}
		if !fn(c) {
			break
		}
	}
	return rows.Err()
}

// Sample returns up to n candidate rows of the given mimes in a stable pseudo-random order (by hash).
func (r *Rred) Sample(ctx context.Context, mimes []string, minBytes int64, n int) ([]Candidate, error) {
	if len(mimes) == 0 {
		return nil, nil
	}
	args := []any{}
	for _, m := range mimes {
		args = append(args, m)
	}
	args = append(args, minBytes, n)
	rows, err := r.db.QueryContext(ctx,
		`SELECT sha256, path, mime, COALESCE(ext, ''), bytes, created FROM media
		 WHERE mime IN (`+strings.TrimSuffix(strings.Repeat("?,", len(mimes)), ",")+`)
		   AND path NOT LIKE '../media-compressed/%' AND bytes >= ?
		 ORDER BY sha256 LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.Sha, &c.Path, &c.Mime, &c.Ext, &c.Bytes, &c.Created); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func IsBusy(err error) bool {
	var se sqlite3.Error
	return errors.As(err, &se) && (se.Code == sqlite3.ErrBusy || se.Code == sqlite3.ErrLocked)
}

// Repoint swaps a row to the optimized file, guarded by its old path. It reports false when the row was
// pruned or changed meanwhile. SQLITE_BUSY is retried with backoff.
func (r *Rred) Repoint(ctx context.Context, sha, oldPath string, u Update) (bool, error) {
	if r.ReadOnly {
		return false, errors.New("rred.db opened read-only")
	}
	delay := r.RetryDelay
	for attempt := 0; ; attempt++ {
		ok, err := r.repointOnce(ctx, sha, oldPath, u)
		if err == nil || !IsBusy(err) || attempt >= r.Retries {
			return ok, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
}

func (r *Rred) repointOnce(ctx context.Context, sha, oldPath string, u Update) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE via _txlock
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE media SET path=?, mime=?, ext=?, bytes=?, width=?, height=? WHERE sha256=? AND path=?`,
		u.Path, u.Mime, u.Ext, u.Bytes, u.Width, u.Height, sha, oldPath)
	if err != nil {
		tx.Rollback()
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		tx.Rollback()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n == 1, nil
}

func (r *Rred) MediaShas(ctx context.Context) (map[string]struct{}, error) {
	return r.stringSet(ctx, "SELECT sha256 FROM media")
}

// CompressedPaths returns every media.path that points into media-compressed.
func (r *Rred) CompressedPaths(ctx context.Context) (map[string]struct{}, error) {
	return r.stringSet(ctx, "SELECT path FROM media WHERE path LIKE '../media-compressed/%'")
}

func (r *Rred) PathReferenced(ctx context.Context, path string) (bool, error) {
	var one int
	err := r.db.QueryRowContext(ctx, "SELECT 1 FROM media WHERE path=? LIMIT 1", path).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

type MediaTotals struct {
	Files, Bytes                     int64
	CompressedFiles, CompressedBytes int64
}

func (r *Rred) Totals(ctx context.Context) (MediaTotals, error) {
	var t MediaTotals
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(bytes), 0),
		        COALESCE(SUM(path LIKE '../media-compressed/%'), 0),
		        COALESCE(SUM(CASE WHEN path LIKE '../media-compressed/%' THEN bytes END), 0)
		 FROM media`).Scan(&t.Files, &t.Bytes, &t.CompressedFiles, &t.CompressedBytes)
	return t, err
}

func (r *Rred) stringSet(ctx context.Context, q string) (map[string]struct{}, error) {
	rows, err := r.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out[s] = struct{}{}
	}
	return out, rows.Err()
}
