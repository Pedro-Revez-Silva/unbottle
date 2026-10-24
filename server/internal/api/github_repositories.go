package api

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

var appSlug = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,99}$`)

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
	for k := range q {
		if k != "page" {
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
	ctx, cancel := context.WithTimeout(r.Context(), accessCheckTimeout)
	defer cancel()
	// Deliberately never use s.Bot or another member's credentials for this list.
	repos, next, err := id.GH.AccessibleRepositories(ctx, page)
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
	return ok(w, map[string]any{"repositories": out, "nextPage": next})
}
