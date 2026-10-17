// Package web is the optional demo page served at GET /. It is static HTML
// and vanilla JavaScript that call the public API exactly like any other
// client; there is no server-side code here beyond serving two files.
package web

import (
	_ "embed"
	"net/http"
)

var (
	//go:embed index.html
	index []byte
	//go:embed app.js
	appJS []byte
)

// Handler serves "/" (the page) and "/app.js" (its script). The script is a
// separate file because the server's Content-Security-Policy forbids inline
// scripts.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(appJS)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(index)
		}
	})
}
