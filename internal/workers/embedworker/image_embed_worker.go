package embedworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	embed "era/booru/internal/embeddings"
	"era/booru/internal/processing"
	"era/booru/internal/queue"
	"era/booru/internal/storage"
	"era/booru/internal/workers/tagworker"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
	"github.com/riverqueue/river"
)

// ImageEmbedWorker generates vision embeddings for images and videos.
type ImageEmbedWorker struct {
	river.WorkerDefaults[queue.EmbedArgs]
	Store   *storage.Store
	DB      *pgxpool.Pool
	Engine  *embed.Engine
	Batcher *processing.FrameBatcher
	Decode  processing.Limiter
	TagSync tagworker.Notifier
}

func (w *ImageEmbedWorker) Work(ctx context.Context, job *river.Job[queue.EmbedArgs]) (retErr error) {
	if w.Engine == nil || !w.Engine.Ready() {
		return river.JobSnooze(5 * time.Second)
	}
	timings := job.Args.Timings
	if timings.Started.IsZero() {
		timings.Started = time.Now()
	}
	ctx = processing.WithTimings(ctx, &timings)
	defer func() { timings.Log(job.Args.Key, "embedding", retErr) }()
	started, err := db.StartEmbedding(ctx, w.DB, job.Args.Key, job.Args.Generation, job.Args.Space)
	if err != nil {
		return err
	}
	if !started {
		return river.JobCancel(fmt.Errorf("stale embedding generation for %s", job.Args.Key))
	}
	defer queue.RecordMediaFailure(ctx, job.JobRow, &retErr, func(ctx context.Context, status string, err error) error {
		return db.RecordEmbeddingError(ctx, w.DB, job.Args.Key, job.Args.Generation, job.Args.Space, status, err)
	})

	media, err := db.GetMediaEmbedTarget(ctx, w.DB, job.Args.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		log.Printf("Media metadata missing for %s: %v", job.Args.Key, err)
		return river.JobCancel(fmt.Errorf("media %s not found: %w", job.Args.Key, err))
	}
	if err != nil {
		log.Printf("Failed to load media metadata: %v", err)
		return err
	}

	var vec []float32
	inputSize := w.Engine.InputSpatialSize()
	profile := w.Engine.ActiveProfile()
	if config.IsVideoFormat(media.Format) {
		vec, err = w.videoEmbedding(ctx, job.Args.Key, media, inputSize)
		if err != nil {
			log.Printf("Failed to generate video embedding: %v", err)
			return queue.CancelPermanentMediaError(err, "embedding", job.Args.Key)
		}
	} else {
		previewPath := w.Store.PreviewPath(job.Args.Key)
		waitAt := time.Now()
		release, err := w.Decode.Acquire(ctx)
		if err != nil {
			return err
		}
		preparedAt := time.Now()
		raw, prepareErr := func() ([]byte, error) {
			defer release()
			return embed.PrepareImageFile(previewPath, inputSize)
		}()
		timings.DecodeWait += preparedAt.Sub(waitAt)
		timings.Prepare += time.Since(preparedAt)
		if prepareErr != nil {
			if _, statErr := os.Stat(previewPath); statErr != nil {
				return queue.CancelMissingObject(statErr, job.Args.Key)
			}
			return queue.CancelPermanentMediaError(prepareErr, "embedding", job.Args.Key)
		}
		vectors, inferErr := w.Batcher.Embed(ctx, [][]byte{raw})
		if inferErr != nil {
			return queue.CancelPermanentMediaError(inferErr, "embedding", job.Args.Key)
		}
		vec = vectors[0]
	}

	pgv := pgvector.NewVector(vec)
	if err := db.CompleteEmbedding(ctx, w.DB, job.Args.Key, job.Args.Generation, job.Args.Space, pgv, profile.ID); err != nil {
		log.Printf("Failed to save embedding to database: %v", err)
		return err
	}
	if w.TagSync != nil {
		w.TagSync.NotifySync()
		w.TagSync.NotifyPool()
	}

	return nil
}

func (w *ImageEmbedWorker) videoEmbedding(ctx context.Context, key string, media db.Media, inputSize int) ([]float32, error) {
	duration := 0
	if media.Duration != nil && *media.Duration > 0 {
		duration = int(*media.Duration)
	}

	samples := videoSampleCount(duration)

	src := w.Store.OriginalPath(key)
	if _, err := os.Stat(src); err != nil {
		return nil, queue.CancelMissingObject(err, key)
	}

	waitAt := time.Now()
	release, err := w.Decode.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	decodeAt := time.Now()
	frames, err := func() ([][]byte, error) {
		defer release()
		return extractVideoFrames(ctx, src, duration, samples, inputSize)
	}()
	if timings := processing.Timings(ctx); timings != nil {
		timings.DecodeWait += decodeAt.Sub(waitAt)
		timings.Decode += time.Since(decodeAt)
	}
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 {
		return nil, processing.PermanentMedia(fmt.Errorf("no frames extracted for video %s", key))
	}
	vectors, err := w.Batcher.Embed(ctx, frames)
	if err != nil {
		return nil, err
	}
	return averageVectors(vectors)
}

// Long clips use sparse input-side seeks. Short/unknown clips retain a single
// sequential decode to avoid paying process startup and GOP decoding per sample.
func videoSamplingMode(duration int) string {
	if duration >= 60 {
		return "seek"
	}
	return "sequential"
}

func samplingDenominator(duration, samples int) int {
	if duration > 0 {
		return duration
	}
	return samples
}

func letterboxFilter(size int) string {
	return fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(%d-iw)/2:(%d-ih)/2:color=black", size, size, size, size, size, size)
}

func videoFrameArgs(src string, duration, samples, size int) []string {
	threads := processing.FFmpegThreads()
	vf := fmt.Sprintf("fps=%d/%d,%s", samples, samplingDenominator(duration, samples), letterboxFilter(size))
	return []string{"-loglevel", "error", "-nostdin", "-threads", threads,
		"-i", src, "-map", "0:v:0", "-an", "-sn", "-dn", "-filter_threads", "1",
		"-vf", vf, "-frames:v", strconv.Itoa(samples), "-pix_fmt", "rgb24", "-threads", threads, "-f", "rawvideo", "pipe:1"}
}

func videoSeekArgs(src string, size int, seek float64) []string {
	threads := processing.FFmpegThreads()
	vf := letterboxFilter(size) + ",setsar=1"
	return []string{"-loglevel", "error", "-nostdin", "-threads", threads,
		"-ss", strconv.FormatFloat(seek, 'f', 6, 64), "-i", src,
		"-map", "0:v:0", "-an", "-sn", "-dn", "-frames:v", "1", "-filter_threads", "1",
		"-vf", vf, "-pix_fmt", "rgb24", "-threads", threads, "-f", "rawvideo", "pipe:1"}
}

func runFFmpegRaw(ctx context.Context, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		text := strings.TrimSpace(stderr.String())
		wrapped := fmt.Errorf("ffmpeg frame extraction: %w: %s", err, text)
		var exit *exec.ExitError
		if errors.As(err, &exit) && processing.IsPermanentFFmpegStderr(text) {
			return nil, processing.PermanentMedia(wrapped)
		}
		return nil, wrapped
	}
	return output, nil
}

const seekSeekWorkers = 2

func extractVideoFrames(ctx context.Context, src string, duration, samples, size int) ([][]byte, error) {
	if samples < 1 || size < 1 {
		return nil, processing.PermanentMedia(fmt.Errorf("invalid video sampling dimensions"))
	}
	frameBytes := 3 * size * size
	if videoSamplingMode(duration) == "seek" {
		seekCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		slots := make([][]byte, samples)
		errs := make([]error, samples)
		jobs := make(chan int, samples)
		for i := range samples {
			jobs <- i
		}
		close(jobs)

		workers := min(samples, seekSeekWorkers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for i := range jobs {
					if seekCtx.Err() != nil {
						return
					}
					seek := (float64(i) + 0.5) * float64(duration) / float64(samples)
					output, err := runFFmpegRaw(seekCtx, videoSeekArgs(src, size, seek))
					if err != nil {
						errs[i] = err
						cancel()
						return
					}
					if len(output) == 0 {
						continue
					}
					if len(output) != frameBytes {
						errs[i] = processing.PermanentMedia(fmt.Errorf("unexpected raw buffer length %d", len(output)))
						cancel()
						return
					}
					slots[i] = output
				}
			}()
		}
		wg.Wait()

		frames := make([][]byte, 0, samples)
		for i := range samples {
			if errs[i] != nil {
				return nil, errs[i]
			}
			if len(slots[i]) > 0 {
				frames = append(frames, slots[i])
			}
		}
		return frames, nil
	}
	output, err := runFFmpegRaw(ctx, videoFrameArgs(src, duration, samples, size))
	if err != nil {
		return nil, err
	}
	if len(output)%frameBytes != 0 {
		return nil, processing.PermanentMedia(fmt.Errorf("unexpected raw buffer length %d", len(output)))
	}
	frames := make([][]byte, 0, len(output)/frameBytes)
	for offset := 0; offset < len(output); offset += frameBytes {
		frames = append(frames, output[offset:offset+frameBytes])
	}
	return frames, nil
}

func videoSampleCount(durationSeconds int) int {
	switch {
	case durationSeconds < 5:
		return 5
	case durationSeconds < 60:
		return 8
	case durationSeconds < 300:
		return 12
	default:
		return 16
	}
}

func averageVectors(vectors [][]float32) ([]float32, error) {
	if len(vectors) == 0 {
		return nil, processing.PermanentMedia(fmt.Errorf("no vectors to average"))
	}
	dim := len(vectors[0])
	if dim == 0 {
		return nil, processing.PermanentMedia(fmt.Errorf("vector dimension is zero"))
	}
	avg := make([]float32, dim)
	for i, vec := range vectors {
		if len(vec) != dim {
			return nil, fmt.Errorf("vector %d has mismatched dimension %d", i, len(vec))
		}
		for j, v := range vec {
			avg[j] += v
		}
	}
	scale := 1 / float32(len(vectors))
	for i := range avg {
		avg[i] *= scale
	}

	var sumSquares float64
	for _, v := range avg {
		sumSquares += float64(v) * float64(v)
	}
	if sumSquares > 0 {
		norm := float32(1 / math.Sqrt(sumSquares))
		for i := range avg {
			avg[i] *= norm
		}
	}

	return avg, nil
}
