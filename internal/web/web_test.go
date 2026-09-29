package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The console is plain HTML and JavaScript with no build step, so there is no test
// runner to lean on. These tests therefore check the properties that are cheap to
// state and expensive to lose: that the assets are actually served, and that the
// gating the console claims to do is present in the markup rather than only in
// somebody's memory.
//
// The matching check — that every capability named in the markup really exists on
// the server — lives in internal/admin, because only the server knows the names.

func assetPath(name string) string { return filepath.Join("assets", name) }

func readAsset(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(assetPath(name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

// TestHandlerServesTheConsole is the smoke test: a deployment whose console assets
// are missing still passes every API check, and an operator finds out at the worst
// moment.
func TestHandlerServesTheConsole(t *testing.T) {
	h := Handler("/admin")
	for _, tc := range []struct{ path, wantType, contains string }{
		{"/admin/", "text/html", "llm-api-gateway"},
		{"/admin/app.js", "javascript", "admin/api"},
		{"/admin/styles.css", "css", ""},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", tc.path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, tc.wantType) {
			t.Errorf("GET %s content-type = %q, want it to contain %q", tc.path, ct, tc.wantType)
		}
		if tc.contains != "" && !strings.Contains(rec.Body.String(), tc.contains) {
			t.Errorf("GET %s body does not contain %q", tc.path, tc.contains)
		}
	}
	// The index must not be cached: it is the page that decides which app.js runs,
	// and a stale index against a fresh script is a console that half-works.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("index Cache-Control = %q, want no-store", cc)
	}
}

// TestEveryNavTabDeclaresACapability: a tab with no data-cap is a tab every role
// sees, which is how the policy editor ends up on a page where every button
// answers 403.
func TestEveryNavTabDeclaresACapability(t *testing.T) {
	html := readAsset(t, "index.html")
	nav := between(html, `<nav id="nav"`, `</nav>`)
	if nav == "" {
		t.Fatal("no nav block found in index.html")
	}
	buttons := regexp.MustCompile(`<button[^>]*data-tab="[^"]+"[^>]*>`).FindAllString(nav, -1)
	if len(buttons) == 0 {
		t.Fatal("no tab buttons found in the nav block")
	}
	for _, btn := range buttons {
		tab := attrValue(btn, "data-tab")
		if !strings.Contains(btn, "data-cap=") {
			t.Errorf("tab %q has no data-cap, so every role would see it", tab)
		}
	}
	// Every tab also needs a section, or clicking it shows nothing at all.
	for _, btn := range buttons {
		tab := attrValue(btn, "data-tab")
		if !strings.Contains(html, `id="tab-`+tab+`"`) {
			t.Errorf("tab %q has no matching section", tab)
		}
	}
}

// gatedForms are the forms that change something and are therefore hidden from a
// role that may not do it.
var gatedForms = map[string]string{
	"source-form": "sources:edit",
	"model-form":  "pool:edit",
	"policy-form": "policy:edit",
	"user-form":   "users:manage",
}

// openForms are the forms every signed-in caller may use, with the reason each one
// is not behind a capability. Writing the reason down is the point: a form that
// moves into this list without a reason is the next undocumented hole.
var openForms = map[string]string{
	"login-form":       "it is how a session comes into being",
	"must-change-form": "it is the only thing a forced-change account may do",
	"key-form":         "the matrix lets both roles create their own keys",
	"request-form":     "it only reads the caller's own request trace",
}

// TestEveryFormIsEitherGatedOrJustified checks that no form is silently ungated.
//
// This is the console's version of the admin route table: a new form added later
// has to say which of the two it is, and the compiler-equivalent here is this test
// failing.
func TestEveryFormIsEitherGatedOrJustified(t *testing.T) {
	html := readAsset(t, "index.html")
	forms := regexp.MustCompile(`<form[^>]*id="[a-z-]+"[^>]*>`).FindAllString(html, -1)
	if len(forms) == 0 {
		t.Fatal("no forms found in index.html")
	}
	seen := map[string]bool{}
	for _, form := range forms {
		id := attrValue(form, "id")
		seen[id] = true
		switch {
		case strings.Contains(form, "data-cap="):
			want := gatedForms[id]
			got := attrValue(form, "data-cap")
			if want == "" {
				t.Errorf("form %q is gated by %q but is not in gatedForms; add it with a "+
					"reason so the list stays a deliberate choice", id, got)
			} else if got != want {
				t.Errorf("form %q is gated by %q, expected %q", id, got, want)
			}
		case openForms[id] != "":
			// Fine, and the reason is recorded above.
		default:
			t.Errorf("form %q changes something but declares no data-cap and has no "+
				"justification: add it to gatedForms or to openForms with a reason", id)
		}
	}
	for id := range gatedForms {
		if !seen[id] {
			t.Errorf("gatedForms lists %q, which is not in the markup any more", id)
		}
	}
	for id := range openForms {
		if !seen[id] {
			t.Errorf("openForms lists %q, which is not in the markup any more", id)
		}
	}
}

// TestNoRoleTableInTheConsole is the property that keeps the permission matrix in
// one place.
//
// A comparison against a role name in JavaScript would be a second copy of §3.2
// that nobody updates when the matrix changes, and it fails quietly: the control
// stays visible, every click answers 403, and the operator concludes the gateway is
// broken. The console asks the server instead (GET /admin/api/session), so the
// check here is simply that nobody reintroduces the shortcut.
func TestNoRoleTableInTheConsole(t *testing.T) {
	js := readAsset(t, "app.js")
	// The rule is about the *caller's* role, and the only object that holds it is
	// `me`, so the rule is stated on `me`: it must never be compared. Everything the
	// interface is allowed to decide goes through can(capability).
	//
	// Comparing a *row's* role is display logic and is deliberately not forbidden:
	// the users table labels a row "升为 admin" or "降为 user" from that row's own
	// role, which is a fact about the row rather than a permission decision about
	// the person reading it.
	// Mentioning the role is fine — the header shows "dana（user）", which is a fact
	// the operator wants. What must not happen is a *decision* on it, so the
	// patterns are comparisons rather than a plain search.
	for _, pattern := range []string{
		`me\.role\s*(===|!==|==|!=|\?|&&|\|\|)`,
		`me\.role\s*\?`,
		`\bif\s*\([^)]*me\.role`,
		`me\[["']role["']\]`,
		`session\.role`,
	} {
		if regexp.MustCompile(pattern).MatchString(js) {
			t.Errorf("app.js reaches for the caller's role (%s); ask "+
				"GET /admin/api/session for the capability list instead", pattern)
		}
	}
	// And it must actually ask, then actually use the answer.
	if !strings.Contains(js, `api("/session")`) {
		t.Error("app.js never calls /session, so it has no way to know what it may do")
	}
	if !strings.Contains(js, "me.capabilities.includes") {
		t.Error("app.js does not read the capability list it was given")
	}
}

// TestKeyFilteringIsNotDoneInTheConsole: ownership filtering belongs to the server
// (FR-14.7). If the console ever filtered the key list itself it would be a second
// implementation that could disagree, and a client-side filter is trivially
// bypassed anyway.
func TestKeyFilteringIsNotDoneInTheConsole(t *testing.T) {
	js := readAsset(t, "app.js")
	if strings.Contains(js, ".filter((k) =>") || strings.Contains(js, "owner_id ===") {
		t.Error("app.js filters keys itself; the server already returns only the " +
			"caller's own keys and a client-side filter would be a second copy")
	}
	// It does have to *show* the owner, for an administrator.
	if !strings.Contains(js, "owner_id") {
		t.Error("app.js never mentions owner_id, so the key table cannot show who owns a key")
	}
}

// TestTheConsoleLearnsAboutAForcedChangeFromSession pins the dependency that broke
// once. While GET /session was not on the server's forced-change allowlist, a
// half-configured account was refused at exactly the endpoint that explains why, so
// the console fell back to its login form and the change-password page could never
// be reached. The server-side half of that check lives in internal/admin, where the
// allowlist is; this is the console half.
//
// The allowlist is closed by default, which is right, and that is exactly why a route
// the console depends on has to be added to it deliberately and then asserted here.
func TestTheConsoleLearnsAboutAForcedChangeFromSession(t *testing.T) {
	js := readAsset(t, "app.js")
	if !strings.Contains(js, `me = await api("/session")`) {
		t.Error("app.js no longer reads the session up front; check that whatever " +
			"replaced it is on the server's forced-change allowlist")
	}
	// Both round trips the forced-change view needs: how it learns, and what it does.
	for _, want := range []string{`api("/session")`, `api("/password"`} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js does not call %s, which the forced-change view depends on", want)
		}
	}
}

// TestScriptReferencesOnlyRealElements is the check that catches a blank console.
//
// A missing element is a null dereference at runtime: the script throws, nothing
// renders, and the only symptom an operator can report is "the console is blank".
// Catching it here instead means the failure names the id.
func TestScriptReferencesOnlyRealElements(t *testing.T) {
	js := readAsset(t, "app.js")
	html := readAsset(t, "index.html")
	ids := referencedIDs(js)
	if len(ids) == 0 {
		t.Fatal("no element ids referenced; the selector pattern is not matching anything")
	}
	for _, id := range ids {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("app.js uses #%s but index.html has no such element", id)
		}
	}
}

// TestEveryScriptFunctionIsWiredUp catches a handler that was written for a new
// control and never attached, which is dead code that looks alive.
func TestEveryScriptFunctionIsWiredUp(t *testing.T) {
	js := readAsset(t, "app.js")
	// Renderers are dispatched by name from a table in render(); a renderer that is
	// not in that table is a tab that silently shows nothing.
	for _, m := range regexp.MustCompile(`^\s{2}(\w+): render\w+,?$`).
		FindAllStringSubmatch(js, -1) {
		if !strings.Contains(js, "async function render"+capitalise(m[1])+"(") {
			t.Errorf("render() dispatches to %q but there is no renderer for it", m[1])
		}
	}
}

// referencedIDs finds the element ids the script selects.
var idUse = regexp.MustCompile(`\$\("#([a-zA-Z0-9_-]+)"\)`)

func referencedIDs(js string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range idUse.FindAllStringSubmatch(js, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

/* --- helpers --- */

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	rest := s[i+len(start):]
	j := strings.Index(rest, end)
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// capitalise upper-cases the first letter, matching the camelCase renderer names.
func capitalise(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

var attrRe = regexp.MustCompile(`([a-zA-Z-]+)="([^"]*)"`)

func attrValue(tag, name string) string {
	for _, m := range attrRe.FindAllStringSubmatch(tag, -1) {
		if m[1] == name {
			return m[2]
		}
	}
	return ""
}
