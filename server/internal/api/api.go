package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"

	"github.com/Pedro-Revez-Silva/lens/server/internal/diff"
	"github.com/Pedro-Revez-Silva/lens/server/internal/gh"
	"github.com/Pedro-Revez-Silva/lens/server/internal/media"
	"github.com/Pedro-Revez-Silva/lens/server/internal/storage"
)

type Server struct {
	DB            *sql.DB
	MirrorRoot    string
	GitEnv        []string
	Cache         *diff.Cache
	GH            *gh.Client // nil when no token: Lens works local-only
	Store         *storage.Store
	Media         *media.Processor
	PublicURL     string
	WebhookSecret string
	Events        *Hub

	mirrors sync.Map // repo name -> *gitx.Mirror
	checks  checksCache
}

func (s *Server) Routes() http.Handler {
	s.Events.User = s.user
	mux := http.NewServeMux()
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeErr(w, err)
			}
		})
	}
	h("GET /api/me", s.me)
	h("GET /api/repos", s.listRepos)
	h("POST /api/repos", s.addRepo)
	h("POST /api/repos/{repo}/fetch", s.fetchRepo)
	h("GET /api/repos/{repo}/branches", s.listBranches)
	h("POST /api/repos/{repo}/import", s.importGitHub)

	h("GET /api/prs", s.listPRs)
	h("POST /api/prs", s.createPR)
	h("GET /api/prs/{id}", s.getPR)
	h("PATCH /api/prs/{id}", s.updatePR)
	h("POST /api/prs/{id}/refresh", s.refreshPR)
	h("POST /api/prs/{id}/publish", s.publishPR)

	h("GET /api/prs/{id}/diff", s.getDiff)
	h("GET /api/prs/{id}/hunks", s.getHunks)
	h("GET /api/prs/{id}/context", s.getContext)
	h("GET /api/prs/{id}/walkthrough", s.getWalkthrough)
	h("PUT /api/prs/{id}/walkthrough", s.putWalkthrough)

	h("GET /api/prs/{id}/comments", s.listComments)
	h("POST /api/prs/{id}/comments", s.createComment)
	h("PATCH /api/comments/{cid}", s.updateComment)
	h("DELETE /api/comments/{cid}", s.deleteComment)
	h("GET /api/prs/{id}/reviews", s.listReviews)
	h("POST /api/prs/{id}/reviews", s.submitReview)
	h("GET /api/prs/{id}/status", s.getStatus)
	h("POST /api/prs/{id}/merge", s.mergePR)
	h("POST /api/prs/{id}/update-branch", s.updateBranch)
	h("POST /api/prs/{id}/sync-comments", s.syncComments)

	h("PUT /api/prs/{id}/viewed", s.setViewed)
	h("POST /api/prs/{id}/reviewed", s.markReviewed)

	h("GET /api/prs/{id}/media", s.listMedia)
	h("POST /api/prs/{id}/media", s.uploadMedia)
	h("POST /api/prs/{id}/diagrams", s.createDiagram)
	h("PATCH /api/media/{mid}", s.updateMedia)
	h("DELETE /api/media/{mid}", s.deleteMedia)
	h("PUT /api/media/{mid}/chapters", s.putChapters)
	mux.HandleFunc("GET /media/{mid}/{variant}", s.serveMedia)

	h("GET /api/prs/{id}/agent-context", s.agentContext)
	mux.HandleFunc("GET /api/events", s.Events.ServeHTTP)
	h("POST /webhooks/github", s.webhook)
	return mux
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func errf(code int, format string, a ...any) error {
	return &httpError{code, fmt.Sprintf(format, a...)}
}

func writeErr(w http.ResponseWriter, err error) {
	var he *httpError
	code := http.StatusInternalServerError
	msg := err.Error()
	switch {
	case errors.As(err, &he):
		code, msg = he.code, he.msg
	case errors.Is(err, sql.ErrNoRows):
		code, msg = http.StatusNotFound, "not found"
	case errors.Is(err, context.Canceled):
		return
	default:
		slog.Error("request failed", "err", err)
	}
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	return json.NewEncoder(w).Encode(v)
}

func ok(w http.ResponseWriter, v any) error { return writeJSON(w, http.StatusOK, v) }

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 8<<20))
	if err := dec.Decode(v); err != nil {
		return errf(http.StatusBadRequest, "invalid JSON: %v", err)
	}
	return nil
}

func pathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil {
		return 0, errf(http.StatusBadRequest, "invalid %s", name)
	}
	return id, nil
}

// user identifies the reviewer. The PoC trusts a header (set by the CLI or UI);
// real auth (GitHub OAuth sessions) replaces this.
func (s *Server) user(r *http.Request) string {
	if u := r.Header.Get("X-Lens-User"); u != "" {
		return u
	}
	if s.GH != nil {
		return s.GH.Login
	}
	return "local"
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) error {
	return ok(w, map[string]any{
		"user":    s.user(r),
		"github":  s.GH != nil,
		"storage": s.Store != nil,
	})
}
