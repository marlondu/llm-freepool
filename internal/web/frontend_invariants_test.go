// Frontend static invariants: cheap static checks over the contents of web/src.
//
// Why Go: they have to run in `go test ./...`, and pulling in a JS runtime would
// break the zero-third-party-dependency constraint (D18 keeps that on the Go side
// deliberately). None of these needs to understand JavaScript — they are all
// "does this string appear in the file" questions, which `go/parser` can answer
// reliably by reading the import block and scanning the template.
//
// The failure mode each one guards against is **silent**: `vite build` passes, the
// page renders, nothing throws, and the operator sees a slightly wrong console.
// That is why they exist rather than a lint rule — a lint rule that is not run in
// CI is documentation.
//
// Each test's doc comment names the real occurrence. That is the part worth
// keeping: a check nobody can remember hitting is a check that gets "simplified"
// away the first time it is inconvenient.

package web

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// srcDir is web/src, located relative to this package (internal/web).
func srcDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join("..", "..", "web", "src")
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("web/src not found at %s: %v", dir, err)
	}
	return dir
}

// vueFiles returns every .vue file under web/src, relative to it.
func vueFiles(t *testing.T) []string {
	t.Helper()
	root := srcDir(t)
	var out []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(p, ".vue") {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking web/src: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("no .vue files found under web/src — the tree moved and this test is now vacuous")
	}
	sort.Strings(out)
	return out
}

func readSrc(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(srcDir(t), rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

var (
	// <BaseFoo …> — PascalCase components used in a template.
	componentUseRe = regexp.MustCompile(`<([A-Z][A-Za-z0-9]*)[\s/>]`)
	// import BaseFoo from … — the only way a component resolves.
	componentImportRe = regexp.MustCompile(`(?m)^\s*import\s+([A-Z][A-Za-z0-9]*)\s+from\s`)
)

// globallyRegistered are provided by app.use(router) rather than by an import, and
// Vue resolves them at runtime. Treating them as missing imports would be a false
// positive on every single file, which is how a check gets switched off.
var globallyRegistered = map[string]bool{
	"RouterLink": true,
	"RouterView": true,
	"Router":     true,
}

// codeLines returns the file's lines with comments and blank lines dropped.
//
// Nearly every one of these checks is about *code*, and prose that mentions the
// pattern is documentation — AccessGate's own header shows how a check like this
// reports a false positive that looks exactly like a true one.
func codeLines(src string) []struct {
	n    int
	text string
} {
	var out []struct {
		n    int
		text string
	}
	lines := strings.Split(src, "\n")
	inBlock := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if inBlock {
			if strings.Contains(t, "*/") {
				inBlock = false
			}
			continue
		}
		if strings.HasPrefix(t, "/*") {
			if !strings.Contains(t, "*/") {
				inBlock = true
			}
			continue
		}
		if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "*") {
			continue
		}
		out = append(out, struct {
			n    int
			text string
		}{i + 1, l})
	}
	return out
}

// TestComponentsAreImported guards the failure that has already happened four times
// (BaseButton in Keys.vue, BaseDialog in Users.vue, BaseCard+BaseButton in Policy.vue,
// BaseCheck+BaseInput in Policy.vue): a component used in the template but never
// imported.
//
// Vue does not fail on this. `<BaseButton>` renders as the unknown element
// `<basebutton>` — the page comes up, the build is green, nothing throws, and the
// only symptom is that **the button cannot be clicked**. For a submit button that
// means the form is submittable only by pressing Enter inside a text field, which
// looks like a broken form rather than a missing import.
func TestComponentsAreImported(t *testing.T) {
	for _, rel := range vueFiles(t) {
		src := readSrc(t, rel)

		imported := map[string]bool{}
		for _, m := range componentImportRe.FindAllStringSubmatch(src, -1) {
			imported[m[1]] = true
		}

		used := map[string]bool{}
		for _, cl := range codeLines(src) {
			for _, m := range componentUseRe.FindAllStringSubmatch(cl.text, -1) {
				used[m[1]] = true
			}
		}

		var missing []string
		for name := range used {
			if !imported[name] && !globallyRegistered[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			t.Errorf("%s: used in the template but never imported: %s\n"+
				"  Vue renders these as unknown elements (<%s>), so the page looks fine\n"+
				"  while the control does not work. Add the import.",
				rel, strings.Join(missing, ", "), strings.ToLower(missing[0]))
		}
	}
}

// NOT TESTED HERE: "row field built as HTML but its column lacks html: true".
//
// It has bitten three times (Overview "enabled", Users "username", Users "usage"), so
// it was worth writing — and then worth deleting, because it cannot be made reliable.
//
// The failure it guards is a row value built as HTML whose column definition forgot
// `html: true`. BaseTable renders non-HTML columns with `{{ }}`, so the tags appear
// **as text**: a table reading `<strong>root</strong>`. Not an error state anywhere.
//
// Why a regex cannot find it: row fields are routinely assigned from a variable
// rather than a literal —

//	usage: usageText,          // usageText is the HTML, built three lines up
//	state: s.missing_secret ? '<span class="badge…">' : …,   // a literal
//
// Anchoring on literals catches the second and misses the first (which is the one
// that actually broke). Scanning "the assignment plus the next few lines" catches
// both and also drags in every unrelated line of the object literal — 35 findings,
// 34 of them false.
//
// Deciding whether a field is HTML needs dataflow, which is beyond a regex and not
// worth a JS toolchain for one rule. **A check that reports 35 items where 1 is real
// is worse than no check**: it trains people to ignore it, and the next real finding
// goes unread with it.
//
// Where it is actually caught instead: the rendered output. A column missing
// `html: true` shows up in the accessibility snapshot as a StaticText whose value
// starts with `<` — see the per-page check in T28's verification, which looks for
// exactly that. That checks the symptom rather than the cause, which is why it needs
// no static analysis at all.

var (
	// HTML tags inside JavaScript string literals. Requiring the opening quote is what
	// separates these from template markup: `<span class="muted">` in a template is
	// reached by scoped CSS, while the same span built inside a `rows = computed(…)`
	// string lands in v-html and is not.
	//
	// The version without the requirement matched 0 real findings and 6 false ones
	// (every scoped `.muted` / `.scope` / `.stat__n` in the app), because it could
	// start at the whitespace before the template's own tag.
	vHTMLClassRe = regexp.MustCompile("[`'\"][^`'\"]`<(?:span|button|code)\\s+class=\"([^\"]+)\"")
)

// TestVHTMLClassesAreGlobal guards a failure that has happened three times
// (`.badge` in Overview, `.meter` there too, `.muted-inline` in Models).
//
// `v-html` content is not touched by `scoped` CSS, so a class defined in a
// component's `<style scoped>` silently does nothing there. The result is a table
// cell whose badge has no background, no padding and no radius — visually plain text
// that still carries the right words, so nothing looks broken enough to investigate.
func TestVHTMLClassesAreGlobal(t *testing.T) {
	tokens := readSrc(t, "tokens.js")

	for _, rel := range vueFiles(t) {
		src := readSrc(t, rel)
		if !strings.Contains(src, "BaseTable") && !strings.Contains(src, "v-html") {
			continue
		}
		used := map[string]bool{}
		for _, cl := range codeLines(src) {
			for _, m := range vHTMLClassRe.FindAllStringSubmatch(cl.text, -1) {
				for _, c := range strings.Fields(m[1]) {
					// Interpolated class names (`badge--${tone}`) cannot be checked
					// statically; the prefix is checked by hand in tokens.js.
					if strings.Contains(c, "$") {
						continue
					}
					used[c] = true
				}
			}
		}
		var missing []string
		for c := range used {
			// Defined as `.c {` or `.c,` or `.c:` somewhere in tokens.js.
			if !regexp.MustCompile(`\.` + regexp.QuoteMeta(c) + `\s*[,{:]`).MatchString(tokens) {
				missing = append(missing, c)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			t.Errorf("%s: classes used inside v-html but not defined in tokens.js: %s\n"+
				"  v-html content is not reached by scoped CSS, so these render unstyled.",
				rel, strings.Join(missing, ", "))
		}
	}
}

var (
	// toast("…", true) / toast(`…`, false) — the pre-Vue signature.
	badToastArgRe = regexp.MustCompile(`\btoast\([^)]*,\s*(true|false)\s*\)`)
	// toastError("…", …) — it takes one argument.
	extraToastArgRe = regexp.MustCompile(`\btoastError\([^)]*,[^)]*\)`)
)

// TestToastCallSignatures guards a failure that shipped three call sites (two in
// Tasks.vue, one in Keys.vue): `toast(msg, true)`, copied from the old console's
// `toast(message, isError)` signature.
//
// The current signature is `toast(message, { tone, sticky })`. Passing `true` makes
// the destructuring `{ tone = 'neutral', sticky = false } = true` yield two
// `undefined`s, so **both defaults apply**: an operation that failed is reported as
// a neutral notice that disappears after four seconds. No exception, no console
// error — the console just states the opposite of what happened.
func TestToastCallSignatures(t *testing.T) {
	for _, rel := range vueFiles(t) {
		src := readSrc(t, rel)
		for _, cl := range codeLines(src) {
			// The specific bad shape: a literal boolean as the second argument.
			if badToastArgRe.MatchString(cl.text) {
				t.Errorf("%s:%d: `toast(msg, true)` is the old console's signature.\n"+
					"  The second argument is now an options object, so `true` destructures to\n"+
					"  two undefineds and the error is shown as a neutral 4-second toast.\n"+
					"  Use toastError(msg).", rel, cl.n)
			}
			// toastError takes no options at all: it is the sticky/danger shorthand.
			if extraToastArgRe.MatchString(cl.text) {
				t.Errorf("%s:%d: toastError takes only a message; it already implies\n"+
					"  tone=danger and sticky. Found: %s", rel, cl.n, strings.TrimSpace(cl.text))
			}
		}
	}
}

// TestOwnerIDIsNotAFilter guards FR-14.7 from the client side.
//
// The point is deliberately **narrow**. `owner_id` appears in Keys.vue three times,
// all of them legitimate display (the owner column, the "system-level" marker, the
// one-time card's owner line). A test that banned the string outright would flag
// those, and the response would be to delete the owner column to make the test pass —
// the test punishing the behaviour it exists to protect.
//
// What is banned is ownership used as a *filter*: inside .filter(, or in a
// comparison that decides whether a row is dropped. That is the "filter after the
// fact" shape AGENTS.md forbids, because it narrows an already-paged response.
func TestOwnerIDIsNotAFilter(t *testing.T) {
	for _, rel := range append(vueFiles(t), "pages/Keys.vue") {
		src := readSrc(t, rel)
		lines := strings.Split(src, "\n")
		for i, line := range lines {
			if !strings.Contains(line, "owner_id") {
				continue
			}
			// Ignore comment-only lines: the rationale is allowed to name it.
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
				continue
			}
			if strings.Contains(line, ".filter(") {
				t.Errorf("%s:%d: owner_id inside .filter( — ownership filtering is the\n"+
					"  server's job (FR-14.7). Filtering here would narrow an already-paged\n"+
					"  response, which reads as \"these are all the keys\" when it is not.",
					rel, i+1)
			}
			if strings.Contains(line, "!==") || strings.Contains(line, "===") {
				t.Errorf("%s:%d: owner_id in a comparison: %s\n"+
					"  If this decides whether a row renders, that is filtering by owner in\n"+
					"  the client. Displaying an owner is fine; deciding who can see is not.",
					rel, i+1, strings.TrimSpace(trimmed))
			}
		}
	}
}

// TestNoRoleBranching guards FR-15.5's "no role branches in the frontend".
//
// The scope is deliberately narrow, for the same reason as the owner_id check: the
// dangerous thing is deciding **the caller's** permissions from a role name. Two
// things that look similar are fine and must not be flagged:
//
//   - Displaying a role: `session.me.role` in the identity line, `u.role === 'admin'`
//     when building the badge for *someone else's* row, `btn.dataset.role === 'admin'`
//     to label the button that will demote *that* account. None of these decides what
//     the viewer may do.
//
//   - Deciding the viewer's abilities from a role name: `v-if="session.me.role ===
//     'admin'"`. That is a second copy of the permission matrix, with no test watching
//     it, and it fails by looking fine while the server refuses every call.
//
// So the patterns below all require the *session's* role on the left-hand side.
func TestNoRoleBranching(t *testing.T) {
	// A session role in a comparison, a boolean context, or a ternary condition.
	banned := []*regexp.Regexp{
		regexp.MustCompile(`session\.me\.role\s*(===|!==|==|!=)`),
		regexp.MustCompile(`session\.me\.role\s*[?&|]`),
		regexp.MustCompile(`[?&|]\s*session\.me\.role\b`),
		regexp.MustCompile(`!\s*session\.me\.role\b`),
		regexp.MustCompile(`session\.me\.role\s*\?`),
		// A v-if / :disabled / :class whose expression mentions the session role.
		regexp.MustCompile(`(?:v-if|:disabled|:class|:value)\s*=\s*"[^"]*session\.me\.role[^"]*(===|!==|[?&]|\bif\b)`),
	}
	// `me.role` without the `session.` prefix is still the session's role when it is
	// the imported reactive object — but a row field is usually `u.role` or `k.role`,
	// so matching the bare `me.` prefix is safe.
	banned = append(banned,
		regexp.MustCompile(`\bme\.role\s*(===|!==)`),
		regexp.MustCompile(`\bme\.role\s*[?&|]`),
		regexp.MustCompile(`[?&|]\s*\bme\.role\b`),
	)

	for _, rel := range append(vueFiles(t), "session.js", "router-guard.js", "useResource.js") {
		src := readSrc(t, rel)
		for _, cl := range codeLines(src) {
			for _, re := range banned {
				if re.MatchString(cl.text) {
					t.Errorf("%s:%d: deciding the caller's abilities from a role name: %s\n"+
						"  Ask can()/allows() instead. A role check is a second copy of the\n"+
						"  permission matrix that nothing keeps in sync, and it fails by\n"+
						"  looking fine while the server refuses every call.\n"+
						"  (Displaying a role, or branching on someone *else's* role, is fine.)",
						rel, cl.n, strings.TrimSpace(strings.TrimPrefix(cl.text, strings.TrimLeft(cl.text, " \t"))))
				}
			}
		}
	}
}
