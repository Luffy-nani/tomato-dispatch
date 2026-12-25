package platform

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"unicode/utf8"
)

type Config struct {
	Port                     string
	DatabaseURL              string
	RedisURL                 string
	JWTSecret                string
	AdminEmail               string
	AdminPassword            string
	WebhookSecret            string
	LocationCity             string
	OfflineAfterSeconds      int
	SweepIntervalSeconds     int
	DispatchRadiusMeters     float64
	DispatchMaxRadiusMeters  float64
	BatchingEnabled          bool
	BatchMaxPickupKM         float64
	BatchMaxDropKM           float64
	SurgeEnabled             bool
	SurgeThreshold           float64
	SurgeMaxMultiplier       float64
	OfferTTLSeconds          int
	DispatchCandidates       int
	WorkerConcurrency        int
	ReconcileIntervalSeconds int
	ETASpeedKMH              float64
	EnableEval               bool
	LLMAPIKey                string
	LLMBaseURL               string
	LLMModel                 string
	LLMTimeoutSeconds        int
	LogLevel                 string
	RateLimitEnabled         bool
	TrustProxy               bool
	RateLimitGeneral         RateLimitPolicy
	RateLimitLocation        RateLimitPolicy
	RateLimitUnauthenticated RateLimitPolicy
	RateLimitSupport         RateLimitPolicy
}

type RateLimitPolicy struct {
	RequestsPerSecond float64
	Burst             int
}

func LoadConfig() (Config, error) {
	cfg := Config{
		Port:                    envOrDefault("PORT", "8080"),
		DatabaseURL:             os.Getenv("DATABASE_URL"),
		RedisURL:                os.Getenv("REDIS_URL"),
		JWTSecret:               os.Getenv("JWT_SECRET"),
		AdminEmail:              os.Getenv("ADMIN_EMAIL"),
		AdminPassword:           os.Getenv("ADMIN_PASSWORD"),
		WebhookSecret:           os.Getenv("WEBHOOK_SECRET"),
		LocationCity:            envOrDefault("LOCATION_CITY", "default"),
		LLMAPIKey:               os.Getenv("LLM_API_KEY"),
		LLMBaseURL:              envOrDefault("LLM_BASE_URL", "https://api.openai.com/v1"),
		LLMModel:                envOrDefault("LLM_MODEL", "gpt-4o-mini"),
		LogLevel:                envOrDefault("LOG_LEVEL", "info"),
		RateLimitEnabled:        true,
		DispatchRadiusMeters:    3000,
		DispatchMaxRadiusMeters: 8000,
		BatchingEnabled:         true,
		SurgeEnabled:            true,
	}

	var missing []string
	for _, required := range []struct{ name, value string }{
		{"DATABASE_URL", cfg.DatabaseURL},
		{"REDIS_URL", cfg.RedisURL},
		{"JWT_SECRET", cfg.JWTSecret},
		{"WEBHOOK_SECRET", cfg.WebhookSecret},
	} {
		if required.value == "" {
			missing = append(missing, required.name)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required environment variables: %v", missing)
	}
	if utf8.RuneCountInString(cfg.JWTSecret) < 16 {
		return Config{}, fmt.Errorf("JWT_SECRET must be at least 16 characters")
	}
	if err := validateURLScheme("DATABASE_URL", cfg.DatabaseURL, "postgres", "postgresql"); err != nil {
		return Config{}, err
	}
	if err := validateURLScheme("REDIS_URL", cfg.RedisURL, "redis", "rediss"); err != nil {
		return Config{}, err
	}
	offlineAfterSeconds, err := positiveIntEnv("OFFLINE_AFTER_SECONDS", 60)
	if err != nil {
		return Config{}, err
	}
	cfg.OfflineAfterSeconds = offlineAfterSeconds
	sweepIntervalSeconds, err := positiveIntEnv("SWEEP_INTERVAL_SECONDS", 10)
	if err != nil {
		return Config{}, err
	}
	cfg.SweepIntervalSeconds = sweepIntervalSeconds
	cfg.OfferTTLSeconds, err = positiveIntEnv("OFFER_TTL_SECONDS", 30)
	if err != nil {
		return Config{}, err
	}
	cfg.DispatchCandidates, err = positiveIntEnv("DISPATCH_CANDIDATES", 10)
	if err != nil {
		return Config{}, err
	}
	cfg.WorkerConcurrency, err = positiveIntEnv("WORKER_CONCURRENCY", 4)
	if err != nil {
		return Config{}, err
	}
	cfg.ReconcileIntervalSeconds, err = positiveIntEnv("RECONCILE_INTERVAL_SECONDS", 5)
	if err != nil {
		return Config{}, err
	}
	cfg.DispatchRadiusMeters, err = positiveFloatEnv("DISPATCH_RADIUS_METERS", 3000)
	if err != nil {
		return Config{}, err
	}
	cfg.DispatchMaxRadiusMeters, err = positiveFloatEnv("DISPATCH_MAX_RADIUS_METERS", 8000)
	if err != nil {
		return Config{}, err
	}
	if cfg.DispatchMaxRadiusMeters < cfg.DispatchRadiusMeters {
		return Config{}, fmt.Errorf("invalid DISPATCH_MAX_RADIUS_METERS: must be at least DISPATCH_RADIUS_METERS")
	}
	cfg.BatchingEnabled, err = boolEnv("BATCHING_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.BatchMaxPickupKM, err = positiveFloatEnv("BATCH_MAX_PICKUP_KM", 1.5)
	if err != nil {
		return Config{}, err
	}
	cfg.BatchMaxDropKM, err = positiveFloatEnv("BATCH_MAX_DROP_KM", 3)
	if err != nil {
		return Config{}, err
	}
	cfg.SurgeEnabled, err = boolEnv("SURGE_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.SurgeThreshold, err = positiveFloatEnv("SURGE_THRESHOLD", 1.5)
	if err != nil {
		return Config{}, err
	}
	cfg.SurgeMaxMultiplier, err = positiveFloatEnv("SURGE_MAX_MULTIPLIER", 2)
	if err != nil {
		return Config{}, err
	}
	if cfg.SurgeMaxMultiplier < 1 {
		return Config{}, fmt.Errorf("invalid SURGE_MAX_MULTIPLIER: must be at least 1")
	}
	cfg.ETASpeedKMH, err = positiveFloatEnv("ETA_SPEED_KMH", 20)
	if err != nil {
		return Config{}, err
	}
	cfg.LLMTimeoutSeconds, err = positiveIntEnv("LLM_TIMEOUT_SECONDS", 8)
	if err != nil {
		return Config{}, err
	}
	cfg.RateLimitEnabled, err = boolEnv("RATE_LIMIT_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.TrustProxy, err = boolEnv("TRUST_PROXY", false)
	if err != nil {
		return Config{}, err
	}
	for _, rateLimit := range []struct {
		name   string
		policy *RateLimitPolicy
		rate   float64
		burst  int
	}{
		{"GENERAL", &cfg.RateLimitGeneral, 50, 100},
		{"LOCATION", &cfg.RateLimitLocation, 5, 20},
		{"UNAUTHENTICATED", &cfg.RateLimitUnauthenticated, 20, 40},
		{"SUPPORT", &cfg.RateLimitSupport, 2, 10},
	} {
		rate, err := positiveFloatEnv("RATE_LIMIT_"+rateLimit.name+"_RPS", rateLimit.rate)
		if err != nil {
			return Config{}, err
		}
		burst, err := positiveIntEnv("RATE_LIMIT_"+rateLimit.name+"_BURST", rateLimit.burst)
		if err != nil {
			return Config{}, err
		}
		*rateLimit.policy = RateLimitPolicy{RequestsPerSecond: rate, Burst: burst}
	}

	enableEval := os.Getenv("ENABLE_EVAL")
	if enableEval != "" {
		parsed, err := strconv.ParseBool(enableEval)
		if err != nil {
			return Config{}, fmt.Errorf("invalid ENABLE_EVAL: must be a boolean")
		}
		cfg.EnableEval = parsed
	}

	return cfg, nil
}

func boolEnv(name string, fallback bool) (bool, error) {
	value := envOrDefault(name, strconv.FormatBool(fallback))
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("invalid %s: must be a boolean", name)
	}
	return parsed, nil
}

func positiveIntEnv(name string, fallback int) (int, error) {
	value, err := strconv.Atoi(envOrDefault(name, strconv.Itoa(fallback)))
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("invalid %s: must be a positive integer", name)
	}
	return value, nil
}

func positiveFloatEnv(name string, fallback float64) (float64, error) {
	value, err := strconv.ParseFloat(envOrDefault(name, strconv.FormatFloat(fallback, 'f', -1, 64)), 64)
	if err != nil || value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid %s: must be a positive number", name)
	}
	return value, nil
}

func validateURLScheme(name, rawURL string, schemes ...string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid %s: must be a URL with a host", name)
	}
	for _, scheme := range schemes {
		if parsed.Scheme == scheme {
			return nil
		}
	}
	return fmt.Errorf("invalid %s: unsupported URL scheme", name)
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
