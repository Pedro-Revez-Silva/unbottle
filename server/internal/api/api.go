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

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/media"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

type Server struct {
	DB         *sql.DB
	MirrorRoot string
	Cache      *diff.Cache
	Auth       *auth.Service
	// Bot acts for background work (fetches, webhooks, imports). It returns a client
	// for a repo's owner, or nil when GitHub isn't configured. See BotFromApp/BotFromToken.
	Bot   func(ctx context.Context, owner, repo string) *gh.Client
	Store storage.Store
	// StorageErr is set when storage was configured but couldn't be reached at startup;
	// /readyz reports it.
	StorageErr    error
	Media         *media.Processor
	PublicURL     string
	WebhookSecret string
	Events        *Hub

	mirrors sync.Map // repo name -> *gitx.Mirror
	checks  checksCache
	perms   permCache
}

// Routes returns the full HTTP surface. Everything under /api, /media and /mcp requires a
// signed-in user; /auth and /webhooks authenticate on their own terms, and /healthz and
// /readyz are public.
func (s *Server) Routes() http.Handler {
	s.Events.User = s.user
	s.Events.CanSee = s.prVisibility
	mux := http.NewServeMux()
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeErr(w, r, err)
			}
		})
	}
	h("GET /api/me", s.me)
	h("GET /api/tokens", s.listTokens)
	h("POST /api/tokens", s.createToken)
	h("DELETE /api/tokens/{tid}", s.revokeToken)
	h("GET /api/repos", s.listRepos)
	h("POST /api/repos", s.addRepo)
	h("POST /api/repos/{repo}/fetch", s.fetchRepo)
	h("GET /api/repos/{repo}/branches", s.listBranches)
	h("POST /api/repos/{repo}/import", s.importGitHub)

	h("GET /api/prs", s.listPRs)
	h("GET /api/inbox", s.inbox)
	h("POST /api/prs", s.createPR)
	h("GET /api/prs/{id}", s.getPR)
	h("PATCH /api/prs/{id}", s.updatePR)
	h("POST /api/prs/{id}/refresh", s.refreshPR)
	h("POST /api/prs/{id}/publish", s.publishPR)
	h("PATCH /api/prs/{id}/meta", s.updateMeta)
	h("GET /api/prs/{id}/candidates", s.candidates)
	h("GET /api/prs/{id}/stack", s.getStack)

	h("GET /api/prs/{id}/diff", s.getDiff)
	h("GET /api/prs/{id}/hunks", s.getHunks)
	h("GET /api/prs/{id}/context", s.getContext)
	h("GET /api/prs/{id}/walkthrough", s.getWalkthrough)
	h("PUT /api/prs/{id}/walkthrough", s.putWalkthrough)
	h("GET /api/prs/{id}/walkthrough/proposals", s.listProposals)
	h("POST /api/prs/{id}/walkthrough/proposals", s.createProposal)
	h("POST /api/prs/{id}/walkthrough/proposals/{pid}/accept", s.acceptProposalHandler)
	h("DELETE /api/prs/{id}/walkthrough/proposals/{pid}", s.dismissProposal)

	h("GET /api/prs/{id}/comments", s.listComments)
	h("POST /api/prs/{id}/comments", s.createComment)
	h("PATCH /api/comments/{cid}", s.updateComment)
	h("DELETE /api/comments/{cid}", s.deleteComment)
	h("GET /api/prs/{id}/reviews", s.listReviews)
	h("POST /api/prs/{id}/reviews", s.submitReview)
	h("GET /api/prs/{id}/status", s.getStatus)
	h("POST /api/prs/{id}/merge", s.mergePR)
	h("PUT /api/prs/{id}/auto-merge", s.setAutoMerge)
	h("POST /api/prs/{id}/update-branch", s.updateBranch)
	h("POST /api/prs/{id}/sync-comments", s.syncComments)
	h("POST /api/prs/{id}/apply-suggestions", s.applySuggestions)

	h("PUT /api/prs/{id}/viewed", s.setViewed)
	h("POST /api/prs/{id}/reviewed", s.markReviewed)

	h("GET /api/prs/{id}/media", s.listMedia)
	h("POST /api/prs/{id}/media", s.uploadMedia)
	h("GET /api/prs/{id}/media/search", s.searchMedia)
	h("POST /api/prs/{id}/compare", s.createCompare)
	h("POST /api/repos/{repo}/media", s.uploadRepoMedia)
	h("POST /api/prs/{id}/diagrams", s.createDiagram)
	h("PATCH /api/media/{mid}", s.updateMedia)
	h("DELETE /api/media/{mid}", s.deleteMedia)
	h("PUT /api/media/{mid}/chapters", s.putChapters)
	h("GET /api/media/{mid}/transcript", s.getTranscript)
	mux.HandleFunc("GET /media/{mid}/{variant}", s.serveMedia)

	h("GET /api/prs/{id}/agent-context", s.agentContext)
	mux.Handle("/mcp", s.mcpHandler())
	mux.HandleFunc("GET /api/events", s.Events.ServeHTTP)
	h("POST /webhooks/github", s.webhook)

	root := http.NewServeMux()
	root.Handle("/healthz", s.Health())
	root.Handle("/readyz", s.Health())
	root.HandleFunc("GET /auth/login", s.Auth.Login)
	root.HandleFunc("GET /auth/callback", s.Auth.Callback)
	root.HandleFunc("POST /auth/logout", s.Auth.Logout)
	root.Handle("/webhooks/", mux)
	root.Handle("/", s.requireUser(mux))
	return root
}

// requireUser attaches the caller's identity and enforces CSRF on cookie-authenticated writes.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := s.Auth.Authenticate(r)
		if err != nil {
			if r.URL.Path == "/api/me" {
				// Lets the SPA discover that it must sign in, and whether sign-in exists.
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": err.Error(), "signIn": "/auth/login"})
				return
			}
			writeErr(w, r, errf(http.StatusUnauthorized, "%v", err))
			return
		}
		if !auth.CheckCSRF(r, id) {
			writeErr(w, r, errf(http.StatusForbidden, "missing or invalid CSRF token"))
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
	})
}

// ghc returns the GitHub client for the current caller: the signed-in user inside a
// request, so actions are attributed to them, otherwise the bot.
func (s *Server) ghc(ctx context.Context, repo Repo) *gh.Client {
	if id, ok := auth.FromContext(ctx); ok && id.GH != nil {
		return id.GH
	}
	if s.Bot != nil && repo.GitHubOwner != "" {
		return s.Bot(ctx, repo.GitHubOwner, repo.GitHubRepo)
	}
	return nil
}

func (s *Server) hasGH(ctx context.Context, repo Repo) bool { return s.ghc(ctx, repo) != nil }

// BotFromToken uses one token for all background work (dev mode or a service account).
func BotFromToken(c *gh.Client) func(context.Context, string, string) *gh.Client {
	return func(context.Context, string, string) *gh.Client { return c }
}

// BotFromApp uses GitHub App installation tokens, minted per installation and cached.
func BotFromApp(app *gh.App, apiURL string) func(context.Context, string, string) *gh.Client {
	return func(ctx context.Context, owner, repo string) *gh.Client {
		tok, err := app.InstallationToken(ctx, owner, repo)
		if err != nil {
			slog.Warn("GitHub App installation token", "repo", owner+"/"+repo, "err", err)
			return nil
		}
		c, err := gh.NewWithToken(tok, apiURL)
		if err != nil {
			return nil
		}
		return c
	}
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func errf(code int, format string, a ...any) error {
	return &httpError{code, fmt.Sprintf(format, a...)}
}

func writeErr(w http.ResponseWriter, r *http.Request, err error) {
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
		slog.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "err", err)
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

// user is the signed-in user's GitHub login, which is also how authorship is recorded.
func (s *Server) user(r *http.Request) string { return userOf(r.Context()) }

func userOf(ctx context.Context) string {
	if id, ok := auth.FromContext(ctx); ok {
		return id.User.Login
	}
	return ""
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	return ok(w, map[string]any{
		"user":    id.User.Login,
		"profile": id.User,
		"github":  id.GH != nil,
		"storage": s.Store != nil,
		"auth":    s.Auth.Enabled(),
		"csrf":    id.CSRF,
	})
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if !s.Auth.Enabled() {
		return errf(400, "API tokens need GitHub sign-in to be configured")
	}
	ts, err := s.Auth.ListAPITokens(r.Context(), id.User.ID)
	if err != nil {
		return err
	}
	return ok(w, ts)
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if !s.Auth.Enabled() {
		return errf(400, "API tokens need GitHub sign-in to be configured")
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Name == "" {
		return errf(400, "name is required")
	}
	tok, err := s.Auth.CreateAPIToken(r.Context(), id.User.ID, in.Name)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, map[string]string{"token": tok})
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	tid, err := pathID(r, "tid")
	if err != nil {
		return err
	}
	if err := s.Auth.RevokeAPIToken(r.Context(), id.User.ID, tid); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
