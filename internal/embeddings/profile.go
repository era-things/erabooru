package embed

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	canonicalImagePreprocessing = "preview512-center-crop-srgb-black-alpha-rgb-minus1-plus1-v1"
	legacyVipsPreprocessing     = "vips-preview512-downsize-center-crop-srgb-black-alpha-rgb-minus1-plus1-v2"
	canonicalVideoAggregation   = "uniform-samples-5-8-12-16-letterbox-black-mean-l2-v1"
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

func buildProfile(dir string, size, dimensions int, precomputed map[string]string) (Profile, error) {
	if size <= 0 || dimensions <= 0 {
		return Profile{}, fmt.Errorf("invalid embedding profile dimensions: size=%d dimensions=%d", size, dimensions)
	}
	p := Profile{
		Dimensions:         dimensions,
		ImageSize:          size,
		ImagePreprocessing: canonicalImagePreprocessing,
		VideoAggregation:   canonicalVideoAggregation,
	}
	for _, file := range []struct {
		name        string
		destination *string
	}{
		{"vision_model_fp16.onnx", &p.VisionSHA256},
		{"text_model_fp16.onnx", &p.TextSHA256},
		{"tokenizer.json", &p.TokenizerSHA256},
	} {
		if precomputed != nil && precomputed[file.name] != "" {
			*file.destination = precomputed[file.name]
			continue
		}
		sum, err := hashFileSHA256(filepath.Join(dir, file.name))
		if err != nil {
			return Profile{}, err
		}
		*file.destination = sum
	}
	return p.ForImageSize(size), nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ForImageSize fingerprints the model and its resolved image input size.
func (p Profile) ForImageSize(size int) Profile {
	if p.VisionSHA256 == "" || (p.ImageSize == size && p.ID != "") {
		return p
	}
	p.ImageSize = size
	p.ID = p.fingerprint("embed-")
	return p
}

// CompatibleIDs includes the v6 and v12 identifiers generated from the same model
// files, input shape and video aggregation contract.
func (p Profile) CompatibleIDs() []string {
	if p.ID == "" {
		return nil
	}
	if p.VisionSHA256 == "" || p.ImagePreprocessing != canonicalImagePreprocessing {
		return []string{p.ID}
	}
	ids := []string{p.ID, p.fingerprint("siglip2-")}
	p.ImagePreprocessing = legacyVipsPreprocessing
	return append(ids, p.fingerprint("siglip2-"))
}

func (p Profile) fingerprint(prefix string) string {
	p.ID = ""
	data, _ := json.Marshal(p) // Profile contains only strings and integers.
	hash := sha256.Sum256(data)
	return fmt.Sprintf("%s%x", prefix, hash)
}
