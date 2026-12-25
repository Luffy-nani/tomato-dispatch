package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/riders"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	consumerGroup  = "dispatchers"
	expiryInterval = 2 * time.Second
	reclaimIdle    = 30 * time.Second
)

type Settings struct {
	RadiusMeters       float64
	MaxRadiusMeters    float64
	OfferTTL           time.Duration
	Candidates         int
	Concurrency        int
	ReconcileInterval  time.Duration
	BatchingEnabled    bool
	BatchMaxPickupKM   float64
	BatchMaxDropKM     float64
	SurgeEnabled       bool
	SurgeThreshold     float64
	SurgeMaxMultiplier float64
}

type Worker struct {
	db        *pgxpool.Pool
	redis     redis.UniversalClient
	locations *riders.LocationStore
	settings  Settings
	consumer  string
}

func NewWorker(db *pgxpool.Pool, client redis.UniversalClient, locations *riders.LocationStore, settings Settings) *Worker {
	host, err := os.Hostname()
	if err != nil {
		host = "worker"
	}
	return &Worker{
		db: db, redis: client, locations: locations, settings: settings,
		consumer: host + "-" + strconv.Itoa(os.Getpid()),
	}
}

func (w *Worker) Run(ctx context.Context) {
	if err := w.redis.XGroupCreateMkStream(ctx, platform.DispatchOrdersStream, consumerGroup, "0").Err(); err != nil && !isBusyGroup(err) {
		slog.Error("create dispatch consumer group failed", "error", err)
		return
	}

	var workers sync.WaitGroup
	workers.Add(w.settings.Concurrency + 3)
	for range w.settings.Concurrency {
		go func() {
			defer workers.Done()
			w.consume(ctx)
		}()
	}
	go func() {
		defer workers.Done()
		w.runTicker(ctx, w.settings.ReconcileInterval, w.ReconcileOnce, "dispatch reconciliation")
	}()
	go func() {
		defer workers.Done()
		w.runTicker(ctx, expiryInterval, w.ExpireOnce, "offer expiry")
	}()
	go func() {
		defer workers.Done()
		w.runTicker(ctx, surgeInterval, w.updateSurge, "surge monitor")
	}()
	<-ctx.Done()
	workers.Wait()
}

func isBusyGroup(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "BUSYGROUP")
}

func (w *Worker) runTicker(ctx context.Context, interval time.Duration, action func(context.Context) error, name string) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := action(ctx); err != nil && ctx.Err() == nil {
				slog.Error(name+" failed", "error", err)
			}
		}
	}
}

func (w *Worker) consume(ctx context.Context) {
	cursor := "0-0"
	for ctx.Err() == nil {
		messages, next, err := w.redis.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream: platform.DispatchOrdersStream, Group: consumerGroup, Consumer: w.consumer,
			MinIdle: reclaimIdle, Start: cursor, Count: 1,
		}).Result()
		if err == nil && len(messages) > 0 {
			cursor = next
			w.handleMessage(ctx, messages[0])
			continue
		}
		if err != nil && !errors.Is(err, redis.Nil) && ctx.Err() == nil {
			slog.Error("claim pending dispatch job failed", "error", err)
			time.Sleep(time.Second)
			continue
		}
		if next == "0-0" {
			cursor = "0-0"
		} else if next != "" {
			cursor = next
			continue
		}
		streams, err := w.redis.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: consumerGroup, Consumer: w.consumer,
			Streams: []string{platform.DispatchOrdersStream, ">"}, Count: 1, Block: time.Second,
		}).Result()
		if err != nil && !errors.Is(err, redis.Nil) && ctx.Err() == nil {
			slog.Error("read dispatch job failed", "error", err)
			time.Sleep(time.Second)
			continue
		}
		for _, stream := range streams {
			for _, message := range stream.Messages {
				w.handleMessage(ctx, message)
			}
		}
	}
}

func (w *Worker) handleMessage(ctx context.Context, message redis.XMessage) {
	orderID, ok := message.Values["order_id"].(string)
	if !ok || orderID == "" {
		_ = w.redis.XAck(ctx, platform.DispatchOrdersStream, consumerGroup, message.ID).Err()
		return
	}
	if err := w.DispatchOrder(ctx, orderID); err != nil {
		slog.Error("dispatch order failed", "order_id", orderID, "error", err)
		return
	}
	if err := w.redis.XAck(ctx, platform.DispatchOrdersStream, consumerGroup, message.ID).Err(); err != nil {
		slog.Error("ack dispatch job failed", "order_id", orderID, "error", err)
	}
}

func (w *Worker) DispatchOrder(ctx context.Context, orderID string) error {
	var status string
	var riderID *string
	var attempts int
	var pickupLat, pickupLng, dropLat, dropLng float64
	err := w.db.QueryRow(ctx, `
		SELECT status, rider_id::text, dispatch_attempts, pickup_lat, pickup_lng, drop_lat, drop_lng
		FROM orders WHERE id = $1
		AND (next_dispatch_at IS NULL OR next_dispatch_at <= now())`, orderID).
		Scan(&status, &riderID, &attempts, &pickupLat, &pickupLng, &dropLat, &dropLng)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load ready order: %w", err)
	}
	if status != "READY" || riderID != nil {
		return nil
	}

	var liveOffer bool
	if err := w.db.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM offers WHERE order_id = $1 AND status IN ('PENDING', 'ACCEPTED')
	)`, orderID).Scan(&liveOffer); err != nil {
		return fmt.Errorf("check live offer: %w", err)
	}
	if liveOffer {
		return nil
	}

	rows, err := w.db.Query(ctx, "SELECT rider_id::text FROM offers WHERE order_id = $1", orderID)
	if err != nil {
		return fmt.Errorf("load excluded riders: %w", err)
	}
	exclude := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("read excluded rider: %w", err)
		}
		exclude[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read excluded riders: %w", err)
	}
	rows.Close()

	surge := w.surgeState(ctx)
	radius := math.Min(w.settings.MaxRadiusMeters, w.settings.RadiusMeters*math.Pow(1.5, float64(attempts))*surge.Level)
	slog.Info("dispatch order", "order_id", orderID, "surge_level", surge.Level, "radius_m", radius)
	candidates, err := w.locations.Nearest(ctx, pickupLat, pickupLng, radius, max(w.settings.Candidates, 500), exclude)
	if err != nil {
		return fmt.Errorf("find nearby riders: %w", err)
	}
	ranked := candidates
	batchMatches := map[string]batchMatch{}
	if w.settings.BatchingEnabled && len(candidates) > 0 {
		ranked, batchMatches, err = w.rankBatchCandidates(ctx, orderDetails{
			pickupLat: pickupLat, pickupLng: pickupLng, dropLat: dropLat, dropLng: dropLng,
		}, candidates)
		if err != nil {
			return fmt.Errorf("rank batch candidates: %w", err)
		}
	}
	for _, candidate := range ranked {
		if !w.locations.IsOnline(ctx, candidate.RiderID) {
			continue
		}
		created, taken, err := w.tryOffer(ctx, orderID, candidate.RiderID, candidate.DistanceMeters, batchMatches[candidate.RiderID])
		if err != nil {
			return err
		}
		if taken {
			return nil
		}
		if created {
			return nil
		}
	}
	return w.scheduleRetry(ctx, orderID, surge.Level)
}

func (w *Worker) tryOffer(ctx context.Context, orderID, riderID string, distance float64, batch batchMatch) (bool, bool, error) {
	tx, err := w.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, false, fmt.Errorf("begin offer transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Reserve load with the offer so concurrent orders cannot oversubscribe capacity.
	tag, err := tx.Exec(ctx, `UPDATE riders SET load = load + 1
		WHERE id = $1 AND status = 'online' AND load < capacity`, riderID)
	if err != nil {
		return false, false, fmt.Errorf("reserve rider capacity: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, false, nil
	}
	var offerID string
	err = tx.QueryRow(ctx, `INSERT INTO offers (order_id, rider_id, status, expires_at)
		VALUES ($1, $2, 'PENDING', now() + ($3 * interval '1 second')) RETURNING id::text`,
		orderID, riderID, w.settings.OfferTTL.Seconds()).Scan(&offerID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return false, true, nil
		}
		return false, false, fmt.Errorf("insert offer: %w", err)
	}

	var orderStatus string
	var assignedRider *string
	if err := tx.QueryRow(ctx, "SELECT status, rider_id::text FROM orders WHERE id = $1 FOR SHARE", orderID).
		Scan(&orderStatus, &assignedRider); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, true, nil
		}
		return false, false, fmt.Errorf("verify offer order: %w", err)
	}
	if orderStatus != "READY" || assignedRider != nil {
		return false, true, nil
	}
	payload, err := json.Marshal(map[string]any{
		"rider_id": riderID, "offer_id": offerID, "distance_m": distance,
	})
	if err != nil {
		return false, false, fmt.Errorf("marshal offer event: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO order_events (order_id, type, payload)
		VALUES ($1, 'OFFER_CREATED', $2::jsonb)`, orderID, payload); err != nil {
		return false, false, fmt.Errorf("write offer event: %w", err)
	}
	if batch.existingOrderID != "" {
		batchPayload, err := json.Marshal(map[string]any{
			"rider_id": riderID, "existing_order_id": batch.existingOrderID,
			"detour_m": batch.detourMeters, "offer_id": offerID,
		})
		if err != nil {
			return false, false, fmt.Errorf("marshal batch offer event: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO order_events (order_id, type, payload)
			VALUES ($1, 'BATCH_OFFER', $2::jsonb)`, orderID, batchPayload); err != nil {
			return false, false, fmt.Errorf("write batch offer event: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, fmt.Errorf("commit offer: %w", err)
	}
	return true, false, nil
}

func (w *Worker) scheduleRetry(ctx context.Context, orderID string, surgeLevel float64) error {
	tx, err := w.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin dispatch retry: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var attempts int
	err = tx.QueryRow(ctx, `UPDATE orders SET dispatch_attempts = dispatch_attempts + 1,
		next_dispatch_at = now() + CASE
			WHEN dispatch_attempts = 0 THEN interval '2 seconds'
			WHEN dispatch_attempts = 1 THEN interval '4 seconds'
			WHEN dispatch_attempts = 2 THEN interval '8 seconds'
			ELSE interval '15 seconds' END
		WHERE id = $1 AND status = 'READY' AND rider_id IS NULL
		AND (next_dispatch_at IS NULL OR next_dispatch_at <= now())
		AND NOT EXISTS (SELECT 1 FROM offers WHERE order_id = $1 AND status IN ('PENDING', 'ACCEPTED'))
		RETURNING dispatch_attempts`, orderID).Scan(&attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("schedule next dispatch: %w", err)
	}
	payload, _ := json.Marshal(map[string]any{"attempts": attempts, "surge_level": surgeLevel})
	if _, err := tx.Exec(ctx, `INSERT INTO order_events (order_id, type, payload)
		VALUES ($1, 'DISPATCH_RETRY', $2::jsonb)`, orderID, payload); err != nil {
		return fmt.Errorf("write dispatch retry event: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit dispatch retry: %w", err)
	}
	return nil
}

func (w *Worker) ReconcileOnce(ctx context.Context) error {
	surge := w.surgeState(ctx)
	tx, err := w.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin dispatch reconciliation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT o.id::text FROM orders o
		WHERE o.status = 'READY' AND o.rider_id IS NULL
		AND (o.next_dispatch_at IS NULL OR o.next_dispatch_at <= now())
		AND NOT EXISTS (SELECT 1 FROM offers f WHERE f.order_id = o.id AND f.status IN ('PENDING', 'ACCEPTED'))
		ORDER BY CASE WHEN $1 THEN COALESCE(o.ready_at, o.created_at) ELSE o.created_at END
		LIMIT 100 FOR UPDATE OF o SKIP LOCKED`, surge.Level > 1)
	if err != nil {
		return fmt.Errorf("find orders to reconcile: %w", err)
	}
	var orderIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("read reconciled order: %w", err)
		}
		orderIDs = append(orderIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read orders to reconcile: %w", err)
	}
	rows.Close()
	// Reconciliation repairs failed READY enqueues, lost messages, and backoff wakeups.
	// Duplicate jobs are safe because DispatchOrder checks the database before offering.
	for _, orderID := range orderIDs {
		if err := enqueueOrder(ctx, w.redis, orderID); err != nil {
			return fmt.Errorf("enqueue reconciled order: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit dispatch reconciliation: %w", err)
	}
	return nil
}

func (w *Worker) ExpireOnce(ctx context.Context) error {
	tx, err := w.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin offer expiry: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT id::text, order_id::text, rider_id::text
		FROM offers WHERE status = 'PENDING' AND expires_at <= now()
		ORDER BY expires_at LIMIT 100 FOR UPDATE SKIP LOCKED`)
	if err != nil {
		return fmt.Errorf("find expired offers: %w", err)
	}
	type expiredOffer struct{ id, orderID, riderID string }
	var expired []expiredOffer
	for rows.Next() {
		var offer expiredOffer
		if err := rows.Scan(&offer.id, &offer.orderID, &offer.riderID); err != nil {
			rows.Close()
			return fmt.Errorf("read expired offer: %w", err)
		}
		expired = append(expired, offer)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read expired offers: %w", err)
	}
	rows.Close()
	for _, offer := range expired {
		if _, err := tx.Exec(ctx, `UPDATE offers SET status = 'EXPIRED', responded_at = now()
			WHERE id = $1 AND status = 'PENDING'`, offer.id); err != nil {
			return fmt.Errorf("expire offer: %w", err)
		}
		if _, err := tx.Exec(ctx, "UPDATE riders SET load = GREATEST(load - 1, 0) WHERE id = $1", offer.riderID); err != nil {
			return fmt.Errorf("release expired offer capacity: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO order_events (order_id, type, payload)
			VALUES ($1, 'OFFER_EXPIRED', jsonb_build_object('rider_id', $2::text, 'offer_id', $3::text))`,
			offer.orderID, offer.riderID, offer.id); err != nil {
			return fmt.Errorf("write offer expiry event: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit offer expiry: %w", err)
	}
	for _, offer := range expired {
		if err := enqueueOrder(ctx, w.redis, offer.orderID); err != nil {
			return fmt.Errorf("enqueue expired order: %w", err)
		}
	}
	return nil
}

func enqueueOrder(ctx context.Context, client redis.UniversalClient, orderID string) error {
	return client.XAdd(ctx, &redis.XAddArgs{
		Stream: platform.DispatchOrdersStream,
		Values: map[string]any{"order_id": orderID},
	}).Err()
}
