package platform

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

type HealthChecker interface {
	Ping(context.Context) error
}

type Dependencies struct {
	Postgres        HealthChecker
	Redis           HealthChecker
	AuthHandler     http.Handler
	OrdersHandler   http.Handler
	TrackingHandler http.Handler
	PaymentsHandler http.Handler
	RiderHandler    http.Handler
	EvalHandler     http.Handler
	SupportHandler  http.Handler
	MigrationsReady bool
}

const DispatchOrdersStream = "dispatch:orders"

func NewRouter(deps Dependencies) http.Handler {
	router := chi.NewRouter()
	router.Use(RequestID, AccessLog, Recoverer)
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, NotFound())
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, MethodNotAllowed())
	})
	if deps.EvalHandler != nil {
		router.Post("/api/eval/actors", deps.EvalHandler.ServeHTTP)
	}
	if deps.PaymentsHandler != nil {
		router.Handle("/api/payments/*", http.StripPrefix("/api/payments", deps.PaymentsHandler))
	}
	if deps.RiderHandler != nil {
		router.Handle("/api/riders/*", http.StripPrefix("/api", deps.RiderHandler))
	}
	if deps.SupportHandler != nil {
		router.Handle("/api/support/*", http.StripPrefix("/api", deps.SupportHandler))
	}
	if deps.AuthHandler != nil || deps.OrdersHandler != nil {
		router.Handle("/api/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if deps.OrdersHandler != nil && (r.URL.Path == "/api/orders" || strings.HasPrefix(r.URL.Path, "/api/orders/")) {
				if deps.TrackingHandler != nil && strings.HasSuffix(r.URL.Path, "/track") {
					http.StripPrefix("/api", deps.TrackingHandler).ServeHTTP(w, r)
					return
				}
				http.StripPrefix("/api", deps.OrdersHandler).ServeHTTP(w, r)
				return
			}
			if deps.AuthHandler != nil {
				http.StripPrefix("/api", deps.AuthHandler).ServeHTTP(w, r)
				return
			}
			WriteError(w, NotFound())
		}))
	}
	router.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		checks := runHealthChecks(r.Context(), deps)
		if checks["postgres"] == "ok" && checks["redis"] == "ok" {
			WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "degraded",
			"checks": checks,
		})
	})
	router.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		checks := runHealthChecks(r.Context(), deps)
		if deps.MigrationsReady && checks["postgres"] == "ok" && checks["redis"] == "ok" {
			WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":     "not_ready",
			"checks":     checks,
			"migrations": map[string]bool{"ready": deps.MigrationsReady},
		})
	})
	return router
}

func runHealthChecks(ctx context.Context, deps Dependencies) map[string]string {
	results := make(chan struct {
		name string
		ok   bool
	}, 2)
	check := func(name string, checker HealthChecker) {
		if checker == nil {
			results <- struct {
				name string
				ok   bool
			}{name: name}
			return
		}
		checkCtx, cancel := context.WithTimeout(ctx, time.Second)
		err := checker.Ping(checkCtx)
		cancel()
		results <- struct {
			name string
			ok   bool
		}{name: name, ok: err == nil}
	}

	go check("postgres", deps.Postgres)
	go check("redis", deps.Redis)
	checks := map[string]string{}
	for range 2 {
		result := <-results
		checks[result.name] = "down"
		if result.ok {
			checks[result.name] = "ok"
		}
	}
	return checks
}
