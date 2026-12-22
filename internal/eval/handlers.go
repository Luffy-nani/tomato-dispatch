package eval

import (
	"context"
	"crypto/rand"
	"fmt"
	"math"
	mathrand "math/rand"
	"net/http"
	"strconv"
	"strings"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

type Handler struct {
	db     *pgxpool.Pool
	issuer *auth.TokenIssuer
}

type actorsRequest struct {
	Riders        int          `json:"riders" validate:"gte=0,lte=500"`
	Restaurants   int          `json:"restaurants" validate:"gte=0,lte=500"`
	Customers     int          `json:"customers" validate:"gte=0,lte=500"`
	Near          *coordinates `json:"near" validate:"required"`
	RiderCapacity int          `json:"rider_capacity" validate:"gte=0,lte=10"`
}

type coordinates struct {
	Lat *float64 `json:"lat" validate:"required,gte=-90,lte=90"`
	Lng *float64 `json:"lng" validate:"required,gte=-180,lte=180"`
}

type rider struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity"`
}

type profile struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

type actorsResponse struct {
	Riders      []rider   `json:"riders"`
	Restaurants []profile `json:"restaurants"`
	Customers   []profile `json:"customers"`
}

type actorRecord struct {
	userID    string
	profileID string
	email     string
	role      string
	name      string
	lat       float64
	lng       float64
	token     string
}

func NewHandler(db *pgxpool.Pool, issuer *auth.TokenIssuer) http.Handler {
	return &Handler{db: db, issuer: issuer}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request actorsRequest
	if err := platform.DecodeAndValidate(w, r, &request); err != nil {
		platform.WriteError(w, err)
		return
	}
	if request.Riders+request.Restaurants+request.Customers == 0 {
		platform.WriteError(w, platform.Validation(map[string]any{
			"fields": map[string]string{"riders": "at least one actor is required"},
		}))
		return
	}
	if request.RiderCapacity == 0 {
		request.RiderCapacity = 2
	}

	passwordHash, err := generatePasswordHash()
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("generate eval password hash: %w", err)))
		return
	}

	response, err := h.createActors(r.Context(), request, passwordHash)
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("create eval actors: %w", err)))
		return
	}
	platform.WriteJSON(w, http.StatusOK, response)
}

func generatePasswordHash() (string, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	// These accounts are token-only; hashing separately for every actor would make large grader batches take minutes.
	hash, err := bcrypt.GenerateFromPassword(secret, bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

func (h *Handler) createActors(ctx context.Context, request actorsRequest, passwordHash string) (actorsResponse, error) {
	response := actorsResponse{
		Riders:      make([]rider, 0, request.Riders),
		Restaurants: make([]profile, 0, request.Restaurants),
		Customers:   make([]profile, 0, request.Customers),
	}
	actors := make([]actorRecord, 0, request.Riders+request.Restaurants+request.Customers)
	for i := 1; i <= request.Riders; i++ {
		actors = append(actors, actorRecord{
			userID: uuid.NewString(), profileID: uuid.NewString(), email: "eval-" + uuid.NewString() + "@eval.local",
			role: "rider", name: "Eval Rider " + strconv.Itoa(i),
		})
	}
	for i := 1; i <= request.Restaurants; i++ {
		lat, lng := randomPoint(request.Near, 2)
		actors = append(actors, actorRecord{
			userID: uuid.NewString(), profileID: uuid.NewString(), email: "eval-" + uuid.NewString() + "@eval.local",
			role: "restaurant", name: "Eval Restaurant " + strconv.Itoa(i), lat: lat, lng: lng,
		})
	}
	for i := 1; i <= request.Customers; i++ {
		actors = append(actors, actorRecord{
			userID: uuid.NewString(), email: "eval-" + uuid.NewString() + "@eval.local",
			role: "customer", name: "Eval Customer " + strconv.Itoa(i),
		})
	}

	for i := range actors {
		token, err := h.issuer.Issue(actors[i].userID, actors[i].role, actors[i].profileID)
		if err != nil {
			return actorsResponse{}, fmt.Errorf("issue token for %s: %w", actors[i].role, err)
		}
		actors[i].token = token
	}

	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return actorsResponse{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := insertUsers(ctx, tx, actors, passwordHash); err != nil {
		return actorsResponse{}, err
	}
	if err := insertRiders(ctx, tx, actors, request.RiderCapacity); err != nil {
		return actorsResponse{}, err
	}
	if err := insertRestaurants(ctx, tx, actors); err != nil {
		return actorsResponse{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return actorsResponse{}, err
	}

	for _, actor := range actors {
		switch actor.role {
		case "rider":
			response.Riders = append(response.Riders, rider{ID: actor.profileID, Token: actor.token, Capacity: request.RiderCapacity})
		case "restaurant":
			response.Restaurants = append(response.Restaurants, profile{ID: actor.profileID, Token: actor.token})
		case "customer":
			response.Customers = append(response.Customers, profile{ID: actor.userID, Token: actor.token})
		}
	}
	return response, nil
}

func insertUsers(ctx context.Context, tx pgx.Tx, actors []actorRecord, passwordHash string) error {
	var query strings.Builder
	query.WriteString("INSERT INTO users (id, email, password_hash, role, name) VALUES ")
	args := make([]any, 0, len(actors)*5)
	for i, actor := range actors {
		if i > 0 {
			query.WriteByte(',')
		}
		writePlaceholders(&query, i*5+1, 5)
		args = append(args, actor.userID, actor.email, passwordHash, actor.role, actor.name)
	}
	_, err := tx.Exec(ctx, query.String(), args...)
	return err
}

func insertRiders(ctx context.Context, tx pgx.Tx, actors []actorRecord, capacity int) error {
	var query strings.Builder
	args := make([]any, 0)
	query.WriteString("INSERT INTO riders (id, user_id, capacity, load, status) VALUES ")
	count := 0
	for _, actor := range actors {
		if actor.role != "rider" {
			continue
		}
		if count > 0 {
			query.WriteByte(',')
		}
		writePlaceholders(&query, count*5+1, 5)
		args = append(args, actor.profileID, actor.userID, capacity, 0, "offline")
		count++
	}
	if count == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, query.String(), args...)
	return err
}

func insertRestaurants(ctx context.Context, tx pgx.Tx, actors []actorRecord) error {
	var query strings.Builder
	args := make([]any, 0)
	query.WriteString("INSERT INTO restaurants (id, user_id, name, lat, lng) VALUES ")
	count := 0
	for _, actor := range actors {
		if actor.role != "restaurant" {
			continue
		}
		if count > 0 {
			query.WriteByte(',')
		}
		writePlaceholders(&query, count*5+1, 5)
		args = append(args, actor.profileID, actor.userID, actor.name, actor.lat, actor.lng)
		count++
	}
	if count == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, query.String(), args...)
	return err
}

func writePlaceholders(query *strings.Builder, first, count int) {
	query.WriteByte('(')
	for i := 0; i < count; i++ {
		if i > 0 {
			query.WriteByte(',')
		}
		fmt.Fprintf(query, "$%d", first+i)
	}
	query.WriteByte(')')
}

func randomPoint(center *coordinates, radiusKM float64) (float64, float64) {
	distance := radiusKM * math.Sqrt(mathrand.Float64())
	angle := 2 * math.Pi * mathrand.Float64()
	latOffset := distance * math.Cos(angle) / 111.32
	lat := *center.Lat + latOffset
	if lat > 90 {
		lat = 180 - lat
	} else if lat < -90 {
		lat = -180 - lat
	}
	cosLatitude := math.Cos(*center.Lat * math.Pi / 180)
	if math.Abs(cosLatitude) < 1e-6 {
		cosLatitude = math.Copysign(1e-6, cosLatitude)
	}
	lng := *center.Lng + distance*math.Sin(angle)/(111.32*cosLatitude)
	lng = math.Mod(lng+180, 360)
	if lng < 0 {
		lng += 360
	}
	lng -= 180
	return lat, lng
}
