package tagmodel

import (
	"context"
	"errors"
	"math"
	"testing"
)

func testUnitVector(x, y float32) []float32 {
	v := make([]float32, Dimensions)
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
	dot := params[Dimensions]
	for i, v := range x {
		dot += params[i] * float64(v) * scale
	}
	return dot
}

func TestDatasetFitSeparatesClasses(t *testing.T) {
	var d Dataset
	for i := range MinimumPositives {
		if err := d.Add(testUnitVector(1, float32(i)*0.02), Positive); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Add(testUnitVector(-1, 0), Rejection); err != nil {
		t.Fatal(err)
	}
	if err := d.Add(testUnitVector(0, 1), Unlabeled); err != nil {
		t.Fatal(err)
	}
	if !d.Eligible() {
		t.Fatalf("expected dataset to be eligible: counts=%v", d.Counts)
	}

	params, err := d.Fit(context.Background(), nil)
	if err != nil {
		t.Fatalf("Fit failed: %v", err)
	}
	if posScore := scoreExample(params, testUnitVector(1, 0)); posScore <= Margin {
		t.Fatalf("positive score = %v, want > %v", posScore, Margin)
	}
	if rejScore := scoreExample(params, testUnitVector(-1, 0)); rejScore >= -Margin {
		t.Fatalf("rejection score = %v, want < %v", rejScore, -Margin)
	}
}

func TestDatasetReservoirKeepsRejectionsAndBoundsMemory(t *testing.T) {
	var d Dataset
	totalPos := memoryRows + 128
	for i := range totalPos {
		if err := d.Add(testUnitVector(1, float32(i%5)*0.01), Positive); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Add(testUnitVector(-1, 0), Rejection); err != nil {
		t.Fatal(err)
	}
	if err := d.Add(testUnitVector(-0.8, 0.2), Unlabeled); err != nil {
		t.Fatal(err)
	}

	if got := len(d.posIdx); got != memoryRows {
		t.Fatalf("len(d.posIdx) = %d, want %d", got, memoryRows)
	}
	if d.Counts[Positive] != totalPos || d.Counts[Rejection] != 1 || d.Counts[Unlabeled] != 1 {
		t.Fatalf("unexpected counts: %v", d.Counts)
	}
	// Total stored rows must remain bounded while preserving all rejections and unlabeled rows.
	if got := len(d.rows); got != memoryRows+2 {
		t.Fatalf("len(d.rows) = %d, want %d", got, memoryRows+2)
	}

	params, err := d.Fit(context.Background(), nil)
	if err != nil {
		t.Fatalf("Fit failed: %v", err)
	}
	if posScore := scoreExample(params, testUnitVector(1, 0)); posScore <= Margin {
		t.Fatalf("positive score = %v, want > %v", posScore, Margin)
	}
	if rejScore := scoreExample(params, testUnitVector(-1, 0)); rejScore >= 0 {
		t.Fatalf("rejection score = %v, want < 0", rejScore)
	}
}

func TestDatasetFitHonorsContextCancel(t *testing.T) {
	var d Dataset
	for i := range MinimumPositives {
		_ = d.Add(testUnitVector(1, float32(i)*0.01), Positive)
	}
	_ = d.Add(testUnitVector(-1, 0), Rejection)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.Fit(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fit error = %v, want context.Canceled", err)
	}
}
