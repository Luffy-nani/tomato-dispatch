package riders

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestCityKeysShareTheCityHashTag(t *testing.T) {
	keys := CityKeys("north")
	for _, key := range []string{keys.Geo, keys.LastSeen, keys.Online} {
		if !strings.Contains(key, "{north}") {
			t.Errorf("city key %q does not contain shared hash tag", key)
		}
	}
	if got := RiderOrdersKey("rider-1"); got != "rider:{rider-1}:orders" {
		t.Fatalf("rider orders key = %q", got)
	}
}

func TestLocationStoreRecordsAndFindsPositions(t *testing.T) {
	client, store, _ := newRedisStore(t)
	ctx := context.Background()
	store.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	riderID := uuid.NewString()

	first, err := store.RecordPing(ctx, riderID, 12.9716, 77.5946)
	if err != nil {
		t.Fatal(err)
	}
	if !first.JustOnline {
		t.Fatal("first ping did not mark rider newly online")
	}
	lat, lng, ok, err := store.Position(ctx, riderID)
	if err != nil || !ok {
		t.Fatalf("Position() = (%v, %v, %v, %v)", lat, lng, ok, err)
	}
	if math.Abs(lat-12.9716) > 1e-4 || math.Abs(lng-77.5946) > 1e-4 {
		t.Fatalf("position = %v,%v", lat, lng)
	}
	score, err := client.ZScore(ctx, store.keys.LastSeen, riderID).Result()
	if err != nil || score != float64(first.Timestamp) {
		t.Fatalf("last seen score = %v, %v; want %d", score, err, first.Timestamp)
	}
	if !store.IsOnline(ctx, riderID) {
		t.Fatal("rider missing from online set")
	}

	second, err := store.RecordPing(ctx, riderID, 12.972, 77.595)
	if err != nil {
		t.Fatal(err)
	}
	if second.JustOnline {
		t.Fatal("steady rider was reported newly online")
	}
	lat, lng, ok, err = store.Position(ctx, riderID)
	if err != nil || !ok || math.Abs(lat-12.972) > 1e-4 || math.Abs(lng-77.595) > 1e-4 {
		t.Fatalf("updated position = (%v, %v, %v, %v)", lat, lng, ok, err)
	}
	if store.IsOnline(ctx, uuid.NewString()) {
		t.Fatal("unknown rider reported online")
	}
}

func TestLocationStoreNearestRiders(t *testing.T) {
	_, store, _ := newRedisStore(t)
	ctx := context.Background()
	ids := make([]string, 20)
	for i := range ids {
		ids[i] = uuid.NewString()
		_, err := store.RecordPing(ctx, ids[i], 0, float64(i)*0.001)
		if err != nil {
			t.Fatal(err)
		}
	}

	nearest, err := store.Nearest(ctx, 0, 0, 600, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nearest) != 3 || nearest[0].RiderID != ids[0] || nearest[1].RiderID != ids[1] ||
		nearest[0].DistanceMeters > nearest[1].DistanceMeters || nearest[1].DistanceMeters > nearest[2].DistanceMeters {
		t.Fatalf("nearest candidates = %+v", nearest)
	}
	for _, candidate := range nearest {
		if candidate.DistanceMeters > 600 {
			t.Errorf("candidate %s at %fm exceeds radius", candidate.RiderID, candidate.DistanceMeters)
		}
	}

	withinRadius, err := store.Nearest(ctx, 0, 0, 150, 20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(withinRadius) != 2 || withinRadius[0].RiderID != ids[0] || withinRadius[1].RiderID != ids[1] {
		t.Fatalf("radius candidates = %+v, want the two closest riders", withinRadius)
	}

	exclude := map[string]bool{ids[0]: true, ids[1]: true, ids[2]: true}
	remaining, err := store.Nearest(ctx, 0, 0, 600, 3, exclude)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 3 || remaining[0].RiderID != ids[3] || remaining[1].RiderID != ids[4] ||
		remaining[2].RiderID != ids[5] {
		t.Fatalf("excluded candidates = %+v, want 3 nearest non-excluded riders", remaining)
	}
}

func TestConcurrentLocationPingsKeepRedisStructuresConsistent(t *testing.T) {
	client, store, _ := newRedisStore(t)
	ctx := context.Background()
	store.now = time.Now
	const ridersCount, pingsPerRider = 100, 20
	ids := make([]string, ridersCount)
	for i := range ids {
		ids[i] = uuid.NewString()
	}

	var wait sync.WaitGroup
	errors := make(chan error, ridersCount*pingsPerRider)
	for _, riderID := range ids {
		for ping := range pingsPerRider {
			wait.Add(1)
			go func(riderID string, ping int) {
				defer wait.Done()
				lat := 12.0 + float64(ping)/10000
				lng := 77.0 + float64(ping)/10000
				if _, err := store.RecordPing(ctx, riderID, lat, lng); err != nil {
					errors <- err
				}
			}(riderID, ping)
		}
	}
	wait.Wait()
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}

	for _, riderID := range ids {
		if _, _, ok, err := store.Position(ctx, riderID); err != nil || !ok {
			t.Fatalf("rider %s missing from GEO: ok=%v err=%v", riderID, ok, err)
		}
		if _, err := client.ZScore(ctx, store.keys.LastSeen, riderID).Result(); err != nil {
			t.Fatalf("rider %s missing from lastseen: %v", riderID, err)
		}
		if !store.IsOnline(ctx, riderID) {
			t.Fatalf("rider %s missing from online set", riderID)
		}
	}
}

func BenchmarkLocationStoreRecordPing(b *testing.B) {
	rawURL := os.Getenv("TEST_REDIS_URL")
	if rawURL == "" {
		b.Skip("TEST_REDIS_URL is not set")
	}
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		b.Fatal(err)
	}
	options.PoolSize = 32
	client := redis.NewClient(options)
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		client.Close()
		b.Fatal(err)
	}
	city := "rider-bench-" + uuid.NewString()
	store := NewLocationStore(client, city)
	keys := CityKeys(city)
	defer func() {
		_ = client.Del(ctx, keys.Geo, keys.LastSeen, keys.Online).Err()
		_ = client.Close()
	}()
	riderID := uuid.NewString()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.RecordPing(ctx, riderID, 12.9716, 77.5946); err != nil {
			b.Fatal(fmt.Errorf("record ping: %w", err))
		}
	}
}
