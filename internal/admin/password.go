package admin

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
)

// passwordPath is the one endpoint an account may reach while it is required to
// change its password, besides logout.
const passwordPath = "/admin/api/password"

// allowedDuringForcedChange lists the paths a forced-change account may reach.
//
// It is an allowlist of five, not a denylist of everything else: a new admin route
// added later must be *deliberately* opened to a half-configured account, and the
// default has to be "refused".
//
// The two that look redundant are not. /status is what the console polls to stay
// live, and /session is how it learns that it must show the password page at all —
// without the second, a forced-change account would be bounced off the very
// endpoint that explains why, and the console would fall back to its login form with
// no explanation. Each was added when a caller turned out to need it, which is the
// only honest reason to add a line here.
var allowedDuringForcedChange = map[string]bool{
	passwordPath:         true,
	"/admin/api/logout":  true,
	"/admin/api/login":   true,
	"/admin/api/status":  true, // the console reads it to know it must change
	"/admin/api/session": true, // ...and this is how it asks, in one round trip
}

// forcedChangeRefused explains a 403 without saying which account or why beyond the
// obvious. It must not include the route: telling a caller which paths are open
// turns the gate into a map.
const forcedChangeRefused = "this account must set its own password before using the management surface"

// handlePasswordChange is the self-service password change (FR-14.3).
//
// It requires the current password even though the caller already has a session:
// a session can be a leftover from a shared machine, and a password change is
// exactly the operation that must not be available to whoever found the machine
// logged in.
//
// Changing the password bumps the account's session epoch, so the session making
// the request dies too. That is deliberate — the client re-logs in with the new
// password, and no cookie issued under the old one survives.
func (s *Server) handlePasswordChange(adminAuth *auth.AdminAuth) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Accounts == nil {
			writeError(w, http.StatusServiceUnavailable, "accounts_unavailable",
				"the account directory is not loaded")
			return
		}
		p, ok := adminAuth.SessionPrincipal(r)
		if !ok || p.UserID == "" {
			// A token session has no account to change a password for. The token is
			// the emergency channel and its own rotation is out of scope here.
			writeError(w, http.StatusBadRequest, "no_account",
				"this session is not an account session; there is no password to change")
			return
		}
		user, err := s.Accounts.GetByID(p.UserID)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "unknown account")
			return
		}

		var req struct {
			Current string `json:"current_password"`
			New     string `json:"new_password"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			return
		}

		switch err := s.Accounts.ChangePassword(user.Username, req.Current, req.New); {
		case err == account.ErrPasswordMismatch:
			// Deliberately the same shape as a policy rejection would be, minus the
			// detail: the current password being wrong is not something a caller can
			// act on differently from a rejected new one, and this endpoint is only
			// reachable with a valid session.
			s.logger().Warn("password change refused", "user", user.Username, "err", err)
			writeError(w, http.StatusUnauthorized, "password_change_failed",
				"the current password is not correct")
			return
		case err != nil:
			s.logger().Warn("password change refused", "user", user.Username, "err", err)
			writeError(w, http.StatusBadRequest, "password_rejected", passwordRejectionReason(err))
			return
		}

		// Persist before answering. A password change that is only in memory is a
		// trap: it works until the next restart, then silently reverts, and the
		// operator who "just changed it" is locked out with no obvious cause. The
		// same reasoning as refusing to start when a bootstrapped password cannot be
		// written.
		if err := s.Accounts.Save(); err != nil {
			s.logger().Error("password changed in memory but could not be persisted",
				"user", user.Username, "err", err)
			writeError(w, http.StatusInternalServerError, "persist_failed",
				"the password was changed but could not be written to disk; try again")
			return
		}

		s.logger().Info("password changed", "user", user.Username, "self_service", true)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			// The client must log in again: this session's epoch is now stale.
			"reauthenticate": true,
		})
	}
}

// passwordRejectionReason turns a policy error into something a person can act on
// without leaking the policy's internals.
func passwordRejectionReason(err error) string {
	if strings.Contains(err.Error(), "at least") {
		return "the new password is too short"
	}
	if strings.Contains(err.Error(), "predictable") {
		return "the new password is too predictable"
	}
	return "the new password was rejected"
}

// gateForcedChange refuses everything except the two endpoints an account may use
// while it must change its password.
//
// It runs after authentication and after the account check, so it only ever sees a
// principal that is already valid — it is a configuration gate, not a security
// boundary on its own.
func (s *Server) gateForcedChange(p auth.Principal, r *http.Request) bool {
	if p.UserID == "" || s.Accounts == nil {
		return false
	}
	if !s.Accounts.NeedsPasswordChange(p.UserID) {
		return false
	}
	if allowedDuringForcedChange[r.URL.Path] {
		return false
	}
	return true
}

// throttleAllowed reports whether a login attempt may proceed, and answers 429 when
// it may not (FR-14.5).
//
// The response is 429 with a Retry-After, not 401. That is the honest HTTP semantic
// — the request was understood and refused for a reason the client can act on — and
// it leaks nothing: the message says the attempts are being slowed, not whether the
// account exists, and the same answer comes back for every username.
func (s *Server) throttleAllowed(w http.ResponseWriter, r *http.Request, username, clientIP string) bool {
	if s.Throttle == nil {
		return true
	}
	allowed, wait := s.Throttle.Check(username, clientIP)
	if allowed {
		return true
	}
	seconds := int(wait.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	s.logger().Info("login attempt throttled",
		"remote", clientIP, "wait", wait.Round(time.Millisecond))
	writeError(w, http.StatusTooManyRequests, "login_throttled",
		"too many failed login attempts; try again later")
	return false
}
