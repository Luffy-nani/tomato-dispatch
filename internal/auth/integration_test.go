package auth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
)

func TestRegisterAndLoginRoles(t *testing.T) {
	pool := newAuthTestPool(t)
	issuer := NewTokenIssuer("integration-test-secret-long-enough")
	handler := authHTTPHandler(pool, issuer)

	for _, role := range []string{"customer", "restaurant", "rider"} {
		t.Run(role, func(t *testing.T) {
			email := " " + strings.ToUpper(uuid.NewString()) + "@Example.com "
			request := map[string]any{
				"email": email, "password": "password-123", "name": "Test User", "role": role,
			}
			if role == "restaurant" {
				request["restaurant_name"] = "Test Restaurant"
				request["lat"] = 0.0
				request["lng"] = 0.0
			}
			registered := callAuthHandler(t, handler, http.MethodPost, "/auth/register", request, "")
			if registered.Code != http.StatusCreated {
				t.Fatalf("register status = %d, response %s", registered.Code, registered.Body.String())
			}
			var registerResponse AuthResponse
			if err := json.Unmarshal(registered.Body.Bytes(), &registerResponse); err != nil {
				t.Fatal(err)
			}
			if registerResponse.User.Email != strings.ToLower(strings.TrimSpace(email)) || registerResponse.User.Role != role {
				t.Fatalf("unexpected registered user: %+v", registerResponse.User)
			}
			if role == "customer" && registerResponse.User.ProfileID != "" {
				t.Fatalf("customer profile_id = %q, want empty", registerResponse.User.ProfileID)
			}
			if (role == "rider" || role == "restaurant") && registerResponse.User.ProfileID == "" {
				t.Fatalf("%s profile_id is empty", role)
			}
			claims, err := issuer.Parse(registerResponse.Token)
			if err != nil {
				t.Fatal(err)
			}
			if claims.Subject != registerResponse.User.ID {
				t.Fatalf("token sub = %q, want user id %q", claims.Subject, registerResponse.User.ID)
			}
			if claims.ProfileID != registerResponse.User.ProfileID {
				t.Fatalf("token pid = %q, want profile_id %q", claims.ProfileID, registerResponse.User.ProfileID)
			}
			if role == "customer" {
				me := callAuthHandler(t, handler, http.MethodGet, "/auth/me", nil, "Bearer "+registerResponse.Token)
				var meResponse map[string]User
				if me.Code != http.StatusOK || json.Unmarshal(me.Body.Bytes(), &meResponse) != nil {
					t.Fatalf("GET /auth/me failed: %d %s", me.Code, me.Body.String())
				}
				if meResponse["user"].ID != registerResponse.User.ID || meResponse["user"].Role != role {
					t.Fatalf("GET /auth/me returned unexpected user: %+v", meResponse["user"])
				}
			}
			if role == "rider" || role == "restaurant" {
				table := role + "s"
				var profileCount int
				if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table+" WHERE id = $1 AND user_id = $2",
					registerResponse.User.ProfileID, registerResponse.User.ID).Scan(&profileCount); err != nil {
					t.Fatal(err)
				}
				if profileCount != 1 {
					t.Fatalf("%s profile was not persisted", role)
				}
			}

			login := callAuthHandler(t, handler, http.MethodPost, "/auth/login", map[string]string{
				"email": strings.ToLower(email), "password": "password-123",
			}, "")
			if login.Code != http.StatusOK {
				t.Fatalf("login status = %d, response %s", login.Code, login.Body.String())
			}
			var loginResponse AuthResponse
			if err := json.Unmarshal(login.Body.Bytes(), &loginResponse); err != nil {
				t.Fatal(err)
			}
			if loginResponse.User.ID != registerResponse.User.ID || loginResponse.User.ProfileID != registerResponse.User.ProfileID {
				t.Fatalf("login user differs: %+v, want %+v", loginResponse.User, registerResponse.User)
			}
		})
	}
}

func TestConcurrentDuplicateRegistrationAndCredentialErrors(t *testing.T) {
	pool := newAuthTestPool(t)
	handler := authHTTPHandler(pool, NewTokenIssuer("integration-test-secret-long-enough"))
	email := strings.ToLower(uuid.NewString()) + "@example.com"
	request := Registration{Email: email, Password: "password-123", Name: "Test", Role: "customer"}

	var wait sync.WaitGroup
	statuses := make(chan int, 2)
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			recorder := callAuthHandler(t, handler, http.MethodPost, "/auth/register", request, "")
			statuses <- recorder.Code
		}()
	}
	wait.Wait()
	close(statuses)
	var created, conflicts int
	for status := range statuses {
		switch status {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			t.Errorf("concurrent registration status = %d, want 201 or 409", status)
		}
	}
	if created != 1 || conflicts != 1 {
		t.Fatalf("successful registrations = %d and conflicts = %d, want one each", created, conflicts)
	}

	goodLogin := callAuthHandler(t, handler, http.MethodPost, "/auth/login", LoginRequest{
		Email: email, Password: "password-123",
	}, "")
	wrongPassword := callAuthHandler(t, handler, http.MethodPost, "/auth/login", LoginRequest{
		Email: email, Password: "wrong-password",
	}, "")
	unknownEmail := callAuthHandler(t, handler, http.MethodPost, "/auth/login", LoginRequest{
		Email: uuid.NewString() + "@example.com", Password: "wrong-password",
	}, "")
	if goodLogin.Code != http.StatusOK {
		t.Fatalf("login using original email casing returned %d: %s", goodLogin.Code, goodLogin.Body.String())
	}
	if wrongPassword.Code != http.StatusUnauthorized || unknownEmail.Code != http.StatusUnauthorized ||
		wrongPassword.Body.String() != unknownEmail.Body.String() {
		t.Fatalf("credential failures differ: wrong=%d %s unknown=%d %s",
			wrongPassword.Code, wrongPassword.Body.String(), unknownEmail.Code, unknownEmail.Body.String())
	}
	if !strings.Contains(wrongPassword.Body.String(), `"message":"invalid email or password"`) {
		t.Fatalf("unexpected credential error message: %s", wrongPassword.Body.String())
	}
}

func TestAuthRoleAndAdminValidation(t *testing.T) {
	pool := newAuthTestPool(t)
	handler := authHTTPHandler(pool, NewTokenIssuer("integration-test-secret-long-enough"))
	adminRegistration := callAuthHandler(t, handler, http.MethodPost, "/auth/register", Registration{
		Email: "admin@example.com", Password: "password-123", Name: "Admin", Role: "admin",
	}, "")
	if adminRegistration.Code != http.StatusUnprocessableEntity {
		t.Fatalf("admin registration status = %d, body: %s", adminRegistration.Code, adminRegistration.Body.String())
	}

	customerToken, err := NewTokenIssuer("integration-test-secret-long-enough").Issue(uuid.NewString(), "customer", "")
	if err != nil {
		t.Fatal(err)
	}
	adminPing := callAuthHandler(t, handler, http.MethodGet, "/admin/ping", nil, "Bearer "+customerToken)
	if adminPing.Code != http.StatusForbidden {
		t.Fatalf("customer admin-ping status = %d, body: %s", adminPing.Code, adminPing.Body.String())
	}
	noToken := callAuthHandler(t, handler, http.MethodGet, "/ping-auth", nil, "")
	if noToken.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated ping status = %d, body: %s", noToken.Code, noToken.Body.String())
	}
}

func TestSeedAdminDoesNotOverwriteExistingPassword(t *testing.T) {
	pool := newAuthTestPool(t)
	service := NewService(pool, NewTokenIssuer("integration-test-secret-long-enough"))
	ctx := context.Background()
	email := strings.ToUpper(uuid.NewString()) + "@Example.com"
	if err := service.SeedAdmin(ctx, email, "initial-password"); err != nil {
		t.Fatal(err)
	}
	if err := service.SeedAdmin(ctx, email, "replacement-password"); err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := pool.QueryRow(ctx, "SELECT password_hash FROM users WHERE email = $1", strings.ToLower(email)).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("initial-password")); err != nil {
		t.Fatal("seeded admin password was unexpectedly overwritten")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("replacement-password")); err == nil {
		t.Fatal("replacement password unexpectedly matches the stored hash")
	}
}

func authHTTPHandler(pool *pgxpool.Pool, issuer *TokenIssuer) http.Handler {
	return platform.NewRouter(platform.Dependencies{AuthHandler: NewHandler(pool, issuer)})
}

func callAuthHandler(t *testing.T, handler http.Handler, method, path string, body any, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader io.Reader = strings.NewReader("")
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		bodyReader = strings.NewReader(string(encoded))
	}
	request := httptest.NewRequest(method, "/api"+path, bodyReader)
	request.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func newAuthTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	rawURL := os.Getenv("TEST_DATABASE_URL")
	if rawURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, rawURL)
	if err != nil {
		t.Fatalf("connect to TEST_DATABASE_URL: %v", err)
	}
	if err := adminPool.Ping(ctx); err != nil {
		adminPool.Close()
		t.Fatalf("ping TEST_DATABASE_URL: %v", err)
	}

	schema := "auth_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		adminPool.Close()
		t.Fatalf("create test schema: %v", err)
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsedURL.Query()
	query.Set("search_path", schema)
	parsedURL.RawQuery = query.Encode()
	scopedURL := parsedURL.String()
	if _, err := platform.RunMigrations(ctx, scopedURL); err != nil {
		t.Fatalf("apply auth test migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, scopedURL)
	if err != nil {
		t.Fatalf("open auth test pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		adminPool.Close()
	})
	return pool
}
