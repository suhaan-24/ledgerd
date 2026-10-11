package api

import (
	"io/fs"
	"net/http"

	apispec "github.com/suhaan-24/ledgerd/api"
)

// docsRoutes serves Swagger UI at /docs and the raw spec at
// /docs/openapi.yaml, all from files embedded in the binary.
func (s *Server) docsRoutes() {
	ui, err := fs.Sub(apispec.SwaggerUI, "swagger-ui")
	if err != nil {
		// Only possible if the embed directive and this path disagree,
		// which is a build-time mistake, so fail loudly at startup.
		panic("docs: " + err.Error())
	}
	index, err := fs.ReadFile(ui, "index.html")
	if err != nil {
		panic("docs: " + err.Error())
	}

	serveIndex := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
	}
	s.mux.HandleFunc("GET /docs", serveIndex)
	s.mux.HandleFunc("GET /docs/{$}", serveIndex)

	s.mux.HandleFunc("GET /docs/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(apispec.OpenAPI)
	})

	// CSS, JS and the favicon.
	s.mux.Handle("GET /docs/", http.StripPrefix("/docs", http.FileServerFS(ui)))
}
