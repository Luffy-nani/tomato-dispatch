package riders

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const staleRiderRemovalLua = `
local cutoff = tonumber(ARGV[1])
local removed = {}
for i = 2, #ARGV do
	local rider_id = ARGV[i]
	local score = redis.call('ZSCORE', KEYS[2], rider_id)
	if score and tonumber(score) < cutoff then
		redis.call('ZREM', KEYS[1], rider_id)
		redis.call('ZREM', KEYS[2], rider_id)
		redis.call('SREM', KEYS[3], rider_id)
		table.insert(removed, rider_id)
	end
end
return removed
`

var removeStaleScript = redis.NewScript(staleRiderRemovalLua)

type Sweeper struct {
	db                 *pgxpool.Pool
	store              *LocationStore
	offlineAfter       time.Duration
	interval           time.Duration
	now                func() time.Time
	offlineAfterSecond int
}

func NewSweeper(db *pgxpool.Pool, store *LocationStore, offlineAfterSeconds, intervalSeconds int, now func() time.Time) *Sweeper {
	if now == nil {
		now = time.Now
	}
	return &Sweeper{
		db: db, store: store,
		offlineAfter: time.Duration(offlineAfterSeconds) * time.Second,
		interval:     time.Duration(intervalSeconds) * time.Second,
		now:          now, offlineAfterSecond: offlineAfterSeconds,
	}
}

func (s *Sweeper) Run(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			markedOffline, err := s.SweepOnce(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Error("rider offline sweep failed", "error", err)
				continue
			}
			slog.Info("rider offline sweep complete", "marked_offline", markedOffline)
		}
	}
}

func (s *Sweeper) SweepOnce(ctx context.Context) (int64, error) {
	var markedOffline int64
	for {
		cutoff := s.now().Add(-s.offlineAfter).Unix()
		staleIDs, err := s.store.staleRiders(ctx, cutoff)
		if err != nil {
			return markedOffline, fmt.Errorf("find stale riders: %w", err)
		}
		if len(staleIDs) == 0 {
			return markedOffline, nil
		}
		// The Lua script rechecks the score atomically so a ping racing this sweep cannot be removed.
		removedIDs, err := s.store.removeStale(ctx, cutoff, staleIDs)
		if err != nil {
			return markedOffline, fmt.Errorf("remove stale riders: %w", err)
		}
		if len(removedIDs) == 0 {
			continue
		}

		// TODO: Dispatch expiry handles pending offers to riders marked offline.
		ids := make([]pgtype.UUID, 0, len(removedIDs))
		for _, rawID := range removedIDs {
			parsed, err := uuid.Parse(rawID)
			if err != nil {
				return markedOffline, fmt.Errorf("invalid rider ID stored in Redis")
			}
			var id pgtype.UUID
			copy(id.Bytes[:], parsed[:])
			id.Valid = true
			ids = append(ids, id)
		}
		query := fmt.Sprintf(`
			UPDATE riders SET status = 'offline'
			WHERE id = ANY($1) AND status <> 'offline'
			AND (last_seen_at IS NULL OR last_seen_at < now() - interval '%d seconds')`,
			s.offlineAfterSecond)
		tag, err := s.db.Exec(ctx, query, ids)
		if err != nil {
			return markedOffline, fmt.Errorf("mark stale riders offline: %w", err)
		}
		markedOffline += tag.RowsAffected()
	}
}
