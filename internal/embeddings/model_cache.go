//go:build embeddings

package embed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"era/booru/internal/config"
)

type ModelFile struct {
	LocalPath  string
	RemotePath string
	SHA256     string
}

type ModelOptions struct {
	CacheDir   string
	ModelName  string
	Repository string
	Revision   string
	Files      []ModelFile
	Client     *http.Client
}

const (
	defaultCacheDir  = "/cache/models"
	defaultModelName = "Siglip2_FP16"
	defaultRepo      = "onnx-community/siglip2-base-patch16-224-ONNX"
	defaultRevision  = "main"
)

func ModelOptionsFromConfig(cfg config.ModelConfig) ModelOptions {
	files := make([]ModelFile, len(cfg.Files))
	for i, f := range cfg.Files {
		files[i] = ModelFile{LocalPath: f.LocalPath, RemotePath: f.RemotePath, SHA256: f.SHA256}
	}
	if len(files) == 0 {
		for _, f := range config.DefaultModelFiles {
			files = append(files, ModelFile{LocalPath: f.LocalPath, RemotePath: f.RemotePath, SHA256: f.SHA256})
		}
	}
	return ModelOptions{
		CacheDir:   cfg.CacheDir,
		ModelName:  cfg.Name,
		Repository: cfg.Repository,
		Revision:   cfg.Revision,
		Files:      files,
		Client:     &http.Client{Timeout: 10 * time.Minute},
	}
}

func DefaultModelOptionsFromEnv() ModelOptions {
	opts := ModelOptions{
		CacheDir:   config.GetEnvOrDefault("MODEL_CACHE_DIR", defaultCacheDir),
		ModelName:  config.GetEnvOrDefault("MODEL_NAME", defaultModelName),
		Repository: config.GetEnvOrDefault("MODEL_REPOSITORY", defaultRepo),
		Revision:   config.GetEnvOrDefault("MODEL_REVISION", defaultRevision),
	}
	for _, f := range config.DefaultModelFiles {
		opts.Files = append(opts.Files, ModelFile{LocalPath: f.LocalPath, RemotePath: f.RemotePath, SHA256: f.SHA256})
	}
	if raw := strings.TrimSpace(os.Getenv("MODEL_FILES")); raw != "" {
		parsed, err := config.ParseModelFiles(raw)
		if err != nil {
			log.Printf("embeddings: %v", err)
		} else if len(parsed) > 0 {
			opts.Files = make([]ModelFile, len(parsed))
			for i, f := range parsed {
				opts.Files[i] = ModelFile{LocalPath: f.LocalPath, RemotePath: f.RemotePath, SHA256: f.SHA256}
			}
		}
	}
	opts.Client = &http.Client{Timeout: 10 * time.Minute}
	return opts
}

func EnsureModel(ctx context.Context, opts ModelOptions) (string, map[string]string, error) {
	if opts.CacheDir == "" {
		return "", nil, errors.New("model cache directory is empty")
	}
	if opts.ModelName == "" {
		return "", nil, errors.New("model name is empty")
	}
	if len(opts.Files) == 0 {
		return "", nil, errors.New("no model files configured")
	}
	if opts.Client == nil {
		opts.Client = &http.Client{Timeout: 10 * time.Minute}
	}

	targetDir := filepath.Join(opts.CacheDir, opts.ModelName)
	hashes := make(map[string]string, len(opts.Files))
	for _, file := range opts.Files {
		sum, err := ensureFile(ctx, opts, targetDir, file)
		if err != nil {
			return "", nil, err
		}
		if sum != "" {
			hashes[file.LocalPath] = sum
		}
	}
	return targetDir, hashes, nil
}

func ensureFile(ctx context.Context, opts ModelOptions, base string, file ModelFile) (string, error) {
	if file.LocalPath == "" {
		return "", fmt.Errorf("model file has empty local path")
	}
	localPath := filepath.Join(base, filepath.FromSlash(file.LocalPath))
	if ok, sum, err := validateExistingFile(localPath, file.SHA256); err != nil {
		return "", err
	} else if ok {
		return sum, nil
	}

	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return "", fmt.Errorf("create model directory: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(localPath), ".download-*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildFileURL(opts, file), nil)
	if err != nil {
		return "", fmt.Errorf("build request for %s: %w", file.RemotePath, err)
	}

	resp, err := opts.Client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", req.URL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: unexpected status %s", req.URL, resp.Status)
	}
	fmt.Printf("embeddings: downloading %s to %s\n", req.URL, localPath)

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, hasher), resp.Body); err != nil {
		return "", fmt.Errorf("copy %s: %w", req.URL, err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp file: %w", err)
	}

	fmt.Printf("embeddings: download of %s complete\n", localPath)

	sum := hex.EncodeToString(hasher.Sum(nil))
	if file.SHA256 != "" && !strings.EqualFold(sum, file.SHA256) {
		return "", fmt.Errorf("checksum mismatch for %s: expected %s got %s", file.LocalPath, file.SHA256, sum)
	}

	if err := os.Rename(tmp.Name(), localPath); err != nil {
		return "", fmt.Errorf("rename temp file: %w", err)
	}
	return sum, nil
}

func validateExistingFile(path, expectedHash string) (bool, string, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, "", nil
		}
		return false, "", err
	}
	if !info.Mode().IsRegular() {
		return false, "", fmt.Errorf("%s is not a regular file", path)
	}
	if expectedHash == "" {
		if info.Size() == 0 {
			return false, "", nil
		}
		sum, err := hashFileSHA256(path)
		return err == nil, sum, err
	}
	sum, err := hashFileSHA256(path)
	if err != nil {
		return false, "", err
	}
	if strings.EqualFold(sum, expectedHash) {
		return true, sum, nil
	}
	log.Printf("embeddings: checksum mismatch for %s (expected %s got %s), re-downloading", path, expectedHash, sum)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return false, "", fmt.Errorf("remove corrupted file: %w", err)
	}
	return false, "", nil
}

func buildFileURL(opts ModelOptions, file ModelFile) string {
	remote := strings.TrimSpace(file.RemotePath)
	if remote == "" {
		remote = file.LocalPath
	}

	if strings.HasPrefix(remote, "http://") || strings.HasPrefix(remote, "https://") {
		return remote
	}

	repo := strings.TrimSpace(opts.Repository)
	rev := strings.Trim(strings.TrimSpace(opts.Revision), "/")
	if repo == "" {
		repo = defaultRepo
	}
	if rev == "" {
		rev = defaultRevision
	}

	remote = strings.TrimPrefix(remote, "/")

	if strings.HasPrefix(repo, "http://") || strings.HasPrefix(repo, "https://") {
		base := strings.TrimSuffix(repo, "/")
		if rev != "" {
			base = fmt.Sprintf("%s/%s", base, rev)
		}
		return fmt.Sprintf("%s/%s", base, remote)
	}

	url := fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", strings.Trim(repo, "/"), rev, remote)
	if strings.Contains(remote, "?") {
		return url
	}
	return url + "?download=1"
}
