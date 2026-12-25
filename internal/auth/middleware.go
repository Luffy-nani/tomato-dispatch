package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
)

type Principal struct {
	UserID    string
	Role      string
	ProfileID string
}

type principalContextKey struct{}

func PrincipalFrom(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	return principal, ok
}

func (i *TokenIssuer) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		parts := strings.Fields(header)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			platform.WriteError(w, platform.Unauthenticated())
			return
		}
		claims, err := i.Parse(parts[1])
		if err != nil || claims.Subject == "" || claims.Role == "" {
			platform.WriteError(w, platform.Unauthenticated())
			return
		}
		principal := Principal{UserID: claims.Subject, Role: claims.Role, ProfileID: claims.ProfileID}
		ctx := context.WithValue(r.Context(), principalContextKey{}, principal)
		ctx = platform.WithRateLimitIdentity(ctx, principal.UserID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (i *TokenIssuer) AuthenticateRateLimited(limiter *platform.RateLimiter, class string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return i.Authenticate(limiter.Middleware(class)(next))
	}
}

func RequireRole(roles ...string) func(http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		allowed[role] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := PrincipalFrom(r.Context())
			if !ok {
				platform.WriteError(w, platform.Unauthenticated())
				return
			}
			if _, ok := allowed[principal.Role]; !ok {
				platform.WriteError(w, platform.Forbidden())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
