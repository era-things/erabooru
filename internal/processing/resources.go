package processing

import (
	"os"
	"strconv"
	"sync/atomic"

	"era/booru/internal/config"
)

var (
	configuredVipsConcurrency atomic.Int64
	configuredFFmpegThreads   atomic.Int64
)

// ConfigureThreads applies validated thread settings from config.Config.
func ConfigureThreads(vipsConcurrency, ffmpegThreads int) {
	if vipsConcurrency > 0 {
		configuredVipsConcurrency.Store(int64(vipsConcurrency))
	}
	if ffmpegThreads > 0 {
		configuredFFmpegThreads.Store(int64(ffmpegThreads))
	}
}

// ResourceThreads leaves CPU capacity for decoding, HTTP requests and Postgres.
// Explicit positive overrides take precedence; config.Load validates them.
func ResourceThreads(name string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return max(1, fallback)
}

func DefaultInferenceThreads() int {
	return config.DefaultInferenceThreads(ResourceThreads("INFERENCE_CONCURRENCY", 1))
}

func VipsConcurrency() int {
	if v := configuredVipsConcurrency.Load(); v > 0 {
		return int(v)
	}
	return ResourceThreads("VIPS_CONCURRENCY", 1)
}

func FFmpegThreads() string {
	if v := configuredFFmpegThreads.Load(); v > 0 {
		return strconv.Itoa(int(v))
	}
	return strconv.Itoa(ResourceThreads("FFMPEG_THREADS", 1))
}
