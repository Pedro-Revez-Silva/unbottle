package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

func (s *Server) storeMeta(ctx context.Context, prID int64, m gh.Meta) {
	b, _ := json.Marshal(m)
	if _, err := s.DB.ExecContext(ctx, `UPDATE prs SET meta=?, draft=?, base_ref=CASE WHEN ?<>'' THEN ? ELSE base_ref END WHERE id=?`,
		string(b), m.Draft, m.BaseRef, m.BaseRef, prID); err != nil {
		slog.Warn("store PR meta", "pr", prID, "err", err)
	}
}

func parseMeta(raw string) gh.Meta {
	m := gh.Meta{Reviewers: []string{}, TeamReviewers: []string{}, Assignees: []string{}, Labels: []gh.Label{}}
	json.Unmarshal([]byte(raw), &m)
	if m.Reviewers == nil {
		m.Reviewers = []string{}
	}
	if m.TeamReviewers == nil {
		m.TeamReviewers = []string{}
	}
	if m.Assignees == nil {
		m.Assignees = []string{}
	}
	if m.Labels == nil {
		m.Labels = []gh.Label{}
	}
	return m
}

// refreshMeta pulls reviewers, assignees, labels, draft and base from GitHub.
func (s *Server) refreshMeta(ctx context.Context, p PR, repo Repo) (gh.Meta, error) {
	c := s.ghc(ctx, repo)
	if c == nil || p.GitHubNumber == 0 {
		return p.Meta, nil
	}
	m, err := c.Meta(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return p.Meta, err
	}
	s.storeMeta(ctx, p.ID, m)
	return m, nil
}

type metaIn struct {
	AddReviewers    []string `json:"addReviewers"`
	RemoveReviewers []string `json:"removeReviewers"`
	AddAssignees    []string `json:"addAssignees"`
	RemoveAssignees []string `json:"removeAssignees"`
	Labels          []string `json:"labels"` // full replacement when present
	Draft           *bool    `json:"draft"`
	BaseRef         string   `json:"baseRef"`
}

func (s *Server) updateMeta(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in metaIn
	if err := decode(r, &in); err != nil {
		return err
	}
	meta, err := s.updateMetaFor(r.Context(), p, repo, in)
	if err != nil {
		return err
	}
	return ok(w, meta)
}

// updateMetaFor applies changes on GitHub as the caller, then re-reads GitHub's view so the
// stored copy reflects what GitHub accepted (e.g. it ignores the author as a reviewer).
func (s *Server) updateMetaFor(ctx context.Context, p PR, repo Repo, in metaIn) (gh.Meta, error) {
	c := s.ghc(ctx, repo)
	if c == nil || p.GitHubNumber == 0 {
		return gh.Meta{}, errf(400, "open the PR on GitHub first")
	}
	o, n, num := repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber
	users, teams := splitTeams(in.AddReviewers)
	if len(users)+len(teams) > 0 {
		if err := c.RequestReviewers(ctx, o, n, num, users, teams); err != nil {
			return gh.Meta{}, errf(422, "request reviewers: %v", err)
		}
	}
	users, teams = splitTeams(in.RemoveReviewers)
	if len(users)+len(teams) > 0 {
		if err := c.RemoveReviewers(ctx, o, n, num, users, teams); err != nil {
			return gh.Meta{}, errf(422, "remove reviewers: %v", err)
		}
	}
	if len(in.AddAssignees) > 0 {
		if err := c.AddAssignees(ctx, o, n, num, in.AddAssignees); err != nil {
			return gh.Meta{}, errf(422, "assign: %v", err)
		}
	}
	if len(in.RemoveAssignees) > 0 {
		if err := c.RemoveAssignees(ctx, o, n, num, in.RemoveAssignees); err != nil {
			return gh.Meta{}, errf(422, "unassign: %v", err)
		}
	}
	if in.Labels != nil {
		if err := c.SetLabels(ctx, o, n, num, in.Labels); err != nil {
			return gh.Meta{}, errf(422, "labels: %v", err)
		}
	}
	if in.Draft != nil && *in.Draft != p.Draft {
		if err := c.SetDraft(ctx, o, n, num, *in.Draft); err != nil {
			return gh.Meta{}, errf(422, "draft: %v", err)
		}
	}
	if in.BaseRef != "" && in.BaseRef != p.BaseRef {
		m, err := s.mirror(repo)
		if err != nil {
			return gh.Meta{}, err
		}
		if _, err := m.ResolveRef(ctx, in.BaseRef); err != nil {
			return gh.Meta{}, errf(400, "branch %q not found", in.BaseRef)
		}
		if err := c.SetBase(ctx, o, n, num, in.BaseRef); err != nil {
			return gh.Meta{}, errf(422, "change base: %v", err)
		}
	}
	meta, err := s.refreshMeta(ctx, p, repo)
	if err != nil {
		return gh.Meta{}, err
	}
	if in.BaseRef != "" {
		if _, err := s.refresh(ctx, p.ID, false); err != nil {
			return gh.Meta{}, err
		}
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return meta, nil
}

// Team reviewers are written as "org/slug" or "@org/slug", as on GitHub.
func splitTeams(xs []string) (users, teams []string) {
	for _, x := range xs {
		x = strings.TrimPrefix(strings.TrimSpace(x), "@")
		if x == "" {
			continue
		}
		if i := strings.Index(x, "/"); i >= 0 {
			teams = append(teams, x[i+1:])
		} else {
			users = append(users, x)
		}
	}
	return
}

func (s *Server) candidates(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	c := s.ghc(r.Context(), repo)
	if c == nil || repo.GitHubOwner == "" {
		return ok(w, map[string]any{"people": []any{}, "labels": []any{}})
	}
	people, labels, err := c.Candidates(r.Context(), repo.GitHubOwner, repo.GitHubRepo)
	if err != nil {
		return err
	}
	// The author can't review their own PR, so don't offer them.
	out := people[:0]
	for _, c := range people {
		if c.Team || !strings.EqualFold(c.Login, p.Author) {
			out = append(out, c)
		}
	}
	if out == nil {
		out = []gh.Candidate{}
	}
	if labels == nil {
		labels = []gh.Label{}
	}
	return ok(w, map[string]any{"people": out, "labels": labels, "org": repo.GitHubOwner})
}
