package tagmodel

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"

	"gonum.org/v1/gonum/blas"
	"gonum.org/v1/gonum/blas/blas32"
	"gonum.org/v1/gonum/floats"
)

const (
	// NegativePenaltyWeight scales the subtracted normalized rejection centroid.
	NegativePenaltyWeight = 0.5
	// UnmutedTopClassifierLimit guarantees up to 6 top trained-classifier tags stay visible even below Margin.
	UnmutedTopClassifierLimit = 6
	// LowEvidenceLimit caps the number of fallback centroid recommendations returned.
	LowEvidenceLimit = 10
)

var (
	// ErrInvalidTarget indicates a target embedding cannot be normalized for scoring.
	ErrInvalidTarget = errors.New("invalid target embedding")
)

// TagInput holds aggregate statistics and an optional trained classifier for one tag.
type TagInput struct {
	TagID         int64
	Name          string
	PositiveSum   []float32
	PositiveCount int64
	NegativeSum   []float32
	NegativeCount int64
	Weights       []float32
	Bias          float64
	ModelVersion  int
}

// QueryVector is a single unified linear scoring vector: score = dot(unitTarget, Vec) + Bias.
type QueryVector struct {
	Vec          []float64
	Bias         float64
	IsClassifier bool
}

// NormalizeToFloat64 returns an L2-normalized copy of v, or nil, false if v is empty, zero, or non-finite.
func NormalizeToFloat64(v []float32) ([]float64, bool) {
	if len(v) == 0 {
		return nil, false
	}
	out := make([]float64, len(v))
	var squared float64
	for i, val := range v {
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		out[i] = f
		squared += f * f
	}
	if squared == 0 || math.IsNaN(squared) || math.IsInf(squared, 0) {
		return nil, false
	}
	floats.Scale(1/math.Sqrt(squared), out)
	return out, true
}

func normalizeToFloat32(v []float32) ([]float32, bool) {
	if len(v) == 0 {
		return nil, false
	}
	out := make([]float32, len(v))
	var squared float64
	for _, val := range v {
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		squared += f * f
	}
	if squared == 0 || math.IsNaN(squared) || math.IsInf(squared, 0) {
		return nil, false
	}
	scale := 1 / math.Sqrt(squared)
	for i, val := range v {
		out[i] = float32(float64(val) * scale)
	}
	return out, true
}

func finiteFloat64Slice(v []float32) ([]float64, bool) {
	if len(v) == 0 {
		return nil, false
	}
	out := make([]float64, len(v))
	for i, val := range v {
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		out[i] = f
	}
	return out, true
}

// BuildQueryVector constructs a linear scoring vector from tag aggregates and an optional trained classifier.
// When centroidOnly is true, it builds only the normalized positive centroid with zero bias.
func BuildQueryVector(in TagInput, centroidOnly bool) (QueryVector, bool) {
	if !centroidOnly && in.PositiveCount >= MinimumPositives && len(in.Weights) > 0 && in.ModelVersion == Version {
		if w, ok := finiteFloat64Slice(in.Weights); ok && !math.IsNaN(in.Bias) && !math.IsInf(in.Bias, 0) {
			return QueryVector{Vec: w, Bias: in.Bias, IsClassifier: true}, true
		}
	}
	posUnit, ok := NormalizeToFloat64(in.PositiveSum)
	if !ok {
		return QueryVector{}, false
	}
	if !centroidOnly && in.NegativeCount > 0 && len(in.NegativeSum) == len(posUnit) {
		if negUnit, negOK := NormalizeToFloat64(in.NegativeSum); negOK {
			floats.AddScaled(posUnit, -NegativePenaltyWeight, negUnit)
		}
	}
	return QueryVector{Vec: posUnit, Bias: 0, IsClassifier: false}, true
}

// Score evaluates the linear model against an unnormalized target vector.
func (q QueryVector) Score(target []float32) (float64, bool) {
	if len(q.Vec) == 0 || len(target) != len(q.Vec) {
		return 0, false
	}
	xUnit, ok := NormalizeToFloat64(target)
	if !ok {
		return 0, false
	}
	return floats.Dot(xUnit, q.Vec) + q.Bias, true
}

// Float32UnitScaled returns a float32 query vector safe for pgvector/VectorStore
// alongside its scaled bias so `-dot(v, query) - bias` preserves score ordering.
func (q QueryVector) Float32UnitScaled() ([]float32, float64) {
	out := make([]float32, len(q.Vec))
	scale := 1.0
	bias := q.Bias
	if q.IsClassifier {
		if norm := floats.Norm(q.Vec, 2); norm > 0 && !math.IsNaN(norm) && !math.IsInf(norm, 0) {
			scale = 1 / norm
			bias = q.Bias / norm
		}
	}
	for i, v := range q.Vec {
		out[i] = float32(v * scale)
	}
	return out, bias
}

// ScoredTag holds one scored candidate recommendation returned by Scorer.Recommend.
type ScoredTag struct {
	Name     string
	Score    float64
	Examples int64
	Muted    bool
}

type scorerEntry struct {
	tagID         int64
	name          string
	positiveCount int64
	main          bool
}

// Scorer evaluates all candidate tag models for one profile using a single float32 matrix multiply.
type Scorer struct {
	dims    int
	entries []scorerEntry
	weights []float32 // len(entries) x dims row-major
	biases  []float64
}

// NewScorer compiles candidate tag inputs into an immutable matrix scorer for one embedding dimension.
// If dims == 0, the dimension is inferred from the first usable model.
func NewScorer(dims int, tags []TagInput) *Scorer {
	entries := make([]scorerEntry, 0, len(tags))
	biases := make([]float64, 0, len(tags))
	var flat []float32

	for _, tag := range tags {
		if tag.Name == "" || tag.Name == "tagme" || tag.PositiveCount <= 0 {
			continue
		}
		qv, ok := BuildQueryVector(tag, false)
		if !ok {
			continue
		}
		if dims == 0 {
			dims = len(qv.Vec)
			flat = make([]float32, 0, len(tags)*dims)
		}
		if len(qv.Vec) != dims {
			continue
		}
		entries = append(entries, scorerEntry{
			tagID:         tag.TagID,
			name:          tag.Name,
			positiveCount: tag.PositiveCount,
			main:          qv.IsClassifier,
		})
		biases = append(biases, qv.Bias)
		for _, v := range qv.Vec {
			flat = append(flat, float32(v))
		}
	}

	return &Scorer{
		dims:    dims,
		entries: entries,
		weights: flat,
		biases:  biases,
	}
}

// Dimensions returns the embedding dimension expected by this scorer.
func (s *Scorer) Dimensions() int {
	if s == nil {
		return 0
	}
	return s.dims
}

// TagCount returns the number of compiled candidate tags in this scorer.
func (s *Scorer) TagCount() int {
	if s == nil {
		return 0
	}
	return len(s.entries)
}

// Recommend scores target against all compiled tags, skipping excludedTagIDs, and returns
// trained-classifier recommendations separately from centroid-based low-evidence recommendations.
func (s *Scorer) Recommend(target []float32, excludedTagIDs map[int64]struct{}) (recommended, lowEvidence []ScoredTag, err error) {
	if s == nil || len(s.entries) == 0 {
		return nil, nil, nil
	}
	if len(target) != s.dims {
		return nil, nil, fmt.Errorf("target vector has %d dimensions, want %d", len(target), s.dims)
	}
	xUnit, ok := normalizeToFloat32(target)
	if !ok {
		return nil, nil, ErrInvalidTarget
	}

	scores := make([]float32, len(s.entries))
	blas32.Gemv(
		blas.NoTrans,
		1,
		blas32.General{Rows: len(s.entries), Cols: s.dims, Stride: s.dims, Data: s.weights},
		blas32.Vector{N: s.dims, Inc: 1, Data: xUnit},
		0,
		blas32.Vector{N: len(s.entries), Inc: 1, Data: scores},
	)

	for i, entry := range s.entries {
		if _, excluded := excludedTagIDs[entry.tagID]; excluded {
			continue
		}
		score := float64(scores[i]) + s.biases[i]
		if math.IsNaN(score) || math.IsInf(score, 0) {
			continue
		}
		if !entry.main && score <= 0 {
			continue
		}
		item := ScoredTag{
			Name:     entry.name,
			Score:    score,
			Examples: entry.positiveCount,
			Muted:    entry.main && score < Margin,
		}
		if entry.main {
			recommended = append(recommended, item)
		} else {
			lowEvidence = append(lowEvidence, item)
		}
	}

	sortScored := func(a, b ScoredTag) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.Name, b.Name))
	}
	slices.SortFunc(recommended, sortScored)
	slices.SortFunc(lowEvidence, sortScored)

	if len(recommended) > UnmutedTopClassifierLimit {
		keep := UnmutedTopClassifierLimit
		for keep < len(recommended) && recommended[keep].Score >= Margin {
			keep++
		}
		recommended = recommended[:keep]
	}
	if len(lowEvidence) > LowEvidenceLimit {
		lowEvidence = lowEvidence[:LowEvidenceLimit]
	}
	return recommended, lowEvidence, nil
}
