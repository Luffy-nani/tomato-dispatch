package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

var ErrOrderNotFound = errors.New("order not found")

type Order struct {
	ID            string
	Status        string
	PaymentStatus string
	CustomerID    string
	RestaurantID  string
	RiderID       *string
	Pickup        Point
	Drop          Point
	PrepMinutes   int
	AcceptedAt    *time.Time
	ReadyAt       *time.Time
}

type OrderReader interface {
	GetTrackingOrder(context.Context, string) (Order, error)
}

type PositionStore interface {
	Position(context.Context, string) (lat, lng float64, ok bool, err error)
}

type HandlerOption func(*Handler)

func WithHeartbeatInterval(interval time.Duration) HandlerOption {
	return func(handler *Handler) {
		if interval > 0 {
			handler.heartbeatInterval = interval
		}
	}
}

type Handler struct {
	orders            OrderReader
	locations         PositionStore
	issuer            *auth.TokenIssuer
	hub               *Hub
	speedKMH          float64
	heartbeatInterval time.Duration
	etaInterval       time.Duration
}

func NewHandler(reader OrderReader, locations PositionStore, issuer *auth.TokenIssuer, hub *Hub, speedKMH float64, options ...HandlerOption) http.Handler {
	handler := &Handler{
		orders: reader, locations: locations, issuer: issuer, hub: hub,
		speedKMH: speedKMH, heartbeatInterval: 15 * time.Second, etaInterval: 10 * time.Second,
	}
	for _, option := range options {
		option(handler)
	}
	router := chi.NewRouter()
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.NotFound())
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.MethodNotAllowed())
	})
	router.With(queryToken, handler.issuer.Authenticate).
		Get("/orders/{id}/track", handler.track)
	return router
}

func queryToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" && r.URL.Query().Get("token") != "" {
			r.Header.Set("Authorization", "Bearer "+r.URL.Query().Get("token"))
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) track(w http.ResponseWriter, r *http.Request) {
	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("disable tracking write deadline: %w", err)))
		return
	}
	if h.hub == nil || h.orders == nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	viewer, err := h.hub.SubscribeOrder(r.Context(), orderID.String())
	if errors.Is(err, errHubCapacity) {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	if err != nil {
		slog.Error("tracking subscription failed", "order_id", orderID.String(), "error", err)
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	defer viewer.Close()

	order, err := h.orders.GetTrackingOrder(r.Context(), orderID.String())
	if errors.Is(err, ErrOrderNotFound) {
		platform.WriteError(w, platform.NotFound())
		return
	}
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("load tracked order: %w", err)))
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if !isParticipant(order, principal) {
		platform.WriteError(w, platform.Forbidden())
		return
	}
	position := h.riderPosition(r.Context(), order)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	lastETA := ETA{}
	if !h.writeSnapshot(w, controller, order, position, &lastETA) {
		return
	}
	if isTerminal(order.Status) {
		return
	}

	heartbeat := time.NewTicker(h.heartbeatInterval)
	defer heartbeat.Stop()
	etaTicker := time.NewTicker(h.etaInterval)
	defer etaTicker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		case <-etaTicker.C:
			eta := h.calculate(order, position, time.Now())
			if etaChanged(lastETA, eta) {
				if !writeSSE(w, controller, "eta", etaEvent(order.ID, eta)) {
					return
				}
				lastETA = eta
			}
		case message, ok := <-viewer.Messages():
			if !ok {
				return
			}
			if message.Reconnected {
				order, err = h.orders.GetTrackingOrder(r.Context(), order.ID)
				if err != nil {
					return
				}
				position = h.riderPosition(r.Context(), order)
				if !h.writeSnapshot(w, controller, order, position, &lastETA) {
					return
				}
				if isTerminal(order.Status) {
					return
				}
				continue
			}
			var incoming struct {
				Type    string  `json:"type"`
				RiderID string  `json:"rider_id"`
				Lat     float64 `json:"lat"`
				Lng     float64 `json:"lng"`
				TS      int64   `json:"ts"`
			}
			if json.Unmarshal(message.Data, &incoming) != nil {
				continue
			}
			switch incoming.Type {
			case "rider_location":
				if order.RiderID == nil || *order.RiderID != incoming.RiderID {
					continue
				}
				position = &Point{Lat: incoming.Lat, Lng: incoming.Lng}
				at := time.Unix(incoming.TS, 0).UTC()
				if !writeSSE(w, controller, "rider_location", locationEvent(order.ID, incoming.RiderID, *position, at)) {
					return
				}
				eta := h.calculate(order, position, time.Now())
				if etaChanged(lastETA, eta) {
					if !writeSSE(w, controller, "eta", etaEvent(order.ID, eta)) {
						return
					}
					lastETA = eta
				}
			case "status":
				updated, err := h.orders.GetTrackingOrder(r.Context(), order.ID)
				if err != nil {
					return
				}
				order = updated
				position = h.riderPosition(r.Context(), order)
				eta := h.calculate(order, position, time.Now())
				if isTerminal(order.Status) && etaChanged(lastETA, eta) {
					if !writeSSE(w, controller, "eta", etaEvent(order.ID, eta)) {
						return
					}
					lastETA = eta
				}
				if !writeSSE(w, controller, "status", statusEvent(order, time.Now().UTC())) {
					return
				}
				if !isTerminal(order.Status) && etaChanged(lastETA, eta) {
					if !writeSSE(w, controller, "eta", etaEvent(order.ID, eta)) {
						return
					}
					lastETA = eta
				}
				if isTerminal(order.Status) {
					return
				}
			}
		}
	}
}

func (h *Handler) writeSnapshot(w http.ResponseWriter, controller *http.ResponseController, order Order, position *Point, lastETA *ETA) bool {
	if !writeSSE(w, controller, "status", statusEvent(order, time.Now().UTC())) {
		return false
	}
	if position != nil && order.RiderID != nil {
		if !writeSSE(w, controller, "rider_location", locationEvent(order.ID, *order.RiderID, *position, time.Now().UTC())) {
			return false
		}
	}
	eta := h.calculate(order, position, time.Now())
	if !writeSSE(w, controller, "eta", etaEvent(order.ID, eta)) {
		return false
	}
	*lastETA = eta
	return true
}

func (h *Handler) riderPosition(ctx context.Context, order Order) *Point {
	if h.locations == nil || order.RiderID == nil {
		return nil
	}
	lat, lng, ok, err := h.locations.Position(ctx, *order.RiderID)
	if err != nil || !ok {
		return nil
	}
	return &Point{Lat: lat, Lng: lng}
}

func (h *Handler) calculate(order Order, position *Point, now time.Time) ETA {
	return CalculateETA(ETAInput{
		Status: order.Status, Pickup: order.Pickup, Drop: order.Drop,
		PrepMinutes: order.PrepMinutes, AcceptedAt: order.AcceptedAt, ReadyAt: order.ReadyAt,
		Rider: position, HasRider: order.RiderID != nil, Now: now, SpeedKMH: h.speedKMH,
	})
}

func writeSSE(w http.ResponseWriter, controller *http.ResponseController, event string, data any) bool {
	body, err := json.Marshal(data)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, body); err != nil {
		return false
	}
	return controller.Flush() == nil
}

func etaChanged(previous, next ETA) bool {
	if !next.Known {
		return previous.Known || previous.Phase != next.Phase
	}
	if !previous.Known {
		return true
	}
	difference := previous.Seconds - next.Seconds
	if difference < 0 {
		difference = -difference
	}
	return difference >= 5 || previous.Phase != next.Phase
}

func etaEvent(orderID string, eta ETA) any {
	var etaAt *time.Time
	if eta.Known {
		at := eta.At.UTC()
		etaAt = &at
	}
	return struct {
		OrderID    string     `json:"order_id"`
		EtaSeconds *int64     `json:"eta_seconds"`
		EtaAt      *time.Time `json:"eta_at"`
		Phase      string     `json:"phase"`
	}{
		OrderID: orderID, EtaSeconds: func() *int64 {
			if eta.Known {
				return &eta.Seconds
			}
			return nil
		}(), EtaAt: etaAt, Phase: eta.Phase,
	}
}

func statusEvent(order Order, at time.Time) any {
	return struct {
		OrderID       string    `json:"order_id"`
		Status        string    `json:"status"`
		PaymentStatus string    `json:"payment_status"`
		RiderID       *string   `json:"rider_id"`
		At            time.Time `json:"at"`
	}{
		OrderID: order.ID, Status: order.Status, PaymentStatus: order.PaymentStatus,
		RiderID: order.RiderID, At: at.UTC(),
	}
}

func locationEvent(orderID, riderID string, position Point, at time.Time) any {
	return struct {
		OrderID string    `json:"order_id"`
		RiderID string    `json:"rider_id"`
		Lat     float64   `json:"lat"`
		Lng     float64   `json:"lng"`
		At      time.Time `json:"at"`
	}{
		OrderID: orderID, RiderID: riderID, Lat: position.Lat, Lng: position.Lng, At: at.UTC(),
	}
}

func isParticipant(order Order, principal auth.Principal) bool {
	switch principal.Role {
	case "admin":
		return true
	case "customer":
		return principal.UserID == order.CustomerID
	case "restaurant":
		return principal.ProfileID == order.RestaurantID
	case "rider":
		return order.RiderID != nil && principal.ProfileID == *order.RiderID
	default:
		return false
	}
}

func isTerminal(status string) bool {
	return status == "DELIVERED" || status == "CANCELLED"
}
