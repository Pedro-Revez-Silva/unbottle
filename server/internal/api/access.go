package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
)

// Access mirrors GitHub: a user sees a repository in Unbottle only if they can read it on
// GitHub, and writes need push (or triage, for review actions GitHub allows to them).
// GitHub still enforces every action; this keeps Unbottle from showing code or discussion to
// people who couldn't see it on github.com.

type perm int

const (
	permNone perm = iota
	permRead
	permTriage
	permWrite
	permAdmin
)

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

type permKey struct {
	user string
	repo string
}

type permEntry struct {
	p   perm
	at  time.Time
	err error
}

type permCache struct {
	mu sync.Mutex
	m  map[permKey]permEntry
}

const permTTL = 5 * time.Minute

func (c *permCache) get(k permKey) (permEntry, bool) {
	e, ok := c.peek(k)
	if !ok || time.Since(e.at) > permTTL {
		return permEntry{}, false
	}
	return e, true
}

// peek ignores expiry: event filtering uses the last known answer, since only API
// requests (which refresh it) can reveal content anyway.
func (c *permCache) peek(k permKey) (permEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	return e, ok
}

func (c *permCache) put(k permKey, e permEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[permKey]permEntry{}
	}
	c.m[k] = e
}

var errNoAccess = errors.New("no access")

// permission returns the caller's access to repo. Outside a signed-in request (background
// jobs) and in dev mode everything is allowed. Local repos without a GitHub link are
// visible to every signed-in user.
func (s *Server) permission(ctx context.Context, repo Repo) (perm, error) {
	id, ok := auth.FromContext(ctx)
	if !ok || !s.Auth.Enabled() {
		return permAdmin, nil
	}
	if repo.GitHubOwner == "" {
		return permWrite, nil
	}
	if id.GH == nil {
		return permNone, errNoAccess
	}
	k := permKey{strings.ToLower(id.User.Login), strings.ToLower(repo.GitHubOwner + "/" + repo.GitHubRepo)}
	if e, ok := s.perms.get(k); ok {
		return e.p, e.err
	}
	p, err := id.GH.RepoPermission(ctx, repo.GitHubOwner, repo.GitHubRepo)
	e := permEntry{p: parsePerm(p), at: time.Now()}
	if err != nil {
		// Not found means no access; anything else (rate limit, outage) is not cached.
		if !isNotFound(err) {
			return permNone, err
		}
		e.p = permNone
	}
	s.perms.put(k, e)
	return e.p, nil
}

func isNotFound(err error) bool {
	return err != nil && (strings.Contains(err.Error(), " 404 ") || strings.Contains(err.Error(), "404 Not Found"))
}

// canRead hides a repo (as not found) from users who can't read it on GitHub.
func (s *Server) canRead(ctx context.Context, repo Repo) error {
	p, err := s.permission(ctx, repo)
	if err != nil {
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
		return err
	}
	if p < permRead {
		return errf(404, "repo not found")
	}
	if p < permWrite {
		return errf(403, "you need write access to %s/%s on GitHub", repo.GitHubOwner, repo.GitHubRepo)
	}
	return nil
}

// readableRepoIDs returns the repos the caller can read, for filtering lists.
// A nil map means "all".
func (s *Server) readableRepoIDs(ctx context.Context) (map[int64]bool, error) {
	if _, ok := auth.FromContext(ctx); !ok || !s.Auth.Enabled() {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, source, github_owner, github_repo, COALESCE(last_fetched,'') FROM repos`)
	if err != nil {
		return nil, err
	}
	var repos []Repo
	for rows.Next() {
		var r Repo
		rows.Scan(&r.ID, &r.Name, &r.Source, &r.GitHubOwner, &r.GitHubRepo, &r.LastFetched)
		repos = append(repos, r)
	}
	rows.Close()
	out := map[int64]bool{}
	// Permission lookups are independent; run them concurrently on first load.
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
// the publisher's goroutine, so it only consults cached permissions (refreshed by the
// subscriber's normal API traffic) and drops events when access is unknown.
func (s *Server) prVisibility(r *http.Request) func(int64) bool {
	ctx := r.Context()
	if _, ok := auth.FromContext(ctx); !ok || !s.Auth.Enabled() {
		return nil
	}
	id, _ := auth.FromContext(ctx)
	login := strings.ToLower(id.User.Login)
	return func(prID int64) bool {
		var owner, name string
		if err := s.DB.QueryRow(`SELECT r.github_owner, r.github_repo FROM prs p JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, prID).Scan(&owner, &name); err != nil {
			return false
		}
		if owner == "" {
			return true
		}
		e, ok := s.perms.peek(permKey{login, strings.ToLower(owner + "/" + name)})
		return ok && e.err == nil && e.p >= permRead
	}
}
