// Package web serves the embedded management console (FR-9).
//
// The console is plain HTML/CSS/JS with no build step and no external CDN, so
// it ships inside the single binary and works offline.
package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed assets/*
var assets embed.FS

// Handler serves the console under prefix (normally "/admin").
//
// The static files are public: they contain no secrets, and the console shows a
// login form until the API rejects its requests. Every actual operation goes
// through /admin/api/*, which is authenticated.
func Handler(prefix string) http.Handler {
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		// The embed pattern is compile-time checked, so this cannot happen.
		panic(err)
	}

	files := http.FileServer(http.FS(sub))
	mux := http.NewServeMux()
	mux.Handle("/", files)

	// Mount under the prefix: /admin -> the console, /admin/ and deeper paths
	// serve assets. ServeMux strips nothing, so strip it ourselves.
	strip := http.StripPrefix(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || r.URL.Path == "/" {
			serveIndex(w, r, sub)
			return
		}
		files.ServeHTTP(w, r)
	}))
	return strip
}

func serveIndex(w http.ResponseWriter, r *http.Request, sub fs.FS) {
	data, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		http.Error(w, "console assets are missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
