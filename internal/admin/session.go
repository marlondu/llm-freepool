package admin

import (
	"crypto/subtle"
	"net/http"
	"time"

	"llm-api-gateway/internal/auth"
)

// handleLogin exchanges the admin token for a session cookie (FR-9.5).
//
// The token may come as a bearer credential or in the body, so both scripts and
// the console can use it. The cookie is HttpOnly and SameSite=Strict, and every
// write request still needs the CSRF header (FR-10.7).
func (s *Server) handleLogin(adminAuth *auth.AdminAuth) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !adminAuth.Enabled() {
			writeError(w, http.StatusServiceUnavailable, "admin_disabled",
				"the admin token is not configured; set GW_ADMIN_TOKEN to enable the console")
			return
		}

		presented := adminTokenFromRequest(r)
		if presented == "" {
			writeError(w, http.StatusUnauthorized, "missing_token", "provide the admin token")
			return
		}
		if subtle.ConstantTimeCompare([]byte(presented), []byte(adminAuth.Token)) != 1 {
			s.logger().Warn("failed console login", "remote", r.RemoteAddr)
			writeError(w, http.StatusUnauthorized, "invalid_token", "invalid admin token")
			return
		}

		token, err := adminAuth.Sessions.Issue(s.clock())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "session_failed", err.Error())
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     auth.SessionCookie,
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
			Expires:  s.clock().Add(adminAuth.Sessions.TTL()),
		})
		s.logger().Info("console login", "remote", r.RemoteAddr)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"expires_in": int(adminAuth.Sessions.TTL() / time.Second),
		})
	}
}

// handleLogout clears the session cookie.
func (s *Server) handleLogout(adminAuth *auth.AdminAuth) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:     auth.SessionCookie,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
			MaxAge:   -1,
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// adminTokenFromRequest reads the token from the Authorization header, x-api-key,
// or a JSON body field.
func adminTokenFromRequest(r *http.Request) string {
	if v := auth.ClientKey(r); v != "" {
		return v
	}
	if r.Body == nil {
		return ""
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(nopWriter{}, r, &body); err != nil {
		return ""
	}
	return body.Token
}

// nopWriter lets decodeJSON run without a real ResponseWriter.
type nopWriter struct{}

func (nopWriter) Header() http.Header         { return http.Header{} }
func (nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (nopWriter) WriteHeader(int)             {}
