package tagmodel

import (
	"context"
	"errors"
	"math"
	"testing"
)

func testUnitVector(dims int, x, y float32) []float32 {
	v := make([]float32, dims)
	v[0] = x
	v[1] = y
	return v
}

func scoreExample(params []float64, x []float32) float64 {
	var norm float64
	for _, v := range x {
		norm += float64(v) * float64(v)
	}
	scale := 1 / math.Sqrt(norm)
	dims := len(x)
	dot := params[dims]
	for i, v := range x {
		dot += params[i] * float64(v) * scale
	}
	return dot
}

func TestDatasetFitSeparatesClasses(t *testing.T) {
	for _, dims := range []int{4, 1152} {
		var d Dataset
		for i := range MinimumPositives {
			if err := d.Add(testUnitVector(dims, 1, float32(i)*0.02), Positive); err != nil {
				t.Fatal(err)
			}
		}
		// Mismatched dimensions must be ignored without corrupting the dataset width.
		if err := d.Add([]float32{1, 0}, Rejection); err != nil {
			t.Fatal(err)
		}
		if err := d.Add(testUnitVector(dims, -1, 0), Rejection); err != nil {
			t.Fatal(err)
		}
		if err := d.Add(testUnitVector(dims, 0, 1), Unlabeled); err != nil {
			t.Fatal(err)
		}
		if d.Dimensions() != dims || !d.Eligible() {
			t.Fatalf("dims=%d: expected dataset to be eligible: gotDims=%d counts=%v", dims, d.Dimensions(), d.Counts)
		}

		// Mismatched warm-start lengths must reset safely instead of failing.
		params, err := d.Fit(context.Background(), make([]float64, dims+5))
		if err != nil {
			t.Fatalf("Fit(%d) failed: %v", dims, err)
		}
		if len(params) != dims+1 {
			t.Fatalf("len(params) = %d, want %d", len(params), dims+1)
		}
		if posScore := scoreExample(params, testUnitVector(dims, 1, 0)); posScore <= Margin {
			t.Fatalf("positive score = %v, want > %v", posScore, Margin)
		}
		if rejScore := scoreExample(params, testUnitVector(dims, -1, 0)); rejScore >= -Margin {
			t.Fatalf("rejection score = %v, want < %v", rejScore, -Margin)
		}
	}
}

func TestDatasetReservoirKeepsRejectionsAndBoundsMemory(t *testing.T) {
	const dims = 8
	var d Dataset
	totalPos := memoryRows + 128
	for i := range totalPos {
		if err := d.Add(testUnitVector(dims, 1, float32(i%5)*0.01), Positive); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Add(testUnitVector(dims, -1, 0), Rejection); err != nil {
		t.Fatal(err)
	}
	if err := d.Add(testUnitVector(dims, -0.8, 0.2), Unlabeled); err != nil {
		t.Fatal(err)
	}

	if got := len(d.posIdx); got != memoryRows {
		t.Fatalf("len(d.posIdx) = %d, want %d", got, memoryRows)
	}
	if d.Counts[Positive] != totalPos || d.Counts[Rejection] != 1 || d.Counts[Unlabeled] != 1 {
		t.Fatalf("unexpected counts: %v", d.Counts)
	}
	// Total stored rows must remain bounded while preserving all rejections and unlabeled rows.
	if got := len(d.sources); got != memoryRows+2 {
		t.Fatalf("len(d.sources) = %d, want %d", got, memoryRows+2)
	}

	params, err := d.Fit(context.Background(), nil)
	if err != nil {
		t.Fatalf("Fit failed: %v", err)
	}
	if posScore := scoreExample(params, testUnitVector(dims, 1, 0)); posScore <= Margin {
		t.Fatalf("positive score = %v, want > %v", posScore, Margin)
	}
	if rejScore := scoreExample(params, testUnitVector(dims, -1, 0)); rejScore >= 0 {
		t.Fatalf("rejection score = %v, want < 0", rejScore)
	}
}

func TestDatasetFitHonorsContextCancel(t *testing.T) {
	var d Dataset
	for i := range MinimumPositives {
		_ = d.Add(testUnitVector(8, 1, float32(i)*0.01), Positive)
	}
	_ = d.Add(testUnitVector(8, -1, 0), Rejection)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.Fit(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fit error = %v, want context.Canceled", err)
	}
}
