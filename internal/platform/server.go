package platform

import (
	"context"
	_ "embed"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

type HealthChecker interface {
	Ping(context.Context) error
}

type Dependencies struct {
	Postgres             HealthChecker
	Redis                HealthChecker
	AuthHandler          http.Handler
	OrdersHandler        http.Handler
	TrackingHandler      http.Handler
	PaymentsHandler      http.Handler
	RiderHandler         http.Handler
	DispatchSurgeHandler http.Handler
	EvalHandler          http.Handler
	SupportHandler       http.Handler
	MigrationsReady      bool
}

const DispatchOrdersStream = "dispatch:orders"

//go:embed openapi.yaml
var openAPISpec []byte

func NewRouter(deps Dependencies) http.Handler {
	router := chi.NewRouter()
	router.Use(RequestID, AccessLog, Recoverer)
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, NotFound())
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, MethodNotAllowed())
	})
	register := func(method, path, prefix string, handler http.Handler) {
		if handler != nil {
			router.Method(method, path, http.StripPrefix(prefix, handler))
		}
	}
	if deps.AuthHandler != nil {
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/api/auth/register"},
			{http.MethodPost, "/api/auth/login"},
			{http.MethodGet, "/api/auth/me"},
			{http.MethodGet, "/api/ping-auth"},
			{http.MethodGet, "/api/admin/ping"},
		} {
			register(route.method, route.path, "/api", deps.AuthHandler)
		}
	}
	if deps.OrdersHandler != nil {
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/api/orders"},
			{http.MethodPost, "/api/orders/{id}/status"},
			{http.MethodGet, "/api/orders/{id}"},
		} {
			register(route.method, route.path, "/api", deps.OrdersHandler)
		}
	}
	if deps.TrackingHandler != nil {
		register(http.MethodGet, "/api/orders/{id}/track", "/api", deps.TrackingHandler)
	}
	if deps.RiderHandler != nil {
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/api/riders/{id}/location"},
			{http.MethodGet, "/api/riders/{id}"},
			{http.MethodGet, "/api/riders/{id}/offers"},
			{http.MethodPost, "/api/riders/{id}/offers/{offerId}/accept"},
			{http.MethodPost, "/api/riders/{id}/offers/{offerId}/reject"},
		} {
			register(route.method, route.path, "/api", deps.RiderHandler)
		}
	}
	if deps.DispatchSurgeHandler != nil {
		register(http.MethodGet, "/api/dispatch/surge", "/api/dispatch", deps.DispatchSurgeHandler)
	}
	if deps.PaymentsHandler != nil {
		register(http.MethodPost, "/api/payments/webhook", "/api/payments", deps.PaymentsHandler)
	}
	if deps.SupportHandler != nil {
		for _, route := range []struct{ method, path string }{
			{http.MethodPost, "/api/support/ask"},
			{http.MethodGet, "/api/support/delays"},
		} {
			register(route.method, route.path, "/api", deps.SupportHandler)
		}
	}
	if deps.EvalHandler != nil {
		router.Post("/api/eval/actors", deps.EvalHandler.ServeHTTP)
	}
	router.Get("/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(openAPISpec)
	})
	router.Get("/docs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(swaggerDocsHTML))
	})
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

const swaggerDocsHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Tomato Dispatch API</title>
  <link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.17.14/swagger-ui.css">
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.17.14/swagger-ui-bundle.js"></script>
  <script>SwaggerUIBundle({url: "/openapi.yaml", dom_id: "#swagger-ui"});</script>
</body>
</html>`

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
