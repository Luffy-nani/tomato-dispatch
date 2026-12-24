package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Service struct {
	db *pgxpool.Pool
}

func NewService(db *pgxpool.Pool) *Service {
	return &Service{db: db}
}

func (s *Service) GetTrackingOrder(ctx context.Context, orderID string) (tracking.Order, error) {
	order, err := loadOrder(ctx, s.db, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return tracking.Order{}, tracking.ErrOrderNotFound
	}
	if err != nil {
		return tracking.Order{}, err
	}
	return tracking.Order{
		ID: order.ID, Status: order.Status, PaymentStatus: order.PaymentStatus,
		CustomerID: order.CustomerID, RestaurantID: order.RestaurantID, RiderID: order.RiderID,
		Pickup:      tracking.Point{Lat: order.Pickup.Lat, Lng: order.Pickup.Lng},
		Drop:        tracking.Point{Lat: order.Drop.Lat, Lng: order.Drop.Lng},
		PrepMinutes: order.PrepMinutes, AcceptedAt: order.AcceptedAt, ReadyAt: order.ReadyAt,
	}, nil
}

type dbQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func (s *Service) CreateOrder(ctx context.Context, tx pgx.Tx, customerID, restaurantID string, request createRequest) (Order, error) {
	var pickup Location
	err := tx.QueryRow(ctx, "SELECT lat, lng FROM restaurants WHERE id = $1", restaurantID).
		Scan(&pickup.Lat, &pickup.Lng)
	if err != nil {
		if err == pgx.ErrNoRows {
			return Order{}, apiError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "restaurant does not exist", map[string]any{
				"fields": map[string]string{"restaurant_id": "does not identify a restaurant"},
			})
		}
		return Order{}, fmt.Errorf("load restaurant: %w", err)
	}

	drop := request.Drop
	if drop == nil {
		// TODO: Replace this approximate fallback with the customer's saved delivery location.
		lat := math.Min(90, pickup.Lat+1.0/111.32)
		drop = &Location{Lat: lat, Lng: pickup.Lng}
	}
	fee := computeDeliveryFee(*drop, pickup)
	subtotal, err := itemSubtotal(request.Items)
	if err != nil {
		return Order{}, err
	}
	if subtotal > math.MaxInt64-fee {
		return Order{}, apiError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "order total is too large", nil)
	}
	total := subtotal + fee

	var orderID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO orders
			(customer_id, restaurant_id, status, payment_status, total_paise, delivery_fee_paise,
			 prep_minutes, pickup_lat, pickup_lng, drop_lat, drop_lng)
		VALUES ($1, $2, 'PLACED', 'PENDING', $3, $4, $5, $6, $7, $8, $9)
		RETURNING id`,
		customerID, restaurantID, total, fee, request.PrepMinutes,
		pickup.Lat, pickup.Lng, drop.Lat, drop.Lng,
	).Scan(&orderID); err != nil {
		return Order{}, fmt.Errorf("insert order: %w", err)
	}

	for position, item := range request.Items {
		if _, err := tx.Exec(ctx, "INSERT INTO order_items (order_id, name, qty, price_paise, position) VALUES ($1, $2, $3, $4, $5)",
			orderID, item.Name, item.Qty, item.Price, position); err != nil {
			return Order{}, fmt.Errorf("insert order item: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, "INSERT INTO order_events (order_id, type, payload) VALUES ($1, 'ORDER_PLACED', '{}'::jsonb)", orderID); err != nil {
		return Order{}, fmt.Errorf("insert order event: %w", err)
	}
	return loadOrder(ctx, tx, orderID)
}

func itemSubtotal(items []OrderItem) (int64, error) {
	var total int64
	for _, item := range items {
		if int64(item.Qty) != 0 && item.Price > math.MaxInt64/int64(item.Qty) {
			return 0, apiError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "order total is too large", nil)
		}
		amount := int64(item.Qty) * item.Price
		if total > math.MaxInt64-amount {
			return 0, apiError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "order total is too large", nil)
		}
		total += amount
	}
	return total, nil
}

func computeDeliveryFee(_ Location, _ Location) int64 {
	return 0
}

// ApplyTransition lets transactional callers such as the payment webhook share the guarded transition and event write.
func (s *Service) ApplyTransition(ctx context.Context, tx pgx.Tx, orderID, from, to string, actor Actor, reason *string) error {
	if !CanTransition(from, to) {
		return illegalTransition(from, to)
	}
	timestampColumn, ok := map[string]string{
		"ACCEPTED":  "accepted_at",
		"READY":     "ready_at",
		"PICKED_UP": "picked_up_at",
		"DELIVERED": "delivered_at",
		"CANCELLED": "cancelled_at",
	}[to]
	if !ok {
		return illegalTransition(from, to)
	}
	// The guarded UPDATE is the concurrency arbiter; a prior read may be stale by the time this runs.
	var changedID string
	err := tx.QueryRow(ctx, fmt.Sprintf(`
		UPDATE orders SET status = $2, %s = now(), cancel_reason = CASE WHEN $2 = 'CANCELLED' THEN $4 ELSE cancel_reason END,
			updated_at = now()
		WHERE id = $1 AND status = $3 RETURNING id::text`, timestampColumn), orderID, to, from, reason).Scan(&changedID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return pgx.ErrNoRows
		}
		return fmt.Errorf("update order status: %w", err)
	}

	payload, err := json.Marshal(map[string]any{
		"from": from, "to": to, "actor_role": actor.Role, "actor_id": actor.ID(), "reason": reason,
	})
	if err != nil {
		return fmt.Errorf("marshal status event: %w", err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO order_events (order_id, type, payload) VALUES ($1, 'STATUS_CHANGED', $2::jsonb)", orderID, payload); err != nil {
		return fmt.Errorf("insert status event: %w", err)
	}

	switch to {
	case "DELIVERED":
		var riderID *string
		if err := tx.QueryRow(ctx, "SELECT rider_id FROM orders WHERE id = $1", orderID).Scan(&riderID); err != nil {
			return fmt.Errorf("load delivered order rider: %w", err)
		}
		if riderID != nil {
			// Guard the decrement so a stale or duplicate assignment cannot make load negative.
			if _, err := tx.Exec(ctx, "UPDATE riders SET load = load - 1 WHERE id = $1 AND load > 0", *riderID); err != nil {
				return fmt.Errorf("decrement delivered rider load: %w", err)
			}
		}
	case "CANCELLED":
		rows, err := tx.Query(ctx, `
			UPDATE offers SET status = 'CANCELLED', responded_at = now()
			WHERE order_id = $1 AND status IN ('PENDING', 'ACCEPTED')
			RETURNING rider_id`, orderID)
		if err != nil {
			return fmt.Errorf("cancel live offers: %w", err)
		}
		var riderIDs []string
		for rows.Next() {
			var riderID string
			if err := rows.Scan(&riderID); err != nil {
				rows.Close()
				return fmt.Errorf("read cancelled offer rider: %w", err)
			}
			riderIDs = append(riderIDs, riderID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("read cancelled offers: %w", err)
		}
		rows.Close()
		for _, riderID := range riderIDs {
			// This guarded update preserves the rider load invariant during concurrent cleanup.
			if _, err := tx.Exec(ctx, "UPDATE riders SET load = load - 1 WHERE id = $1 AND load > 0", riderID); err != nil {
				return fmt.Errorf("decrement cancelled offer rider load: %w", err)
			}
		}
	}
	return nil
}

func loadOrder(ctx context.Context, queryer dbQueryer, orderID string) (Order, error) {
	var order Order
	var riderID, cancelReason pgtype.Text
	var acceptedAt, readyAt, pickedUpAt, deliveredAt, cancelledAt pgtype.Timestamptz
	err := queryer.QueryRow(ctx, `
		SELECT id::text, status, payment_status, total_paise, delivery_fee_paise,
		       customer_id::text, restaurant_id::text, rider_id::text,
		       pickup_lat, pickup_lng, drop_lat, drop_lng, prep_minutes, cancel_reason,
		       created_at, accepted_at, ready_at, picked_up_at, delivered_at, cancelled_at
		FROM orders WHERE id = $1`, orderID).Scan(
		&order.ID, &order.Status, &order.PaymentStatus, &order.Total, &order.DeliveryFee,
		&order.CustomerID, &order.RestaurantID, &riderID,
		&order.Pickup.Lat, &order.Pickup.Lng, &order.Drop.Lat, &order.Drop.Lng,
		&order.PrepMinutes, &cancelReason, &order.CreatedAt, &acceptedAt, &readyAt,
		&pickedUpAt, &deliveredAt, &cancelledAt,
	)
	if err != nil {
		return Order{}, err
	}
	order.RiderID = nullableText(riderID)
	order.CancelReason = nullableText(cancelReason)
	order.CreatedAt = order.CreatedAt.UTC()
	order.AcceptedAt = nullableTime(acceptedAt)
	order.ReadyAt = nullableTime(readyAt)
	order.PickedUpAt = nullableTime(pickedUpAt)
	order.DeliveredAt = nullableTime(deliveredAt)
	order.CancelledAt = nullableTime(cancelledAt)
	order.Items = make([]OrderItem, 0)
	rows, err := queryer.Query(ctx, "SELECT name, qty, price_paise FROM order_items WHERE order_id = $1 ORDER BY position", orderID)
	if err != nil {
		return Order{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var item OrderItem
		if err := rows.Scan(&item.Name, &item.Qty, &item.Price); err != nil {
			return Order{}, err
		}
		order.Items = append(order.Items, item)
	}
	if err := rows.Err(); err != nil {
		return Order{}, err
	}
	return order, nil
}

func nullableText(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func nullableTime(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	utc := value.Time.UTC()
	return &utc
}

func (a Actor) ID() string {
	if a.ProfileID != "" {
		return a.ProfileID
	}
	return a.UserID
}

func logEnqueueFailure(orderID string, err error) {
	slog.Error("failed to enqueue READY order for dispatch", "order_id", orderID, "error", err)
}

func logActiveOrderRemovalFailure(orderID string, err error) {
	slog.Error("failed to remove terminal order from rider active set", "order_id", orderID, "error", err)
}

func apiError(status int, code, message string, details map[string]any) *platform.APIError {
	if details == nil {
		details = map[string]any{}
	}
	return &platform.APIError{Status: status, Code: code, Message: message, Details: details}
}

func illegalTransition(from, to string) *platform.APIError {
	return apiError(http.StatusConflict, "ILLEGAL_TRANSITION", "order status transition is not allowed",
		map[string]any{"from": from, "to": to})
}
