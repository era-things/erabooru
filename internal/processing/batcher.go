package processing

import (
	"context"
	"fmt"
	"time"
)

type frameResult struct {
	vector          []float32
	err             error
	batch           uint64
	inference, wait time.Duration
	batchSize       int
}

type frameRequest struct {
	ctx    context.Context
	tensor []float32
	result chan frameResult
}

// FrameBatcher combines prepared images and video frames across durable jobs.
// Only the bounded in-memory preparation window is transient; River owns retries.
type FrameBatcher struct {
	ctx      context.Context
	prepare  func([]byte) ([]float32, error)
	requests chan frameRequest
	done     chan struct{}
}

func NewFrameBatcher(ctx context.Context, limiter *InferenceLimiter, maximum int, target time.Duration, prepare func([]byte) ([]float32, error), infer func([][]float32) ([][]float32, error)) *FrameBatcher {
	maximum = max(1, maximum)
	queueCap := max(16, maximum*4)
	b := &FrameBatcher{ctx: ctx, prepare: prepare, requests: make(chan frameRequest, queueCap), done: make(chan struct{})}
	go func() {
		defer close(b.done)
		b.run(limiter, maximum, target, infer)
	}()
	return b
}

func (b *FrameBatcher) Wait() { <-b.done }

func (b *FrameBatcher) Embed(ctx context.Context, frames [][]byte) ([][]float32, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]chan frameResult, len(frames))
	for i, frame := range frames {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := b.ctx.Err(); err != nil {
			return nil, err
		}
		tensor, err := b.prepare(frame)
		if err != nil {
			return nil, err
		}
		results[i] = make(chan frameResult, 1)
		select {
		case b.requests <- frameRequest{ctx, tensor, results[i]}:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-b.ctx.Done():
			return nil, b.ctx.Err()
		}
	}
	seen := make(map[uint64]bool)
	vectors := make([][]float32, len(frames))
	for i, result := range results {
		select {
		case r := <-result:
			if timings := Timings(ctx); timings != nil {
				timings.Frames++
				if !seen[r.batch] {
					seen[r.batch] = true
					timings.Inference += r.inference
					timings.InferenceWait += r.wait
					timings.Batches++
					timings.MaxBatch = max(timings.MaxBatch, r.batchSize)
				}
			}
			if r.err != nil {
				return nil, r.err
			}
			vectors[i] = r.vector
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-b.ctx.Done():
			return nil, b.ctx.Err()
		}
	}
	return vectors, nil
}

func (b *FrameBatcher) run(limiter *InferenceLimiter, maximum int, target time.Duration, infer func([][]float32) ([][]float32, error)) {
	var batchID uint64
	limit := 1 // Learn batch cost without starting with a large uninterruptible call.
	for {
		var first frameRequest
		select {
		case <-b.ctx.Done():
			return
		case first = <-b.requests:
		}
		batch := []frameRequest{first}
		timer := time.NewTimer(5 * time.Millisecond)
	collect:
		for len(batch) < limit {
			select {
			case next := <-b.requests:
				batch = append(batch, next)
			case <-timer.C:
				break collect
			case <-b.ctx.Done():
				timer.Stop()
				for _, request := range batch {
					request.result <- frameResult{err: b.ctx.Err()}
				}
				return
			}
		}
		timer.Stop()
		batch = liveFrameRequests(batch)
		if len(batch) == 0 {
			continue
		}
		started := time.Now()
		release, err := limiter.Acquire(b.ctx, BackgroundInference)
		if err != nil {
			for _, request := range batch {
				request.result <- frameResult{err: err}
			}
			return
		}
		wait := time.Since(started)
		// Drain any additional frames that arrived while waiting behind searches or prior batches.
	topup:
		for len(batch) < limit {
			select {
			case next := <-b.requests:
				batch = append(batch, next)
			default:
				break topup
			}
		}
		batch = liveFrameRequests(batch)
		if len(batch) == 0 {
			release()
			continue
		}
		tensors := make([][]float32, len(batch))
		for i := range batch {
			tensors[i] = batch[i].tensor
		}
		started = time.Now()
		vectors, err := infer(tensors)
		elapsed := time.Since(started)
		release()
		if err == nil && len(vectors) != len(batch) {
			err = fmt.Errorf("expected %d embeddings, got %d", len(batch), len(vectors))
		}
		batchID++
		for i, request := range batch {
			r := frameResult{err: err, batch: batchID, inference: elapsed, wait: wait, batchSize: len(batch)}
			if err == nil {
				r.vector = vectors[i]
			}
			request.result <- r
		}
		if elapsed > target {
			limit = max(1, len(batch)/2)
		} else if err == nil && len(batch) == limit && elapsed < (target*3)/4 {
			limit = min(maximum, limit+1)
		}
	}
}

func liveFrameRequests(batch []frameRequest) []frameRequest {
	live := batch[:0]
	for _, request := range batch {
		if request.ctx.Err() == nil {
			live = append(live, request)
		}
	}
	return live
}
