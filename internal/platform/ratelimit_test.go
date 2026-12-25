package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRateLimiterRedisBehavior(t *testing.T) {
	client := testRateLimitRedis(t)
	tests := []struct {
		name string
		run  func(*testing.T, *RateLimiter)
	}{
		{"burst and standard 429", testRateLimitBurst},
		{"refill", testRateLimitRefill},
		{"independent identities", testRateLimitIdentity},
		{"concurrent requests are atomic", testRateLimitConcurrent},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			limiter := NewRateLimiter(client, true, false, map[string]RateLimitPolicy{
				RateLimitGeneral: {RequestsPerSecond: 20, Burst: 4},
			})
			test.run(t, limiter)
		})
	}
}

func testRateLimitRedis(t *testing.T) *redis.Client {
	t.Helper()
	rawURL := os.Getenv("TEST_REDIS_URL")
	if rawURL == "" {
		rawURL = os.Getenv("REDIS_URL")
	}
	if rawURL == "" {
		t.Skip("TEST_REDIS_URL or REDIS_URL is not set")
	}
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("parse test Redis URL: %v", err)
	}
	client := redis.NewClient(options)
	if err := client.Ping(context.Background()).Err(); err != nil {
		_ = client.Close()
		t.Skipf("test Redis is unavailable: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func testRateLimitBurst(t *testing.T, limiter *RateLimiter) {
	t.Helper()
	limiter.policies[RateLimitGeneral] = RateLimitPolicy{RequestsPerSecond: 0.1, Burst: 4}
	identity := "burst-" + time.Now().Format("150405.000000000")
	for i := 0; i < 4; i++ {
		result, err := limiter.Allow(context.Background(), identity, RateLimitGeneral)
		if err != nil || !result.Allowed {
			t.Fatalf("request %d = %+v, %v; want allowed", i+1, result, err)
		}
	}
	blocked, err := limiter.Allow(context.Background(), identity, RateLimitGeneral)
	if err != nil || blocked.Allowed || blocked.RetryAfterMS <= 0 {
		t.Fatalf("blocked request = %+v, %v; want a positive retry delay", blocked, err)
	}
	wantRetryAfter := strconv.FormatInt((blocked.RetryAfterMS+999)/1000, 10)
	handler := limiter.Middleware(RateLimitGeneral)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request = request.WithContext(WithRateLimitIdentity(request.Context(), identity))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != wantRetryAfter ||
		response.Header().Get("X-RateLimit-Limit") != "4" || response.Header().Get("X-RateLimit-Remaining") != "0" ||
		json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Error.Code != "TOO_MANY_REQUESTS" ||
		body.Error.Message == "" || body.Error.Details == nil {
		t.Fatalf("rate-limited response = %d, headers %v, body %s", response.Code, response.Header(), response.Body.String())
	}
}

func testRateLimitRefill(t *testing.T, limiter *RateLimiter) {
	t.Helper()
	limiter.policies[RateLimitGeneral] = RateLimitPolicy{RequestsPerSecond: 20, Burst: 1}
	identity := "refill-" + time.Now().Format("150405.000000000")
	first, err := limiter.Allow(context.Background(), identity, RateLimitGeneral)
	if err != nil || !first.Allowed {
		t.Fatalf("initial request = %+v, %v", first, err)
	}
	blocked, err := limiter.Allow(context.Background(), identity, RateLimitGeneral)
	if err != nil || blocked.Allowed || blocked.RetryAfterMS <= 0 {
		t.Fatalf("immediate request = %+v, %v; want limited", blocked, err)
	}
	time.Sleep(60 * time.Millisecond)
	refilled, err := limiter.Allow(context.Background(), identity, RateLimitGeneral)
	if err != nil || !refilled.Allowed {
		t.Fatalf("refilled request = %+v, %v; want allowed", refilled, err)
	}
}

func testRateLimitIdentity(t *testing.T, limiter *RateLimiter) {
	t.Helper()
	for _, identity := range []string{"user-a-" + time.Now().Format("150405.000000000"), "user-b-" + time.Now().Format("150405.000000000")} {
		limiter.policies[RateLimitGeneral] = RateLimitPolicy{RequestsPerSecond: 0.1, Burst: 1}
		result, err := limiter.Allow(context.Background(), identity, RateLimitGeneral)
		if err != nil || !result.Allowed {
			t.Fatalf("first request for %s = %+v, %v", identity, result, err)
		}
	}
}

func testRateLimitConcurrent(t *testing.T, limiter *RateLimiter) {
	t.Helper()
	const burst = 16
	const requests = 200
	limiter.policies[RateLimitGeneral] = RateLimitPolicy{RequestsPerSecond: 1, Burst: burst}
	identity := "parallel-" + time.Now().Format("150405.000000000")
	var allowed atomic.Int64
	start := time.Now()
	var group sync.WaitGroup
	for range requests {
		group.Add(1)
		go func() {
			defer group.Done()
			result, err := limiter.Allow(context.Background(), identity, RateLimitGeneral)
			if err == nil && result.Allowed {
				allowed.Add(1)
			}
		}()
	}
	group.Wait()
	maximum := burst + int(time.Since(start).Seconds()) + 1
	if got := int(allowed.Load()); got > maximum {
		t.Fatalf("allowed %d concurrent requests in %s, maximum burst plus refill is %d", got, time.Since(start), maximum)
	}
}

func TestRateLimiterFailsOpenAndUsesProxyIPOnlyWhenTrusted(t *testing.T) {
	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 10 * time.Millisecond, ReadTimeout: 10 * time.Millisecond, WriteTimeout: 10 * time.Millisecond})
	defer down.Close()
	policies := map[string]RateLimitPolicy{RateLimitGeneral: {RequestsPerSecond: 1, Burst: 1}}
	limiter := NewRateLimiter(down, true, false, policies)
	handler := limiter.Middleware(RateLimitGeneral)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "192.0.2.2:4567"
	request.Header.Set("X-Forwarded-For", "192.0.2.3, 10.0.0.1")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("Redis outage blocked request: %d", response.Code)
	}
	if got := limiter.clientIP(request); got != "192.0.2.2" {
		t.Fatalf("untrusted proxy identity = %q, want remote IP", got)
	}
	limiter.trustProxy = true
	if got := limiter.clientIP(request); got != "192.0.2.3" {
		t.Fatalf("trusted proxy identity = %q, want first forwarded IP", got)
	}
}

func TestRateLimiterDisabled(t *testing.T) {
	limiter := NewRateLimiter(nil, false, false, map[string]RateLimitPolicy{
		RateLimitGeneral: {RequestsPerSecond: 1, Burst: 1},
	})
	handler := limiter.Middleware(RateLimitGeneral)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for range 3 {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
		if response.Code != http.StatusNoContent {
			t.Fatalf("disabled limiter returned %d", response.Code)
		}
	}
}

func TestRateLimitIdentityContext(t *testing.T) {
	ctx := WithRateLimitIdentity(context.Background(), "customer-1")
	if got := RateLimitIdentityFromContext(ctx); got != "customer-1" {
		t.Fatalf("identity = %q", got)
	}
	if got := RateLimitIdentityFromContext(context.Background()); got != "" {
		t.Fatalf("empty context identity = %q", got)
	}
}

func TestRateLimitUnknownClassFailsOpen(t *testing.T) {
	limiter := NewRateLimiter(nil, true, false, nil)
	handler := limiter.Middleware("unknown")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("unknown class blocked request: %d", response.Code)
	}
}
