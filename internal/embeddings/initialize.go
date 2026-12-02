package embed

import (
	"errors"

	"era/booru/internal/processing"
)

var ErrInitializing = errors.New("embedding model is initializing")

// PrepareImage crops and resizes an encoded image buffer for vision inference.
func PrepareImage(buf []byte, S int) ([]byte, error) {
	return processing.ThumbnailSquareRGB24(buf, S)
}

// PrepareImageFile reads and crops an image file directly via libvips.
func PrepareImageFile(path string, S int) ([]byte, error) {
	return processing.ThumbnailSquareRGB24File(path, S)
}
