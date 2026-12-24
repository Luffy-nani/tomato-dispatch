package orders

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

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type testActor struct {
	userID    string
	profileID string
	token     string
	role      string
}

type orderTestEnv struct {
	pool        *pgxpool.Pool
	handler     http.Handler
	issuer      *auth.TokenIssuer
	enqueuer    *fakeEnqueuer
	customer    testActor
	customer2   testActor
	restaurant  testActor
	restaurant2 testActor
	rider       testActor
	rider2      testActor
	admin       testActor
}

func TestOrderAPIIntegration(t *testing.T) {
	env := newOrderTestEnv(t)
	t.Run("create validation and stored order", func(t *testing.T) {
		missingKey := orderRequest(env.handler, http.MethodPost, "/api/orders", validCreateBody(env.restaurant.profileID), env.customer.token, "")
		assertError(t, missingKey, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
		empty := orderRequest(env.handler, http.MethodPost, "/api/orders", `{"restaurant_id":"`+env.restaurant.profileID+`","items":[]}`, env.customer.token, "empty-items")
		assertError(t, empty, http.StatusUnprocessableEntity, "VALIDATION_ERROR")
		badRestaurant := orderRequest(env.handler, http.MethodPost, "/api/orders",
			`{"restaurant_id":"`+uuid.NewString()+`","items":[{"name":"Tea","qty":1,"price":90}]}`, env.customer.token, "bad-restaurant")
		assertError(t, badRestaurant, http.StatusUnprocessableEntity, "VALIDATION_ERROR")

		body := `{"restaurant_id":"` + env.restaurant.profileID + `","items":[{"name":"Tea","quantity":2,"unit_price":125},{"name":"Bread","qty":1,"price":200}],"extra":"accepted"}`
		created := orderRequest(env.handler, http.MethodPost, "/api/orders", body, env.customer.token, "create-success")
		if created.Code != http.StatusCreated {
			t.Fatalf("create status = %d, body: %s", created.Code, created.Body.String())
		}
		order := decodeOrder(t, created)
		if order.Total != 450 || order.Status != "PLACED" || order.PaymentStatus != "PENDING" ||
			order.PrepMinutes != 15 || len(order.Items) != 2 || order.Items[0] != (OrderItem{Name: "Tea", Qty: 2, Price: 125}) ||
			order.Items[1] != (OrderItem{Name: "Bread", Qty: 1, Price: 200}) {
			t.Fatalf("created order contents = %+v", order)
		}
		if order.Pickup != (Location{Lat: 12.9716, Lng: 77.5946}) {
			t.Fatalf("pickup = %+v, want restaurant location", order.Pickup)
		}
		if order.Drop.Lat <= order.Pickup.Lat || order.RiderID != nil || order.CancelReason != nil {
			t.Fatalf("unexpected default drop or nullable order fields: %+v", order)
		}
		assertOrderPersistence(t, env.pool, order)
	})

	t.Run("idempotency replay and customer scope", func(t *testing.T) {
		body := validCreateBody(env.restaurant.profileID)
		first := orderRequest(env.handler, http.MethodPost, "/api/orders", body, env.customer.token, "replay-key")
		second := orderRequest(env.handler, http.MethodPost, "/api/orders", body, env.customer.token, "replay-key")
		if first.Code != http.StatusCreated || second.Code != http.StatusCreated ||
			first.Body.String() != second.Body.String() || second.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatalf("replay responses differ: first=%d %s second=%d %s header=%q",
				first.Code, first.Body.String(), second.Code, second.Body.String(), second.Header().Get("Idempotent-Replayed"))
		}
		reformatted := ` { "items" : [ { "price":300,"qty":1,"name":"Noodles" } ], "restaurant_id" : "` +
			env.restaurant.profileID + `", "prep_minutes":15 } `
		canonicalReplay := orderRequest(env.handler, http.MethodPost, "/api/orders", reformatted, env.customer.token, "replay-key")
		if canonicalReplay.Code != http.StatusCreated || canonicalReplay.Body.String() != first.Body.String() ||
			canonicalReplay.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatalf("canonical replay differs: %d %s", canonicalReplay.Code, canonicalReplay.Body.String())
		}
		different := orderRequest(env.handler, http.MethodPost, "/api/orders",
			`{"restaurant_id":"`+env.restaurant.profileID+`","items":[{"name":"Soup","qty":1,"price":555}]}`,
			env.customer.token, "replay-key")
		assertError(t, different, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
		separateCustomer := orderRequest(env.handler, http.MethodPost, "/api/orders", body, env.customer2.token, "replay-key")
		if separateCustomer.Code != http.StatusCreated {
			t.Fatalf("same key from another customer returned %d: %s", separateCustomer.Code, separateCustomer.Body.String())
		}
		var count int
		if err := env.pool.QueryRow(context.Background(),
			"SELECT count(*) FROM orders WHERE id IN (SELECT (response_body->>'id')::uuid FROM idempotency_keys WHERE key = 'replay-key')").
			Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 2 {
			t.Fatalf("same idempotency key scoped across customers created %d orders, want 2", count)
		}
	})

	t.Run("concurrent create idempotency", func(t *testing.T) {
		body := validCreateBody(env.restaurant.profileID)
		const requests = 50
		results := make([]*httptest.ResponseRecorder, requests)
		var wait sync.WaitGroup
		for i := range requests {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				results[index] = orderRequest(env.handler, http.MethodPost, "/api/orders", body, env.customer.token, "concurrent-create")
			}(i)
		}
		wait.Wait()
		var orderID string
		var responseBody string
		for i, result := range results {
			if result.Code != http.StatusCreated {
				t.Fatalf("request %d returned %d: %s", i, result.Code, result.Body.String())
			}
			order := decodeOrder(t, result)
			if i == 0 {
				orderID, responseBody = order.ID, result.Body.String()
			} else if order.ID != orderID || result.Body.String() != responseBody {
				t.Fatalf("request %d replay differs: id=%s body=%s", i, order.ID, result.Body.String())
			}
		}
		var count int
		if err := env.pool.QueryRow(context.Background(), "SELECT count(*) FROM orders WHERE id = $1", orderID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("concurrent retries created %d orders, want 1", count)
		}
	})

	t.Run("transition permissions and lifecycle", func(t *testing.T) {
		order := env.createOrder(t, env.customer, "transition-happy")
		env.markAccepted(t, order.ID, true, &env.rider.profileID, 1)
		assertError(t, env.changeStatus(t, order.ID, "UNKNOWN", env.customer, ""), http.StatusUnprocessableEntity, "VALIDATION_ERROR")
		acceptedNoop := orderRequest(env.handler, http.MethodPost, "/api/orders/"+order.ID+"/status",
			`{"status":" accepted "}`, env.customer.token, "")
		if acceptedNoop.Code != http.StatusOK || decodeOrder(t, acceptedNoop).Status != "ACCEPTED" {
			t.Fatalf("paid ACCEPTED no-op = %d %s", acceptedNoop.Code, acceptedNoop.Body.String())
		}
		ready := env.changeStatus(t, order.ID, "READY", env.restaurant, "")
		if ready.Code != http.StatusOK || decodeOrder(t, ready).Status != "READY" {
			t.Fatalf("READY status = %d %s", ready.Code, ready.Body.String())
		}
		picked := env.changeStatus(t, order.ID, "PICKED_UP", env.rider, "")
		if picked.Code != http.StatusOK || decodeOrder(t, picked).Status != "PICKED_UP" {
			t.Fatalf("PICKED_UP status = %d %s", picked.Code, picked.Body.String())
		}
		delivered := env.changeStatus(t, order.ID, "DELIVERED", env.rider, "")
		if delivered.Code != http.StatusOK || decodeOrder(t, delivered).Status != "DELIVERED" {
			t.Fatalf("DELIVERED status = %d %s", delivered.Code, delivered.Body.String())
		}
		if got := env.riderLoad(t, env.rider.profileID); got != 0 {
			t.Fatalf("rider load after delivery = %d, want 0", got)
		}
		if got := len(env.enqueuer.snapshot()); got != 1 {
			t.Fatalf("dispatch jobs = %d, want 1", got)
		}

		pending := env.createOrder(t, env.customer, "accepted-pending")
		env.markAccepted(t, pending.ID, false, nil, 0)
		pendingNoop := env.changeStatus(t, pending.ID, "ACCEPTED", env.customer, "")
		assertError(t, pendingNoop, http.StatusConflict, "PAYMENT_REQUIRED")

		unauthorized := env.createOrder(t, env.customer, "wrong-actor")
		env.markAccepted(t, unauthorized.ID, true, &env.rider.profileID, 1)
		assertError(t, env.changeStatus(t, unauthorized.ID, "READY", env.customer, ""), http.StatusForbidden, "FORBIDDEN")
		assertError(t, env.changeStatus(t, unauthorized.ID, "READY", env.restaurant2, ""), http.StatusForbidden, "FORBIDDEN")
		_, err := env.pool.Exec(context.Background(), "UPDATE orders SET status = 'READY' WHERE id = $1", unauthorized.ID)
		if err != nil {
			t.Fatal(err)
		}
		assertError(t, env.changeStatus(t, unauthorized.ID, "PICKED_UP", env.rider2, ""), http.StatusForbidden, "FORBIDDEN")

		for _, test := range []struct {
			name, from, to string
		}{
			{"placed cannot ready", "PLACED", "READY"},
			{"ready cannot delivered", "READY", "DELIVERED"},
			{"delivered cannot placed", "DELIVERED", "PLACED"},
			{"cancelled is terminal", "CANCELLED", "READY"},
		} {
			t.Run(test.name, func(t *testing.T) {
				id := env.createOrder(t, env.customer, "illegal-"+strings.ReplaceAll(test.name, " ", "-")).ID
				_, err := env.pool.Exec(context.Background(), "UPDATE orders SET status = $2 WHERE id = $1", id, test.from)
				if err != nil {
					t.Fatal(err)
				}
				response := env.changeStatus(t, id, test.to, env.admin, "")
				assertError(t, response, http.StatusConflict, "ILLEGAL_TRANSITION")
			})
		}
	})

	t.Run("cancellation and offer cleanup", func(t *testing.T) {
		placed := env.createOrder(t, env.customer, "cancel-placed")
		cancelled := env.changeStatus(t, placed.ID, "CANCELLED", env.customer, "changed plans")
		if cancelled.Code != http.StatusOK {
			t.Fatalf("customer cancellation = %d %s", cancelled.Code, cancelled.Body.String())
		}
		afterCancel := env.changeStatus(t, placed.ID, "READY", env.restaurant, "")
		assertError(t, afterCancel, http.StatusConflict, "ILLEGAL_TRANSITION")

		readyOrder := env.createOrder(t, env.customer, "cancel-ready")
		env.markAccepted(t, readyOrder.ID, true, nil, 0)
		if _, err := env.pool.Exec(context.Background(), "UPDATE orders SET status = 'READY' WHERE id = $1", readyOrder.ID); err != nil {
			t.Fatal(err)
		}
		assertError(t, env.changeStatus(t, readyOrder.ID, "CANCELLED", env.customer, ""), http.StatusForbidden, "FORBIDDEN")
		if _, err := env.pool.Exec(context.Background(), "UPDATE riders SET load = 1 WHERE id = $1", env.rider.profileID); err != nil {
			t.Fatal(err)
		}
		if _, err := env.pool.Exec(context.Background(), `
			INSERT INTO offers (order_id, rider_id, status, expires_at)
			VALUES ($1, $2, 'PENDING', now() + interval '1 minute')`, readyOrder.ID, env.rider.profileID); err != nil {
			t.Fatal(err)
		}
		restaurantCancel := env.changeStatus(t, readyOrder.ID, "CANCELLED", env.restaurant, "restaurant closed")
		if restaurantCancel.Code != http.StatusOK || decodeOrder(t, restaurantCancel).CancelReason == nil ||
			*decodeOrder(t, restaurantCancel).CancelReason != "restaurant closed" {
			t.Fatalf("restaurant cancellation = %d %s", restaurantCancel.Code, restaurantCancel.Body.String())
		}
		var offerStatus string
		if err := env.pool.QueryRow(context.Background(), "SELECT status FROM offers WHERE order_id = $1", readyOrder.ID).Scan(&offerStatus); err != nil {
			t.Fatal(err)
		}
		if offerStatus != "CANCELLED" || env.riderLoad(t, env.rider.profileID) != 0 {
			t.Fatalf("cancelled offer status=%s rider load=%d", offerStatus, env.riderLoad(t, env.rider.profileID))
		}
	})

	t.Run("GET participant access", func(t *testing.T) {
		order := env.createOrder(t, env.customer, "get-access")
		env.markAccepted(t, order.ID, true, &env.rider.profileID, 1)
		owner := orderRequest(env.handler, http.MethodGet, "/api/orders/"+order.ID, "", env.customer.token, "")
		if owner.Code != http.StatusOK {
			t.Fatalf("owner GET = %d %s", owner.Code, owner.Body.String())
		}
		trackedOrder := decodeOrder(t, owner)
		if trackedOrder.EtaSeconds == nil || *trackedOrder.EtaSeconds < 0 || trackedOrder.EtaAt == nil {
			t.Fatalf("owner GET ETA fields = %+v, want a computed nonnegative estimate", trackedOrder)
		}
		for _, participant := range []testActor{env.restaurant, env.rider, env.admin} {
			allowed := orderRequest(env.handler, http.MethodGet, "/api/orders/"+order.ID, "", participant.token, "")
			if allowed.Code != http.StatusOK {
				t.Errorf("participant role %s GET = %d %s", participant.role, allowed.Code, allowed.Body.String())
			}
		}
		other := orderRequest(env.handler, http.MethodGet, "/api/orders/"+order.ID, "", env.customer2.token, "")
		assertError(t, other, http.StatusForbidden, "FORBIDDEN")
		unknown := orderRequest(env.handler, http.MethodGet, "/api/orders/"+uuid.NewString(), "", env.customer.token, "")
		assertError(t, unknown, http.StatusNotFound, "NOT_FOUND")
		malformed := orderRequest(env.handler, http.MethodGet, "/api/orders/not-a-uuid", "", env.customer.token, "")
		assertError(t, malformed, http.StatusNotFound, "NOT_FOUND")
	})

	t.Run("status race dispatch exactly once", func(t *testing.T) {
		order := env.createOrder(t, env.customer, "ready-race")
		env.markAccepted(t, order.ID, true, nil, 0)
		const requests = 50
		results := make([]*httptest.ResponseRecorder, requests)
		var wait sync.WaitGroup
		for i := range requests {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				results[index] = orderRequest(env.handler, http.MethodPost, "/api/orders/"+order.ID+"/status",
					`{"status":"READY"}`, env.restaurant.token, "")
			}(i)
		}
		wait.Wait()
		successes, conflicts := 0, 0
		for _, result := range results {
			switch result.Code {
			case http.StatusOK:
				successes++
			case http.StatusConflict:
				conflicts++
			default:
				t.Errorf("racing READY response = %d %s", result.Code, result.Body.String())
			}
		}
		if successes != 1 || conflicts != requests-1 {
			t.Fatalf("READY race successes=%d conflicts=%d", successes, conflicts)
		}
		if got := countEnqueued(env.enqueuer.snapshot(), order.ID); got != 1 {
			t.Fatalf("READY race enqueued %d jobs, want 1", got)
		}
	})

	t.Run("cancel and ready race", func(t *testing.T) {
		order := env.createOrder(t, env.customer, "cancel-ready-race")
		env.markAccepted(t, order.ID, true, nil, 0)
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, 2)
		var wait sync.WaitGroup
		wait.Add(2)
		go func() {
			defer wait.Done()
			<-start
			results <- orderRequest(env.handler, http.MethodPost, "/api/orders/"+order.ID+"/status",
				`{"status":"CANCELLED","reason":"race"}`, env.customer.token, "")
		}()
		go func() {
			defer wait.Done()
			<-start
			results <- orderRequest(env.handler, http.MethodPost, "/api/orders/"+order.ID+"/status",
				`{"status":"READY"}`, env.restaurant.token, "")
		}()
		close(start)
		wait.Wait()
		close(results)
		winner := ""
		successes := 0
		for result := range results {
			if result.Code == http.StatusOK {
				successes++
				winner = decodeOrder(t, result).Status
			} else if result.Code != http.StatusConflict && result.Code != http.StatusForbidden {
				t.Errorf("cancel/ready race response = %d %s", result.Code, result.Body.String())
			}
		}
		if successes != 1 {
			t.Fatalf("cancel/ready race had %d successful transition(s), want 1", successes)
		}
		var final string
		if err := env.pool.QueryRow(context.Background(), "SELECT status FROM orders WHERE id = $1", order.ID).Scan(&final); err != nil {
			t.Fatal(err)
		}
		if final != winner {
			t.Fatalf("final status %s differs from winning response %s", final, winner)
		}
	})
}

func newOrderTestEnv(t *testing.T) *orderTestEnv {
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
	schema := "orders_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
		t.Fatalf("apply order test migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, scopedURL)
	if err != nil {
		t.Fatalf("open order test pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		adminPool.Close()
	})

	issuer := auth.NewTokenIssuer("order-integration-test-secret")
	actors := make([]testActor, 0, 7)
	for _, spec := range []struct {
		role      string
		profileID bool
	}{
		{"customer", false}, {"customer", false}, {"restaurant", true}, {"restaurant", true},
		{"rider", true}, {"rider", true}, {"admin", false},
	} {
		userID := uuid.NewString()
		profileID := ""
		if spec.profileID {
			profileID = uuid.NewString()
		}
		token, err := issuer.Issue(userID, spec.role, profileID)
		if err != nil {
			t.Fatal(err)
		}
		actors = append(actors, testActor{userID: userID, profileID: profileID, token: token, role: spec.role})
		if _, err := pool.Exec(ctx, "INSERT INTO users (id, email, password_hash, role, name) VALUES ($1, $2, 'test', $3, $3)",
			userID, userID+"@example.com", spec.role); err != nil {
			t.Fatal(err)
		}
		if spec.role == "restaurant" {
			lat, lng := 12.9716, 77.5946
			if len(actors) == 4 {
				lat, lng = 12.9, 77.5
			}
			if _, err := pool.Exec(ctx, "INSERT INTO restaurants (id, user_id, name, lat, lng) VALUES ($1, $2, 'Test', $3, $4)",
				profileID, userID, lat, lng); err != nil {
				t.Fatal(err)
			}
		}
		if spec.role == "rider" {
			if _, err := pool.Exec(ctx, "INSERT INTO riders (id, user_id, capacity, load, status) VALUES ($1, $2, 10, 0, 'online')",
				profileID, userID); err != nil {
				t.Fatal(err)
			}
		}
	}
	enqueuer := &fakeEnqueuer{}
	return &orderTestEnv{
		pool: pool, issuer: issuer, enqueuer: enqueuer,
		handler: platform.NewRouter(platform.Dependencies{
			AuthHandler: auth.NewHandler(pool, issuer), OrdersHandler: NewHandler(pool, issuer, enqueuer),
		}),
		customer: actors[0], customer2: actors[1], restaurant: actors[2], restaurant2: actors[3],
		rider: actors[4], rider2: actors[5], admin: actors[6],
	}
}

func (e *orderTestEnv) createOrder(t *testing.T, actor testActor, key string) Order {
	t.Helper()
	response := orderRequest(e.handler, http.MethodPost, "/api/orders", validCreateBody(e.restaurant.profileID), actor.token, key)
	if response.Code != http.StatusCreated {
		t.Fatalf("create order returned %d: %s", response.Code, response.Body.String())
	}
	return decodeOrder(t, response)
}

func (e *orderTestEnv) changeStatus(t *testing.T, orderID, status string, actor testActor, reason string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"status": status, "reason": reason})
	return orderRequest(e.handler, http.MethodPost, "/api/orders/"+orderID+"/status", string(body), actor.token, "")
}

func (e *orderTestEnv) markAccepted(t *testing.T, orderID string, paid bool, riderID *string, riderLoad int) {
	t.Helper()
	paymentStatus := "PENDING"
	if paid {
		paymentStatus = "PAID"
	}
	if _, err := e.pool.Exec(context.Background(), `
		UPDATE orders SET status = 'ACCEPTED', payment_status = $2, accepted_at = now(), rider_id = $3
		WHERE id = $1`, orderID, paymentStatus, riderID); err != nil {
		t.Fatal(err)
	}
	if riderID != nil && riderLoad > 0 {
		if _, err := e.pool.Exec(context.Background(), "UPDATE riders SET load = load + $2 WHERE id = $1", *riderID, riderLoad); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *orderTestEnv) riderLoad(t *testing.T, riderID string) int {
	t.Helper()
	var load int
	if err := e.pool.QueryRow(context.Background(), "SELECT load FROM riders WHERE id = $1", riderID).Scan(&load); err != nil {
		t.Fatal(err)
	}
	return load
}

func orderRequest(handler http.Handler, method, path, body, token, key string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func validCreateBody(restaurantID string) string {
	return fmt.Sprintf(`{"restaurant_id":%q,"items":[{"name":"Noodles","qty":1,"price":300}]}`, restaurantID)
}

func decodeOrder(t *testing.T, response *httptest.ResponseRecorder) Order {
	t.Helper()
	var order Order
	if err := json.Unmarshal(response.Body.Bytes(), &order); err != nil {
		t.Fatalf("decode order response: %v: %s", err, response.Body.String())
	}
	return order
}

func assertError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if response.Code != status || !strings.Contains(response.Body.String(), `"code":"`+code+`"`) {
		t.Fatalf("error response = %d %s, want status %d and code %s", response.Code, response.Body.String(), status, code)
	}
}

func assertOrderPersistence(t *testing.T, pool *pgxpool.Pool, order Order) {
	t.Helper()
	var total int64
	var status, paymentStatus string
	var pickupLat, pickupLng float64
	if err := pool.QueryRow(context.Background(), `
		SELECT total_paise, status, payment_status, pickup_lat, pickup_lng
		FROM orders WHERE id = $1`, order.ID).
		Scan(&total, &status, &paymentStatus, &pickupLat, &pickupLng); err != nil {
		t.Fatal(err)
	}
	if total != order.Total || status != "PLACED" || paymentStatus != "PENDING" ||
		pickupLat != order.Pickup.Lat || pickupLng != order.Pickup.Lng {
		t.Fatalf("stored order differs: total=%d status=%s payment=%s pickup=(%f,%f)", total, status, paymentStatus, pickupLat, pickupLng)
	}
	var itemCount, eventCount int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM order_items WHERE order_id = $1", order.ID).Scan(&itemCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM order_events WHERE order_id = $1 AND type = 'ORDER_PLACED'", order.ID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if itemCount != 2 || eventCount != 1 {
		t.Fatalf("stored order has %d items and %d ORDER_PLACED events", itemCount, eventCount)
	}
}

func countEnqueued(jobs []string, orderID string) int {
	count := 0
	for _, job := range jobs {
		if job == orderID {
			count++
		}
	}
	return count
}
