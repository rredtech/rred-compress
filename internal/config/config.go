package config

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	DataDir       string
	Format        string
	Quality       int
	Effort        int
	MaxSide       int
	MinSavings    float64
	MinBytes      int64
	SkipAnimated  bool
	Workers       int
	Poll          time.Duration
	DeleteGrace   time.Duration
	KeepOriginals bool
	HTTPAddr      string
	DryRun        bool
}

func DefaultQuality(format string) int {
	if format == "avif" {
		return 50
	}
	return 75
}

// DefaultWorkers leaves one core for rred (GOMAXPROCS honours cgroup CPU limits) and caps at 4 to keep
// peak memory under ~200 MB.
func DefaultWorkers() int {
	return min(4, max(1, runtime.GOMAXPROCS(0)-1))
}

// DefaultEffort 2 is ~45% faster than libwebp's 4 for <1% bigger files; AVIF keeps libvips' 4.
func DefaultEffort(format string) int {
	if format == "avif" {
		return 4
	}
	return 2
}

// FromEnv reads COMPRESS_* variables through getenv (os.Getenv in production).
func FromEnv(getenv func(string) string) (Config, error) {
	p := parser{getenv: getenv}
	c := Config{
		DataDir: p.str("COMPRESS_DATA_DIR", "/data"),
		Format:  strings.ToLower(p.str("COMPRESS_FORMAT", "webp")),
	}
	c.Quality = p.int("COMPRESS_QUALITY", DefaultQuality(c.Format))
	c.Effort = p.int("COMPRESS_EFFORT", DefaultEffort(c.Format))
	c.MaxSide = p.int("COMPRESS_MAX_SIDE", 1920)
	c.MinSavings = p.float("COMPRESS_MIN_SAVINGS", 0.10)
	c.MinBytes = int64(p.int("COMPRESS_MIN_BYTES", 20000))
	c.SkipAnimated = p.bool("COMPRESS_SKIP_ANIMATED", true)
	c.Workers = p.int("COMPRESS_WORKERS", DefaultWorkers())
	c.Poll = time.Duration(p.float("COMPRESS_POLL_S", 30) * float64(time.Second))
	c.DeleteGrace = time.Duration(p.float("COMPRESS_DELETE_GRACE_S", 300) * float64(time.Second))
	c.KeepOriginals = p.bool("COMPRESS_KEEP_ORIGINALS", false)
	c.HTTPAddr = p.str("COMPRESS_HTTP", ":18767")
	c.DryRun = p.bool("COMPRESS_DRY_RUN", false)
	if p.err != nil {
		return c, p.err
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	switch {
	case c.Format != "webp" && c.Format != "avif":
		return fmt.Errorf("COMPRESS_FORMAT must be webp or avif, got %q", c.Format)
	case c.Quality < 1 || c.Quality > 100:
		return fmt.Errorf("COMPRESS_QUALITY must be 1..100, got %d", c.Quality)
	case c.Format == "webp" && (c.Effort < 0 || c.Effort > 6):
		return fmt.Errorf("COMPRESS_EFFORT must be 0..6 for webp, got %d", c.Effort)
	case c.Format == "avif" && (c.Effort < 0 || c.Effort > 9):
		return fmt.Errorf("COMPRESS_EFFORT must be 0..9 for avif, got %d", c.Effort)
	case c.MaxSide < 16:
		return fmt.Errorf("COMPRESS_MAX_SIDE must be >= 16, got %d", c.MaxSide)
	case c.MinSavings < 0 || c.MinSavings >= 1:
		return fmt.Errorf("COMPRESS_MIN_SAVINGS must be in [0, 1), got %g", c.MinSavings)
	case c.MinBytes < 0:
		return fmt.Errorf("COMPRESS_MIN_BYTES must be >= 0, got %d", c.MinBytes)
	case c.Workers < 1:
		return fmt.Errorf("COMPRESS_WORKERS must be >= 1, got %d", c.Workers)
	case c.Poll < time.Second:
		return fmt.Errorf("COMPRESS_POLL_S must be >= 1, got %s", c.Poll)
	case c.DeleteGrace < 0:
		return fmt.Errorf("COMPRESS_DELETE_GRACE_S must be >= 0, got %s", c.DeleteGrace)
	case c.DataDir == "":
		return fmt.Errorf("COMPRESS_DATA_DIR must not be empty")
	}
	return nil
}

// EncodeFingerprint covers every setting that decides whether an image ends up "skipped".
func (c Config) EncodeFingerprint() string {
	return fmt.Sprintf("format=%s quality=%d effort=%d max_side=%d min_savings=%g skip_animated=%t",
		c.Format, c.Quality, c.Effort, c.MaxSide, c.MinSavings, c.SkipAnimated)
}

func (c Config) RredDB() string        { return filepath.Join(c.DataDir, "rred.db") }
func (c Config) StateDB() string       { return filepath.Join(c.DataDir, "compress.db") }
func (c Config) MediaDir() string      { return filepath.Join(c.DataDir, "media") }
func (c Config) CompressedDir() string { return filepath.Join(c.DataDir, "media-compressed") }
func (c Config) OriginalsDir() string  { return filepath.Join(c.DataDir, "media-originals") }

type parser struct {
	getenv func(string) string
	err    error
}

func (p *parser) str(key, def string) string {
	if v, ok := p.lookup(key); ok {
		return v
	}
	return def
}

func (p *parser) lookup(key string) (string, bool) {
	v := strings.TrimSpace(p.getenv(key))
	return v, v != ""
}

func (p *parser) int(key string, def int) int {
	v, ok := p.lookup(key)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil && p.err == nil {
		p.err = fmt.Errorf("%s: not an integer: %q", key, v)
	}
	return n
}

func (p *parser) float(key string, def float64) float64 {
	v, ok := p.lookup(key)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil && p.err == nil {
		p.err = fmt.Errorf("%s: not a number: %q", key, v)
	}
	return f
}

func (p *parser) bool(key string, def bool) bool {
	v, ok := p.lookup(key)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(strings.ToLower(v))
	if err != nil && p.err == nil {
		p.err = fmt.Errorf("%s: not a boolean: %q", key, v)
	}
	return b
}
