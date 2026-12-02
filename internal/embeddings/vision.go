//go:build embeddings

package embed

import (
	"era/booru/internal/processing"
	"fmt"
	"math"

	ort "github.com/yalue/onnxruntime_go"
)

var rgbNormLUT = func() [256]float32 {
	var lut [256]float32
	for i := range lut {
		lut[i] = (float32(i)/255 - .5) / .5
	}
	return lut
}()

func l2(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return
	}
	scale := float32(1.0 / math.Sqrt(sum))
	for i := range v {
		v[i] *= scale
	}
}

// VisionEmbeddingsRGB24 embeds frames prepared at the model's resolved input size.
func VisionEmbeddingsRGB24(frames [][]byte) ([][]float32, error) {
	if !Ready() {
		return nil, ErrInitializing
	}
	normalized := make([][]float32, len(frames))
	for i, frame := range frames {
		tensor, err := NormalizeVisionFrame(frame)
		if err != nil {
			return nil, err
		}
		normalized[i] = tensor
	}
	return VisionEmbeddingsNormalized(normalized)
}

// NormalizeVisionFrame converts an RGB24 frame into a planar model tensor outside inference admission.
func NormalizeVisionFrame(raw []byte) ([]float32, error) {
	if !Ready() {
		return nil, ErrInitializing
	}
	return normalizeRGB24(raw, InputSpatialSize())
}

// VisionEmbeddingsNormalized runs the vision model over pre-normalized CHW float32 frames.
func VisionEmbeddingsNormalized(frames [][]float32) ([][]float32, error) {
	if !Ready() {
		return nil, ErrInitializing
	}
	modelMu.RLock()
	defer modelMu.RUnlock()
	if !Ready() {
		return nil, ErrInitializing
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("vision embedding batch is empty")
	}
	size := InputSpatialSize()
	if size <= 0 {
		return nil, processing.PermanentMedia(fmt.Errorf("invalid vision input size %d", size))
	}
	frameElems := 3 * size * size
	pixels := make([]float32, len(frames)*frameElems)
	for i, frame := range frames {
		if len(frame) != frameElems {
			return nil, processing.PermanentMedia(fmt.Errorf("unexpected normalized tensor length %d (expected %d)", len(frame), frameElems))
		}
		copy(pixels[i*frameElems:(i+1)*frameElems], frame)
	}
	return runVisionModelBatch(pixels, size, len(frames))
}

// PrepareImage performs the existing model preprocessing outside inference admission.
func PrepareImage(buf []byte, S int) ([]byte, error) {
	return processing.ThumbnailSquareRGB24(buf, S)
}

// PrepareImageFile reads and crops an image file directly via libvips.
func PrepareImageFile(path string, S int) ([]byte, error) {
	return processing.ThumbnailSquareRGB24File(path, S)
}

func writeNormalizedRGB24(dst []float32, raw []byte, S int) error {
	if S <= 0 {
		return processing.PermanentMedia(fmt.Errorf("invalid vision input size %d", S))
	}
	expected := 3 * S * S
	if len(raw) != expected || len(dst) != expected {
		return processing.PermanentMedia(fmt.Errorf("unexpected raw buffer length %d (expected %d)", len(raw), expected))
	}

	planeSize := S * S
	planeG := dst[planeSize : 2*planeSize]
	planeB := dst[2*planeSize : expected]
	for i := 0; i < planeSize; i++ {
		base := i * 3
		dst[i] = rgbNormLUT[raw[base]]
		planeG[i] = rgbNormLUT[raw[base+1]]
		planeB[i] = rgbNormLUT[raw[base+2]]
	}
	return nil
}

func normalizeRGB24(raw []byte, S int) ([]float32, error) {
	if S <= 0 {
		return nil, processing.PermanentMedia(fmt.Errorf("invalid vision input size %d", S))
	}
	pix := make([]float32, 3*S*S)
	if err := writeNormalizedRGB24(pix, raw, S); err != nil {
		return nil, err
	}
	return pix, nil
}

func runVisionModelBatch(pix []float32, S, batch int) ([][]float32, error) {
	if S <= 0 {
		return nil, processing.PermanentMedia(fmt.Errorf("invalid vision input size %d", S))
	}
	if batch <= 0 || len(pix) != batch*3*S*S {
		return nil, fmt.Errorf("unexpected tensor length %d for batch %d", len(pix), batch)
	}

	in, err := ort.NewTensor[float32](ort.NewShape(int64(batch), 3, int64(S), int64(S)), pix)
	if err != nil {
		return nil, err
	}
	defer in.Destroy()

	sess := dynSess
	if sess == nil {
		return nil, fmt.Errorf("vision session not initialised")
	}

	outputs := []ort.Value{nil}
	if err := sess.Run(
		[]ort.Value{in},
		outputs,
	); err != nil {
		return nil, fmt.Errorf("failed to run ONNX model: %w", err)
	}

	out, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, fmt.Errorf("unexpected output tensor type %T", outputs[0])
	}
	defer out.Destroy()

	data := out.GetData()
	shape := out.GetShape()

	if len(shape) < 2 {
		return nil, fmt.Errorf("unexpected embedding rank %d", len(shape))
	}
	if int(shape[0]) != batch {
		return nil, fmt.Errorf("unexpected batch dimension %d", shape[0])
	}

	if len(shape) != 2 {
		return nil, fmt.Errorf("unsupported embedding rank %d", len(shape))
	}
	dim := int(shape[1])
	if len(data) != batch*dim {
		return nil, fmt.Errorf("embedding data length mismatch: got %d, expected %d", len(data), batch*dim)
	}
	vectors := make([][]float32, batch)
	for i := range vectors {
		vectors[i] = append([]float32(nil), data[i*dim:(i+1)*dim]...)
		l2(vectors[i])
	}
	return vectors, nil
}
