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

// Principal is who a session belongs to (FR-14.4).
//
// It carries the account's id and role, never its username. The cookie is a bearer
// credential — whoever holds it has the session — so keeping personally
// identifying data out of it costs nothing (the username is one store lookup away
// where it is actually needed) and means a cookie captured off a plaintext
// connection identifies a role rather than a person.
//
// Role here is a *claim made at login*, not authority. The role in a cookie can be
// stale the moment an administrator demotes someone, so the admin surface
// re-checks the account before honouring it; that check is what makes a demotion
// or a disable take effect on the next request rather than at the next login
// (FR-14.9, FR-14.10).
type Principal struct {
	// UserID is the account's stable id, empty for a token session.
	UserID string
	// Role is the role the session was issued with.
	Role string
	// Token marks a session issued against the static admin token rather than an
	// account. Such a session has no UserID and is not subject to account state
	// (FR-14.13).
	Token bool
	// Username is filled in by the caller that had the account store to resolve
	// the id. It is never read from a cookie; it exists so the audit stream can
	// record a name instead of a hash.
	Username string
	// Epoch is the account's session epoch at the moment the session was issued.
	//
	// A signed cookie cannot be forged, which is the usual objection to stateless
	// sessions: it also means one cannot be *revoked*. Carrying the epoch makes it
	// revocable in one comparison — changing a password bumps the account's epoch
	// and every session issued under the old one stops working, without a server-side
	// session store to consult (FR-14.10). A token session has no epoch and is not
	// checked against one.
	Epoch int
}

// Anonymous is a principal for a request with no session.
var Anonymous = Principal{}

// Named is a principal carrying a username. It exists for the audit stream, which
// wants to record who rather than which id.
func (p Principal) Named(username string) Principal {
	p.Username = username
	return p
}

// Username is the resolved account name, filled in by the caller that had the
// store to resolve it. It is never read from a cookie.
func (p Principal) String() string {
	switch {
	case p.UserID != "" && p.Username != "":
		return "user:" + p.Username
	case p.UserID != "":
		return "user:" + p.UserID
	case p.Token:
		return "token"
	default:
		return "anonymous"
	}
}

// Sessions issues and verifies HMAC-signed session cookies (FR-9.5, FR-14.4).
//
// The payload carries an expiry, a nonce and — for an account login — the account
// id and role. Nothing else: no credential and no username, so a stolen cookie
// grants console access but no secrets.
//
// Two payload shapes exist and both verify:
//
//	<expiry>.<nonce>.<signature>                          token session
//	<expiry>.<nonce>.<userID>.<role>.<sig>                account session, no epoch
//	<expiry>.<nonce>.<userID>.<role>.<epoch>.<signature>  account session
//
// The shorter shapes are still accepted. The three-part one is the pre-T8 format,
// and keeping it means upgrading does not log every open console out — FR-14.13
// requires the token channel to keep working unchanged, and a cookie whose lifetime
// silently changed under it would be a change in disguise. The five-part one is the
// brief T8 shape; it is accepted with epoch 0, which is correct for an account whose
// epoch has never been bumped.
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

// Issue returns a signed token-session cookie valid for the configured TTL.
func (s *Sessions) Issue(now time.Time) (string, error) {
	return s.IssueFor(now, Principal{Token: true})
}

// IssueFor returns a signed cookie value for a principal.
//
// A principal with no user id produces the short (token) shape, so the two call
// sites stay honest: an account login cannot accidentally produce a session the
// account system cannot revoke.
func (s *Sessions) IssueFor(now time.Time, p Principal) (string, error) {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	parts := []string{
		strconv.FormatInt(now.Add(s.ttl).Unix(), 10),
		hex.EncodeToString(nonce),
	}
	if p.UserID != "" {
		if p.Role == "" {
			// A session with an id and no role would authorise nothing and confuse
			// every later reader. Refusing to mint it is cheaper than debugging it.
			return "", errors.New("auth: an account session needs a role")
		}
		parts = append(parts, p.UserID, p.Role, strconv.Itoa(p.Epoch))
	}
	payload := strings.Join(parts, ".")
	return payload + "." + s.sign(payload), nil
}

// Verify checks a cookie value's signature and expiry.
func (s *Sessions) Verify(value string, now time.Time) error {
	_, err := s.Parse(value, now)
	return err
}

// Parse verifies a cookie value and reports who it belongs to.
//
// The signature covers every field before the last dot, so neither the role nor the
// user id can be edited without invalidating the cookie. That is the whole security
// argument for putting them in the payload at all: an unsigned role would be a
// suggestion, and a role signed at login is at least a claim the server made.
//
// Every failure is ErrBadSession. Distinguishing "expired" from "forged" here would
// tell an attacker holding a stolen cookie whether it is worth replaying, and the
// caller has nothing useful to do differently.
func (s *Sessions) Parse(value string, now time.Time) (Principal, error) {
	if value == "" {
		return Anonymous, ErrBadSession
	}
	parts := strings.Split(value, ".")
	// 3 parts: expiry, nonce, signature. 5: expiry, nonce, user id, role, signature.
	var signed, sig string
	var p Principal
	switch len(parts) {
	case 3:
		signed = strings.Join(parts[:2], ".")
		sig = parts[2]
		p = Principal{Token: true}
	case 5, 6:
		fields := 4
		if len(parts) == 6 {
			fields = 5
		}
		signed = strings.Join(parts[:fields], ".")
		sig = parts[fields]
		if parts[2] == "" || parts[3] == "" {
			return Anonymous, ErrBadSession
		}
		p = Principal{UserID: parts[2], Role: parts[3]}
		if len(parts) == 6 {
			epoch, err := strconv.Atoi(parts[4])
			if err != nil || epoch < 0 {
				return Anonymous, ErrBadSession
			}
			p.Epoch = epoch
		}
	default:
		return Anonymous, ErrBadSession
	}
	if !hmac.Equal([]byte(sig), []byte(s.sign(signed))) {
		return Anonymous, ErrBadSession
	}
	expiry, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return Anonymous, ErrBadSession
	}
	if now.Unix() > expiry {
		return Anonymous, ErrBadSession
	}
	return p, nil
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

// SessionPrincipal reports who a request's session belongs to, and whether it had
// one at all.
//
// A bearer credential is reported as a token session without consulting the
// payload: a wrong token is still a token as far as this function is concerned, and
// that is exactly what makes the pair of audit records worth having — the server
// genuinely cannot tell a guessed token from the real one.
func (a *AdminAuth) SessionPrincipal(r *http.Request) (Principal, bool) {
	if bearerToken(r) != "" {
		return Principal{Token: true}, true
	}
	cookie, err := r.Cookie(SessionCookie)
	if err != nil || cookie.Value == "" {
		return Anonymous, false
	}
	p, err := a.Sessions.Parse(cookie.Value, time.Now())
	if err != nil {
		return Anonymous, false
	}
	return p, true
}

// Principal labels who is making a request, for the audit stream (FR-14.11).
//
// It returns a label, never the credential: recording the admin token or a session
// cookie in an audit file would put a live secret on disk in a file that operators
// read, grep and copy around.
//
// An unauthenticated request is labelled "anonymous", which is the interesting
// case for an audit trail: a denied write by an anonymous caller is the signal that
// a credential is being guessed.
func (a *AdminAuth) Principal(r *http.Request) string {
	if p, ok := a.SessionPrincipal(r); ok {
		return p.String()
	}
	return Anonymous.String()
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
