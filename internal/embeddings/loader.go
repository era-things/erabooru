//go:build embeddings

package embed

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"era/booru/internal/config"
	"era/booru/internal/processing"
	tokenizer "github.com/sugarme/tokenizer"
	pretrained "github.com/sugarme/tokenizer/pretrained"
	ort "github.com/yalue/onnxruntime_go"
)

var (
	ortEnvMu     sync.Mutex
	ortEnvRefs   int
	ortEnvOwned  bool
)

func acquireORTEnvironment() error {
	ortEnvMu.Lock()
	defer ortEnvMu.Unlock()
	if !ort.IsInitialized() {
		if err := ort.InitializeEnvironment(); err != nil {
			return err
		}
		_ = ort.SetEnvironmentLogLevel(ort.LoggingLevelError)
		ortEnvOwned = true
	}
	ortEnvRefs++
	return nil
}

func releaseORTEnvironment() error {
	ortEnvMu.Lock()
	defer ortEnvMu.Unlock()
	if ortEnvRefs > 0 {
		ortEnvRefs--
	}
	if ortEnvRefs == 0 && ortEnvOwned && ort.IsInitialized() {
		ortEnvOwned = false
		return ort.DestroyEnvironment()
	}
	return nil
}

// Engine manages ONNX vision and text embedding sessions for one model directory.
type Engine struct {
	mu                 sync.RWMutex
	intraThreads       int
	ready              atomic.Bool
	envAcquired        bool
	dynSess            *ort.DynamicAdvancedSession
	outputName         string
	inputSpatialSize   atomic.Int64
	activeProfile      atomic.Pointer[Profile]
	textSess           *ort.DynamicAdvancedSession
	textOutputName     string
	textInputNames     []string
	textSequenceLength int
	textTokenizer      *tokenizer.Tokenizer
	pixelPool          sync.Pool
}

// NewEngine creates an uninitialized ONNX embedding engine.
func NewEngine(intraThreads int) *Engine {
	if intraThreads <= 0 {
		intraThreads = processing.ResourceThreads("ONNX_INTRA_THREADS", processing.DefaultInferenceThreads())
	}
	e := &Engine{intraThreads: intraThreads}
	e.inputSpatialSize.Store(defaultVisionInputSize)
	return e
}

func (*Engine) Available() bool           { return true }
func (e *Engine) Ready() bool             { return e != nil && e.ready.Load() }
func (e *Engine) InputSpatialSize() int   { return int(e.inputSpatialSize.Load()) }
func (e *Engine) ActiveProfile() Profile {
	if e == nil {
		return Profile{}
	}
	if p := e.activeProfile.Load(); p != nil {
		return *p
	}
	return Profile{}
}

// Initialize downloads/validates the model (unless MODEL_DIR is set) and loads it.
func (e *Engine) Initialize(ctx context.Context, cfg config.ModelConfig) error {
	modelDir := cfg.Dir
	var hashes map[string]string
	if modelDir == "" {
		var err error
		modelDir, hashes, err = EnsureModel(ctx, ModelOptionsFromConfig(cfg))
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.Load(modelDir, hashes)
}

// Load opens vision_model_fp16.onnx, text_model_fp16.onnx, and tokenizer.json from dir.
func (e *Engine) Load(dir string, precomputed ...map[string]string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ready.Load() {
		return nil
	}

	if err := acquireORTEnvironment(); err != nil {
		return err
	}
	e.envAcquired = true

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = e.closeLocked()
		}
	}()

	visionPath := filepath.Join(dir, "vision_model_fp16.onnx")
	inputs, outputs, err := ort.GetInputOutputInfo(visionPath)
	if err != nil {
		return fmt.Errorf("failed to inspect ONNX model outputs: %w", err)
	}
	if len(outputs) == 0 {
		return fmt.Errorf("vision model exposes no outputs")
	}

	availableNames := make([]string, 0, len(outputs))
	for _, out := range outputs {
		availableNames = append(availableNames, out.Name)
	}
	e.outputName = chooseFloatOutput(outputs,
		"pooler_output",
		"image_embeds",
		"image_features",
		"img_embeds",
		"embeddings",
	)
	if e.outputName == "" {
		e.outputName = chooseFloatOutput(outputs, availableNames...)
	}
	if e.outputName == "" {
		return fmt.Errorf("vision model exposes no float tensor outputs (available: %s)", strings.Join(availableNames, ", "))
	}

	sessionOpts, releaseSessionOpts := e.sessionOptionsWithCUDA()
	defer releaseSessionOpts()

	e.dynSess, err = ort.NewDynamicAdvancedSession(
		visionPath,
		[]string{"pixel_values"},
		[]string{e.outputName},
		sessionOpts,
	)
	if err != nil {
		return err
	}

	size := resolveSpatialSize(inputs)
	var probedDims int
	if size == 0 {
		size, err = resolveDynamicVisionSize(func(size int) error {
			vecs, runErr := e.runVisionModelBatch(make([]float32, 3*size*size), size, 1)
			if runErr == nil && len(vecs) > 0 {
				probedDims = len(vecs[0])
			}
			return runErr
		})
		if err != nil {
			return err
		}
	}
	e.inputSpatialSize.Store(int64(size))

	outputDims := outputEmbeddingDims(outputs, e.outputName)
	if outputDims <= 0 {
		outputDims = probedDims
	}
	if outputDims <= 0 {
		vecs, probeErr := e.runVisionModelBatch(make([]float32, 3*size*size), size, 1)
		if probeErr != nil {
			return fmt.Errorf("probe vision output dimensions: %w", probeErr)
		}
		if len(vecs) > 0 {
			outputDims = len(vecs[0])
		}
	}
	if outputDims <= 0 {
		return fmt.Errorf("vision model %q returned empty embedding", e.outputName)
	}

	tk, err := pretrained.FromFile(filepath.Join(dir, "tokenizer.json"))
	if err != nil {
		return err
	}
	e.textTokenizer = tk

	textPath := filepath.Join(dir, "text_model_fp16.onnx")
	textInputs, textOutputs, err := ort.GetInputOutputInfo(textPath)
	if err != nil {
		return fmt.Errorf("failed to inspect text model outputs: %w", err)
	}
	if len(textOutputs) == 0 {
		return fmt.Errorf("text model exposes no outputs")
	}

	e.textInputNames = make([]string, len(textInputs))
	seqLen := 0
	for i, in := range textInputs {
		e.textInputNames[i] = in.Name
		if len(in.Dimensions) > 1 {
			if v := int(in.Dimensions[len(in.Dimensions)-1]); v > seqLen {
				seqLen = v
			}
		}
	}
	if seqLen <= 0 {
		seqLen = 64
	}
	e.textSequenceLength = seqLen

	availableTextOutputs := make([]string, 0, len(textOutputs))
	for _, out := range textOutputs {
		availableTextOutputs = append(availableTextOutputs, out.Name)
	}
	e.textOutputName = chooseFloatOutput(textOutputs,
		"text_embeds", "text_features", "txt_embeds", "embeddings", "pooler_output",
	)
	if e.textOutputName == "" {
		e.textOutputName = chooseFloatOutput(textOutputs, availableTextOutputs...)
	}
	if e.textOutputName == "" {
		return fmt.Errorf("text model exposes no float tensor outputs (available: %s)", strings.Join(availableTextOutputs, ", "))
	}
	if textDims := outputEmbeddingDims(textOutputs, e.textOutputName); textDims > 0 && textDims != outputDims {
		return fmt.Errorf("vision output dimensions (%d) do not match text output dimensions (%d)", outputDims, textDims)
	}

	e.textSess, err = ort.NewDynamicAdvancedSession(
		textPath,
		e.textInputNames,
		[]string{e.textOutputName},
		sessionOpts,
	)
	if err != nil {
		return err
	}

	var hashes map[string]string
	if len(precomputed) > 0 {
		hashes = precomputed[0]
	}
	profile, err := buildProfile(dir, e.InputSpatialSize(), outputDims, hashes)
	if err != nil {
		return err
	}
	e.activeProfile.Store(&profile)
	e.ready.Store(true)
	cleanupOnErr = false
	return nil
}

func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closeLocked()
}

func (e *Engine) closeLocked() error {
	e.ready.Store(false)
	e.activeProfile.Store(nil)
	var err error
	if e.textSess != nil {
		err = e.textSess.Destroy()
		e.textSess = nil
	}
	if e.dynSess != nil {
		err = errors.Join(err, e.dynSess.Destroy())
		e.dynSess = nil
	}
	e.textTokenizer = nil
	if e.envAcquired {
		e.envAcquired = false
		err = errors.Join(err, releaseORTEnvironment())
	}
	return err
}

func (e *Engine) sessionOptionsWithCUDA() (*ort.SessionOptions, func()) {
	options, err := ort.NewSessionOptions()
	if err != nil {
		log.Printf("embeddings: CUDA execution provider unavailable (creating session options failed): %v; using CPU execution provider", err)
		return nil, func() {}
	}
	cleanup := func() {
		if destroyErr := options.Destroy(); destroyErr != nil {
			log.Printf("embeddings: warning: failed to release session options: %v", destroyErr)
		}
	}
	threads := e.intraThreads
	if threads <= 0 {
		threads = processing.ResourceThreads("ONNX_INTRA_THREADS", processing.DefaultInferenceThreads())
	}
	log.Printf("embeddings: ONNX intra-op threads=%d", threads)
	if err := options.SetIntraOpNumThreads(threads); err != nil {
		log.Printf("embeddings: unable to set intra-op threads: %v", err)
	}
	if err := options.SetInterOpNumThreads(1); err != nil {
		log.Printf("embeddings: unable to set inter-op threads: %v", err)
	}
	if err := options.SetGraphOptimizationLevel(ort.GraphOptimizationLevelEnableAll); err != nil {
		log.Printf("embeddings: unable to enable graph optimizations: %v", err)
	}

	cudaOpts, err := ort.NewCUDAProviderOptions()
	if err != nil {
		log.Printf("embeddings: CUDA execution provider unavailable (creating provider options failed): %v; using CPU execution provider", err)
		return options, cleanup
	}
	if err := options.AppendExecutionProviderCUDA(cudaOpts); err != nil {
		log.Printf("embeddings: CUDA execution provider unavailable (append failed): %v; using CPU execution provider", err)
		if destroyErr := cudaOpts.Destroy(); destroyErr != nil {
			log.Printf("embeddings: warning: failed to release CUDA provider options: %v", destroyErr)
		}
		return options, cleanup
	}
	if destroyErr := cudaOpts.Destroy(); destroyErr != nil {
		log.Printf("embeddings: warning: failed to release CUDA provider options: %v", destroyErr)
	}
	log.Printf("embeddings: using CUDA execution provider for ONNX Runtime sessions")
	return options, cleanup
}

func outputEmbeddingDims(outputs []ort.InputOutputInfo, name string) int {
	for _, output := range outputs {
		if output.Name != name || len(output.Dimensions) == 0 {
			continue
		}
		if dims := int(output.Dimensions[len(output.Dimensions)-1]); dims > 0 {
			return dims
		}
		return 0
	}
	return 0
}

func chooseFloatOutput(outputs []ort.InputOutputInfo, names ...string) string {
	for _, name := range names {
		for _, output := range outputs {
			if output.Name == name && output.OrtValueType == ort.ONNXTypeTensor && output.DataType == ort.TensorElementDataTypeFloat {
				return output.Name
			}
		}
	}
	return ""
}

func resolveSpatialSize(inputs []ort.InputOutputInfo) int {
	var fallback int
	for _, in := range inputs {
		size := spatialSize(in)
		if size == 0 {
			continue
		}
		if in.Name == "pixel_values" {
			return size
		}
		if fallback == 0 {
			fallback = size
		}
	}
	return fallback
}

func spatialSize(in ort.InputOutputInfo) int {
	if in.OrtValueType != ort.ONNXTypeTensor {
		return 0
	}
	if in.DataType != ort.TensorElementDataTypeFloat {
		return 0
	}
	if len(in.Dimensions) < 4 {
		return 0
	}
	h := in.Dimensions[len(in.Dimensions)-2]
	w := in.Dimensions[len(in.Dimensions)-1]
	if h <= 0 || w <= 0 || h != w {
		return 0
	}
	return int(h)
}
