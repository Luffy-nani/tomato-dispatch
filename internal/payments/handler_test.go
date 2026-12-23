package payments

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
)

func TestWebhookPublicSignatureAndValidation(t *testing.T) {
	const secret = "unit-test-webhook-secret"
	handler := platform.NewRouter(platform.Dependencies{
		PaymentsHandler: NewHandler(nil, secret, nil),
	})
	orderID := uuid.NewString()

	tests := []struct {
		name       string
		body       string
		signature  string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "unsupported type is acknowledged without JWT",
			body:       fmt.Sprintf(`{"id":"evt_1","type":"unknown","data":{"order_id":%q,"amount":1}}`, orderID),
			wantStatus: http.StatusOK,
		},
		{
			name:       "decimal amount is validation error",
			body:       fmt.Sprintf(`{"id":"evt_2","type":"payment.succeeded","data":{"order_id":%q,"amount":1.5}}`, orderID),
			wantStatus: http.StatusUnprocessableEntity, wantCode: "VALIDATION_ERROR",
		},
		{
			name:       "invalid UUID is validation error",
			body:       `{"id":"evt_3","type":"payment.succeeded","data":{"order_id":"not-a-uuid","amount":1}}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "VALIDATION_ERROR",
		},
		{
			name:       "missing signature is unauthorized",
			body:       `{}`,
			wantStatus: http.StatusUnauthorized, wantCode: "INVALID_SIGNATURE",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			signature := tt.signature
			if signature == "" && tt.wantStatus != http.StatusUnauthorized {
				signature = Sign(secret, time.Now().Unix(), []byte(tt.body))
			}
			request := httptest.NewRequest(http.MethodPost, "/api/payments/webhook", strings.NewReader(tt.body))
			if signature != "" {
				request.Header.Set("X-Signature", signature)
			}
			request.Header.Set("Authorization", "Bearer definitely-not-needed")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", response.Code, tt.wantStatus, response.Body.String())
			}
			if tt.wantCode != "" && !strings.Contains(response.Body.String(), `"code":"`+tt.wantCode+`"`) {
				t.Fatalf("body = %s, want code %s", response.Body.String(), tt.wantCode)
			}
			if tt.name == "unsupported type is acknowledged without JWT" &&
				response.Body.String() != `{"status":"ignored"}` {
				t.Fatalf("unknown type response = %s", response.Body.String())
			}
		})
	}
}

func TestWebhookBodyLimitPrecedesSignatureVerification(t *testing.T) {
	handler := NewHandler(nil, "secret", nil)
	body := strings.Repeat("x", maxWebhookBody+1)
	request := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge || !strings.Contains(response.Body.String(), `"code":"PAYLOAD_TOO_LARGE"`) {
		t.Fatalf("response = %d %s, want 413 PAYLOAD_TOO_LARGE", response.Code, response.Body.String())
	}
}

func TestWebhookSignatureFailuresUseSameMessage(t *testing.T) {
	const secret = "unit-test-webhook-secret"
	handler := NewHandler(nil, secret, nil)
	body := []byte(`{"id":"evt_1","type":"unknown","data":{"order_id":"01234567-89ab-cdef-0123-456789abcdef","amount":1}}`)
	now := time.Now().Unix()
	for _, signature := range []string{
		"",
		Sign("another-secret", now, body),
		Sign(secret, now-301, body),
	} {
		request := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(string(body)))
		request.Header.Set("X-Signature", signature)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if !strings.Contains(response.Body.String(), `"message":"invalid signature"`) {
			t.Fatalf("signature failure response = %s", response.Body.String())
		}
	}
}
