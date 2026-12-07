package api

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

var appSlug = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,99}$`)

const (
	githubCatalogTTL           = time.Minute
	githubCatalogMaxUsers      = 64
	githubCatalogMaxPages      = 20
	githubCatalogPageSize      = 100
	githubCatalogSearchTimeout = 25 * time.Second
	githubCatalogMaxQueryLen   = 200
)

type ghCatalogKey struct {
	tenantID int64
	userID   int64
	githubID int64
}

type ghCatalogEntry struct {
	repos     []gh.AccessibleRepository
	truncated bool
	expires   time.Time
}

type ghCatalogFlight struct {
	done      chan struct{}
	repos     []gh.AccessibleRepository
	truncated bool
	err       error
}

type ghCatalogCache struct {
	mu       sync.Mutex
	entries  map[ghCatalogKey]ghCatalogEntry
	inflight map[ghCatalogKey]*ghCatalogFlight
}

func (c *ghCatalogCache) get(k ghCatalogKey) ([]gh.AccessibleRepository, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if !ok || time.Now().After(e.expires) {
		delete(c.entries, k)
		return nil, false, false
	}
	return e.repos, e.truncated, true
}

func (c *ghCatalogCache) put(k ghCatalogKey, repos []gh.AccessibleRepository, truncated bool) {
	now := time.Now()
	copied := append([]gh.AccessibleRepository(nil), repos...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[ghCatalogKey]ghCatalogEntry)
	}
	if _, exists := c.entries[k]; !exists && len(c.entries) >= githubCatalogMaxUsers {
		for ek, ev := range c.entries {
			if now.After(ev.expires) {
				delete(c.entries, ek)
			}
		}
		if len(c.entries) >= githubCatalogMaxUsers {
			var oldest ghCatalogKey
			var oldestExp time.Time
			for ek, ev := range c.entries {
				if oldestExp.IsZero() || ev.expires.Before(oldestExp) {
					oldest, oldestExp = ek, ev.expires
				}
			}
			delete(c.entries, oldest)
		}
	}
	c.entries[k] = ghCatalogEntry{repos: copied, truncated: truncated, expires: now.Add(githubCatalogTTL)}
}

func (c *ghCatalogCache) drop(userID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.userID == userID {
			delete(c.entries, k)
		}
	}
}

func (c *ghCatalogCache) load(ctx context.Context, k ghCatalogKey, fetch func(context.Context) ([]gh.AccessibleRepository, bool, error)) ([]gh.AccessibleRepository, bool, error) {
	if repos, truncated, ok := c.get(k); ok {
		return repos, truncated, nil
	}
	c.mu.Lock()
	if e, ok := c.entries[k]; ok && !time.Now().After(e.expires) {
		c.mu.Unlock()
		return e.repos, e.truncated, nil
	}
	if f, ok := c.inflight[k]; ok {
		c.mu.Unlock()
		select {
		case <-f.done:
			return f.repos, f.truncated, f.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	if c.inflight == nil {
		c.inflight = make(map[ghCatalogKey]*ghCatalogFlight)
	}
	f := &ghCatalogFlight{done: make(chan struct{})}
	c.inflight[k] = f
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			delete(c.inflight, k)
			c.mu.Unlock()
			close(f.done)
		}()
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubCatalogSearchTimeout)
		defer cancel()
		repos, truncated, err := fetch(fetchCtx)
		f.repos, f.truncated, f.err = repos, truncated, err
		if err == nil {
			c.put(k, repos, truncated)
		}
	}()

	select {
	case <-f.done:
		return f.repos, f.truncated, f.err
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

// githubInstallURL uses only operator configuration and a fixed GitHub path; no user
// input or upstream redirect can choose the destination.
func (s *Server) githubInstallURL() string {
	if !appSlug.MatchString(s.GitHubAppSlug) || s.Auth == nil || s.Auth.OAuth == nil {
		return ""
	}
	base := strings.TrimRight(s.Auth.OAuth.WebURL, "/")
	if base == "" {
		base = "https://github.com"
	}
	return base + "/apps/" + url.PathEscape(s.GitHubAppSlug) + "/installations/new"
}

func githubCatalogRank(fullName, needle string) int {
	full := strings.ToLower(fullName)
	repo := full
	if _, name, ok := strings.Cut(full, "/"); ok {
		repo = name
	}
	if repo == needle || full == needle {
		return 0
	}
	if strings.HasPrefix(repo, needle) {
		return 1
	}
	if strings.HasPrefix(full, needle) {
		return 2
	}
	return 3
}

func filterGitHubRepositories(repos []gh.AccessibleRepository, query string) []gh.AccessibleRepository {
	needle := strings.ToLower(query)
	matched := make([]gh.AccessibleRepository, 0)
	for _, repo := range repos {
		if strings.Contains(strings.ToLower(repo.FullName), needle) {
			matched = append(matched, repo)
		}
	}
	slices.SortStableFunc(matched, func(a, b gh.AccessibleRepository) int {
		return cmp.Compare(githubCatalogRank(a.FullName, needle), githubCatalogRank(b.FullName, needle))
	})
	return matched
}

func (s *Server) githubRepositories(w http.ResponseWriter, r *http.Request) error {
	id, authenticated := auth.FromContext(r.Context())
	if !authenticated || id.GH == nil || id.GHStale {
		return errf(http.StatusConflict, "Connect GitHub in Settings to browse your repositories. If it is already connected, reconnect to refresh your authorization.")
	}
	q := r.URL.Query()
	page := 1
	if len(q["page"]) > 1 {
		return errf(http.StatusBadRequest, "page must be a single positive number")
	}
	if len(q["q"]) > 1 {
		return errf(http.StatusBadRequest, "q must be a single search query")
	}
	for k := range q {
		if k != "page" && k != "q" {
			return errf(http.StatusBadRequest, "unknown query parameter")
		}
	}
	if v, present := q["page"]; present {
		var err error
		page, err = strconv.Atoi(v[0])
		if err != nil || page < 1 || page > 10000 {
			return errf(http.StatusBadRequest, "page must be between 1 and 10000")
		}
	}
	query := strings.TrimSpace(q.Get("q"))
	if len(query) > githubCatalogMaxQueryLen {
		return errf(http.StatusBadRequest, "search query is too long")
	}

	key := ghCatalogKey{tenantID: id.Tenant.ID, userID: id.User.ID, githubID: id.User.GitHubID}
	var (
		repos     []gh.AccessibleRepository
		next      int
		truncated bool
		err       error
		ctx       context.Context
		cancel    context.CancelFunc
	)
	if query == "" {
		ctx, cancel = context.WithTimeout(r.Context(), accessCheckTimeout)
		defer cancel()
		// Deliberately never use s.Bot or another member's credentials for this list.
		repos, next, err = id.GH.AccessibleRepositories(ctx, page)
		if err == nil && page == 1 && next == 0 {
			s.ghCatalog.put(key, repos, false)
		}
	} else {
		ctx, cancel = context.WithTimeout(r.Context(), githubCatalogSearchTimeout)
		defer cancel()
		var all []gh.AccessibleRepository
		all, truncated, err = s.ghCatalog.load(ctx, key, func(fctx context.Context) ([]gh.AccessibleRepository, bool, error) {
			return id.GH.AllAccessibleRepositories(fctx, githubCatalogMaxPages)
		})
		if err == nil {
			matched := filterGitHubRepositories(all, query)
			start := min((page-1)*githubCatalogPageSize, len(matched))
			end := min(start+githubCatalogPageSize, len(matched))
			repos = matched[start:end]
			if end < len(matched) {
				next = page + 1
			}
		}
	}
	if err != nil {
		if f := gh.Classify(err); f.Retry {
			return errf(http.StatusServiceUnavailable, "GitHub is unavailable or rate limited. Your saved repositories are still available; try browsing again later.")
		}
		return errf(http.StatusConflict, "GitHub did not allow repository browsing. Reconnect your account, and check the App installation and organization approval.")
	}
	registered, err := s.tenantRepos(ctx, id.Tenant.ID)
	if err != nil {
		return err
	}
	known := make(map[int64]bool, len(registered))
	for _, r := range registered {
		if r.GitHubRepoID > 0 && (r.Authority != "local" || s.localGrant(ctx, id, r) >= permRead) {
			known[r.GitHubRepoID] = true
		}
	}
	type entry struct {
		ID         int64  `json:"id"`
		FullName   string `json:"fullName"`
		Private    bool   `json:"private"`
		Permission string `json:"permission"`
		Registered bool   `json:"registered"`
	}
	out := make([]entry, 0, len(repos))
	for _, repo := range repos {
		p := parsePerm(repo.Permission)
		if p < permRead {
			continue
		}
		if p < permWrite {
			p = permRead
		}
		out = append(out, entry{repo.ID, repo.FullName, repo.Private, p.String(), known[repo.ID]})
	}
	resp := map[string]any{"repositories": out, "nextPage": next}
	if truncated {
		resp["partial"] = true
	}
	return ok(w, resp)
}
