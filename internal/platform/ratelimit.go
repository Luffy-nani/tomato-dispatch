package platform

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	RateLimitGeneral         = "general"
	RateLimitLocation        = "location"
	RateLimitUnauthenticated = "unauthenticated"
	RateLimitSupport         = "support"
)

var tokenBucketScript = redis.NewScript(`
local now = redis.call('TIME')
local now_ms = now[1] * 1000 + math.floor(now[2] / 1000)
local tokens = tonumber(redis.call('HGET', KEYS[1], 'tokens'))
local timestamp = tonumber(redis.call('HGET', KEYS[1], 'timestamp'))
local rate = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
if not tokens or not timestamp then
  tokens = burst
  timestamp = now_ms
end
tokens = math.min(burst, tokens + math.max(0, now_ms - timestamp) * rate / 1000)
local allowed = 0
local retry_after_ms = 0
if tokens >= 1 then
  allowed = 1
  tokens = tokens - 1
else
  retry_after_ms = math.max(1, math.ceil((1 - tokens) * 1000 / rate))
end
redis.call('HSET', KEYS[1], 'tokens', tokens, 'timestamp', now_ms)
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return {allowed, math.floor(tokens), retry_after_ms}
`)

type RateLimitResult struct {
	Allowed      bool
	Remaining    int
	RetryAfterMS int64
}

type RateLimiter struct {
	client     redis.UniversalClient
	enabled    bool
	trustProxy bool
	policies   map[string]RateLimitPolicy
	warnMu     sync.Mutex
	warnAt     time.Time
	now        func() time.Time
}

func NewRateLimiter(client redis.UniversalClient, enabled, trustProxy bool, policies map[string]RateLimitPolicy) *RateLimiter {
	return &RateLimiter{
		client: client, enabled: enabled, trustProxy: trustProxy,
		policies: policies, now: time.Now,
	}
}

func (l *RateLimiter) Allow(ctx context.Context, identity, class string) (RateLimitResult, error) {
	policy, ok := l.policies[class]
	if !ok {
		return RateLimitResult{}, fmt.Errorf("unknown rate limit class %q", class)
	}
	ttlMS := int64(math.Ceil(float64(policy.Burst) / policy.RequestsPerSecond * 2000))
	if ttlMS < 1000 {
		ttlMS = 1000
	}
	key := fmt.Sprintf("ratelimit:{%s}:%s", identity, class)
	values, err := tokenBucketScript.Run(ctx, l.client, []string{key},
		policy.RequestsPerSecond, policy.Burst, ttlMS).Int64Slice()
	if err != nil {
		return RateLimitResult{}, err
	}
	if len(values) != 3 {
		return RateLimitResult{}, fmt.Errorf("unexpected rate limit result")
	}
	return RateLimitResult{Allowed: values[0] == 1, Remaining: int(values[1]), RetryAfterMS: values[2]}, nil
}

func (l *RateLimiter) Middleware(class string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if l == nil || !l.enabled {
				next.ServeHTTP(w, r)
				return
			}
			policy, ok := l.policies[class]
			if !ok {
				l.warnRedisFailure(fmt.Errorf("unknown rate limit class %q", class))
				next.ServeHTTP(w, r)
				return
			}
			identity := RateLimitIdentityFromContext(r.Context())
			if identity == "" {
				identity = l.clientIP(r)
			}
			result, err := l.Allow(r.Context(), identity, class)
			if err != nil {
				l.warnRedisFailure(err)
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", policy.Burst))
			w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", result.Remaining))
			if !result.Allowed {
				retrySeconds := (result.RetryAfterMS + 999) / 1000
				w.Header().Set("Retry-After", fmt.Sprintf("%d", retrySeconds))
				WriteError(w, TooManyRequests())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (l *RateLimiter) clientIP(r *http.Request) string {
	if l.trustProxy {
		if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
			if first := strings.TrimSpace(strings.SplitN(forwarded, ",", 2)[0]); first != "" {
				return first
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func (l *RateLimiter) warnRedisFailure(err error) {
	now := l.now()
	l.warnMu.Lock()
	if now.Sub(l.warnAt) >= 10*time.Second {
		l.warnAt = now
		l.warnMu.Unlock()
		slog.Warn("rate limiting unavailable; allowing request", "error", err)
		return
	}
	l.warnMu.Unlock()
}

type rateLimitIdentityKey struct{}

func WithRateLimitIdentity(ctx context.Context, identity string) context.Context {
	return context.WithValue(ctx, rateLimitIdentityKey{}, identity)
}

func RateLimitIdentityFromContext(ctx context.Context) string {
	identity, _ := ctx.Value(rateLimitIdentityKey{}).(string)
	return identity
}
