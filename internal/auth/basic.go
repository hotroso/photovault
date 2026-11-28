package auth

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/hotroso/photovault/internal/store"
)

// Verifier validates Nextcloud app passwords stored in Redis.
type Verifier struct {
	redis *store.Redis
	user  string
}

// NewVerifier creates a Verifier backed by Redis for the configured single user.
func NewVerifier(r *store.Redis, user string) *Verifier {
	return &Verifier{redis: r, user: user}
}

// RequireBasicAuth wraps a WebDAV handler and allows only requests bearing a
// valid Basic Auth app password (issued via Login Flow v2 or getapppassword).
func (v *Verifier) RequireBasicAuth(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok {
			unauthorized(w)
			return
		}
		if !v.valid(r.Context(), user, pass) {
			logger.Warn("rejected WebDAV request: invalid credentials", "user", user, "path", r.URL.Path)
			unauthorized(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// valid reports whether (user, pass) matches an active app password.
func (v *Verifier) valid(ctx context.Context, user, pass string) bool {
	if user != v.user {
		return false
	}
	loginName, ok, err := v.redis.CheckAppPassword(ctx, pass)
	if err != nil || !ok {
		return false
	}
	return loginName == v.user
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Nextcloud"`)
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}
