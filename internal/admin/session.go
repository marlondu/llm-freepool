package admin

import (
	"crypto/subtle"
	"net/http"
	"time"

	"llm-api-gateway/internal/auth"
)

// loginRequest is the body of POST /admin/api/login. Two channels share one
// endpoint: {token} for scripts and for the moments an account cannot be used, and
// {username, password} for people (FR-14.4).
type loginRequest struct {
	Token    string `json:"token"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// handleLogin exchanges a credential for a session cookie (FR-9.5, FR-14.4).
//
// The token may also come as a bearer credential, so both scripts and the console
// can use it. The cookie is HttpOnly and SameSite=Strict, and every write request
// still needs the CSRF header (FR-10.7).
//
// Which channel was used decides the shape of the session, not the security level:
// a token session has no account behind it and is therefore not subject to account
// state, which is what keeps the token channel working as the emergency path
// (FR-14.13). A password session carries the account id and role, so a disable or a
// demotion takes effect on the next request rather than at the next login.
func (s *Server) handleLogin(adminAuth *auth.AdminAuth) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !adminAuth.Enabled() {
			writeError(w, http.StatusServiceUnavailable, "admin_disabled",
				"the admin token is not configured; set GW_ADMIN_TOKEN to enable the console")
			return
		}

		var req loginRequest
		haveBody := decodeJSON(nopWriter{}, r, &req) == nil
		presented := adminTokenFromRequest(r)

		switch {
		case presented != "" || (haveBody && req.Token != ""):
			s.loginWithToken(w, r, adminAuth, presented, req.Token)
		case haveBody && req.Username != "":
			s.loginWithPassword(w, r, adminAuth, req.Username, req.Password)
		default:
			// Nothing was offered. This is the one case where saying so is safe and
			// useful: it tells a misconfigured client it sent the wrong shape, and it
			// reveals nothing about any account.
			writeError(w, http.StatusUnauthorized, "missing_credentials",
				"provide the admin token, or a username and password")
		}
	}
}

// loginWithToken is the pre-existing channel, unchanged in behaviour and in its
// error codes (FR-14.13). Scripts may match on them, so they are not unified with
// the password channel's.
func (s *Server) loginWithToken(w http.ResponseWriter, r *http.Request, adminAuth *auth.AdminAuth, presented, fromBody string) {
	if presented == "" {
		presented = fromBody
	}
	if presented == "" {
		writeError(w, http.StatusUnauthorized, "missing_token", "provide the admin token")
		return
	}
	if subtle.ConstantTimeCompare([]byte(presented), []byte(adminAuth.Token)) != 1 {
		s.logger().Warn("failed console login", "remote", r.RemoteAddr, "channel", "token")
		writeError(w, http.StatusUnauthorized, "invalid_token", "invalid admin token")
		return
	}
	s.issueSession(w, r, adminAuth, auth.Principal{Token: true}, "token")
}

// loginWithPassword is the account channel.
//
// Every failure — unknown user, wrong password, disabled account, empty password —
// produces the same status, code and message (FR-14.4). The account store already
// answers all of them with one error and spends the same CPU on each; this function
// must not add a distinction back.
func (s *Server) loginWithPassword(w http.ResponseWriter, r *http.Request, adminAuth *auth.AdminAuth, username, password string) {
	clientIP := clientIP(r)

	// The backoff check comes *before* the credential is verified (FR-14.5). That
	// ordering is the whole point: a verification costs a 210,000-iteration
	// derivation, about 24 ms measured here, so a limiter that ran afterwards would
	// limit nothing that costs anything — it would only add a response.
	if !s.throttleAllowed(w, r, username, clientIP) {
		return
	}

	reject := func() {
		// The log records that a login failed, and deliberately not with what: a
		// username would turn the journal into a list of names to attack.
		s.logger().Warn("failed console login", "remote", clientIP, "channel", "password")
		// Count the failure. What the next attempt has to wait for is logged once
		// the backoff actually starts, so the journal shows the escalation rather
		// than every attempt.
		if wait := s.Throttle.Fail(username, clientIP); wait > 0 {
			s.logger().Warn("login throttled", "remote", clientIP, "wait", wait.Round(time.Millisecond))
		}
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
	}

	if s.Accounts == nil {
		// No directory loaded. Refusing is the safe direction: a deployment that
		// cannot see its accounts must not accept account logins on the word of the
		// cookie alone.
		s.logger().Error("password login attempted with no account directory loaded")
		reject()
		return
	}
	user, err := s.Accounts.Verify(username, password)
	if err != nil {
		reject()
		return
	}
	// A success clears this account's counter, so a person who mistyped a few times
	// and then got it right does not leave a live countdown behind.
	s.Throttle.Success(user.Username, clientIP)

	if err := s.Accounts.MarkLogin(user.Username); err != nil {
		// A failure to record the login time is not a reason to refuse a login the
		// credentials just proved: the alternative is locking a legitimate user out
		// over a bookkeeping write.
		s.logger().Warn("could not record the login time", "user", user.Username, "err", err)
	}
	// The epoch travels with the session. Leaving it at zero would mint a session
	// that is stale the moment the account has ever changed its password — which is
	// every account, after its first change.
	s.issueSession(w, r, adminAuth, auth.Principal{
		UserID: user.ID,
		Role:   string(user.Role),
		Epoch:  user.SessionEpoch,
	}, "password")
}

// issueSession mints the cookie and reports the login.
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, adminAuth *auth.AdminAuth, p auth.Principal, channel string) {
	token, err := adminAuth.Sessions.IssueFor(s.clock(), p)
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
	fields := []any{"remote", clientIP(r), "channel", channel}
	if p.UserID != "" {
		// The audit stream records the label, so a login is attributable to a
		// person rather than to whoever held the token.
		name := p.UserID
		if u, err := s.Accounts.GetByID(p.UserID); err == nil {
			name = u.Username
		}
		fields = append(fields, "user", name, "role", p.Role)
	}
	s.logger().Info("console login", fields...)
	body := map[string]any{
		"ok":         true,
		"expires_in": int(adminAuth.Sessions.TTL() / time.Second),
		"channel":    channel,
	}
	if p.UserID != "" {
		body["user_id"] = p.UserID
		// The role is reported so the console can decide what to render, but it is
		// not authority: the server re-checks the account on every request.
		body["role"] = p.Role
	}
	writeJSON(w, http.StatusOK, body)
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
	var body loginRequest
	if err := decodeJSON(nopWriter{}, r, &body); err != nil {
		return ""
	}
	return body.Token
}

// accountUsable reports whether a session principal may still act.
//
// The cookie's own claims are not enough: a role is a statement about the moment of
// login, and an administrator can demote or disable an account afterwards. The
// epoch check adds the other half — a password change bumps the account's epoch, so
// sessions issued under the old password stop working without a server-side session
// store (FR-14.9, FR-14.10).
//
// A token session is always usable: it has no account, and FR-14.13 requires that
// channel to keep working even when every account is disabled.
func (s *Server) accountUsable(p auth.Principal) error {
	if p.Token || p.UserID == "" || s.Accounts == nil {
		return nil
	}
	return s.Accounts.Usable(p.UserID, p.Epoch)
}

// nopWriter lets decodeJSON run without a real ResponseWriter: the login body is
// read to decide which channel to use, and the body may be read again by the
// channel that consumes it.
type nopWriter struct{}

func (nopWriter) Header() http.Header         { return http.Header{} }
func (nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (nopWriter) WriteHeader(int)             {}
