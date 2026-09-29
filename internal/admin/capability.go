package admin

import (
	"context"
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
	CapViewEvents Capability = "events:read"
	// CapViewRequests is every request in the deployment; CapViewOwnRequests is
	// only the ones made with the caller's own keys. They are separate
	// capabilities because the difference between them is a disclosure boundary,
	// not a convenience: the trace records which key made each call, so "all" and
	// "mine" are two different questions with two different answers (FR-14.7).
	CapViewRequests    Capability = "requests:read"
	CapViewOwnRequests Capability = "requests:own"
	// CapManageKeys is every key; CapManageOwnKeys is only the caller's. Same
	// reasoning, and note that the matrix grants an ordinary account the ability to
	// manage its own keys — so "keys:own" is not a lesser admin, it is the whole
	// of what a `user` may do with credentials.
	CapManageKeys    Capability = "keys:manage"
	CapManageOwnKeys Capability = "keys:own"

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
		// An administrator holds the "own" capabilities too, not as a fallback but
		// because the routes requiring them also serve an admin's own keys, and the
		// handler is what widens the view from there. Without these, an admin's own
		// keys would be unmanageable through the very route that manages everyone
		// else's — not a distinction anybody wants to maintain.
		CapViewOwnRequests: true, CapManageOwnKeys: true,
		CapEditSources: true, CapEditPool: true, CapEditPolicy: true, CapRunTasks: true,
		CapViewUsers: true, CapManageUser: true,
	},
	account.RoleUser: {
		CapSelfService: true,
		CapViewPool:    true, CapViewSources: true, CapViewTasks: true,
		CapViewOwnRequests: true, CapManageOwnKeys: true,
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

// seesEveryKey reports whether a principal may look at keys other people's.
//
// This is the "all" half of the own/all split, and it is expressed as a capability
// rather than a role comparison on purpose. The key routes are declared with
// CapManageOwnKeys — which both roles hold — and widen the view from here, so
// "who may see every credential" stays a line in the matrix instead of becoming an
// `if role == admin` scattered through the handlers. Changing who can see
// everything is then a one-line change with one obvious place to look.
func (s *Server) seesEveryKey(p auth.Principal) bool {
	return s.hasCapability(p, CapManageKeys)
}

// seesEveryRequest is the same split for the request trace.
func (s *Server) seesEveryRequest(p auth.Principal) bool {
	return s.hasCapability(p, CapViewRequests)
}

// mayTouchKey reports whether a principal may see or change the key with this
// owner.
//
// The second return value is false when the key does not exist, so a caller cannot
// tell "there is no such key" from "that key is not yours" — which is the point:
// whether somebody else's key exists is itself information the matrix denies an
// ordinary account, and a 403 here would confirm it.
func (s *Server) mayTouchKey(p auth.Principal, keyID string) (allowed, exists bool) {
	if s.Keys == nil {
		return false, false
	}
	owner, ok := s.Keys.OwnerOf(keyID)
	if !ok {
		return false, false
	}
	if s.seesEveryKey(p) {
		return true, true
	}
	// OwnedBy already refuses an empty user id, so a principal with no account
	// identity cannot match a system key by accident.
	return owner != "" && owner == p.UserID, true
}

// ownKeyIDs lists the keys belonging to a principal, for filtering a collection
// that cannot be filtered per item — the request trace being the one that matters.
//
// It always returns a non-nil slice, even when empty. routes.TraceFilter treats a
// non-nil empty KeyIDs as "match nothing" and a nil one as "match everything", so
// returning nil for an account with no keys would hand it the whole trace.
func (s *Server) ownKeyIDs(p auth.Principal) []string {
	ids := make([]string, 0, 8)
	if s.Keys == nil || p.UserID == "" {
		return ids
	}
	for _, v := range s.Keys.ListByOwner(p.UserID) {
		ids = append(ids, v.ID)
	}
	return ids
}

// refuseForeignKey answers 404 when the caller may not touch this key, and reports
// whether the handler may continue.
//
// 404 rather than 403 is the whole design here, and it is why mayTouchKey returns
// existence separately. An ordinary account asking about a key that is not its own
// gets exactly the answer it would get for a key that never existed, so probing
// ids cannot be used to enumerate other people's credentials. A 403 would be more
// informative for the legitimate caller and would leak the existence of every key
// in the deployment to anyone willing to guess a 20-character id.
//
// Every key-mutating handler calls this before touching the store. It is a
// separate function rather than a middleware because the key id arrives in three
// different shapes (a path value, a JSON field, a query parameter) and a wrapper
// would have to know all three.
func (s *Server) refuseForeignKey(w http.ResponseWriter, r *http.Request, keyID string) bool {
	p, _ := s.sessionPrincipal(r)
	allowed, _ := s.mayTouchKey(p, keyID)
	if allowed {
		return true
	}
	// Deliberately the same status and code as a missing key.
	writeError(w, http.StatusNotFound, "unknown_key", "no such key")
	return false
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

// --- passing the verified principal to handlers ---

// principalKey is the context key for the authenticated principal.
type principalKey struct{}

// withPrincipal attaches the guard's verified principal to the request.
//
// The guard is the single place a principal is established, so handlers read it
// from here rather than re-parsing the cookie. A handler reached without the guard
// (the login and logout routes) sees the zero principal, which is why every caller
// of sessionPrincipal has to cope with ok == false.
func withPrincipal(r *http.Request, p auth.Principal) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
}

// sessionPrincipal returns the principal the guard verified, if any.
func (s *Server) sessionPrincipal(r *http.Request) (auth.Principal, bool) {
	p, ok := r.Context().Value(principalKey{}).(auth.Principal)
	return p, ok
}
