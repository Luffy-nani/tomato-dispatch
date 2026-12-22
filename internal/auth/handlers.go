package auth

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
)

func NewHandler(db *pgxpool.Pool, issuer *TokenIssuer) http.Handler {
	service := NewService(db, issuer)
	router := chi.NewRouter()
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.NotFound())
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteError(w, platform.MethodNotAllowed())
	})
	router.Post("/auth/register", func(w http.ResponseWriter, r *http.Request) {
		var request Registration
		if err := platform.DecodeAndValidate(w, r, &request); err != nil {
			platform.WriteError(w, err)
			return
		}
		response, err := service.Register(r.Context(), request)
		if err != nil {
			platform.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, http.StatusCreated, response)
	})
	router.Post("/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var request LoginRequest
		if err := platform.DecodeAndValidate(w, r, &request); err != nil {
			platform.WriteError(w, err)
			return
		}
		response, err := service.Login(r.Context(), request)
		if err != nil {
			platform.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, http.StatusOK, response)
	})
	router.With(issuer.Authenticate).Get("/auth/me", func(w http.ResponseWriter, r *http.Request) {
		principal, _ := PrincipalFrom(r.Context())
		platform.WriteJSON(w, http.StatusOK, map[string]User{"user": {
			ID: principal.UserID, Role: principal.Role, ProfileID: principal.ProfileID,
		}})
	})
	router.With(issuer.Authenticate).Get("/ping-auth", func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	router.With(issuer.Authenticate, RequireRole("admin")).Get("/admin/ping", func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return router
}
