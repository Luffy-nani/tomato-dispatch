package support

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
	"github.com/jackc/pgx/v5"
)

type OrderFacts struct {
	OrderID          string         `json:"order_id"`
	CustomerID       string         `json:"-"`
	Status           string         `json:"status"`
	PaymentStatus    string         `json:"payment_status"`
	Restaurant       string         `json:"restaurant"`
	RiderAssigned    bool           `json:"rider_assigned"`
	TotalPaise       int64          `json:"total_paise"`
	CreatedAt        time.Time      `json:"created_at"`
	PrepMinutes      int            `json:"prep_minutes"`
	Pickup           tracking.Point `json:"pickup"`
	Drop             tracking.Point `json:"drop"`
	AcceptedAt       *time.Time     `json:"accepted_at,omitempty"`
	ReadyAt          *time.Time     `json:"ready_at,omitempty"`
	DispatchAttempts int            `json:"dispatch_attempts"`
	OfferCount       int            `json:"offer_count"`
	RiderID          *string        `json:"-"`
}

type TimelineEvent struct {
	Type string    `json:"type"`
	At   time.Time `json:"at"`
}

type ETAFacts struct {
	ETASeconds         int64  `json:"eta_seconds"`
	Phase              string `json:"phase"`
	RiderPositionKnown bool   `json:"rider_position_known"`
	Known              bool   `json:"known"`
}

type orderQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func getOrder(ctx context.Context, db orderQuerier, orderID string) (OrderFacts, error) {
	var order OrderFacts
	err := db.QueryRow(ctx, `
		SELECT o.id::text, o.customer_id::text, o.status, o.payment_status, r.name, o.rider_id::text,
			o.total_paise, o.created_at, o.prep_minutes, o.pickup_lat, o.pickup_lng,
			o.drop_lat, o.drop_lng, o.accepted_at, o.ready_at, o.dispatch_attempts,
			(SELECT count(*)::int FROM offers f WHERE f.order_id = o.id)
		FROM orders o JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.id = $1`, orderID).Scan(
		&order.OrderID, &order.CustomerID, &order.Status, &order.PaymentStatus, &order.Restaurant, &order.RiderID,
		&order.TotalPaise, &order.CreatedAt, &order.PrepMinutes, &order.Pickup.Lat, &order.Pickup.Lng,
		&order.Drop.Lat, &order.Drop.Lng, &order.AcceptedAt, &order.ReadyAt, &order.DispatchAttempts,
		&order.OfferCount)
	if err != nil {
		return OrderFacts{}, err
	}
	order.RiderAssigned = order.RiderID != nil
	return order, nil
}

func mostRecentOrder(ctx context.Context, db orderQuerier, customerID string) (string, error) {
	var orderID string
	err := db.QueryRow(ctx, `
		SELECT id::text FROM orders WHERE customer_id = $1
		ORDER BY CASE WHEN status IN ('DELIVERED', 'CANCELLED') THEN 1 ELSE 0 END, created_at DESC
		LIMIT 1`, customerID).Scan(&orderID)
	return orderID, err
}

func getOrderTimeline(ctx context.Context, db orderQuerier, orderID string) ([]TimelineEvent, error) {
	rows, err := db.Query(ctx, `
		SELECT type, payload, created_at FROM order_events
		WHERE order_id = $1 ORDER BY created_at, id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	timeline := make([]TimelineEvent, 0)
	for rows.Next() {
		var eventType string
		var payload []byte
		var at time.Time
		if err := rows.Scan(&eventType, &payload, &at); err != nil {
			return nil, err
		}
		var event TimelineEvent
		switch eventType {
		case "ORDER_PLACED":
			event.Type = "placed"
		case "ORDER_PAID":
			event.Type = "paid"
		case "STATUS_CHANGED":
			var data struct {
				To string `json:"to"`
			}
			if json.Unmarshal(payload, &data) != nil {
				continue
			}
			event.Type = map[string]string{
				"ACCEPTED": "accepted", "READY": "ready", "PICKED_UP": "picked_up",
				"DELIVERED": "delivered", "CANCELLED": "cancelled",
			}[data.To]
		case "OFFER_CREATED":
			event.Type = "offer_created"
		case "OFFER_ACCEPTED":
			event.Type = "offer_accepted"
		}
		if event.Type == "" {
			continue
		}
		event.At = at.UTC()
		timeline = append(timeline, event)
	}
	return timeline, rows.Err()
}

func getRiderETA(ctx context.Context, order OrderFacts, locations tracking.PositionStore, speedKMH float64, now time.Time) ETAFacts {
	var riderPosition *tracking.Point
	if locations != nil && order.RiderID != nil {
		lat, lng, ok, err := locations.Position(ctx, *order.RiderID)
		if err == nil && ok {
			riderPosition = &tracking.Point{Lat: lat, Lng: lng}
		}
	}
	eta := tracking.CalculateETA(tracking.ETAInput{
		Status: order.Status, Pickup: order.Pickup, Drop: order.Drop, PrepMinutes: order.PrepMinutes,
		AcceptedAt: order.AcceptedAt, ReadyAt: order.ReadyAt, Rider: riderPosition,
		HasRider: order.RiderAssigned, Now: now, SpeedKMH: speedKMH,
	})
	return ETAFacts{ETASeconds: eta.Seconds, Phase: eta.Phase, Known: eta.Known, RiderPositionKnown: riderPosition != nil}
}

func loadTimelineBatch(ctx context.Context, db orderQuerier, since time.Time) (map[string][]TimelineEvent, error) {
	rows, err := db.Query(ctx, `
		SELECT e.order_id::text, e.type, e.payload, e.created_at
		FROM order_events e
		WHERE e.order_id IN (SELECT id FROM orders WHERE created_at >= $1)
		ORDER BY e.order_id, e.created_at, e.id`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	timelines := make(map[string][]TimelineEvent)
	for rows.Next() {
		var orderID, eventType string
		var payload []byte
		var at time.Time
		if err := rows.Scan(&orderID, &eventType, &payload, &at); err != nil {
			return nil, err
		}
		normalized := normalizeEvent(eventType, payload)
		if normalized != "" {
			timelines[orderID] = append(timelines[orderID], TimelineEvent{Type: normalized, At: at.UTC()})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read order timelines: %w", err)
	}
	return timelines, nil
}

func normalizeEvent(eventType string, payload []byte) string {
	if eventType == "ORDER_PLACED" {
		return "placed"
	}
	if eventType == "ORDER_PAID" {
		return "paid"
	}
	if eventType == "OFFER_CREATED" {
		return "offer_created"
	}
	if eventType == "OFFER_ACCEPTED" {
		return "offer_accepted"
	}
	if eventType != "STATUS_CHANGED" {
		return ""
	}
	var data struct {
		To string `json:"to"`
	}
	if json.Unmarshal(payload, &data) != nil {
		return ""
	}
	return map[string]string{
		"ACCEPTED": "accepted", "READY": "ready", "PICKED_UP": "picked_up",
		"DELIVERED": "delivered", "CANCELLED": "cancelled",
	}[data.To]
}
