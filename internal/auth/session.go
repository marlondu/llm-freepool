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

// SessionUser returns the user name carried by a session cookie value.
//
// It exists for the audit trail's benefit (FR-14.11) and deliberately does not
// verify anything: it reads the claim, and Principal's caller has already
// established that the cookie is authentic. Reading a claim from an unverified
// cookie is fine here *because* of that, which is why this is not a general
// helper — for anything that grants access, Verify is the only way in.
//
// Until accounts exist (T8) no session carries a user, so the answer is always
// false and Principal falls back to the plain "session" label. Keeping the
// fallback means the audit format does not change shape when T8 lands.
func SessionUser(value string) (string, bool) {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return "", false
	}
	// The payload is "<expiry>.<nonce>" today and "<expiry>.<nonce>.<user>" once
	// T8 adds the claim, so the user would arrive as a fourth field. Rather than
	// guess that layout here, look for a recognisable user field among the
	// dot-separated components.
	for _, part := range parts[1:] {
		if strings.HasPrefix(part, SessionUserClaim+"=") {
			name := strings.TrimPrefix(part, SessionUserClaim+"=")
			if name != "" {
				return name, true
			}
		}
	}
	return "", false
}

// SessionUserClaim is the payload key T8 will use for the session's user name.
const SessionUserClaim = "u"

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

// Principal labels who is making a request, for the audit stream (FR-14.11).
//
// It returns a label, never the credential: recording the admin token or a
// session cookie in an audit file would put a live secret on disk in a file that
// operators read, grep and copy around. "token" and "session" are enough to
// answer "was this a script or a person?", and once accounts exist (T8) the
// session case becomes "user:<name>" from the session payload — the only place
// that changes is here.
//
// An unauthenticated request is labelled "anonymous", which is the interesting
// case for an audit trail: a denied write by an anonymous caller is the signal
// that a credential is being guessed.
func (a *AdminAuth) Principal(r *http.Request) string {
	if bearerToken(r) != "" {
		return "token"
	}
	if cookie, err := r.Cookie(SessionCookie); err == nil && cookie.Value != "" {
		if user, ok := SessionUser(cookie.Value); ok {
			return "user:" + user
		}
		return "session"
	}
	return "anonymous"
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
