package orders

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
)

type fakeEnqueuer struct {
	mu   sync.Mutex
	jobs []string
	err  error
}

func (e *fakeEnqueuer) Enqueue(_ context.Context, orderID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.jobs = append(e.jobs, orderID)
	return e.err
}

func (e *fakeEnqueuer) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.jobs...)
}

func TestParseCreateRequestIsLenientAndNormalizesAliases(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{
		"restaurant_id":"01234567-89ab-cdef-0123-456789abcdef",
		"items":[{"name":"Soup","quantity":2,"price_paise":125}],
		"delivery_location":{"lat":12.5,"lng":77.5},
		"future_field":"accepted"
	}`))
	request.Header.Set("Content-Type", "application/json")
	parsed, err := parseCreateRequest(httptest.NewRecorder(), request)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.PrepMinutes != 15 || len(parsed.Items) != 1 || parsed.Items[0] != (OrderItem{Name: "Soup", Qty: 2, Price: 125}) {
		t.Fatalf("unexpected normalized request: %+v", parsed)
	}
	if parsed.Drop == nil || *parsed.Drop != (Location{Lat: 12.5, Lng: 77.5}) {
		t.Fatalf("unexpected delivery location: %+v", parsed.Drop)
	}
}

func TestParseCreateRequestRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"empty items", `{"restaurant_id":"01234567-89ab-cdef-0123-456789abcdef","items":[]}`},
		{"null price", `{"restaurant_id":"01234567-89ab-cdef-0123-456789abcdef","items":[{"name":"Soup","qty":1,"price":null}]}`},
		{"partial coordinates", `{"restaurant_id":"01234567-89ab-cdef-0123-456789abcdef","items":[{"name":"Soup","qty":1,"price":0}],"lat":12}`},
		{"invalid coordinates", `{"restaurant_id":"01234567-89ab-cdef-0123-456789abcdef","items":[{"name":"Soup","qty":1,"price":0}],"drop":{"lat":91,"lng":0}}`},
		{"null prep minutes", `{"restaurant_id":"01234567-89ab-cdef-0123-456789abcdef","items":[{"name":"Soup","qty":1,"price":0}],"prep_minutes":null}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(tt.body))
			request.Header.Set("Content-Type", "application/json")
			if _, err := parseCreateRequest(httptest.NewRecorder(), request); err == nil {
				t.Fatal("expected invalid request to be rejected")
			}
		})
	}
}

func TestCreateAuthAndIdempotencyHeaderValidationWithoutDatabase(t *testing.T) {
	issuer := auth.NewTokenIssuer("order-test-secret-at-least-sixteen")
	handler := platform.NewRouter(platform.Dependencies{
		OrdersHandler: NewHandler(nil, issuer, nil),
	})
	customerToken, err := issuer.Issue("01234567-89ab-cdef-0123-456789abcdef", "customer", "")
	if err != nil {
		t.Fatal(err)
	}
	restaurantToken, err := issuer.Issue("11234567-89ab-cdef-0123-456789abcdef", "restaurant", "21234567-89ab-cdef-0123-456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name        string
		token       string
		wantStatus  int
		wantCode    string
		idempotency string
	}{
		{"missing key", customerToken, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED", ""},
		{"wrong role", restaurantToken, http.StatusForbidden, "FORBIDDEN", ""},
		{"no token", "", http.StatusUnauthorized, "UNAUTHENTICATED", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{}`))
			request.Header.Set("Content-Type", "application/json")
			if tt.token != "" {
				request.Header.Set("Authorization", "Bearer "+tt.token)
			}
			if tt.idempotency != "" {
				request.Header.Set("Idempotency-Key", tt.idempotency)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tt.wantStatus || !strings.Contains(response.Body.String(), `"code":"`+tt.wantCode+`"`) {
				t.Fatalf("response = %d %s, want status %d and error %s", response.Code, response.Body.String(), tt.wantStatus, tt.wantCode)
			}
		})
	}
}

