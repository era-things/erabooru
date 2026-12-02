package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	PostgresDSN            string
	ListenAddr             string
	MediaRoot              string
	IngestConcurrency      int
	EmbeddingConcurrency   int
	InferenceConcurrency   int
	DecodeConcurrency      int
	EmbeddingBatchSize     int
	EmbeddingBatchTargetMS int
	OnnxIntraThreads       int
	VipsConcurrency        int
	FFmpegThreads          int
	DevMode                bool // enable development features like auto migration
	MaxUploadBytes         int64
	VectorSearchCache      bool
	MetadataImport         MetadataImportLimits
	Model                  ModelConfig
}

type ModelConfig struct {
	Dir        string
	CacheDir   string
	Name       string
	Repository string
	Revision   string
	Files      []ModelFileConfig
}

type ModelFileConfig struct {
	LocalPath  string
	RemotePath string
	SHA256     string
}

type MetadataImportLimits struct {
	Compressed int64
	Expanded   int64
}

func (l MetadataImportLimits) WithDefaults() MetadataImportLimits {
	if l.Compressed == 0 {
		l.Compressed = 64 << 20
	}
	if l.Expanded == 0 {
		l.Expanded = 512 << 20
	}
	return l
}

const DefaultMaxUploadBytes int64 = 2048 << 20 // 2 GiB

const (
	defaultModelCacheDir   = "/cache/models"
	defaultModelName       = "Siglip2_FP16"
	defaultModelRepository = "onnx-community/siglip2-base-patch16-224-ONNX"
	defaultModelRevision   = "main"
)

var DefaultModelFiles = []ModelFileConfig{
	{
		LocalPath:  "vision_model_fp16.onnx",
		RemotePath: "onnx/vision_model_fp16.onnx",
		SHA256:     "a1959f7bd3993a607e48839f6d01e25b876fe76afda301b028b78eef68aabd95",
	},
	{
		LocalPath:  "text_model_fp16.onnx",
		RemotePath: "onnx/text_model_fp16.onnx",
		SHA256:     "711da56ada0a4aa11c7dd3320df741081a3cae4f0ae1b5e5c6d5b294738d0eb0",
	},
	{
		LocalPath:  "tokenizer.json",
		RemotePath: "tokenizer.json",
		SHA256:     "cb9140fae3ac5122c972d37adf83e1248471a38147ad76f8215c8872c6fd8322",
	},
}

func Load() (*Config, error) {
	// Load .env file if present; ignore error if not found
	_ = godotenv.Load()

	ingestConcurrency, err := positiveIntEnv("INGEST_CONCURRENCY", 2)
	if err != nil {
		return nil, err
	}
	embeddingConcurrency, err := positiveIntEnv("EMBEDDING_CONCURRENCY", 2)
	if err != nil {
		return nil, err
	}
	inferenceConcurrency, err := positiveIntEnv("INFERENCE_CONCURRENCY", 1)
	if err != nil {
		return nil, err
	}
	decodeConcurrency, err := positiveIntEnv("DECODE_CONCURRENCY", 1)
	if err != nil {
		return nil, err
	}
	batchSize, err := positiveIntEnv("EMBEDDING_BATCH_SIZE", 4)
	if err != nil {
		return nil, err
	}
	batchTarget, err := positiveIntEnv("EMBEDDING_BATCH_TARGET_MS", 150)
	if err != nil {
		return nil, err
	}
	onnxThreads, err := positiveIntEnv("ONNX_INTRA_THREADS", DefaultInferenceThreads(inferenceConcurrency))
	if err != nil {
		return nil, err
	}
	vipsConcurrency, err := positiveIntEnv("VIPS_CONCURRENCY", 1)
	if err != nil {
		return nil, err
	}
	ffmpegThreads, err := positiveIntEnv("FFMPEG_THREADS", 1)
	if err != nil {
		return nil, err
	}
	postgresDSN := os.Getenv("POSTGRES_DSN")
	if postgresDSN == "" {
		return nil, errors.New("POSTGRES_DSN is required")
	}
	compressed, err := optionalMiB("METADATA_IMPORT_COMPRESSED_MIB")
	if err != nil {
		return nil, err
	}
	expanded, err := optionalMiB("METADATA_IMPORT_EXPANDED_MIB")
	if err != nil {
		return nil, err
	}
	maxUpload, err := optionalMiB("MAX_UPLOAD_MIB")
	if err != nil {
		return nil, err
	}
	if maxUpload == 0 {
		maxUpload = DefaultMaxUploadBytes
	}
	vectorSearchCache, err := strconv.ParseBool(GetEnvOrDefault("VECTOR_SEARCH_CACHE", "false"))
	if err != nil {
		return nil, fmt.Errorf("VECTOR_SEARCH_CACHE: %w", err)
	}

	modelFiles := DefaultModelFiles
	if raw := strings.TrimSpace(os.Getenv("MODEL_FILES")); raw != "" {
		parsed, err := ParseModelFiles(raw)
		if err != nil {
			return nil, fmt.Errorf("MODEL_FILES: %w", err)
		}
		if len(parsed) > 0 {
			modelFiles = parsed
		}
	}

	cfg := &Config{
		PostgresDSN:            postgresDSN,
		ListenAddr:             GetEnvOrDefault("LISTEN_ADDR", ":8080"),
		MediaRoot:              GetEnvOrDefault("MEDIA_ROOT", "/data/media"),
		IngestConcurrency:      ingestConcurrency,
		EmbeddingConcurrency:   embeddingConcurrency,
		InferenceConcurrency:   inferenceConcurrency,
		DecodeConcurrency:      decodeConcurrency,
		EmbeddingBatchSize:     batchSize,
		EmbeddingBatchTargetMS: batchTarget,
		OnnxIntraThreads:       onnxThreads,
		VipsConcurrency:        vipsConcurrency,
		FFmpegThreads:          ffmpegThreads,
		DevMode:                GetEnvOrDefault("DEV_MODE", "false") == "true",
		MaxUploadBytes:         maxUpload,
		VectorSearchCache:      vectorSearchCache,
		MetadataImport:         MetadataImportLimits{Compressed: compressed, Expanded: expanded},
		Model: ModelConfig{
			Dir:        strings.TrimSpace(os.Getenv("MODEL_DIR")),
			CacheDir:   GetEnvOrDefault("MODEL_CACHE_DIR", defaultModelCacheDir),
			Name:       GetEnvOrDefault("MODEL_NAME", defaultModelName),
			Repository: GetEnvOrDefault("MODEL_REPOSITORY", defaultModelRepository),
			Revision:   GetEnvOrDefault("MODEL_REVISION", defaultModelRevision),
			Files:      modelFiles,
		},
	}
	return cfg, nil
}

// DefaultInferenceThreads leaves CPU capacity for decoding, HTTP requests and Postgres.
func DefaultInferenceThreads(inferenceConcurrency int) int {
	return max(1, min(3, (runtime.GOMAXPROCS(0)-1)/max(1, inferenceConcurrency)))
}

// ParseModelFiles parses MODEL_FILES entries formatted as "local|remote|sha256,...".
func ParseModelFiles(raw string) ([]ModelFileConfig, error) {
	entries := strings.Split(raw, ",")
	files := make([]ModelFileConfig, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, "|")
		local := strings.TrimSpace(parts[0])
		if local == "" {
			return nil, fmt.Errorf("invalid model file entry: %q", entry)
		}
		remote := local
		if len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
			remote = strings.TrimSpace(parts[1])
		}
		sha := ""
		if len(parts) > 2 && strings.TrimSpace(parts[2]) != "" {
			sha = strings.ToLower(strings.TrimSpace(parts[2]))
		}
		files = append(files, ModelFileConfig{LocalPath: local, RemotePath: remote, SHA256: sha})
	}
	return files, nil
}

func optionalMiB(key string) (int64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, nil
	}
	size, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || size < 1 || size > math.MaxInt64>>20 {
		return 0, fmt.Errorf("%s must be a positive size in MiB", key)
	}
	return size << 20, nil
}

func positiveIntEnv(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return value, nil
}

func GetEnvOrDefault(key, defaultValue string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return defaultValue
}

// HTTPServerTimeouts provides baseline server timeouts for production use.
const (
	ReadHeaderTimeout = 10 * time.Second
	IdleTimeout       = 120 * time.Second
)
