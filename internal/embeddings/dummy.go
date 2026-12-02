//go:build !embeddings

package embed

import (
	"context"

	"era/booru/internal/config"
)

// Engine is a disabled embedding stub when compiled without the embeddings tag.
type Engine struct{}

func NewEngine(int) *Engine { return &Engine{} }

func (*Engine) Available() bool                                   { return false }
func (*Engine) Ready() bool                                       { return true }
func (*Engine) Initialize(context.Context, config.ModelConfig) error { return nil }
func (*Engine) Load(string, ...map[string]string) error           { return nil }
func (*Engine) Close() error                                      { return nil }
func (*Engine) ActiveProfile() Profile                            { return Profile{} }
func (*Engine) InputSpatialSize() int                             { return 0 }
func (*Engine) NormalizeVisionFrame([]byte) ([]float32, error)    { return nil, nil }
func (*Engine) VisionEmbeddingsNormalized([][]float32) ([][]float32, error) {
	return nil, nil
}
func (*Engine) VisionEmbeddingsRGB24([][]byte) ([][]float32, error) { return nil, nil }
func (*Engine) TextEmbedding(string) ([]float32, error)             { return nil, nil }
