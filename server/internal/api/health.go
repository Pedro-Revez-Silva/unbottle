package api

import (
	"context"
	"log/slog"
	"net/http"
	"os/exec"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

// Health serves GET /healthz and /readyz. They need no authentication.
func (s *Server) Health() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	return mux
}

// healthz is liveness only: the process is up and serving. It touches nothing else, so a
// slow database or object store never gets a healthy container restarted.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type check struct {
	Status   string `json:"status"` // ok | fail | disabled
	Required bool   `json:"required"`
	Error    string `json:"error,omitempty"`
}

// readyz reports whether Unbottle can serve traffic: the database answers, git is installed,
// and media storage is reachable when configured. ffmpeg is reported but optional, since
// only video processing needs it.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	checks := map[string]check{}
	result := func(name string, required bool, err error) {
		c := check{Status: "ok", Required: required}
		if err != nil {
			c.Status, c.Error = "fail", err.Error()
		}
		checks[name] = c
	}

	result("database", true, s.DB.QueryRowContext(ctx, `SELECT 1`).Scan(new(int)))
	_, err := exec.LookPath("git")
	result("git", true, err)
	switch {
	case s.StorageErr != nil:
		result("storage", true, s.StorageErr)
	case s.Store == nil:
		checks["storage"] = check{Status: "disabled"}
	default:
		var err error
		if p, ok := s.Store.(storage.Pinger); ok {
			err = p.Ping(ctx)
		}
		result("storage", true, err)
	}
	if s.Store != nil {
		_, err := exec.LookPath("ffmpeg")
		result("ffmpeg", false, err)
	}

	// Public and unauthenticated: only coarse status. Failure details go to the log, and
	// sync activity (which reveals tenants' work) is shown to signed-in users at /api/sync.
	for name, c := range checks {
		if c.Error != "" {
			slog.WarnContext(ctx, "readiness check failed", "check", name, "err", c.Error)
			c.Error = ""
			checks[name] = c
		}
	}

	status, code := "ok", http.StatusOK
	for _, c := range checks {
		if c.Required && c.Status == "fail" {
			status, code = "fail", http.StatusServiceUnavailable
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, code, map[string]any{"status": status, "checks": checks})
}
