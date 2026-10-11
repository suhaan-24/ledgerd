package api

import (
	"context"
	"net/http"
	"time"
)

// handleHealthz is the liveness probe: "is the process alive and able to
// serve HTTP?". It deliberately does NOT touch the database. If it did, a
// database outage would make Kubernetes restart every healthy replica, which
// fixes nothing and adds a restart storm on top of the outage.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz is the readiness probe: "should this replica receive traffic
// right now?". It fails when the database is unreachable, so the load
// balancer routes around this replica without restarting it.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() {
		writeError(w, http.StatusServiceUnavailable, "shutting_down", "this instance is shutting down")
		return
	}
	// Bound the check: a probe that hangs is worse than one that fails.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := s.db.Ping(ctx); err != nil {
		s.log.WarnContext(ctx, "readiness check failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "not_ready", "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}
