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
)

const maxLocationBody = 4 << 10

type Database interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type Handler struct {
	db        Database
	store     *LocationStore
	publisher Publisher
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

func NewHandler(db Database, issuer *auth.TokenIssuer, store *LocationStore, publisher Publisher) http.Handler {
	if publisher == nil && store != nil {
		publisher = NewRedisPublisher(store.client)
	}
	handler := &Handler{db: db, store: store, publisher: publisher}
	router := chi.NewRouter()
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.NotFound())
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.MethodNotAllowed())
	})
	router.With(issuer.Authenticate, auth.RequireRole("rider")).
		Post("/riders/{id}/location", handler.location)
	router.With(issuer.Authenticate, auth.RequireRole("rider", "admin")).
		Get("/riders/{id}", handler.get)
	return router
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
