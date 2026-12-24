package riders

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestRiderLocationPingIntegration(t *testing.T) {
	env := newRiderIntegrationEnv(t)
	rider := env.actor(t, "rider")
	env.addUpdateCounter(t)
	orderIDs := []string{uuid.NewString(), uuid.NewString()}
	if err := env.redis.SAdd(context.Background(), RiderOrdersKey(rider.id), orderIDs[0], orderIDs[1]).Err(); err != nil {
		t.Fatal(err)
	}

	response := riderRequest(env.handler, http.MethodPost, "/api/riders/"+rider.id+"/location",
		`{"latitude":12.9716,"longitude":77.5946,"accuracy":3,"speed":2,"heading":90,"timestamp":123}`, rider.token)
	if response.Code != http.StatusOK || response.Body.String() != `{"status":"ok"}` {
		t.Fatalf("first ping = %d %s", response.Code, response.Body.String())
	}
	assertRedisLocation(t, env, rider.id, 12.9716, 77.5946)

	var status string
	var lastSeen pgtype.Timestamptz
	var updateCount int
	if err := env.pool.QueryRow(context.Background(),
		"SELECT status, last_seen_at, test_update_count FROM riders WHERE id = $1", rider.id).
		Scan(&status, &lastSeen, &updateCount); err != nil {
		t.Fatal(err)
	}
	if status != "online" || !lastSeen.Valid || updateCount != 1 {
		t.Fatalf("after initial ping: status=%q last_seen=%v update_count=%d", status, lastSeen, updateCount)
	}
	assertLocationPublications(t, env.publisher.snapshot(), rider.id, orderIDs, 12.9716, 77.5946)

	env.publisher.reset()
	response = riderRequest(env.handler, http.MethodPost, "/api/riders/"+rider.id+"/location",
		`{"lat":12.972,"lon":77.595,"accuracy":4}`, rider.token)
	if response.Code != http.StatusOK {
		t.Fatalf("second ping = %d %s", response.Code, response.Body.String())
	}
	assertRedisLocation(t, env, rider.id, 12.972, 77.595)
	if err := env.pool.QueryRow(context.Background(), "SELECT test_update_count FROM riders WHERE id = $1", rider.id).
		Scan(&updateCount); err != nil {
		t.Fatal(err)
	}
	if updateCount != 1 {
		t.Fatalf("steady ping caused %d Postgres writes, want 1 initial transition only", updateCount)
	}
	assertLocationPublications(t, env.publisher.snapshot(), rider.id, orderIDs, 12.972, 77.595)

	env.publisher.reset()
	emptyOrdersRider := env.actor(t, "rider")
	response = riderRequest(env.handler, http.MethodPost, "/api/riders/"+emptyOrdersRider.id+"/location",
		`{"lat":1,"lng":2,"future_field":"ignored"}`, emptyOrdersRider.token)
	if response.Code != http.StatusOK {
		t.Fatalf("empty-orders ping = %d %s", response.Code, response.Body.String())
	}
	if publications := env.publisher.snapshot(); len(publications) != 0 {
		t.Fatalf("empty active order set published %d messages", len(publications))
	}
}

func TestRiderGetIntegration(t *testing.T) {
	env := newRiderIntegrationEnv(t)
	rider := env.actor(t, "rider")
	other := env.actor(t, "rider")
	admin := env.actor(t, "admin")
	response := riderRequest(env.handler, http.MethodPost, "/api/riders/"+rider.id+"/location",
		`{"lat":12.9,"lng":77.5}`, rider.token)
	if response.Code != http.StatusOK {
		t.Fatalf("setup ping = %d %s", response.Code, response.Body.String())
	}

	self := riderRequest(env.handler, http.MethodGet, "/api/riders/"+rider.id, "", rider.token)
	if self.Code != http.StatusOK {
		t.Fatalf("rider self GET = %d %s", self.Code, self.Body.String())
	}
	var result RiderResponse
	if err := json.Unmarshal(self.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ID != rider.id || result.Status != "online" || !result.Online ||
		result.Load != 0 || result.Capacity != 2 || result.LastSeenAt == nil || result.Location == nil ||
		math.Abs(result.Location.Lat-12.9) > 1e-4 || math.Abs(result.Location.Lng-77.5) > 1e-4 {
		t.Fatalf("self GET result = %+v", result)
	}

	forbidden := riderRequest(env.handler, http.MethodGet, "/api/riders/"+rider.id, "", other.token)
	assertRiderError(t, forbidden, http.StatusForbidden, "FORBIDDEN")
	adminResult := riderRequest(env.handler, http.MethodGet, "/api/riders/"+rider.id, "", admin.token)
	if adminResult.Code != http.StatusOK {
		t.Fatalf("admin GET = %d %s", adminResult.Code, adminResult.Body.String())
	}
	missing := riderRequest(env.handler, http.MethodGet, "/api/riders/"+uuid.NewString(), "", admin.token)
	assertRiderError(t, missing, http.StatusNotFound, "NOT_FOUND")
	malformed := riderRequest(env.handler, http.MethodGet, "/api/riders/nope", "", admin.token)
	assertRiderError(t, malformed, http.StatusNotFound, "NOT_FOUND")
}

func assertRedisLocation(t *testing.T, env *riderIntegrationEnv, riderID string, wantLat, wantLng float64) {
	t.Helper()
	lat, lng, ok, err := env.store.Position(context.Background(), riderID)
	if err != nil || !ok {
		t.Fatalf("rider position missing: lat=%v lng=%v ok=%v err=%v", lat, lng, ok, err)
	}
	if math.Abs(lat-wantLat) > 1e-4 || math.Abs(lng-wantLng) > 1e-4 {
		t.Fatalf("stored position = (%v,%v), want (%v,%v)", lat, lng, wantLat, wantLng)
	}
	score, err := env.redis.ZScore(context.Background(), env.keys.LastSeen, riderID).Result()
	if err != nil || score == 0 {
		t.Fatalf("lastseen score = %v, %v", score, err)
	}
	if !env.store.IsOnline(context.Background(), riderID) {
		t.Fatal("rider missing from Redis online set")
	}
}

func assertLocationPublications(t *testing.T, publications []Publication, riderID string, orderIDs []string, lat, lng float64) {
	t.Helper()
	if len(publications) != len(orderIDs) {
		t.Fatalf("published %d messages, want %d", len(publications), len(orderIDs))
	}
	wantChannels := make(map[string]bool, len(orderIDs))
	for _, orderID := range orderIDs {
		wantChannels[OrderChannel(orderID)] = true
	}
	for _, publication := range publications {
		if !wantChannels[publication.Channel] {
			t.Errorf("unexpected publication channel %q", publication.Channel)
		}
		var message struct {
			Type    string  `json:"type"`
			RiderID string  `json:"rider_id"`
			Lat     float64 `json:"lat"`
			Lng     float64 `json:"lng"`
			TS      int64   `json:"ts"`
		}
		if err := json.Unmarshal(publication.Message, &message); err != nil {
			t.Fatal(err)
		}
		if message.Type != "rider_location" || message.RiderID != riderID ||
			math.Abs(message.Lat-lat) > 1e-4 || math.Abs(message.Lng-lng) > 1e-4 ||
			message.TS < time.Now().Unix()-10 {
			t.Errorf("location publication = %+v", message)
		}
		delete(wantChannels, publication.Channel)
	}
	if len(wantChannels) != 0 {
		t.Errorf("missing channels: %v", wantChannels)
	}
}
