package platform

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"unicode/utf8"
)

type Config struct {
	Port          string
	DatabaseURL   string
	RedisURL      string
	JWTSecret     string
	AdminEmail    string
	AdminPassword string
	WebhookSecret string
	EnableEval    bool
	LLMAPIKey     string
	LogLevel      string
}

func LoadConfig() (Config, error) {
	cfg := Config{
		Port:          envOrDefault("PORT", "8080"),
		DatabaseURL:   os.Getenv("DATABASE_URL"),
		RedisURL:      os.Getenv("REDIS_URL"),
		JWTSecret:     os.Getenv("JWT_SECRET"),
		AdminEmail:    os.Getenv("ADMIN_EMAIL"),
		AdminPassword: os.Getenv("ADMIN_PASSWORD"),
		WebhookSecret: os.Getenv("WEBHOOK_SECRET"),
		LLMAPIKey:     os.Getenv("LLM_API_KEY"),
		LogLevel:      envOrDefault("LOG_LEVEL", "info"),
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
