package api

import (
	"context"
	"net/http"
	"strings"
)

// A stack is a chain of open PRs in one repo where each PR's base branch is another PR's
// head branch. Unbottle shows the whole chain, diffs each layer against the one below, and
// flags layers whose base moved since they were last updated (they need a rebase).

type StackLayer struct {
	ID           int64  `json:"id"`
	Title        string `json:"title"`
	State        string `json:"state"`
	Draft        bool   `json:"draft"`
	HeadRef      string `json:"headRef"`
	BaseRef      string `json:"baseRef"`
	GitHubNumber int    `json:"githubNumber"`
	Author       string `json:"author"`
	Approvals    int    `json:"approvals"`
	Changes      int    `json:"changesRequested"`
	// NeedsRebase: the branch below has commits this layer doesn't contain.
	NeedsRebase bool `json:"needsRebase"`
	Current     bool `json:"current"`
}

type Stack struct {
	Layers []StackLayer `json:"layers"` // bottom (closest to trunk) first
	Trunk  string       `json:"trunk"`
}

func (s *Server) stackFor(ctx context.Context, p PR, repo Repo) (Stack, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+prCols+` FROM prs p JOIN repos r ON r.id=p.repo_id
		WHERE p.repo_id=(SELECT repo_id FROM prs WHERE id=?) AND (p.state='open' OR p.id=?) AND p.change_id IS NULL`, p.ID, p.ID)
	if err != nil {
		return Stack{}, err
	}
	byHead := map[string]PR{}
	var all []PR
	for rows.Next() {
		x, err := scanPR(rows)
		if err != nil {
			rows.Close()
			return Stack{}, err
		}
		all = append(all, x)
		byHead[branchName(x.HeadRef)] = x
	}
	rows.Close()

	// Walk down to the trunk, then up through the single child at each level. Branching
	// stacks (two PRs on the same base) show only the path through the current PR.
	chain := []PR{p}
	seen := map[int64]bool{p.ID: true}
	for cur := p; ; {
		below, ok := byHead[cur.BaseRef]
		if !ok || seen[below.ID] {
			break
		}
		chain = append([]PR{below}, chain...)
		seen[below.ID] = true
		cur = below
	}
	for cur := p; ; {
		var kids []PR
		for _, x := range all {
			if x.BaseRef == branchName(cur.HeadRef) && !seen[x.ID] && x.State == "open" {
				kids = append(kids, x)
			}
		}
		if len(kids) != 1 {
			break
		}
		chain = append(chain, kids[0])
		seen[kids[0].ID] = true
		cur = kids[0]
	}
	st := Stack{Trunk: chain[0].BaseRef, Layers: []StackLayer{}}
	if len(chain) < 2 {
		return st, nil
	}
	m, err := s.mirror(repo)
	if err != nil {
		return st, err
	}
	for _, x := range chain {
		l := StackLayer{ID: x.ID, Title: x.Title, State: x.State, Draft: x.Draft, HeadRef: x.HeadRef, BaseRef: x.BaseRef,
			GitHubNumber: x.GitHubNumber, Author: x.Author, Current: x.ID == p.ID}
		if base, err := m.ResolveRef(ctx, x.BaseRef); err == nil && x.HeadSHA != "" {
			// The base has moved on if it isn't an ancestor of the head anymore.
			if mb, err := m.MergeBase(ctx, base, x.HeadSHA); err == nil && mb != base {
				l.NeedsRebase = true
			}
		}
		s.DB.QueryRowContext(ctx, `SELECT
			COUNT(DISTINCT CASE WHEN state='APPROVED' THEN author END),
			COUNT(DISTINCT CASE WHEN state='CHANGES_REQUESTED' THEN author END)
			FROM pr_reviews v WHERE pr_id=? AND id=(SELECT MAX(id) FROM pr_reviews w WHERE w.pr_id=v.pr_id AND w.author=v.author AND w.state<>'COMMENTED')`, x.ID).
			Scan(&l.Approvals, &l.Changes)
		st.Layers = append(st.Layers, l)
	}
	return st, nil
}

func branchName(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }

func (s *Server) getStack(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if err := s.refuseForChangeReview(r.Context(), p, "a review of a change isn't part of a stack"); err != nil {
		return err
	}
	st, err := s.stackFor(r.Context(), p, repo)
	if err != nil {
		return err
	}
	return ok(w, st)
}
