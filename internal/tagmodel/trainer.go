// Package tagmodel fits a regularized binary classifier to one tag and profile.
package tagmodel

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"slices"

	"gonum.org/v1/gonum/floats"
	"gonum.org/v1/gonum/mat"
	"gonum.org/v1/gonum/optimize"
)

const (
	MinimumPositives = 10
	WeakLimit        = 256
	Version          = 1
	// Margin is measured in balanced-training logits. It is a provisional display cutoff.
	Margin         = 0.1
	regularization = 0.01
	memoryRows     = 8192
)

type Source uint8

const (
	Positive Source = iota
	Rejection
	Unlabeled
)

// Dataset retains all explicit rejections and weak contrast examples along with a
// bounded reservoir sample of positives in one contiguous row-major matrix.
type Dataset struct {
	dims    int
	data    []float64
	sources []Source
	posIdx  []int
	rng     *rand.Rand
	Counts  [3]int
}

// Dimensions returns the embedding width observed across added examples.
func (d *Dataset) Dimensions() int {
	return d.dims
}

func (d *Dataset) Add(x []float32, source Source) error {
	if len(x) == 0 || source > Unlabeled {
		return nil
	}
	if d.dims != 0 && len(x) != d.dims {
		return nil
	}
	var norm float64
	for _, v := range x {
		norm += float64(v) * float64(v)
	}
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil
	}
	if d.dims == 0 {
		d.dims = len(x)
	}
	scale := 1 / math.Sqrt(norm)
	if source == Positive && len(d.posIdx) >= memoryRows {
		if d.rng == nil {
			d.rng = rand.New(rand.NewPCG(1, 1))
		}
		if slot := d.rng.IntN(d.Counts[Positive] + 1); slot < memoryRows {
			offset := d.posIdx[slot] * d.dims
			dst := d.data[offset : offset+d.dims]
			for i, v := range x {
				dst[i] = float64(v) * scale
			}
		}
		d.Counts[source]++
		return nil
	}
	offset := len(d.data)
	d.data = slices.Grow(d.data, d.dims)[:offset+d.dims]
	dst := d.data[offset : offset+d.dims]
	for i, v := range x {
		dst[i] = float64(v) * scale
	}
	if source == Positive {
		d.posIdx = append(d.posIdx, len(d.sources))
	}
	d.sources = append(d.sources, source)
	d.Counts[source]++
	return nil
}

func (d *Dataset) Eligible() bool {
	return d.dims > 0 && d.Counts[Positive] >= MinimumPositives && d.Counts[Rejection]+d.Counts[Unlabeled] > 0
}

// Both sides have mass 0.5. Rejections have at least 4x the per-example
// influence of weak examples. The entire weak group receives at most the
// rejection group's mass when both exist.
func (d *Dataset) weights() [3]float64 {
	p, n, u := len(d.posIdx), d.Counts[Rejection], d.Counts[Unlabeled]
	weakMass := float64(u)
	if n > 0 {
		weakMass = min(weakMass, 4*float64(n))
	}
	denom := 4*float64(n) + weakMass
	w := [3]float64{0.5 / float64(p), 2 / denom, 0}
	if u > 0 {
		w[2] = 0.5 * weakMass / denom / float64(u)
	}
	return w
}

func (d *Dataset) lossAndGrad(ctx context.Context, xMat *mat.Dense, xtMat mat.Matrix, params []float64, classWeights [3]float64, scores, factors, grad []float64) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := len(d.sources)
	w := params[:d.dims]
	bias := params[d.dims]
	gradW := grad[:d.dims]

	mat.NewVecDense(n, scores).MulVec(xMat, mat.NewVecDense(d.dims, w))

	loss := 0.5 * regularization * floats.Dot(w, w)
	var gradBias float64
	for i, src := range d.sources {
		if i&255 == 0 && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		score := bias + scores[i]
		sign := 1.0
		if src == Positive {
			sign = -1
		}
		z := sign * score
		exp := math.Exp(-math.Abs(z))
		weight := classWeights[src]
		loss += weight * (max(z, 0) + math.Log1p(exp))
		sigmoid := 1 / (1 + exp)
		if z < 0 {
			sigmoid *= exp
		}
		factor := weight * sign * sigmoid
		factors[i] = factor
		gradBias += factor
	}

	mat.NewVecDense(d.dims, gradW).MulVec(xtMat, mat.NewVecDense(n, factors))
	floats.AddScaled(gradW, regularization, w)
	grad[d.dims] = gradBias
	return loss, nil
}

// Fit uses the signed margin form of logistic loss. The bias is unpenalized.
func (d *Dataset) Fit(ctx context.Context, initial []float64) ([]float64, error) {
	if !d.Eligible() {
		return nil, errors.New("insufficient tag examples")
	}
	if len(initial) != d.dims+1 {
		initial = make([]float64, d.dims+1)
	}
	n := len(d.sources)
	xMat := mat.NewDense(n, d.dims, d.data)
	xtMat := xMat.T()
	scores := make([]float64, n)
	factors := make([]float64, n)

	classWeights := d.weights()
	lastX := make([]float64, d.dims+1)
	lastGrad := make([]float64, d.dims+1)
	var (
		lastLoss  float64
		haveCache bool
		evalErr   error
	)
	evaluate := func(x []float64) {
		if haveCache && slices.Equal(x, lastX) {
			return
		}
		lastLoss, evalErr = d.lossAndGrad(ctx, xMat, xtMat, x, classWeights, scores, factors, lastGrad)
		if evalErr == nil {
			copy(lastX, x)
			haveCache = true
		} else {
			haveCache = false
		}
	}
	problem := optimize.Problem{
		Func: func(x []float64) float64 {
			evaluate(x)
			return lastLoss
		},
		Grad: func(grad, x []float64) {
			evaluate(x)
			copy(grad, lastGrad)
		},
		Status: func() (optimize.Status, error) {
			if ctx.Err() != nil {
				return optimize.Failure, ctx.Err()
			}
			if evalErr != nil {
				return optimize.Failure, evalErr
			}
			return optimize.NotTerminated, nil
		},
	}
	result, err := optimize.Minimize(problem, initial, &optimize.Settings{MajorIterations: 50, FuncEvaluations: 150, GradEvaluations: 150, GradientThreshold: 1e-6, Concurrent: 1}, &optimize.LBFGS{Store: 8})
	if err != nil {
		return nil, err
	}
	if err = result.Status.Err(); err != nil {
		return nil, err
	}
	for _, w := range result.X {
		if math.IsNaN(w) || math.IsInf(w, 0) {
			return nil, errors.New("non-finite classifier")
		}
	}
	return result.X, nil
}
