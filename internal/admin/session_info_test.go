package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
)

// The console hides what the caller may not do, using capability names declared in
// web/src/gateway-access.json. Nothing in the Go build checks those names against the
// ones the guard actually consults, so a typo — or a capability renamed here and
// forgotten there — would hide a control from everybody, including an administrator,
// and the only symptom would be a button that is not there.
//
// These tests are the cross-check, and they live in this package because only this
// package knows the real vocabulary. In T19 the declarations moved out of static HTML
// (data-cap attributes) into that JSON file, and these tests were repointed at it
// rather than deleted: the invariant is worth more than the markup it used to live
// in, and leaving a three-task window without it is exactly the failure §8.3 of
// docs/requirements-20260929.md rates as likely.
//
// The invariants that need the Vue sources rather than the declaration file — no
// branching on the caller's role, no ownership filtering in the browser, the
// forced-change flow — arrive in T27.

// accessDecl is the shape of web/src/gateway-access.json, read as loosely as
// possible: the point is to check the declarations, so a field the test does not care
// about must not make the test fail.
type accessDecl struct {
	Tabs []struct {
		Key   string `json:"key"`
		Label string `json:"label"`
		Cap   string `json:"cap"`
		Route string `json:"route"`
	} `json:"tabs"`
	Actions []struct {
		ID   string  `json:"id"`
		Cap  *string `json:"cap"`
		Kind string  `json:"kind"`
		Why  string  `json:"why"`
	} `json:"actions"`
	// Pages are routes that are not navigation items (the component gallery).
	// They are declared for the same reason tabs are: "it does not touch data, so
	// it does not need declaring" is exactly the kind of exception that starts
	// reasonable and then gets copied.
	Pages []struct {
		Key   string  `json:"key"`
		Label string  `json:"label"`
		Cap   *string `json:"cap"`
		Route string  `json:"route"`
		Why   string  `json:"why"`
	} `json:"pages"`
}

func readAccessDecl(t *testing.T) accessDecl {
	t.Helper()
	path := filepath.Join("..", "..", "web", "src", "gateway-access.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out accessDecl
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	if len(out.Tabs) == 0 {
		t.Fatalf("%s declares no tabs; the console would have no navigation at all", path)
	}
	if len(out.Actions) == 0 {
		t.Fatalf("%s declares no actions", path)
	}
	return out
}

// declaredCapabilities is the whole vocabulary, written out rather than reflected so
// that a capability nobody uses anywhere still has to be justified here.
var declaredCapabilities = map[Capability]string{
	CapSelfService:     "the console needs it to render its own interface",
	CapViewPool:        "dashboard, model list, policy read",
	CapViewSources:     "the source list and its key state",
	CapViewTasks:       "the job list and history",
	CapViewEvents:      "the audit trail",
	CapViewRequests:    "every request in the deployment",
	CapViewOwnRequests: "the caller's own request trace",
	CapManageKeys:      "every client key, and the key list's full width",
	CapManageOwnKeys:   "the caller's own client keys",
	CapEditSources:     "source management",
	CapEditPool:        "manual pool editing",
	CapEditPolicy:      "policy editing",
	CapRunTasks:        "running a job by hand",
	CapViewUsers:       "the account directory",
	CapManageUser:      "creating, changing and deleting accounts",
}

// TestEveryCapabilityNamedInTheConsoleExists is the cross-check described above.
func TestEveryCapabilityNamedInTheConsoleExists(t *testing.T) {
	decl := readAccessDecl(t)
	used := map[Capability]bool{}
	for _, tab := range decl.Tabs {
		used[Capability(tab.Cap)] = true
	}
	for _, page := range decl.Pages {
		if page.Cap != nil && *page.Cap != "" {
			used[Capability(*page.Cap)] = true
		}
	}
	for _, action := range decl.Actions {
		if action.Cap != nil {
			used[Capability(*action.Cap)] = true
		}
	}
	if len(used) == 0 {
		t.Fatal("no capability named in gateway-access.json; the console is not gating anything")
	}
	unknown := make([]string, 0, len(used))
	for c := range used {
		if _, ok := declaredCapabilities[c]; !ok {
			unknown = append(unknown, string(c))
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		t.Errorf("the console gates on capabilities the server does not declare: %v.\n"+
			"Those controls are invisible to every role, which looks like a broken "+
			"console rather than a typo", unknown)
	}
}

// TestUngatedActionsAreJustified: cap 为 null 的动作对两个角色都可见，所以每个都必须
// 写明理由。没有理由的例外就是没人审过的例外。
func TestUngatedActionsAreJustified(t *testing.T) {
	decl := readAccessDecl(t)
	// Non-navigation routes are ungated by construction here, so they need the same
	// written reason the actions do.
	for _, page := range decl.Pages {
		if page.Why == "" {
			t.Errorf("page %q declares no capability and gives no reason; a route "+
				"reachable by every role needs one", page.Key)
		}
	}

	ungated := map[string]bool{}
	for _, action := range decl.Actions {
		if action.Cap == nil || *action.Cap == "" {
			ungated[action.ID] = true
			if action.Why == "" {
				t.Errorf("action %q declares no capability and gives no reason; an "+
					"action visible to every role needs one", action.ID)
			}
		}
	}
	// The four that are legitimately ungated, each for a different reason:
	//
	//   login-form / must-change-form — they are how a session comes into being, so
	//     there is no principal to have judged a capability yet; must-change is
	//     moreover the only thing a forced-change account may do at all.
	//   key-form — the matrix grants both roles the ability to create and manage
	//     their own keys, so gating it would hide a capability the user has.
	//   request-form — a read, and the server already scopes it: an ordinary account
	//     only ever receives its own keys' requests.
	//
	// Anything else that is ungated is a capability the console decided to skip.
	for _, want := range []string{
		"login-form", "must-change-form", "key-form", "request-form",
	} {
		if !ungated[want] {
			t.Errorf("action %q should be ungated with a written reason; it is one of "+
				"the four cases justified in the comment above", want)
		}
		delete(ungated, want)
	}
	for id := range ungated {
		t.Errorf("action %q is ungated and is not one of the four justified cases", id)
	}
}

// TestEveryCapabilityIsReachableFromSomeRole keeps the vocabulary honest in the
// other direction: a capability that grants nothing is not a permission.
func TestEveryCapabilityIsReachableFromSomeRole(t *testing.T) {
	for c := range declaredCapabilities {
		if !roleCapabilities[account.RoleAdmin][c] {
			t.Errorf("capability %q is declared but an administrator does not hold it", c)
		}
	}
	// The list and the matrix must agree, so a new capability is added in both places
	// rather than one of them quietly going stale.
	if len(declaredCapabilities) != len(roleCapabilities[account.RoleAdmin]) {
		t.Errorf("declaredCapabilities lists %d capabilities but the matrix grants "+
			"administrators %d", len(declaredCapabilities), len(roleCapabilities[account.RoleAdmin]))
	}
}

// TestConsoleTabsAreReachableAndRolesDiffer checks the nav against the matrix.
//
// The first half is reachability: a tab gated by a capability no role holds is a page
// nobody can open, which looks like a broken console rather than a typo.
//
// The second is that the two roles' interfaces genuinely differ. Most tabs are
// readable by both roles on purpose — a user is supposed to see the pool, the source
// health, the job list and its own keys — and the write controls inside those tabs
// are declared separately in "actions". So the test does not demand that every tab be
// admin-only; it demands that something is, because "the interface is the same for
// everyone" would mean the matrix is not reaching the console at all.
func TestConsoleTabsAreReachableAndRolesDiffer(t *testing.T) {
	decl := readAccessDecl(t)
	adminOnly := 0
	for _, tab := range decl.Tabs {
		cap := Capability(tab.Cap)
		admin := roleCapabilities[account.RoleAdmin][cap]
		user := roleCapabilities[account.RoleUser][cap]
		if !admin {
			t.Errorf("tab %q is gated by %q, which no role holds — it is unreachable "+
				"for everybody", tab.Key, cap)
			continue
		}
		if admin && !user {
			adminOnly++
		}
	}
	if adminOnly == 0 {
		t.Error("no tab is hidden from an ordinary account, so the console shows the " +
			"same interface to both roles and the permission matrix is not reaching it")
	}
}

// TestSessionReportsTheCallersIdentity is the endpoint the whole console is built
// on, so its answers are pinned here.
func TestSessionReportsTheCallersIdentity(t *testing.T) {
	s := userAdmin(t, extraUser("dana", account.RoleUser))
	cookie := sessionFor(t, s, "dana", testPassword)

	var out struct {
		Username           string   `json:"username"`
		Role               string   `json:"role"`
		TokenSession       bool     `json:"token_session"`
		MustChangePassword bool     `json:"must_change_password"`
		Capabilities       []string `json:"capabilities"`
	}
	rec := call(t, s, http.MethodGet, "/admin/api/session", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET session = %d (body %s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	if out.Username != "dana" {
		t.Errorf("username = %q, want dana", out.Username)
	}
	if out.Role != string(account.RoleUser) {
		t.Errorf("role = %q, want user", out.Role)
	}
	if out.TokenSession {
		t.Error("token_session should be false for an account login")
	}
	if out.MustChangePassword {
		t.Error("must_change_password should be false for an account with a chosen password")
	}
	// The list is exactly the matrix's row for this role, sorted.
	want := sortedCapabilities(account.RoleUser)
	if strings.Join(out.Capabilities, ",") != strings.Join(want, ",") {
		t.Errorf("capabilities = %v, want the matrix row %v", out.Capabilities, want)
	}
	// The ones the console needs to gate its tabs, present and no more.
	for _, c := range []string{"keys:own", "requests:own", "pool:read"} {
		if !containsString(out.Capabilities, c) {
			t.Errorf("a user role should have %q, got %v", c, out.Capabilities)
		}
	}
	for _, c := range []string{"users:read", "users:manage", "keys:manage", "policy:edit"} {
		if containsString(out.Capabilities, c) {
			t.Errorf("a user role should not have %q, got %v", c, out.Capabilities)
		}
	}
}

// TestSessionForATokenSessionNamesNobody: the break-glass credential has no account,
// and the console is told so rather than being given an empty name to render.
func TestSessionForATokenSessionNamesNobody(t *testing.T) {
	s := userAdmin(t)
	rec := do(t, s, http.MethodPost, "/admin/api/login", `{"token":"`+adminToken+`"}`, authed(nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("token login = %d", rec.Code)
	}
	cookie := auth.SessionCookie + "=" + sessionCookie(t, rec).Value

	out := struct {
		Username     string   `json:"username"`
		TokenSession bool     `json:"token_session"`
		Capabilities []string `json:"capabilities"`
	}{}
	got := call(t, s, http.MethodGet, "/admin/api/session", cookie, "")
	if got.Code != http.StatusOK {
		t.Fatalf("GET session = %d (body %s)", got.Code, got.Body.String())
	}
	if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.TokenSession {
		t.Error("token_session should be true for a token login")
	}
	if out.Username != "" {
		t.Errorf("username = %q, want empty: a token has no account to name", out.Username)
	}
	// It holds the full set, which is the break-glass property from T10.
	if len(out.Capabilities) != len(roleCapabilities[account.RoleAdmin]) {
		t.Errorf("a token session got %d capabilities, want the administrator's %d",
			len(out.Capabilities), len(roleCapabilities[account.RoleAdmin]))
	}
}

// TestSessionIsNotAudited: the console polls it every few seconds, and FR-14.11 is
// about changes rather than reads. Auditing it would bury the real events.
func TestSessionIsNotAudited(t *testing.T) {
	rec := &recorder{}
	accounts := account.New("")
	if _, err := accounts.Create(account.CreateOptions{
		Username: "root", Password: testPassword, Role: account.RoleAdmin,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	s := &Server{Accounts: accounts, Events: rec, Pool: pool.New(), Started: time.Now()}
	cookie := sessionFor(t, s, "root", testPassword)

	call(t, s, http.MethodGet, "/admin/api/session", cookie, "")
	if got := rec.all(); len(got) != 0 {
		t.Errorf("polling /session produced %d audit events, want 0: it is a read", len(got))
	}
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// TestSessionProbeWithoutCookieIsAnonymous pins the one deliberate difference
// between this route and the rest of /admin/api: a caller with no session cookie at
// all gets 200 {"authenticated": false} instead of 401.
//
// The console calls this route on every page load to decide whether to render the
// login card. A 401 there is correct, but the browser logs every failed response as
// a console error, so the login screen — the calmest page in the product — carried
// one red line, and T28 had to whitelist it (docs/requirements-20260929.md, T19).
// Answering the question instead of refusing it removes the noise without weakening
// anything: a cookie that exists but does not verify still 401s, because that is a
// real session ending rather than a caller who never had one.
func TestSessionProbeWithoutCookieIsAnonymous(t *testing.T) {
	s, _ := matrixServer(t)

	rec := call(t, s, http.MethodGet, "/admin/api/session", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous /session = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Authenticated *bool    `json:"authenticated"`
		Capabilities  []string `json:"capabilities"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("anonymous /session body is not JSON: %v (%s)", err, rec.Body.String())
	}
	if body.Authenticated == nil || *body.Authenticated {
		t.Errorf("authenticated = %v, want an explicit false: the console keys off "+
			"this field, and an absent one would have to be guessed", body.Authenticated)
	}
	if len(body.Capabilities) != 0 {
		t.Errorf("capabilities = %v, want none for an anonymous caller", body.Capabilities)
	}
}

// TestSessionProbeWithForgedCookieIsStill401 is the other half of the rule: the
// friendly answer above must not extend to a cookie that was sent but does not
// verify. That is a session that ended, and the console has to fall back to the
// login form instead of rendering an empty console.
func TestSessionProbeWithForgedCookieIsStill401(t *testing.T) {
	s, _ := matrixServer(t)

	rec := call(t, s, http.MethodGet, "/admin/api/session", auth.SessionCookie+"=forged", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged cookie on /session = %d, want 401", rec.Code)
	}
}
