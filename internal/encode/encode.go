// Package encode wraps libvips: thumbnail-style resize, sRGB conversion and WebP/AVIF export.
package encode

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/davidbyttow/govips/v2/vips"
)

var ErrAnimated = errors.New("animated image")

type Options struct {
	Format       string // webp | avif
	Quality      int
	Effort       int
	MaxSide      int
	SkipAnimated bool
}

type Result struct {
	Data    []byte
	Width   int
	Height  int
	Mime    string
	Ext     string
	Elapsed time.Duration
}

// Startup configures libvips: one thread per operation and no operation cache, since parallelism comes
// from the worker pool and every file is touched once.
func Startup() error {
	vips.LoggingSettings(func(domain string, level vips.LogLevel, msg string) {
		if level <= vips.LogLevelWarning {
			slog.Warn("libvips", "domain", domain, "msg", msg)
		}
	}, vips.LogLevelWarning)
	return vips.Startup(&vips.Config{ConcurrencyLevel: 1, MaxCacheFiles: 0, MaxCacheMem: 0, MaxCacheSize: 0})
}

func Shutdown() { vips.Shutdown() }

func MimeExt(format string) (string, string) {
	if format == "avif" {
		return "image/avif", ".avif"
	}
	return "image/webp", ".webp"
}

// CheckFormat encodes a tiny image so a libvips/libheif build without the needed encoder fails at startup.
func CheckFormat(format string) error {
	img, err := vips.Black(16, 16)
	if err != nil {
		return err
	}
	defer img.Close()
	if err := export(img, Options{Format: format, Quality: 50, Effort: 4}, &Result{}); err != nil {
		if format == "avif" {
			return fmt.Errorf("AVIF encoding is unavailable in this libvips build (needs vips-heif and an AV1 "+
				"encoder such as libheif-aom; build the image with AVIF=true): %w", err)
		}
		return fmt.Errorf("%s encoding is unavailable: %w", format, err)
	}
	return nil
}

// WorthIt reports whether a re-encode saves at least minSavings of the original size.
func WorthIt(origBytes, newBytes int64, minSavings float64) bool {
	return float64(newBytes) <= float64(origBytes)*(1-minSavings)
}

// File re-encodes the image at path: EXIF auto-rotate, fit within MaxSide without upscaling, sRGB,
// metadata stripped, alpha kept.
func File(path string, o Options) (*Result, error) {
	start := time.Now()
	img, err := vips.NewThumbnailWithSizeFromFile(path, o.MaxSide, o.MaxSide, vips.InterestingNone, vips.SizeDown)
	if err != nil {
		return nil, fmt.Errorf("load: %w", err)
	}
	defer img.Close()
	if o.SkipAnimated && img.Pages() > 1 {
		return nil, ErrAnimated
	}
	switch img.Interpretation() {
	case vips.InterpretationSRGB, vips.InterpretationBW:
	default:
		// CMYK, 16-bit and other spaces; thumbnail already handled embedded ICC profiles.
		if err := img.ToColorSpace(vips.InterpretationSRGB); err != nil {
			return nil, fmt.Errorf("to sRGB: %w", err)
		}
	}
	r := &Result{}
	if err := export(img, o, r); err != nil {
		return nil, err
	}
	r.Elapsed = time.Since(start)
	return r, nil
}

// InputSize returns the stored (pre-rotation) dimensions of an image file.
func InputSize(path string) (int, int, error) {
	img, err := vips.NewImageFromFile(path)
	if err != nil {
		return 0, 0, err
	}
	defer img.Close()
	return img.Width(), img.Height(), nil
}

func export(img *vips.ImageRef, o Options, r *Result) error {
	var (
		data []byte
		err  error
	)
	switch o.Format {
	case "webp":
		p := vips.NewWebpExportParams()
		p.Quality, p.ReductionEffort, p.StripMetadata, p.Lossless = o.Quality, o.Effort, true, false
		data, _, err = img.ExportWebp(p)
	case "avif":
		p := vips.NewAvifExportParams()
		p.Quality, p.Effort, p.StripMetadata, p.Lossless, p.Bitdepth = o.Quality, o.Effort, true, false, 8
		data, _, err = img.ExportAvif(p)
	default:
		return fmt.Errorf("unknown format %q", o.Format)
	}
	if err != nil {
		return fmt.Errorf("export %s: %w", o.Format, err)
	}
	r.Data = data
	r.Width, r.Height = img.Width(), img.Height()
	r.Mime, r.Ext = MimeExt(o.Format)
	return nil
}
