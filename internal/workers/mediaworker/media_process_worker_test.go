package mediaworker

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"era/booru/internal/processing"
	"era/booru/internal/queue"
	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

func TestImagePreviewFromOriginal(t *testing.T) {
	for _, binary := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s unavailable", binary)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, test := range []struct {
		format        string
		width, height int
		write         func(io.Writer, image.Image) error
	}{
		{"jpeg", 20, 40, encodeRotatedJPEG},
		{"bmp", 40, 20, bmp.Encode},
		{"tiff", 40, 20, func(w io.Writer, img image.Image) error { return tiff.Encode(w, img, nil) }},
	} {
		t.Run(test.format, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "original")
			var encoded bytes.Buffer
			if err := test.write(&encoded, image.NewRGBA(image.Rect(0, 0, 40, 20))); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, encoded.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			format := processing.ImageFormatFromHeader(encoded.Bytes())
			item, preview, err := prepareImagePreview(ctx, src, format)
			if err != nil {
				t.Fatal(err)
			}
			if item.Format != test.format || item.Width != test.width || item.Height != test.height {
				t.Fatalf("unexpected metadata: %q %dx%d", item.Format, item.Width, item.Height)
			}
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(preview))
			if err != nil || cfg.Width*test.height != cfg.Height*test.width || max(cfg.Width, cfg.Height) > 512 {
				t.Fatalf("unexpected JPEG preview: %dx%d, %v", cfg.Width, cfg.Height, err)
			}
			if test.format == "bmp" && item.VipsPreview {
				t.Fatal("BMP did not use the fallback")
			}
			if item.VipsPreview && bytes.Contains(preview, []byte("Exif\x00\x00")) {
				t.Fatal("preview retained the original EXIF")
			}
		})
	}
}

func encodeRotatedJPEG(w io.Writer, img image.Image) error {
	var jpegFile bytes.Buffer
	if err := jpeg.Encode(&jpegFile, img, nil); err != nil {
		return err
	}
	// Insert an EXIF APP1 segment with orientation 6 directly after the SOI.
	exif := []byte("\xff\xe1\x00\x22Exif\x00\x00II\x2a\x00\x08\x00\x00\x00" +
		"\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00")
	data := jpegFile.Bytes()
	rotated := append(append(append([]byte(nil), data[:2]...), exif...), data[2:]...)
	_, err := w.Write(rotated)
	return err
}

func TestPreviewIgnoresLargerShortSecondaryTrack(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	src := filepath.Join(t.TempDir(), "multiple-tracks.mkv")
	args := []string{"-loglevel", "error", "-f", "lavfi", "-i", "color=c=red:s=32x32:r=2:d=4",
		"-f", "lavfi", "-i", "color=c=blue:s=34x34:r=2:d=0.5",
		"-map", "0:v", "-map", "1:v", "-c:v", "ffv1",
		"-disposition:v:0", "default", "-disposition:v:1", "default", src}
	if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("generate clip: %v: %s", err, out)
	}
	for _, seek := range []string{"", "2.000"} {
		cmd := exec.CommandContext(ctx, "ffmpeg", previewArgs(src, seek)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		if err != nil {
			t.Fatalf("preview at %q: %v: %s", seek, err, stderr.String())
		}
		img, err := jpeg.Decode(bytes.NewReader(output))
		if err != nil {
			t.Fatalf("preview at %q is not a JPEG: %v", seek, err)
		}
		r, _, b, _ := img.At(0, 0).RGBA()
		if r < 50000 || b > 10000 {
			t.Fatalf("preview at %q selected secondary track", seek)
		}
	}
}

func TestPreviewFromExternalFixtures(t *testing.T) {
	paths := filepath.SplitList(os.Getenv("TEST_VIDEO_FIXTURES"))
	if len(paths) == 0 {
		t.Skip("set TEST_VIDEO_FIXTURES to video paths")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, src := range paths {
		output, err := exec.CommandContext(ctx, "ffmpeg", previewArgs(src, "2.000")...).Output()
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if _, err := jpeg.Decode(bytes.NewReader(output)); err != nil {
			t.Fatalf("%s: invalid preview: %v", src, err)
		}
		t.Logf("%s: generated valid JPEG preview", filepath.Base(src))
	}
}

func TestDetectVideoFormat(t *testing.T) {
	mkvHeader := []byte("\x1a\x45\xdf\xa3\x8f\x42\x82\x88matroska\x42\x87\x81\x04webm")
	webmHeader := []byte("\x1a\x45\xdf\xa3\x8f\x42\x86\x81\x01\x42\x82\x84webm\x42\x87\x81\x02")
	movHeader := []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00qt  ")
	mp4Header := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp41")

	tests := []struct {
		formatName string
		header     []byte
		want       string
	}{
		{"matroska,webm", mkvHeader, "mkv"},
		{"matroska,webm", webmHeader, "webm"},
		{"mov,mp4,m4a,3gp,3g2,mj2", movHeader, "mov"},
		{"mov,mp4,m4a,3gp,3g2,mj2", mp4Header, "mp4"},
		{"avi", []byte("RIFF\x00\x00\x00\x00AVI "), "avi"},
	}
	for _, tc := range tests {
		if got := detectVideoFormat(tc.formatName, tc.header); got != tc.want {
			t.Errorf("detectVideoFormat(%q) = %q, want %q", tc.formatName, got, tc.want)
		}
	}
}

func TestHEIFFallbackPreservesTransientErrors(t *testing.T) {
	ctx := context.Background()
	missingBinErr := errors.New("ffprobe: exec: executable file not found")
	got := missingHEIFConverterError("heif", missingBinErr)
	if errors.Is(got, processing.ErrPermanentMedia) {
		t.Fatalf("transient error marked permanent: %v", got)
	}
	if retried := queue.CancelPermanentMediaError(got, "ingestion", "key"); retried != missingBinErr {
		t.Fatalf("transient HEIF fallback error should stay retryable, got %v", retried)
	}

	permanentDecodeErr := processing.PermanentMedia(errors.New("ffprobe could not decode an image frame"))
	got = missingHEIFConverterError("avif", permanentDecodeErr)
	if !errors.Is(got, processing.ErrPermanentMedia) {
		t.Fatalf("permanent HEIF error lost marker: %v", got)
	}
	if _, _, _, err := ingestImageWithHEIFConverter(ctx, filepath.Join(t.TempDir(), "missing.heif"), "heif", func() (string, error) {
		return "", exec.ErrNotFound
	}); err == nil || errors.Is(err, processing.ErrPermanentMedia) {
		t.Fatalf("transient HEIF fallback failure became permanent: %v", err)
	}
	if !processing.IsPermanentFFmpegStderr("Invalid data found when processing input") {
		t.Fatal("expected corrupt container stderr to be permanent")
	}
	for _, transient := range []string{
		"Input/output error",
		"/data/Unsupported/photo.heif: Permission denied",
		"Function not implemented",
	} {
		if processing.IsPermanentFFmpegStderr(transient) {
			t.Fatalf("transient stderr %q classified as permanent", transient)
		}
	}
}
