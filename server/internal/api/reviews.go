package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

type Review struct {
	ID          int64  `json:"id"`
	Author      string `json:"author"`
	State       string `json:"state"` // APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED
	Body        string `json:"body,omitempty"`
	CommitSHA   string `json:"commitSha"`
	GitHubURL   string `json:"githubUrl,omitempty"`
	SubmittedAt string `json:"submittedAt"`
}

func (s *Server) reviews(ctx context.Context, prID int64) ([]Review, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, author, state, body, commit_sha, github_url, submitted_at FROM pr_reviews WHERE pr_id=? ORDER BY submitted_at, id`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Review{}
	for rows.Next() {
		var r Review
		if err := rows.Scan(&r.ID, &r.Author, &r.State, &r.Body, &r.CommitSHA, &r.GitHubURL, &r.SubmittedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) listReviews(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	rs, err := s.reviews(r.Context(), p.ID)
	if err != nil {
		return err
	}
	return ok(w, rs)
}

// submitReview publishes the reviewer's pending comments together with a verdict, as one
// GitHub review. Comments GitHub can't place on its diff are posted separately with a link.
func (s *Server) submitReview(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Event string `json:"event"` // APPROVE | REQUEST_CHANGES | COMMENT
		Body  string `json:"body"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	rv, err := s.submitReviewFor(r.Context(), p, repo, in.Event, in.Body)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, rv)
}

func (s *Server) submitReviewFor(ctx context.Context, p PR, repo Repo, event, body string) (Review, error) {
	state := map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[event]
	if state == "" {
		return Review{}, errf(400, "event must be APPROVE, REQUEST_CHANGES or COMMENT")
	}
	if event == "REQUEST_CHANGES" && strings.TrimSpace(body) == "" {
		return Review{}, errf(400, "explain what needs to change")
	}
	user := userOf(ctx)
	if user == p.Author && event != "COMMENT" {
		return Review{}, errf(400, "you can't approve or request changes on your own PR")
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+commentCols+` FROM comments WHERE pr_id=? AND author=? AND pending=1 ORDER BY id`, p.ID, user)
	if err != nil {
		return Review{}, err
	}
	var pending []Comment
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			rows.Close()
			return Review{}, err
		}
		pending = append(pending, c)
	}
	rows.Close()
	if event == "COMMENT" && strings.TrimSpace(body) == "" && len(pending) == 0 {
		return Review{}, errf(400, "nothing to submit")
	}

	rv := Review{Author: user, State: state, Body: body, CommitSHA: p.HeadSHA}
	if s.hasGH(ctx, repo) && p.GitHubNumber > 0 {
		if err := s.submitToGitHub(ctx, p, repo, event, body, pending, &rv); err != nil {
			return Review{}, errf(502, "GitHub rejected the review: %v", err)
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Review{}, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO pr_reviews(pr_id, author, state, body, commit_sha, github_id, github_url) VALUES(?,?,?,?,?,?,?)`,
		p.ID, user, state, body, p.HeadSHA, rv.ID, rv.GitHubURL)
	if err != nil {
		return Review{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE comments SET pending=0, commit_sha=? WHERE pr_id=? AND author=? AND pending=1 AND github_id=0`, p.HeadSHA, p.ID, user); err != nil {
		return Review{}, err
	}
	// A verdict also records the head as reviewed, powering "changes since your review".
	if _, err := tx.ExecContext(ctx, `INSERT INTO reviews(pr_id, user, head_sha) VALUES(?,?,?)
		ON CONFLICT(pr_id, user) DO UPDATE SET head_sha=excluded.head_sha, at=strftime('%Y-%m-%dT%H:%M:%SZ','now')`, p.ID, user, p.HeadSHA); err != nil {
		return Review{}, err
	}
	if err := tx.Commit(); err != nil {
		return Review{}, err
	}
	rv.ID, _ = res.LastInsertId()
	s.Events.Publish(Event{Type: "comments", PR: p.ID})
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return rv, nil
}

func (s *Server) submitToGitHub(ctx context.Context, p PR, repo Repo, event, body string, pending []Comment, rv *Review) error {
	var drafts []gh.DraftComment
	var fallback []Comment
	// GitHub only accepts comments on lines inside its own diff of the current head.
	inDiff, _ := s.githubPlaceable(ctx, repo, p)
	for _, c := range pending {
		if inDiff(c.FilePath, c.Line, c.Side) {
			drafts = append(drafts, gh.DraftComment{Path: c.FilePath, Line: c.Line, Side: c.Side, Body: c.Body})
		} else {
			fallback = append(fallback, c)
		}
	}
	res, err := s.ghc(ctx, repo).SubmitReview(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, p.HeadSHA, event, body, drafts)
	if err != nil {
		return err
	}
	rv.ID, rv.GitHubURL = res.ID, res.URL
	if len(drafts) > 0 {
		// Map the created GitHub comments back to ours so replies and resolution sync.
		created, err := s.ghc(ctx, repo).ListReviewComments(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, res.ID)
		if err == nil {
			used := map[int64]bool{}
			for _, c := range pending {
				for _, g := range created {
					if !used[g.ID] && g.Path == c.FilePath && g.Line == c.Line && g.Body == c.Body {
						used[g.ID] = true
						s.DB.ExecContext(ctx, `UPDATE comments SET github_id=?, github_url=?, github_kind='review', pending=0 WHERE id=?`, g.ID, g.URL, c.ID)
						break
					}
				}
			}
		}
	}
	for _, c := range fallback {
		gc, err := s.ghc(ctx, repo).IssueComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, s.anchoredBody(p.ID, c))
		if err != nil {
			s.DB.ExecContext(ctx, `UPDATE comments SET sync_error=?, pending=0 WHERE id=?`, err.Error(), c.ID)
			continue
		}
		s.DB.ExecContext(ctx, `UPDATE comments SET github_id=?, github_url=?, github_kind='issue', pending=0 WHERE id=?`, gc.ID, gc.URL, c.ID)
	}
	return nil
}

// githubPlaceable reports whether GitHub's PR diff contains a line. GitHub diffs the merge
// base against head with 3 lines of context, which matches our own diff.
func (s *Server) githubPlaceable(ctx context.Context, repo Repo, p PR) (func(path string, line int, side string) bool, error) {
	d, err := s.diffFor(ctx, repo, p.MergeBase, p.HeadSHA)
	if err != nil {
		return func(string, int, string) bool { return false }, err
	}
	return func(path string, line int, side string) bool {
		f := d.File(path)
		if f == nil {
			return false
		}
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				if (side == "LEFT" && l.Old == line && l.Kind != "+") || (side != "LEFT" && l.New == line && l.Kind != "-") {
					return true
				}
			}
		}
		return false
	}, nil
}

func (s *Server) pullReviews(ctx context.Context, p PR, repo Repo) (int, error) {
	if !s.hasGH(ctx, repo) || p.GitHubNumber == 0 {
		return 0, nil
	}
	rs, err := s.ghc(ctx, repo).ListReviews(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, rv := range rs {
		if rv.State == "PENDING" {
			continue
		}
		at := rv.SubmittedAt.UTC().Format("2006-01-02T15:04:05Z")
		res, err := s.DB.ExecContext(ctx, `INSERT INTO pr_reviews(pr_id, author, state, body, commit_sha, github_id, github_url, submitted_at) VALUES(?,?,?,?,?,?,?,?)
			ON CONFLICT(github_id) WHERE github_id > 0 DO UPDATE SET state=excluded.state, body=excluded.body`,
			p.ID, rv.Author, rv.State, rv.Body, rv.Commit, rv.ID, rv.URL, at)
		if err != nil {
			return n, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
		}
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return n, nil
}

// Status is the merge-readiness picture shown in the PR header.
type Status struct {
	Reviewers []ReviewerState `json:"reviewers"`
	Approvals int             `json:"approvals"`
	Changes   int             `json:"changesRequested"`
	Checks    []gh.Check      `json:"checks"`
	ChecksErr string          `json:"checksError,omitempty"`
	Summary   struct {
		Total   int `json:"total"`
		Passed  int `json:"passed"`
		Failed  int `json:"failed"`
		Pending int `json:"pending"`
	} `json:"checkSummary"`
	Merge      *gh.MergeInfo `json:"merge,omitempty"`
	AutoMerge  *gh.AutoMerge `json:"autoMerge,omitempty"`
	CanMerge   bool          `json:"canMerge"`
	Blockers   []string      `json:"blockers"`
	Unresolved int           `json:"unresolved"`
	HeadSHA    string        `json:"headSha"`
}

type ReviewerState struct {
	User      string `json:"user"`
	State     string `json:"state"`
	CommitSHA string `json:"commitSha"`
	Stale     bool   `json:"stale"` // reviewed an older head
}

type checksEntry struct {
	at     time.Time
	checks []gh.Check
	err    error
}

// checksCache keeps GitHub calls bounded: checks change often, but polling every view
// would burn rate limit. Webhooks (check_run/status) invalidate entries early.
type checksCache struct {
	mu sync.Mutex
	m  map[string]checksEntry
}

func (c *checksCache) get(key string, ttl time.Duration, fetch func() ([]gh.Check, error)) ([]gh.Check, error) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]checksEntry{}
	}
	e, ok := c.m[key]
	c.mu.Unlock()
	if ok && time.Since(e.at) < ttl {
		return e.checks, e.err
	}
	cs, err := fetch()
	c.mu.Lock()
	c.m[key] = checksEntry{time.Now(), cs, err}
	c.mu.Unlock()
	return cs, err
}

func (c *checksCache) invalidate(sha string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if strings.HasSuffix(k, "@"+sha) || sha == "" {
			delete(c.m, k)
		}
	}
}

func (s *Server) status(ctx context.Context, p PR, repo Repo) (Status, error) {
	st := Status{Reviewers: []ReviewerState{}, Checks: []gh.Check{}, Blockers: []string{}, HeadSHA: p.HeadSHA}
	rs, err := s.reviews(ctx, p.ID)
	if err != nil {
		return st, err
	}
	// Latest verdict per reviewer wins; plain comments don't override a verdict (GitHub semantics).
	latest := map[string]Review{}
	var order []string
	for _, r := range rs {
		prev, seen := latest[r.Author]
		if !seen {
			order = append(order, r.Author)
		}
		if r.State == "COMMENTED" && seen && prev.State != "COMMENTED" {
			continue
		}
		latest[r.Author] = r
	}
	for _, u := range order {
		r := latest[u]
		st.Reviewers = append(st.Reviewers, ReviewerState{User: u, State: r.State, CommitSHA: r.CommitSHA, Stale: r.CommitSHA != p.HeadSHA})
		switch r.State {
		case "APPROVED":
			st.Approvals++
		case "CHANGES_REQUESTED":
			st.Changes++
		}
	}
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM comments WHERE pr_id=? AND parent_id=0 AND resolved=0 AND pending=0 AND file_path<>''`, p.ID).Scan(&st.Unresolved)

	if s.hasGH(ctx, repo) && repo.GitHubOwner != "" && p.HeadSHA != "" {
		cs, err := s.checks.get(repo.Name+"@"+p.HeadSHA, 20*time.Second, func() ([]gh.Check, error) {
			return s.ghc(ctx, repo).Checks(ctx, repo.GitHubOwner, repo.GitHubRepo, p.HeadSHA)
		})
		if err != nil {
			st.ChecksErr = err.Error()
		} else if cs != nil {
			st.Checks = cs
		}
		if p.GitHubNumber > 0 && p.State == "open" {
			if mi, err := s.ghc(ctx, repo).MergeInfo(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber); err == nil {
				st.Merge = &mi
			}
			if am, err := s.ghc(ctx, repo).AutoMergeState(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber); err == nil {
				st.AutoMerge = &am
			}
		}
	}
	for _, c := range st.Checks {
		st.Summary.Total++
		switch {
		case c.Status != "completed":
			st.Summary.Pending++
		case c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped":
			st.Summary.Passed++
		default:
			st.Summary.Failed++
		}
	}

	switch {
	case p.State != "open":
		st.Blockers = append(st.Blockers, "PR is "+p.State)
	case p.GitHubNumber == 0:
		st.Blockers = append(st.Blockers, "not opened on GitHub yet")
	}
	if st.Changes > 0 {
		st.Blockers = append(st.Blockers, fmt.Sprintf("%d reviewer(s) requested changes", st.Changes))
	}
	if st.Summary.Failed > 0 {
		st.Blockers = append(st.Blockers, fmt.Sprintf("%d failing check(s)", st.Summary.Failed))
	}
	if m := st.Merge; m != nil {
		switch m.MergeableState {
		case "dirty":
			st.Blockers = append(st.Blockers, "merge conflicts with "+p.BaseRef)
		case "blocked":
			st.Blockers = append(st.Blockers, "blocked by branch protection (required reviews or checks)")
		case "draft":
			st.Blockers = append(st.Blockers, "draft PR")
		}
		if m.HeadSHA != "" && m.HeadSHA != p.HeadSHA {
			st.Blockers = append(st.Blockers, "GitHub has newer commits; refresh first")
		}
	}
	// GitHub is the authority (branch protection); we only refuse what would certainly fail.
	st.CanMerge = p.State == "open" && p.GitHubNumber > 0 && st.Merge != nil && st.Merge.MergeableState != "dirty" &&
		st.Merge.MergeableState != "draft" && (st.Merge.HeadSHA == "" || st.Merge.HeadSHA == p.HeadSHA)
	return st, nil
}

func (s *Server) getStatus(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	st, err := s.status(r.Context(), p, repo)
	if err != nil {
		return err
	}
	return ok(w, st)
}

func (s *Server) mergePR(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Method  string `json:"method"` // merge | squash | rebase
		Title   string `json:"title"`
		Message string `json:"message"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Method == "" {
		in.Method = "squash"
	}
	if in.Method != "merge" && in.Method != "squash" && in.Method != "rebase" {
		return errf(400, "method must be merge, squash or rebase")
	}
	if !s.hasGH(r.Context(), repo) || p.GitHubNumber == 0 {
		return errf(400, "PR isn't on GitHub")
	}
	if in.Method == "squash" && in.Title == "" {
		in.Title = fmt.Sprintf("%s (#%d)", p.Title, p.GitHubNumber)
	}
	sha, err := s.ghc(r.Context(), repo).Merge(r.Context(), repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, in.Method, in.Title, in.Message, p.HeadSHA)
	if err != nil {
		return errf(409, "%v", err)
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE prs SET state='merged', merged_sha=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, sha, p.ID); err != nil {
		return err
	}
	go func() {
		if err := s.fetch(context.Background(), repo); err != nil {
			slog.Warn("fetch after merge", "err", err)
		}
	}()
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return ok(w, map[string]string{"sha": sha})
}

func (s *Server) updateBranch(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if !s.hasGH(r.Context(), repo) || p.GitHubNumber == 0 {
		return errf(400, "PR isn't on GitHub")
	}
	if err := s.ghc(r.Context(), repo).UpdateBranch(r.Context(), repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, p.HeadSHA); err != nil {
		return errf(409, "%v", err)
	}
	return ok(w, map[string]string{"status": "updating"})
}

// setPRState closes or reopens, mirroring to GitHub.
func (s *Server) setPRState(ctx context.Context, p PR, repo Repo, state string) error {
	if s.hasGH(ctx, repo) && p.GitHubNumber > 0 && (state == "open" || state == "closed") {
		return s.ghc(ctx, repo).SetState(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, state)
	}
	return nil
}

// setAutoMerge enables (with a method) or disables GitHub auto-merge as the caller.
func (s *Server) setAutoMerge(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Enabled bool   `json:"enabled"`
		Method  string `json:"method"`
		Title   string `json:"title"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	c := s.ghc(r.Context(), repo)
	if c == nil || p.GitHubNumber == 0 {
		return errf(400, "PR isn't on GitHub")
	}
	if in.Enabled {
		if in.Method == "" {
			in.Method = "squash"
		}
		if in.Method != "merge" && in.Method != "squash" && in.Method != "rebase" {
			return errf(400, "method must be merge, squash or rebase")
		}
		if in.Method == "squash" && in.Title == "" {
			in.Title = fmt.Sprintf("%s (#%d)", p.Title, p.GitHubNumber)
		}
		if err := c.EnableAutoMerge(r.Context(), repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, in.Method, in.Title, p.HeadSHA); err != nil {
			// GitHub refuses when auto-merge isn't allowed on the repo, or the PR is already mergeable.
			return errf(422, "%v", err)
		}
	} else if err := c.DisableAutoMerge(r.Context(), repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber); err != nil {
		return errf(422, "%v", err)
	}
	am, err := c.AutoMergeState(r.Context(), repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "status", PR: p.ID})
	return ok(w, am)
}
