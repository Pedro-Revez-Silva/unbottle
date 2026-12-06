package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// storeMeta saves GitHub's view of a PR's metadata, unless a local change to it is still
// waiting to reach GitHub (local intent wins until it has synced).
func (s *Server) storeMeta(ctx context.Context, prID int64, m gh.Meta) {
	b, _ := json.Marshal(m)
	if _, err := s.DB.ExecContext(ctx, `UPDATE prs SET meta=?, draft=?, base_ref=CASE WHEN ?<>'' THEN ? ELSE base_ref END WHERE id=?
		AND NOT EXISTS (SELECT 1 FROM sync_jobs WHERE pr_id=prs.id AND kind IN (?,?) AND state IN `+openStates+`)`,
		string(b), m.Draft, m.BaseRef, m.BaseRef, prID, jobPRMeta, jobPRPublish); err != nil {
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

// updateMetaFor changes reviewers, assignees, labels, draft and base in Unbottle and
// queues the same change on GitHub as the caller. After it syncs, the stored copy is
// replaced with what GitHub accepted. Rules Unbottle can check itself (e.g. the author
// can't review their own PR) are enforced here; GitHub's other refusals show as a blocked
// sync with its reason.
func (s *Server) updateMetaFor(ctx context.Context, p PR, repo Repo, in metaIn) (gh.Meta, error) {
	for _, r := range in.AddReviewers {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(r), "@"), p.Author) {
			return gh.Meta{}, errf(422, "request reviewers: review cannot be requested from the pull request author")
		}
	}
	baseChanged := in.BaseRef != "" && in.BaseRef != p.BaseRef
	if baseChanged {
		if review, backed, err := reviewOfPR(ctx, s.DB, p.ID); err != nil {
			return gh.Meta{}, err
		} else if backed {
			return gh.Meta{}, errChangeReview("PR %d reviews change %s, whose target is %s; it can't be retargeted", p.ID, review.ChangeID, p.BaseRef)
		}
		m, err := s.mirror(repo)
		if err != nil {
			return gh.Meta{}, err
		}
		if _, err := m.ResolveRef(ctx, in.BaseRef); err != nil {
			return gh.Meta{}, errf(400, "branch %q not found", in.BaseRef)
		}
	} else {
		in.BaseRef = ""
	}
	if in.Draft != nil && *in.Draft == p.Draft {
		in.Draft = nil
	}
	m := p.Meta
	users, teams := splitTeams(in.AddReviewers)
	m.Reviewers = addFold(m.Reviewers, users...)
	m.TeamReviewers = addFold(m.TeamReviewers, teams...)
	users, teams = splitTeams(in.RemoveReviewers)
	m.Reviewers = removeFold(m.Reviewers, users...)
	m.TeamReviewers = removeFold(m.TeamReviewers, teams...)
	m.Assignees = removeFold(addFold(m.Assignees, in.AddAssignees...), in.RemoveAssignees...)
	if in.Labels != nil {
		colors := map[string]string{}
		for _, l := range m.Labels {
			colors[strings.ToLower(l.Name)] = l.Color
		}
		m.Labels = []gh.Label{}
		for _, l := range in.Labels {
			m.Labels = append(m.Labels, gh.Label{Name: l, Color: colors[strings.ToLower(l)]})
		}
	}
	m.Draft = p.Draft
	if in.Draft != nil {
		m.Draft = *in.Draft
	}
	m.BaseRef = p.BaseRef
	if baseChanged {
		m.BaseRef = in.BaseRef
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return gh.Meta{}, err
	}
	defer tx.Rollback()
	b, _ := json.Marshal(m)
	if _, err := tx.ExecContext(ctx, `UPDATE prs SET meta=?, draft=?, base_ref=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, string(b), m.Draft, m.BaseRef, p.ID); err != nil {
		return gh.Meta{}, err
	}
	queued := false
	if s.mirrored(ctx, tx, p, repo) && !in.empty() {
		if _, err := enqueue(ctx, tx, newJob{Kind: jobPRMeta, PRID: p.ID, Entity: fmt.Sprintf("pr:%d", p.ID), Actor: userOf(ctx), Payload: in,
			Keys: []jobKey{subj(fmt.Sprintf("pr:%d:meta", p.ID))}}); err != nil {
			return gh.Meta{}, err
		}
		queued = true
	}
	if err := tx.Commit(); err != nil {
		return gh.Meta{}, err
	}
	if queued {
		s.afterEnqueue(p.ID)
	}
	if baseChanged {
		if _, err := s.refresh(ctx, p.ID, false); err != nil {
			return gh.Meta{}, err
		}
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return m, nil
}

func (in metaIn) empty() bool {
	return len(in.AddReviewers)+len(in.RemoveReviewers)+len(in.AddAssignees)+len(in.RemoveAssignees) == 0 &&
		in.Labels == nil && in.Draft == nil && in.BaseRef == ""
}

func addFold(xs []string, add ...string) []string {
	out := append([]string{}, xs...)
	for _, a := range add {
		if a != "" && !containsFold(out, a) {
			out = append(out, a)
		}
	}
	return out
}

func removeFold(xs []string, rm ...string) []string {
	out := []string{}
	for _, x := range xs {
		if !containsFold(rm, x) {
			out = append(out, x)
		}
	}
	return out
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
	if repo.GitHubOwner == "" {
		// Native Unbottle-hosted repository: offer active workspace members granted access to it.
		rows, err := s.DB.QueryContext(r.Context(), `SELECT u.id, u.login, u.name, u.email
			FROM repo_grants g
			JOIN tenant_members m ON m.tenant_id=g.tenant_id AND m.user_id=g.user_id AND m.status='active'
			JOIN users u ON u.id=g.user_id AND u.status='active'
			WHERE g.repo_id=? AND g.tenant_id=? AND g.source='local' AND g.perm>=?
			ORDER BY lower(u.name), u.id`, repo.ID, repo.TenantID, int(permRead))
		if err != nil {
			return err
		}
		defer rows.Close()
		out := []gh.Candidate{}
		for rows.Next() {
			var u auth.User
			if err := rows.Scan(&u.ID, &u.Login, &u.Name, &u.Email); err != nil {
				return err
			}
			handle := displayHandle(u)
			if handle == "" || strings.EqualFold(handle, p.Author) || (p.AuthorID > 0 && u.ID == p.AuthorID) {
				continue
			}
			out = append(out, gh.Candidate{Login: handle, Name: u.Name})
		}
		return ok(w, map[string]any{"people": out, "labels": []gh.Label{}})
	}
	c := s.ghc(r.Context(), repo)
	if c == nil {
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
