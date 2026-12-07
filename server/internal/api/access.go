package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Effective access to a repository is the conjunction of:
//   - the caller's tenant (from their session or API token, never from the request) is the
//     repository's tenant, and the caller is an active member of it (checked by auth);
//   - the repository's authority grants it: for GitHub-backed repositories, the caller's own
//     linked GitHub account's permission; for local repositories, an explicit local grant.
//
// A WorkOS role, the GitHub App, a bot token or another user's credentials never confer
// access. Outside a request only explicitly trusted background work (auth.System) acts
// without a user.

type perm int

const (
	permNone perm = iota
	permRead
	permTriage
	permWrite
	permAdmin
)

func (p perm) String() string {
	return [...]string{"none", "read", "triage", "write", "admin"}[p]
}

func parsePerm(p string) perm {
	switch p {
	case "admin":
		return permAdmin
	case "maintain", "write", "push":
		return permWrite
	case "triage":
		return permTriage
	case "read", "pull":
		return permRead
	}
	return permNone
}

// permKey is per tenant, local user, GitHub account and repository: a cached answer never
// carries over to another tenant, a re-linked GitHub account or a same-named repository.
type permKey struct {
	tenant, user, github, repo int64
}

type permEntry struct {
	p  perm
	at time.Time
}

type permCache struct {
	mu sync.Mutex
	m  map[permKey]permEntry
}

const permTTL = 5 * time.Minute

func (c *permCache) get(k permKey) (permEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok {
		return permEntry{}, false
	}
	if time.Since(e.at) > permTTL {
		delete(c.m, k)
		return permEntry{}, false
	}
	return e, true
}

func (c *permCache) put(k permKey, e permEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[permKey]permEntry{}
	}
	if len(c.m) >= 1024 {
		now := time.Now()
		for ck, cv := range c.m {
			if now.Sub(cv.at) > permTTL {
				delete(c.m, ck)
			}
		}
	}
	c.m[k] = e
}

// drop forgets cached answers for a user (0: everyone) in a tenant (0: every tenant).
func (c *permCache) drop(user, tenant int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if (user == 0 || k.user == user) && (tenant == 0 || k.tenant == tenant) {
			delete(c.m, k)
		}
	}
}

// dropRepoAll forgets cached answers for a repository.
func (c *permCache) dropRepoAll(repo int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if k.repo == repo {
			delete(c.m, k)
		}
	}
}

// dropRepo forgets cached answers for one user and repository.
func (c *permCache) dropRepo(user, repo int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if k.user == user && k.repo == repo {
			delete(c.m, k)
		}
	}
}

var errNoAccess = errors.New("no access")

// DefaultAccessGrace bounds how long a positive GitHub permission check keeps working while
// GitHub can't be asked again (outage, rate limit). Only transient failures fall back to it;
// a definitive answer (404, revoked grant) replaces or clears it.
const DefaultAccessGrace = 24 * time.Hour

const accessCheckTimeout = 4 * time.Second

// accessGrace is the GitHub outage lease. AccessGrace < 0 means none (fail closed).
func (s *Server) accessGrace() time.Duration {
	switch {
	case s.AccessGrace < 0:
		return 0
	case s.AccessGrace > 0:
		return s.AccessGrace
	}
	return DefaultAccessGrace
}

// permission returns the caller's access to repo.
func (s *Server) permission(ctx context.Context, repo Repo) (perm, error) {
	id, ok := auth.FromContext(ctx)
	if !ok {
		if auth.IsSystem(ctx) {
			return permAdmin, nil
		}
		return permNone, errNoAccess
	}
	if repo.ID == 0 || repo.TenantID != id.Tenant.ID {
		return permNone, nil
	}
	if s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev {
		return permAdmin, nil
	}
	if repo.Authority == "local" {
		return s.localGrant(ctx, id, repo), nil
	}
	if repo.GitHubOwner == "" || id.GH == nil || id.User.GitHubID == 0 {
		// GitHub-backed access needs the caller's own linked GitHub account.
		return permNone, nil
	}
	if repo.GitHubRepoID == 0 || repo.IdentityConflict != "" {
		// Which GitHub repository this is was never verified, or its path now resolves to a
		// different repository: owner/name alone never authorizes the retained data.
		return permNone, nil
	}
	k := permKey{id.Tenant.ID, id.User.ID, id.User.GitHubID, repo.ID}
	if e, ok := s.perms.get(k); ok {
		return e.p, nil
	}
	meta, transient, err := s.githubRepo(ctx, id, repo.GitHubOwner, repo.GitHubRepo)
	if err == nil && meta.ID != 0 {
		if meta.ID != repo.GitHubRepoID {
			s.identityConflict(ctx, repo, meta)
			return permNone, nil
		}
		s.followRename(ctx, repo, meta)
	}
	p := permNone
	if meta.ID != 0 {
		p = parsePerm(meta.Permission)
	}
	switch {
	case err == nil:
		s.perms.put(k, permEntry{p: p, at: time.Now()})
		s.storeGrant(ctx, id, repo, p)
		return p, nil
	case !transient:
		return permNone, err
	}
	if p, at, ok := s.storedGrant(ctx, id, repo); ok && s.accessGrace() > 0 && time.Since(at) < s.accessGrace() {
		s.noteDegraded(id.User.ID, at)
		return p, nil
	}
	return permNone, errf(503, "can't verify your access to %s/%s with GitHub right now (%v); Unbottle only uses access verified in the last %s",
		repo.GitHubOwner, repo.GitHubRepo, err, s.accessGrace())
}

// githubRepo asks GitHub, as the caller's own linked account, what is at owner/name: the
// repository's ID and full name and the caller's permission on it. A 404 is a definitive
// "nothing you can see" (zero meta, err nil). transient reports failures that a stored
// grant may cover.
func (s *Server) githubRepo(ctx context.Context, id *auth.Identity, owner, name string) (gh.RepoMeta, bool, error) {
	if id.GHStale || s.ghDown() {
		return gh.RepoMeta{}, true, errors.New("GitHub is unreachable")
	}
	cctx, cancel := context.WithTimeout(ctx, accessCheckTimeout)
	m, err := id.GH.Repo(cctx, owner, name)
	cancel()
	switch {
	case err == nil:
		s.ghOK()
		return m, false, nil
	case isNotFound(err):
		return gh.RepoMeta{}, false, nil
	case ctx.Err() != nil:
		return gh.RepoMeta{}, false, ctx.Err()
	}
	if f := gh.Classify(err); !f.Retry {
		if f.Status == 401 {
			// The token was refused: forget what it verified; the user must link GitHub again.
			s.DB.ExecContext(ctx, `DELETE FROM repo_grants WHERE user_id=? AND source='github'`, id.User.ID)
			s.perms.drop(id.User.ID, 0)
			s.Auth.InvalidateUser(id.User.ID)
			return gh.RepoMeta{}, false, errf(401, "GitHub refused your credentials; link your GitHub account again")
		}
		return gh.RepoMeta{}, false, err
	}
	s.ghFailed(err)
	return gh.RepoMeta{}, true, err
}

// errRepoIdentity: the repository's GitHub identity is unverified or conflicting, so
// nothing is read from or written to GitHub for it.
var errRepoIdentity = errors.New("repository identity")

// identityConflict records that owner/name now resolves to a different GitHub repository
// than the one registered: access and sync stop, grants are dropped, and an operator must
// decide (unbottle-server bind-github-repo).
func (s *Server) identityConflict(ctx context.Context, repo Repo, meta gh.RepoMeta) {
	msg := fmt.Sprintf("GitHub's %s/%s is now repository %d (%s), not the registered repository %d", repo.GitHubOwner, repo.GitHubRepo, meta.ID, meta.FullName, repo.GitHubRepoID)
	res, err := s.DB.ExecContext(ctx, `UPDATE repos SET identity_conflict=? WHERE id=? AND identity_conflict=''`, msg, repo.ID)
	s.DB.ExecContext(ctx, `DELETE FROM repo_grants WHERE repo_id=? AND source='github'`, repo.ID)
	s.perms.dropRepoAll(repo.ID)
	s.repoChecked.Delete(repo.ID)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			slog.Error("GitHub repository identity changed; access and sync stopped", "repo", repo.ID, "detail", msg)
			audit.Record(ctx, s.DB, audit.Entry{TenantID: repo.TenantID, ActorKind: audit.KindGitHub, Action: "repo.identity_conflict", Target: fmt.Sprintf("repo:%d", repo.ID),
				Detail: map[string]any{"registered": repo.GitHubRepoID, "found": meta.ID, "path": repo.GitHubOwner + "/" + repo.GitHubRepo, "foundName": meta.FullName}})
		}
	}
}

// followRename records a rename GitHub reported for the same repository (same ID, new
// full name), so later calls use the new path.
func (s *Server) followRename(ctx context.Context, repo Repo, meta gh.RepoMeta) {
	o, n, ok := strings.Cut(meta.FullName, "/")
	if !ok || meta.ID != repo.GitHubRepoID || strings.EqualFold(o, repo.GitHubOwner) && strings.EqualFold(n, repo.GitHubRepo) {
		return
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE repos SET github_owner=?, github_repo=?,
		source=CASE WHEN source LIKE 'https://github.com/%' THEN ? ELSE source END WHERE id=? AND github_repo_id=?`,
		o, n, "https://github.com/"+o+"/"+n+".git", repo.ID, meta.ID)
	if err == nil {
		if k, _ := res.RowsAffected(); k > 0 {
			audit.Record(ctx, s.DB, audit.Entry{TenantID: repo.TenantID, ActorKind: audit.KindGitHub, Action: "repo.renamed", Target: fmt.Sprintf("repo:%d", repo.ID),
				Detail: map[string]any{"githubRepoId": meta.ID, "from": repo.GitHubOwner + "/" + repo.GitHubRepo, "to": meta.FullName}})
		}
	}
}

// verifyRepoIdentity checks before each integration operation that owner/name still
// resolves to the registered repository, following same-ID renames. Outgoing work uses
// its actor's account; trusted incoming work uses the bot. Permission caches cannot
// authorize copying retained data into a replacement repository.
func (s *Server) verifyRepoIdentity(ctx context.Context, repo Repo) (Repo, error) {
	if repo.GitHubOwner == "" || s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev {
		return repo, nil
	}
	if repo.IdentityConflict != "" {
		return repo, fmt.Errorf("%w: %s; an operator must resolve it (unbottle-server bind-github-repo)", errRepoIdentity, repo.IdentityConflict)
	}
	if repo.GitHubRepoID == 0 {
		return repo, fmt.Errorf("%w: which GitHub repository %s/%s is was never verified; an operator must bind it (unbottle-server bind-github-repo)", errRepoIdentity, repo.GitHubOwner, repo.GitHubRepo)
	}
	var client *gh.Client
	var caller *auth.Identity
	if id, ok := auth.FromContext(ctx); ok && repo.Authority != "local" {
		client = id.GH
		caller = id
	} else if s.Bot != nil {
		// Trusted background work, or a local-authority repository (its members were
		// authorized by local grants, need no GitHub account, and their own GitHub
		// permission is irrelevant): the bot confirms identity only.
		client = s.Bot(ctx, repo.GitHubOwner, repo.GitHubRepo)
	}
	if id, ok := auth.FromContext(ctx); client == nil && ok && id.GH != nil {
		client = id.GH // no bot for this repository: the caller's own account can still confirm it
	}
	if client == nil {
		return repo, fmt.Errorf("no GitHub credentials can confirm which repository %s/%s is", repo.GitHubOwner, repo.GitHubRepo)
	}
	cctx, cancel := context.WithTimeout(ctx, accessCheckTimeout)
	meta, err := client.Repo(cctx, repo.GitHubOwner, repo.GitHubRepo)
	cancel()
	if err != nil {
		if caller != nil && (isNotFound(err) || gh.Classify(err).Status == http.StatusUnauthorized) {
			s.storeGrant(ctx, caller, repo, permNone)
			s.perms.dropRepo(caller.User.ID, repo.ID)
		}
		return repo, err
	}
	if meta.ID != repo.GitHubRepoID {
		s.identityConflict(ctx, repo, meta)
		return repo, fmt.Errorf("%w: %s/%s now resolves to another GitHub repository", errRepoIdentity, repo.GitHubOwner, repo.GitHubRepo)
	}
	s.followRename(ctx, repo, meta)
	if caller != nil && repo.Authority == "github" {
		p := parsePerm(meta.Permission)
		s.storeGrant(ctx, caller, repo, p)
		s.perms.put(permKey{caller.Tenant.ID, caller.User.ID, caller.User.GitHubID, repo.ID}, permEntry{p: p, at: time.Now()})
	}
	s.repoChecked.Store(repo.ID, time.Now())
	if r, err := s.loadRepo(ctx, "id=?", repo.ID); err == nil {
		repo = r
	}
	return repo, nil
}

func (s *Server) localGrant(ctx context.Context, id *auth.Identity, repo Repo) perm {
	var p int
	if err := s.DB.QueryRowContext(ctx, `SELECT perm FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='local'`, id.Tenant.ID, id.User.ID, repo.ID).Scan(&p); err != nil {
		return permNone
	}
	return perm(p)
}

// storeGrant persists GitHub's answer for the outage lease; "none" deletes the grant at once.
func (s *Server) storeGrant(ctx context.Context, id *auth.Identity, repo Repo, p perm) {
	var prev int
	had := s.DB.QueryRowContext(ctx, `SELECT perm FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='github'`, id.Tenant.ID, id.User.ID, repo.ID).Scan(&prev) == nil
	var err error
	// Only GitHub-verified grants are touched: a local grant is managed by the repository's
	// administrators, never replaced by a GitHub answer.
	if p < permRead {
		_, err = s.DB.ExecContext(ctx, `DELETE FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='github'`, id.Tenant.ID, id.User.ID, repo.ID)
	} else {
		_, err = s.DB.ExecContext(ctx, `INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, github_id, verified_at) VALUES(?,?,?,?, 'github', ?, ?)
			ON CONFLICT(tenant_id, user_id, repo_id) DO UPDATE SET perm=excluded.perm, source='github', github_id=excluded.github_id, verified_at=excluded.verified_at
			WHERE repo_grants.source='github'`,
			id.Tenant.ID, id.User.ID, repo.ID, int(p), id.User.GitHubID, nowMS())
	}
	if err != nil {
		slog.Warn("store repository grant", "repo", repo.ID, "err", err)
		return
	}
	if !had && p >= permRead || had && perm(prev) != p {
		audit.Record(ctx, s.DB, audit.Entry{TenantID: id.Tenant.ID, ActorID: id.User.ID, ActorKind: audit.KindGitHub, Action: "grant.changed", Target: fmt.Sprintf("repo:%d", repo.ID),
			Detail: map[string]any{"from": perm(prev).String(), "to": p.String(), "githubId": id.User.GitHubID}})
	}
}

// storedGrant is the last positive GitHub answer for the caller's current GitHub account.
func (s *Server) storedGrant(ctx context.Context, id *auth.Identity, repo Repo) (perm, time.Time, bool) {
	var p int
	var at, gid int64
	if err := s.DB.QueryRowContext(ctx, `SELECT perm, verified_at, github_id FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='github'`,
		id.Tenant.ID, id.User.ID, repo.ID).Scan(&p, &at, &gid); err != nil || gid != id.User.GitHubID {
		return permNone, time.Time{}, false
	}
	return perm(p), time.UnixMilli(at), true
}

// noteDegraded remembers that a user was recently served from stored access, so the UI
// can say how old the verification is.
func (s *Server) noteDegraded(uid int64, at time.Time) {
	s.degradedMu.Lock()
	defer s.degradedMu.Unlock()
	if s.degraded == nil {
		s.degraded = map[int64]degradedAccess{}
	}
	d := s.degraded[uid]
	if time.Since(d.seen) > time.Minute || at.Before(d.oldest) {
		d.oldest = at
	}
	d.seen = time.Now()
	s.degraded[uid] = d
}

type degradedAccess struct{ oldest, seen time.Time }

func (s *Server) degradedAccess(uid int64) time.Time {
	s.degradedMu.Lock()
	defer s.degradedMu.Unlock()
	d, ok := s.degraded[uid]
	if !ok || time.Since(d.seen) > time.Minute {
		return time.Time{}
	}
	return d.oldest
}

func isNotFound(err error) bool {
	return err != nil && gh.IsNotFound(err)
}

// canRead hides a repo (as not found) from users who can't read it.
func (s *Server) canRead(ctx context.Context, repo Repo) error {
	p, err := s.permission(ctx, repo)
	if err != nil {
		if errors.Is(err, errNoAccess) {
			return errf(404, "repo not found")
		}
		return err
	}
	if p < permRead {
		return errf(404, "repo not found")
	}
	return nil
}

func (s *Server) canWrite(ctx context.Context, repo Repo) error {
	p, err := s.permission(ctx, repo)
	if err != nil {
		if errors.Is(err, errNoAccess) {
			return errf(404, "repo not found")
		}
		return err
	}
	if p < permRead {
		return errf(404, "repo not found")
	}
	if p < permWrite {
		return errf(403, "you need write access to %s", repoLabel(repo))
	}
	return nil
}

func repoLabel(r Repo) string {
	if r.GitHubOwner != "" {
		return r.GitHubOwner + "/" + r.GitHubRepo + " on GitHub"
	}
	return r.Name
}

// readableRepoIDs returns the caller's tenant's repos they can read, for filtering lists.
// It never returns nil: an unauthenticated caller can read nothing.
func (s *Server) readableRepoIDs(ctx context.Context) (map[int64]bool, error) {
	id, ok := auth.FromContext(ctx)
	if !ok {
		return map[int64]bool{}, nil
	}
	repos, err := s.tenantRepos(ctx, id.Tenant.ID)
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	var firstErr error
	for _, r := range repos {
		wg.Add(1)
		sem <- struct{}{}
		go func(r Repo) {
			defer wg.Done()
			defer func() { <-sem }()
			err := s.canRead(ctx, r)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				out[r.ID] = true
			} else if firstErr == nil && !isHTTP(err, 404) {
				firstErr = err
			}
		}(r)
	}
	wg.Wait()
	if len(out) == 0 && firstErr != nil {
		return nil, fmt.Errorf("checking repository access: %w", firstErr)
	}
	return out, nil
}

func isHTTP(err error, code int) bool {
	var he *httpError
	return errors.As(err, &he) && he.code == code
}

// prVisibility builds a per-subscriber filter for live events. It runs at publish time on
// the publisher's goroutine, so it never calls GitHub: it uses a fresh cached answer or a
// stored grant within the outage lease, and drops events when access is unknown. Revoked
// grants and memberships delete what it reads, so they take effect on the next event.
func (s *Server) prVisibility(r *http.Request) func(int64) bool {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		return func(int64) bool { return false }
	}
	return func(prID int64) bool {
		var repo Repo
		if err := s.DB.QueryRow(`SELECT r.id, r.tenant_id, r.authority, r.github_owner FROM prs p JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, prID).
			Scan(&repo.ID, &repo.TenantID, &repo.Authority, &repo.GitHubOwner); err != nil {
			return false
		}
		return s.streamCanRead(id, repo)
	}
}

func (s *Server) repoVisibility(r *http.Request) func(int64) bool {
	id, ok := auth.FromContext(r.Context())
	if !ok {
		return func(int64) bool { return false }
	}
	return func(repoID int64) bool {
		var repo Repo
		if err := s.DB.QueryRow(`SELECT id, tenant_id, authority, github_owner FROM repos WHERE id=?`, repoID).
			Scan(&repo.ID, &repo.TenantID, &repo.Authority, &repo.GitHubOwner); err != nil {
			return false
		}
		return s.streamCanRead(id, repo)
	}
}

func (s *Server) streamCanRead(id *auth.Identity, repo Repo) bool {
	if repo.TenantID != id.Tenant.ID {
		return false
	}
	if s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev {
		return true
	}
	if repo.Authority == "local" {
		return s.localGrant(context.Background(), id, repo) >= permRead
	}
	if id.User.GitHubID == 0 {
		return false
	}
	if e, ok := s.perms.get(permKey{id.Tenant.ID, id.User.ID, id.User.GitHubID, repo.ID}); ok {
		return e.p >= permRead
	}
	p, at, ok := s.storedGrant(context.Background(), id, repo)
	return ok && p >= permRead && s.accessGrace() > 0 && time.Since(at) < s.accessGrace()
}

// onRevoked is called by auth when a user's access in a tenant ends.
func (s *Server) onRevoked(uid, tenant int64) {
	s.perms.drop(uid, tenant)
}
