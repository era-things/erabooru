//go:build embeddings || vips

package processing

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func encodeTestRotatedJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{R: 200, G: 40, B: 20, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	// EXIF APP1 orientation=6 (90 deg CW).
	exif := []byte("\xff\xe1\x00\x22Exif\x00\x00II\x2a\x00\x08\x00\x00\x00" +
		"\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00")
	data := buf.Bytes()
	return append(append(append([]byte(nil), data[:2]...), exif...), data[2:]...)
}

func TestIngestImageWithVips(t *testing.T) {
	t.Run("small-rotated-jpeg", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "small.jpg")
		if err := os.WriteFile(p, encodeTestRotatedJPEG(t, 40, 20), 0600); err != nil {
			t.Fatal(err)
		}
		w, h, preview, err := IngestImageWithVips(p, 512)
		if err != nil {
			t.Fatal(err)
		}
		if w != 20 || h != 40 {
			t.Fatalf("got dimensions %dx%d, want 20x40", w, h)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(preview))
		if err != nil || cfg.Width != 20 || cfg.Height != 40 {
			t.Fatalf("unexpected preview %dx%d, err=%v", cfg.Width, cfg.Height, err)
		}
	})

	t.Run("large-jpeg-shrink-on-load", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "large.jpg")
		if err := os.WriteFile(p, encodeTestRotatedJPEG(t, 1024, 512), 0600); err != nil {
			t.Fatal(err)
		}
		w, h, preview, err := IngestImageWithVips(p, 512)
		if err != nil {
			t.Fatal(err)
		}
		if w != 512 || h != 1024 {
			t.Fatalf("got dimensions %dx%d, want 512x1024", w, h)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(preview))
		if err != nil || cfg.Width != 256 || cfg.Height != 512 {
			t.Fatalf("unexpected preview %dx%d, err=%v", cfg.Width, cfg.Height, err)
		}
	})

	t.Run("grayscale-png", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "gray.png")
		img := image.NewGray(image.Rect(0, 0, 16, 16))
		img.SetGray(0, 0, color.Gray{Y: 180})
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		w, h, preview, err := IngestImageWithVips(p, 512)
		if err != nil {
			t.Fatal(err)
		}
		if w != 16 || h != 16 || len(preview) == 0 {
			t.Fatalf("unexpected gray result %dx%d len=%d", w, h, len(preview))
		}
	})
}

func TestThumbnailSquareRGB24(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 32, 16))
	for y := range 16 {
		for x := range 32 {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw, err := ThumbnailSquareRGB24(buf.Bytes(), 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 3*8*8 {
		t.Fatalf("got %d bytes, want %d", len(raw), 3*8*8)
	}
	if raw[0] < 245 || raw[1] > 10 || raw[2] > 10 {
		t.Fatalf("unexpected pixel RGB: %v", raw[:3])
	}
}
