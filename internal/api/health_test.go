package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

func newTestServer(p Pinger) *Server {
	return New(Deps{Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), DB: p})
}

func do(t *testing.T, s *Server, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body errorBody
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return body.Error.Code
}

func TestHealthz(t *testing.T) {
	t.Parallel()
	// Liveness must pass even when the database is down.
	s := newTestServer(fakePinger{err: errors.New("db down")})
	rec := do(t, s, http.MethodGet, "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestReadyz(t *testing.T) {
	t.Parallel()
	ok := do(t, newTestServer(fakePinger{}), http.MethodGet, "/readyz")
	if ok.Code != http.StatusOK {
		t.Errorf("healthy db: status = %d, want 200", ok.Code)
	}

	down := do(t, newTestServer(fakePinger{err: errors.New("boom")}), http.MethodGet, "/readyz")
	if down.Code != http.StatusServiceUnavailable {
		t.Errorf("db down: status = %d, want 503", down.Code)
	}
	if code := errorCode(t, down); code != "not_ready" {
		t.Errorf("code = %q, want not_ready", code)
	}
}

func TestUnknownRouteIsJSON404(t *testing.T) {
	t.Parallel()
	rec := do(t, newTestServer(fakePinger{}), http.MethodGet, "/nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if code := errorCode(t, rec); code != "not_found" {
		t.Errorf("code = %q, want not_found", code)
	}
}

func TestWrongMethodIsJSON405(t *testing.T) {
	t.Parallel()
	rec := do(t, newTestServer(fakePinger{}), http.MethodPost, "/healthz")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != "GET" {
		t.Errorf("Allow = %q, want GET", allow)
	}
	if code := errorCode(t, rec); code != "method_not_allowed" {
		t.Errorf("code = %q", code)
	}
}
