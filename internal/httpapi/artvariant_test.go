package httpapi

import (
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestImage(t *testing.T, path string, img image.Image, encode func(io.Writer, image.Image) error) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := encode(f, img); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func encodeJPEG(w io.Writer, img image.Image) error { return jpeg.Encode(w, img, nil) }

func artSize(t *testing.T, popcornDir, full, query string) (int, int) {
	t.Helper()
	rec := httptest.NewRecorder()
	serveArtwork(rec, httptest.NewRequest(http.MethodGet, "/art?v=1"+query, nil), popcornDir, full)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	cfg, _, err := image.DecodeConfig(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Width, cfg.Height
}

func TestServeArtworkVariants(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, ".popcorn")
	full := filepath.Join(dir, "poster.jpg")
	writeTestImage(t, full, image.NewRGBA(image.Rect(0, 0, 780, 1170)), encodeJPEG)

	if w, h := artSize(t, cache, full, "&w=240"); w != 240 || h != 360 {
		t.Fatalf("w=240 served %dx%d", w, h)
	}
	if made, _ := filepath.Glob(filepath.Join(cache, "cache", "artwork", "*")); len(made) != 1 {
		t.Fatalf("cached variants = %v", made)
	}
	for _, q := range []string{"", "&w=123", "&w=780"} {
		if w, _ := artSize(t, cache, full, q); w != 780 {
			t.Errorf("%q served width %d, want the original", q, w)
		}
	}

	// A replaced picture replaces the variant.
	writeTestImage(t, full, image.NewRGBA(image.Rect(0, 0, 800, 800)), encodeJPEG)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(full, later, later); err != nil {
		t.Fatal(err)
	}
	if w, h := artSize(t, cache, full, "&w=240"); w != 240 || h != 240 {
		t.Fatalf("after replacement served %dx%d", w, h)
	}

	// Transparency survives: the original is served.
	logo := filepath.Join(dir, "logo.png")
	see := image.NewNRGBA(image.Rect(0, 0, 600, 200))
	see.Set(0, 0, color.NRGBA{A: 10})
	writeTestImage(t, logo, see, png.Encode)
	if w, _ := artSize(t, cache, logo, "&w=240"); w != 600 {
		t.Errorf("transparent PNG served width %d", w)
	}
}
