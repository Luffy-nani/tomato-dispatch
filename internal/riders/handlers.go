package riders

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/redis/go-redis/v9"
)

const maxLocationBody = 4 << 10

type Database interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type Handler struct {
	db              Database
	store           *LocationStore
	rateLimiter     *platform.RateLimiter
	publisher       Publisher
	orderChangeSink interface{ OrderChanged(context.Context, string) }
}

type HandlerOption func(*Handler)

func WithRateLimiter(limiter *platform.RateLimiter) HandlerOption {
	return func(handler *Handler) { handler.rateLimiter = limiter }
}

func WithOrderChangeSink(sink interface{ OrderChanged(context.Context, string) }) HandlerOption {
	return func(handler *Handler) { handler.orderChangeSink = sink }
}

type transactionBeginner interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

type OfferSummary struct {
	OfferID string `json:"offer_id"`
	OrderID string `json:"order_id"`
	Batched bool   `json:"batched,omitempty"`
}

type locationRequest struct {
	Lat *float64 `json:"lat" validate:"required,gte=-90,lte=90"`
	Lng *float64 `json:"lng" validate:"required,gte=-180,lte=180"`
}

type Location struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

type RiderResponse struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	Online     bool       `json:"online"`
	Load       int        `json:"load"`
	Capacity   int        `json:"capacity"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	Location   *Location  `json:"location"`
}

func (request *locationRequest) UnmarshalJSON(body []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	request.Lat = coordinate(fields, "lat", "latitude")
	request.Lng = coordinate(fields, "lng", "longitude", "lon")
	return nil
}

func coordinate(fields map[string]json.RawMessage, names ...string) *float64 {
	var raw json.RawMessage
	for _, name := range names {
		if value, ok := fields[name]; ok {
			raw = value
			break
		}
	}
	if len(raw) == 0 {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var number json.Number
	if err := decoder.Decode(&number); err != nil {
		return nil
	}
	value, err := strconv.ParseFloat(number.String(), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}

func NewHandler(db Database, issuer *auth.TokenIssuer, store *LocationStore, publisher Publisher, options ...HandlerOption) http.Handler {
	if publisher == nil && store != nil {
		publisher = NewRedisPublisher(store.client)
	}
	handler := &Handler{db: db, store: store, publisher: publisher}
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
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitLocation), auth.RequireRole("rider")).
		Post("/riders/{id}/location", handler.location)
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("rider")).
		Get("/riders/{id}/offers", handler.offers)
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("rider")).
		Post("/riders/{id}/offers/{offerId}/accept", handler.acceptOffer)
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("rider")).
		Post("/riders/{id}/offers/{offerId}/reject", handler.rejectOffer)
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("rider", "admin")).
		Get("/riders/{id}", handler.get)
	return router
}

func (h *Handler) offers(w http.ResponseWriter, r *http.Request) {
	riderID, ok := h.authorizedRider(w, r)
	if !ok {
		return
	}
	queryer, ok := h.db.(interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	})
	if !ok {
		platform.WriteError(w, platform.Internal(errors.New("database queries are unavailable")))
		return
	}
	rows, err := queryer.Query(r.Context(), `SELECT f.id::text, f.order_id::text,
		EXISTS (SELECT 1 FROM order_events e WHERE e.order_id = f.order_id
			AND e.type = 'BATCH_OFFER' AND e.payload->>'offer_id' = f.id::text)
		FROM offers f WHERE f.rider_id = $1 AND f.status = 'PENDING' AND f.expires_at > now()
		ORDER BY f.created_at`, riderID)
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	defer rows.Close()
	offers := make([]OfferSummary, 0)
	for rows.Next() {
		var offer OfferSummary
		if err := rows.Scan(&offer.OfferID, &offer.OrderID, &offer.Batched); err != nil {
			platform.WriteError(w, platform.Internal(err))
			return
		}
		offers = append(offers, offer)
	}
	if err := rows.Err(); err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	platform.WriteJSON(w, http.StatusOK, map[string]any{"offers": offers})
}

func (h *Handler) acceptOffer(w http.ResponseWriter, r *http.Request) {
	riderID, ok := h.authorizedRider(w, r)
	if !ok {
		return
	}
	offerID, err := parseRiderID(chi.URLParam(r, "offerId"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return
	}
	beginner, ok := h.db.(transactionBeginner)
	if !ok {
		platform.WriteError(w, platform.Internal(errors.New("database transactions are unavailable")))
		return
	}
	tx, err := beginner.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	var orderID string
	// SQL's clock is authoritative so an accept racing the sweeper cannot trust a stale app clock.
	err = tx.QueryRow(r.Context(), `UPDATE offers SET status = 'ACCEPTED', responded_at = now()
		WHERE id = $1 AND rider_id = $2 AND status = 'PENDING' AND expires_at > now()
		RETURNING order_id::text`, offerID, riderID).Scan(&orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		var state string
		err = tx.QueryRow(r.Context(), `SELECT order_id::text, status FROM offers
			WHERE id = $1 AND rider_id = $2`, offerID, riderID).Scan(&orderID, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			platform.WriteError(w, platform.NotFound())
			return
		}
		if err != nil {
			platform.WriteError(w, platform.Internal(err))
			return
		}
		_ = tx.Rollback(r.Context())
		if state == "ACCEPTED" {
			if err := h.addActiveOrder(r.Context(), riderID, orderID); err != nil {
				platform.WriteError(w, platform.ServiceUnavailable())
				return
			}
			writeAccepted(w, orderID, offerID)
			return
		}
		platform.WriteError(w, &platform.APIError{
			Status: http.StatusConflict, Code: "OFFER_EXPIRED", Message: "offer is no longer available",
			Details: map[string]any{},
		})
		return
	}
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	var assignedID string
	err = tx.QueryRow(r.Context(), `UPDATE orders SET rider_id = $2, updated_at = now()
		WHERE id = $1 AND rider_id IS NULL AND status = 'READY'
		RETURNING id::text`, orderID, riderID).Scan(&assignedID)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(r.Context())
		if cleanupErr := h.cancelUnassignableOffer(r.Context(), offerID, orderID, riderID); cleanupErr != nil {
			platform.WriteError(w, platform.Internal(cleanupErr))
			return
		}
		platform.WriteError(w, platform.Conflict("order is no longer available"))
		return
	}
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	payload, _ := json.Marshal(map[string]string{"rider_id": riderID, "offer_id": offerID})
	if _, err := tx.Exec(r.Context(), `INSERT INTO order_events (order_id, type, payload)
		VALUES ($1, 'OFFER_ACCEPTED', $2::jsonb)`, orderID, payload); err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	if h.orderChangeSink != nil {
		h.orderChangeSink.OrderChanged(r.Context(), orderID)
	}
	if err := h.addActiveOrder(r.Context(), riderID, orderID); err != nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	writeAccepted(w, orderID, offerID)
}

func (h *Handler) rejectOffer(w http.ResponseWriter, r *http.Request) {
	riderID, ok := h.authorizedRider(w, r)
	if !ok {
		return
	}
	offerID, err := parseRiderID(chi.URLParam(r, "offerId"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return
	}
	beginner, ok := h.db.(transactionBeginner)
	if !ok {
		platform.WriteError(w, platform.Internal(errors.New("database transactions are unavailable")))
		return
	}
	tx, err := beginner.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var orderID string
	err = tx.QueryRow(r.Context(), `UPDATE offers SET status = 'REJECTED', responded_at = now()
		WHERE id = $1 AND rider_id = $2 AND status = 'PENDING'
		RETURNING order_id::text`, offerID, riderID).Scan(&orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if lookupErr := tx.QueryRow(r.Context(),
			"SELECT EXISTS(SELECT 1 FROM offers WHERE id = $1 AND rider_id = $2)", offerID, riderID).Scan(&exists); lookupErr != nil {
			platform.WriteError(w, platform.Internal(lookupErr))
			return
		}
		if !exists {
			platform.WriteError(w, platform.NotFound())
			return
		}
		platform.WriteError(w, platform.Conflict("offer is not pending"))
		return
	}
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	if _, err := tx.Exec(r.Context(), "UPDATE riders SET load = GREATEST(load - 1, 0) WHERE id = $1", riderID); err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	payload, _ := json.Marshal(map[string]string{"rider_id": riderID, "offer_id": offerID})
	if _, err := tx.Exec(r.Context(), `INSERT INTO order_events (order_id, type, payload)
		VALUES ($1, 'OFFER_REJECTED', $2::jsonb)`, orderID, payload); err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	if h.store == nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	if enqueueErr := enqueueRiderDispatch(r.Context(), h.store.client, orderID); enqueueErr != nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	platform.WriteJSON(w, http.StatusOK, map[string]string{"status": "rejected", "order_id": orderID, "offer_id": offerID})
}

func (h *Handler) cancelUnassignableOffer(ctx context.Context, offerID, orderID, riderID string) error {
	beginner, ok := h.db.(transactionBeginner)
	if !ok {
		return errors.New("database transactions are unavailable")
	}
	tx, err := beginner.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE offers SET status = 'CANCELLED', responded_at = now()
		WHERE id = $1 AND rider_id = $2 AND status = 'PENDING'`, offerID, riderID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		if _, err := tx.Exec(ctx, "UPDATE riders SET load = GREATEST(load - 1, 0) WHERE id = $1", riderID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO order_events (order_id, type, payload)
			VALUES ($1, 'OFFER_CANCELLED', jsonb_build_object('rider_id', $2::text, 'offer_id', $3::text))`,
			orderID, riderID, offerID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (h *Handler) authorizedRider(w http.ResponseWriter, r *http.Request) (string, bool) {
	riderID, err := parseRiderID(chi.URLParam(r, "id"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return "", false
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if principal.ProfileID != riderID {
		platform.WriteError(w, platform.Forbidden())
		return "", false
	}
	return riderID, true
}

func (h *Handler) addActiveOrder(ctx context.Context, riderID, orderID string) error {
	if h.store == nil {
		return errors.New("location store is unavailable")
	}
	if err := h.store.client.SAdd(ctx, RiderOrdersKey(riderID), orderID).Err(); err != nil {
		return err
	}
	var status string
	var assignedRider pgtype.Text
	if err := h.db.QueryRow(ctx, "SELECT status, rider_id::text FROM orders WHERE id = $1", orderID).
		Scan(&status, &assignedRider); err != nil {
		return err
	}
	if (status != "READY" && status != "PICKED_UP") || !assignedRider.Valid || assignedRider.String != riderID {
		return h.store.client.SRem(ctx, RiderOrdersKey(riderID), orderID).Err()
	}
	return nil
}

func writeAccepted(w http.ResponseWriter, orderID, offerID string) {
	platform.WriteJSON(w, http.StatusOK, map[string]string{
		"status": "accepted", "order_id": orderID, "offer_id": offerID,
	})
}

func enqueueRiderDispatch(ctx context.Context, client redis.UniversalClient, orderID string) error {
	return client.XAdd(ctx, &redis.XAddArgs{
		Stream: platform.DispatchOrdersStream,
		Values: map[string]any{"order_id": orderID},
	}).Err()
}

func (h *Handler) location(w http.ResponseWriter, r *http.Request) {
	riderID, err := parseRiderID(chi.URLParam(r, "id"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if principal.ProfileID != riderID {
		platform.WriteError(w, platform.Forbidden())
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxLocationBody)
	var request locationRequest
	if err := platform.DecodeAndValidate(w, r, &request); err != nil {
		platform.WriteError(w, err)
		return
	}
	if h.store == nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	result, err := h.store.RecordPing(r.Context(), riderID, *request.Lat, *request.Lng)
	if err != nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	if result.JustOnline {
		// Avoid a Postgres write on every five-second ping; steady riders only update Redis.
		tag, err := h.db.Exec(r.Context(), `
			UPDATE riders SET status = 'online', last_seen_at = now()
			WHERE id = $1 AND status = 'offline'`, riderID)
		if err != nil {
			platform.WriteError(w, platform.Internal(err))
			return
		}
		if tag.RowsAffected() == 0 {
			// Refresh an already-online row if a sweep races after the Redis transition.
			if _, err := h.db.Exec(r.Context(), `
				UPDATE riders SET status = 'online', last_seen_at = now()
				WHERE id = $1 AND status IN ('offline', 'online')`, riderID); err != nil {
				platform.WriteError(w, platform.Internal(err))
				return
			}
		}
	}

	if len(result.ActiveOrders) > 0 {
		message, err := json.Marshal(struct {
			Type    string  `json:"type"`
			RiderID string  `json:"rider_id"`
			Lat     float64 `json:"lat"`
			Lng     float64 `json:"lng"`
			TS      int64   `json:"ts"`
		}{
			Type: "rider_location", RiderID: riderID,
			Lat: *request.Lat, Lng: *request.Lng, TS: result.Timestamp,
		})
		if err != nil {
			platform.WriteError(w, platform.Internal(err))
			return
		}
		publications := make([]Publication, 0, len(result.ActiveOrders))
		for _, orderID := range result.ActiveOrders {
			publications = append(publications, Publication{
				Channel: OrderChannel(orderID), Message: message,
			})
		}
		if err := h.publisher.Publish(r.Context(), publications); err != nil {
			platform.WriteError(w, platform.ServiceUnavailable())
			return
		}
	}
	platform.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	riderID, err := parseRiderID(chi.URLParam(r, "id"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if principal.Role != "admin" && principal.ProfileID != riderID {
		platform.WriteError(w, platform.Forbidden())
		return
	}
	if h.store == nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}

	var response RiderResponse
	var lastSeen pgtype.Timestamptz
	err = h.db.QueryRow(r.Context(), `
		SELECT id::text, status, load, capacity, last_seen_at
		FROM riders WHERE id = $1`, riderID).
		Scan(&response.ID, &response.Status, &response.Load, &response.Capacity, &lastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		platform.WriteError(w, platform.NotFound())
		return
	}
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	if lastSeen.Valid {
		timestamp := lastSeen.Time.UTC()
		response.LastSeenAt = &timestamp
	}
	response.Online, err = h.store.isOnline(r.Context(), riderID)
	if err != nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	lat, lng, ok, err := h.store.Position(r.Context(), riderID)
	if err != nil {
		platform.WriteError(w, platform.ServiceUnavailable())
		return
	}
	if ok {
		response.Location = &Location{Lat: lat, Lng: lng}
	}
	platform.WriteJSON(w, http.StatusOK, response)
}

func parseRiderID(raw string) (string, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return "", err
	}
	return id.String(), nil
}
