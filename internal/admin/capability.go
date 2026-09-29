package admin

import (
	"net/http"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
)

// Capability names one thing a caller is allowed to do (FR-14.6).
//
// The requirement for the design is worth restating because it is what keeps this
// from turning into the third role enum later: *a new permission is a capability,
// not a role*. Adding something `user` should be able to do means adding a
// capability to that role's set — the two roles stay, and the matrix keeps
// describing reality.
//
// Capability names are not secrets. They appear in a 403 body because the console
// needs to know what to hide, and an attacker who learns that a route needs
// "sources:edit" has learned nothing they could not see by calling the route.
type Capability string

// The capabilities. The prefixes are noun:verb, so a new verb on the same noun
// reads as the sibling it is.
const (
	// CapSelfService is what a caller may do to its own session: log out, read the
	// status page it needs to decide what to render, change its own password. It is
	// granted to both roles, and it exists so the three session-lifecycle routes do
	// not each have to be special-cased — a route that is about "your own account"
	// has nothing to do with the matrix's rows about other people's data.
	CapSelfService Capability = "session:self"

	// Reads both roles have.
	CapViewPool    Capability = "pool:read"
	CapViewSources Capability = "sources:read"
	CapViewTasks   Capability = "tasks:read"

	// Reads only administrators have.
	CapViewEvents   Capability = "events:read"
	CapViewRequests Capability = "requests:read"
	CapManageKeys   Capability = "keys:manage"

	// Writes only administrators have.
	CapEditSources Capability = "sources:edit"
	CapEditPool    Capability = "pool:edit"
	CapEditPolicy  Capability = "policy:edit"
	CapRunTasks    Capability = "tasks:run"

	// Capabilities T12 and T13 will attach to their new routes. They are declared
	// here so the vocabulary is in one place before the routes exist, and so
	// capabilitiesForRole does not have to grow in two files.
	CapViewUsers  Capability = "users:read"
	CapManageUser Capability = "users:manage"
)

// roleCapabilities is the whole matrix, in one map (FR-14.6, §3.2).
//
// It is the single place a permission decision is written down. A route does not
// know what a role is; a role does not know what a route is; this connects them.
var roleCapabilities = map[account.Role]map[Capability]bool{
	account.RoleAdmin: {
		CapSelfService: true,
		CapViewPool:    true, CapViewSources: true, CapViewTasks: true,
		CapViewEvents: true, CapViewRequests: true, CapManageKeys: true,
		CapEditSources: true, CapEditPool: true, CapEditPolicy: true, CapRunTasks: true,
		CapViewUsers: true, CapManageUser: true,
	},
	account.RoleUser: {
		CapSelfService: true,
		CapViewPool:    true, CapViewSources: true, CapViewTasks: true,
	},
}

// CapabilitiesFor reports what a role may do. Exported so the console's
// capabilities and the tests can read the same source the guard uses.
func CapabilitiesFor(role account.Role) map[Capability]bool {
	out := make(map[Capability]bool, 8)
	for c, allowed := range roleCapabilities[role] {
		out[c] = allowed
	}
	return out
}

// effectiveRole maps a session principal onto the role whose capabilities apply.
//
// A token session is an administrator, deliberately. The token is the break-glass
// channel: it exists for the case where the account system is what is broken — a
// locked-out operator, a corrupt directory, a half-finished migration. If it were
// subject to the same capability table, then losing every account (or demoting the
// last admin by accident) would close the management surface with no way back in
// except editing files on the server. The consequence is that the token is a full
// credential, exactly as FR-14.13 already implies.
func (s *Server) effectiveRole(p auth.Principal) account.Role {
	if p.Token || p.UserID == "" {
		return account.RoleAdmin
	}
	// The store is authoritative over the cookie's claim, for the same reason the
	// account check is: a role signed at login can be minutes out of date.
	if s.Accounts == nil {
		return account.RoleAdmin
	}
	user, err := s.Accounts.GetByID(p.UserID)
	if err != nil {
		// The guard has already established that the account exists and is enabled;
		// reaching here means the directory went away between the two calls. Falling
		// back to the cookie's claim keeps the decision in one place rather than
		// inventing a third answer.
		return account.Role(p.Role)
	}
	return user.Role
}

// hasCapability reports whether a principal may exercise a capability.
func (s *Server) hasCapability(p auth.Principal, need Capability) bool {
	return roleCapabilities[s.effectiveRole(p)][need]
}

// refuseCapability answers 403 for a request whose principal is authenticated but
// not permitted.
//
// 403 and not 401: the caller is who they say they are, they may simply not do this.
// Conflating the two would tell a `user` account that it is a credentials problem and
// send the console looking for a login form that will not help.
func (s *Server) refuseCapability(w http.ResponseWriter, r *http.Request, p auth.Principal, need Capability) {
	s.logger().Info("request refused: capability required",
		"user_id", p.UserID, "role", s.effectiveRole(p),
		"capability", string(need), "path", r.URL.Path)
	writeError(w, http.StatusForbidden, "forbidden",
		"this account is not permitted to "+string(need))
}
