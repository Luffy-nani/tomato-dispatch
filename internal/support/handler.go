package support

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Settings struct {
	ETASpeedKMH float64
	LLMAPIKey   string
	LLMBaseURL  string
	LLMModel    string
	LLMTimeout  time.Duration
}

type HandlerOption func(*Handler)

func WithRateLimiter(limiter *platform.RateLimiter) HandlerOption {
	return func(handler *Handler) { handler.rateLimiter = limiter }
}

func WithLLMClient(client LLMClient) HandlerOption {
	return func(handler *Handler) { handler.llm = client }
}

type Handler struct {
	db          *pgxpool.Pool
	issuer      *auth.TokenIssuer
	locations   tracking.PositionStore
	rateLimiter *platform.RateLimiter
	settings    Settings
	llm         LLMClient
	now         func() time.Time
}

type askRequest struct {
	Question string `json:"question" validate:"required,min=1,max=500"`
	OrderID  string `json:"order_id"`
}

type askResponse struct {
	Answer  string         `json:"answer"`
	OrderID *string        `json:"order_id"`
	Intent  string         `json:"intent"`
	Facts   map[string]any `json:"facts"`
	Tools   []string       `json:"tools_used"`
	LLMUsed bool           `json:"llm_used"`
}

type delayOrder struct {
	OrderID     string `json:"order_id"`
	Reason      string `json:"reason"`
	MinutesOver int    `json:"minutes_over"`
}

type delaysResponse struct {
	Since       time.Time      `json:"since"`
	TotalOrders int            `json:"total_orders"`
	LateOrders  int            `json:"late_orders"`
	ByReason    map[string]int `json:"by_reason"`
	Orders      []delayOrder   `json:"orders"`
}

func NewHandler(db *pgxpool.Pool, issuer *auth.TokenIssuer, locations tracking.PositionStore, settings Settings, options ...HandlerOption) http.Handler {
	if settings.LLMTimeout <= 0 {
		settings.LLMTimeout = 8 * time.Second
	}
	handler := &Handler{
		db: db, issuer: issuer, locations: locations, settings: settings,
		llm: NewOpenAIClient(settings.LLMTimeout), now: time.Now,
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
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitSupport), auth.RequireRole("customer", "admin")).Post("/support/ask", handler.ask)
	router.With(issuer.AuthenticateRateLimited(handler.rateLimiter, platform.RateLimitGeneral), auth.RequireRole("admin")).Get("/support/delays", handler.delays)
	return router
}

func (h *Handler) ask(w http.ResponseWriter, r *http.Request) {
	var request askRequest
	if err := platform.DecodeAndValidate(w, r, &request); err != nil {
		platform.WriteError(w, err)
		return
	}
	if strings.TrimSpace(request.Question) == "" {
		platform.WriteError(w, platform.Validation(map[string]any{
			"fields": map[string]string{"question": "is required"},
		}))
		return
	}
	principal, _ := auth.PrincipalFrom(r.Context())
	if principal.Role == "admin" && request.OrderID == "" {
		platform.WriteError(w, platform.Validation(map[string]any{
			"fields": map[string]string{"order_id": "is required for admin"},
		}))
		return
	}
	orderID := request.OrderID
	if orderID != "" {
		parsed, err := uuid.Parse(orderID)
		if err != nil {
			platform.WriteError(w, platform.Validation(map[string]any{
				"fields": map[string]string{"order_id": "must be a UUID"},
			}))
			return
		}
		orderID = parsed.String()
	} else {
		var err error
		orderID, err = mostRecentOrder(r.Context(), h.db, principal.UserID)
		if errors.Is(err, pgx.ErrNoRows) {
			platform.WriteJSON(w, http.StatusOK, askResponse{
				Answer: "I couldn't find any orders for you yet. I can help with order location and delivery delays.",
				Intent: detectIntent(request.Question), Facts: map[string]any{}, Tools: []string{},
			})
			return
		}
		if err != nil {
			platform.WriteError(w, platform.Internal(fmt.Errorf("find customer's recent order: %w", err)))
			return
		}
	}
	order, err := getOrder(r.Context(), h.db, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		platform.WriteError(w, platform.NotFound())
		return
	}
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("load support order: %w", err)))
		return
	}
	if principal.Role == "customer" && order.CustomerID != principal.UserID {
		platform.WriteError(w, platform.NotFound())
		return
	}

	intent := detectIntent(request.Question)
	now := h.now().UTC()
	facts := map[string]any{"get_order": publicOrderFacts(order)}
	tools := []string{"get_order"}
	eta := getRiderETA(r.Context(), order, h.locations, h.settings.ETASpeedKMH, now)
	facts["get_rider_eta"] = eta
	tools = append(tools, "get_rider_eta")
	var timeline []TimelineEvent
	delay := DelayClassification{Reason: "NONE", Stages: []DelayStage{}}
	if intent == "why_late" {
		timeline, err = getOrderTimeline(r.Context(), h.db, order.OrderID)
		if err != nil {
			platform.WriteError(w, platform.Internal(fmt.Errorf("load support timeline: %w", err)))
			return
		}
		delay = classifyDelay(order, timeline, h.settings.ETASpeedKMH, now)
		facts["get_order_timeline"] = timeline
		facts["classify_delay"] = delay
		tools = append(tools, "get_order_timeline", "classify_delay")
	}
	answer := templateAnswer(intent, order, eta, delay)
	llmUsed := false
	if h.settings.LLMAPIKey != "" && h.llm != nil {
		ctx, cancel := context.WithTimeout(r.Context(), h.settings.LLMTimeout)
		rewritten, llmErr := h.llm.Rewrite(ctx, h.settings.LLMBaseURL, h.settings.LLMAPIKey,
			h.settings.LLMModel, facts, request.Question)
		cancel()
		if llmErr == nil && validLLMAnswer(rewritten, order.Status, eta, delay) {
			answer, llmUsed = rewritten, true
		}
	}
	platform.WriteJSON(w, http.StatusOK, askResponse{
		Answer: answer, OrderID: &order.OrderID, Intent: intent, Facts: facts, Tools: tools, LLMUsed: llmUsed,
	})
}

func publicOrderFacts(order OrderFacts) map[string]any {
	return map[string]any{
		"order_id": order.OrderID, "status": order.Status, "payment_status": order.PaymentStatus,
		"restaurant": order.Restaurant, "rider_assigned": order.RiderAssigned,
		"total_paise": order.TotalPaise, "created_at": order.CreatedAt,
	}
}

func detectIntent(question string) string {
	question = strings.ToLower(question)
	for _, keyword := range []string{"where", "track", "status", "eta", "when will"} {
		if strings.Contains(question, keyword) {
			return "where_is_order"
		}
	}
	for _, keyword := range []string{"late", "delay", "why", "taking so long"} {
		if strings.Contains(question, keyword) {
			return "why_late"
		}
	}
	return "other"
}

func (h *Handler) delays(w http.ResponseWriter, r *http.Request) {
	since := h.now().UTC().Add(-24 * time.Hour)
	if raw := r.URL.Query().Get("since"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			platform.WriteError(w, platform.BadRequest("since must be RFC3339"))
			return
		}
		since = parsed.UTC()
	}
	response, err := h.calculateDelays(r.Context(), since)
	if err != nil {
		platform.WriteError(w, platform.Internal(fmt.Errorf("calculate support delays: %w", err)))
		return
	}
	platform.WriteJSON(w, http.StatusOK, response)
}

func (h *Handler) calculateDelays(ctx context.Context, since time.Time) (delaysResponse, error) {
	rows, err := h.db.Query(ctx, `
		SELECT o.id::text, o.status, o.payment_status, r.name, o.rider_id::text,
			o.total_paise, o.created_at, o.prep_minutes, o.pickup_lat, o.pickup_lng,
			o.drop_lat, o.drop_lng, o.accepted_at, o.ready_at, o.dispatch_attempts,
			count(f.id)::int
		FROM orders o JOIN restaurants r ON r.id = o.restaurant_id
		LEFT JOIN offers f ON f.order_id = o.id
		WHERE o.created_at >= $1
		GROUP BY o.id, r.name
		ORDER BY o.created_at DESC`, since)
	if err != nil {
		return delaysResponse{}, err
	}
	orders := make([]OrderFacts, 0)
	for rows.Next() {
		var order OrderFacts
		if err := rows.Scan(
			&order.OrderID, &order.Status, &order.PaymentStatus, &order.Restaurant, &order.RiderID,
			&order.TotalPaise, &order.CreatedAt, &order.PrepMinutes, &order.Pickup.Lat, &order.Pickup.Lng,
			&order.Drop.Lat, &order.Drop.Lng, &order.AcceptedAt, &order.ReadyAt, &order.DispatchAttempts,
			&order.OfferCount,
		); err != nil {
			rows.Close()
			return delaysResponse{}, err
		}
		order.RiderAssigned = order.RiderID != nil
		orders = append(orders, order)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return delaysResponse{}, err
	}
	rows.Close()
	timelines, err := loadTimelineBatch(ctx, h.db, since)
	if err != nil {
		return delaysResponse{}, err
	}
	byReason := map[string]int{
		"PAYMENT_DELAY": 0, "RESTAURANT_PREP_SLOW": 0, "NO_RIDER_AVAILABLE": 0,
		"RIDER_PICKUP_DELAY": 0, "RIDER_EN_ROUTE_SLOW": 0, "RIDER_REASSIGNED": 0,
	}
	result := delaysResponse{Since: since, TotalOrders: len(orders), ByReason: byReason, Orders: make([]delayOrder, 0)}
	now := h.now().UTC()
	for _, order := range orders {
		delay := classifyDelay(order, timelines[order.OrderID], h.settings.ETASpeedKMH, now)
		if !delay.Late {
			continue
		}
		result.LateOrders++
		result.ByReason[delay.Reason]++
		if len(result.Orders) < 200 {
			result.Orders = append(result.Orders, delayOrder{
				OrderID: order.OrderID, Reason: delay.Reason, MinutesOver: delay.MinutesOver,
			})
		}
	}
	return result, nil
}
