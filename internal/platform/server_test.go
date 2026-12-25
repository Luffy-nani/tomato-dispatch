package platform

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

type fakeHealthChecker struct {
	err error
}

func (f fakeHealthChecker) Ping(context.Context) error { return f.err }

type delayedHealthChecker struct{}

func (delayedHealthChecker) Ping(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestRouterStandardErrors(t *testing.T) {
	handler := NewRouter(Dependencies{})
	tests := []struct {
		name   string
		method string
		path   string
		status int
		body   string
	}{
		{"unknown route", http.MethodGet, "/nope", http.StatusNotFound, `{"error":{"code":"NOT_FOUND","message":"resource not found","details":{}}}`},
		{"wrong method", http.MethodDelete, "/healthz", http.StatusMethodNotAllowed, `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed","details":{}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(tt.method, tt.path, nil))
			if recorder.Code != tt.status || recorder.Body.String() != tt.body {
				t.Errorf("got %d %q, want %d %q", recorder.Code, recorder.Body.String(), tt.status, tt.body)
			}
		})
	}
}

func TestRouterMountsSupportHandlerUnderAPIPath(t *testing.T) {
	handler := NewRouter(Dependencies{
		SupportHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/support/ask" {
				t.Errorf("support handler path = %q, want /support/ask", r.URL.Path)
			}
			w.WriteHeader(http.StatusNoContent)
		}),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/support/ask", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("POST /api/support/ask status = %d, want 204", response.Code)
	}
}

func TestRouterMountsDispatchSurgeHandlerUnderAPIPath(t *testing.T) {
	handler := NewRouter(Dependencies{
		DispatchSurgeHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/surge" {
				t.Errorf("surge handler path = %q, want /surge", r.URL.Path)
			}
			w.WriteHeader(http.StatusNoContent)
		}),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/dispatch/surge", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("GET /api/dispatch/surge status = %d, want 204", response.Code)
	}
}

func TestRecovererReturnsStandardInternalError(t *testing.T) {
	router := chi.NewRouter()
	router.Use(RequestID, AccessLog, Recoverer)
	router.Get("/panic", func(http.ResponseWriter, *http.Request) {
		panic("private stack details")
	})
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/panic", nil))

	want := `{"error":{"code":"INTERNAL_ERROR","message":"internal server error","details":{}}}`
	if recorder.Code != http.StatusInternalServerError || recorder.Body.String() != want {
		t.Fatalf("got %d %q, want %d %q", recorder.Code, recorder.Body.String(), http.StatusInternalServerError, want)
	}
}

func TestHealthzDegradedWhenDependencyFails(t *testing.T) {
	handler := NewRouter(Dependencies{
		Postgres: fakeHealthChecker{},
		Redis:    fakeHealthChecker{err: errors.New("unavailable")},
	})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	want := `{"checks":{"postgres":"ok","redis":"down"},"status":"degraded"}`
	if recorder.Code != http.StatusServiceUnavailable || recorder.Body.String() != want {
		t.Fatalf("got %d %q, want %d %q", recorder.Code, recorder.Body.String(), http.StatusServiceUnavailable, want)
	}
}

func TestHealthEndpointsArePublicAndBounded(t *testing.T) {
	handler := NewRouter(Dependencies{
		Postgres: fakeHealthChecker{},
		Redis:    delayedHealthChecker{},
	})
	start := time.Now()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /healthz status = %d, want 503", response.Code)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("GET /healthz took %s, want under 2s", elapsed)
	}
}

func TestReadyzRequiresMigrationsAndDependencies(t *testing.T) {
	tests := []struct {
		name       string
		deps       Dependencies
		wantStatus int
	}{
		{
			name:       "migrations not complete",
			deps:       Dependencies{Postgres: fakeHealthChecker{}, Redis: fakeHealthChecker{}},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "dependency unavailable",
			deps: Dependencies{
				Postgres: fakeHealthChecker{}, Redis: fakeHealthChecker{err: errors.New("unavailable")},
				MigrationsReady: true,
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "all ready",
			deps: Dependencies{
				Postgres: fakeHealthChecker{}, Redis: fakeHealthChecker{}, MigrationsReady: true,
			},
			wantStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			NewRouter(tt.deps).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if response.Code != tt.wantStatus {
				t.Fatalf("GET /readyz status = %d, want %d: %s", response.Code, tt.wantStatus, response.Body.String())
			}
		})
	}
}

func TestOpenAPIRoutesMatchRouter(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openAPISpec, &spec); err != nil {
		t.Fatalf("OpenAPI spec is invalid YAML: %v", err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	router := NewRouter(Dependencies{
		AuthHandler: handler, OrdersHandler: handler, TrackingHandler: handler,
		PaymentsHandler: handler, RiderHandler: handler, SupportHandler: handler,
		DispatchSurgeHandler: handler,
		EvalHandler:          handler,
	})
	if err := chi.Walk(router.(chi.Routes), func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if path == "/docs" || path == "/openapi.yaml" {
			return nil
		}
		operations, ok := spec.Paths[path]
		if !ok {
			t.Errorf("router route %s %s is missing from OpenAPI", method, path)
			return nil
		}
		if _, ok := operations[strings.ToLower(method)]; !ok {
			t.Errorf("router method %s %s is missing from OpenAPI", method, path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAPIDocsEndpoints(t *testing.T) {
	handler := NewRouter(Dependencies{})
	for _, test := range []struct {
		path        string
		contentType string
		body        string
	}{
		{"/docs", "text/html", "SwaggerUIBundle"},
		{"/openapi.yaml", "application/yaml", "openapi: 3.0.3"},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), test.contentType) ||
			!strings.Contains(response.Body.String(), test.body) {
			t.Errorf("GET %s = %d, %q, %q", test.path, response.Code, response.Header().Get("Content-Type"), response.Body.String())
		}
	}
}
