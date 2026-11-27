package encode

import (
	"errors"
	"os"
	"testing"

	"github.com/davidbyttow/govips/v2/vips"
)

func TestMain(m *testing.M) {
	if err := Startup(); err != nil {
		panic(err)
	}
	code := m.Run()
	Shutdown()
	os.Exit(code)
}

func webp(side int) Options {
	return Options{Format: "webp", Quality: 75, Effort: 4, MaxSide: side, SkipAnimated: true}
}

func decode(t *testing.T, r *Result) *vips.ImageRef {
	t.Helper()
	img, err := vips.NewImageFromBuffer(r.Data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(img.Close)
	if img.Width() != r.Width || img.Height() != r.Height {
		t.Fatalf("reported %dx%d, file is %dx%d", r.Width, r.Height, img.Width(), img.Height())
	}
	return img
}

func TestResizeAndNoUpscale(t *testing.T) {
	r, err := File("../../testdata/large.jpg", webp(1000))
	if err != nil {
		t.Fatal(err)
	}
	if r.Width != 1000 || r.Height != 667 || r.Mime != "image/webp" || r.Ext != ".webp" {
		t.Fatalf("got %dx%d %s %s", r.Width, r.Height, r.Mime, r.Ext)
	}
	if decode(t, r).Format() != vips.ImageTypeWEBP {
		t.Fatal("not webp")
	}
	r, err = File("../../testdata/large.jpg", webp(4000))
	if err != nil {
		t.Fatal(err)
	}
	if r.Width != 2400 || r.Height != 1600 {
		t.Fatalf("upscaled to %dx%d", r.Width, r.Height)
	}
}

func TestExifRotation(t *testing.T) {
	// Stored 300x200 with Orientation=6 (90° clockwise): displayed portrait.
	r, err := File("../../testdata/exif-rotated.jpg", webp(1920))
	if err != nil {
		t.Fatal(err)
	}
	img := decode(t, r)
	if r.Width != 200 || r.Height != 300 {
		t.Fatalf("got %dx%d, want 200x300", r.Width, r.Height)
	}
	if o := img.Orientation(); o > 1 {
		t.Fatalf("orientation tag survived: %d", o)
	}
}

func TestAlphaKept(t *testing.T) {
	r, err := File("../../testdata/alpha.png", webp(1920))
	if err != nil {
		t.Fatal(err)
	}
	if !decode(t, r).HasAlpha() {
		t.Fatal("alpha lost")
	}
}

func TestAnimated(t *testing.T) {
	if _, err := File("../../testdata/animated.webp", webp(1920)); !errors.Is(err, ErrAnimated) {
		t.Fatalf("got %v, want ErrAnimated", err)
	}
	o := webp(1920)
	o.SkipAnimated = false
	r, err := File("../../testdata/animated.webp", o)
	if err != nil {
		t.Fatal(err)
	}
	if r.Width != 64 || r.Height != 64 {
		t.Fatalf("got %dx%d", r.Width, r.Height)
	}
}

func TestCMYKToSRGB(t *testing.T) {
	r, err := File("../../testdata/cmyk.jpg", webp(1920))
	if err != nil {
		t.Fatal(err)
	}
	img := decode(t, r)
	if img.Interpretation() != vips.InterpretationSRGB || img.Bands() != 3 {
		t.Fatalf("got %v with %d bands", img.Interpretation(), img.Bands())
	}
}

func TestAVIF(t *testing.T) {
	if err := CheckFormat("avif"); err != nil {
		t.Skipf("no AVIF encoder: %v", err)
	}
	o := webp(1000)
	o.Format, o.Quality = "avif", 50
	r, err := File("../../testdata/large.jpg", o)
	if err != nil {
		t.Fatal(err)
	}
	if r.Mime != "image/avif" || r.Ext != ".avif" || r.Width != 1000 {
		t.Fatalf("got %s %s %d", r.Mime, r.Ext, r.Width)
	}
}

func TestWorthIt(t *testing.T) {
	cases := []struct {
		orig, nw int64
		min      float64
		want     bool
	}{
		{1000, 900, 0.10, true},
		{1000, 901, 0.10, false},
		{1000, 1100, 0.10, false},
		{1000, 1000, 0, true},
		{1000, 100, 0.5, true},
	}
	for _, c := range cases {
		if got := WorthIt(c.orig, c.nw, c.min); got != c.want {
			t.Errorf("WorthIt(%d, %d, %g) = %v", c.orig, c.nw, c.min, got)
		}
	}
}
