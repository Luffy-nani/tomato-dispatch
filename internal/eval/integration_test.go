package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDisabledRouteReturnsNotFound(t *testing.T) {
	handler := platform.NewRouter(platform.Dependencies{})
	response := request(t, handler, nil)
	want := `{"error":{"code":"NOT_FOUND","message":"resource not found","details":{}}}`
	if response.Code != http.StatusNotFound || response.Body.String() != want {
		t.Fatalf("got %d %q, want %d %q", response.Code, response.Body.String(), http.StatusNotFound, want)
	}

}

func TestEvalActorsIntegration(t *testing.T) {
	pool := newEvalTestPool(t)
	issuer := auth.NewTokenIssuer("eval-integration-test-secret")
	handler := platform.NewRouter(platform.Dependencies{
		AuthHandler: auth.NewHandler(pool, issuer),
		EvalHandler: NewHandler(pool, issuer),
	})
	near := testCoordinates(12.9716, 77.5946)
	response := request(t, handler, map[string]any{
		"riders": 3, "restaurants": 2, "customers": 4, "near": near, "rider_capacity": 2,
	})
	if response.Code != http.StatusOK {
		t.Fatalf("create actors status = %d, body: %s", response.Code, response.Body.String())
	}
	actors := decodeActors(t, response)
	if len(actors.Riders) != 3 || len(actors.Restaurants) != 2 || len(actors.Customers) != 4 {
		t.Fatalf("unexpected actor counts: riders=%d restaurants=%d customers=%d",
			len(actors.Riders), len(actors.Restaurants), len(actors.Customers))
	}

	for _, actor := range actors.Riders {
		claims := assertTokenAccess(t, handler, issuer, actor.Token, "rider", actor.ID)
		var userID string
		var status string
		var load, capacity int
		if err := pool.QueryRow(context.Background(),
			"SELECT user_id, status, load, capacity FROM riders WHERE id = $1", actor.ID,
		).Scan(&userID, &status, &load, &capacity); err != nil {
			t.Fatal(err)
		}
		if userID != claims.Subject || status != "offline" || load != 0 || capacity != 2 || actor.Capacity != 2 {
			t.Fatalf("rider row/response mismatch: user=%s claims=%s status=%s load=%d capacity=%d actor=%+v",
				userID, claims.Subject, status, load, capacity, actor)
		}
	}
	for _, actor := range actors.Restaurants {
		claims := assertTokenAccess(t, handler, issuer, actor.Token, "restaurant", actor.ID)
		var userID string
		var lat, lng float64
		if err := pool.QueryRow(context.Background(),
			"SELECT user_id, lat, lng FROM restaurants WHERE id = $1", actor.ID,
		).Scan(&userID, &lat, &lng); err != nil {
			t.Fatal(err)
		}
		if userID != claims.Subject || haversineKM(*near.Lat, *near.Lng, lat, lng) > 2.2 {
			t.Fatalf("restaurant row mismatch or too far from near: %+v, user=%s, coordinates=(%f,%f)",
				actor, userID, lat, lng)
		}
	}
	for _, actor := range actors.Customers {
		claims := assertTokenAccess(t, handler, issuer, actor.Token, "customer", "")
		if actor.ID != claims.Subject {
			t.Fatalf("customer id %q is not users.id %q", actor.ID, claims.Subject)
		}
	}

	defaults := request(t, handler, map[string]any{
		"riders": 1, "near": near,
	})
	if defaults.Code != http.StatusOK {
		t.Fatalf("default-capacity request status = %d, body: %s", defaults.Code, defaults.Body.String())
	}
	defaultActors := decodeActors(t, defaults)
	if len(defaultActors.Riders) != 1 || defaultActors.Riders[0].Capacity != 2 {
		t.Fatalf("omitted rider_capacity did not default to 2: %+v", defaultActors.Riders)
	}
	var defaultCapacity int
	if err := pool.QueryRow(context.Background(),
		"SELECT capacity FROM riders WHERE id = $1", defaultActors.Riders[0].ID,
	).Scan(&defaultCapacity); err != nil {
		t.Fatal(err)
	}
	if defaultCapacity != 2 {
		t.Fatalf("stored default rider capacity = %d, want 2", defaultCapacity)
	}
	zeroCapacity := request(t, handler, map[string]any{
		"riders": 1, "near": near, "rider_capacity": 0,
	})
	var zeroActors actorsResult
	if zeroCapacity.Code == http.StatusOK {
		zeroActors = decodeActors(t, zeroCapacity)
	}
	if zeroCapacity.Code != http.StatusOK || len(zeroActors.Riders) != 1 || zeroActors.Riders[0].Capacity != 2 {
		t.Fatalf("zero rider_capacity did not default to 2: %d %s", zeroCapacity.Code, zeroCapacity.Body.String())
	}
	emptyLists := request(t, handler, map[string]any{"customers": 1, "near": near})
	if emptyLists.Code != http.StatusOK {
		t.Fatalf("empty-list request status = %d, body: %s", emptyLists.Code, emptyLists.Body.String())
	}
	if empty := decodeActors(t, emptyLists); len(empty.Riders) != 0 || empty.Riders == nil ||
		len(empty.Restaurants) != 0 || empty.Restaurants == nil {
		t.Fatalf("zero-count lists are not empty arrays: %+v", empty)
	}

	assertValidationError(t, handler, map[string]any{"riders": 501, "near": near})
	assertValidationError(t, handler, map[string]any{"near": near})
	assertValidationError(t, handler, map[string]any{"riders": 1})
	assertValidationError(t, handler, map[string]any{"riders": 1, "near": map[string]any{"lat": 0}})
	assertValidationError(t, handler, map[string]any{"riders": 1, "near": map[string]any{"lat": 95, "lng": 0}})
	assertValidationError(t, handler, map[string]any{"riders": 1, "near": near, "rider_capacity": 11})

	assertAtomicRollback(t, pool, handler, near)
	assertPerformance(t, handler, near)
}

type actorsResult struct {
	Riders      []rider   `json:"riders"`
	Restaurants []profile `json:"restaurants"`
	Customers   []profile `json:"customers"`
}

func decodeActors(t *testing.T, response *httptest.ResponseRecorder) actorsResult {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response object: %v", err)
	}
	if len(raw) != 3 {
		t.Fatalf("response has %d top-level keys, want exactly 3: %v", len(raw), raw)
	}
	for _, key := range []string{"riders", "restaurants", "customers"} {
		value, ok := raw[key]
		if !ok {
			t.Fatalf("response missing %q key: %v", key, raw)
		}
		if string(value) == "null" {
			t.Fatalf("response %q list is null", key)
		}
	}
	assertObjectKeys(t, raw["riders"], "id", "token", "capacity")
	assertObjectKeys(t, raw["restaurants"], "id", "token")
	assertObjectKeys(t, raw["customers"], "id", "token")
	var result actorsResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode actors: %v", err)
	}
	return result
}

func assertObjectKeys(t *testing.T, raw json.RawMessage, expected ...string) {
	t.Helper()
	var objects []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &objects); err != nil {
		t.Fatalf("decode list objects: %v", err)
	}
	for i, object := range objects {
		if len(object) != len(expected) {
			t.Errorf("object %d has %d keys, want %d: %v", i, len(object), len(expected), object)
			continue
		}
		for _, key := range expected {
			if _, ok := object[key]; !ok {
				t.Errorf("object %d missing %q key: %v", i, key, object)
			}
		}
	}
}

func assertTokenAccess(t *testing.T, handler http.Handler, issuer *auth.TokenIssuer, token, role, profileID string) *auth.Claims {
	t.Helper()
	claims, err := issuer.Parse(token)
	if err != nil {
		t.Fatalf("parse %s token: %v", role, err)
	}
	if claims.Role != role || claims.ProfileID != profileID || claims.Subject == "" {
		t.Fatalf("%s claims = role %q pid %q sub %q", role, claims.Role, claims.ProfileID, claims.Subject)
	}
	ping := requestPath(t, handler, http.MethodGet, "/api/ping-auth", nil, token)
	if ping.Code != http.StatusOK {
		t.Errorf("%s GET /api/ping-auth status = %d: %s", role, ping.Code, ping.Body.String())
	}
	adminPing := requestPath(t, handler, http.MethodGet, "/api/admin/ping", nil, token)
	if adminPing.Code != http.StatusForbidden {
		t.Errorf("%s GET /api/admin/ping status = %d, want 403: %s", role, adminPing.Code, adminPing.Body.String())
	}
	return claims
}

func assertValidationError(t *testing.T, handler http.Handler, body any) {
	t.Helper()
	response := request(t, handler, body)
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if response.Code != http.StatusUnprocessableEntity || json.Unmarshal(response.Body.Bytes(), &envelope) != nil ||
		envelope.Error.Code != "VALIDATION_ERROR" {
		t.Errorf("validation response = %d %s, want 422 VALIDATION_ERROR", response.Code, response.Body.String())
	}
}

func assertAtomicRollback(t *testing.T, pool *pgxpool.Pool, handler http.Handler, near *coordinates) {
	t.Helper()
	ctx := context.Background()
	var usersBefore, ridersBefore int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&usersBefore); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM riders").Scan(&ridersBefore); err != nil {
		t.Fatal(err)
	}
	_, err := pool.Exec(ctx, `
		CREATE FUNCTION eval_fail_restaurant_insert() RETURNS trigger
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected eval insert failure'; END $$`)
	if err != nil {
		t.Fatalf("create failure injection function: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TRIGGER eval_fail_restaurant_insert BEFORE INSERT ON restaurants
		FOR EACH ROW EXECUTE FUNCTION eval_fail_restaurant_insert()`); err != nil {
		t.Fatalf("create failure injection trigger: %v", err)
	}
	response := request(t, handler, map[string]any{"riders": 2, "restaurants": 1, "near": near})
	if _, err := pool.Exec(ctx, "DROP TRIGGER eval_fail_restaurant_insert ON restaurants"); err != nil {
		t.Fatalf("remove failure injection trigger: %v", err)
	}
	if _, err := pool.Exec(ctx, "DROP FUNCTION eval_fail_restaurant_insert()"); err != nil {
		t.Fatalf("remove failure injection function: %v", err)
	}
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("injected failure status = %d, body: %s", response.Code, response.Body.String())
	}
	var usersAfter, ridersAfter int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&usersAfter); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM riders").Scan(&ridersAfter); err != nil {
		t.Fatal(err)
	}
	if usersAfter != usersBefore || ridersAfter != ridersBefore {
		t.Fatalf("failed transaction left rows: users %d->%d, riders %d->%d",
			usersBefore, usersAfter, ridersBefore, ridersAfter)
	}
}

func assertPerformance(t *testing.T, handler http.Handler, near *coordinates) {
	t.Helper()
	start := time.Now()
	response := request(t, handler, map[string]any{
		"riders": 500, "restaurants": 500, "customers": 500, "near": near,
	})
	elapsed := time.Since(start)
	if response.Code != http.StatusOK {
		t.Fatalf("1500-actor request status = %d, body: %s", response.Code, response.Body.String())
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("1500-actor request took %s, want under 5s", elapsed)
	}
}

func request(t *testing.T, handler http.Handler, body any) *httptest.ResponseRecorder {
	t.Helper()
	return requestPath(t, handler, http.MethodPost, "/api/eval/actors", body, "")
}

func requestPath(t *testing.T, handler http.Handler, method, path string, body any, token string) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func newEvalTestPool(t *testing.T) *pgxpool.Pool {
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

	schema := "eval_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
		t.Fatalf("apply eval test migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, scopedURL)
	if err != nil {
		t.Fatalf("open eval test pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		adminPool.Close()
	})
	return pool
}

func haversineKM(lat1, lng1, lat2, lng2 float64) float64 {
	const earthRadiusKM = 6371.0
	toRadians := math.Pi / 180
	dLat := (lat2 - lat1) * toRadians
	dLng := (lng2 - lng1) * toRadians
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*toRadians)*math.Cos(lat2*toRadians)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * earthRadiusKM * math.Asin(math.Sqrt(a))
}

func testCoordinates(lat, lng float64) *coordinates {
	return &coordinates{Lat: &lat, Lng: &lng}
}
