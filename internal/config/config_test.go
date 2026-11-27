package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaults(t *testing.T) {
	c, err := FromEnv(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/data" || c.Format != "webp" || c.Quality != 75 || c.Effort != 2 || c.MaxSide != 1920 ||
		c.MinSavings != 0.10 || c.MinBytes != 20000 || !c.SkipAnimated || c.Poll != 30*time.Second ||
		c.DeleteGrace != 300*time.Second || c.KeepOriginals || c.HTTPAddr != ":18767" || c.DryRun {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.Workers != DefaultWorkers() || c.Workers < 1 || c.Workers > 4 {
		t.Fatalf("workers = %d", c.Workers)
	}
	if c.RredDB() != "/data/rred.db" || c.CompressedDir() != "/data/media-compressed" {
		t.Fatalf("paths: %s %s", c.RredDB(), c.CompressedDir())
	}
}

func TestAvifQualityDefault(t *testing.T) {
	c, err := FromEnv(env(map[string]string{"COMPRESS_FORMAT": "AVIF"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Format != "avif" || c.Quality != 50 || c.Effort != 4 {
		t.Fatalf("got %s q%d", c.Format, c.Quality)
	}
}

func TestOverrides(t *testing.T) {
	c, err := FromEnv(env(map[string]string{
		"COMPRESS_DATA_DIR": "/x", "COMPRESS_QUALITY": "60", "COMPRESS_EFFORT": "6", "COMPRESS_MAX_SIDE": "1080",
		"COMPRESS_MIN_SAVINGS": "0.25", "COMPRESS_MIN_BYTES": "0", "COMPRESS_SKIP_ANIMATED": "false",
		"COMPRESS_WORKERS": "3", "COMPRESS_POLL_S": "5", "COMPRESS_DELETE_GRACE_S": "0",
		"COMPRESS_KEEP_ORIGINALS": "TRUE", "COMPRESS_HTTP": "", "COMPRESS_DRY_RUN": "1",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/x" || c.Quality != 60 || c.Effort != 6 || c.MaxSide != 1080 || c.MinSavings != 0.25 ||
		c.MinBytes != 0 || c.SkipAnimated || c.Workers != 3 || c.Poll != 5*time.Second || c.DeleteGrace != 0 ||
		!c.KeepOriginals || c.HTTPAddr != ":18767" || !c.DryRun {
		t.Fatalf("unexpected: %+v", c)
	}
}

func TestInvalid(t *testing.T) {
	cases := map[string]map[string]string{
		"COMPRESS_FORMAT":      {"COMPRESS_FORMAT": "jpeg"},
		"COMPRESS_QUALITY":     {"COMPRESS_QUALITY": "0"},
		"not an integer":       {"COMPRESS_MAX_SIDE": "big"},
		"COMPRESS_MIN_SAVINGS": {"COMPRESS_MIN_SAVINGS": "1"},
		"COMPRESS_EFFORT":      {"COMPRESS_EFFORT": "7"},
		"COMPRESS_WORKERS":     {"COMPRESS_WORKERS": "0"},
		"not a boolean":        {"COMPRESS_DRY_RUN": "maybe"},
		"COMPRESS_POLL_S":      {"COMPRESS_POLL_S": "0.1"},
	}
	for want, e := range cases {
		_, err := FromEnv(env(e))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: got %v, want error mentioning %q", e, err, want)
		}
	}
	// AVIF allows a wider effort range than WebP.
	if _, err := FromEnv(env(map[string]string{"COMPRESS_FORMAT": "avif", "COMPRESS_EFFORT": "9"})); err != nil {
		t.Errorf("avif effort 9: %v", err)
	}
}
