package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log"
	"math/bits"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	embed "era/booru/internal/embeddings"
	"era/booru/internal/processing"
	"era/booru/internal/queue"
	"era/booru/internal/storage"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// ProcessWorker processes uploaded media objects.
type ProcessWorker struct {
	river.WorkerDefaults[queue.ProcessArgs]
	Store  *storage.Store
	DB     *pgxpool.Pool
	Decode processing.Limiter
}

func (w *ProcessWorker) Work(ctx context.Context, job *river.Job[queue.ProcessArgs]) (retErr error) {
	timings := &processing.MediaTimings{Started: time.Now()}
	ctx = processing.WithTimings(ctx, timings)
	handedOff := false
	defer func() {
		if !handedOff {
			timings.Log(job.Args.Key, "ingestion", retErr)
		}
	}()
	started, err := db.StartIngestion(ctx, w.DB, job.Args.Key, job.Args.Generation)
	if err != nil {
		return err
	}
	if !started {
		return river.JobCancel(fmt.Errorf("stale ingestion generation for %s", job.Args.Key))
	}
	defer func() {
		if retErr != nil {
			failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := db.RecordIngestionError(failureCtx, w.DB, job.Args.Key, job.Args.Generation, queue.FailureStatus(job.JobRow, retErr), retErr); err != nil {
				log.Printf("record job failure: %v", err)
			}
		}
	}()

	// Keep application status aligned with River even when processing panics.
	defer func() {
		if recovered := recover(); recovered != nil {
			retErr = fmt.Errorf("media processing panic: %v", recovered)
		}
	}()

	src := w.Store.OriginalPath(job.Args.Key)
	header, err := readHeader(src, 512)
	if err != nil {
		return err
	}
	stat, err := os.Stat(src)
	if err != nil {
		return err
	}
	var item db.Media
	if format := processing.ImageFormatFromHeader(header); format != "" {
		item, err = w.processImage(ctx, job.Args.Key, job.Args.Generation, format)
	} else {
		item, err = w.processVideo(ctx, job.Args.Key, job.Args.Generation, header)
	}
	if err != nil {
		return err
	}
	item.Size = stat.Size()
	item.Generation = job.Args.Generation
	handedOff, err = w.completeIngestion(ctx, item)
	return err
}

func readHeader(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:read], nil
}

func (w *ProcessWorker) processImage(ctx context.Context, key, generation, format string) (db.Media, error) {
	src := w.Store.OriginalPath(key)
	var item db.Media
	err := w.generatePreview(ctx, key, generation, func() ([]byte, error) {
		var preview []byte
		var err error
		item, preview, err = prepareImagePreview(ctx, src, format)
		return preview, err
	})
	item.ID = key
	return item, err
}

func prepareImagePreview(ctx context.Context, src, format string) (db.Media, []byte, error) {
	item := db.Media{Format: format}
	var nativeErr error
	// The production libvips build has no BMP loader.
	if format != "bmp" {
		width, height, preview, err := processing.IngestImageWithVips(src, 512)
		if err == nil {
			item.Width, item.Height, item.VipsPreview = width, height, true
			return item, preview, nil
		}
		if !errors.Is(err, processing.ErrVipsUnavailable) {
			nativeErr = err
		}
	}
	width, height, preview, err := ingestImageWithFFmpeg(ctx, src, format)
	if err != nil {
		return db.Media{}, nil, errors.Join(nativeErr, err)
	}
	item.Width, item.Height = width, height
	return item, preview, nil
}

func detectVideoFormat(formatName string, header []byte) string {
	parts := strings.Split(strings.ToLower(formatName), ",")
	switch {
	case slices.Contains(parts, "matroska") && slices.Contains(parts, "webm"):
		if webMDocType(header) {
			return "webm"
		}
		return "mkv"
	case slices.Contains(parts, "webm"):
		return "webm"
	case slices.Contains(parts, "matroska"):
		return "mkv"
	case slices.Contains(parts, "avi"):
		return "avi"
	case slices.Contains(parts, "mp4") || slices.Contains(parts, "mov"):
		if len(header) >= 12 && bytes.Equal(header[4:8], []byte("ftyp")) && bytes.Equal(header[8:12], []byte("qt  ")) {
			return "mov"
		}
		if slices.Contains(parts, "mp4") {
			return "mp4"
		}
		return "mov"
	default:
		for _, p := range parts {
			if config.IsVideoFormat(p) {
				return p
			}
		}
		return formatName
	}
}

func webMDocType(header []byte) bool {
	if !bytes.HasPrefix(header, []byte("\x1a\x45\xdf\xa3")) {
		return false
	}
	size, width := ebmlVInt(header[4:])
	if width == 0 {
		return false
	}
	header = header[4+width:]
	header = header[:min(size, uint64(len(header)))]
	for len(header) > 0 {
		_, idWidth := ebmlVInt(header)
		if idWidth == 0 {
			return false
		}
		size, width := ebmlVInt(header[idWidth:])
		body := idWidth + width
		if width == 0 || size > uint64(len(header)-body) {
			return false
		}
		end := body + int(size)
		if bytes.Equal(header[:idWidth], []byte{0x42, 0x82}) {
			return string(header[body:end]) == "webm"
		}
		header = header[end:]
	}
	return false
}

func ebmlVInt(data []byte) (uint64, int) {
	if len(data) == 0 || data[0] == 0 {
		return 0, 0
	}
	width := bits.LeadingZeros8(data[0]) + 1
	if width > len(data) {
		return 0, 0
	}
	value := uint64(data[0] & (0xff >> width))
	for _, b := range data[1:width] {
		value = value<<8 | uint64(b)
	}
	return value, width
}

func (w *ProcessWorker) processVideo(ctx context.Context, key, generation string, header []byte) (db.Media, error) {
	src := w.Store.OriginalPath(key)

	probeOut, err := exec.CommandContext(ctx, "ffprobe", "-v", "quiet", "-print_format", "json", "-show_streams", "-show_format", src).Output()
	if err != nil {
		return db.Media{}, err
	}
	var probe struct {
		Streams []struct {
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			Duration  string `json:"duration"`
			CodecType string `json:"codec_type"`
		} `json:"streams"`
		Format struct {
			FormatName string `json:"format_name"`
			Duration   string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(probeOut, &probe); err != nil {
		return db.Media{}, err
	}
	width, height, duration := 0, 0, 0
	for _, s := range probe.Streams {
		if s.CodecType == "video" {
			// Metadata, preview and embedding all use the first video track.
			width, height = s.Width, s.Height
			if s.Duration != "" {
				if f, err := strconv.ParseFloat(s.Duration, 64); err == nil {
					if int(f+0.5) > duration {
						duration = int(f + 0.5)
					}
				}
			}
			break
		}
	}
	if duration == 0 && probe.Format.Duration != "" {
		if f, err := strconv.ParseFloat(probe.Format.Duration, 64); err == nil {
			duration = int(f + 0.5)
		}
	}
	format := detectVideoFormat(probe.Format.FormatName, header)

	seek := ""
	if duration > 0 {
		seek = strconv.FormatFloat(min(float64(duration)/2, 2), 'f', 3, 64)
	}
	if err := w.generatePreview(ctx, key, generation, func() ([]byte, error) {
		return ffmpegPreview(ctx, src, seek)
	}); err != nil {
		return db.Media{}, err
	}
	var durationValue *int
	if duration > 0 {
		durationValue = &duration
	}
	return db.Media{ID: key, Format: format, Width: width, Height: height, Duration: durationValue}, nil
}

func (w *ProcessWorker) completeIngestion(ctx context.Context, item db.Media) (bool, error) {
	tx, err := w.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err := db.LockMediaTx(ctx, tx, item.ID); err != nil {
		return false, err
	}
	if err := db.CompleteIngestionTx(ctx, tx, item); err != nil {
		return false, err
	}
	if embed.Available() {
		space := db.DefaultEmbeddingSpace
		queued, err := db.QueueEmbeddingTx(ctx, tx, item.ID, item.Generation, space)
		if err != nil {
			return false, err
		}
		if !queued {
			return false, tx.Commit(ctx)
		}
		client := river.ClientFromContext[pgx.Tx](ctx)
		if client == nil {
			return false, river.ErrNotFound
		}
		if err := queue.EnqueueTx(ctx, client, tx, queue.EmbedArgs{Key: item.ID, Generation: item.Generation, Space: space, Timings: *processing.Timings(ctx)}); err != nil {
			return false, err
		}
		err = tx.Commit(ctx)
		return err == nil, err
	}
	return false, tx.Commit(ctx)
}

func (w *ProcessWorker) installPreview(ctx context.Context, key, generation string, preview []byte) error {
	tx, err := w.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := db.LockMediaTx(ctx, tx, key); err != nil {
		return err
	}
	current, status, err := db.MediaLifecycle(ctx, tx, key)
	if err != nil || current != generation || status != "processing" {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return river.JobCancel(fmt.Errorf("stale preview generation for %s", key))
	}
	return w.Store.PutPreview(ctx, key, bytes.NewReader(preview))
}

func (w *ProcessWorker) generatePreview(ctx context.Context, key, generation string, generate func() ([]byte, error)) error {
	started := time.Now()
	release, err := w.Decode.Acquire(ctx)
	if err != nil {
		return err
	}
	waited := time.Since(started)
	started = time.Now()
	preview, err := func() ([]byte, error) {
		defer release()
		return generate()
	}()
	if timings := processing.Timings(ctx); timings != nil {
		timings.DecodeWait += waited
		timings.Preview += time.Since(started)
	}
	if err != nil {
		return err
	}
	return w.installPreview(ctx, key, generation, preview)
}

func ffmpegPreview(ctx context.Context, src, seek string) ([]byte, error) {
	preview, err := exec.CommandContext(ctx, "ffmpeg", previewArgs(src, seek)...).Output()
	if err != nil {
		return nil, decodeCommandError(ctx, "ffmpeg preview", err)
	}
	if _, err := jpeg.DecodeConfig(bytes.NewReader(preview)); err != nil {
		return nil, fmt.Errorf("ffmpeg produced an invalid JPEG preview: %w", err)
	}
	return preview, nil
}

func previewArgs(src, seek string) []string {
	args := []string{"-loglevel", "error", "-nostdin", "-threads", processing.FFmpegThreads()}
	if seek != "" {
		args = append(args, "-ss", seek)
	}
	return append(args,
		"-i", src, "-map", "0:v:0", "-frames:v", "1", "-filter_threads", "1",
		"-vf", "scale=512:512:force_original_aspect_ratio=decrease",
		"-c:v", "mjpeg", "-q:v", "4", "-threads", processing.FFmpegThreads(), "-f", "image2", "pipe:1",
	)
}
