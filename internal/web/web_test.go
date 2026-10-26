package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The console is a built Vue SPA embedded in this binary, so the properties worth
// testing here are the ones that fail *silently*: an embed pattern that skips a
// file, a dist that was never rebuilt, a base path that makes the bundle unloadable.
// Each of those leaves `go build` green and the console blank.
//
// The permission invariants that used to live here were dropped in T19 together with
// the static markup they read (index.html no longer contains data-cap attributes),
// which left them unasserted for six tasks. They are back in T27, split across two
// files because the declarations moved to two places:
//
//	internal/admin/session_info_test.go  — the cross-checks against the server's own
//	                                      capability vocabulary, reading web/src/gateway-access.json
//	internal/web/frontend_invariants_test.go — what the Vue source does with those
//	                                      declarations
//
// The eight invariants from §1.2 of docs/requirements-20260929.md map like this:
//
//	tab declares a capability           admin: TestConsoleTabsAreReachableAndRolesDiffer
//	form gated or justified            admin: TestUngatedActionsAreJustified
//	capability names exist server-side  admin: TestEveryCapabilityNamedInTheConsoleExists
//	some tab hidden from user           admin: TestConsoleTabsAreReachableAndRolesDiffer
//	no branching on the caller's role   web:   TestNoRoleBranching
//	ownership not filtered in browser   web:   TestOwnerIDIsNotAFilter
//	forced change learned from /session web:   TestForcedPasswordChangeComesFromSession
//	every scripted id exists           —     GONE with the static markup (SPA has none);
//	                                             recorded in §1.2, not faked
//	assets served and not cached       this file: TestHandlerServesTheConsole
//
// One invariant that was added while restoring them is not in §1.2: the T19 through
// T26 tasks each shipped one silently-broken frontend construct (a component used
// without an import, a column built as HTML without html: true, a toast called with
// the pre-Vue signature). Those four checks live in frontend_invariants_test.go too.

func distPath(parts ...string) string {
	return filepath.Join(append([]string{distDir}, parts...)...)
}

func get(t *testing.T, urlPath string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler("/admin").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, urlPath, nil))
	return rec
}

// TestHandlerServesTheConsole is the smoke test: a deployment whose console assets
// are missing passes every API check, and an operator finds out at the worst moment.
func TestHandlerServesTheConsole(t *testing.T) {
	if rec := get(t, "/admin/"); rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/ = %d, want 200", rec.Code)
	} else if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("index content-type = %q, want text/html", ct)
	} else if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("index Cache-Control = %q, want no-store: it names the current hashed "+
			"assets, so caching it is how a deploy leaves browsers on the old bundle", cc)
	}

	// The hashed assets, found rather than hard-coded: a hard-coded name would make
	// this test fail on every rebuild instead of telling you something.
	index, err := os.ReadFile(distPath(indexFile))
	if err != nil {
		t.Fatalf("read built index.html: %v", err)
	}
	refs := assetRefs(string(index))
	if len(refs) == 0 {
		t.Fatal("built index.html references no assets; the build or the base path is wrong")
	}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			rec := get(t, ref)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200: index.html points at a file that is not embedded", ref, rec.Code)
			}
			if rec.Body.Len() == 0 {
				t.Error("empty body")
			}
		})
	}
}

// assetRefs pulls the /admin-absolute asset paths out of the built index.
var assetRefRe = regexp.MustCompile(`(?:src|href)="(/admin/[^"]+)"`)

func assetRefs(index string) []string {
	var out []string
	for _, m := range assetRefRe.FindAllStringSubmatch(index, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

// TestEmbeddedSetMatchesTheBuiltDirectory catches the two silent failures this
// package can produce, both of which otherwise present as "the console is blank":
//
//   - an embed pattern that skips entries whose name starts with "." or "_" (the
//     .vite/ directory is in dist, and a plain `dist` pattern drops it silently);
//   - a dist directory that was never rebuilt after a frontend change, so the
//     binary serves the previous bundle while the source tree has moved on.
func TestEmbeddedSetMatchesTheBuiltDirectory(t *testing.T) {
	onDisk := map[string]bool{}
	err := filepath.WalkDir(distDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(distDir, p)
		onDisk[filepath.ToSlash(rel)] = true
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", distDir, err)
	}
	if len(onDisk) == 0 {
		t.Fatalf("%s is empty; run `make web` before building the Go binary", distDir)
	}

	embedded := EmbeddedFiles()
	if len(embedded) == 0 {
		t.Fatal("nothing is embedded; check the go:embed pattern in web.go")
	}
	for _, name := range embedded {
		if !onDisk[name] {
			t.Errorf("%q is embedded but not on disk", name)
		}
	}
	for name := range onDisk {
		if !contains(embedded, name) {
			t.Errorf("%q is in %s but not embedded — the go:embed pattern is "+
				"skipping it (a name starting with . or _ is skipped silently; "+
				"the pattern must stay all:%s)", name, distDir, distDir)
		}
	}
	// The entry document is not optional; without it the console is a 404 at every
	// path.
	if !contains(embedded, indexFile) {
		t.Errorf("%s is not embedded", indexFile)
	}
}

// TestIndexReferencesOnlyEmbeddedAssets is the same check from the other end, and
// it is the one that catches a wrong `base`: if the bundle is referenced as
// /assets/... instead of /admin/assets/..., the handler strips the prefix and looks
// for a path that does not exist, and the page renders as an empty div.
func TestIndexReferencesOnlyEmbeddedAssets(t *testing.T) {
	index, err := os.ReadFile(distPath(indexFile))
	if err != nil {
		t.Fatalf("read built index.html: %v", err)
	}
	embedded := EmbeddedFiles()
	for _, ref := range assetRefs(string(index)) {
		rel, ok := strings.CutPrefix(ref, "/admin/")
		if !ok {
			t.Errorf("index.html references %q, which is not under /admin/; the "+
				"vite base must match the console mount point", ref)
			continue
		}
		if !contains(embedded, rel) {
			t.Errorf("index.html references %s but only %v are embedded", ref, embedded)
		}
	}
	// And it must not reach for a CDN: the console has to work on a host with no
	// outbound network, which is the whole reason the assets are embedded.
	for _, bad := range []string{"http://", "https://", "//cdn"} {
		if strings.Contains(string(index), bad) {
			t.Errorf("index.html contains %q; the console must not load anything external", bad)
		}
	}
}

// TestUnknownPathIs404 records the measurement behind hash routing.
//
// The console uses createWebHashHistory, so a deep link is /admin/#/keys and only
// /admin/ ever reaches this handler. Had the console used history routing, this
// would have to return index.html for unknown paths instead — and a test would have
// to say so, because the difference between 404 and index.html is invisible until
// someone refreshes a deep link.
func TestUnknownPathIs404(t *testing.T) {
	for _, p := range []string{"/admin/keys", "/admin/nope.js", "/admin/api/anything"} {
		if rec := get(t, p); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 (the console is hash-routed, so this "+
				"path really is a mistake)", p, rec.Code)
		}
	}
}

// TestCacheHeaders is the deployment-relevant half: hashed assets are immutable for
// a year, the entry document is not cached at all.
func TestCacheHeaders(t *testing.T) {
	index, err := os.ReadFile(distPath(indexFile))
	if err != nil {
		t.Fatalf("read built index.html: %v", err)
	}
	refs := assetRefs(string(index))
	if len(refs) == 0 {
		t.Fatal("no asset references to check")
	}
	for _, ref := range refs {
		rec := get(t, ref)
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Errorf("GET %s Cache-Control = %q, want immutable: Vite puts a content "+
				"hash in the filename, so a changed asset is a changed URL", ref, cc)
		}
	}
	if cc := get(t, "/admin/").Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Error("the entry document must not be cached immutably")
	}
}

// TestManifestIsEmbeddedAndListsTheBundle ties the built manifest to the binary, so
// "which build is in here?" is answerable from a running host.
func TestManifestIsEmbeddedAndListsTheBundle(t *testing.T) {
	raw, err := fs.ReadFile(assets, distDir+"/.vite/manifest.json")
	if err != nil {
		t.Fatalf("manifest not embedded (%v); the embed pattern must be all:%s — a "+
			"plain directory pattern skips dot-prefixed entries silently",
			err, distDir)
	}
	// The manifest maps an entry source to the bundle it produced plus the CSS that
	// entry pulled in. Both have to be embedded, or the binary serves an index that
	// points at files it does not contain.
	var manifest map[string]struct {
		File    string   `json:"file"`
		IsEntry bool     `json:"isEntry"`
		CSS     []string `json:"css"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	embedded := EmbeddedFiles()
	entries := 0
	for src, out := range manifest {
		if !out.IsEntry || out.File == "" {
			continue
		}
		entries++
		if !contains(embedded, out.File) {
			t.Errorf("entry %q builds to %q, which is not embedded (embedded: %v)",
				src, out.File, embedded)
		}
		for _, css := range out.CSS {
			if !contains(embedded, css) {
				t.Errorf("entry %q needs stylesheet %q, which is not embedded", src, css)
			}
		}
	}
	if entries == 0 {
		t.Error("the manifest marks no entry; the build output is not what the manifest describes")
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
