package dispatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/riders"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestConcurrentDispatchCreatesOnlyOneLiveOffer(t *testing.T) {
	ctx := context.Background()
	pool, client, store, orderID, riderID := newDispatchIntegration(t)
	if _, err := pool.Exec(ctx, "UPDATE riders SET status = 'online' WHERE id = $1", riderID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordPing(ctx, riderID, 12.97, 77.59); err != nil {
		t.Fatal(err)
	}
	worker := NewWorker(pool, client, store, Settings{
		RadiusMeters: 3000, MaxRadiusMeters: 8000, OfferTTL: 30 * time.Second,
		Candidates: 10, Concurrency: 20, ReconcileInterval: time.Second,
	})

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- worker.DispatchOrder(ctx, orderID)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("DispatchOrder() error = %v", err)
		}
	}

	var liveOffers, load int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM offers
		WHERE order_id = $1 AND status IN ('PENDING', 'ACCEPTED')`, orderID).Scan(&liveOffers); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT load FROM riders WHERE id = $1", riderID).Scan(&load); err != nil {
		t.Fatal(err)
	}
	if liveOffers != 1 || load != 1 {
		t.Fatalf("live offers = %d, rider load = %d; want one each", liveOffers, load)
	}
}

func TestDuplicateNoCandidateJobsScheduleOneRetry(t *testing.T) {
	ctx := context.Background()
	pool, client, store, orderID, _ := newDispatchIntegration(t)
	worker := NewWorker(pool, client, store, Settings{
		RadiusMeters: 3000, MaxRadiusMeters: 8000, OfferTTL: 30 * time.Second,
		Candidates: 10, Concurrency: 20, ReconcileInterval: time.Second,
	})
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- worker.DispatchOrder(ctx, orderID)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("DispatchOrder() error = %v", err)
		}
	}
	var attempts int
	var nextDispatch time.Time
	if err := pool.QueryRow(ctx, "SELECT dispatch_attempts, next_dispatch_at FROM orders WHERE id = $1", orderID).
		Scan(&attempts, &nextDispatch); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || nextDispatch.IsZero() {
		t.Fatalf("dispatch attempts = %d, next dispatch = %v; want one scheduled retry", attempts, nextDispatch)
	}
}

func TestBatchingPrefersCompatibleRiderButKeepsCapacityGuard(t *testing.T) {
	for _, test := range []struct {
		name       string
		enabled    bool
		load       int
		wantRiderA bool
	}{
		{name: "compatible batch first", enabled: true, load: 1, wantRiderA: true},
		{name: "full rider falls through", enabled: true, load: 2, wantRiderA: false},
		{name: "disabled uses nearest", enabled: false, load: 1, wantRiderA: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			pool, client, store, existingOrderID, riderA := newDispatchIntegration(t)
			customerID, restaurantID := orderParties(t, pool, existingOrderID)
			riderB := createDispatchRider(t, pool)
			if _, err := pool.Exec(ctx, `UPDATE orders SET rider_id = $2 WHERE id = $1`, existingOrderID, riderA); err != nil {
				t.Fatal(err)
			}
			for _, setup := range []struct {
				id   string
				lat  float64
				lng  float64
				load int
			}{
				{riderA, 12.98, 77.59, test.load},
				{riderB, 12.97, 77.59, 0},
			} {
				if _, err := pool.Exec(ctx, "UPDATE riders SET status = 'online', load = $2 WHERE id = $1", setup.id, setup.load); err != nil {
					t.Fatal(err)
				}
				if _, err := store.RecordPing(ctx, setup.id, setup.lat, setup.lng); err != nil {
					t.Fatal(err)
				}
			}
			newOrderID := createDispatchOrder(t, pool, customerID, restaurantID, 12.97, 77.59, 12.98, 77.60)
			worker := NewWorker(pool, client, store, Settings{
				RadiusMeters: 3000, MaxRadiusMeters: 8000, OfferTTL: 30 * time.Second,
				Candidates: 10, Concurrency: 1, ReconcileInterval: time.Second,
				BatchingEnabled: test.enabled, BatchMaxPickupKM: 1.5, BatchMaxDropKM: 3,
			})
			if err := worker.DispatchOrder(ctx, newOrderID); err != nil {
				t.Fatal(err)
			}
			var offeredRider string
			if err := pool.QueryRow(ctx, "SELECT rider_id::text FROM offers WHERE order_id = $1", newOrderID).Scan(&offeredRider); err != nil {
				t.Fatal(err)
			}
			wantRider := riderB
			if test.wantRiderA {
				wantRider = riderA
			}
			if offeredRider != wantRider {
				t.Fatalf("offer went to rider %s, want %s", offeredRider, wantRider)
			}
			var batchEvents int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM order_events
				WHERE order_id = $1 AND type = 'BATCH_OFFER'`, newOrderID).Scan(&batchEvents); err != nil {
				t.Fatal(err)
			}
			wantBatchEvents := 0
			if test.wantRiderA {
				wantBatchEvents = 1
			}
			if batchEvents != wantBatchEvents {
				t.Fatalf("BATCH_OFFER events = %d, want %d", batchEvents, wantBatchEvents)
			}
			if test.wantRiderA {
				issuer := auth.NewTokenIssuer("batch-integration-secret-long-enough")
				token, err := issuer.Issue(uuid.NewString(), "rider", riderA)
				if err != nil {
					t.Fatal(err)
				}
				handler := platform.NewRouter(platform.Dependencies{
					RiderHandler: riders.NewHandler(pool, issuer, store, nil),
				})
				request := httptest.NewRequest(http.MethodGet, "/api/riders/"+riderA+"/offers", nil)
				request.Header.Set("Authorization", "Bearer "+token)
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"batched":true`) {
					t.Fatalf("batched rider offers = %d %s", response.Code, response.Body.String())
				}
			}
			var riderLoad, capacity int
			if err := pool.QueryRow(ctx, "SELECT load, capacity FROM riders WHERE id = $1", riderA).
				Scan(&riderLoad, &capacity); err != nil {
				t.Fatal(err)
			}
			if riderLoad > capacity {
				t.Fatalf("rider A load %d exceeds capacity %d", riderLoad, capacity)
			}
		})
	}
}

func TestConcurrentOrdersNeverExceedRiderCapacity(t *testing.T) {
	ctx := context.Background()
	pool, client, store, firstOrderID, riderID := newDispatchIntegration(t)
	customerID, restaurantID := orderParties(t, pool, firstOrderID)
	if _, err := pool.Exec(ctx, "UPDATE riders SET status = 'online' WHERE id = $1", riderID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordPing(ctx, riderID, 12.97, 77.59); err != nil {
		t.Fatal(err)
	}
	orderIDs := []string{firstOrderID}
	for i := 0; i < 49; i++ {
		orderIDs = append(orderIDs, createDispatchOrder(t, pool, customerID, restaurantID, 12.97, 77.59, 12.98, 77.60))
	}
	worker := NewWorker(pool, client, store, Settings{
		RadiusMeters: 3000, MaxRadiusMeters: 8000, OfferTTL: 30 * time.Second,
		Candidates: 10, Concurrency: 50, ReconcileInterval: time.Second,
		BatchingEnabled: true, BatchMaxPickupKM: 1.5, BatchMaxDropKM: 3,
	})
	var wg sync.WaitGroup
	errs := make(chan error, len(orderIDs))
	for _, id := range orderIDs {
		wg.Add(1)
		go func(orderID string) {
			defer wg.Done()
			errs <- worker.DispatchOrder(ctx, orderID)
		}(id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("DispatchOrder() error = %v", err)
		}
	}
	var load, capacity int
	if err := pool.QueryRow(ctx, "SELECT load, capacity FROM riders WHERE id = $1", riderID).Scan(&load, &capacity); err != nil {
		t.Fatal(err)
	}
	var liveOffers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM offers
		WHERE rider_id = $1 AND status IN ('PENDING', 'ACCEPTED')`, riderID).Scan(&liveOffers); err != nil {
		t.Fatal(err)
	}
	if load > capacity || load != liveOffers {
		t.Fatalf("rider load=%d, capacity=%d, live offers=%d", load, capacity, liveOffers)
	}
}

func TestSurgeWidensRadiusAndAdminCanReadLevel(t *testing.T) {
	ctx := context.Background()
	pool, client, store, orderID, riderID := newDispatchIntegration(t)
	t.Cleanup(func() { _ = client.Del(context.Background(), surgeKey).Err() })
	customerID, restaurantID := orderParties(t, pool, orderID)
	if _, err := pool.Exec(ctx, "UPDATE riders SET status = 'online' WHERE id = $1", riderID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordPing(ctx, riderID, 12.985, 77.59); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		extraRider := createDispatchRider(t, pool)
		if _, err := pool.Exec(ctx, "UPDATE riders SET status = 'online' WHERE id = $1", extraRider); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordPing(ctx, extraRider, 13.5+float64(i), 77.59); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 29; i++ {
		createDispatchOrder(t, pool, customerID, restaurantID, 12.97, 77.59, 12.98, 77.60)
	}
	settings := Settings{
		RadiusMeters: 1000, MaxRadiusMeters: 8000, OfferTTL: 30 * time.Second,
		Candidates: 10, Concurrency: 1, ReconcileInterval: time.Second,
		SurgeEnabled: true, SurgeThreshold: 1.5, SurgeMaxMultiplier: 2,
	}
	worker := NewWorker(pool, client, store, settings)
	if err := worker.updateSurge(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := readSurgeState(ctx, client, true)
	if err != nil {
		t.Fatal(err)
	}
	if state.Demand != 30 || state.Supply != 3 || state.Level <= 1 {
		t.Fatalf("surge state = %+v, want demand 30, supply 3, level > 1", state)
	}
	if err := worker.DispatchOrder(ctx, orderID); err != nil {
		t.Fatal(err)
	}
	var offerCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM offers WHERE order_id = $1", orderID).Scan(&offerCount); err != nil {
		t.Fatal(err)
	}
	if offerCount != 1 {
		t.Fatalf("offers at widened radius = %d, want 1", offerCount)
	}
	var total int64
	if err := pool.QueryRow(ctx, "SELECT total_paise FROM orders WHERE id = $1", orderID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 100 {
		t.Fatalf("surge changed order total to %d, want 100", total)
	}

	issuer := auth.NewTokenIssuer("surge-integration-secret-long-enough")
	adminToken, err := issuer.Issue(uuid.NewString(), "admin", "")
	if err != nil {
		t.Fatal(err)
	}
	customerToken, err := issuer.Issue(uuid.NewString(), "customer", "")
	if err != nil {
		t.Fatal(err)
	}
	handler := platform.NewRouter(platform.Dependencies{
		DispatchSurgeHandler: NewSurgeHandler(client, issuer, settings, nil),
	})
	adminResponse := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/dispatch/surge", nil)
	request.Header.Set("Authorization", "Bearer "+adminToken)
	handler.ServeHTTP(adminResponse, request)
	if adminResponse.Code != http.StatusOK || !strings.Contains(adminResponse.Body.String(), `"level":`) {
		t.Fatalf("admin surge response = %d %s", adminResponse.Code, adminResponse.Body.String())
	}
	customerResponse := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/api/dispatch/surge", nil)
	request.Header.Set("Authorization", "Bearer "+customerToken)
	handler.ServeHTTP(customerResponse, request)
	if customerResponse.Code != http.StatusForbidden {
		t.Fatalf("customer surge status = %d, want 403: %s", customerResponse.Code, customerResponse.Body.String())
	}

	if _, err := pool.Exec(ctx, "DELETE FROM orders WHERE id <> $1", orderID); err != nil {
		t.Fatal(err)
	}
	if err := worker.updateSurge(ctx); err != nil {
		t.Fatal(err)
	}
	state, err = readSurgeState(ctx, client, true)
	if err != nil {
		t.Fatal(err)
	}
	if state.Level != 1 {
		t.Fatalf("surge level after demand dropped = %v, want 1", state.Level)
	}
}

func TestSurgeReconcilerQueuesOldestReadyOrdersFirst(t *testing.T) {
	ctx := context.Background()
	pool, client, store, newestOrderID, _ := newDispatchIntegration(t)
	customerID, restaurantID := orderParties(t, pool, newestOrderID)
	oldestOrderID := createDispatchOrder(t, pool, customerID, restaurantID, 12.97, 77.59, 12.98, 77.60)
	middleOrderID := createDispatchOrder(t, pool, customerID, restaurantID, 12.97, 77.59, 12.98, 77.60)
	for _, ready := range []struct {
		orderID string
		age     int
	}{
		{newestOrderID, 60},
		{middleOrderID, 120},
		{oldestOrderID, 180},
	} {
		if _, err := pool.Exec(ctx, `UPDATE orders SET ready_at = now() - ($2 * interval '1 second')
			WHERE id = $1`, ready.orderID, ready.age); err != nil {
			t.Fatal(err)
		}
	}
	worker := NewWorker(pool, client, store, Settings{
		RadiusMeters: 3000, MaxRadiusMeters: 8000, OfferTTL: 30 * time.Second,
		Candidates: 10, Concurrency: 1, ReconcileInterval: time.Second,
		SurgeEnabled: true, SurgeThreshold: 1.5, SurgeMaxMultiplier: 2,
	})
	if err := worker.updateSurge(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := readSurgeState(ctx, client, true)
	if err != nil {
		t.Fatal(err)
	}
	if state.Level <= 1 {
		t.Fatalf("surge level = %v, want > 1", state.Level)
	}
	if err := worker.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	messages, err := client.XRange(ctx, platform.DispatchOrdersStream, "-", "+").Result()
	if err != nil {
		t.Fatal(err)
	}
	fixtureOrders := map[string]bool{
		newestOrderID: true, middleOrderID: true, oldestOrderID: true,
	}
	var queued []string
	for _, message := range messages {
		if id, ok := message.Values["order_id"].(string); ok && fixtureOrders[id] {
			queued = append(queued, id)
		}
	}
	want := []string{oldestOrderID, middleOrderID, newestOrderID}
	if len(queued) != len(want) {
		t.Fatalf("reconciler queued fixture orders %v, want %v", queued, want)
	}
	for i := range want {
		if queued[i] != want[i] {
			t.Fatalf("reconciler order at index %d = %s, want %s (all: %v)", i, queued[i], want[i], queued)
		}
	}
}

func orderParties(t *testing.T, pool *pgxpool.Pool, orderID string) (string, string) {
	t.Helper()
	var customerID, restaurantID string
	if err := pool.QueryRow(context.Background(), "SELECT customer_id::text, restaurant_id::text FROM orders WHERE id = $1", orderID).
		Scan(&customerID, &restaurantID); err != nil {
		t.Fatal(err)
	}
	return customerID, restaurantID
}

func createDispatchRider(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var riderID string
	if err := pool.QueryRow(context.Background(), `INSERT INTO users (email, password_hash, role, name)
		VALUES ($1, 'test', 'rider', 'rider') RETURNING id`, uuid.NewString()+"@test.local").
		Scan(&riderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "INSERT INTO riders (user_id) VALUES ($1) RETURNING id::text", riderID).
		Scan(&riderID); err != nil {
		t.Fatal(err)
	}
	return riderID
}

func createDispatchOrder(t *testing.T, pool *pgxpool.Pool, customerID, restaurantID string, pickupLat, pickupLng, dropLat, dropLng float64) string {
	t.Helper()
	var orderID string
	if err := pool.QueryRow(context.Background(), `INSERT INTO orders
		(customer_id, restaurant_id, status, total_paise, pickup_lat, pickup_lng, drop_lat, drop_lng)
		VALUES ($1, $2, 'READY', 100, $3, $4, $5, $6) RETURNING id::text`,
		customerID, restaurantID, pickupLat, pickupLng, dropLat, dropLng).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	return orderID
}

func newDispatchIntegration(t *testing.T) (*pgxpool.Pool, *redis.Client, *riders.LocationStore, string, string) {
	t.Helper()
	databaseURL, redisURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if databaseURL == "" || redisURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_REDIS_URL are required")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	schema := "dispatch_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		adminPool.Close()
		t.Fatalf("create test schema: %v", err)
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	scopedURL := parsed.String()
	if _, err := platform.RunMigrations(ctx, scopedURL); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, scopedURL)
	if err != nil {
		t.Fatal(err)
	}

	options, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(options)
	city := "dispatch-test-" + uuid.NewString()
	keys := riders.CityKeys(city)
	t.Cleanup(func() {
		pool.Close()
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		adminPool.Close()
		_ = client.Del(context.Background(), keys.Geo, keys.LastSeen, keys.Online).Err()
		_ = client.Close()
	})
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping test redis: %v", err)
	}
	store := riders.NewLocationStore(client, city)

	var customerID, restaurantUserID, riderUserID, restaurantID, riderID, orderID string
	for _, actor := range []struct {
		role string
		dest *string
	}{
		{"customer", &customerID}, {"restaurant", &restaurantUserID}, {"rider", &riderUserID},
	} {
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, role, name)
			VALUES ($1, 'test', $2, $2) RETURNING id::text`, uuid.NewString()+"@test.local", actor.role).Scan(actor.dest); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO restaurants (user_id, name, lat, lng)
		VALUES ($1, 'test', 12.97, 77.59) RETURNING id::text`, restaurantUserID).Scan(&restaurantID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "INSERT INTO riders (user_id) VALUES ($1) RETURNING id::text", riderUserID).Scan(&riderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO orders
		(customer_id, restaurant_id, status, total_paise, pickup_lat, pickup_lng, drop_lat, drop_lng)
		VALUES ($1, $2, 'READY', 100, 12.97, 77.59, 12.98, 77.60) RETURNING id::text`,
		customerID, restaurantID).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	return pool, client, store, orderID, riderID
}
