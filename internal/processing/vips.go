//go:build embeddings || vips

package processing

import (
	"fmt"
	"strings"
	"sync"

	"github.com/cshum/vipsgen/vips"
)

func wrapVipsError(operation string, err error) error {
	if err == nil {
		return nil
	}
	wrapped := fmt.Errorf("%s: %w", operation, err)
	msg := err.Error()
	if strings.Contains(msg, "Corrupt JPEG data") || strings.Contains(msg, "VipsJpeg") {
		return PermanentMedia(wrapped)
	}
	return wrapped
}

var vipsOnce sync.Once

func ensureVips() {
	vipsOnce.Do(func() {
		vips.Startup(&vips.Config{
			ConcurrencyLevel: VipsConcurrency(),
			VectorEnabled:    true,
		})
	})
}

// prepareVipsSRGB normalizes colorspace, alpha, RGB layout and band format.
// The thumbnail loader has already applied orientation.
func prepareVipsSRGB(img *vips.Image) (*vips.Image, error) {
	if err := img.Colourspace(vips.InterpretationSrgb, nil); err != nil {
		img.Close()
		return nil, fmt.Errorf("vips colourspace: %w", err)
	}
	if img.HasAlpha() {
		if err := img.Flatten(&vips.FlattenOptions{Background: []float64{0, 0, 0}}); err != nil {
			img.Close()
			return nil, fmt.Errorf("vips flatten: %w", err)
		}
	}
	bands := img.Bands()
	switch {
	case bands > 3:
		if err := img.ExtractBand(0, &vips.ExtractBandOptions{N: 3}); err != nil {
			img.Close()
			return nil, fmt.Errorf("vips extract band: %w", err)
		}
		bands = img.Bands()
	case bands < 3:
		bandImages := make([]*vips.Image, 0, 3)
		for bands < 3 {
			dup, dupErr := img.Copy(nil)
			if dupErr != nil {
				for _, im := range bandImages {
					im.Close()
				}
				img.Close()
				return nil, fmt.Errorf("vips duplicate band: %w", dupErr)
			}
			bandImages = append(bandImages, dup)
			bands++
		}
		joined, joinErr := vips.NewBandjoin(append([]*vips.Image{img}, bandImages...))
		for _, im := range bandImages {
			im.Close()
		}
		img.Close()
		if joinErr != nil {
			return nil, fmt.Errorf("vips bandjoin: %w", joinErr)
		}
		img = joined
		bands = img.Bands()
	}
	if bands != 3 {
		img.Close()
		return nil, fmt.Errorf("unexpected band count %d", bands)
	}
	if img.BandFormat() != vips.BandFormatUchar {
		if err := img.Cast(vips.BandFormatUchar, nil); err != nil {
			img.Close()
			return nil, fmt.Errorf("vips cast: %w", err)
		}
	}
	return img, nil
}

// IngestImageWithVips reads oriented dimensions and makes a shrink-on-load JPEG preview.
func IngestImageWithVips(srcPath string, previewMaxDim int) (width, height int, preview []byte, err error) {
	ensureVips()
	orig, err := vips.NewImageFromFile(srcPath, nil)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("vips image header: %w", err)
	}
	width, height = orig.Width(), orig.Height()
	if orientation := orig.Orientation(); orientation >= 5 && orientation <= 8 {
		width, height = height, width
	}
	orig.Close()

	thumb, err := vips.NewThumbnail(srcPath, previewMaxDim, &vips.ThumbnailOptions{
		Height: previewMaxDim,
		Size:   vips.SizeDown,
		FailOn: vips.FailOnError,
	})
	if err != nil {
		return 0, 0, nil, wrapVipsError("vips preview thumbnail", err)
	}
	rgb, err := prepareVipsSRGB(thumb)
	if err != nil {
		return 0, 0, nil, err
	}
	defer rgb.Close()

	preview, err = rgb.JpegsaveBuffer(&vips.JpegsaveBufferOptions{
		Q:              82,
		OptimizeCoding: true,
		Keep:           vips.KeepIcc,
	})
	if err != nil {
		return 0, 0, nil, fmt.Errorf("vips jpeg preview save: %w", err)
	}
	return width, height, preview, nil
}

func finalizeSquareRGB24(img *vips.Image, size int) ([]byte, error) {
	rgb, err := prepareVipsSRGB(img)
	if err != nil {
		return nil, err
	}
	defer rgb.Close()
	if rgb.Width() != size || rgb.Height() != size {
		return nil, PermanentMedia(fmt.Errorf("unexpected thumbnail size %dx%d (expected %d)", rgb.Width(), rgb.Height(), size))
	}
	raw, err := rgb.RawsaveBuffer(nil)
	if err != nil {
		return nil, fmt.Errorf("vips rawsave: %w", err)
	}
	return raw, nil
}

// ThumbnailSquareRGB24 crops and resizes an encoded image buffer to size x size RGB24.
func ThumbnailSquareRGB24(buf []byte, size int) ([]byte, error) {
	ensureVips()
	if size <= 0 {
		return nil, PermanentMedia(fmt.Errorf("invalid vision input size %d", size))
	}
	img, err := vips.NewThumbnailBuffer(buf, size, &vips.ThumbnailBufferOptions{
		Height: size,
		Size:   vips.SizeBoth,
		Crop:   vips.InterestingCentre,
		FailOn: vips.FailOnError,
	})
	if err != nil {
		return nil, wrapVipsError("vips thumbnail", err)
	}
	return finalizeSquareRGB24(img, size)
}

// ThumbnailSquareRGB24File crops and resizes an image file directly via libvips
// shrink-on-load without reading encoded bytes into Go first.
func ThumbnailSquareRGB24File(path string, size int) ([]byte, error) {
	ensureVips()
	if size <= 0 {
		return nil, PermanentMedia(fmt.Errorf("invalid vision input size %d", size))
	}
	img, err := vips.NewThumbnail(path, size, &vips.ThumbnailOptions{
		Height: size,
		Size:   vips.SizeBoth,
		Crop:   vips.InterestingCentre,
		FailOn: vips.FailOnError,
	})
	if err != nil {
		return nil, wrapVipsError("vips thumbnail", err)
	}
	return finalizeSquareRGB24(img, size)
}
