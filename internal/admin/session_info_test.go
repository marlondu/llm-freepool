package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
)

// The console hides what the caller may not do, using capability names written into
// the markup. Nothing in the Go build checks those names against the ones the guard
// actually consults, so a typo — or a capability renamed here and forgotten there —
// would hide a control from everybody, including an administrator, and the only
// symptom would be a button that is not there.
//
// The check lives here rather than in internal/web because only this package knows
// the real vocabulary.

// dataCapRe finds every capability named in the console markup.
var dataCapRe = regexp.MustCompile(`data-cap="([^"]+)"`)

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
	html := readConsoleAsset(t, "index.html")
	used := map[Capability]bool{}
	for _, m := range dataCapRe.FindAllStringSubmatch(html, -1) {
		used[Capability(m[1])] = true
	}
	if len(used) == 0 {
		t.Fatal("no data-cap attributes in index.html; the console is not gating anything")
	}
	names := make([]string, 0, len(used))
	for c := range used {
		if _, ok := declaredCapabilities[c]; !ok {
			names = append(names, string(c))
		}
	}
	if len(names) > 0 {
		sort.Strings(names)
		t.Errorf("the console gates on capabilities the server does not declare: %v.\n"+
			"Those controls are invisible to every role, which looks like a broken "+
			"console rather than a typo", names)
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
	// The map and the written-out list must agree, so a new capability is added in
	// both places rather than one of them quietly going stale.
	if len(declaredCapabilities) != len(roleCapabilities[account.RoleAdmin]) {
		t.Errorf("declaredCapabilities lists %d capabilities but the matrix grants "+
			"administrators %d", len(declaredCapabilities), len(roleCapabilities[account.RoleAdmin]))
	}
}

// TestEveryNavTabIsReachableAndRolesDiffer checks the shape of the nav against the
// matrix, in the two directions that actually matter.
//
// The first is reachability: a tab gated by a capability no role holds is a page
// nobody can open, which looks like a broken console rather than a typo.
//
// The second is that the two roles' interfaces genuinely differ. Most tabs are
// readable by both roles on purpose — a `user` is supposed to see the pool, the
// source health, the job list and its own keys — and the write controls inside those
// tabs are gated individually. So the test does not demand that every tab be
// admin-only; it demands that something is, because "the interface is the same for
// everyone" would mean the matrix is not reaching the console at all.
func TestEveryNavTabIsReachableAndRolesDiffer(t *testing.T) {
	html := readConsoleAsset(t, "index.html")
	nav := html[strings.Index(html, `<nav id="nav"`):]
	nav = nav[:strings.Index(nav, "</nav>")]
	tabs := regexp.MustCompile(`<button[^>]*data-tab="([^"]+)"[^>]*data-cap="([^"]+)"[^>]*>`).
		FindAllStringSubmatch(nav, -1)
	if len(tabs) == 0 {
		t.Fatal("no gated tabs found in the nav block")
	}
	adminOnly := 0
	for _, tab := range tabs {
		name, cap := tab[1], Capability(tab[2])
		admin := roleCapabilities[account.RoleAdmin][cap]
		user := roleCapabilities[account.RoleUser][cap]
		if !admin {
			t.Errorf("tab %q is gated by %q, which no role holds — it is unreachable "+
				"for everybody", name, cap)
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

func readConsoleAsset(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "web", "assets", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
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
	// The three the console needs to gate its tabs, present and no more.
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
