package processing

import (
	"bytes"
	"encoding/binary"
	"errors"
)

var ErrVipsUnavailable = errors.New("libvips unavailable without the vips or embeddings build tag")

// ImageFormatFromHeader identifies supported raster containers by their leading bytes.
func ImageFormatFromHeader(header []byte) string {
	switch {
	case bytes.HasPrefix(header, []byte("\xff\xd8\xff")):
		return "jpeg"
	case bytes.HasPrefix(header, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(header, []byte("GIF87a")) || bytes.HasPrefix(header, []byte("GIF89a")):
		return "gif"
	case len(header) >= 12 && bytes.Equal(header[0:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP")):
		return "webp"
	case bytes.HasPrefix(header, []byte("BM")):
		return "bmp"
	case bytes.HasPrefix(header, []byte("II\x2a\x00")), bytes.HasPrefix(header, []byte("MM\x00\x2a")),
		bytes.HasPrefix(header, []byte("II\x2b\x00")), bytes.HasPrefix(header, []byte("MM\x00\x2b")):
		return "tiff"
	default:
		return heifImageFormat(header)
	}
}

func heifImageFormat(header []byte) string {
	if len(header) < 12 || !bytes.Equal(header[4:8], []byte("ftyp")) {
		return ""
	}
	size := binary.BigEndian.Uint32(header[:4])
	if size < 16 {
		return ""
	}
	switch string(header[8:12]) {
	case "avif", "avis":
		return "avif"
	case "heic", "heix", "hevc", "hevx", "heim", "heis", "hevm", "hevs":
		return "heif"
	case "mif1", "msf1", "miaf":
		box := header[:min(int64(size), int64(len(header)))]
		for offset := 16; offset+4 <= len(box); offset += 4 {
			switch string(box[offset : offset+4]) {
			case "avif", "avis":
				return "avif"
			}
		}
		return "heif"
	default:
		return ""
	}
}
