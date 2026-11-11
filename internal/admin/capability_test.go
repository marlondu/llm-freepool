package admin

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
)

// matrix is the §3.2 permission matrix, one row per admin route.
//
// It is written out rather than derived, because the point of the test is to state
// what a `user` may and may not do, and a test that computed the answer from the
// implementation would only be checking that the code agrees with itself.
var matrix = []struct {
	method string
	path   string
	// allowedForUser is what the matrix says about the ordinary role.
	allowedForUser bool
	// why explains the row, so a future reader does not have to reconstruct the
	// reasoning from the capability name.
	why string
}{
	// --- reads both roles have (FR-14.6, §3.2) ---
	{"GET", "/admin/api/status", true, "the console needs it to render anything"},
	{"GET", "/admin/api/models", true, "查看池"},
	{"GET", "/admin/api/models/export", true, "the same data the pool list serves"},
	{"GET", "/admin/api/policy", true, "the weights decide this account's own routing; hiding them only makes support harder"},
	{"GET", "/admin/api/policies", true, "the policy list is the same information as /policy, one row per policy (FR-4.7)"},
	{"GET", "/admin/api/sources", true, "查看各源状态"},
	{"GET", "/admin/api/sources/keys", true, "read-only view of upstream key state (FR-8.2), redacted"},
	{"GET", "/admin/api/tasks", true, "read-only job list and history"},

	// --- session lifecycle, both roles ---
	{"POST", "/admin/api/password", true, "改自己的口令，both roles"},
	{"GET", "/admin/api/session", true, "我是谁+我能做什么：控制台按这份清单渲染，不在 JS 里硬编码角色表"},

	// --- user management, administrators only (T12, T13) ---
	//
	// Reading the directory and changing it are separate capabilities on purpose:
	// a deployment may want an operator who can see the accounts and their key
	// counts but cannot mint, disable or delete one. Today only administrators hold
	// both.
	{"GET", "/admin/api/users", false, "查看用户（列表）：花名册本身也是信息，user 角色看不到任何人"},
	{"GET", "/admin/api/users/{id}", false, "查看用户（详情，含名下密钥）"},
	{"POST", "/admin/api/users", false, "用户管理（建号）"},
	{"PATCH", "/admin/api/users/{id}", false, "用户管理（改角色、停用启用）"},
	{"POST", "/admin/api/users/{id}/password", false, "用户管理（重置口令）：也用来吊销该账户的全部会话"},
	{"DELETE", "/admin/api/users/{id}", false, "用户管理（删号）：名下还有密钥时拒绝"},

	// --- reads only administrators have ---
	{"GET", "/admin/api/events", false, "the audit trail names other people's actions"},

	// --- own/all split (T11, FR-14.7) ---
	//
	// These routes are reachable by an ordinary account; what changes is the width
	// of the view, which is why the matrix test can only assert "not refused" here.
	// The width is asserted by the ownership tests, which are the ones that would
	// catch a leak. A row in this table says the *route* is available, not that it
	// returns everything.
	{"GET", "/admin/api/keys", true, "查看自己的密钥；他人密钥由处理器过滤掉"},
	{"POST", "/admin/api/keys", true, "创建密钥：归属记为创建者自己"},
	{"PATCH", "/admin/api/keys/{id}", true, "改自己的密钥；改别人的得 404"},
	{"DELETE", "/admin/api/keys/{id}", true, "吊销自己的密钥"},
	{"POST", "/admin/api/keys/delete", true, "删除自己的密钥"},
	{"GET", "/admin/api/requests", true, "查看自己密钥的请求记录；轨迹按名下密钥下推过滤"},
	{"GET", "/admin/api/requests/{id}", true, "按 id 取单条；不是自己的得 404"},

	// --- writes only administrators have ---
	{"POST", "/admin/api/sources", false, "源管理"},
	{"POST", "/admin/api/sources/delete", false, "源管理"},
	{"POST", "/admin/api/sources/test", false, "源管理（测试）"},
	{"POST", "/admin/api/sources/discover", false, "源管理（抓取）：spends upstream quota"},
	{"POST", "/admin/api/models", false, "池管理（手工增模型）"},
	{"POST", "/admin/api/models/update", false, "池管理（改模型）"},
	{"POST", "/admin/api/models/delete", false, "池管理（删模型）"},
	{"POST", "/admin/api/models/probe", false, "池管理/手动探测：spends probing budget"},
	{"POST", "/admin/api/models/import", false, "池管理（批量导入）"},
	{"PUT", "/admin/api/policy", false, "策略修改：changes how everything is routed"},
	{"POST", "/admin/api/policies", false, "新建策略：adds a model name to the public list"},
	{"PUT", "/admin/api/policies/{name}", false, "修改策略：changes how every request naming it is routed"},
	{"DELETE", "/admin/api/policies/{name}", false, "删除策略：clients still sending the name start getting unknown_model"},
	{"POST", "/admin/api/tasks/run", false, "手动触发任务：spends upstream quota"},
}

// matrixServer builds a server with one account of each role.
func matrixServer(t *testing.T) (*Server, *account.Store) {
	t.Helper()
	accounts := account.New("")
	for _, spec := range []struct {
		name string
		role account.Role
	}{{"root", account.RoleAdmin}, {"dana", account.RoleUser}} {
		if _, err := accounts.Create(account.CreateOptions{
			Username: spec.name, Password: testPassword, Role: spec.role,
		}); err != nil {
			t.Fatalf("create %s: %v", spec.name, err)
		}
	}
	// The key store is wired because /admin/api/status reports the key count, and
	// that route is one of the reads a user account is allowed. A fixture that omits
	// it would turn a matrix row into a nil-pointer panic instead of an answer.
	keys := auth.NewStore(t.TempDir() + "/keys.json")
	if err := keys.Load(); err != nil {
		t.Fatalf("keys load: %v", err)
	}
	return &Server{
		Accounts: accounts, Throttle: account.NewThrottle(account.ThrottlePolicy{}),
		Pool: pool.New(), Budget: probe.NewBudget(), Keys: keys, Started: time.Now(),
	}, accounts
}

// sessionFor logs a user in and returns the cookie header for a request.
func sessionFor(t *testing.T, s *Server, username, password string) string {
	t.Helper()
	rec := do(t, s, http.MethodPost, "/admin/api/login",
		`{"username":"`+username+`","password":"`+password+`"}`,
		map[string]string{auth.CSRFHeader: "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("login as %s = %d (body %s)", username, rec.Code, rec.Body.String())
	}
	return auth.SessionCookie + "=" + sessionCookie(t, rec).Value
}

// call issues a request with a session and returns the recorder.
func call(t *testing.T, s *Server, method, path, cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	headers := map[string]string{"Cookie": cookie, auth.CSRFHeader: "1"}
	if body != "" {
		headers["Content-Type"] = "application/json"
	}
	return do(t, s, method, path, body, headers)
}

// TestUserRoleFollowsThePermissionMatrix is FR-14.6's acceptance criterion, row by
// row: every route in §3.2 is exercised as an ordinary account.
func TestUserRoleFollowsThePermissionMatrix(t *testing.T) {
	s, _ := matrixServer(t)
	cookie := sessionFor(t, s, "dana", testPassword)

	for _, row := range matrix {
		name := row.method + " " + row.path
		t.Run(name, func(t *testing.T) {
			// A body that is valid enough to reach a handler if one ran, so a 403 is
			// the guard's decision and not a parse error.
			rec := call(t, s, row.method, row.path, cookie, `{"id":"x","label":"x","name":"x"}`)
			switch {
			case row.allowedForUser && rec.Code == http.StatusForbidden:
				t.Errorf("the matrix allows a user account here (%s), but the guard refused it", row.why)
			case !row.allowedForUser && rec.Code != http.StatusForbidden:
				t.Errorf("the matrix denies a user account here (%s), but the request answered %d (body %s)",
					row.why, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAdminRoleIsRefusedNothing is the other half: the guard must not deny an
// administrator, including on the routes a user is refused.
func TestAdminRoleIsRefusedNothing(t *testing.T) {
	s, _ := matrixServer(t)
	cookie := sessionFor(t, s, rootUser, testPassword)

	for _, row := range matrix {
		// A refused-by-matrix route still has to let an administrator through to the
		// handler, which then answers with its own status (400 for a bad body, 200
		// for a good one). What must never happen is 403.
		rec := call(t, s, row.method, row.path, cookie, `{"id":"x","label":"x","name":"x"}`)
		if rec.Code == http.StatusForbidden {
			t.Errorf("an administrator was refused %s %s", row.method, row.path)
		}
	}
}

// TestRefusalIs403Not401 matters to the console: 403 means "you are logged in, this
// is not for you", 401 would send it looking for a login form that cannot help.
func TestRefusalIs403Not401(t *testing.T) {
	s, _ := matrixServer(t)
	cookie := sessionFor(t, s, "dana", testPassword)

	rec := call(t, s, http.MethodPut, "/admin/api/policy", cookie, `{}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if code := errorCode(t, rec); code != "forbidden" {
		t.Errorf("code = %q, want forbidden", code)
	}
	// The answer names the capability, which is what the console needs to hide the
	// right controls, and is not a secret.
	if !strings.Contains(rec.Body.String(), "policy:edit") {
		t.Errorf("body = %s, want it to name the missing capability", rec.Body.String())
	}
}

// TestUnauthenticatedIsStill401: the capability check must not turn an
// unauthenticated request into a 403, which would tell a stranger the route exists.
func TestUnauthenticatedIsStill401(t *testing.T) {
	s, _ := matrixServer(t)
	for _, row := range matrix {
		rec := call(t, s, row.method, row.path, "gw_session=forged", `{}`)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("forged session on %s %s = %d, want 401", row.method, row.path, rec.Code)
		}
	}
}

// TestTokenSessionHasEveryCapability is the break-glass property: the token is the
// way back in when the account system is what is broken, so it must not be subject
// to the matrix (FR-14.13).
func TestTokenSessionHasEveryCapability(t *testing.T) {
	s, _ := matrixServer(t)
	rec := do(t, s, http.MethodPost, "/admin/api/login", `{"token":"`+adminToken+`"}`,
		map[string]string{auth.CSRFHeader: "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("token login = %d", rec.Code)
	}
	cookie := auth.SessionCookie + "=" + sessionCookie(t, rec).Value

	for _, row := range matrix {
		if row.method == http.MethodGet {
			continue // reads need no CSRF and the body is irrelevant
		}
		got := call(t, s, row.method, row.path, cookie, `{}`)
		if got.Code == http.StatusForbidden {
			t.Errorf("a token session was refused %s %s; the break-glass path must not be gated",
				row.method, row.path)
		}
	}
}

// TestRoleChangeTakesEffectOnTheNextRequest: the capability decision reads the
// store, not the cookie, so a promotion or demotion is not stuck until the next
// login (FR-14.9).
func TestRoleChangeTakesEffectOnTheNextRequest(t *testing.T) {
	s, accounts := matrixServer(t)
	cookie := sessionFor(t, s, "dana", testPassword)

	if rec := call(t, s, http.MethodPut, "/admin/api/policy", cookie, `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("a user account reached policy: %d", rec.Code)
	}
	// Promote, without the account logging in again.
	if err := accounts.SetRole("dana", account.RoleAdmin); err != nil {
		t.Fatalf("promote: %v", err)
	}
	if rec := call(t, s, http.MethodPut, "/admin/api/policy", cookie, `{}`); rec.Code == http.StatusForbidden {
		t.Error("the promotion did not take effect on the very next request")
	}
	// And demotion takes effect just as immediately, which is the direction that
	// matters for safety.
	if err := accounts.SetRole("dana", account.RoleUser); err != nil {
		t.Fatalf("demote: %v", err)
	}
	if rec := call(t, s, http.MethodPut, "/admin/api/policy", cookie, `{}`); rec.Code != http.StatusForbidden {
		t.Error("the demotion did not take effect on the very next request")
	}
}

// TestRefusalIsAudited: a refused attempt is a management action somebody made, and
// FR-14.11 does not carve out the capability guard.
func TestRefusalIsAudited(t *testing.T) {
	rec := &recorder{}
	accounts := account.New("")
	if _, err := accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	s := &Server{
		Accounts: accounts, Pool: pool.New(), Events: rec, Started: time.Now(),
		Throttle: account.NewThrottle(account.ThrottlePolicy{}),
	}
	cookie := sessionFor(t, s, "dana", testPassword)

	call(t, s, http.MethodPut, "/admin/api/policy", cookie, `{}`)
	events := rec.all()
	if len(events) != 1 {
		t.Fatalf("got %d events for a refused request, want 1", len(events))
	}
	if events[0].Status != http.StatusForbidden {
		t.Errorf("audited status = %d, want 403", events[0].Status)
	}
	if events[0].Actor != "user:dana" {
		t.Errorf("audited actor = %q, want the account that was refused", events[0].Actor)
	}
}

// TestCapabilitiesForIsACopy stops a caller from editing the matrix by mutating the
// result.
func TestCapabilitiesForIsACopy(t *testing.T) {
	got := CapabilitiesFor(account.RoleUser)
	if !got[CapViewPool] {
		t.Fatal("a user role should have pool:read")
	}
	got[CapEditPolicy] = true
	if CapabilitiesFor(account.RoleUser)[CapEditPolicy] {
		t.Error("CapabilitiesFor returned the live map; a caller could grant itself a capability")
	}
}

// TestEveryCapabilityIsReachableInTheMatrix keeps the vocabulary honest: a
// capability nobody uses is a capability that was never really granted.
func TestEveryCapabilityIsReachableInTheMatrix(t *testing.T) {
	declared := map[Capability]bool{
		CapSelfService: true, CapViewPool: true, CapViewSources: true, CapViewTasks: true,
		CapViewEvents: true, CapViewRequests: true, CapManageKeys: true,
		CapViewOwnRequests: true, CapManageOwnKeys: true,
		CapEditSources: true, CapEditPool: true, CapEditPolicy: true, CapRunTasks: true,
		CapViewUsers: true, CapManageUser: true,
	}
	admin := roleCapabilities[account.RoleAdmin]
	for c := range declared {
		if !admin[c] {
			t.Errorf("capability %q is declared but an administrator does not have it", c)
		}
	}
	// The user role must be a strict subset: a role that is not smaller has not been
	// granted anything by having the matrix written at all.
	user := roleCapabilities[account.RoleUser]
	for c := range user {
		if !admin[c] {
			t.Errorf("a user role has capability %q that no administrator has", c)
		}
	}
	if len(user) >= len(admin) {
		t.Errorf("the user role has %d capabilities and admin %d; they should differ",
			len(user), len(admin))
	}
}

// TestEveryRouteDeclaresACapabilityAndIsInTheMatrix reads the source file and
// checks that each registered route appears in the table above.
//
// This is the test that makes "every route declares its capability" an invariant
// rather than a convention. The compiler already refuses a route registered without
// a capability; this refuses one registered with a capability nobody wrote a test
// for, which is how a route becomes an undocumented hole.
func TestEveryRouteDeclaresACapabilityAndIsInTheMatrix(t *testing.T) {
	src, err := parser.ParseFile(token.NewFileSet(), "server.go", nil, 0)
	if err != nil {
		t.Fatalf("parse server.go: %v", err)
	}
	known := make(map[string]bool, len(matrix))
	for _, row := range matrix {
		known[row.method+" "+row.path] = true
	}

	// The two session-lifecycle routes are registered outside the guard on purpose:
	// they are how a session comes into being, so there is no principal to check
	// yet. They are listed here so the parser test does not read them as missing.
	//
	// The password route is registered as `"POST "+passwordPath` rather than a
	// literal, so that the path has one definition shared with the forced-change
	// gate. This test only reads string literals, so it cannot see it; the row is
	// still exercised by the matrix walk above.
	unguarded := map[string]bool{
		"POST /admin/api/login": true, "POST /admin/api/logout": true,
		"POST /admin/api/password": true,
	}

	var declared []string
	for _, decl := range src.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "HandleFunc" {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != "mux" || len(call.Args) < 2 {
				return true
			}
			literal, ok := call.Args[0].(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				return true
			}
			route := strings.Trim(literal.Value, `"`)
			declared = append(declared, route)
			return true
		})
	}
	if len(declared) == 0 {
		t.Fatal("no routes found in server.go; the parser test is not looking at anything")
	}
	for _, route := range declared {
		if unguarded[route] {
			continue
		}
		// The path is compared on its own, not the "METHOD path" string this loop
		// carries. Testing the prefix against the whole string would never match —
		// the string starts with the method — and the check would silently do
		// nothing, which is the worst possible failure for a test whose whole job is
		// to catch a route nobody wrote a permission row for.
		_, path, found := strings.Cut(route, " ")
		if !found || !strings.HasPrefix(path, "/admin/api/") {
			continue // a literal that is not an admin API route
		}
		if !known[route] {
			t.Errorf("route %q is registered but has no row in the permission matrix; "+
				"add one stating what a user role may do with it", route)
		}
	}
	// And the other direction: a matrix row for a route that no longer exists. The
	// concatenated registrations are exempt for the reason given above.
	for _, row := range matrix {
		route := row.method + " " + row.path
		if unguarded[route] {
			continue
		}
		if !containsRoute(declared, route) {
			t.Errorf("the matrix has a row for %s, which is not registered any more", route)
		}
	}
}

func containsRoute(routes []string, want string) bool {
	for _, r := range routes {
		if r == want {
			return true
		}
	}
	return false
}

const rootUser = "root"
