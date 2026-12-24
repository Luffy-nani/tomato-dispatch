package platform

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteErrorConstructors(t *testing.T) {
	tests := []struct {
		name string
		err  *APIError
		want string
	}{
		{"not found", NotFound(), `{"error":{"code":"NOT_FOUND","message":"resource not found","details":{}}}`},
		{"method not allowed", MethodNotAllowed(), `{"error":{"code":"METHOD_NOT_ALLOWED","message":"method not allowed","details":{}}}`},
		{"bad request", BadRequest(), `{"error":{"code":"BAD_REQUEST","message":"bad request","details":{}}}`},
		{"unauthenticated", Unauthenticated(), `{"error":{"code":"UNAUTHENTICATED","message":"authentication required","details":{}}}`},
		{"forbidden", Forbidden(), `{"error":{"code":"FORBIDDEN","message":"forbidden","details":{}}}`},
		{"conflict", Conflict(), `{"error":{"code":"CONFLICT","message":"conflict","details":{}}}`},
		{"validation", Validation(nil), `{"error":{"code":"VALIDATION_ERROR","message":"validation failed","details":{}}}`},
		{"too many requests", TooManyRequests(), `{"error":{"code":"TOO_MANY_REQUESTS","message":"too many requests","details":{}}}`},
		{"service unavailable", ServiceUnavailable(), `{"error":{"code":"SERVICE_UNAVAILABLE","message":"service unavailable","details":{}}}`},
		{"internal", Internal(), `{"error":{"code":"INTERNAL_ERROR","message":"internal server error","details":{}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			WriteError(recorder, tt.err)
			if recorder.Body.String() != tt.want {
				t.Errorf("body = %q, want %q", recorder.Body.String(), tt.want)
			}
			if recorder.Code != tt.err.Status {
				t.Errorf("status = %d, want %d", recorder.Code, tt.err.Status)
			}
		})
	}
}

func TestWriteErrorDoesNotExposeInternalCause(t *testing.T) {
	recorder := httptest.NewRecorder()
	WriteError(recorder, &APIError{
		Status: 500, Code: "DATABASE_ERROR", Message: "database password leaked",
		Details: map[string]any{"cause": "database password leaked"},
	})

	if strings.Contains(recorder.Body.String(), "database password leaked") {
		t.Fatalf("internal cause leaked in response: %s", recorder.Body.String())
	}
	want := `{"error":{"code":"INTERNAL_ERROR","message":"internal server error","details":{}}}`
	if recorder.Body.String() != want {
		t.Fatalf("body = %q, want %q", recorder.Body.String(), want)
	}
}
