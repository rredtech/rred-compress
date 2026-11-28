package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixture = "../../testdata/fixture/rred.db"

// fixtureDB copies the rred.db built by scripts/make-fixture-db.sh (rred's real schema) into a temp dir.
func fixtureDB(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Skipf("fixture missing (%v); run scripts/make-fixture-db.sh", err)
	}
	p := filepath.Join(t.TempDir(), "rred.db")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func sha(c byte) string { return strings.Repeat(string(c), 64) }

func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func insertMedia(t *testing.T, db *sql.DB, s, path, mime string, bytes, created int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO media (sha256, path, mime, ext, bytes, created, width, height)
		VALUES (?,?,?,?,?,?,?,?)`, s, path, mime, filepath.Ext(path), bytes, created, 4000, 3000)
	if err != nil {
		t.Fatal(err)
	}
}

func openRred(t *testing.T, path string, busy time.Duration) *Rred {
	t.Helper()
	r, err := OpenRred(path, false, busy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestCompressedPath(t *testing.T) {
	s := "ab" + strings.Repeat("0", 62)
	if got := CompressedPath(s, ".webp"); got != "../media-compressed/ab/"+s+".webp" {
		t.Fatal(got)
	}
}

func TestRepoint(t *testing.T) {
	p := fixtureDB(t)
	db := rawDB(t, p)
	a := sha('a')
	insertMedia(t, db, a, "aa/"+a+".jpg", "image/jpeg", 1000, 1)
	r := openRred(t, p, time.Second)
	u := Update{Path: CompressedPath(a, ".webp"), Mime: "image/webp", Ext: ".webp", Bytes: 100, Width: 1920, Height: 1440}

	ok, err := r.Repoint(context.Background(), a, "aa/"+a+".jpg", u)
	if err != nil || !ok {
		t.Fatalf("repoint: %v %v", ok, err)
	}
	var path, mime, ext string
	var bytes, w, h int64
	db.QueryRow("SELECT path, mime, ext, bytes, width, height FROM media WHERE sha256=?", a).Scan(&path, &mime, &ext, &bytes, &w, &h)
	if path != u.Path || mime != "image/webp" || ext != ".webp" || bytes != 100 || w != 1920 || h != 1440 {
		t.Fatalf("row = %s %s %s %d %dx%d", path, mime, ext, bytes, w, h)
	}

	// Old path no longer matches: the guard must refuse.
	ok, err = r.Repoint(context.Background(), a, "aa/"+a+".jpg", u)
	if err != nil || ok {
		t.Fatalf("stale path: %v %v", ok, err)
	}
	// Row deleted (pruned) mid-encode.
	b := sha('b')
	insertMedia(t, db, b, "bb/"+b+".jpg", "image/jpeg", 1000, 1)
	db.Exec("DELETE FROM media WHERE sha256=?", b)
	ok, err = r.Repoint(context.Background(), b, "bb/"+b+".jpg", u)
	if err != nil || ok {
		t.Fatalf("deleted row: %v %v", ok, err)
	}
}

func TestSchemaGuard(t *testing.T) {
	p := fixtureDB(t)
	if _, err := rawDB(t, p).Exec("ALTER TABLE media ADD COLUMN blurhash TEXT"); err != nil {
		t.Fatal(err)
	}
	_, err := OpenRred(p, false, time.Second)
	if !errors.Is(err, ErrSchema) || !strings.Contains(err.Error(), "blurhash") {
		t.Fatalf("got %v", err)
	}

	p2 := fixtureDB(t)
	db := rawDB(t, p2)
	if _, err := db.Exec("ALTER TABLE media DROP COLUMN width"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRred(p2, true, time.Second); !errors.Is(err, ErrSchema) {
		t.Fatalf("dropped column: got %v", err)
	}
}

func TestNotReadyBeforeRredStarts(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rred.db")
	if _, err := OpenRred(p, false, time.Second); !errors.Is(err, ErrNotReady) {
		t.Fatalf("missing file: got %v", err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("OpenRred must not create rred.db")
	}
	rawDB(t, p).Exec("CREATE TABLE other (x)")
	if _, err := OpenRred(p, false, time.Second); !errors.Is(err, ErrNotReady) {
		t.Fatalf("no media table: got %v", err)
	}
}

func holdWriteLock(t *testing.T, path string, d time.Duration) <-chan struct{} {
	t.Helper()
	db := rawDB(t, path)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(d)
		conn.ExecContext(context.Background(), "COMMIT")
		conn.Close()
		close(released)
	}()
	return released
}

func TestBusyRetried(t *testing.T) {
	p := fixtureDB(t)
	a := sha('a')
	insertMedia(t, rawDB(t, p), a, "aa/"+a+".jpg", "image/jpeg", 1000, 1)
	r := openRred(t, p, 50*time.Millisecond)
	r.Retries, r.RetryDelay = 5, 50*time.Millisecond

	released := holdWriteLock(t, p, 400*time.Millisecond)
	ok, err := r.Repoint(context.Background(), a, "aa/"+a+".jpg", Update{Path: "x", Mime: "image/webp", Ext: ".webp", Bytes: 1})
	if err != nil || !ok {
		t.Fatalf("expected success after retries, got %v %v", ok, err)
	}
	<-released

	// Retries exhausted: the busy error surfaces so the caller can defer the item.
	b := sha('b')
	insertMedia(t, rawDB(t, p), b, "bb/"+b+".jpg", "image/jpeg", 1000, 1)
	r.Retries = 1
	released = holdWriteLock(t, p, 800*time.Millisecond)
	_, err = r.Repoint(context.Background(), b, "bb/"+b+".jpg", Update{Path: "y"})
	if !IsBusy(err) {
		t.Fatalf("expected busy error, got %v", err)
	}
	<-released
}

func TestReadOnly(t *testing.T) {
	p := fixtureDB(t)
	a := sha('a')
	insertMedia(t, rawDB(t, p), a, "aa/"+a+".jpg", "image/jpeg", 1000, 1)
	r, err := OpenRred(p, true, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Repoint(context.Background(), a, "aa/"+a+".jpg", Update{Path: "x"}); err == nil {
		t.Fatal("read-only repoint must fail")
	}
}

func TestScanCandidates(t *testing.T) {
	p := fixtureDB(t)
	db := rawDB(t, p)
	insertMedia(t, db, sha('1'), "11/a.jpg", "image/jpeg", 50000, 10)
	insertMedia(t, db, sha('2'), "22/b.png", "image/png", 50000, 30)
	insertMedia(t, db, sha('3'), "33/c.webp", "image/webp", 50000, 20)
	insertMedia(t, db, sha('4'), "44/d.gif", "image/gif", 50000, 40)                       // gif: never
	insertMedia(t, db, sha('5'), "55/e.mp4", "video/mp4", 50000, 50)                       // video: never
	insertMedia(t, db, sha('6'), "66/f.jpg", "image/jpeg", 100, 60)                        // too small
	insertMedia(t, db, sha('7'), "../media-compressed/77/g.webp", "image/webp", 50000, 70) // already done
	r := openRred(t, p, time.Second)
	var got []string
	err := r.ScanCandidates(context.Background(), 20000, func(c Candidate) bool {
		got = append(got, c.Sha[:1])
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "") != "231" {
		t.Fatalf("got %v, want newest first [2 3 1]", got)
	}
}

func TestResetSkippedOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compress.db")
	s, err := OpenState(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	s.Put(ctx, sha('s'), Record{Status: StatusSkipped, OrigBytes: 10, NewBytes: 9}, 1)
	s.Put(ctx, sha('d'), Record{Status: StatusDone, OrigBytes: 10, NewBytes: 5}, 1)
	for _, tc := range []struct {
		fp   string
		want int64
	}{{"a", 0}, {"a", 0}, {"b", 1}} {
		if n, err := s.ResetSkippedOnChange(ctx, tc.fp); err != nil || n != tc.want {
			t.Fatalf("fingerprint %s: got %d %v, want %d", tc.fp, n, err, tc.want)
		}
	}
	if shas, _ := s.Shas(ctx); len(shas) != 1 || shas[0] != sha('d') {
		t.Fatalf("only the done row should remain, got %v", shas)
	}
}

func TestStateExclusions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compress.db")
	s, err := OpenState(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := int64(1_000_000)
	s.Put(ctx, sha('d'), Record{Status: StatusDone, OrigBytes: 10, NewBytes: 5}, now)
	s.Put(ctx, sha('s'), Record{Status: StatusSkipped, OrigBytes: 10, NewBytes: 9}, now)
	s.Put(ctx, sha('g'), Record{Status: StatusGone}, now)
	for i := 1; i <= 3; i++ {
		n, err := s.Put(ctx, sha('f'), Record{Status: StatusFailed, Error: "boom"}, now)
		if err != nil || n != i {
			t.Fatalf("attempt %d: got %d %v", i, n, err)
		}
		if i == 1 {
			s.Put(ctx, sha('o'), Record{Status: StatusFailed, Error: "once"}, now)
		}
	}
	ex, err := s.Exclusions(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ex[sha('d')]; ok {
		t.Error("done must not be excluded outside dry-run")
	}
	day := int64(RetryAfter.Seconds())
	if ex[sha('s')] != Forever || ex[sha('f')] != Forever || ex[sha('g')] != now+day || ex[sha('o')] != now+day {
		t.Errorf("exclusions: %v", ex)
	}
	later, _ := s.Exclusions(ctx, now+day+1)
	if _, ok := later[sha('o')]; ok {
		t.Error("failed with < 3 attempts must be retried after 24 h")
	}
	if _, ok := later[sha('f')]; !ok {
		t.Error("failed 3 times must stay excluded")
	}
}

func TestDryRunStateIsInMemory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "compress.db")
	real, err := OpenState(path, false)
	if err != nil {
		t.Fatal(err)
	}
	real.Put(context.Background(), sha('s'), Record{Status: StatusSkipped}, 1)
	real.Close()
	before, _ := os.ReadFile(path)

	s, err := OpenState(path, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s.Put(ctx, sha('d'), Record{Status: StatusDone}, 2)
	s.AddPendingDelete(ctx, "aa/x.jpg", 5)
	ex, _ := s.Exclusions(ctx, 3)
	if ex[sha('s')] != Forever || ex[sha('d')] != Forever {
		t.Fatalf("dry-run exclusions: %v", ex)
	}
	s.Close()
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("dry-run modified compress.db")
	}

	missing := filepath.Join(dir, "none.db")
	s, err = OpenState(missing, true)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("dry-run created compress.db")
	}
}
