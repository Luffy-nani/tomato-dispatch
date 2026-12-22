package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestTokenIssuerClaimsAndAlgorithmValidation(t *testing.T) {
	issuer := NewTokenIssuer("a-secret-long-enough-for-tests")
	userID := uuid.NewString()
	token, err := issuer.Issue(userID, "rider", "profile-123")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := issuer.Parse(token)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if claims.Subject != userID || claims.Role != "rider" || claims.ProfileID != "profile-123" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
	if claims.ExpiresAt == nil || claims.IssuedAt == nil || claims.ExpiresAt.Sub(claims.IssuedAt.Time) != TokenLifetime {
		t.Fatalf("unexpected token timestamps: %+v", claims.RegisteredClaims)
	}
	if _, err := NewTokenIssuer("another-secret-long-enough").Parse(token); err == nil {
		t.Fatal("Parse() accepted a token signed with another secret")
	}

	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
		Role: "customer",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   uuid.NewString(),
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
		},
	}).SignedString([]byte("a-secret-long-enough-for-tests"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Parse(expired); err == nil {
		t.Fatal("Parse() accepted an expired token")
	}

	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, Claims{
		Role: "customer",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   uuid.NewString(),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Parse(unsigned); err == nil {
		t.Fatal("Parse() accepted alg=none")
	}
}

func TestAuthenticateAndRequireRole(t *testing.T) {
	issuer := NewTokenIssuer("a-secret-long-enough-for-tests")
	token, err := issuer.Issue(uuid.NewString(), "customer", "")
	if err != nil {
		t.Fatal(err)
	}
	handler := issuer.Authenticate(RequireRole("admin")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	for _, test := range []struct {
		name       string
		authHeader string
		wantStatus int
		wantBody   string
	}{
		{"missing token", "", http.StatusUnauthorized, `{"error":{"code":"UNAUTHENTICATED","message":"authentication required","details":{}}}`},
		{"forbidden role", "Bearer " + token, http.StatusForbidden, `{"error":{"code":"FORBIDDEN","message":"forbidden","details":{}}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Set("Authorization", test.authHeader)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != test.wantStatus || recorder.Body.String() != test.wantBody {
				t.Fatalf("got %d %q, want %d %q", recorder.Code, recorder.Body.String(), test.wantStatus, test.wantBody)
			}
		})
	}
}

func TestAuthHandlerValidationAndMethodErrorsUseEnvelope(t *testing.T) {
	handler := NewHandler(nil, NewTokenIssuer("a-secret-long-enough-for-tests"))
	tests := []struct {
		name        string
		method      string
		path        string
		body        string
		wantStatus  int
		wantCode    string
		wantDetails []string
	}{
		{
			name: "admin role rejected", method: http.MethodPost, path: "/auth/register",
			body:       `{"email":"admin@example.com","password":"password","name":"Admin","role":"admin"}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "VALIDATION_ERROR", wantDetails: []string{"role"},
		},
		{
			name: "restaurant profile required", method: http.MethodPost, path: "/auth/register",
			body:       `{"email":"restaurant@example.com","password":"password","name":"Restaurant","role":"restaurant"}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "VALIDATION_ERROR",
			wantDetails: []string{"restaurant_name", "lat", "lng"},
		},
		{
			name: "wrong method", method: http.MethodGet, path: "/auth/register",
			wantStatus: http.StatusMethodNotAllowed, wantCode: "METHOD_NOT_ALLOWED",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, test.wantStatus, recorder.Body.String())
			}
			var envelope struct {
				Error struct {
					Code    string         `json:"code"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("response is not JSON: %v", err)
			}
			if envelope.Error.Code != test.wantCode || envelope.Error.Details == nil {
				t.Fatalf("unexpected error envelope: %+v", envelope.Error)
			}
			fields, _ := envelope.Error.Details["fields"].(map[string]any)
			for _, name := range test.wantDetails {
				if _, exists := fields[name]; !exists {
					t.Errorf("validation details omit json field %q: %#v", name, envelope.Error.Details)
				}
			}
		})
	}
}
