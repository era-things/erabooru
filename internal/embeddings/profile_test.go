package embed

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProfileIdentifiesWeightsAndPreprocessing(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"vision_model_fp16.onnx", "text_model_fp16.onnx", "tokenizer.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	first, err := buildProfile(dir, 224, 512, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first.ID, "embed-") || first.Dimensions != 512 || first.ImageSize != 224 {
		t.Fatalf("invalid profile: %+v", first)
	}
	if got := first.CompatibleIDs(); !slices.Equal(got, []string{first.ID, "siglip2-" + strings.TrimPrefix(first.ID, "embed-")}) {
		t.Fatalf("unexpected compatible IDs: %v", got)
	}
	again, err := buildProfile(dir, 224, 512, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Fatal("profile is not stable")
	}
	precomputed := map[string]string{
		"vision_model_fp16.onnx": first.VisionSHA256,
		"text_model_fp16.onnx":   first.TextSHA256,
		"tokenizer.json":         first.TokenizerSHA256,
	}
	fromCache, err := buildProfile(filepath.Join(dir, "nonexistent"), 224, 512, precomputed)
	if err != nil {
		t.Fatal(err)
	}
	if fromCache != first {
		t.Fatalf("precomputed hashes should produce identical profile: got %+v want %+v", fromCache, first)
	}
	resized, err := buildProfile(dir, 256, 512, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resized.ID == first.ID {
		t.Fatal("input dimensions not fingerprinted")
	}
	reDimmed, err := buildProfile(dir, 224, 1152, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reDimmed.ID == first.ID {
		t.Fatal("output dimensions not fingerprinted")
	}
	if err := os.WriteFile(filepath.Join(dir, "vision_model_fp16.onnx"), []byte("different model"), 0600); err != nil {
		t.Fatal(err)
	}
	reHashed, err := buildProfile(dir, 224, 512, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reHashed.ID == first.ID {
		t.Fatal("model weights not fingerprinted")
	}
}
