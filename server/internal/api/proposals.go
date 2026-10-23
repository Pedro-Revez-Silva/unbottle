package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

// Walkthrough proposals let agents (or reviewers) suggest a reading order without touching
// the author's walkthrough. Anyone who can read the PR may propose; accepting one replaces
// the walkthrough and needs write access, like editing it directly.

type Proposal struct {
	ID        int64       `json:"id"`
	Author    string      `json:"author"`
	AuthorID  int64       `json:"authorId,omitempty"` // stable local account; 0 when unknown
	Rationale string      `json:"rationale,omitempty"`
	Sections  []sectionIn `json:"sections"`
	HeadSHA   string      `json:"headSha"`
	// Stale: the PR moved on since the proposal was made; hunks that no longer exist are
	// dropped on accept and their replacements land in "Other changes".
	Stale     bool   `json:"stale"`
	CreatedAt string `json:"createdAt"`
}

type proposalIn struct {
	Sections  []sectionIn `json:"sections"`
	Rationale string      `json:"rationale,omitempty"`
}

type proposalResult struct {
	Proposal Proposal `json:"proposal"`
	// Dropped lists hunk IDs that aren't in the PR's current diff (or were repeated).
	Dropped []string `json:"dropped"`
	// Unassigned counts hunks the proposal leaves out; they appear under "Other changes".
	Unassigned int `json:"unassigned"`
}

// hunkIndex maps every addressable ID in the diff (hunks, plus file:<path> for files
// without hunks) to its file, mirroring what walkthrough sections accept.
func hunkIndex(d *diff.Diff) map[string]string {
	idx := map[string]string{}
	for _, f := range d.Files {
		for _, h := range f.Hunks {
			idx[h.ID] = f.Path
		}
		if len(f.Hunks) == 0 {
			idx["file:"+f.Path] = f.Path
		}
	}
	return idx
}

// cleanSections keeps the hunk IDs present in the diff, each once, and reports the rest.
func cleanSections(d *diff.Diff, in []sectionIn) ([]sectionIn, []string, int, error) {
	idx := hunkIndex(d)
	seen := map[string]bool{}
	dropped := []string{}
	out := make([]sectionIn, 0, len(in))
	for i, sec := range in {
		sec.Title = strings.TrimSpace(sec.Title)
		if sec.Title == "" {
			return nil, nil, 0, errf(400, "section %d needs a title", i+1)
		}
		hunks := []string{}
		for _, h := range sec.Hunks {
			h = strings.TrimSpace(h)
			if _, ok := idx[h]; !ok || seen[h] {
				dropped = append(dropped, h)
				continue
			}
			seen[h] = true
			hunks = append(hunks, h)
		}
		out = append(out, sectionIn{Title: sec.Title, Body: sec.Body, Hunks: hunks})
	}
	return out, dropped, len(idx) - len(seen), nil
}

func (s *Server) proposeWalkthrough(ctx context.Context, p PR, repo Repo, in proposalIn) (proposalResult, error) {
	if len(in.Sections) == 0 {
		return proposalResult{}, errf(400, "a proposal needs at least one section")
	}
	if p.HeadSHA == "" {
		return proposalResult{}, errf(409, "PR has no resolved head yet")
	}
	d, err := s.diffFor(ctx, repo, p.MergeBase, p.HeadSHA)
	if err != nil {
		return proposalResult{}, err
	}
	secs, dropped, unassigned, err := cleanSections(d, in.Sections)
	if err != nil {
		return proposalResult{}, err
	}
	b, _ := json.Marshal(secs)
	res, err := s.DB.ExecContext(ctx, `INSERT INTO walkthrough_proposals(pr_id, author, author_id, rationale, sections, head_sha) VALUES(?,?,?,?,?,?)`,
		p.ID, userOf(ctx), userIDOf(ctx), strings.TrimSpace(in.Rationale), string(b), p.HeadSHA)
	if err != nil {
		return proposalResult{}, err
	}
	id, _ := res.LastInsertId()
	s.Events.Publish(Event{Type: "walkthrough", PR: p.ID})
	pr, err := s.proposal(ctx, p, id)
	return proposalResult{Proposal: pr, Dropped: dropped, Unassigned: unassigned}, err
}

const proposalCols = `id, author, rationale, sections, head_sha, created_at, author_id`

func (s *Server) scanProposals(ctx context.Context, p PR, where string, args ...any) ([]Proposal, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+proposalCols+` FROM walkthrough_proposals WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Proposal{}
	for rows.Next() {
		var x Proposal
		var secs string
		if err := rows.Scan(&x.ID, &x.Author, &x.Rationale, &secs, &x.HeadSHA, &x.CreatedAt, &x.AuthorID); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(secs), &x.Sections)
		x.Stale = x.HeadSHA != p.HeadSHA
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Server) proposal(ctx context.Context, p PR, id int64) (Proposal, error) {
	ps, err := s.scanProposals(ctx, p, "pr_id=? AND id=?", p.ID, id)
	if err != nil {
		return Proposal{}, err
	}
	if len(ps) == 0 {
		return Proposal{}, errf(404, "proposal not found")
	}
	return ps[0], nil
}

// acceptProposal replaces the walkthrough with the proposal (revalidated against the current
// diff) and removes it.
func (s *Server) acceptProposal(ctx context.Context, p PR, repo Repo, id int64) error {
	x, err := s.proposal(ctx, p, id)
	if err != nil {
		return err
	}
	if p.HeadSHA == "" {
		return errf(409, "PR has no resolved head yet")
	}
	d, err := s.diffFor(ctx, repo, p.MergeBase, p.HeadSHA)
	if err != nil {
		return err
	}
	secs, _, _, err := cleanSections(d, x.Sections)
	if err != nil {
		return err
	}
	if err := s.replaceWalkthrough(ctx, p, repo, secs); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `DELETE FROM walkthrough_proposals WHERE id=?`, id)
	return err
}

func (s *Server) listProposals(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	ps, err := s.scanProposals(r.Context(), p, "pr_id=?", p.ID)
	if err != nil {
		return err
	}
	return ok(w, ps)
}

func (s *Server) createProposal(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in proposalIn
	if err := decode(r, &in); err != nil {
		return err
	}
	res, err := s.proposeWalkthrough(r.Context(), p, repo, in)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, res)
}

func (s *Server) acceptProposalHandler(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	pid, err := pathID(r, "pid")
	if err != nil {
		return err
	}
	if err := s.acceptProposal(r.Context(), p, repo, pid); err != nil {
		return err
	}
	return s.getWalkthrough(w, r)
}

// dismissProposal deletes a proposal. Its author may withdraw it; otherwise it takes the
// write access needed to edit the walkthrough.
func (s *Server) dismissProposal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	p, repo, err := s.openPR(r.Context(), id, false)
	if err != nil {
		return err
	}
	pid, err := pathID(r, "pid")
	if err != nil {
		return err
	}
	x, err := s.proposal(r.Context(), p, pid)
	if err != nil {
		return err
	}
	if x.AuthorID == 0 || x.AuthorID != userIDOf(r.Context()) {
		if err := s.canWrite(r.Context(), repo); err != nil {
			return err
		}
	}
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM walkthrough_proposals WHERE id=?`, pid); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "walkthrough", PR: p.ID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}
