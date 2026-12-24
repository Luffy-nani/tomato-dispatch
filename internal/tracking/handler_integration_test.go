package tracking_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/orders"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/riders"
	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestTrackingSSEIntegration(t *testing.T) {
	env := newTrackingIntegrationEnv(t)
	orderID := env.createOrder(t, "ACCEPTED", &env.rider.id)

	withoutToken, err := env.server.Client().Get(env.server.URL + "/api/orders/" + orderID + "/track")
	if err != nil {
		t.Fatal(err)
	}
	withoutToken.Body.Close()
	if withoutToken.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-token status = %d, want 401", withoutToken.StatusCode)
	}

	invalidID := httptest.NewRequest(http.MethodGet, "/api/orders/not-a-uuid/track", nil)
	invalidID.Header.Set("Authorization", "Bearer "+env.customer.token)
	invalidResponse := httptest.NewRecorder()
	env.handler.ServeHTTP(invalidResponse, invalidID)
	if invalidResponse.Code != http.StatusNotFound {
		t.Fatalf("malformed ID status = %d, want 404", invalidResponse.Code)
	}

	unknownID := uuid.NewString()
	unknownRequest, _ := http.NewRequest(http.MethodGet, env.server.URL+"/api/orders/"+unknownID+"/track", nil)
	unknownRequest.Header.Set("Authorization", "Bearer "+env.customer.token)
	unknownResponse, err := env.server.Client().Do(unknownRequest)
	if err != nil {
		t.Fatal(err)
	}
	unknownResponse.Body.Close()
	if unknownResponse.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown order status = %d, want 404", unknownResponse.StatusCode)
	}

	otherRequest, _ := http.NewRequest(http.MethodGet, env.server.URL+"/api/orders/"+orderID+"/track", nil)
	otherRequest.Header.Set("Authorization", "Bearer "+env.otherCustomer.token)
	otherResponse, err := env.server.Client().Do(otherRequest)
	if err != nil {
		t.Fatal(err)
	}
	otherResponse.Body.Close()
	if otherResponse.StatusCode != http.StatusForbidden {
		t.Fatalf("other customer status = %d, want 403", otherResponse.StatusCode)
	}
	if count := env.hub.SubscriberCount(orderID); count != 0 {
		t.Fatalf("subscriber count after forbidden request = %d, want 0", count)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		env.server.URL+"/api/orders/"+orderID+"/track?token="+url.QueryEscape(env.customer.token), nil)
	response, err := env.server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("track status = %d: %s", response.StatusCode, body)
	}
	if response.Header.Get("Content-Type") != "text/event-stream" ||
		response.Header.Get("Cache-Control") != "no-cache" ||
		response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("stream headers = %v", response.Header)
	}
	reader := bufio.NewReader(response.Body)
	assertSSEEvent(t, reader, "status")
	assertSSEEvent(t, reader, "rider_location")
	assertSSEEvent(t, reader, "eta")
	if event := readSSEEvent(t, reader); event.name != "" || event.comment != "ping" {
		t.Fatalf("heartbeat = %+v, want comment ping", event)
	}

	pingBody := strings.NewReader(`{"lat":1,"lng":0}`)
	pingRequest, _ := http.NewRequest(http.MethodPost,
		env.server.URL+"/api/riders/"+env.rider.id+"/location", pingBody)
	pingRequest.Header.Set("Authorization", "Bearer "+env.rider.token)
	pingRequest.Header.Set("Content-Type", "application/json")
	pingResponse, err := env.server.Client().Do(pingRequest)
	if err != nil {
		t.Fatal(err)
	}
	pingResponse.Body.Close()
	if pingResponse.StatusCode != http.StatusOK {
		t.Fatalf("rider ping status = %d", pingResponse.StatusCode)
	}
	assertSSEEvent(t, reader, "rider_location")
	assertSSEEvent(t, reader, "eta")

	if _, err := env.pool.Exec(context.Background(),
		"UPDATE orders SET status = 'PICKED_UP', picked_up_at = now() WHERE id = $1", orderID); err != nil {
		t.Fatal(err)
	}
	tracking.PublishOrderChanged(context.Background(), env.redis, orderID)
	assertSSEEvent(t, reader, "status")
	assertSSEEvent(t, reader, "eta")

	cancel()
	_ = response.Body.Close()
	waitForSubscribers(t, env.hub, orderID, 0)

	t.Run("delivered order closes after final status event", func(t *testing.T) {
		deliveredID := env.createOrder(t, "PICKED_UP", &env.rider.id)
		streamCtx, streamCancel := context.WithCancel(context.Background())
		defer streamCancel()
		streamRequest, _ := http.NewRequestWithContext(streamCtx, http.MethodGet,
			env.server.URL+"/api/orders/"+deliveredID+"/track", nil)
		streamRequest.Header.Set("Authorization", "Bearer "+env.customer.token)
		stream, err := env.server.Client().Do(streamRequest)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Body.Close()
		streamReader := bufio.NewReader(stream.Body)
		assertSSEEvent(t, streamReader, "status")
		assertSSEEvent(t, streamReader, "rider_location")
		assertSSEEvent(t, streamReader, "eta")
		if _, err := env.pool.Exec(context.Background(),
			"UPDATE orders SET status = 'DELIVERED', delivered_at = now() WHERE id = $1", deliveredID); err != nil {
			t.Fatal(err)
		}
		tracking.PublishOrderChanged(context.Background(), env.redis, deliveredID)
		assertSSEEvent(t, streamReader, "eta")
		final := readNamedSSEEvent(t, streamReader, "status")
		var payload struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(final.data, &payload); err != nil || payload.Status != "DELIVERED" {
			t.Fatalf("final status event = %s, error = %v", final.data, err)
		}
		if _, err := streamReader.ReadString('\n'); err != io.EOF {
			t.Fatalf("stream after final status = %v, want EOF", err)
		}
	})
}

type sseEvent struct {
	name    string
	comment string
	data    []byte
}

func assertSSEEvent(t *testing.T, reader *bufio.Reader, name string) sseEvent {
	t.Helper()
	event := readNamedSSEEvent(t, reader, name)
	return event
}

func readNamedSSEEvent(t *testing.T, reader *bufio.Reader, name string) sseEvent {
	t.Helper()
	for {
		event := readSSEEvent(t, reader)
		if event.name == name {
			return event
		}
		if event.comment != "" {
			continue
		}
		t.Fatalf("event = %+v, want %q", event, name)
	}
}

func readSSEEvent(t *testing.T, reader *bufio.Reader) sseEvent {
	t.Helper()
	var event sseEvent
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE line: %v", err)
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		switch {
		case line == "":
			return event
		case strings.HasPrefix(line, "event: "):
			event.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			event.data = []byte(strings.TrimPrefix(line, "data: "))
		case strings.HasPrefix(line, ":"):
			event.comment = strings.TrimSpace(strings.TrimPrefix(line, ":"))
		}
	}
}

type trackingActor struct {
	id          string
	token       string
	tokenUserID string
}

type trackingIntegrationEnv struct {
	pool          *pgxpool.Pool
	redis         *redis.Client
	store         *riders.LocationStore
	hub           *tracking.Hub
	issuer        *auth.TokenIssuer
	customer      trackingActor
	otherCustomer trackingActor
	rider         trackingActor
	handler       http.Handler
	server        *httptest.Server
	schema        string
	city          string
}

func newTrackingIntegrationEnv(t *testing.T) *trackingIntegrationEnv {
	t.Helper()
	databaseURL, redisURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if databaseURL == "" || redisURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_REDIS_URL are required")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to TEST_DATABASE_URL: %v", err)
	}
	if err := adminPool.Ping(ctx); err != nil {
		adminPool.Close()
		t.Fatalf("ping TEST_DATABASE_URL: %v", err)
	}
	schema := "tracking_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		adminPool.Close()
		t.Fatalf("create tracking test schema: %v", err)
	}
	parsedDBURL, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsedDBURL.Query()
	query.Set("search_path", schema)
	parsedDBURL.RawQuery = query.Encode()
	scopedURL := parsedDBURL.String()
	if _, err := platform.RunMigrations(ctx, scopedURL); err != nil {
		t.Fatalf("apply tracking test migrations: %v", err)
	}
	pool, err := pgxpool.New(ctx, scopedURL)
	if err != nil {
		t.Fatalf("open tracking test pool: %v", err)
	}
	redisOptions, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse TEST_REDIS_URL: %v", err)
	}
	redisOptions.PoolSize = 32
	client := redis.NewClient(redisOptions)
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping TEST_REDIS_URL: %v", err)
	}
	issuer := auth.NewTokenIssuer("tracking-integration-auth-secret")
	env := &trackingIntegrationEnv{
		pool: pool, redis: client, issuer: issuer, schema: schema,
	}
	env.customer = env.actor(t, "customer")
	env.otherCustomer = env.actor(t, "customer")
	env.rider = env.actor(t, "rider")
	restaurant := env.actor(t, "restaurant")
	if _, err := pool.Exec(ctx,
		"INSERT INTO restaurants (id, user_id, name, lat, lng) VALUES ($1, $2, 'Restaurant', 0, 0)",
		restaurant.id, restaurant.tokenUserID); err != nil {
		t.Fatal(err)
	}
	env.city = "tracking-" + uuid.NewString()
	env.store = riders.NewLocationStore(client, env.city)
	env.hub = tracking.NewHub(tracking.NewRedisSubscriber(client))
	trackingHandler := tracking.NewHandler(orders.NewService(pool), env.store, issuer, env.hub, 60,
		tracking.WithHeartbeatInterval(25*time.Millisecond))
	env.handler = platform.NewRouter(platform.Dependencies{
		OrdersHandler:   orders.NewHandler(pool, issuer, nil),
		TrackingHandler: trackingHandler,
		RiderHandler:    riders.NewHandler(pool, issuer, env.store, riders.NewRedisPublisher(client)),
	})
	env.server = httptest.NewServer(env.handler)
	t.Cleanup(func() {
		env.server.Close()
		env.hub.Close()
		pool.Close()
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		adminPool.Close()
		keys := riders.CityKeys(env.city)
		_ = client.Del(context.Background(), keys.Geo, keys.LastSeen, keys.Online,
			riders.RiderOrdersKey(env.rider.id)).Err()
		_ = client.Close()
	})
	return env
}

func (e *trackingIntegrationEnv) actor(t *testing.T, role string) trackingActor {
	t.Helper()
	ctx := context.Background()
	userID, profileID := uuid.NewString(), ""
	if _, err := e.pool.Exec(ctx,
		"INSERT INTO users (id, email, password_hash, role, name) VALUES ($1, $2, 'test', $3, $3)",
		userID, userID+"@example.com", role); err != nil {
		t.Fatal(err)
	}
	if role == "rider" {
		profileID = uuid.NewString()
		if _, err := e.pool.Exec(ctx, "INSERT INTO riders (id, user_id) VALUES ($1, $2)", profileID, userID); err != nil {
			t.Fatal(err)
		}
	}
	if role == "restaurant" {
		profileID = uuid.NewString()
	}
	token, err := e.issuer.Issue(userID, role, profileID)
	if err != nil {
		t.Fatal(err)
	}
	return trackingActor{id: profileID, token: token, tokenUserID: userID}
}

func (e *trackingIntegrationEnv) createOrder(t *testing.T, status string, riderID *string) string {
	t.Helper()
	orderID := uuid.NewString()
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO orders (id, customer_id, restaurant_id, rider_id, status, payment_status,
			total_paise, prep_minutes, pickup_lat, pickup_lng, drop_lat, drop_lng, accepted_at, ready_at)
		VALUES ($1, $2, $3, $4, $5, 'PAID', 100, 30, 0, 0, 0, 1, now() - interval '1 minute', now())`,
		orderID, e.customer.tokenUserID, e.restaurantID(t), riderID, status); err != nil {
		t.Fatal(err)
	}
	if riderID != nil {
		if _, err := e.store.RecordPing(context.Background(), *riderID, 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := e.redis.SAdd(context.Background(), riders.RiderOrdersKey(*riderID), orderID).Err(); err != nil {
			t.Fatal(err)
		}
	}
	return orderID
}

func (e *trackingIntegrationEnv) restaurantID(t *testing.T) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(), "SELECT id::text FROM restaurants LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func waitForSubscribers(t *testing.T, hub *tracking.Hub, orderID string, count int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if hub.SubscriberCount(orderID) == count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("subscriber count = %d, want %d", hub.SubscriberCount(orderID), count)
}
