package processing

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func byteToTensor(frame []byte) ([]float32, error) {
	return []float32{float32(frame[0])}, nil
}

func TestBatcherCombinesFramesAndPreservesOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	timings := &MediaTimings{}
	ctx = WithTimings(ctx, timings)
	var sizes []int
	b := NewFrameBatcher(ctx, NewInferenceLimiter(1), 4, time.Second, byteToTensor, func(frames [][]float32) ([][]float32, error) {
		sizes = append(sizes, len(frames))
		out := make([][]float32, len(frames))
		for i, frame := range frames {
			out[i] = []float32{frame[0]}
		}
		return out, nil
	})
	frames := make([][]byte, 15)
	for i := range frames {
		frames[i] = []byte{byte(i)}
	}
	vectors, err := b.Embed(ctx, frames)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	b.Wait()
	for i, vector := range vectors {
		if vector[0] != float32(i) {
			t.Fatal("lost frame ordering")
		}
	}
	if !reflect.DeepEqual(sizes, []int{1, 2, 3, 4, 4, 1}) {
		t.Fatalf("unexpected batch ramp: %v", sizes)
	}
	if timings.Frames != 15 || timings.Batches != 6 || timings.MaxBatch != 4 {
		t.Fatalf("batch timing attribution counted frames twice: %+v", timings)
	}

}

func TestBatcherCancellationBehindSearch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	limiter := NewInferenceLimiter(1)
	release, err := limiter.Acquire(ctx, InteractiveInference)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	b := NewFrameBatcher(ctx, limiter, 2, time.Second, byteToTensor, func([][]float32) ([][]float32, error) { t.Error("cancelled work ran"); return nil, nil })
	jobCtx, stopJob := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := b.Embed(jobCtx, [][]byte{{1}, {2}, {3}, {4}}); done <- err }()
	stopJob()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("cancelled job remained blocked")
	}
	cancel()
	b.Wait()
}

func TestBatcherDrainsQueuedFramesAfterLimiterAcquire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	limiter := NewInferenceLimiter(1)
	release, err := limiter.Acquire(ctx, InteractiveInference)
	if err != nil {
		t.Fatal(err)
	}
	var batches []int
	b := NewFrameBatcher(ctx, limiter, 4, time.Second, byteToTensor, func(frames [][]float32) ([][]float32, error) {
		batches = append(batches, len(frames))
		out := make([][]float32, len(frames))
		for i, frame := range frames {
			out[i] = []float32{frame[0]}
		}
		return out, nil
	})
	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	go func() {
		_, err := b.Embed(ctx, [][]byte{{1}})
		done1 <- err
	}()
	// Wait briefly so frame {1} enters limiter wait, then queue {2} while blocked.
	time.Sleep(15 * time.Millisecond)
	go func() {
		_, err := b.Embed(ctx, [][]byte{{2}, {3}})
		done2 <- err
	}()
	time.Sleep(15 * time.Millisecond)
	release()

	for _, ch := range []chan error{done1, done2} {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	b.Wait()

	// Note: FrameBatcher starts at limit=1, so the first acquire can take 1 frame then ramp to 2;
	// either 2 batches [1, 2] or fewer total batches confirms no stall or lost frames.
	totalFrames := 0
	for _, n := range batches {
		totalFrames += n
	}
	if totalFrames != 3 || len(batches) > 2 {
		t.Fatalf("unexpected batches=%v (totalFrames=%d)", batches, totalFrames)
	}
}

func TestBatcherShrinksSlowBatchesAndReportsInvalidOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var sizes []int
	b := NewFrameBatcher(ctx, NewInferenceLimiter(1), 4, 20*time.Millisecond, byteToTensor, func(frames [][]float32) ([][]float32, error) {
		sizes = append(sizes, len(frames))
		if len(frames) > 1 {
			time.Sleep(25 * time.Millisecond)
		}
		return make([][]float32, len(frames)), nil
	})
	if _, err := b.Embed(ctx, [][]byte{{1}, {2}, {3}, {4}, {5}, {6}}); err != nil {
		t.Fatal(err)
	}
	cancel()
	b.Wait()
	if !reflect.DeepEqual(sizes, []int{1, 2, 1, 2}) {
		t.Fatalf("slow batches did not shrink: %v", sizes)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	bad := NewFrameBatcher(ctx2, NewInferenceLimiter(1), 1, time.Second, byteToTensor, func([][]float32) ([][]float32, error) { return nil, nil })
	if _, err := bad.Embed(ctx2, [][]byte{{1}}); err == nil {
		t.Fatal("missing output accepted")
	}
	cancel2()
	bad.Wait()
}

func TestBatcherPreparesFramesOutsideInferenceLimiter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	limiter := NewInferenceLimiter(1)
	release, err := limiter.Acquire(ctx, InteractiveInference)
	if err != nil {
		t.Fatal(err)
	}
	prepared := make(chan struct{})
	b := NewFrameBatcher(ctx, limiter, 2, time.Second, func(frame []byte) ([]float32, error) {
		close(prepared)
		return []float32{float32(frame[0])}, nil
	}, func(frames [][]float32) ([][]float32, error) {
		return [][]float32{{frames[0][0] * 2}}, nil
	})
	done := make(chan [][]float32, 1)
	go func() {
		out, embedErr := b.Embed(ctx, [][]byte{{7}})
		if embedErr != nil {
			t.Error(embedErr)
		}
		done <- out
	}()
	select {
	case <-prepared:
	case <-ctx.Done():
		t.Fatal("frame normalization blocked on inference limiter")
	}
	release()
	out := <-done
	if len(out) != 1 || out[0][0] != 14 {
		t.Fatalf("unexpected embedding output: %v", out)
	}
	cancel()
	b.Wait()
}
