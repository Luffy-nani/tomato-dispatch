package payments

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/orders"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const integrationWebhookSecret = "payment-integration-secret"

type paymentTestEnv struct {
	pool            *pgxpool.Pool
	handler         http.Handler
	restaurantToken string
}

func TestPaymentWebhookIntegration(t *testing.T) {
	env := newPaymentTestEnv(t)

	t.Run("success replay duplicate payment and status endpoint", func(t *testing.T) {
		orderID := env.createOrder(t, "PLACED", "PENDING", 50000)
		eventID := "evt_" + uuid.NewString()
		body := paymentBody(eventID, "payment.succeeded", orderID, 50000)

		first := sendWebhook(env.handler, body, Sign(integrationWebhookSecret, time.Now().Unix(), body))
		assertWebhookResult(t, first, http.StatusOK, "processed")
		acceptedAt := env.acceptedAt(t, orderID)
		if !acceptedAt.Valid {
			t.Fatal("accepted_at was not set")
		}
		env.assertOrder(t, orderID, "ACCEPTED", "PAID")
		if env.eventCount(t, orderID, "ORDER_PAID") != 1 || env.eventCount(t, orderID, "STATUS_CHANGED") != 1 {
			t.Fatal("successful payment must write one ORDER_PAID and one STATUS_CHANGED event")
		}
		var transitionPayload []byte
		if err := env.pool.QueryRow(context.Background(),
			"SELECT payload FROM order_events WHERE order_id = $1 AND type = 'STATUS_CHANGED'", orderID).
			Scan(&transitionPayload); err != nil {
			t.Fatal(err)
		}
		var transition map[string]any
		if err := json.Unmarshal(transitionPayload, &transition); err != nil {
			t.Fatal(err)
		}
		if transition["actor_role"] != "system" {
			t.Fatalf("status transition actor_role = %v, want system", transition["actor_role"])
		}
		if env.paymentEventCount(t, eventID) != 1 {
			t.Fatal("successful payment event was not persisted exactly once")
		}
		status := sendJSON(env.handler, "/api/orders/"+orderID+"/status", `{"status":"ACCEPTED"}`, env.restaurantToken)
		if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"status":"ACCEPTED"`) {
			t.Fatalf("paid ACCEPTED request = %d %s", status.Code, status.Body.String())
		}

		replay := sendWebhook(env.handler, body, Sign(integrationWebhookSecret, time.Now().Unix(), body))
		assertWebhookResult(t, replay, http.StatusOK, "duplicate")
		if got := env.acceptedAt(t, orderID); got.Time != acceptedAt.Time {
			t.Fatalf("accepted_at changed on replay: %v -> %v", acceptedAt.Time, got.Time)
		}
		if env.paymentEventCount(t, eventID) != 1 || env.eventCount(t, orderID, "ORDER_PAID") != 1 {
			t.Fatal("same event replay added payment/order events")
		}

		otherID := "evt_" + uuid.NewString()
		other := paymentBody(otherID, "payment.succeeded", orderID, 50000)
		assertWebhookResult(t, sendWebhook(env.handler, other, Sign(integrationWebhookSecret, time.Now().Unix(), other)), http.StatusOK, "processed")
		if env.eventCount(t, orderID, "DUPLICATE_PAYMENT") != 1 {
			t.Fatal("different event ID for paid order did not add DUPLICATE_PAYMENT")
		}
		if got := env.acceptedAt(t, orderID); got.Time != acceptedAt.Time {
			t.Fatalf("accepted_at changed on different event: %v -> %v", acceptedAt.Time, got.Time)
		}
	})

	t.Run("concurrent identical delivery is idempotent", func(t *testing.T) {
		orderID := env.createOrder(t, "PLACED", "PENDING", 50000)
		eventID := "evt_" + uuid.NewString()
		body := paymentBody(eventID, "payment.succeeded", orderID, 50000)
		signature := Sign(integrationWebhookSecret, time.Now().Unix(), body)

		const requests = 30
		responses := make([]*httptest.ResponseRecorder, requests)
		var wait sync.WaitGroup
		for i := range requests {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				responses[index] = sendWebhook(env.handler, body, signature)
			}(i)
		}
		wait.Wait()
		processed, duplicates := 0, 0
		for i, response := range responses {
			result := decodeWebhookResult(t, response)
			if response.Code != http.StatusOK {
				t.Fatalf("delivery %d returned %d %s", i, response.Code, response.Body.String())
			}
			switch result.Status {
			case "processed":
				processed++
			case "duplicate":
				duplicates++
			default:
				t.Fatalf("delivery %d status = %q", i, result.Status)
			}
		}
		if processed != 1 || duplicates != requests-1 {
			t.Fatalf("processed=%d duplicates=%d, want 1 and %d", processed, duplicates, requests-1)
		}
		if env.paymentEventCount(t, eventID) != 1 || env.eventCount(t, orderID, "ORDER_PAID") != 1 ||
			env.eventCount(t, orderID, "STATUS_CHANGED") != 1 {
			t.Fatal("concurrent delivery wrote more than one payment transition")
		}
	})

	t.Run("signature failures do not record payment", func(t *testing.T) {
		for _, scenario := range []struct {
			name      string
			signature func([]byte) string
			tamper    bool
			wantCode  string
		}{
			{"forged secret", func(body []byte) string { return Sign("another-secret", time.Now().Unix(), body) }, false, "INVALID_SIGNATURE"},
			{"tampered body", func(body []byte) string { return Sign(integrationWebhookSecret, time.Now().Unix(), body) }, true, "INVALID_SIGNATURE"},
			{"missing header", func([]byte) string { return "" }, false, "INVALID_SIGNATURE"},
			{"expired timestamp", func(body []byte) string { return Sign(integrationWebhookSecret, time.Now().Unix()-301, body) }, false, "SIGNATURE_EXPIRED"},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				orderID := env.createOrder(t, "PLACED", "PENDING", 50000)
				eventID := "evt_" + uuid.NewString()
				body := paymentBody(eventID, "payment.succeeded", orderID, 50000)
				actualBody := body
				if scenario.tamper {
					actualBody = append(append([]byte(nil), body...), ' ')
				}
				response := sendWebhook(env.handler, actualBody, scenario.signature(body))
				assertAPIError(t, response, http.StatusUnauthorized, scenario.wantCode)
				env.assertOrder(t, orderID, "PLACED", "PENDING")
				if env.paymentEventCount(t, eventID) != 0 {
					t.Fatal("invalid signature recorded a payment event")
				}
			})
		}
	})

	t.Run("amount mismatch rolls back and later correct payment succeeds", func(t *testing.T) {
		orderID := env.createOrder(t, "PLACED", "PENDING", 50000)
		eventID := "evt_" + uuid.NewString()
		wrong := paymentBody(eventID, "payment.succeeded", orderID, 49999)
		response := sendWebhook(env.handler, wrong, Sign(integrationWebhookSecret, time.Now().Unix(), wrong))
		assertAPIError(t, response, http.StatusUnprocessableEntity, "AMOUNT_MISMATCH")
		if !strings.Contains(response.Body.String(), `"expected":50000`) ||
			!strings.Contains(response.Body.String(), `"received":49999`) {
			t.Fatalf("amount mismatch details = %s", response.Body.String())
		}
		env.assertOrder(t, orderID, "PLACED", "PENDING")
		if env.paymentEventCount(t, eventID) != 0 {
			t.Fatal("mismatched payment was not rolled back")
		}
		correct := paymentBody(eventID, "payment.succeeded", orderID, 50000)
		assertWebhookResult(t, sendWebhook(env.handler, correct, Sign(integrationWebhookSecret, time.Now().Unix(), correct)), http.StatusOK, "processed")
	})

	t.Run("missing order and invalid order ID", func(t *testing.T) {
		eventID := "evt_" + uuid.NewString()
		body := paymentBody(eventID, "payment.succeeded", uuid.NewString(), 50000)
		assertAPIError(t, sendWebhook(env.handler, body, Sign(integrationWebhookSecret, time.Now().Unix(), body)), http.StatusNotFound, "NOT_FOUND")
		if env.paymentEventCount(t, eventID) != 0 {
			t.Fatal("unknown order payment event was recorded")
		}

		badOrder := paymentBody("evt_"+uuid.NewString(), "payment.succeeded", "not-a-uuid", 50000)
		assertAPIError(t, sendWebhook(env.handler, badOrder, Sign(integrationWebhookSecret, time.Now().Unix(), badOrder)),
			http.StatusUnprocessableEntity, "VALIDATION_ERROR")
	})

	t.Run("unknown type is ignored and payment failure is recorded", func(t *testing.T) {
		unknownID := "evt_" + uuid.NewString()
		unknown := paymentBody(unknownID, "payment.refunded", uuid.NewString(), 100)
		assertWebhookResult(t, sendWebhook(env.handler, unknown, Sign(integrationWebhookSecret, time.Now().Unix(), unknown)), http.StatusOK, "ignored")
		if env.paymentEventCount(t, unknownID) != 0 {
			t.Fatal("unknown event type touched payment_events")
		}

		orderID := env.createOrder(t, "PLACED", "PENDING", 50000)
		eventID := "evt_" + uuid.NewString()
		failed := paymentBody(eventID, "payment.failed", orderID, 50000)
		assertWebhookResult(t, sendWebhook(env.handler, failed, Sign(integrationWebhookSecret, time.Now().Unix(), failed)), http.StatusOK, "processed")
		env.assertOrder(t, orderID, "PLACED", "FAILED")
		if env.eventCount(t, orderID, "PAYMENT_FAILED") != 1 || env.paymentEventCount(t, eventID) != 1 {
			t.Fatal("failed payment did not persist its audit events")
		}
	})

	t.Run("paid after cancellation remains cancelled", func(t *testing.T) {
		orderID := env.createOrder(t, "CANCELLED", "PENDING", 50000)
		eventID := "evt_" + uuid.NewString()
		body := paymentBody(eventID, "payment.succeeded", orderID, 50000)
		assertWebhookResult(t, sendWebhook(env.handler, body, Sign(integrationWebhookSecret, time.Now().Unix(), body)), http.StatusOK, "processed")
		env.assertOrder(t, orderID, "CANCELLED", "PAID")
		var payloadBody []byte
		if err := env.pool.QueryRow(context.Background(),
			"SELECT payload FROM order_events WHERE order_id = $1 AND type = 'PAID_AFTER_CANCEL'", orderID).Scan(&payloadBody); err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(payloadBody, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["needs_refund"] != true {
			t.Fatalf("PAID_AFTER_CANCEL payload = %v", payload)
		}
	})

	t.Run("status endpoint still requires payment", func(t *testing.T) {
		orderID := env.createOrder(t, "ACCEPTED", "PENDING", 50000)
		response := sendJSON(env.handler, "/api/orders/"+orderID+"/status", `{"status":"ACCEPTED"}`, env.restaurantToken)
		assertAPIError(t, response, http.StatusConflict, "PAYMENT_REQUIRED")
	})
}

func newPaymentTestEnv(t *testing.T) *paymentTestEnv {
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
	schema := "payments_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		adminPool.Close()
		t.Fatalf("create payment test schema: %v", err)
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
		t.Fatalf("apply payment test migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, scopedURL)
	if err != nil {
		t.Fatalf("open payment test pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		adminPool.Close()
	})

	issuer := auth.NewTokenIssuer("payment-integration-auth-secret")
	restaurantUserID, restaurantID := uuid.NewString(), uuid.NewString()
	if _, err := pool.Exec(ctx,
		"INSERT INTO users (id, email, password_hash, role, name) VALUES ($1, $2, 'test', 'restaurant', 'Restaurant')",
		restaurantUserID, restaurantUserID+"@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		"INSERT INTO restaurants (id, user_id, name, lat, lng) VALUES ($1, $2, 'Restaurant', 12.9, 77.5)",
		restaurantID, restaurantUserID); err != nil {
		t.Fatal(err)
	}
	token, err := issuer.Issue(restaurantUserID, "restaurant", restaurantID)
	if err != nil {
		t.Fatal(err)
	}
	return &paymentTestEnv{
		pool: pool, restaurantToken: token,
		handler: platform.NewRouter(platform.Dependencies{
			PaymentsHandler: NewHandler(pool, integrationWebhookSecret, nil),
			OrdersHandler:   orders.NewHandler(pool, issuer, nil),
		}),
	}
}

func (e *paymentTestEnv) createOrder(t *testing.T, status, paymentStatus string, total int64) string {
	t.Helper()
	ctx := context.Background()
	customerID := uuid.NewString()
	if _, err := e.pool.Exec(ctx,
		"INSERT INTO users (id, email, password_hash, role, name) VALUES ($1, $2, 'test', 'customer', 'Customer')",
		customerID, customerID+"@example.com"); err != nil {
		t.Fatal(err)
	}
	var restaurantID string
	if err := e.pool.QueryRow(ctx, "SELECT id::text FROM restaurants LIMIT 1").Scan(&restaurantID); err != nil {
		t.Fatal(err)
	}
	orderID := uuid.NewString()
	_, err := e.pool.Exec(ctx, `
		INSERT INTO orders (id, customer_id, restaurant_id, status, payment_status, total_paise,
			delivery_fee_paise, prep_minutes, pickup_lat, pickup_lng, drop_lat, drop_lng)
		VALUES ($1, $2, $3, $4, $5, $6, 0, 15, 12.9, 77.5, 13, 77.5)`,
		orderID, customerID, restaurantID, status, paymentStatus, total)
	if err != nil {
		t.Fatal(err)
	}
	return orderID
}

func (e *paymentTestEnv) assertOrder(t *testing.T, orderID, wantStatus, wantPayment string) {
	t.Helper()
	var status, paymentStatus string
	if err := e.pool.QueryRow(context.Background(),
		"SELECT status, payment_status FROM orders WHERE id = $1", orderID).Scan(&status, &paymentStatus); err != nil {
		t.Fatal(err)
	}
	if status != wantStatus || paymentStatus != wantPayment {
		t.Fatalf("order state = %s/%s, want %s/%s", status, paymentStatus, wantStatus, wantPayment)
	}
}

func (e *paymentTestEnv) acceptedAt(t *testing.T, orderID string) pgtype.Timestamptz {
	t.Helper()
	var value pgtype.Timestamptz
	if err := e.pool.QueryRow(context.Background(), "SELECT accepted_at FROM orders WHERE id = $1", orderID).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func (e *paymentTestEnv) eventCount(t *testing.T, orderID, eventType string) int {
	t.Helper()
	var count int
	if err := e.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM order_events WHERE order_id = $1 AND type = $2", orderID, eventType).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func (e *paymentTestEnv) paymentEventCount(t *testing.T, eventID string) int {
	t.Helper()
	var count int
	if err := e.pool.QueryRow(context.Background(), "SELECT count(*) FROM payment_events WHERE event_id = $1", eventID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func paymentBody(eventID, eventType, orderID string, amount int64) []byte {
	return []byte(fmt.Sprintf(`{"id":%q,"type":%q,"data":{"order_id":%q,"amount":%d}}`,
		eventID, eventType, orderID, amount))
}

func sendWebhook(handler http.Handler, body []byte, signature string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/api/payments/webhook", strings.NewReader(string(body)))
	if signature != "" {
		request.Header.Set("X-Signature", signature)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func sendJSON(handler http.Handler, path, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func assertWebhookResult(t *testing.T, response *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("webhook status = %d, want %d: %s", response.Code, status, response.Body.String())
	}
	result := decodeWebhookResult(t, response)
	if result.Status != want {
		t.Fatalf("webhook result = %q, want %q", result.Status, want)
	}
}

func decodeWebhookResult(t *testing.T, response *httptest.ResponseRecorder) webhookResponse {
	t.Helper()
	var result webhookResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode webhook result: %v: %s", err, response.Body.String())
	}
	return result
}

func assertAPIError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if response.Code != status || !strings.Contains(response.Body.String(), `"code":"`+code+`"`) {
		t.Fatalf("API error = %d %s, want %d code %s", response.Code, response.Body.String(), status, code)
	}
}
