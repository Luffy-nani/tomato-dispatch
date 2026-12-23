package platform

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestLoadConfigReportsAllMissingRequiredVariables(t *testing.T) {
	for _, name := range []string{"DATABASE_URL", "REDIS_URL", "JWT_SECRET", "PORT", "WEBHOOK_SECRET", "ENABLE_EVAL", "LLM_API_KEY", "LOG_LEVEL"} {
		t.Setenv(name, "")
	}

	_, err := LoadConfig()
	if err == nil {
		t.Fatal("LoadConfig() unexpectedly succeeded")
	}
	for _, name := range []string{"DATABASE_URL", "REDIS_URL", "JWT_SECRET", "WEBHOOK_SECRET"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not mention %s", err, name)
		}
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")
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
	t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")

	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "JWT_SECRET must be at least 16 characters") {
		t.Fatalf("LoadConfig() error = %v, want clear minimum-length error", err)
	}
}

func TestLoadConfigRequiresWebhookSecret(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("WEBHOOK_SECRET", "")

	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "WEBHOOK_SECRET") {
		t.Fatalf("LoadConfig() error = %v, want clear missing WEBHOOK_SECRET error", err)
	}
}

func TestLoadConfigParsesPlatformDatabaseAndRedisSchemes(t *testing.T) {
	for _, databaseScheme := range []string{"postgres", "postgresql"} {
		for _, redisScheme := range []string{"redis", "rediss"} {
			t.Run(databaseScheme+"_"+redisScheme, func(t *testing.T) {
				databaseURL := databaseScheme + "://user:pass@db.example.com:5432/app?sslmode=require"
				redisURL := redisScheme + "://user:pass@redis.example.com:6379/0"
				t.Setenv("DATABASE_URL", databaseURL)
				t.Setenv("REDIS_URL", redisURL)
				t.Setenv("JWT_SECRET", "test-secret-long-enough")
				t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")

				cfg, err := LoadConfig()
				if err != nil {
					t.Fatalf("LoadConfig() error = %v", err)
				}
				if _, err := pgxpool.ParseConfig(cfg.DatabaseURL); err != nil {
					t.Fatalf("pgx could not parse %s URL: %v", databaseScheme, err)
				}
				options, err := redis.ParseURL(cfg.RedisURL)
				if err != nil {
					t.Fatalf("go-redis could not parse %s URL: %v", redisScheme, err)
				}
				if (redisScheme == "rediss") != (options.TLSConfig != nil) {
					t.Fatalf("%s URL TLS config = %v", redisScheme, options.TLSConfig)
				}
			})
		}
	}
}
