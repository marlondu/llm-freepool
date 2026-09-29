// Package web serves the embedded management console (FR-9).
//
// The console is a Vue 3 single-page app built by Vite into ../web/dist, and that
// directory is compiled into this binary with go:embed. The build products therefore
// ship inside the single static binary: deployment stays one file, and the target
// host needs no toolchain (no Go, no Node — see docs/DEPLOY.md).
//
// The one thing to know when editing this file: go:embed's plain directory pattern
// silently skips entries whose name starts with "." or "_", so it is written as
// all:dist. Getting that wrong does not fail the build — it quietly leaves files out
// of the binary, which is the worst way to find out.
package web

import (
	"bytes"
	"embed"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"
)

//go:embed all:dist
var assets embed.FS

// distDir is the embedded root. It is a variable so tests can enumerate it rather
// than repeating the literal.
const distDir = "dist"

// indexFile is the SPA entry document.
const indexFile = "index.html"

// immutableMaxAge is how long a content-hashed asset may be cached.
//
// Vite puts a hash of the contents in every asset filename, so a changed asset is a
// changed URL. Caching them for a year is therefore safe, and it matters more here
// than it would on an ordinary site: the console is re-fetched on every visit by an
// operator who wants the current state, and the entry document must not be the
// thing being cached.
const immutableMaxAge = "public, max-age=31536000, immutable"

// contentTypes covers what a Vite build emits. http.FileServer's own table is
// consulted first; this only pins the two types the console actually ships, because
// the whole point of embedding is that the file is served identically no matter what
// mime database the target host happens to carry.
var contentTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".svg":   "image/svg+xml",
	".woff2": "font/woff2",
}

// Handler serves the console under prefix (normally "/admin").
//
// The static files are public: they contain no secrets, and the console shows a login
// form until the API rejects its requests. Every actual operation goes through
// /admin/api/*, which is authenticated.
//
// Routing is the console's own problem: it uses hash routing (#/keys), so a deep
// link never reaches this handler. Any unknown path under the prefix is a genuine
// 404, which is why no SPA fallback is needed here — see
// docs/requirements-20260929.md §2.4 for the measurement behind that decision.
func Handler(prefix string) http.Handler {
	sub, err := fs.Sub(assets, distDir)
	if err != nil {
		// The embed pattern is compile-time checked, so this cannot happen.
		panic(err)
	}

	return http.StripPrefix(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" || name == indexFile {
			serveIndex(w, r, sub)
			return
		}
		serveFile(w, r, sub, name)
	}))
}

func serveIndex(w http.ResponseWriter, r *http.Request, sub fs.FS) {
	data, err := fs.ReadFile(sub, indexFile)
	if err != nil {
		http.Error(w, "console assets are missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentTypes[".html"])
	// The entry document is never cached: it names the current hashed assets, so
	// caching it is how a deploy leaves browsers loading a bundle from the build
	// before it.
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, indexFile, zeroModTime, bytesReader(data))
}

func serveFile(w http.ResponseWriter, r *http.Request, sub fs.FS, name string) {
	// Reject anything that tries to climb out of the embedded tree before the
	// filesystem sees it. fs.ValidPath already refuses such a name, but refusing
	// here means the answer is a plain 404 rather than whatever the FS layer decides
	// to return.
	if !fs.ValidPath(name) {
		http.NotFound(w, r)
		return
	}
	// Read rather than hand the fs.File to ServeContent: an embed.FS file has no
	// Seek, and the whole console is around 100 KB, so holding one asset in memory
	// costs nothing measurable and buys the Content-Type and cache handling below.
	data, err := fs.ReadFile(sub, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if ct, ok := contentTypes[strings.ToLower(path.Ext(name))]; ok {
		w.Header().Set("Content-Type", ct)
	}
	// Only hashed asset paths are immutable. A file without a hash in its name
	// (the manifest, say) must not be pinned for a year.
	if isHashedAsset(name) {
		w.Header().Set("Cache-Control", immutableMaxAge)
	}
	http.ServeContent(w, r, name, zeroModTime, bytesReader(data))
}

// isHashedAsset reports whether the filename carries a Vite content hash, which is
// what makes a long cache safe.
func isHashedAsset(name string) bool {
	base := path.Base(name)
	ext := path.Ext(base)
	if ext == "" {
		return false
	}
	stem := strings.TrimSuffix(base, ext)
	// Vite's default pattern is <name>-<8+ base64url chars>, and a dot inside the
	// stem means the extension itself was split, not a hash.
	if i := strings.LastIndex(stem, "."); i >= 0 {
		return false
	}
	_, hash, found := strings.Cut(stem, "-")
	return found && len(hash) >= 8
}

// zeroModTime is the modification time reported for embedded files.
//
// There is no real one: the files are inside the binary, and the build that produced
// them may be months old. Passing the zero time makes http.ServeContent skip
// Last-Modified handling rather than advertise a build time that would be a lie.
var zeroModTime = time.Time{}

// bytesReader adapts a byte slice to the io.ReadSeeker that ServeContent wants.
func bytesReader(b []byte) io.ReadSeeker { return bytes.NewReader(b) }

// EmbeddedFiles lists every file compiled into the binary, as slash-separated paths
// relative to the console root.
//
// It is exported for tests: the failures it guards against are an embed pattern that
// silently skips a file (a dot-prefixed directory being the likely one) and a dist
// directory that was never rebuilt after a frontend change. Both leave `go build`
// green and the console broken, which is the worst combination there is, so the
// embedded set is worth being able to assert on.
func EmbeddedFiles() []string {
	var out []string
	_ = fs.WalkDir(assets, distDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if rel, ok := strings.CutPrefix(p, distDir+"/"); ok {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}
