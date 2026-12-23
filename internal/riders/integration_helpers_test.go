package riders

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type riderTestActor struct {
	userID string
	id     string
	token  string
	role   string
}

type riderIntegrationEnv struct {
	pool      *pgxpool.Pool
	redis     *redis.Client
	store     *LocationStore
	keys      RedisKeys
	city      string
	issuer    *auth.TokenIssuer
	publisher *recordingPublisher
	handler   http.Handler
	riderIDs  []string
}

type recordingPublisher struct {
	mu           sync.Mutex
	publications []Publication
}

func (p *recordingPublisher) Publish(_ context.Context, publications []Publication) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, publication := range publications {
		p.publications = append(p.publications, Publication{
			Channel: publication.Channel, Message: append([]byte(nil), publication.Message...),
		})
	}
	return nil
}

func (p *recordingPublisher) snapshot() []Publication {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Publication(nil), p.publications...)
}

func (p *recordingPublisher) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.publications = nil
}

func newRiderIntegrationEnv(t *testing.T) *riderIntegrationEnv {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	redisURL := os.Getenv("TEST_REDIS_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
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
	schema := "riders_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		adminPool.Close()
		t.Fatalf("create rider test schema: %v", err)
	}
	parsedDBURL, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsedDBURL.Query()
	query.Set("search_path", schema)
	parsedDBURL.RawQuery = query.Encode()
	scopedURL := parsedDBURL.String()

	var pool *pgxpool.Pool
	var env *riderIntegrationEnv
	redisOptions, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse TEST_REDIS_URL: %v", err)
	}
	redisOptions.PoolSize = 32
	client := redis.NewClient(redisOptions)
	city := "rider-test-" + uuid.NewString()
	keys := CityKeys(city)
	t.Cleanup(func() {
		if pool != nil {
			pool.Close()
		}
		_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		adminPool.Close()
		cleanupKeys := []string{keys.Geo, keys.LastSeen, keys.Online}
		if env != nil {
			for _, id := range env.riderIDs {
				cleanupKeys = append(cleanupKeys, RiderOrdersKey(id))
			}
		}
		_ = client.Del(context.Background(), cleanupKeys...).Err()
		_ = client.Close()
	})
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping TEST_REDIS_URL: %v", err)
	}
	if _, err := platform.RunMigrations(ctx, scopedURL); err != nil {
		t.Fatalf("apply rider test migrations: %v", err)
	}
	pool, err = pgxpool.New(ctx, scopedURL)
	if err != nil {
		t.Fatalf("open rider test pool: %v", err)
	}

	issuer := auth.NewTokenIssuer("rider-integration-auth-secret")
	publisher := &recordingPublisher{}
	store := NewLocationStore(client, city)
	env = &riderIntegrationEnv{
		pool: pool, redis: client, store: store, keys: keys, city: city,
		issuer: issuer, publisher: publisher,
	}
	env.handler = platform.NewRouter(platform.Dependencies{
		RiderHandler: NewHandler(pool, issuer, store, publisher),
	})
	return env
}

func newRedisStore(t *testing.T) (*redis.Client, *LocationStore, string) {
	t.Helper()
	rawURL := os.Getenv("TEST_REDIS_URL")
	if rawURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatalf("parse TEST_REDIS_URL: %v", err)
	}
	options.PoolSize = 32
	client := redis.NewClient(options)
	if err := client.Ping(context.Background()).Err(); err != nil {
		client.Close()
		t.Fatalf("ping TEST_REDIS_URL: %v", err)
	}
	city := "rider-test-" + uuid.NewString()
	keys := CityKeys(city)
	t.Cleanup(func() {
		_ = client.Del(context.Background(), keys.Geo, keys.LastSeen, keys.Online).Err()
		_ = client.Close()
	})
	return client, NewLocationStore(client, city), city
}

func (e *riderIntegrationEnv) actor(t *testing.T, role string) riderTestActor {
	t.Helper()
	userID := uuid.NewString()
	if _, err := e.pool.Exec(context.Background(),
		"INSERT INTO users (id, email, password_hash, role, name) VALUES ($1, $2, 'test', $3, $3)",
		userID, userID+"@example.com", role); err != nil {
		t.Fatal(err)
	}
	profileID := ""
	if role == "rider" {
		profileID = uuid.NewString()
		if _, err := e.pool.Exec(context.Background(),
			"INSERT INTO riders (id, user_id) VALUES ($1, $2)", profileID, userID); err != nil {
			t.Fatal(err)
		}
		e.riderIDs = append(e.riderIDs, profileID)
	}
	token, err := e.issuer.Issue(userID, role, profileID)
	if err != nil {
		t.Fatal(err)
	}
	return riderTestActor{userID: userID, id: profileID, token: token, role: role}
}

func (e *riderIntegrationEnv) addUpdateCounter(t *testing.T) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), "ALTER TABLE riders ADD COLUMN test_update_count integer NOT NULL DEFAULT 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `CREATE FUNCTION count_rider_updates() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.test_update_count = OLD.test_update_count + 1;
			RETURN NEW;
		END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `CREATE TRIGGER count_rider_updates BEFORE UPDATE ON riders
		FOR EACH ROW EXECUTE FUNCTION count_rider_updates()`); err != nil {
		t.Fatal(err)
	}
}
