package auth

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestAuthenticatedRateLimitAndExemptEndpoints(t *testing.T) {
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
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Skipf("test Redis is unavailable: %v", err)
	}

	limiter := platform.NewRateLimiter(client, true, false, map[string]platform.RateLimitPolicy{
		platform.RateLimitGeneral: {RequestsPerSecond: 50, Burst: 100},
	})
	issuer := NewTokenIssuer("rate-limit-integration-secret")
	token, err := issuer.Issue(uuid.NewString(), "customer", "")
	if err != nil {
		t.Fatal(err)
	}
	exemptHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := platform.NewRouter(platform.Dependencies{
		AuthHandler: NewHandler(nil, issuer, limiter), TrackingHandler: exemptHandler,
		PaymentsHandler: exemptHandler, EvalHandler: exemptHandler,
	})
	call := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	want := `{"error":{"code":"TOO_MANY_REQUESTS","message":"too many requests","details":{}}}`
	rateLimited := 0
	for i := 0; i < 300; i++ {
		response := call("/api/ping-auth")
		if response.Code == http.StatusTooManyRequests {
			rateLimited++
			if response.Body.String() != want || response.Header().Get("Retry-After") == "" ||
				response.Header().Get("X-RateLimit-Limit") != "100" || response.Header().Get("X-RateLimit-Remaining") != "0" {
				t.Fatalf("limited response = %d, headers %v, body %s", response.Code, response.Header(), response.Body.String())
			}
		} else if response.Code != http.StatusOK {
			t.Fatalf("authenticated request %d status = %d, want 200 or 429", i+1, response.Code)
		}
	}
	if rateLimited == 0 {
		t.Fatal("300 authenticated requests did not trigger rate limiting")
	}
	for i := 0; i < 300; i++ {
		response := call("/healthz")
		if response.Code == http.StatusTooManyRequests || response.Header().Get("Retry-After") != "" {
			t.Fatalf("health check %d was rate-limited: %d %v", i+1, response.Code, response.Header())
		}
	}
	for _, endpoint := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/readyz"},
		{http.MethodGet, "/docs"},
		{http.MethodGet, "/openapi.yaml"},
		{http.MethodPost, "/api/payments/webhook"},
		{http.MethodPost, "/api/eval/actors"},
		{http.MethodGet, "/api/orders/00000000-0000-4000-8000-000000000001/track"},
	} {
		request := httptest.NewRequest(endpoint.method, endpoint.path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code == http.StatusTooManyRequests || response.Header().Get("Retry-After") != "" {
			t.Errorf("exempt endpoint %s %s was rate-limited: %d %v", endpoint.method, endpoint.path, response.Code, response.Header())
		}
	}
}
