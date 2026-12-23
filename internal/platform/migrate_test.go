package platform

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
)

func TestMigrationsApplyTwiceAndDownThenUp(t *testing.T) {
	db, databaseURL := newMigrationTestDB(t)

	version, err := goose.GetDBVersionContext(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if version != 5 {
		t.Fatalf("migration version = %d, want 5", version)
	}
	if _, err := RunMigrations(context.Background(), databaseURL); err != nil {
		t.Fatalf("second migration run: %v", err)
	}

	for version > 0 {
		if err := goose.DownContext(context.Background(), db, "."); err != nil {
			t.Fatalf("migration down: %v", err)
		}
		version, err = goose.GetDBVersionContext(context.Background(), db)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RunMigrations(context.Background(), databaseURL); err != nil {
		t.Fatalf("migration up after down: %v", err)
	}
}

func TestOneLiveOfferPerOrder(t *testing.T) {
	db, _ := newMigrationTestDB(t)
	orderID, riderID, _, _ := createOrderFixture(t, db)

	insertOffer(t, db, orderID, riderID, "PENDING")
	if err := insertOfferErr(db, orderID, riderID, "PENDING"); sqlState(err) != "23505" {
		t.Fatalf("second pending offer SQLSTATE = %q, want 23505 (error: %v)", sqlState(err), err)
	}
	if _, err := db.Exec(`UPDATE offers SET status = 'EXPIRED' WHERE order_id = $1`, orderID); err != nil {
		t.Fatal(err)
	}
	insertOffer(t, db, orderID, riderID, "PENDING")
}

func TestRiderLoadCannotExceedCapacity(t *testing.T) {
	db, _ := newMigrationTestDB(t)
	_, riderID, _, _ := createOrderFixture(t, db)

	_, err := db.Exec(`UPDATE riders SET load = capacity + 1 WHERE id = $1`, riderID)
	if sqlState(err) != "23514" {
		t.Fatalf("over-capacity load SQLSTATE = %q, want 23514 (error: %v)", sqlState(err), err)
	}
}

func TestRiderLoadCapacityRace(t *testing.T) {
	db, _ := newMigrationTestDB(t)
	_, riderID, _, _ := createOrderFixture(t, db)
	if _, err := db.Exec(`UPDATE riders SET capacity = 2 WHERE id = $1`, riderID); err != nil {
		t.Fatal(err)
	}

	var succeeded atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, 50)
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := db.Exec(`UPDATE riders SET load = load + 1 WHERE id = $1 AND load < capacity`, riderID)
			if err != nil {
				errs <- err
				return
			}
			rows, err := result.RowsAffected()
			if err != nil {
				errs <- err
				return
			}
			succeeded.Add(int32(rows))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	var load int
	if err := db.QueryRow(`SELECT load FROM riders WHERE id = $1`, riderID).Scan(&load); err != nil {
		t.Fatal(err)
	}
	if succeeded.Load() != 2 || load != 2 {
		t.Fatalf("successful updates = %d and final load = %d; want 2 and 2", succeeded.Load(), load)
	}
}

func TestStatusChecksRejectInvalidValues(t *testing.T) {
	db, _ := newMigrationTestDB(t)
	orderID, riderID, customerID, restaurantID := createOrderFixture(t, db)

	_, err := db.Exec(
		`INSERT INTO users (email, password_hash, role, name) VALUES ($1, 'hash', 'invalid', 'Invalid')`,
		fmt.Sprintf("%s@example.test", uuid.NewString()),
	)
	if sqlState(err) != "23514" {
		t.Errorf("invalid user role SQLSTATE = %q, want 23514 (error: %v)", sqlState(err), err)
	}

	_, err = db.Exec(
		`INSERT INTO orders (customer_id, restaurant_id, status, total_paise, pickup_lat, pickup_lng, drop_lat, drop_lng)
		 VALUES ($1, $2, 'INVALID', 1, 0, 0, 0, 0)`,
		customerID, restaurantID,
	)
	if sqlState(err) != "23514" {
		t.Errorf("invalid order status SQLSTATE = %q, want 23514 (error: %v)", sqlState(err), err)
	}
	if err := insertOfferErr(db, orderID, riderID, "INVALID"); sqlState(err) != "23514" {
		t.Errorf("invalid offer status SQLSTATE = %q, want 23514 (error: %v)", sqlState(err), err)
	}
}

func TestIdempotencyAndPaymentEventUniqueness(t *testing.T) {
	db, _ := newMigrationTestDB(t)
	orderID, _, userID, _ := createOrderFixture(t, db)

	if _, err := db.Exec(
		`INSERT INTO idempotency_keys (key, user_id, request_hash) VALUES ('request-1', $1, 'hash')`,
		userID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO idempotency_keys (key, user_id, request_hash) VALUES ('request-1', $1, 'hash')`,
		userID,
	); sqlState(err) != "23505" {
		t.Errorf("duplicate idempotency key SQLSTATE = %q, want 23505 (error: %v)", sqlState(err), err)
	}

	if _, err := db.Exec(
		`INSERT INTO payment_events (event_id, order_id, amount_paise) VALUES ('event-1', $1, 100)`,
		orderID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO payment_events (event_id, order_id, amount_paise) VALUES ('event-1', $1, 100)`,
		orderID,
	); sqlState(err) != "23505" {
		t.Errorf("duplicate payment event SQLSTATE = %q, want 23505 (error: %v)", sqlState(err), err)
	}
}

func newMigrationTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	rawURL := testDatabaseURL(t)
	adminDB, err := sql.Open("pgx", rawURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := adminDB.PingContext(context.Background()); err != nil {
		_ = adminDB.Close()
		t.Fatalf("connect to TEST_DATABASE_URL: %v", err)
	}

	schema := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminDB.Exec(`CREATE SCHEMA ` + schema); err != nil {
		_ = adminDB.Close()
		t.Fatalf("create test schema: %v", err)
	}
	scopedURL, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	query := scopedURL.Query()
	query.Set("search_path", schema)
	scopedURL.RawQuery = query.Encode()

	db, err := sql.Open("pgx", scopedURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = adminDB.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		_ = adminDB.Close()
	})
	if _, err := RunMigrations(context.Background(), scopedURL.String()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	goose.SetBaseFS(migrations.Files)
	return db, scopedURL.String()
}

func testDatabaseURL(t *testing.T) string {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	return databaseURL
}

func createOrderFixture(t *testing.T, db *sql.DB) (orderID, riderID, customerID, restaurantID string) {
	t.Helper()
	customerID = insertUser(t, db, "customer")
	restaurantUserID := insertUser(t, db, "restaurant")
	riderUserID := insertUser(t, db, "rider")

	if err := db.QueryRow(
		`INSERT INTO restaurants (user_id, name, lat, lng) VALUES ($1, 'Restaurant', 0, 0) RETURNING id`,
		restaurantUserID,
	).Scan(&restaurantID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(
		`INSERT INTO riders (user_id) VALUES ($1) RETURNING id`,
		riderUserID,
	).Scan(&riderID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(
		`INSERT INTO orders (customer_id, restaurant_id, total_paise, pickup_lat, pickup_lng, drop_lat, drop_lng)
		 VALUES ($1, $2, 100, 0, 0, 0, 0) RETURNING id`,
		customerID, restaurantID,
	).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	return orderID, riderID, customerID, restaurantID
}

func insertUser(t *testing.T, db *sql.DB, role string) string {
	t.Helper()
	var id string
	if err := db.QueryRow(
		`INSERT INTO users (email, password_hash, role, name) VALUES ($1, 'hash', $2, $2) RETURNING id`,
		fmt.Sprintf("%s@example.test", uuid.NewString()), role,
	).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func insertOffer(t *testing.T, db *sql.DB, orderID, riderID, status string) {
	t.Helper()
	if err := insertOfferErr(db, orderID, riderID, status); err != nil {
		t.Fatal(err)
	}
}

func insertOfferErr(db *sql.DB, orderID, riderID, status string) error {
	_, err := db.Exec(
		`INSERT INTO offers (order_id, rider_id, status, expires_at) VALUES ($1, $2, $3, $4)`,
		orderID, riderID, status, time.Now().Add(time.Minute),
	)
	return err
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}
