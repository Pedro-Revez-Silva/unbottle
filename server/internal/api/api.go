package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/logx"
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
	GitHubAppSlug string
	Events        *Hub

	// AccessGrace: how long stored repository access is honoured while GitHub can't
	// confirm it (DefaultAccessGrace when zero). PullInterval: how often open PRs are
	// reconciled from GitHub besides webhooks (DefaultPullInterval when zero; <0 disables).
	AccessGrace  time.Duration
	PullInterval time.Duration
	// GitHTTPDisabled turns off Git smart HTTP (clone, fetch, push) for repositories hosted
	// by Unbottle; clone URLs are then not advertised.
	GitHTTPDisabled bool
	RepoVisibility  bool
	PublicRepos     bool
	SecretFiles     bool
	PublicDB        *sql.DB

	mirrors   sync.Map // repo name -> *gitx.Mirror
	checks    checksCache
	perms     permCache
	ghCatalog ghCatalogCache

	gh          ghHealth
	syncOnce    sync.Once
	syncStarted time.Time
	// inheritedJobs is the highest sync job ID this process found at start-up: jobs up to it
	// (e.g. from a restored backup) may have reached GitHub even if their phase says not.
	inheritedJobs int64
	syncKick      chan struct{}
	inboundKick   chan struct{}
	syncWG        sync.WaitGroup
	degradedMu    sync.Mutex
	degraded      map[int64]degradedAccess
	viewedPulls   sync.Map // "pr:user" -> time.Time of the last pull of GitHub's viewed files
	repoChecked   sync.Map // repo ID -> time.Time its GitHub identity was last confirmed
	reach         reachCache
	verifiedSnaps sync.Map
	refLock       refLocks
	gitSlots      chan struct{}
	gitHook       atomic.Pointer[func(ctx context.Context, stage string)]

	publicGitSlots  chan struct{}
	publicReadSlots chan struct{}
	publicHook      atomic.Pointer[func(ctx context.Context, stage string)]
	routePatterns   []string

	// lab is the experimental Continuous Lab's object store; nil while the lab is off (see
	// SetContinuousLab). labHook is a test hook run at named points of lab writes.
	lab     atomic.Pointer[continuous.Objects]
	labHook atomic.Pointer[func(ctx context.Context, stage string) error]

	changes    atomic.Pointer[changeEngine]
	changeHook atomic.Pointer[func(ctx context.Context, stage string) error]
}

// Routes returns the full HTTP surface. Everything under /api, /media and /mcp requires a
// signed-in user; /auth and /webhooks authenticate on their own terms, and /healthz and
// /readyz are public.
func (s *Server) Routes() http.Handler {
	s.Events.User = func(r *http.Request) string { return userKey(r.Context()) }
	s.Events.Tenant = func(r *http.Request) int64 {
		if id, ok := auth.FromContext(r.Context()); ok {
			return id.Tenant.ID
		}
		return -1
	}
	s.Events.CanSee = s.prVisibility
	s.Events.CanSeeRepo = s.repoVisibility
	s.Events.Alive = s.streamAlive
	s.initSync()
	if s.Auth != nil {
		s.Auth.OnSignIn = s.requeueForActor
		s.Auth.OnRevoked = s.onRevoked
	}
	s.routePatterns = nil
	mux := newRouteTable(&s.routePatterns)
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := fn(w, r); err != nil {
				writeErr(w, r, err)
			}
		})
	}
	h("GET /api/me", s.me)
	h("POST /api/me/github/link", s.linkGitHub)
	h("POST /api/me/github/disconnect", s.unlinkGitHub)
	h("POST /api/me/tenant", s.switchTenant)
	h("GET /api/audit", s.auditLog)
	h("GET /api/audit/export", s.auditExport)
	h("GET /api/tokens", s.listTokens)
	h("POST /api/tokens", s.createToken)
	h("DELETE /api/tokens/{tid}", s.revokeToken)
	h("GET /api/repos", s.listRepos)
	h("GET /api/github/repos", s.githubRepositories)
	h("POST /api/repos", s.addRepo)
	h("POST /api/repos/{repo}/fetch", s.fetchRepo)
	h("GET /api/repos/{repo}/branches", s.listBranches)
	// Repository browsing and administration answer errors with a machine-readable reason.
	hr := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error { return withReason(fn(w, r)) })
	}
	hr("GET /api/repos/{repo}", s.memberBrowse(s.getRepo))
	hr("PATCH /api/repos/{repo}", s.patchRepo)
	hr("GET /api/repos/{repo}/refs", s.memberBrowse(s.getRefs))
	hr("GET /api/repos/{repo}/resolve", s.memberBrowse(s.resolveRev))
	hr("GET /api/repos/{repo}/tree", s.memberBrowse(s.getTree))
	hr("GET /api/repos/{repo}/blob", s.memberBrowse(s.getBlob))
	hr("GET /api/repos/{repo}/raw", s.memberBrowse(s.getRaw))
	hr("GET /api/repos/{repo}/history", s.memberBrowse(s.getHistory))
	hr("POST /api/repos/{repo}/branches", s.createBranch)
	hr("DELETE /api/repos/{repo}/branches/{branch...}", s.deleteBranch)
	hr("POST /api/repos/{repo}/published-branches", s.publishBranch)
	hr("GET /api/repos/{repo}/published-branches/preview", s.previewPublication)
	hr("GET /api/repos/{repo}/access/visibility/preview", s.previewVisibility)
	hr("DELETE /api/repos/{repo}/published-branches/{branch...}", s.withdrawBranch)
	hr("GET /api/repos/{repo}/protections", s.listProtections)
	hr("POST /api/repos/{repo}/protections", s.createProtection)
	hr("PUT /api/repos/{repo}/protections/{pid}", s.updateProtection)
	hr("DELETE /api/repos/{repo}/protections/{pid}", s.deleteProtection)
	h("POST /api/repos/{repo}/import", s.importGitHub)
	h("POST /api/repos/native", s.createNativeRepo)
	h("POST /api/repos/{repo}/bundle", s.uploadBundle)
	h("GET /api/repos/{repo}/access", s.getRepoAccess)
	h("PUT /api/repos/{repo}/access/grants/{uid}", s.setGrant)
	h("DELETE /api/repos/{repo}/access/grants/{uid}", s.revokeGrant)
	h("PUT /api/repos/{repo}/access/authority", s.setAuthority)
	h("PUT /api/repos/{repo}/access/transport", s.setTransport)
	h("PUT /api/repos/{repo}/access/visibility", s.setVisibility)
	h("GET /api/admin/repos", s.adminRepos)
	h("POST /api/admin/repos/{repo}/recover-admin", s.recoverRepoAdmin)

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
	h("GET /api/prs/{id}/checks", s.listPRChecks)
	h("POST /api/repos/{repo}/checks", s.reportCheck)
	h("GET /api/repos/{repo}/checks", s.listCommitChecks)
	h("GET /api/repos/{repo}/checks/history", s.getCheckHistory)
	h("POST /api/prs/{id}/merge", s.mergePR)
	h("PUT /api/prs/{id}/auto-merge", s.setAutoMerge)
	h("POST /api/prs/{id}/update-branch", s.updateBranch)
	h("POST /api/prs/{id}/sync-comments", s.syncComments)
	h("GET /api/prs/{id}/sync", s.getPRSync)
	h("GET /api/sync", s.syncOverview)
	h("POST /api/sync/jobs/{jid}/retry", s.retryJob)
	h("POST /api/sync/jobs/{jid}/discard", s.discardJob)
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
	h("PUT /api/media/{mid}/placement", s.placeMedia)
	h("DELETE /api/media/{mid}/placement", s.unplaceMedia)
	h("PUT /api/media/{mid}/section-placement", s.placeInSection)
	h("DELETE /api/media/{mid}/section-placement", s.unplaceFromSection)
	h("GET /api/media/{mid}/transcript", s.getTranscript)
	mux.HandleFunc("GET /media/{mid}/{variant}", s.serveMedia)

	s.labRoutes(h)
	s.changeRoutes(h)
	s.secretFileRoutes(h)

	h("GET /api/prs/{id}/agent-context", s.agentContext)
	mux.Handle("/mcp", s.mcpHandler())
	mux.HandleFunc("GET /api/events", s.Events.ServeHTTP)
	h("POST /webhooks/github", s.webhook)

	root := newRouteTable(&s.routePatterns)
	root.Handle("/healthz", s.Health())
	root.Handle("/readyz", s.Health())
	authLimit := newRateLimiter(5, 60)
	webhookLimit := newRateLimiter(20, 120)
	root.HandleFunc("GET /auth/login", limitFunc(authLimit, s.Auth.Login))
	root.HandleFunc("GET /auth/callback", limitFunc(authLimit, s.Auth.Callback))
	root.HandleFunc("GET /auth/workos/callback", limitFunc(authLimit, s.Auth.WorkOSCallback))
	root.HandleFunc("POST /auth/workos/select", limitFunc(authLimit, s.Auth.WorkOSSelect))
	root.HandleFunc("POST /auth/workos/denied-signout", limitFunc(authLimit, s.Auth.WorkOSDeniedSignOut))
	root.HandleFunc("POST /auth/github/claim", limitFunc(authLimit, s.Auth.GitHubClaim))
	root.HandleFunc("POST /auth/logout", s.logout)
	root.HandleFunc("POST /webhooks/workos", limitFunc(webhookLimit, s.Auth.WorkOSWebhook))
	root.Handle("/webhooks/github", limitHandler(webhookLimit, mux))
	// Git smart HTTP authenticates with API tokens itself; cookies and CSRF don't apply.
	root.Handle("/git/", s.gitHandler())
	root.Handle(publicGitPrefix, s.publicGitHandler())
	root.Handle("/api/public/", s.publicHandler())
	root.Handle("/", s.requireUser(mux))
	return root
}

type routeTable struct {
	*http.ServeMux
	patterns *[]string
}

func newRouteTable(patterns *[]string) routeTable {
	return routeTable{ServeMux: http.NewServeMux(), patterns: patterns}
}

func (t routeTable) Handle(pattern string, h http.Handler) {
	*t.patterns = append(*t.patterns, pattern)
	t.ServeMux.Handle(pattern, h)
}

func (t routeTable) HandleFunc(pattern string, fn func(http.ResponseWriter, *http.Request)) {
	t.Handle(pattern, http.HandlerFunc(fn))
}

// logout ends the session. A cross-site page can't sign people out: a request from another
// origin is refused.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if o := r.Header.Get("Origin"); o != "" && !sameOrigin(o, s.PublicURL) && !(s.Auth.CurrentMode() == auth.ModeDev && auth.LoopbackRequest(r)) {
		writeErr(w, r, errf(http.StatusForbidden, "cross-site sign-out refused"))
		return
	}
	s.Auth.Logout(w, r)
}

func sameOrigin(origin, public string) bool {
	o, err1 := url.Parse(origin)
	p, err2 := url.Parse(public)
	return err1 == nil && err2 == nil && strings.EqualFold(o.Scheme, p.Scheme) && strings.EqualFold(o.Host, p.Host)
}

// streamAlive re-authenticates a long-lived event stream as the same user and tenant.
func (s *Server) streamAlive(r *http.Request) bool {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		return false
	}
	now, err := s.Auth.Authenticate(r)
	return err == nil && now.User.ID == id.User.ID && now.Tenant.ID == id.Tenant.ID
}

// requireUser attaches the caller's identity and enforces CSRF on cookie-authenticated
// writes. Responses carry company data, so they are never cached.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		id, err := s.Auth.Authenticate(r)
		if err != nil {
			code, reason := http.StatusUnauthorized, "signed_out"
			switch {
			case errors.Is(err, auth.ErrForbiddenHost):
				code, reason = http.StatusForbidden, "host"
			case errors.Is(err, auth.ErrNotMember):
				reason = "not_member"
			case errors.Is(err, auth.ErrIdentityUnverified):
				code, reason = http.StatusServiceUnavailable, "identity_unverified"
			}
			if r.URL.Path == "/api/me" {
				// Lets the SPA discover that it must sign in, and how.
				writeJSON(w, code, map[string]any{"error": err.Error(), "reason": reason, "signIn": "/auth/login", "mode": s.Auth.CurrentMode()})
				return
			}
			writeErr(w, r, errf(code, "%v", err))
			return
		}
		if !s.Auth.CheckCSRF(r, id) {
			writeErr(w, r, errf(http.StatusForbidden, "missing or invalid CSRF token"))
			return
		}
		next.ServeHTTP(&noStoreWriter{ResponseWriter: w}, r.WithContext(auth.WithIdentity(r.Context(), id)))
	})
}

// noStoreWriter keeps every authenticated response uncacheable, whatever a handler set:
// company data must not outlive revoked access in a browser or proxy cache.
type noStoreWriter struct {
	http.ResponseWriter
	wrote bool
}

func (n *noStoreWriter) WriteHeader(code int) {
	if !n.wrote {
		n.wrote = true
		if h := n.Header(); !strings.Contains(h.Get("Cache-Control"), "no-store") {
			h.Set("Cache-Control", "no-store")
		}
	}
	n.ResponseWriter.WriteHeader(code)
}

func (n *noStoreWriter) Write(b []byte) (int, error) {
	if !n.wrote {
		n.WriteHeader(http.StatusOK)
	}
	return n.ResponseWriter.Write(b)
}

func (n *noStoreWriter) Flush() {
	if f, ok := n.ResponseWriter.(http.Flusher); ok {
		if !n.wrote {
			n.WriteHeader(http.StatusOK)
		}
		f.Flush()
	}
}

func (n *noStoreWriter) Unwrap() http.ResponseWriter { return n.ResponseWriter }

// ghc returns the GitHub client for the current caller: inside a request only the user's
// own linked account (nil without one, never a bot), so actions are attributed to them and
// limited to what they may do on GitHub. Trusted background work uses the bot.
func (s *Server) ghc(ctx context.Context, repo Repo) *gh.Client {
	if id, ok := auth.FromContext(ctx); ok {
		return id.GH
	}
	if auth.IsSystem(ctx) && s.Bot != nil && repo.GitHubOwner != "" {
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
	// reason is a machine-readable code for clients; extra adds fields to the error body.
	reason string
	extra  map[string]any
}

func (e *httpError) Error() string { return e.msg }

func errf(code int, format string, a ...any) error {
	return &httpError{code: code, msg: fmt.Sprintf(format, a...)}
}

// errReason is errf with a machine-readable reason (and optional extra fields) in the
// error body, for the repository routes documented with reasons.
func errReason(code int, reason string, extra map[string]any, format string, a ...any) error {
	return &httpError{code: code, msg: fmt.Sprintf(format, a...), reason: reason, extra: extra}
}

func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	var he *httpError
	code := http.StatusInternalServerError
	msg := err.Error()
	switch {
	case errors.As(err, &he) && he.reason != "":
		if after, ok := he.extra["retryAfter"].(int); ok {
			w.Header().Set("Retry-After", strconv.Itoa(after))
		}
		body := map[string]any{}
		for k, v := range he.extra {
			body[k] = v
		}
		body["error"], body["reason"] = he.msg, he.reason
		writeJSON(w, he.code, body)
		return
	case errors.As(err, &he):
		code, msg = he.code, he.msg
	case errors.Is(err, sql.ErrNoRows):
		code, msg = http.StatusNotFound, "not found"
	case errors.Is(err, context.Canceled):
		return
	default:
		// Internal errors can name paths, hosts or upstream responses: log them, and give
		// the client only the request ID to quote.
		slog.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		msg = "internal error"
		if rid := logx.RequestID(r.Context()); rid != "" {
			msg += " (request " + rid + ")"
		}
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

// user is how the signed-in user is shown as an author (see userOf).
func (s *Server) user(r *http.Request) string { return userOf(r.Context()) }

// userOf is how the caller is shown as an author: their linked GitHub login, else their
// name, else a stable "user N" handle. It is display only: ownership and per-user state
// always use userIDOf.
func userOf(ctx context.Context) string {
	if id, ok := auth.FromContext(ctx); ok {
		return displayHandle(id.User)
	}
	return ""
}

func displayHandle(u auth.User) string {
	switch {
	case u.Login != "":
		return u.Login
	case strings.TrimSpace(u.Name) != "" && !strings.Contains(u.Name, "@"):
		return strings.TrimSpace(u.Name)
	case u.ID != 0:
		return fmt.Sprintf("user %d", u.ID)
	}
	return ""
}

// userIDOf is the caller's stable local user ID (0 outside a request).
func userIDOf(ctx context.Context) int64 {
	if id, ok := auth.FromContext(ctx); ok {
		return id.User.ID
	}
	return 0
}

// tenantOf is the caller's tenant (-1 outside a request: matches nothing).
func tenantOf(ctx context.Context) int64 {
	if id, ok := auth.FromContext(ctx); ok {
		return id.Tenant.ID
	}
	return -1
}

// userKey addresses one user's event streams.
func userKey(ctx context.Context) string {
	if id, ok := auth.FromContext(ctx); ok && id.User.ID != 0 {
		return "u:" + strconv.FormatInt(id.User.ID, 10)
	}
	return ""
}

func userKeyOf(uid int64) string {
	if uid == 0 {
		return ""
	}
	return "u:" + strconv.FormatInt(uid, 10)
}

func (s *Server) audit(ctx context.Context, action, target string, detail map[string]any) {
	e := audit.Entry{ActorKind: audit.KindSystem, Action: action, Target: target, Detail: detail}
	if id, ok := auth.FromContext(ctx); ok {
		e.TenantID, e.ActorID, e.ActorKind = id.Tenant.ID, id.User.ID, audit.KindUser
	}
	audit.Record(ctx, s.DB, e)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	out := map[string]any{
		"user":   id.User.Login,
		"userId": id.User.ID,
		// handle is how this user's comments and reviews are labelled (see userOf).
		"handle":  displayHandle(id.User),
		"profile": id.User,
		"github":  id.GH != nil,
		"storage": s.Store != nil,
		"auth":    s.Auth.Enabled(),
		"mode":    s.Auth.CurrentMode(),
		"csrf":    id.CSRF,
		"tenant":  map[string]any{"slug": id.Tenant.Slug, "name": id.Tenant.Name, "role": id.Role},
		"githubLink": map[string]any{
			"linked":     id.User.GitHubID != 0,
			"login":      id.User.Login,
			"stale":      id.GHStale,
			"required":   s.Auth.CurrentMode() == auth.ModeWorkOS,
			"canLink":    s.Auth.CurrentMode() == auth.ModeWorkOS && s.Auth.OAuth != nil && !id.Bearer,
			"installUrl": s.githubInstallURL(),
		},
		"accessLeaseHours": s.accessGrace().Hours(),
	}
	if s.Auth.CurrentMode() == auth.ModeWorkOS {
		var tenants []map[string]string
		for _, t := range s.Auth.TenantsOf(r.Context(), id.User.ID) {
			tenants = append(tenants, map[string]string{"slug": t.Slug, "name": t.Name})
		}
		out["tenants"] = tenants
		out["identity"] = map[string]any{
			"verifiedAt": id.IdentityVerifiedAt.UTC().Format(time.RFC3339),
			"degraded":   id.IdentityDegraded,
			"leaseHours": s.Auth.IdentityLease.Hours(),
		}
	}
	if !id.TokenExpiresAt.IsZero() {
		out["tokenExpiresAt"] = id.TokenExpiresAt.UTC().Format(time.RFC3339)
	}
	if a := s.degradedAccess(id.User.ID); !a.IsZero() {
		out["accessVerifiedAt"] = a.UTC().Format(time.RFC3339)
	}
	return ok(w, out)
}

func (s *Server) linkGitHub(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	u, err := s.Auth.StartGitHubLink(w, r, id)
	if err != nil {
		return errf(400, "%v", err)
	}
	return ok(w, map[string]string{"url": u})
}

func (s *Server) unlinkGitHub(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if err := s.Auth.UnlinkGitHub(r.Context(), id); err != nil {
		return errf(400, "%v", err)
	}
	s.perms.drop(id.User.ID, 0)
	s.ghCatalog.drop(id.User.ID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) switchTenant(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	var in struct {
		Tenant string `json:"tenant"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	switch err := s.Auth.SwitchTenant(w, r, id, in.Tenant); {
	case err == nil:
	case errors.Is(err, auth.ErrNotMember):
		return errf(403, "you aren't an active member of that workspace")
	case errors.Is(err, auth.ErrIdentityUnverified):
		return errf(503, "%v", err)
	default:
		return errf(400, "%v", err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// auditLog shows the tenant's audit trail to its administrators (WorkOS role "admin").
// It contains identifiers and outcomes, not repository content.
func (s *Server) auditLog(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if id.Role != "admin" {
		return errf(403, "only workspace administrators can read the audit log")
	}
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := audit.List(r.Context(), s.DB, id.Tenant.ID, before, limit)
	if err != nil {
		return err
	}
	return ok(w, items)
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if !s.Auth.Enabled() {
		return errf(400, "API tokens need sign-in to be configured")
	}
	ts, err := s.Auth.ListAPITokens(r.Context(), id.User.ID, id.Tenant.ID)
	if err != nil {
		return err
	}
	return ok(w, ts)
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if !s.Auth.Enabled() {
		return errf(400, "API tokens need sign-in to be configured")
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Name == "" || len(in.Name) > 100 {
		return errf(400, "name is required (at most 100 characters)")
	}
	tok, err := s.Auth.CreateAPIToken(r.Context(), id.User.ID, id.Tenant.ID, in.Name)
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
	if err := s.Auth.RevokeAPIToken(r.Context(), id.User.ID, id.Tenant.ID, tid); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
