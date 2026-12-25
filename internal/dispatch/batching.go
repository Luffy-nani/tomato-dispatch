package dispatch

import (
	"context"
	"math"
	"sort"

	"github.com/Luffy-nani/tomato-dispatch/internal/riders"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/redis/go-redis/v9"
)

type orderDetails struct {
	pickupLat float64
	pickupLng float64
	dropLat   float64
	dropLng   float64
}

type activeOrder struct {
	id        string
	status    string
	pickupLat float64
	pickupLng float64
	dropLat   float64
	dropLng   float64
}

type batchMatch struct {
	existingOrderID string
	detourMeters    float64
}

type riderOrders struct {
	load   int
	orders []activeOrder
}

func (w *Worker) rankBatchCandidates(ctx context.Context, order orderDetails, candidates []riders.Candidate) ([]riders.Candidate, map[string]batchMatch, error) {
	if len(candidates) == 0 {
		return candidates, nil, nil
	}
	ids := make([]string, 0, len(candidates))
	commands := make(map[string]*redis.StringSliceCmd, len(candidates))
	pipe := w.redis.Pipeline()
	for _, candidate := range candidates {
		ids = append(ids, candidate.RiderID)
		commands[candidate.RiderID] = pipe.SMembers(ctx, riders.RiderOrdersKey(candidate.RiderID))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, nil, err
	}

	rows, err := w.db.Query(ctx, `SELECT r.id::text, r.load, o.id::text, o.status,
		o.pickup_lat, o.pickup_lng, o.drop_lat, o.drop_lng
		FROM riders r
		LEFT JOIN orders o ON o.rider_id = r.id AND o.status IN ('ACCEPTED', 'READY', 'PICKED_UP')
		WHERE r.id = ANY($1::uuid[])
		ORDER BY r.id, o.created_at`, ids)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	states := make(map[string]*riderOrders, len(candidates))
	for rows.Next() {
		var riderID string
		var state riderOrders
		var orderID, status pgtype.Text
		var pickupLat, pickupLng, dropLat, dropLng pgtype.Float8
		if err := rows.Scan(&riderID, &state.load, &orderID, &status, &pickupLat, &pickupLng, &dropLat, &dropLng); err != nil {
			return nil, nil, err
		}
		current := states[riderID]
		if current == nil {
			current = &state
			states[riderID] = current
		}
		if orderID.Valid {
			current.orders = append(current.orders, activeOrder{
				id: orderID.String, status: status.String,
				pickupLat: pickupLat.Float64, pickupLng: pickupLng.Float64,
				dropLat: dropLat.Float64, dropLng: dropLng.Float64,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	matches := make(map[string]batchMatch)
	for _, candidate := range candidates {
		state := states[candidate.RiderID]
		if state == nil || state.load == 0 {
			continue
		}
		// Redis membership is preferred, while the database rows above validate it and supply a fallback.
		redisOrderIDs, err := commands[candidate.RiderID].Result()
		if err != nil {
			return nil, nil, err
		}
		ordered := prioritizeRedisOrders(state.orders, redisOrderIDs)
		lat, lng, hasPosition, err := w.locations.Position(ctx, candidate.RiderID)
		if err != nil {
			return nil, nil, err
		}
		for _, existing := range ordered {
			fit, detour := w.batchFit(order, existing, candidate.DistanceMeters, lat, lng, hasPosition)
			if fit && (matches[candidate.RiderID].existingOrderID == "" || detour < matches[candidate.RiderID].detourMeters) {
				matches[candidate.RiderID] = batchMatch{existingOrderID: existing.id, detourMeters: detour}
			}
		}
	}

	ranked := append([]riders.Candidate(nil), candidates...)
	sort.SliceStable(ranked, func(i, j int) bool {
		left, leftBatched := matches[ranked[i].RiderID]
		right, rightBatched := matches[ranked[j].RiderID]
		if leftBatched != rightBatched {
			return leftBatched
		}
		if leftBatched && left.detourMeters != right.detourMeters {
			return left.detourMeters < right.detourMeters
		}
		return ranked[i].DistanceMeters < ranked[j].DistanceMeters
	})
	return ranked, matches, nil
}

func prioritizeRedisOrders(databaseOrders []activeOrder, redisIDs []string) []activeOrder {
	byID := make(map[string]activeOrder, len(databaseOrders))
	for _, order := range databaseOrders {
		byID[order.id] = order
	}
	ordered := make([]activeOrder, 0, len(databaseOrders))
	seen := make(map[string]bool, len(databaseOrders))
	for _, id := range redisIDs {
		if order, ok := byID[id]; ok && !seen[id] {
			ordered = append(ordered, order)
			seen[id] = true
		}
	}
	for _, order := range databaseOrders {
		if !seen[order.id] {
			ordered = append(ordered, order)
		}
	}
	return ordered
}

func (w *Worker) batchFit(order orderDetails, existing activeOrder, candidateDistanceMeters, riderLat, riderLng float64, hasPosition bool) (bool, float64) {
	if distanceKM(existing.dropLat, existing.dropLng, order.dropLat, order.dropLng) > w.settings.BatchMaxDropKM {
		return false, 0
	}
	if existing.status == "PICKED_UP" {
		if !hasPosition || distanceKM(riderLat, riderLng, order.pickupLat, order.pickupLng) > w.settings.BatchMaxPickupKM {
			return false, 0
		}
	} else if (existing.status != "ACCEPTED" && existing.status != "READY") ||
		distanceKM(existing.pickupLat, existing.pickupLng, order.pickupLat, order.pickupLng) > w.settings.BatchMaxPickupKM {
		return false, 0
	}
	pickupMeters := candidateDistanceMeters
	if hasPosition {
		pickupMeters = distanceKM(riderLat, riderLng, order.pickupLat, order.pickupLng) * 1000
	}
	// This is intentionally a simple route-cost approximation: rider-to-new-pickup plus new-pickup-to-new-drop.
	detourMeters := pickupMeters + distanceKM(order.pickupLat, order.pickupLng, order.dropLat, order.dropLng)*1000
	return true, detourMeters
}

func distanceKM(lat1, lng1, lat2, lng2 float64) float64 {
	const earthRadiusKM = 6371.0088
	lat1, lat2 = radians(lat1), radians(lat2)
	deltaLat, deltaLng := lat2-lat1, radians(lng2-lng1)
	a := math.Sin(deltaLat/2)*math.Sin(deltaLat/2) +
		math.Cos(lat1)*math.Cos(lat2)*math.Sin(deltaLng/2)*math.Sin(deltaLng/2)
	return earthRadiusKM * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

func radians(degrees float64) float64 {
	return degrees * math.Pi / 180
}
