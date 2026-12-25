package riders

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

type LocationStore struct {
	client redis.UniversalClient
	keys   RedisKeys
	now    func() time.Time
}

type Candidate struct {
	RiderID        string
	DistanceMeters float64
}

type PingResult struct {
	ActiveOrders []string
	JustOnline   bool
	Timestamp    int64
}

type Publication struct {
	Channel string
	Message []byte
}

type Publisher interface {
	Publish(context.Context, []Publication) error
}

type RedisPublisher struct {
	client redis.UniversalClient
}

func NewLocationStore(client redis.UniversalClient, city string) *LocationStore {
	return &LocationStore{client: client, keys: CityKeys(city), now: time.Now}
}

func NewRedisPublisher(client redis.UniversalClient) *RedisPublisher {
	return &RedisPublisher{client: client}
}

func (p *RedisPublisher) Publish(ctx context.Context, publications []Publication) error {
	if len(publications) == 0 {
		return nil
	}
	pipe := p.client.Pipeline()
	for _, publication := range publications {
		pipe.Publish(ctx, publication.Channel, publication.Message)
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (s *LocationStore) RecordPing(ctx context.Context, riderID string, lat, lng float64) (PingResult, error) {
	now := s.now().Unix()
	pipe := s.client.TxPipeline()
	pipe.GeoAdd(ctx, s.keys.Geo, &redis.GeoLocation{
		Name: riderID, Longitude: lng, Latitude: lat,
	})
	pipe.ZAdd(ctx, s.keys.LastSeen, redis.Z{Score: float64(now), Member: riderID})
	online := pipe.SAdd(ctx, s.keys.Online, riderID)
	orders := pipe.SMembers(ctx, RiderOrdersKey(riderID))
	if _, err := pipe.Exec(ctx); err != nil {
		return PingResult{}, err
	}
	if err := online.Err(); err != nil {
		return PingResult{}, err
	}
	if err := orders.Err(); err != nil {
		return PingResult{}, err
	}
	return PingResult{
		ActiveOrders: orders.Val(),
		JustOnline:   online.Val() == 1,
		Timestamp:    now,
	}, nil
}

func (s *LocationStore) Nearest(ctx context.Context, lat, lng, radiusMeters float64, count int, exclude map[string]bool) ([]Candidate, error) {
	if count <= 0 {
		return []Candidate{}, nil
	}
	locations, err := s.client.GeoSearchLocation(ctx, s.keys.Geo, &redis.GeoSearchLocationQuery{
		GeoSearchQuery: redis.GeoSearchQuery{
			Longitude: lng, Latitude: lat,
			Radius: radiusMeters, RadiusUnit: "m",
			Sort: "ASC", Count: count + len(exclude),
		},
		WithDist: true,
	}).Result()
	if err != nil {
		return nil, err
	}
	candidates := make([]Candidate, 0, count)
	for _, location := range locations {
		if exclude[location.Name] {
			continue
		}
		candidates = append(candidates, Candidate{
			RiderID: location.Name, DistanceMeters: location.Dist,
		})
		if len(candidates) == count {
			break
		}
	}
	return candidates, nil
}

func (s *LocationStore) Position(ctx context.Context, riderID string) (lat, lng float64, ok bool, err error) {
	positions, err := s.client.GeoPos(ctx, s.keys.Geo, riderID).Result()
	if err != nil {
		return 0, 0, false, err
	}
	if len(positions) == 0 || positions[0] == nil {
		return 0, 0, false, nil
	}
	return positions[0].Latitude, positions[0].Longitude, true, nil
}

func (s *LocationStore) IsOnline(ctx context.Context, riderID string) bool {
	online, err := s.isOnline(ctx, riderID)
	if err != nil {
		slog.Error("check rider online state failed", "error", err)
		return false
	}
	return online
}

func (s *LocationStore) OnlineRiders(ctx context.Context) ([]string, error) {
	return s.client.SMembers(ctx, s.keys.Online).Result()
}

func (s *LocationStore) isOnline(ctx context.Context, riderID string) (bool, error) {
	return s.client.SIsMember(ctx, s.keys.Online, riderID).Result()
}

func (s *LocationStore) staleRiders(ctx context.Context, cutoff int64) ([]string, error) {
	return s.client.ZRangeByScore(ctx, s.keys.LastSeen, &redis.ZRangeBy{
		Min: "-inf", Max: "(" + strconv.FormatInt(cutoff, 10), Offset: 0, Count: 500,
	}).Result()
}

func (s *LocationStore) removeStale(ctx context.Context, cutoff int64, riderIDs []string) ([]string, error) {
	args := make([]interface{}, 1, len(riderIDs)+1)
	args[0] = strconv.FormatInt(cutoff, 10)
	args = append(args, stringsToInterfaces(riderIDs)...)
	result, err := removeStaleScript.Run(ctx, s.client,
		[]string{s.keys.Geo, s.keys.LastSeen, s.keys.Online},
		args...).Result()
	if err != nil {
		return nil, err
	}
	rawIDs, ok := result.([]interface{})
	if !ok {
		return nil, errors.New("unexpected stale rider script result")
	}
	removed := make([]string, 0, len(rawIDs))
	for _, value := range rawIDs {
		id, ok := value.(string)
		if !ok {
			return nil, errors.New("unexpected stale rider ID result")
		}
		removed = append(removed, id)
	}
	return removed, nil
}

func stringsToInterfaces(values []string) []interface{} {
	args := make([]interface{}, len(values))
	for i, value := range values {
		args[i] = value
	}
	return args
}
