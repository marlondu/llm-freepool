package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// ctxKey carries the authenticated client key.
type ctxKey struct{}

// WithKey stores the authenticated key on a request context.
func WithKey(ctx context.Context, k *Key) context.Context {
	return context.WithValue(ctx, ctxKey{}, k)
}

// KeyFrom returns the authenticated key, if the request presented one.
func KeyFrom(ctx context.Context) (*Key, bool) {
	k, ok := ctx.Value(ctxKey{}).(*Key)
	return k, ok
}

// Guard authenticates client requests against the key store (FR-10.1).
type Guard struct {
	Store *Store

	// Required enforces a valid key on protected routes. When false the
	// gateway still applies a key's limits if one is presented.
	Required bool

	// PublicPaths are served without authentication (/healthz, /readyz,
	// /metrics). They must not expose spendable capability.
	PublicPaths map[string]bool

	// Refresh, when set, is called once before rejecting an unrecognized
	// credential, and the credential is then retried.
	//
	// It exists so a key created by a separate process (the CLI writing
	// state/keys.json) works on the next request instead of whenever the
	// polling reload happens to fire: "create a key, call the gateway" is the
	// documented first-run flow, and a spurious 401 there looks like a broken
	// credential. It must be cheap and idempotent; the gateway passes its
	// mtime-checked key reloader.
	Refresh func()

	Now func() time.Time
}

// NewGuard builds a guard.
func NewGuard(store *Store, required bool) *Guard {
	return &Guard{
		Store:       store,
		Required:    required,
		PublicPaths: map[string]bool{"/healthz": true, "/readyz": true, "/metrics": true},
	}
}

func (g *Guard) clock() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Middleware wraps the API handlers.
func (g *Guard) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.PublicPaths[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}

		secret := ClientKey(r)
		if secret == "" {
			if !g.Required {
				next.ServeHTTP(w, r)
				return
			}
			// Branch on the protocol so each client gets its own error shape.
			if strings.HasPrefix(r.URL.Path, "/v1/messages") {
				writeAnthropicAuthError(w, http.StatusUnauthorized,
					"missing api key: send it as 'x-api-key' or 'Authorization: Bearer <key>'")
				return
			}
			writeOpenAIAuthError(w, http.StatusUnauthorized, "missing_api_key",
				"missing api key: send it as 'Authorization: Bearer <key>'")
			return
		}

		key, err := g.Store.Authenticate(secret)
		if err != nil && g.Refresh != nil {
			// The keys file may have changed since the last poll.
			g.Refresh()
			key, err = g.Store.Authenticate(secret)
		}
		if err != nil {
			status := http.StatusUnauthorized
			code := "invalid_api_key"
			if err == ErrKeyDisabled || err == ErrKeyExpired {
				status = http.StatusForbidden
				code = "api_key_forbidden"
			}
			writeKeyError(w, r, status, code, err.Error())
			return
		}
		if err := g.Store.Limit(key); err != nil {
			w.Header().Set("Retry-After", "60")
			writeKeyError(w, r, http.StatusTooManyRequests, "rate_limit_exceeded",
				"this api key exceeded its request rate")
			return
		}
		if g.Store.OverQuota(key, g.clock()) {
			writeKeyError(w, r, http.StatusTooManyRequests, "token_budget_exceeded",
				"this api key has spent its daily token budget")
			return
		}

		next.ServeHTTP(w, r.WithContext(WithKey(r.Context(), key)))
	})
}

func writeKeyError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		writeAnthropicAuthError(w, status, message)
		return
	}
	writeOpenAIAuthError(w, status, code, message)
}

func writeOpenAIAuthError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "authentication_error",
			"code":    code,
		},
	})
}

func writeAnthropicAuthError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "authentication_error",
			"message": message,
		},
	})
}
