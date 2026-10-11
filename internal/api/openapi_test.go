package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	apispec "github.com/suhaan-24/ledgerd/api"
)

// TestRoutesMatchOpenAPISpec fails when the router and api/openapi.yaml
// disagree, in either direction:
//   - a route exists in code but is missing from the spec (undocumented API), or
//   - the spec documents an operation the server does not implement.
//
// CI runs this as its own named step so a failure is obvious.
func TestRoutesMatchOpenAPISpec(t *testing.T) {
	t.Parallel()

	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(apispec.OpenAPI, &spec); err != nil {
		t.Fatalf("parse api/openapi.yaml: %v", err)
	}

	httpMethods := []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}
	var documented []string
	for path, item := range spec.Paths {
		for key := range item {
			// Path items may also hold "parameters", "summary", etc.
			if slices.Contains(httpMethods, key) {
				documented = append(documented, strings.ToUpper(key)+" "+path)
			}
		}
	}

	// Go patterns and OpenAPI paths share the {name} wildcard syntax; only
	// the Go-specific {$} (exact match) marker needs removing.
	var routed []string
	for _, p := range newTestServer(fakePinger{}).APIRoutes() {
		routed = append(routed, strings.ReplaceAll(p, "{$}", ""))
	}

	for _, r := range routed {
		if !slices.Contains(documented, r) {
			t.Errorf("route %q is registered in the router but missing from api/openapi.yaml", r)
		}
	}
	for _, d := range documented {
		if !slices.Contains(routed, d) {
			t.Errorf("operation %q is in api/openapi.yaml but not registered in the router", d)
		}
	}
}

func TestDocsServed(t *testing.T) {
	t.Parallel()
	s := newTestServer(fakePinger{})
	cases := []struct {
		path, contentType string
	}{
		{"/docs", "text/html"},
		{"/docs/", "text/html"},
		{"/docs/openapi.yaml", "application/yaml"},
		{"/docs/swagger-ui.css", "text/css"},
		{"/docs/swagger-ui-bundle.js", "javascript"},
		{"/docs/init.js", "javascript"},
	}
	for _, c := range cases {
		rec := do(t, s, http.MethodGet, c.path)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status %d", c.path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, c.contentType) {
			t.Errorf("GET %s: Content-Type %q, want %s", c.path, ct, c.contentType)
		}
	}
	if rec := do(t, s, http.MethodGet, "/docs/missing.js"); rec.Code != http.StatusNotFound {
		t.Errorf("missing asset: status %d, want 404", rec.Code)
	}
}
