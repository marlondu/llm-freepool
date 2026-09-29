package admin

import (
	"net/http"
	"sort"

	"llm-api-gateway/internal/account"
)

// handleSession reports who the caller is and what it may do (FR-14.12).
//
// The console needs both, and it needs them from the server rather than from a
// table written in JavaScript. The alternative — a role comparison in app.js — is a
// second copy of the permission matrix that nobody updates when the matrix changes,
// and its failure mode is quiet: a control stays visible, every click answers 403,
// and the operator concludes the gateway is broken. Asking instead means the
// matrix stays the single place a permission is written down, and a role granted a
// new capability gets the matching control with no console change at all.
//
// The capability list is the same map the guard consults, so "what the console
// shows" and "what the server allows" cannot come apart.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	p, ok := s.sessionPrincipal(r)
	if !ok {
		// Unreachable through the guard, which authenticates first. Answering with
		// the anonymous shape rather than a panic keeps a wiring mistake readable.
		writeError(w, http.StatusUnauthorized, "unauthorized", "no session")
		return
	}
	role := s.effectiveRole(p)
	username := p.Username
	mustChange := false
	if p.UserID != "" && s.Accounts != nil {
		// The username is not in the session payload on purpose (T8): the cookie
		// carries an opaque id and no PII, and the directory is in reach here.
		if user, err := s.Accounts.GetByID(p.UserID); err == nil {
			username = user.Username
			mustChange = user.MustChangePassword
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username": username,
		"role":     role,
		// TokenSession distinguishes the break-glass credential from an account. The
		// console shows a hint rather than pretending it knows who is at the keyboard,
		// because with a token there is nobody to name.
		"token_session":        p.Token,
		"must_change_password": mustChange,
		"capabilities":         sortedCapabilities(role),
	})
}

// sortedCapabilities lists a role's capabilities in a stable order.
//
// Stable so the console's own re-renders do not produce a different array each
// poll, which would make a diff of two responses useless when somebody is trying to
// work out why a control appeared.
func sortedCapabilities(role account.Role) []string {
	set := CapabilitiesFor(role)
	out := make([]string, 0, len(set))
	for c, allowed := range set {
		if allowed {
			out = append(out, string(c))
		}
	}
	sort.Strings(out)
	return out
}
