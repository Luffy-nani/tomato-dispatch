package riders

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestRiderOfflineSweeperIntegration(t *testing.T) {
	env := newRiderIntegrationEnv(t)
	stale := env.actor(t, "rider")
	fresh := env.actor(t, "rider")
	seed := time.Now().UTC().Truncate(time.Second)
	env.store.now = func() time.Time { return seed.Add(-61 * time.Second) }
	if _, err := env.store.RecordPing(context.Background(), stale.id, 12, 77); err != nil {
		t.Fatal(err)
	}
	env.store.now = func() time.Time { return seed.Add(-59 * time.Second) }
	if _, err := env.store.RecordPing(context.Background(), fresh.id, 13, 78); err != nil {
		t.Fatal(err)
	}
	markRiderLastSeen(t, env, stale.id, seed.Add(-61*time.Second))
	markRiderLastSeen(t, env, fresh.id, seed.Add(-59*time.Second))

	sweeper := NewSweeper(env.pool, env.store, 60, 10, func() time.Time { return seed })
	marked, err := sweeper.SweepOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if marked != 1 {
		t.Fatalf("SweepOnce marked %d riders offline, want 1", marked)
	}
	assertRedisRiderState(t, env, stale.id, false)
	assertRedisRiderState(t, env, fresh.id, true)
	assertDatabaseRiderStatus(t, env, stale.id, "offline")
	assertDatabaseRiderStatus(t, env, fresh.id, "online")

	offlineView := riderRequest(env.handler, http.MethodGet, "/api/riders/"+stale.id, "", stale.token)
	if offlineView.Code != http.StatusOK {
		t.Fatalf("GET swept rider = %d %s", offlineView.Code, offlineView.Body.String())
	}
	var response RiderResponse
	if err := json.Unmarshal(offlineView.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Online || response.Location != nil {
		t.Fatalf("swept rider GET = %+v, want offline with null location", response)
	}

	env.store.now = time.Now
	ping := riderRequest(env.handler, http.MethodPost, "/api/riders/"+stale.id+"/location", `{"lat":12,"lng":77}`, stale.token)
	if ping.Code != http.StatusOK {
		t.Fatalf("ping after sweep = %d %s", ping.Code, ping.Body.String())
	}
	assertRedisRiderState(t, env, stale.id, true)
	assertDatabaseRiderStatus(t, env, stale.id, "online")
}

func TestConcurrentSweepersAndPingRace(t *testing.T) {
	env := newRiderIntegrationEnv(t)
	seed := time.Now().UTC().Truncate(time.Second)
	staleTime := seed.Add(-61 * time.Second)
	env.store.now = func() time.Time { return staleTime }
	staleActors := make([]riderTestActor, 20)
	for i := range staleActors {
		staleActors[i] = env.actor(t, "rider")
		seedStaleRider(t, env, staleActors[i].id, staleTime)
	}
	sweeperNow := func() time.Time { return seed }
	sweepers := []*Sweeper{
		NewSweeper(env.pool, env.store, 60, 10, sweeperNow),
		NewSweeper(env.pool, env.store, 60, 10, sweeperNow),
	}
	var wg sync.WaitGroup
	type sweepResult struct {
		count int64
		err   error
	}
	results := make(chan sweepResult, len(sweepers))
	start := make(chan struct{})
	for _, sweeper := range sweepers {
		wg.Add(1)
		go func(sweeper *Sweeper) {
			defer wg.Done()
			<-start
			count, err := sweeper.SweepOnce(context.Background())
			results <- sweepResult{count: count, err: err}
		}(sweeper)
	}
	close(start)
	wg.Wait()
	close(results)
	var marked int64
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		marked += result.count
	}
	if marked != int64(len(staleActors)) {
		t.Fatalf("concurrent sweepers marked %d riders, want %d exactly once", marked, len(staleActors))
	}
	for _, actor := range staleActors {
		assertRedisRiderState(t, env, actor.id, false)
		assertDatabaseRiderStatus(t, env, actor.id, "offline")
	}

	rider := env.actor(t, "rider")
	pingTime := seed.Add(2 * time.Second)
	sweeper := NewSweeper(env.pool, env.store, 60, 10, sweeperNow)
	env.store.now = func() time.Time { return pingTime }
	for iteration := 0; iteration < 200; iteration++ {
		seedStaleRider(t, env, rider.id, seed.Add(-61*time.Second))
		start = make(chan struct{})
		pingDone := make(chan *httptest.ResponseRecorder, 1)
		sweepDone := make(chan error, 1)
		go func() {
			<-start
			pingDone <- riderRequest(env.handler, http.MethodPost,
				"/api/riders/"+rider.id+"/location", `{"lat":12.5,"lng":77.5}`, rider.token)
		}()
		go func() {
			<-start
			_, err := sweeper.SweepOnce(context.Background())
			sweepDone <- err
		}()
		close(start)
		pingResponse := <-pingDone
		if pingResponse.Code != http.StatusOK {
			t.Fatalf("race ping %d returned %d %s", iteration, pingResponse.Code, pingResponse.Body.String())
		}
		if err := <-sweepDone; err != nil {
			t.Fatalf("race sweep %d: %v", iteration, err)
		}
		assertRedisRiderState(t, env, rider.id, true)
		assertDatabaseRiderStatus(t, env, rider.id, "online")
		score, err := env.redis.ZScore(context.Background(), env.keys.LastSeen, rider.id).Result()
		if err != nil || score < float64(pingTime.Unix()) {
			t.Fatalf("fresh score removed in race %d: score=%v err=%v", iteration, score, err)
		}
	}
}

func TestSweeperDrainsBatchesOfMoreThan500(t *testing.T) {
	env := newRiderIntegrationEnv(t)
	seed := time.Now().UTC().Truncate(time.Second)
	staleTime := seed.Add(-61 * time.Second)
	env.store.now = func() time.Time { return staleTime }
	rider := env.actor(t, "rider")
	seedStaleRider(t, env, rider.id, staleTime)

	pipe := env.redis.Pipeline()
	for i := 0; i < 500; i++ {
		id := uuid.NewString()
		pipe.GeoAdd(context.Background(), env.keys.Geo, &redis.GeoLocation{
			Name: id, Longitude: 77, Latitude: 12,
		})
		pipe.ZAdd(context.Background(), env.keys.LastSeen, redis.Z{Score: float64(staleTime.Unix()), Member: id})
		pipe.SAdd(context.Background(), env.keys.Online, id)
	}
	if _, err := pipe.Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
	marked, err := NewSweeper(env.pool, env.store, 60, 10, func() time.Time { return seed }).
		SweepOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if marked != 1 {
		t.Fatalf("marked %d database riders offline, want 1", marked)
	}
	if remaining, err := env.redis.ZCard(context.Background(), env.keys.LastSeen).Result(); err != nil || remaining != 0 {
		t.Fatalf("stale zset has %d members after sweep, err=%v", remaining, err)
	}
}

func seedStaleRider(t *testing.T, env *riderIntegrationEnv, riderID string, lastSeen time.Time) {
	t.Helper()
	ctx := context.Background()
	pipe := env.redis.TxPipeline()
	pipe.GeoAdd(ctx, env.keys.Geo, &redis.GeoLocation{Name: riderID, Longitude: 77, Latitude: 12})
	pipe.ZAdd(ctx, env.keys.LastSeen, redis.Z{Score: float64(lastSeen.Unix()), Member: riderID})
	pipe.SAdd(ctx, env.keys.Online, riderID)
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	markRiderLastSeen(t, env, riderID, lastSeen)
}

func markRiderLastSeen(t *testing.T, env *riderIntegrationEnv, riderID string, lastSeen time.Time) {
	t.Helper()
	if _, err := env.pool.Exec(context.Background(),
		"UPDATE riders SET status = 'online', last_seen_at = $2 WHERE id = $1", riderID, lastSeen); err != nil {
		t.Fatal(err)
	}
}

func assertRedisRiderState(t *testing.T, env *riderIntegrationEnv, riderID string, online bool) {
	t.Helper()
	_, _, positioned, err := env.store.Position(context.Background(), riderID)
	if err != nil {
		t.Fatal(err)
	}
	_, scoreErr := env.redis.ZScore(context.Background(), env.keys.LastSeen, riderID).Result()
	scored := scoreErr == nil
	if scoreErr != nil && !errors.Is(scoreErr, redis.Nil) {
		t.Fatal(scoreErr)
	}
	onlineSet := env.store.IsOnline(context.Background(), riderID)
	if positioned != online || scored != online || onlineSet != online {
		t.Fatalf("Redis rider state: geo=%v lastseen=%v online=%v, want all %v", positioned, scored, onlineSet, online)
	}
}

func assertDatabaseRiderStatus(t *testing.T, env *riderIntegrationEnv, riderID, want string) {
	t.Helper()
	var status string
	if err := env.pool.QueryRow(context.Background(), "SELECT status FROM riders WHERE id = $1", riderID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != want {
		t.Fatalf("rider database status = %q, want %q", status, want)
	}
}
