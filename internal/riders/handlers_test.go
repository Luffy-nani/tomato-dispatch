package riders

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
)

type forbiddenDatabaseAccess struct{}

func (forbiddenDatabaseAccess) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	panic("database access before authorization")
}

func (forbiddenDatabaseAccess) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("database access before authorization")
}

func TestRiderLocationAuthorizationAndMalformedID(t *testing.T) {
	issuer := auth.NewTokenIssuer("rider-handler-unit-test-secret")
	riderID, otherID := uuid.NewString(), uuid.NewString()
	riderToken := issueToken(t, issuer, uuid.NewString(), "rider", riderID)
	otherToken := issueToken(t, issuer, uuid.NewString(), "rider", otherID)
	customerToken := issueToken(t, issuer, uuid.NewString(), "customer", "")
	adminToken := issueToken(t, issuer, uuid.NewString(), "admin", "")
	handler := platform.NewRouter(platform.Dependencies{
		RiderHandler: NewHandler(forbiddenDatabaseAccess{}, issuer, nil, nil),
	})

	tests := []struct {
		name       string
		id         string
		token      string
		wantStatus int
		wantCode   string
	}{
		{"missing token", riderID, "", http.StatusUnauthorized, "UNAUTHENTICATED"},
		{"different rider", riderID, otherToken, http.StatusForbidden, "FORBIDDEN"},
		{"customer", riderID, customerToken, http.StatusForbidden, "FORBIDDEN"},
		{"admin cannot ping", riderID, adminToken, http.StatusForbidden, "FORBIDDEN"},
		{"malformed rider ID", "not-a-uuid", riderToken, http.StatusNotFound, "NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := riderRequest(handler, http.MethodPost, "/api/riders/"+tt.id+"/location", `{}`, tt.token)
			assertRiderError(t, response, tt.wantStatus, tt.wantCode)
		})
	}
}

func TestRiderLocationValidation(t *testing.T) {
	issuer := auth.NewTokenIssuer("rider-handler-validation-secret")
	riderID := uuid.NewString()
	token := issueToken(t, issuer, uuid.NewString(), "rider", riderID)
	handler := platform.NewRouter(platform.Dependencies{
		RiderHandler: NewHandler(forbiddenDatabaseAccess{}, issuer, nil, nil),
	})
	tests := []struct {
		name string
		body string
	}{
		{"latitude too high", `{"lat":91,"lng":0}`},
		{"longitude too high", `{"lat":0,"lng":181}`},
		{"missing fields", `{}`},
		{"string values", `{"lat":"1","lng":"2"}`},
		{"not a finite number", `{"lat":"NaN","lng":"Inf"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := riderRequest(handler, http.MethodPost, "/api/riders/"+riderID+"/location", tt.body, token)
			assertRiderError(t, response, http.StatusUnprocessableEntity, "VALIDATION_ERROR")
		})
	}

	oversized := `{"lat":0,"lng":0,"accuracy":"` + strings.Repeat("x", maxLocationBody) + `"}`
	response := riderRequest(handler, http.MethodPost, "/api/riders/"+riderID+"/location", oversized, token)
	assertRiderError(t, response, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
}

func TestRiderLocationRedisFailureReturnsServiceUnavailable(t *testing.T) {
	issuer := auth.NewTokenIssuer("rider-handler-redis-failure-secret")
	riderID := uuid.NewString()
	token := issueToken(t, issuer, uuid.NewString(), "rider", riderID)
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	handler := platform.NewRouter(platform.Dependencies{
		RiderHandler: NewHandler(forbiddenDatabaseAccess{}, issuer, NewLocationStore(client, "closed"), nil),
	})
	response := riderRequest(handler, http.MethodPost, "/api/riders/"+riderID+"/location", `{"lat":1,"lng":2}`, token)
	want := `{"error":{"code":"SERVICE_UNAVAILABLE","message":"service unavailable","details":{}}}`
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != want {
		t.Fatalf("Redis failure response = %d %s, want 503 %s", response.Code, response.Body.String(), want)
	}
}

func issueToken(t *testing.T, issuer *auth.TokenIssuer, userID, role, profileID string) string {
	t.Helper()
	token, err := issuer.Issue(userID, role, profileID)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func riderRequest(handler http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func assertRiderError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if response.Code != status || !strings.Contains(response.Body.String(), `"code":"`+code+`"`) {
		t.Fatalf("rider API error = %d %s, want status %d and code %s", response.Code, response.Body.String(), status, code)
	}
}
