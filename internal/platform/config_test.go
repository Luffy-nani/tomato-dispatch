package platform

import (
	"strings"
	"testing"
)

func TestLoadConfigReportsAllMissingRequiredVariables(t *testing.T) {
	for _, name := range []string{"DATABASE_URL", "REDIS_URL", "JWT_SECRET", "PORT", "WEBHOOK_SECRET", "ENABLE_EVAL", "LLM_API_KEY", "LOG_LEVEL"} {
		t.Setenv(name, "")
	}

	_, err := LoadConfig()
	if err == nil {
		t.Fatal("LoadConfig() unexpectedly succeeded")
	}
	for _, name := range []string{"DATABASE_URL", "REDIS_URL", "JWT_SECRET"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not mention %s", err, name)
		}
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("PORT", "")
	t.Setenv("ENABLE_EVAL", "")
	t.Setenv("LOG_LEVEL", "")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	if cfg.Port != "8080" || cfg.LogLevel != "info" || cfg.EnableEval {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadConfigRejectsShortJWTSecret(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "too-short")

	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "JWT_SECRET must be at least 16 characters") {
		t.Fatalf("LoadConfig() error = %v, want clear minimum-length error", err)
	}
}
