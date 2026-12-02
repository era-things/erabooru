package tagmodel

import (
	"fmt"
	"math"
	"testing"
)

func vecOfDim(dims int, x, y float32) []float32 {
	v := make([]float32, dims)
	v[0] = x
	v[1] = y
	return v
}

func TestBuildQueryVectorAndScore(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name         string
		in           TagInput
		centroidOnly bool
		target       []float32
		wantScore    float64
		wantOK       bool
		wantClass    bool
	}{
		{
			name: "normalized classifier",
			in: TagInput{
				PositiveCount: MinimumPositives,
				PositiveSum:   []float32{0, 0},
				Weights:       []float32{2, 0},
				Bias:          0.25,
				ModelVersion:  Version,
			},
			target:    []float32{3, 4},
			wantScore: 1.45,
			wantOK:    true,
			wantClass: true,
		},
		{
			name: "centroid without negatives",
			in: TagInput{
				PositiveCount: 1,
				PositiveSum:   []float32{2, 0},
			},
			target:    []float32{1, 0},
			wantScore: 1,
			wantOK:    true,
		},
		{
			name: "centroid with rejection penalty",
			in: TagInput{
				PositiveCount: 1,
				PositiveSum:   []float32{1, 0},
				NegativeCount: 1,
				NegativeSum:   []float32{1, 0},
			},
			target:    []float32{1, 0},
			wantScore: 0.5,
			wantOK:    true,
		},
		{
			name: "centroid with orthogonal negative",
			in: TagInput{
				PositiveCount: 1,
				PositiveSum:   []float32{1, 0},
				NegativeCount: 1,
				NegativeSum:   []float32{0, 1},
			},
			target:    []float32{1, 0},
			wantScore: 1,
			wantOK:    true,
		},
		{
			name: "centroid-only ignores classifier and negatives",
			in: TagInput{
				PositiveCount: MinimumPositives,
				PositiveSum:   []float32{1, 0},
				NegativeCount: 1,
				NegativeSum:   []float32{1, 0},
				Weights:       []float32{0, 5},
				Bias:          2,
				ModelVersion:  Version,
			},
			centroidOnly: true,
			target:       []float32{1, 0},
			wantScore:    1,
			wantOK:       true,
		},
		{
			name: "stale classifier falls back to centroid",
			in: TagInput{
				PositiveCount: MinimumPositives,
				PositiveSum:   []float32{1, 0},
				Weights:       []float32{0, 5},
				Bias:          2,
				ModelVersion:  Version + 1,
			},
			target:    []float32{1, 0},
			wantScore: 1,
			wantOK:    true,
		},
		{
			name: "no usable model",
			in: TagInput{
				PositiveCount: 1,
				PositiveSum:   []float32{0, 0},
			},
			target: []float32{1, 0},
			wantOK: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			qv, ok := BuildQueryVector(test.in, test.centroidOnly)
			if ok != test.wantOK {
				t.Fatalf("BuildQueryVector ok=%v, want=%v", ok, test.wantOK)
			}
			if !ok {
				return
			}
			if qv.IsClassifier != test.wantClass {
				t.Fatalf("IsClassifier=%v, want=%v", qv.IsClassifier, test.wantClass)
			}
			got, gotOK := qv.Score(test.target)
			if !gotOK || math.Abs(got-test.wantScore) > 1e-12 {
				t.Fatalf("score=%v (%v), want=%v", got, gotOK, test.wantScore)
			}
		})
	}
}

func TestFloat32UnitScaledClassifierNormalization(t *testing.T) {
	t.Parallel()

	qv, ok := BuildQueryVector(TagInput{
		PositiveCount: MinimumPositives,
		PositiveSum:   []float32{1, 0},
		Weights:       []float32{3, 4},
		Bias:          2.5,
		ModelVersion:  Version,
	}, false)
	if !ok {
		t.Fatal("expected valid classifier query vector")
	}
	vec32, bias := qv.Float32UnitScaled()
	if math.Abs(float64(vec32[0])-0.6) > 1e-6 || math.Abs(float64(vec32[1])-0.8) > 1e-6 || math.Abs(bias-0.5) > 1e-12 {
		t.Fatalf("unexpected scaled vector (%v, %v)", vec32, bias)
	}
}

func TestScorerRecommendMatrixAndCutoffs(t *testing.T) {
	t.Parallel()

	const dims = 128
	tags := []TagInput{
		{TagID: 1, Name: "tagme", PositiveCount: 50, PositiveSum: vecOfDim(dims, 1, 0)},
		{TagID: 2, Name: "applied", PositiveCount: 5, PositiveSum: vecOfDim(dims, 1, 0)},
		{TagID: 3, Name: "classifier-above", PositiveCount: MinimumPositives, PositiveSum: vecOfDim(dims, 1, 0), Weights: vecOfDim(dims, 2, 0), Bias: 0.2, ModelVersion: Version},
		{TagID: 4, Name: "mismatched-dim", PositiveCount: 5, PositiveSum: []float32{1, 0}},
	}
	for i := range 8 {
		tags = append(tags, TagInput{
			TagID:         int64(100 + i),
			Name:          fmt.Sprintf("muted-%02d", i),
			PositiveCount: MinimumPositives,
			PositiveSum:   vecOfDim(dims, 1, 0),
			Weights:       vecOfDim(dims, 0.01*float32(8-i), 0),
			Bias:          0,
			ModelVersion:  Version,
		})
	}
	for i := range 12 {
		tags = append(tags, TagInput{
			TagID:         int64(200 + i),
			Name:          fmt.Sprintf("low-%02d", i),
			PositiveCount: 3,
			PositiveSum:   vecOfDim(dims, float32(12-i), 1),
		})
	}
	tags = append(tags, TagInput{
		TagID:         300,
		Name:          "low-negative-score",
		PositiveCount: 3,
		PositiveSum:   vecOfDim(dims, -1, 0),
	})

	scorer := NewScorer(dims, tags)
	if scorer.Dimensions() != dims {
		t.Fatalf("dims=%d, want %d", scorer.Dimensions(), dims)
	}

	excluded := map[int64]struct{}{2: {}}
	rec, low, err := scorer.Recommend(vecOfDim(dims, 2, 0), excluded)
	if err != nil {
		t.Fatal(err)
	}
	// Expect 1 unmuted classifier-above + 5 top muted classifiers = 6 total (remaining 3 below Margin cut off).
	if len(rec) != UnmutedTopClassifierLimit {
		t.Fatalf("recommended len=%d, want %d (%+v)", len(rec), UnmutedTopClassifierLimit, rec)
	}
	if rec[0].Name != "classifier-above" || rec[0].Muted || math.Abs(rec[0].Score-2.2) > 1e-6 {
		t.Fatalf("unexpected first recommendation: %+v", rec[0])
	}
	if !rec[1].Muted || rec[1].Name != "muted-00" {
		t.Fatalf("unexpected muted recommendation: %+v", rec[1])
	}
	if len(low) != LowEvidenceLimit {
		t.Fatalf("low-evidence len=%d, want %d", len(low), LowEvidenceLimit)
	}
	if low[0].Name != "low-00" {
		t.Fatalf("expected highest cosine first, got %+v", low[0])
	}
	for _, entry := range append(append([]ScoredTag(nil), rec...), low...) {
		if entry.Name == "tagme" || entry.Name == "applied" || entry.Name == "low-negative-score" || entry.Name == "mismatched-dim" {
			t.Fatalf("unexpected entry returned: %+v", entry)
		}
	}

	if _, _, err := scorer.Recommend([]float32{1, 0}, nil); err == nil {
		t.Fatal("expected error for mismatched target dimension")
	}
	if _, _, err := scorer.Recommend(make([]float32, dims), nil); err == nil {
		t.Fatal("expected error for zero target vector")
	}
}
