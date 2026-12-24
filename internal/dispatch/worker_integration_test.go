package dispatch

import (
	"context"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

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
