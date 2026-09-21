package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SessionCookie is the console's session cookie name.
const SessionCookie = "gw_session"

// SessionTTL is how long a console login lasts.
const SessionTTL = 12 * time.Hour

// ErrBadSession means a session cookie is missing, malformed, or expired.
var ErrBadSession = errors.New("auth: invalid or expired session")

// Sessions issues and verifies HMAC-signed session cookies (FR-9.5).
//
// The payload carries only an expiry and a nonce: everything else lives in the
// admin request, so a stolen cookie grants console access but no credentials.
type Sessions struct {
	secret []byte
	ttl    time.Duration
}

// NewSessions builds a signer. A short secret is stretched with SHA-256 so any
// admin token length yields a full-length HMAC key.
func NewSessions(secret string, ttl time.Duration) *Sessions {
	sum := sha256.Sum256([]byte("gw-session-v1:" + secret))
	if ttl <= 0 {
		ttl = SessionTTL
	}
	return &Sessions{secret: sum[:], ttl: ttl}
}

// TTL reports the session lifetime.
func (s *Sessions) TTL() time.Duration { return s.ttl }

// Issue returns a signed cookie value valid for the configured TTL.
func (s *Sessions) Issue(now time.Time) (string, error) {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	payload := strconv.FormatInt(now.Add(s.ttl).Unix(), 10) + "." + hex.EncodeToString(nonce)
	return payload + "." + s.sign(payload), nil
}

// Verify checks a cookie value's signature and expiry.
func (s *Sessions) Verify(value string, now time.Time) error {
	if value == "" {
		return ErrBadSession
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return ErrBadSession
	}
	payload := parts[0] + "." + parts[1]
	if !hmac.Equal([]byte(parts[2]), []byte(s.sign(payload))) {
		return ErrBadSession
	}
	expiry, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return ErrBadSession
	}
	if now.Unix() > expiry {
		return ErrBadSession
	}
	return nil
}

func (s *Sessions) sign(payload string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// AdminAuth guards the management surface (FR-10.7).
type AdminAuth struct {
	// Token is the static admin token, normally read from an environment
	// variable. An empty token disables the management surface entirely.
	Token    string
	Sessions *Sessions
}

// NewAdminAuth builds the guard. A blank token leaves admin routes closed.
func NewAdminAuth(token string) *AdminAuth {
	return &AdminAuth{Token: token, Sessions: NewSessions(token, SessionTTL)}
}

// Enabled reports whether the management surface can be used at all.
func (a *AdminAuth) Enabled() bool { return a.Token != "" }

// Authorized reports whether a request may reach an admin handler.
//
// It accepts the static token as a bearer credential (for scripts) or a valid
// session cookie plus the CSRF header (for the console, FR-10.7).
func (a *AdminAuth) Authorized(r *http.Request, now time.Time, write bool) error {
	if !a.Enabled() {
		return errors.New("auth: admin surface is disabled (no admin token configured)")
	}
	if bearer := bearerToken(r); bearer != "" {
		if hmac.Equal([]byte(bearer), []byte(a.Token)) {
			if write && !csrfHeaderPresent(r) {
				return errors.New("auth: missing CSRF header on a write request")
			}
			return nil
		}
		return errors.New("auth: invalid admin token")
	}

	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		return ErrBadSession
	}
	if err := a.Sessions.Verify(cookie.Value, now); err != nil {
		return err
	}
	if write && !csrfHeaderPresent(r) {
		return errors.New("auth: missing CSRF header on a write request")
	}
	return nil
}

// CSRFHeader must be present on state-changing admin requests, which stops
// cross-site form posts from riding the session cookie.
const CSRFHeader = "X-Gateway-CSRF"

func csrfHeaderPresent(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get(CSRFHeader), "1") || r.Header.Get(CSRFHeader) != ""
}

// bearerToken extracts a bearer credential from either header style.
func bearerToken(r *http.Request) string {
	if v := r.Header.Get("Authorization"); v != "" {
		if after, ok := strings.CutPrefix(v, "Bearer "); ok {
			return strings.TrimSpace(after)
		}
	}
	// Anthropic-style clients use x-api-key.
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// ClientKey returns the presented client credential, if any.
func ClientKey(r *http.Request) string { return bearerToken(r) }
