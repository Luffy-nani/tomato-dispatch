package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Luffy-nani/tomato-dispatch/internal/orders"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxWebhookBody = 64 << 10

type Notifier interface {
	OrderChanged(context.Context, string)
}

type noOpNotifier struct{}

func (noOpNotifier) OrderChanged(context.Context, string) {}

type Handler struct {
	db        *pgxpool.Pool
	secret    string
	notifier  Notifier
	now       func() time.Time
	tolerance time.Duration
}

type webhookEvent struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		OrderID string          `json:"order_id"`
		Amount  json.RawMessage `json:"amount"`
	} `json:"data"`
}

type webhookResponse struct {
	Status string `json:"status"`
}

func NewHandler(db *pgxpool.Pool, secret string, notifier Notifier) http.Handler {
	if notifier == nil {
		notifier = noOpNotifier{}
	}
	handler := &Handler{
		db: db, secret: secret, notifier: notifier,
		now: time.Now, tolerance: signatureTolerance,
	}
	router := chi.NewRouter()
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.NotFound())
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.MethodNotAllowed())
	})
	router.Post("/webhook", handler.webhook)
	return router
}

func (h *Handler) webhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := readWebhookBody(w, r)
	if err != nil {
		platform.WriteError(w, err)
		return
	}
	if err := verifySignature(h.secret, r.Header.Get("X-Signature"), rawBody, h.now(), h.tolerance); err != nil {
		reason := err.Error()
		code := "INVALID_SIGNATURE"
		if errors.Is(err, errSignatureExpired) {
			code = "SIGNATURE_EXPIRED"
		}
		slog.Warn("payment webhook signature rejected", "reason", reason)
		platform.WriteError(w, &platform.APIError{
			Status: http.StatusUnauthorized, Code: code, Message: "invalid signature", Details: map[string]any{},
		})
		return
	}

	event, amount, err := parseWebhookEvent(rawBody)
	if err != nil {
		platform.WriteError(w, err)
		return
	}
	if event.Type != "payment.succeeded" && event.Type != "payment.failed" {
		platform.WriteJSON(w, http.StatusOK, webhookResponse{Status: "ignored"})
		return
	}

	result, notify, err := h.processEvent(r.Context(), event, amount)
	if err != nil {
		platform.WriteError(w, err)
		return
	}
	if notify {
		// TODO: Connect the notifier to tracking's event publisher.
		h.notifier.OrderChanged(r.Context(), event.Data.OrderID)
	}
	platform.WriteJSON(w, http.StatusOK, webhookResponse{Status: result})
}

func readWebhookBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBody)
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

func parseWebhookEvent(body []byte) (webhookEvent, int64, error) {
	var event webhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return webhookEvent{}, 0, platform.BadRequest()
	}
	if utf8.RuneCountInString(event.ID) < 1 || utf8.RuneCountInString(event.ID) > 255 || strings.ContainsRune(event.ID, '\x00') {
		return webhookEvent{}, 0, fieldValidation("id", "must contain 1 to 255 characters")
	}
	if strings.TrimSpace(event.Type) == "" {
		return webhookEvent{}, 0, fieldValidation("type", "is required")
	}
	orderID, err := uuid.Parse(event.Data.OrderID)
	if err != nil {
		return webhookEvent{}, 0, fieldValidation("data.order_id", "must be a UUID")
	}
	event.Data.OrderID = orderID.String()

	decoder := json.NewDecoder(bytes.NewReader(event.Data.Amount))
	decoder.UseNumber()
	var number json.Number
	if err := decoder.Decode(&number); err != nil {
		return webhookEvent{}, 0, fieldValidation("data.amount", "must be a non-negative JSON integer")
	}
	amount, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil || amount < 0 {
		return webhookEvent{}, 0, fieldValidation("data.amount", "must be a non-negative JSON integer")
	}
	return event, amount, nil
}

func (h *Handler) processEvent(ctx context.Context, event webhookEvent, amount int64) (string, bool, error) {
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return "", false, paymentInternalError("begin transaction", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The event primary key serializes concurrent retries; only the first delivery may change the order.
	tag, err := tx.Exec(ctx, `
		INSERT INTO payment_events (event_id, order_id, amount_paise)
		VALUES ($1, $2, $3) ON CONFLICT (event_id) DO NOTHING`,
		event.ID, event.Data.OrderID, amount)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return "", false, platform.NotFound()
		}
		return "", false, paymentInternalError("insert payment event", err)
	}
	if tag.RowsAffected() == 0 {
		if err := tx.Commit(ctx); err != nil {
			return "", false, paymentInternalError("commit duplicate event", err)
		}
		return "duplicate", false, nil
	}

	var status, paymentStatus string
	var total int64
	err = tx.QueryRow(ctx, `
		SELECT status, payment_status, total_paise FROM orders
		WHERE id = $1 FOR UPDATE`, event.Data.OrderID).Scan(&status, &paymentStatus, &total)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, platform.NotFound()
	}
	if err != nil {
		return "", false, paymentInternalError("lock order", err)
	}

	if event.Type == "payment.succeeded" && amount != total {
		slog.Warn("payment amount does not match order total", "order_id", event.Data.OrderID)
		return "", false, &platform.APIError{
			Status: http.StatusUnprocessableEntity, Code: "AMOUNT_MISMATCH", Message: "payment amount does not match order total",
			Details: map[string]any{"expected": total, "received": amount},
		}
	}

	var changed bool
	if event.Type == "payment.failed" {
		changed, err = applyPaymentFailed(ctx, tx, event, paymentStatus)
		if err != nil {
			return "", false, paymentInternalError("apply failed payment", err)
		}
	} else {
		changed, err = applyPaymentSucceeded(ctx, tx, event, status, paymentStatus)
		if err != nil {
			return "", false, paymentInternalError("apply successful payment", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, paymentInternalError("commit transaction", err)
	}
	return "processed", changed, nil
}

func applyPaymentSucceeded(ctx context.Context, tx pgx.Tx, event webhookEvent, status, paymentStatus string) (bool, error) {
	switch {
	case paymentStatus == "PAID":
		if err := insertOrderEvent(ctx, tx, event.Data.OrderID, "DUPLICATE_PAYMENT", map[string]any{"event_id": event.ID}); err != nil {
			return false, err
		}
		return true, nil
	case status == "CANCELLED":
		if err := setPaymentStatus(ctx, tx, event.Data.OrderID, "PAID"); err != nil {
			return false, err
		}
		if err := insertOrderEvent(ctx, tx, event.Data.OrderID, "PAID_AFTER_CANCEL", map[string]any{"needs_refund": true}); err != nil {
			return false, err
		}
		return true, nil
	case status == "PLACED":
		if err := setPaymentStatus(ctx, tx, event.Data.OrderID, "PAID"); err != nil {
			return false, err
		}
		orderService := orders.NewService(nil)
		if err := orderService.ApplyTransition(ctx, tx, event.Data.OrderID, "PLACED", "ACCEPTED", orders.Actor{Role: "system"}, nil); err != nil {
			return false, fmt.Errorf("accept paid order: %w", err)
		}
		if err := insertOrderEvent(ctx, tx, event.Data.OrderID, "ORDER_PAID", map[string]any{"event_id": event.ID}); err != nil {
			return false, err
		}
		return true, nil
	default:
		if err := setPaymentStatus(ctx, tx, event.Data.OrderID, "PAID"); err != nil {
			return false, err
		}
		if err := insertOrderEvent(ctx, tx, event.Data.OrderID, "ORDER_PAID", map[string]any{"event_id": event.ID}); err != nil {
			return false, err
		}
		return true, nil
	}
}

func applyPaymentFailed(ctx context.Context, tx pgx.Tx, event webhookEvent, paymentStatus string) (bool, error) {
	if paymentStatus == "PENDING" {
		if err := setPaymentStatus(ctx, tx, event.Data.OrderID, "FAILED"); err != nil {
			return false, err
		}
	}
	if err := insertOrderEvent(ctx, tx, event.Data.OrderID, "PAYMENT_FAILED", map[string]any{"event_id": event.ID}); err != nil {
		return false, err
	}
	return true, nil
}

func setPaymentStatus(ctx context.Context, tx pgx.Tx, orderID, paymentStatus string) error {
	if _, err := tx.Exec(ctx, "UPDATE orders SET payment_status = $2, updated_at = now() WHERE id = $1", orderID, paymentStatus); err != nil {
		return fmt.Errorf("update order payment status: %w", err)
	}
	return nil
}

func insertOrderEvent(ctx context.Context, tx pgx.Tx, orderID, eventType string, payload map[string]any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal order event: %w", err)
	}
	if _, err := tx.Exec(ctx,
		"INSERT INTO order_events (order_id, type, payload) VALUES ($1, $2, $3::jsonb)",
		orderID, eventType, body); err != nil {
		return fmt.Errorf("insert %s order event: %w", eventType, err)
	}
	return nil
}

func paymentInternalError(operation string, err error) *platform.APIError {
	attributes := []any{"operation", operation, "error_type", fmt.Sprintf("%T", err)}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		attributes = append(attributes, "sqlstate", pgErr.Code)
	}
	slog.Error("payment webhook internal failure", attributes...)
	return platform.Internal()
}

func fieldValidation(field, message string) *platform.APIError {
	return &platform.APIError{
		Status: http.StatusUnprocessableEntity, Code: "VALIDATION_ERROR", Message: "validation failed",
		Details: map[string]any{"fields": map[string]string{field: message}},
	}
}
