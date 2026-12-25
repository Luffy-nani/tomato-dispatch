package orders

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type Enqueuer interface {
	Enqueue(context.Context, string) error
}

type RedisEnqueuer struct {
	client redis.UniversalClient
}

func NewRedisEnqueuer(client redis.UniversalClient) *RedisEnqueuer {
	return &RedisEnqueuer{client: client}
}

func (e *RedisEnqueuer) Enqueue(ctx context.Context, orderID string) error {
	return e.client.XAdd(ctx, &redis.XAddArgs{
		Stream: platform.DispatchOrdersStream,
		Values: map[string]any{"order_id": orderID, "attempt": 0},
	}).Err()
}

func (e *RedisEnqueuer) RemoveActiveOrder(ctx context.Context, riderID, orderID string) error {
	return e.client.SRem(ctx, "rider:{"+riderID+"}:orders", orderID).Err()
}

type Handler struct {
	db              *pgxpool.Pool
	service         *Service
	enqueuer        Enqueuer
	rateLimiter     *platform.RateLimiter
	locations       tracking.PositionStore
	etaSpeedKMH     float64
	orderChangeSink interface{ OrderChanged(context.Context, string) }
}

type HandlerOption func(*Handler)

func WithETASpeed(speedKMH float64) HandlerOption {
	return func(handler *Handler) { handler.etaSpeedKMH = speedKMH }
}

func WithRateLimiter(limiter *platform.RateLimiter) HandlerOption {
	return func(handler *Handler) { handler.rateLimiter = limiter }
}

func WithTrackingLocations(locations tracking.PositionStore) HandlerOption {
	return func(handler *Handler) { handler.locations = locations }
}

func WithOrderChangeSink(sink interface{ OrderChanged(context.Context, string) }) HandlerOption {
	return func(handler *Handler) { handler.orderChangeSink = sink }
}

type createRequest struct {
	RestaurantID string      `json:"restaurant_id"`
	Items        []OrderItem `json:"items"`
	Drop         *Location   `json:"drop,omitempty"`
	PrepMinutes  int         `json:"prep_minutes"`
}

func NewHandler(db *pgxpool.Pool, issuer *auth.TokenIssuer, enqueuer Enqueuer, options ...HandlerOption) http.Handler {
	handler := &Handler{db: db, service: NewService(db), enqueuer: enqueuer, etaSpeedKMH: 20}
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
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("customer")).Post("/orders", handler.create)
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("restaurant", "rider", "customer", "admin")).
		Post("/orders/{id}/status", handler.changeStatus)
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("restaurant", "rider", "customer", "admin")).
		Get("/orders/{id}", handler.get)
	return router
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if len(key) == 0 || len(key) > 255 {
		platform.WriteError(w, apiError(http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key must contain 1 to 255 characters", nil))
		return
	}
	request, err := parseCreateRequest(w, r)
	if err != nil {
		platform.WriteError(w, err)
		return
	}
	canonical, err := json.Marshal(request)
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	hash := sha256.Sum256(canonical)
	requestHash := hex.EncodeToString(hash[:])
	principal, _ := auth.PrincipalFrom(r.Context())
	tx, err := h.db.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("begin create order transaction: %w", err)))
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	// The key claim and order creation share a transaction so any failure releases the key for a safe retry.
	tag, err := tx.Exec(r.Context(), `
		INSERT INTO idempotency_keys (key, user_id, request_hash)
		VALUES ($1, $2, $3) ON CONFLICT (key, user_id) DO NOTHING`,
		key, principal.UserID, requestHash)
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("claim idempotency key: %w", err)))
		return
	}
	if tag.RowsAffected() == 0 {
		h.replayOrReject(w, r, tx, key, principal.UserID, requestHash)
		return
	}

	order, err := h.service.CreateOrder(r.Context(), tx, principal.UserID, request.RestaurantID, request)
	if err != nil {
		platform.WriteError(w, err)
		return
	}
	body, err := json.Marshal(order)
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	// Persist and return PostgreSQL's JSONB representation so the initial response and every replay are byte-identical.
	var storedBody []byte
	if err := tx.QueryRow(r.Context(), `
		UPDATE idempotency_keys SET response_status = $3, response_body = $4::jsonb
		WHERE key = $1 AND user_id = $2 RETURNING response_body`,
		key, principal.UserID, http.StatusCreated, body).Scan(&storedBody); err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("store idempotent response: %w", err)))
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("commit create order: %w", err)))
		return
	}
	h.publishOrderChanged(r.Context(), order.ID)
	writeRawJSON(w, http.StatusCreated, storedBody)
}

func (h *Handler) replayOrReject(w http.ResponseWriter, r *http.Request, tx pgx.Tx, key, userID, requestHash string) {
	var existingHash string
	var responseStatus pgtype.Int4
	var responseBody []byte
	err := tx.QueryRow(r.Context(), `
		SELECT request_hash, response_status, response_body
		FROM idempotency_keys WHERE key = $1 AND user_id = $2`, key, userID).
		Scan(&existingHash, &responseStatus, &responseBody)
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("read idempotency key: %w", err)))
		return
	}
	if existingHash != requestHash {
		platform.WriteError(w, apiError(http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED", "Idempotency-Key was already used with a different request", nil))
		return
	}
	if !responseStatus.Valid || responseBody == nil {
		platform.WriteError(w, platform.Internal(errors.New("idempotency response is incomplete")))
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("commit idempotency replay: %w", err)))
		return
	}
	w.Header().Set("Idempotent-Replayed", "true")
	writeRawJSON(w, int(responseStatus.Int32), responseBody)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	orderID, err := parseOrderID(chi.URLParam(r, "id"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return
	}
	order, err := loadOrder(r.Context(), h.db, orderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			platform.WriteError(w, platform.NotFound())
			return
		}
		platform.WriteError(w, platform.Internal(fmt.Errorf("load order: %w", err)))
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if !isParticipant(order, principal) {
		platform.WriteError(w, platform.Forbidden())
		return
	}
	var riderPosition *tracking.Point
	if h.locations != nil && order.RiderID != nil {
		lat, lng, ok, err := h.locations.Position(r.Context(), *order.RiderID)
		if err == nil && ok {
			riderPosition = &tracking.Point{Lat: lat, Lng: lng}
		}
	}
	eta := tracking.CalculateETA(tracking.ETAInput{
		Status:      order.Status,
		Pickup:      tracking.Point{Lat: order.Pickup.Lat, Lng: order.Pickup.Lng},
		Drop:        tracking.Point{Lat: order.Drop.Lat, Lng: order.Drop.Lng},
		PrepMinutes: order.PrepMinutes, AcceptedAt: order.AcceptedAt, ReadyAt: order.ReadyAt,
		Rider: riderPosition, HasRider: order.RiderID != nil, Now: time.Now(), SpeedKMH: h.etaSpeedKMH,
	})
	if eta.Known {
		order.EtaSeconds = &eta.Seconds
		etaAt := eta.At.UTC()
		order.EtaAt = &etaAt
	}
	platform.WriteJSON(w, http.StatusOK, order)
}

func (h *Handler) changeStatus(w http.ResponseWriter, r *http.Request) {
	orderID, err := parseOrderID(chi.URLParam(r, "id"))
	if err != nil {
		platform.WriteError(w, platform.NotFound())
		return
	}
	var body struct {
		Status string  `json:"status"`
		Reason *string `json:"reason"`
	}
	if err := decodeStatusBody(w, r, &body); err != nil {
		platform.WriteError(w, err)
		return
	}
	to := NormalizeStatus(body.Status)
	if !IsKnownStatus(to) {
		platform.WriteError(w, apiError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "status is invalid", map[string]any{
			"fields": map[string]string{"status": "must be a known order status"},
		}))
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	order, err := loadOrder(r.Context(), h.db, orderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			platform.WriteError(w, platform.NotFound())
			return
		}
		platform.WriteError(w, platform.Internal(fmt.Errorf("load order: %w", err)))
		return
	}
	if !isParticipant(order, principal) {
		platform.WriteError(w, platform.Forbidden())
		return
	}
	if to == "ACCEPTED" && order.Status == "ACCEPTED" {
		if order.PaymentStatus == "PAID" {
			platform.WriteJSON(w, http.StatusOK, order)
			return
		}
		platform.WriteError(w, apiError(http.StatusConflict, "PAYMENT_REQUIRED", "order cannot be accepted until payment is paid", nil))
		return
	}
	if !CanTransition(order.Status, to) {
		platform.WriteError(w, illegalTransition(order.Status, to))
		return
	}
	if !mayPerformTransition(order, to, principal) {
		platform.WriteError(w, platform.Forbidden())
		return
	}

	tx, err := h.db.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("begin status transaction: %w", err)))
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	actor := Actor{Role: principal.Role, UserID: principal.UserID, ProfileID: principal.ProfileID}
	err = h.service.ApplyTransition(r.Context(), tx, orderID, order.Status, to, actor, body.Reason)
	if errors.Is(err, pgx.ErrNoRows) {
		current, readErr := loadOrder(r.Context(), tx, orderID)
		if errors.Is(readErr, pgx.ErrNoRows) {
			platform.WriteError(w, platform.NotFound())
			return
		}
		if readErr != nil {
			platform.WriteError(w, platform.Internal(fmt.Errorf("re-read raced order: %w", readErr)))
			return
		}
		platform.WriteError(w, illegalTransition(current.Status, to))
		return
	}
	if err != nil {
		platform.WriteError(w, platform.Internal(err))
		return
	}
	updated, err := loadOrder(r.Context(), tx, orderID)
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("load transitioned order: %w", err)))
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("commit status transition: %w", err)))
		return
	}
	h.publishOrderChanged(r.Context(), orderID)
	if (to == "DELIVERED" || to == "CANCELLED") && h.enqueuer != nil {
		if remover, ok := h.enqueuer.(interface {
			RemoveActiveOrder(context.Context, string, string) error
		}); ok {
			if updated.RiderID != nil {
				var err error
				for attempt := 0; attempt < 3; attempt++ {
					err = remover.RemoveActiveOrder(r.Context(), *updated.RiderID, orderID)
					if err == nil {
						break
					}
					if attempt < 2 {
						time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
					}
				}
				if err != nil {
					logActiveOrderRemovalFailure(orderID, err)
				}
			}
		}
	}
	platform.WriteJSON(w, http.StatusOK, updated)
	if to == "READY" && h.enqueuer != nil {
		if err := h.enqueuer.Enqueue(r.Context(), orderID); err != nil {
			logEnqueueFailure(orderID, err)
			// A dispatch-worker reconciler will re-enqueue READY orders that still have no rider.
		}
	}
}

func (h *Handler) publishOrderChanged(ctx context.Context, orderID string) {
	if h.orderChangeSink != nil {
		h.orderChangeSink.OrderChanged(ctx, orderID)
	}
}

func mayPerformTransition(order Order, to string, actor auth.Principal) bool {
	if actor.Role == "admin" {
		return true
	}
	switch to {
	case "READY":
		return actor.Role == "restaurant" && actor.ProfileID == order.RestaurantID
	case "PICKED_UP", "DELIVERED":
		return actor.Role == "rider" && order.RiderID != nil && actor.ProfileID == *order.RiderID
	case "CANCELLED":
		switch actor.Role {
		case "customer":
			return actor.UserID == order.CustomerID && (order.Status == "PLACED" || order.Status == "ACCEPTED")
		case "restaurant":
			return actor.ProfileID == order.RestaurantID &&
				(order.Status == "PLACED" || order.Status == "ACCEPTED" || order.Status == "READY")
		default:
			return false
		}
	default:
		return false
	}
}

func isParticipant(order Order, actor auth.Principal) bool {
	switch actor.Role {
	case "admin":
		return true
	case "customer":
		return actor.UserID == order.CustomerID
	case "restaurant":
		return actor.ProfileID == order.RestaurantID
	case "rider":
		return order.RiderID != nil && actor.ProfileID == *order.RiderID
	default:
		return false
	}
}

func parseOrderID(id string) (string, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

func parseCreateRequest(w http.ResponseWriter, r *http.Request) (createRequest, error) {
	raw, err := readJSONBody(w, r)
	if err != nil {
		return createRequest{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return createRequest{}, platform.BadRequest()
	}
	var request createRequest
	request.PrepMinutes = 15
	if value, ok := fields["restaurant_id"]; !ok || decodeJSON(value, &request.RestaurantID) != nil || strings.TrimSpace(request.RestaurantID) == "" {
		return createRequest{}, fieldValidation("restaurant_id", "is required and must be a UUID")
	}
	if _, err := uuid.Parse(request.RestaurantID); err != nil {
		return createRequest{}, fieldValidation("restaurant_id", "must be a UUID")
	}
	itemsRaw, ok := fields["items"]
	if !ok || string(itemsRaw) == "null" || decodeJSON(itemsRaw, &request.Items) != nil || len(request.Items) < 1 || len(request.Items) > 50 {
		return createRequest{}, fieldValidation("items", "must contain between 1 and 50 items")
	}
	var itemObjects []map[string]json.RawMessage
	if err := json.Unmarshal(itemsRaw, &itemObjects); err != nil || len(itemObjects) != len(request.Items) {
		return createRequest{}, fieldValidation("items", "must be an array of objects")
	}
	for i := range request.Items {
		var name string
		if value, ok := itemObjects[i]["name"]; !ok || decodeJSON(value, &name) != nil || strings.TrimSpace(name) == "" {
			return createRequest{}, fieldValidation("items", "each item requires a name")
		}
		qty, err := aliasedInt(itemObjects[i], "qty", "quantity")
		if err != nil || qty < 1 || qty > 100 {
			return createRequest{}, fieldValidation("items", "each item quantity must be from 1 to 100")
		}
		price, err := aliasedInt64(itemObjects[i], "price", "price_paise", "unit_price")
		if err != nil || price < 0 {
			return createRequest{}, fieldValidation("items", "each item price must be a non-negative integer")
		}
		request.Items[i] = OrderItem{Name: name, Qty: qty, Price: price}
	}
	if value, ok := fields["prep_minutes"]; ok {
		if err := decodeJSON(value, &request.PrepMinutes); err != nil || request.PrepMinutes < 1 || request.PrepMinutes > 120 {
			return createRequest{}, fieldValidation("prep_minutes", "must be an integer from 1 to 120")
		}
	}
	locationRaw, exists := fields["drop"]
	if !exists {
		locationRaw, exists = fields["delivery_location"]
	}
	if exists {
		request.Drop, err = parseLocation(locationRaw)
		if err != nil {
			return createRequest{}, err
		}
	} else if latRaw, hasLat := fields["lat"]; hasLat {
		lngRaw, hasLng := fields["lng"]
		if !hasLng {
			return createRequest{}, fieldValidation("drop", "lat and lng must both be provided")
		}
		request.Drop, err = parseLocationPair(latRaw, lngRaw)
		if err != nil {
			return createRequest{}, err
		}
	} else if _, hasLng := fields["lng"]; hasLng {
		return createRequest{}, fieldValidation("drop", "lat and lng must both be provided")
	}
	return request, nil
}

func parseLocation(raw json.RawMessage) (*Location, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, fieldValidation("drop", "must contain valid lat and lng coordinates")
	}
	lat, hasLat := fields["lat"]
	lng, hasLng := fields["lng"]
	if !hasLat || !hasLng {
		return nil, fieldValidation("drop", "must contain both lat and lng")
	}
	return parseLocationPair(lat, lng)
}

func parseLocationPair(latRaw, lngRaw json.RawMessage) (*Location, error) {
	var location Location
	if decodeJSON(latRaw, &location.Lat) != nil || decodeJSON(lngRaw, &location.Lng) != nil ||
		math.IsNaN(location.Lat) || math.IsInf(location.Lat, 0) || location.Lat < -90 || location.Lat > 90 ||
		math.IsNaN(location.Lng) || math.IsInf(location.Lng, 0) || location.Lng < -180 || location.Lng > 180 {
		return nil, fieldValidation("drop", "coordinates are outside valid latitude or longitude ranges")
	}
	return &location, nil
}

func aliasedInt(fields map[string]json.RawMessage, keys ...string) (int, error) {
	value, err := aliasedValue(fields, keys...)
	if err != nil {
		return 0, err
	}
	var parsed int
	err = decodeJSON(value, &parsed)
	return parsed, err
}

func aliasedInt64(fields map[string]json.RawMessage, keys ...string) (int64, error) {
	value, err := aliasedValue(fields, keys...)
	if err != nil {
		return 0, err
	}
	var parsed int64
	err = decodeJSON(value, &parsed)
	return parsed, err
}

func aliasedValue(fields map[string]json.RawMessage, keys ...string) (json.RawMessage, error) {
	for _, key := range keys {
		if value, ok := fields[key]; ok {
			return value, nil
		}
	}
	return nil, fmt.Errorf("missing required alias")
}

func readJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(contentType, "application/json") {
		return nil, platform.UnsupportedMediaType()
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, platform.PayloadTooLarge()
		}
		return nil, platform.BadRequest()
	}
	return body, nil
}

func decodeStatusBody(w http.ResponseWriter, r *http.Request, dst any) error {
	raw, err := readJSONBody(w, r)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return platform.BadRequest()
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return platform.BadRequest()
	}
	if _, ok := fields["status"]; !ok {
		return fieldValidation("status", "is required")
	}
	return nil
}

func decodeJSON(raw json.RawMessage, target any) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("null is not a valid value")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}

func fieldValidation(field, message string) *platform.APIError {
	return apiError(http.StatusUnprocessableEntity, "VALIDATION_ERROR", "validation failed", map[string]any{
		"fields": map[string]string{field: message},
	})
}

func writeRawJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
