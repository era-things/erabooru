package processing

import "testing"

func TestImageFormatFromHeader(t *testing.T) {
	tests := []struct {
		name   string
		header []byte
		want   string
	}{
		{name: "jpeg", header: []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}, want: "jpeg"},
		{name: "png", header: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), want: "png"},
		{name: "gif89a", header: []byte("GIF89a\x01\x00\x01\x00"), want: "gif"},
		{name: "webp", header: []byte("RIFF\x24\x00\x00\x00WEBPVP8 "), want: "webp"},
		{name: "tiff-le", header: []byte{'I', 'I', 42, 0, 8, 0, 0, 0}, want: "tiff"},
		{name: "tiff-be", header: []byte{'M', 'M', 0, 42, 0, 0, 0, 8}, want: "tiff"},
		{name: "bmp", header: []byte{'B', 'M', 0, 0, 0, 0}, want: "bmp"},
		{name: "avif", header: []byte("\x00\x00\x00\x14ftypavif\x00\x00\x00\x00avif"), want: "avif"},
		{name: "heic", header: []byte("\x00\x00\x00\x14ftypheic\x00\x00\x00\x00heic"), want: "heif"},
		{name: "mif1-avif", header: []byte("\x00\x00\x00\x18ftypmif1\x00\x00\x00\x00mif1avif"), want: "avif"},
		{name: "brand-outside-box", header: []byte("\x00\x00\x00\x14ftypmif1\x00\x00\x00\x00mif1avif"), want: "heif"},
		{name: "mp4", header: []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")},
		{name: "mov", header: []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00qt  ")},
		{name: "ebml-mkv", header: []byte("\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01\x42\x82\x88matroska")},
		{name: "avi", header: []byte("RIFF\x24\x00\x00\x00AVI LIST")},
		{name: "invalid-text", header: []byte("lifecycle integration: invalid image 123")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ImageFormatFromHeader(tc.header); got != tc.want {
				t.Fatalf("ImageFormatFromHeader(%q) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}
