package platform

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestLoadConfigReportsAllMissingRequiredVariables(t *testing.T) {
	for _, name := range []string{"DATABASE_URL", "REDIS_URL", "JWT_SECRET", "PORT", "WEBHOOK_SECRET", "LOCATION_CITY",
		"OFFLINE_AFTER_SECONDS", "SWEEP_INTERVAL_SECONDS", "ETA_SPEED_KMH", "ENABLE_EVAL", "LLM_API_KEY", "LOG_LEVEL"} {
		t.Setenv(name, "")
	}
	for _, name := range []string{"RATE_LIMIT_ENABLED", "TRUST_PROXY", "RATE_LIMIT_GENERAL_RPS", "RATE_LIMIT_GENERAL_BURST",
		"RATE_LIMIT_LOCATION_RPS", "RATE_LIMIT_LOCATION_BURST", "RATE_LIMIT_UNAUTHENTICATED_RPS",
		"RATE_LIMIT_UNAUTHENTICATED_BURST", "RATE_LIMIT_SUPPORT_RPS", "RATE_LIMIT_SUPPORT_BURST"} {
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
	t.Setenv("LOCATION_CITY", "")
	t.Setenv("OFFLINE_AFTER_SECONDS", "")
	t.Setenv("SWEEP_INTERVAL_SECONDS", "")
	t.Setenv("DISPATCH_RADIUS_METERS", "")
	t.Setenv("DISPATCH_MAX_RADIUS_METERS", "")
	t.Setenv("BATCHING_ENABLED", "")
	t.Setenv("BATCH_MAX_PICKUP_KM", "")
	t.Setenv("BATCH_MAX_DROP_KM", "")
	t.Setenv("SURGE_ENABLED", "")
	t.Setenv("SURGE_THRESHOLD", "")
	t.Setenv("SURGE_MAX_MULTIPLIER", "")
	t.Setenv("OFFER_TTL_SECONDS", "")
	t.Setenv("DISPATCH_CANDIDATES", "")
	t.Setenv("WORKER_CONCURRENCY", "")
	t.Setenv("RECONCILE_INTERVAL_SECONDS", "")
	t.Setenv("ETA_SPEED_KMH", "")
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("LLM_BASE_URL", "")
	t.Setenv("LLM_MODEL", "")
	t.Setenv("LLM_TIMEOUT_SECONDS", "")
	t.Setenv("PORT", "")
	t.Setenv("ENABLE_EVAL", "")
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("RATE_LIMIT_ENABLED", "")
	t.Setenv("TRUST_PROXY", "")
	for _, name := range []string{"RATE_LIMIT_GENERAL_RPS", "RATE_LIMIT_GENERAL_BURST",
		"RATE_LIMIT_LOCATION_RPS", "RATE_LIMIT_LOCATION_BURST", "RATE_LIMIT_UNAUTHENTICATED_RPS",
		"RATE_LIMIT_UNAUTHENTICATED_BURST", "RATE_LIMIT_SUPPORT_RPS", "RATE_LIMIT_SUPPORT_BURST"} {
		t.Setenv(name, "")
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	if cfg.Port != "8080" || cfg.LogLevel != "info" || cfg.EnableEval ||
		cfg.LocationCity != "default" || cfg.OfflineAfterSeconds != 60 || cfg.SweepIntervalSeconds != 10 ||
		cfg.DispatchRadiusMeters != 3000 || cfg.DispatchMaxRadiusMeters != 8000 ||
		!cfg.BatchingEnabled || cfg.BatchMaxPickupKM != 1.5 || cfg.BatchMaxDropKM != 3 ||
		!cfg.SurgeEnabled || cfg.SurgeThreshold != 1.5 || cfg.SurgeMaxMultiplier != 2 ||
		cfg.OfferTTLSeconds != 30 || cfg.DispatchCandidates != 10 ||
		cfg.WorkerConcurrency != 4 || cfg.ReconcileIntervalSeconds != 5 || cfg.ETASpeedKMH != 20 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.LLMAPIKey != "" || cfg.LLMBaseURL != "https://api.openai.com/v1" ||
		cfg.LLMModel != "gpt-4o-mini" || cfg.LLMTimeoutSeconds != 8 {
		t.Fatalf("unexpected LLM config: %+v", cfg)
	}
	if !cfg.RateLimitEnabled || cfg.TrustProxy ||
		cfg.RateLimitGeneral != (RateLimitPolicy{RequestsPerSecond: 50, Burst: 100}) ||
		cfg.RateLimitLocation != (RateLimitPolicy{RequestsPerSecond: 5, Burst: 20}) ||
		cfg.RateLimitUnauthenticated != (RateLimitPolicy{RequestsPerSecond: 20, Burst: 40}) ||
		cfg.RateLimitSupport != (RateLimitPolicy{RequestsPerSecond: 2, Burst: 10}) {
		t.Fatalf("unexpected rate limit config: %+v", cfg)
	}
}

func TestLoadConfigRejectsInvalidBatchAndSurgeSettings(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")

	for _, name := range []string{"BATCH_MAX_PICKUP_KM", "BATCH_MAX_DROP_KM", "SURGE_THRESHOLD", "SURGE_MAX_MULTIPLIER"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "0")
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("LoadConfig() error = %v, want invalid %s", err, name)
			}
		})
	}
	t.Setenv("SURGE_MAX_MULTIPLIER", "0.5")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "SURGE_MAX_MULTIPLIER") {
		t.Fatalf("LoadConfig() error = %v, want multiplier minimum error", err)
	}
	t.Setenv("BATCHING_ENABLED", "not-a-bool")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "BATCHING_ENABLED") {
		t.Fatalf("LoadConfig() error = %v, want invalid batching boolean", err)
	}
	t.Setenv("BATCHING_ENABLED", "true")
	t.Setenv("SURGE_ENABLED", "not-a-bool")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "SURGE_ENABLED") {
		t.Fatalf("LoadConfig() error = %v, want invalid surge boolean", err)
	}
}

func TestLoadConfigRateLimitOverrides(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")
	t.Setenv("RATE_LIMIT_ENABLED", "false")
	t.Setenv("TRUST_PROXY", "true")
	t.Setenv("RATE_LIMIT_GENERAL_RPS", "80")
	t.Setenv("RATE_LIMIT_GENERAL_BURST", "160")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.RateLimitEnabled || !cfg.TrustProxy || cfg.RateLimitGeneral != (RateLimitPolicy{RequestsPerSecond: 80, Burst: 160}) {
		t.Fatalf("unexpected configured rate limits: %+v", cfg)
	}

	t.Setenv("RATE_LIMIT_SUPPORT_BURST", "0")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "RATE_LIMIT_SUPPORT_BURST") {
		t.Fatalf("LoadConfig() error = %v, want invalid support burst", err)
	}
}

func TestLoadConfigRejectsInvalidLLMTimeout(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")
	t.Setenv("LLM_TIMEOUT_SECONDS", "0")

	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "LLM_TIMEOUT_SECONDS") {
		t.Fatalf("LoadConfig() error = %v, want invalid LLM timeout error", err)
	}
}

func TestLoadConfigParsesETASpeed(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")
	t.Setenv("ETA_SPEED_KMH", "25.5")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.ETASpeedKMH != 25.5 {
		t.Fatalf("ETA speed = %v, want 25.5", cfg.ETASpeedKMH)
	}
	t.Setenv("ETA_SPEED_KMH", "0")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ETA_SPEED_KMH") {
		t.Fatalf("LoadConfig() error = %v, want invalid ETA_SPEED_KMH error", err)
	}
}

func TestLoadConfigRejectsNonPositiveLocationIntervals(t *testing.T) {
	for _, name := range []string{"OFFLINE_AFTER_SECONDS", "SWEEP_INTERVAL_SECONDS"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", "postgres://localhost/test")
			t.Setenv("REDIS_URL", "redis://localhost:6379")
			t.Setenv("JWT_SECRET", "test-secret-long-enough")
			t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")
			t.Setenv("LOCATION_CITY", "default")
			t.Setenv("OFFLINE_AFTER_SECONDS", "60")
			t.Setenv("SWEEP_INTERVAL_SECONDS", "10")
			t.Setenv(name, "0")

			_, err := LoadConfig()
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("LoadConfig() error = %v, want invalid %s error", err, name)
			}
		})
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

func TestLoadConfigUsesLocationSettings(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("JWT_SECRET", "test-secret-long-enough")
	t.Setenv("WEBHOOK_SECRET", "test-webhook-secret")
	t.Setenv("LOCATION_CITY", "metro")
	t.Setenv("OFFLINE_AFTER_SECONDS", "90")
	t.Setenv("SWEEP_INTERVAL_SECONDS", "5")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.LocationCity != "metro" || cfg.OfflineAfterSeconds != 90 || cfg.SweepIntervalSeconds != 5 {
		t.Fatalf("location config = %+v", cfg)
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
				t.Setenv("LOCATION_CITY", "default")
				t.Setenv("OFFLINE_AFTER_SECONDS", "60")
				t.Setenv("SWEEP_INTERVAL_SECONDS", "10")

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
