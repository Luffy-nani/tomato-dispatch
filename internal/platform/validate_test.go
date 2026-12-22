package platform

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type validationRequest struct {
	Email    string `json:"email" validate:"required,email"`
	Password string `json:"password" validate:"required,min=8"`
}

func TestDecodeAndValidateErrors(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		contentType string
		wantStatus  int
		wantCode    string
	}{
		{"bad email", `{"email":"bad","password":"long-enough"}`, "application/json", http.StatusUnprocessableEntity, "VALIDATION_ERROR"},
		{"short password", `{"email":"a@example.com","password":"short"}`, "application/json", http.StatusUnprocessableEntity, "VALIDATION_ERROR"},
		{"unknown field", `{"email":"a@example.com","password":"long-enough","extra":true}`, "application/json", http.StatusBadRequest, "BAD_REQUEST"},
		{"malformed", `{"email":`, "application/json", http.StatusBadRequest, "BAD_REQUEST"},
		{"wrong content type", `{"email":"a@example.com","password":"long-enough"}`, "text/plain", http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE"},
		{"too large", `{"email":"a@example.com","password":"` + strings.Repeat("x", 1<<20) + `"}`, "application/json", http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
			request.Header.Set("Content-Type", test.contentType)
			recorder := httptest.NewRecorder()
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var dst validationRequest
				if err := DecodeAndValidate(w, r, &dst); err != nil {
					WriteError(w, err)
					return
				}
			})
			handler.ServeHTTP(recorder, request)
			if recorder.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d, body: %s", recorder.Code, test.wantStatus, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), `"code":"`+test.wantCode+`"`) ||
				!strings.Contains(recorder.Body.String(), `"details":`) ||
				!bytes.Contains(recorder.Body.Bytes(), []byte(`"error":`)) {
				t.Fatalf("response is not the standard error shape: %s", recorder.Body.String())
			}
			if test.name == "bad email" && !strings.Contains(recorder.Body.String(), `"email":"must be a valid email"`) {
				t.Fatalf("email validation details use the wrong field or message: %s", recorder.Body.String())
			}
		})
	}
}

func TestDecodeAndValidateRejectsTrailingJSON(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"email":"a@example.com","password":"long-enough"} {}`))
	request.Header.Set("Content-Type", "application/json")
	err := DecodeAndValidate(httptest.NewRecorder(), request, &validationRequest{})
	if err == nil {
		t.Fatal("DecodeAndValidate() accepted trailing JSON")
	}
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.Code != "BAD_REQUEST" {
		t.Fatalf("error = %#v, want BAD_REQUEST", err)
	}
}
