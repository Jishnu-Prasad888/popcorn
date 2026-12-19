package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/Jishnu-Prasad888/popcorn/internal/safeimage"
	"golang.org/x/image/draw"
)

// artWidths are the widths artwork can be asked for with ?w=. The list is
// closed so that requests cannot fill the disk with arbitrary sizes.
var artWidths = map[int]bool{240: true, 360: true, 500: true, 780: true}

const artVariantQuality = 82

// artGate bounds how many variants are resized at once, which bounds the
// memory and CPU a freshly opened grid can take on a small machine.
var artGate = newThumbGate(2)

// serveArtwork serves the artwork file full, or a narrower cached copy of it
// when the request asks for one with ?w=. Anything that cannot be resized is
// served as it is.
func serveArtwork(w http.ResponseWriter, r *http.Request, popcornDir, full string) {
	width, _ := strconv.Atoi(r.URL.Query().Get("w"))
	if artWidths[width] {
		if p, ok := artVariant(r, popcornDir, full, width); ok {
			full = p
		}
	}
	serveImageFile(w, r, full)
}

// artVariant returns the path of full resized to width, making it if needed.
// A variant carries its source's modification time, which is how a replaced
// picture is noticed.
func artVariant(r *http.Request, popcornDir, full string, width int) (string, bool) {
	src, err := os.Stat(full)
	if err != nil || src.IsDir() {
		return "", false
	}
	sum := sha256.Sum256([]byte(full))
	dest := filepath.Join(popcornDir, "cache", "artwork",
		hex.EncodeToString(sum[:16])+"-"+strconv.Itoa(width)+".jpg")
	fresh := func() bool {
		st, err := os.Stat(dest)
		return err == nil && st.ModTime().Equal(src.ModTime())
	}
	if fresh() {
		return dest, true
	}

	f, err := os.Open(full)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	cfg, _, err := safeimage.DecodeConfig(f)
	if err != nil || cfg.Width <= width {
		return "", false
	}
	if _, err := f.Seek(0, 0); err != nil {
		return "", false
	}

	release, ok := artGate.acquire(r.Context())
	if !ok {
		return "", false
	}
	defer release()
	if fresh() { // made while we waited
		return dest, true
	}
	img, _, err := safeimage.Decode(f)
	if err != nil {
		return "", false
	}
	// JPEG has no transparency: leave see-through pictures alone.
	if o, ok := img.(interface{ Opaque() bool }); ok && !o.Opaque() {
		return "", false
	}
	b := img.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, width, max(1, b.Dy()*width/b.Dx())))
	draw.BiLinear.Scale(out, out.Bounds(), img, b, draw.Src, nil)
	if err := writeArtVariant(dest, out, src); err != nil {
		return "", false // read-only or full disk: serve the original
	}
	return dest, true
}

func writeArtVariant(dest string, img image.Image, src os.FileInfo) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), "*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op once renamed
	err = jpeg.Encode(tmp, img, &jpeg.Options{Quality: artVariantQuality})
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Chtimes(tmp.Name(), src.ModTime(), src.ModTime()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}
