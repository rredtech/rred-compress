package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"rred-compress/internal/config"
	"rred-compress/internal/encode"
	"rred-compress/internal/httpx"
	"rred-compress/internal/store"
)

func TestMain(m *testing.M) {
	if err := encode.Startup(); err != nil {
		panic(err)
	}
	code := m.Run()
	encode.Shutdown()
	os.Exit(code)
}

type env struct {
	t   *testing.T
	cfg config.Config
	db  *sql.DB // a second connection to rred.db, playing rred
}

func newEnv(t *testing.T) *env {
	t.Helper()
	data, err := os.ReadFile("../../testdata/fixture/rred.db")
	if err != nil {
		t.Skipf("fixture missing (%v); run scripts/make-fixture-db.sh", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rred.db"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.FromEnv(func(k string) string {
		return map[string]string{"COMPRESS_DATA_DIR": dir, "COMPRESS_MIN_BYTES": "0", "COMPRESS_WORKERS": "2",
			"COMPRESS_DELETE_GRACE_S": "0", "COMPRESS_MAX_SIDE": "1000"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", "file:"+cfg.RredDB()+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return &env{t: t, cfg: cfg, db: db}
}

// add caches testdata/<name> the way rred does and returns its sha and media path.
func (e *env) add(name, mime string, created int64) (string, string) {
	e.t.Helper()
	data, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		e.t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	ext := filepath.Ext(name)
	rel := sha[:2] + "/" + sha + ext
	dst := filepath.Join(e.cfg.MediaDir(), rel)
	os.MkdirAll(filepath.Dir(dst), 0o755)
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		e.t.Fatal(err)
	}
	_, err = e.db.Exec(`INSERT INTO media (sha256, path, mime, ext, bytes, created, width, height) VALUES (?,?,?,?,?,?,?,?)`,
		sha, rel, mime, ext, len(data), created, 1, 1)
	if err != nil {
		e.t.Fatal(err)
	}
	return sha, rel
}

func (e *env) processor() *Processor {
	e.t.Helper()
	r, err := store.OpenRred(e.cfg.RredDB(), e.cfg.DryRun, time.Second)
	if err != nil {
		e.t.Fatal(err)
	}
	s, err := store.OpenState(e.cfg.StateDB(), e.cfg.DryRun)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { r.Close(); s.Close() })
	p := New(e.cfg, r, s, httpx.NewMetrics())
	if err := p.loadExclusions(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	return p
}

type row struct {
	Path, Mime, Ext string
	Bytes, W, H     int64
}

func (e *env) row(sha string) (row, bool) {
	var r row
	err := e.db.QueryRow(`SELECT path, mime, ext, bytes, width, height FROM media WHERE sha256=?`, sha).
		Scan(&r.Path, &r.Mime, &r.Ext, &r.Bytes, &r.W, &r.H)
	return r, err == nil
}

func (e *env) state(sha string) string {
	db, _ := sql.Open("sqlite3", "file:"+e.cfg.StateDB()+"?mode=ro")
	defer db.Close()
	var s string
	db.QueryRow(`SELECT status FROM state WHERE sha256=?`, sha).Scan(&s)
	return s
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestBatchCompressesAndRetires(t *testing.T) {
	e := newEnv(t)
	big, bigRel := e.add("large.jpg", "image/jpeg", 2)
	e.add("alpha.png", "image/png", 1)
	anim, animRel := e.add("animated.webp", "image/webp", 3)
	p := e.processor()

	st, err := p.RunBatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Selected != 3 || st.Done < 1 || st.Skipped < 1 {
		t.Fatalf("stats %+v", st)
	}
	r, _ := e.row(big)
	want := store.CompressedPath(big, ".webp")
	if r.Path != want || r.Mime != "image/webp" || r.Ext != ".webp" || r.W != 1000 || r.H != 667 {
		t.Fatalf("row %+v", r)
	}
	newFile := filepath.Join(e.cfg.MediaDir(), r.Path)
	if fi, err := os.Stat(newFile); err != nil || fi.Size() != r.Bytes || fi.Mode().Perm() != 0o644 {
		t.Fatalf("new file: %v %v", fi, err)
	}
	if e.state(big) != store.StatusDone || e.state(anim) != store.StatusSkipped {
		t.Fatalf("states: %s %s", e.state(big), e.state(anim))
	}
	if r, _ := e.row(anim); r.Path != animRel {
		t.Fatal("animated image was touched")
	}

	// Grace is 0, so the original goes on the next retire pass.
	if !exists(filepath.Join(e.cfg.MediaDir(), bigRel)) {
		t.Fatal("original deleted before grace")
	}
	p.retireDue(context.Background())
	if exists(filepath.Join(e.cfg.MediaDir(), bigRel)) {
		t.Fatal("original not retired")
	}
	if entries, _ := os.ReadDir(filepath.Join(e.cfg.CompressedDir(), "tmp")); len(entries) != 0 {
		t.Fatalf("tmp leftovers: %v", entries)
	}

	// Nothing left: skipped items are not retried, done rows no longer match.
	st, err = p.RunBatch(context.Background())
	if err != nil || st.Selected != 0 {
		t.Fatalf("second batch %+v %v", st, err)
	}
}

func TestSkipWhenNotWorthIt(t *testing.T) {
	e := newEnv(t)
	e.cfg.MinSavings = 0.99
	sha, rel := e.add("large.jpg", "image/jpeg", 1)
	p := e.processor()
	if _, err := p.RunBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.row(sha); r.Path != rel || e.state(sha) != store.StatusSkipped {
		t.Fatalf("row %+v state %s", r, e.state(sha))
	}
	if exists(filepath.Join(e.cfg.MediaDir(), store.CompressedPath(sha, ".webp"))) {
		t.Fatal("file written for skipped image")
	}
}

func TestRowPrunedMidEncode(t *testing.T) {
	e := newEnv(t)
	sha, _ := e.add("large.jpg", "image/jpeg", 1)
	p := e.processor()
	p.Encode = func(path string, o encode.Options) (*encode.Result, error) {
		e.db.Exec("DELETE FROM media WHERE sha256=?", sha) // rred prune wins the race
		return encode.File(path, o)
	}
	st, err := p.RunBatch(context.Background())
	if err != nil || st.Gone != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	if exists(filepath.Join(e.cfg.MediaDir(), store.CompressedPath(sha, ".webp"))) {
		t.Fatal("new file kept for a pruned row")
	}
	if e.state(sha) != store.StatusGone {
		t.Fatal(e.state(sha))
	}
}

func TestMissingFileIsGone(t *testing.T) {
	e := newEnv(t)
	sha, rel := e.add("large.jpg", "image/jpeg", 1)
	os.Remove(filepath.Join(e.cfg.MediaDir(), rel))
	p := e.processor()
	st, err := p.RunBatch(context.Background())
	if err != nil || st.Gone != 1 || e.state(sha) != store.StatusGone {
		t.Fatalf("%+v %v %s", st, err, e.state(sha))
	}
}

func TestRetireSkipsLivePath(t *testing.T) {
	e := newEnv(t)
	sha, rel := e.add("large.jpg", "image/jpeg", 1)
	p := e.processor()
	if _, err := p.RunBatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	// rred pruned the row and re-downloaded the same original before the grace ended.
	e.db.Exec("UPDATE media SET path=? WHERE sha256=?", rel, sha)
	p.retireDue(context.Background())
	if !exists(filepath.Join(e.cfg.MediaDir(), rel)) {
		t.Fatal("deleted a file rred references again")
	}
}

func TestKeepOriginals(t *testing.T) {
	e := newEnv(t)
	e.cfg.KeepOriginals = true
	_, rel := e.add("large.jpg", "image/jpeg", 1)
	p := e.processor()
	p.RunBatch(context.Background())
	p.retireDue(context.Background())
	if exists(filepath.Join(e.cfg.MediaDir(), rel)) || !exists(filepath.Join(e.cfg.OriginalsDir(), rel)) {
		t.Fatal("original not moved to media-originals")
	}
}

func TestHousekeeping(t *testing.T) {
	e := newEnv(t)
	sha, _ := e.add("large.jpg", "image/jpeg", 1)
	gone, _ := e.add("cmyk.jpg", "image/jpeg", 2)
	p := e.processor()
	p.RunBatch(context.Background())
	e.db.Exec("DELETE FROM media WHERE sha256=?", gone)

	old := time.Now().Add(-2 * time.Hour)
	mk := func(rel string, mtime time.Time) string {
		f := filepath.Join(e.cfg.CompressedDir(), rel)
		os.MkdirAll(filepath.Dir(f), 0o755)
		os.WriteFile(f, []byte("x"), 0o644)
		os.Chtimes(f, mtime, mtime)
		return f
	}
	oldOrphan := mk("zz/orphan.webp", old)
	newOrphan := mk("zz/fresh.webp", time.Now())
	oldTmp := mk("tmp/abc.123", old)
	live := filepath.Join(e.cfg.MediaDir(), store.CompressedPath(sha, ".webp"))
	os.Chtimes(live, old, old)

	if err := p.Housekeep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(oldOrphan) || exists(oldTmp) || !exists(newOrphan) || !exists(live) {
		t.Fatalf("sweep: orphan=%v tmp=%v fresh=%v live=%v", exists(oldOrphan), exists(oldTmp), exists(newOrphan), exists(live))
	}
	if e.state(gone) != "" || e.state(sha) != store.StatusDone {
		t.Fatalf("state cleanup: %q %q", e.state(gone), e.state(sha))
	}
}

// snapshot hashes every file under dir, so a dry-run can be checked byte-for-byte.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			lines = append(lines, p+"/")
			return nil
		}
		data, _ := os.ReadFile(p)
		sum := sha256.Sum256(data)
		lines = append(lines, p+" "+hex.EncodeToString(sum[:]))
		return nil
	})
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func TestDryRunChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.add("large.jpg", "image/jpeg", 1)
	e.add("alpha.png", "image/png", 2)
	e.db.Close() // like rred being stopped: no WAL/SHM files around
	before := snapshot(t, e.cfg.DataDir)

	e.cfg.DryRun = true
	p := e.processor()
	if err := p.Run(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	p.Rred.Close()
	p.State.Close()
	if after := snapshot(t, e.cfg.DataDir); after != before {
		t.Fatalf("dry-run changed files:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestRunOnceDrains(t *testing.T) {
	e := newEnv(t)
	for _, n := range []string{"large.jpg", "alpha.png", "cmyk.jpg", "exif-rotated.jpg", "animated.webp"} {
		e.add(n, map[string]string{".jpg": "image/jpeg", ".png": "image/png", ".webp": "image/webp"}[filepath.Ext(n)], 1)
	}
	p := e.processor()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.Run(ctx, true); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("--once did not terminate")
	}
	rows, err := e.db.Query(`SELECT path FROM media`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var path string
		rows.Scan(&path)
		if !exists(filepath.Join(e.cfg.MediaDir(), path)) {
			t.Errorf("row points at missing file %s", path)
		}
		n++
	}
	if n != 5 {
		t.Fatalf("rows: %d", n)
	}
}
