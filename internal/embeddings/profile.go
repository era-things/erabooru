package embed

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
)

// Profile identifies the model files and preprocessing contract used for imports.
type Profile struct {
	ID                 string `json:"id,omitempty"`
	Dimensions         int    `json:"dimensions"`
	ImageSize          int    `json:"image_size"`
	VisionSHA256       string `json:"vision_sha256"`
	TextSHA256         string `json:"text_sha256"`
	TokenizerSHA256    string `json:"tokenizer_sha256"`
	ImagePreprocessing string `json:"image_preprocessing"`
	VideoAggregation   string `json:"video_aggregation"`
}

var activeProfile atomic.Pointer[Profile]

const (
	ffmpegImagePreprocessing = "preview512-center-crop-srgb-black-alpha-rgb-minus1-plus1-v1"
	vipsImagePreprocessing   = "vips-preview512-downsize-center-crop-srgb-black-alpha-rgb-minus1-plus1-v2"
)

func ActiveProfile() Profile {
	if p := activeProfile.Load(); p != nil {
		return *p
	}
	return Profile{}
}

func loadProfile(dir string, size, dimensions int) error {
	if size <= 0 || dimensions <= 0 {
		return fmt.Errorf("invalid embedding profile dimensions: size=%d dimensions=%d", size, dimensions)
	}
	p := Profile{Dimensions: dimensions, ImageSize: size, ImagePreprocessing: vipsImagePreprocessing, VideoAggregation: "uniform-samples-5-8-12-16-letterbox-black-mean-l2-v1"}
	for _, file := range []struct {
		name        string
		destination *string
	}{
		{"vision_model_fp16.onnx", &p.VisionSHA256}, {"text_model_fp16.onnx", &p.TextSHA256}, {"tokenizer.json", &p.TokenizerSHA256},
	} {
		f, err := os.Open(filepath.Join(dir, file.name))
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		*file.destination = hex.EncodeToString(h.Sum(nil))
	}
	p = p.ForImageSize(size)
	activeProfile.Store(&p)
	return nil
}

// CompatibleIDs returns every embedding profile identifier produced by this
// model's weights and output space, spanning image preview generators.
func (p Profile) CompatibleIDs() []string {
	if p.ID == "" {
		return nil
	}
	alt := p.ForImagePreview(false).ID
	if alt == "" || alt == p.ID {
		return []string{p.ID}
	}
	return []string{p.ID, alt}
}

// ForImagePreview preserves provenance when an image uses an FFmpeg preview.
func (p Profile) ForImagePreview(vips bool) Profile {
	if vips || p.VisionSHA256 == "" || p.ImagePreprocessing == ffmpegImagePreprocessing {
		return p
	}
	p.ImagePreprocessing = ffmpegImagePreprocessing
	p.ID = ""
	return p.ForImageSize(p.ImageSize)
}

// ForImageSize fingerprints the model and its resolved image input size.
func (p Profile) ForImageSize(size int) Profile {
	if p.VisionSHA256 == "" || (p.ImageSize == size && p.ID != "") {
		return p
	}
	p.ImageSize = size
	p.ID = ""
	data, _ := json.Marshal(p) // Profile contains only strings and integers.
	hash := sha256.Sum256(data)
	p.ID = fmt.Sprintf("siglip2-%x", hash)
	return p
}
