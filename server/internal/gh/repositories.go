package gh

import (
	"context"

	"github.com/google/go-github/v74/github"
)

// AccessibleRepository is a repository returned using the caller's own credentials.
// GitHub App user tokens only see the intersection of the App's installation and the
// user's access. Listing does not register a repository or grant anyone access.
type AccessibleRepository struct {
	ID         int64
	FullName   string
	Private    bool
	Permission string
}

func (c *Client) AccessibleRepositories(ctx context.Context, page int) ([]AccessibleRepository, int, error) {
	repos, resp, err := c.c.Repositories.ListByAuthenticatedUser(ctx, &github.RepositoryListByAuthenticatedUserOptions{
		Sort: "pushed", Direction: "desc", ListOptions: github.ListOptions{Page: page, PerPage: 100},
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]AccessibleRepository, 0, len(repos))
	for _, r := range repos {
		if r == nil || r.GetID() <= 0 || r.GetFullName() == "" {
			continue
		}
		p := ""
		for _, level := range []string{"admin", "maintain", "push", "triage", "pull"} {
			if r.GetPermissions()[level] {
				p = level
				break
			}
		}
		if p == "" && !r.GetPrivate() {
			p = "pull"
		}
		out = append(out, AccessibleRepository{ID: r.GetID(), FullName: r.GetFullName(), Private: r.GetPrivate(), Permission: p})
	}
	return out, resp.NextPage, nil
}

func (c *Client) AllAccessibleRepositories(ctx context.Context, maxPages int) ([]AccessibleRepository, bool, error) {
	if maxPages <= 0 {
		maxPages = 1
	}
	var all []AccessibleRepository
	seen := make(map[int64]bool)
	for page := 1; page <= maxPages; page++ {
		repos, next, err := c.AccessibleRepositories(ctx, page)
		if err != nil {
			return nil, false, err
		}
		for _, r := range repos {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			all = append(all, r)
		}
		if next == 0 || next <= page {
			return all, false, nil
		}
	}
	return all, true, nil
}
