package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"time"
)

const (
	StatusDone    = "done"
	StatusSkipped = "skipped"
	StatusGone    = "gone"
	StatusFailed  = "failed"

	MaxAttempts = 3
	RetryAfter  = 24 * time.Hour
	Forever     = int64(math.MaxInt64)
	stateSchema = `
CREATE TABLE IF NOT EXISTS state (
  sha256 TEXT PRIMARY KEY, status TEXT NOT NULL,
  orig_bytes INTEGER, new_bytes INTEGER, encode_ms INTEGER,
  attempts INTEGER NOT NULL DEFAULT 0, last_error TEXT, updated INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pending_delete (path TEXT PRIMARY KEY, due_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`
	settingsKey = "encode_settings"
)

// State is the sidecar's own compress.db.
type State struct {
	db     *sql.DB
	dryRun bool
}

type Record struct {
	Status    string
	OrigBytes int64
	NewBytes  int64
	EncodeMs  int64
	Error     string
}

// OpenState opens compress.db. In dry-run it works on an in-memory copy so nothing on disk changes.
func OpenState(path string, dryRun bool) (*State, error) {
	if !dryRun {
		db, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000&_journal_mode=WAL&_txlock=immediate")
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(stateSchema); err != nil {
			db.Close()
			return nil, fmt.Errorf("init %s: %w", path, err)
		}
		return &State{db: db}, nil
	}
	db, err := sql.Open("sqlite3", "file::memory:?cache=private")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // each :memory: connection is a separate database
	if _, err := db.Exec(stateSchema); err != nil {
		db.Close()
		return nil, err
	}
	s := &State{db: db, dryRun: true}
	if _, err := os.Stat(path); err == nil {
		if err := s.copyFrom(path); err != nil {
			db.Close()
			return nil, fmt.Errorf("load %s: %w", path, err)
		}
	}
	return s, nil
}

// OpenStateReadOnly is for reporting; it returns nil without error when compress.db does not exist yet.
func OpenStateReadOnly(path string) (*State, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &State{db: db, dryRun: true}, nil
}

func (s *State) copyFrom(path string) error {
	src, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return err
	}
	defer src.Close()
	rows, err := src.Query(`SELECT sha256, status, orig_bytes, new_bytes, encode_ms, attempts, last_error, updated FROM state`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v [8]any
		ptrs := make([]any, len(v))
		for i := range v {
			ptrs[i] = &v[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if _, err := s.db.Exec(`INSERT INTO state VALUES (?,?,?,?,?,?,?,?)`, v[:]...); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// compress.db files from before the meta table have nothing to copy.
	var value string
	if err := src.QueryRow(`SELECT value FROM meta WHERE key=?`, settingsKey).Scan(&value); err == nil {
		_, err = s.db.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)`, settingsKey, value)
		return err
	}
	return nil
}

// ResetSkippedOnChange forgets "skipped" outcomes when the encode settings differ from the last run, so
// those images are tried again with the new settings. It returns how many were reset.
func (s *State) ResetSkippedOnChange(ctx context.Context, fingerprint string) (int64, error) {
	var prev string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, settingsKey).Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var n int64
	if err == nil && prev != fingerprint {
		res, err := s.db.ExecContext(ctx, `DELETE FROM state WHERE status=?`, StatusSkipped)
		if err != nil {
			return 0, err
		}
		n, _ = res.RowsAffected()
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		settingsKey, fingerprint)
	return n, err
}

func (s *State) Close() error { return s.db.Close() }

// ExcludedUntil says until when a sha must not be retried; 0 means it is eligible now.
func ExcludedUntil(status string, attempts int, updated int64, dryRun bool) int64 {
	switch status {
	case StatusSkipped:
		return Forever
	case StatusGone:
		// The row or file vanished; rred may re-download it later, so look again after a day.
		return updated + int64(RetryAfter.Seconds())
	case StatusFailed:
		if attempts >= MaxAttempts {
			return Forever
		}
		return updated + int64(RetryAfter.Seconds())
	case StatusDone:
		if dryRun {
			return Forever // dry-run leaves rows unchanged, so done items would be picked again
		}
	}
	return 0
}

// Exclusions loads every sha that is not eligible now, mapped to the unix time it becomes eligible.
func (s *State) Exclusions(ctx context.Context, now int64) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sha256, status, attempts, updated FROM state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var sha, status string
		var attempts int
		var updated int64
		if err := rows.Scan(&sha, &status, &attempts, &updated); err != nil {
			return nil, err
		}
		if until := ExcludedUntil(status, attempts, updated, s.dryRun); until > now {
			out[sha] = until
		}
	}
	return out, rows.Err()
}

// Put records an outcome and returns the resulting attempt count (only failures increment it).
func (s *State) Put(ctx context.Context, sha string, r Record, now int64) (int, error) {
	inc := 0
	if r.Status == StatusFailed {
		inc = 1
	}
	var errText any
	if r.Error != "" {
		errText = truncate(r.Error, 500)
	}
	var attempts int
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO state (sha256, status, orig_bytes, new_bytes, encode_ms, attempts, last_error, updated)
		 VALUES (?,?,?,?,?,?,?,?)
		 ON CONFLICT(sha256) DO UPDATE SET status=excluded.status, orig_bytes=excluded.orig_bytes,
		   new_bytes=excluded.new_bytes, encode_ms=excluded.encode_ms, attempts=state.attempts+?,
		   last_error=excluded.last_error, updated=excluded.updated
		 RETURNING attempts`,
		sha, r.Status, nullInt(r.OrigBytes), nullInt(r.NewBytes), nullInt(r.EncodeMs), inc, errText, now, inc,
	).Scan(&attempts)
	return attempts, err
}

func (s *State) AddPendingDelete(ctx context.Context, path string, due int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO pending_delete (path, due_at) VALUES (?, ?) ON CONFLICT(path) DO UPDATE SET due_at=excluded.due_at`,
		path, due)
	return err
}

func (s *State) DuePendingDeletes(ctx context.Context, now int64) ([]string, error) {
	return s.strings(ctx, `SELECT path FROM pending_delete WHERE due_at <= ? ORDER BY due_at`, now)
}

// LastPendingDue returns the latest due time, or 0 when nothing is pending.
func (s *State) LastPendingDue(ctx context.Context) (int64, error) {
	var due int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(due_at), 0) FROM pending_delete`).Scan(&due)
	return due, err
}

func (s *State) RemovePendingDelete(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pending_delete WHERE path=?`, path)
	return err
}

func (s *State) Shas(ctx context.Context) ([]string, error) {
	return s.strings(ctx, `SELECT sha256 FROM state`)
}

func (s *State) Delete(ctx context.Context, shas []string) error {
	if len(shas) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, sha := range shas {
		if _, err := tx.ExecContext(ctx, `DELETE FROM state WHERE sha256=?`, sha); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

type StatusCount struct {
	Status          string
	Count           int64
	OrigBytes       int64
	NewBytes        int64
	AvgEncodeMillis float64
}

func (s *State) Summary(ctx context.Context) ([]StatusCount, int64, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT status, COUNT(*), COALESCE(SUM(orig_bytes), 0), COALESCE(SUM(new_bytes), 0), COALESCE(AVG(encode_ms), 0)
		 FROM state GROUP BY status ORDER BY status`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []StatusCount
	for rows.Next() {
		var c StatusCount
		if err := rows.Scan(&c.Status, &c.Count, &c.OrigBytes, &c.NewBytes, &c.AvgEncodeMillis); err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var pending int64
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_delete`).Scan(&pending)
	return out, pending, err
}

func (s *State) strings(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
