package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
)

const (
	surgeKey      = "dispatch:surge"
	surgeTTL      = 15 * time.Second
	surgeInterval = 5 * time.Second
)

type SurgeState struct {
	Level   float64 `json:"level"`
	Demand  int     `json:"demand"`
	Supply  int     `json:"supply"`
	Ratio   float64 `json:"ratio"`
	Enabled bool    `json:"enabled"`
}

func surgeLevel(demand, supply int, threshold, maxMultiplier float64) float64 {
	ratio := float64(demand) / float64(max(supply, 1))
	if ratio <= threshold {
		return 1
	}
	return 1 + math.Min(ratio-threshold, maxMultiplier-1)
}

func (w *Worker) updateSurge(ctx context.Context) error {
	online, err := w.locations.OnlineRiders(ctx)
	if err != nil {
		return err
	}
	var state SurgeState
	state.Enabled = w.settings.SurgeEnabled
	if err := w.db.QueryRow(ctx, `SELECT count(*) FROM orders
		WHERE status = 'READY' AND rider_id IS NULL`).Scan(&state.Demand); err != nil {
		return err
	}
	if len(online) > 0 {
		if err := w.db.QueryRow(ctx, `SELECT count(*) FROM riders
			WHERE id = ANY($1::uuid[]) AND status = 'online' AND load < capacity`, online).
			Scan(&state.Supply); err != nil {
			return err
		}
	}
	state.Ratio = float64(state.Demand) / float64(max(state.Supply, 1))
	state.Level = 1
	if state.Enabled {
		state.Level = surgeLevel(state.Demand, state.Supply, w.settings.SurgeThreshold, w.settings.SurgeMaxMultiplier)
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return w.redis.Set(ctx, surgeKey, encoded, surgeTTL).Err()
}

func (w *Worker) surgeState(ctx context.Context) SurgeState {
	state, err := readSurgeState(ctx, w.redis, w.settings.SurgeEnabled)
	if err != nil {
		return SurgeState{Level: 1, Enabled: w.settings.SurgeEnabled}
	}
	return state
}

func readSurgeState(ctx context.Context, client redis.UniversalClient, enabled bool) (SurgeState, error) {
	raw, err := client.Get(ctx, surgeKey).Result()
	if errors.Is(err, redis.Nil) {
		return SurgeState{Level: 1, Enabled: enabled}, nil
	}
	if err != nil {
		return SurgeState{}, err
	}
	var state SurgeState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return SurgeState{}, err
	}
	state.Enabled = enabled
	if !enabled {
		state.Level = 1
	}
	return state, nil
}

func NewSurgeHandler(client redis.UniversalClient, issuer *auth.TokenIssuer, settings Settings, limiter *platform.RateLimiter) http.Handler {
	router := chi.NewRouter()
	router.With(issuer.AuthenticateRateLimited(limiter, platform.RateLimitGeneral), auth.RequireRole("admin")).
		Get("/surge", func(w http.ResponseWriter, r *http.Request) {
			state, err := readSurgeState(r.Context(), client, settings.SurgeEnabled)
			if err != nil {
				platform.WriteError(w, platform.ServiceUnavailable())
				return
			}
			if state.Level == 0 {
				state.Level = 1
			}
			platform.WriteJSON(w, http.StatusOK, state)
		})
	return router
}
