package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

const PublicDBConnections = 2

const (
	publicGitPrefix = "/public/git/"
	noCallerTenant  = -1
)

var publicLookupBudget = newDurationSetting(500 * time.Millisecond)

const (
	publicReadConcurrency = 16
	publicGitConcurrency  = 4
	publicReadRetryAfter  = "10"
	publicGitRetryAfter   = "30"
	publicReadDeadline    = 2 * time.Minute
	publicAnswerGrace     = 10 * time.Second
)

func errPublicRepoNotFound() error {
	return errReason(404, "repo_not_found", nil, "repository not found")
}

func errPublicBusy() error {
	return errReason(503, "busy", nil, "too many public requests right now; try again shortly")
}

func (s *Server) publicHandler() http.Handler {
	s.publicReadSlots = make(chan struct{}, publicReadConcurrency)
	mux := newRouteTable(&s.routePatterns)
	read := func(route string, fn browseFunc) {
		mux.HandleFunc("GET /api/public/repos/{id}"+route, func(w http.ResponseWriter, r *http.Request) {
			if err := s.servePublicRead(w, r, fn); err != nil {
				writeErr(w, r, withReason(err))
			}
		})
	}
	read("", s.getPublicRepo)
	read("/refs", s.getRefs)
	read("/resolve", s.resolveRev)
	read("/tree", s.getTree)
	read("/blob", s.getBlob)
	read("/raw", s.getRaw)
	read("/history", s.getHistory)
	mux.HandleFunc("/api/public/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, r, errReason(404, "not_found", nil, "not found"))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			writeErr(w, r, errReason(405, "method_not_allowed", nil, "public repositories are read-only: only GET and HEAD are served"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) publicStage(ctx context.Context, stage string) {
	if hook := s.publicHook.Load(); hook != nil {
		(*hook)(ctx, stage)
	}
}

func boundConnection(w http.ResponseWriter, deadline time.Time) {
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(deadline)
	rc.SetWriteDeadline(deadline.Add(publicAnswerGrace))
}

func (s *Server) servePublicRead(w http.ResponseWriter, r *http.Request, fn browseFunc) error {
	select {
	case s.publicReadSlots <- struct{}{}:
		defer func() { <-s.publicReadSlots }()
	default:
		w.Header().Set("Retry-After", publicReadRetryAfter)
		return errPublicBusy()
	}
	boundConnection(w, time.Now().Add(publicReadDeadline))
	s.publicStage(r.Context(), "read")
	ctx, cancel := context.WithTimeout(r.Context(), browseTimeout)
	defer cancel()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != r.PathValue("id") {
		return errPublicRepoNotFound()
	}
	repo, store, err := s.publicTarget(ctx, id)
	if hasReason(err, "busy") {
		w.Header().Set("Retry-After", publicReadRetryAfter)
	}
	if err != nil {
		return err
	}
	m, err := s.publicStore(repo, store)
	if err != nil {
		return err
	}
	return fn(ctx, w, r, browsed{repo: repo, view: viewPublished, perm: permNone, m: m, base: "/api/public/repos/" + strconv.FormatInt(repo.ID, 10)})
}

type repoWithStore struct {
	row   *sql.Row
	store *string
}

func (r repoWithStore) Scan(dest ...any) error { return r.row.Scan(append(dest, r.store)...) }

func (s *Server) publicTarget(ctx context.Context, id int64) (Repo, string, error) {
	if !s.publicReposOn() {
		return Repo{}, "", errPublicRepoNotFound()
	}
	lookup, cancel := context.WithTimeout(ctx, publicLookupBudget.get())
	defer cancel()
	s.publicStage(lookup, "lookup")
	var store string
	repo, err := scanRepo(repoWithStore{row: s.PublicDB.QueryRowContext(lookup, `SELECT `+repoCols+`, published_store FROM repos WHERE id=?`, id), store: &store})
	s.publicStage(ctx, "repository")
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Repo{}, "", errPublicRepoNotFound()
	case err != nil && ctx.Err() == nil && lookup.Err() != nil:
		return Repo{}, "", errPublicBusy()
	case err != nil:
		return Repo{}, "", err
	case !s.publiclyVisible(repo):
		return Repo{}, "", errPublicRepoNotFound()
	}
	return repo, store, nil
}

func (s *Server) publicStore(repo Repo, store string) (*gitx.Mirror, error) {
	if m, ok := s.alreadyVerified(publicationState{store: store}); ok {
		return m, nil
	}
	return nil, errPublishedUnavailable(repo)
}

type publicGitAnswer int

const (
	notPublicGit publicGitAnswer = iota
	servesPublicGit
	publicGitBusy
)

func (s *Server) publicGitTarget(ctx context.Context, rid, callerTenant int64) (Repo, string, publicGitAnswer) {
	if !s.publicReposOn() {
		return Repo{}, "", notPublicGit
	}
	repo, store, err := s.publicTarget(ctx, rid)
	switch {
	case hasReason(err, "busy"):
		return Repo{}, "", publicGitBusy
	case err != nil || repo.TenantID == callerTenant:
		return Repo{}, "", notPublicGit
	}
	return repo, store, servesPublicGit
}

func errPublicGitBusy(w http.ResponseWriter) error {
	w.Header().Set("Retry-After", publicGitRetryAfter)
	return errf(503, "too many public Git requests right now; try again shortly")
}

func (s *Server) getPublicRepo(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	d := s.publishedDetailFor(ctx, rb.repo, rb.m)
	d.Clone = cloneInfo{}
	if u := s.publicCloneURL(rb.repo); u != "" {
		d.Clone = cloneInfo{HTTP: &u, Enabled: true}
	}
	return ok(w, d)
}

func (s *Server) publicGitHandler() http.Handler {
	s.publicGitSlots = make(chan struct{}, publicGitConcurrency)
	return gitEndpoint(s.servePublicGitAddress)
}

func (s *Server) servePublicGitAddress(w http.ResponseWriter, r *http.Request) error {
	if s.GitHTTPDisabled {
		return errf(404, "not found")
	}
	req, err := parseGitRequest(r, publicGitPrefix)
	if req.pushes() {
		return errf(403, "this public address serves clone and fetch only; members push to the repository's own Git address with an Unbottle API token")
	}
	if err != nil {
		return err
	}
	switch repo, store, answer := s.publicGitTarget(r.Context(), req.repoID, noCallerTenant); answer {
	case servesPublicGit:
		return withoutRepositoryName(s.servePublicGit(w, r, repo, store, req.action))
	case publicGitBusy:
		return errPublicGitBusy(w)
	}
	return errf(404, "repository not found")
}

func withoutRepositoryName(err error) error {
	var he *httpError
	if errors.As(err, &he) && he.code == http.StatusServiceUnavailable && strings.HasPrefix(he.msg, reasonPublishedUnavailable) {
		return errf(http.StatusServiceUnavailable, "%s: the published copy can't be served right now; try again later", reasonPublishedUnavailable)
	}
	return err
}

func (s *Server) servePublicGit(w http.ResponseWriter, r *http.Request, repo Repo, store, action string) error {
	select {
	case s.publicGitSlots <- struct{}{}:
		defer func() { <-s.publicGitSlots }()
	default:
		return errPublicGitBusy(w)
	}
	deadline := time.Now().Add(gitRequestTimeout)
	boundConnection(w, deadline)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	m, err := s.publicStore(repo, store)
	if err != nil {
		return errf(503, "%s: %v", reasonPublishedUnavailable, err)
	}
	return s.serveUploadPack(ctx, w, r, repo, viewPublished, m, action)
}
