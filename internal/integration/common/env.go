package common

import (
	"testing"

	"era/booru/internal/config"
)

// SetupEnv configures environment variables for integration tests and returns the loaded config.
func SetupEnv(t testing.TB, dsn string) *config.Config {
	t.Helper()

	t.Setenv("POSTGRES_DSN", dsn)
	t.Setenv("MEDIA_ROOT", t.TempDir())
	t.Setenv("DEV_MODE", "true")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}
