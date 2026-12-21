package platform

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

type fakeHealthChecker struct {
	err error
}

func (f fakeHealthChecker) Ping(context.Context) error { return f.err }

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
