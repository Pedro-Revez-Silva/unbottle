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
	AuthorID    int64  `json:"authorId,omitempty"` // stable local account; 0 for unowned imports
	State       string `json:"state"`              // APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED
	Body        string `json:"body,omitempty"`
	CommitSHA   string `json:"commitSha"`
	GitHubURL   string `json:"githubUrl,omitempty"`
	SubmittedAt string `json:"submittedAt"`
	// Sync is how far the review has got to GitHub; nil for reviews that only exist locally
	// because the PR isn't mirrored.
	Sync           *SyncState `json:"sync,omitempty"`
	githubID       int64
	githubAuthorID int64
}

func (s *Server) reviews(ctx context.Context, prID int64) ([]Review, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, author, state, body, commit_sha, github_url, submitted_at, github_id, author_id, author_github_id FROM pr_reviews WHERE pr_id=? ORDER BY submitted_at, id`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Review{}
	for rows.Next() {
		var r Review
		if err := rows.Scan(&r.ID, &r.Author, &r.State, &r.Body, &r.CommitSHA, &r.GitHubURL, &r.SubmittedAt, &r.githubID, &r.AuthorID, &r.githubAuthorID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) attachReviewSync(ctx context.Context, prID int64, rs []Review) error {
	if len(rs) == 0 {
		return nil
	}
	_, repo, err := s.loadPR(ctx, prID)
	if err != nil {
		return err
	}
	states, err := s.entityStates(ctx, prID)
	if err != nil {
		return err
	}
	for i := range rs {
		switch st := states[fmt.Sprintf("review:%d", rs[i].ID)]; {
		case st != nil:
			rs[i].Sync = st
		case rs[i].githubID > 0:
			rs[i].Sync = &SyncState{State: "synced"}
		case repo.GitHubOwner != "" && s.githubConfigured():
			rs[i].Sync = &SyncState{State: "local"}
		}
	}
	return nil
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
	if err := s.attachReviewSync(r.Context(), p.ID, rs); err != nil {
		return err
	}
	return ok(w, rs)
}

// submitReview records the reviewer's verdict and publishes their pending comments with it.
// Both are saved in Unbottle at once; GitHub receives them as one review through the sync
// queue. Comments GitHub can't place on its diff are posted separately with a link.
func (s *Server) submitReview(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Event   string `json:"event"` // APPROVE | REQUEST_CHANGES | COMMENT
		Body    string `json:"body"`
		HeadSHA string `json:"headSha"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	rv, err := s.submitReviewFor(r.Context(), p, repo, in.Event, in.Body, in.HeadSHA)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, rv)
}

func (s *Server) submitReviewFor(ctx context.Context, p PR, repo Repo, event, body, seen string) (Review, error) {
	state := map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[event]
	if state == "" {
		return Review{}, errf(400, "event must be APPROVE, REQUEST_CHANGES or COMMENT")
	}
	if event == "REQUEST_CHANGES" && strings.TrimSpace(body) == "" {
		return Review{}, errf(400, "explain what needs to change")
	}
	user := userOf(ctx)
	uid := userIDOf(ctx)
	if uid == 0 {
		return Review{}, errf(401, "not signed in")
	}
	var authorID int64
	s.DB.QueryRowContext(ctx, `SELECT author_id FROM prs WHERE id=?`, p.ID).Scan(&authorID)
	if event != "COMMENT" && (authorID == uid || authorID == 0 && user != "" && strings.EqualFold(user, p.Author)) {
		return Review{}, errf(400, "you can't approve or request changes on your own PR")
	}
	// Placement on GitHub's diff is decided now, from the reviewed commit, so the job
	// carries a complete snapshot of what was submitted.
	inDiff, _ := s.githubPlaceable(ctx, repo, p)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Review{}, err
	}
	defer tx.Rollback()
	if p.HeadSHA, err = s.reviewedHead(ctx, tx, p, seen); err != nil {
		return Review{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+commentCols+` FROM comments WHERE pr_id=? AND author_id=? AND pending=1 ORDER BY id`, p.ID, uid)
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
	res, err := tx.ExecContext(ctx, `INSERT INTO pr_reviews(pr_id, author, author_id, state, body, commit_sha, sync_key) VALUES(?,?,?,?,?,?,?)`,
		p.ID, user, uid, state, body, p.HeadSHA, newSyncKey())
	if err != nil {
		return Review{}, err
	}
	rid, _ := res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `UPDATE comments SET pending=0, review_id=?, commit_sha=CASE WHEN commit_sha='' THEN ? ELSE commit_sha END WHERE pr_id=? AND author_id=? AND pending=1 AND github_id=0`, rid, p.HeadSHA, p.ID, uid); err != nil {
		return Review{}, err
	}
	// A verdict also records the head as reviewed, powering "changes since your review".
	if err := markReviewedBy(ctx, tx, p.ID, uid, p.HeadSHA); err != nil {
		return Review{}, err
	}
	// On a linked PR that isn't on GitHub yet the review is held and sent, as submitted,
	// when the PR is published.
	queued := s.linked(repo)
	if queued {
		rkey := fmt.Sprintf("review:%d", rid)
		pl := reviewPayload{Event: event, Body: body, Commit: p.HeadSHA, Comments: []reviewComment{}}
		// A reviewer's verdicts reach GitHub in the order given: the latest one counts there.
		keys := []jobKey{subj(rkey), dep(fmt.Sprintf("reviewer:%d:u%d", p.ID, uid))}
		var fallback, earlier []Comment
		for _, c := range pending {
			if c.CommitSHA != "" && c.CommitSHA != p.HeadSHA {
				earlier = append(earlier, c)
			} else if inDiff(c.FilePath, c.Line, c.Side) {
				pl.Comments = append(pl.Comments, reviewComment{ID: c.ID, Key: c.syncKey, Path: c.FilePath, Line: c.Line, Side: c.Side, Body: c.Body})
				keys = append(keys, subj(fmt.Sprintf("comment:%d", c.ID)))
			} else {
				fallback = append(fallback, c)
			}
		}
		if _, err := enqueue(ctx, tx, newJob{Kind: jobReviewSubmit, PRID: p.ID, Entity: rkey, Actor: user, Payload: pl, Keys: keys}); err != nil {
			return Review{}, err
		}
		for _, c := range fallback {
			ck := fmt.Sprintf("comment:%d", c.ID)
			if _, err := enqueue(ctx, tx, newJob{Kind: jobCommentCreate, PRID: p.ID, Entity: ck, Actor: user,
				Payload: commentCreatePayload{Mode: "anchored", Body: c.Body}, Keys: []jobKey{subj(ck), dep(rkey)}}); err != nil {
				return Review{}, err
			}
		}
		for _, c := range earlier {
			if err := queueLineComment(ctx, tx, p.ID, user, c); err != nil {
				return Review{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return Review{}, err
	}
	if queued {
		s.afterEnqueue(p.ID)
	}
	s.Events.Publish(Event{Type: "comments", PR: p.ID})
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	rs, err := s.reviews(ctx, p.ID)
	if err != nil {
		return Review{}, err
	}
	if err := s.attachReviewSync(ctx, p.ID, rs); err != nil {
		return Review{}, err
	}
	for _, rv := range rs {
		if rv.ID == rid {
			return rv, nil
		}
	}
	return Review{}, errf(500, "review not saved")
}

func queueLineComment(ctx context.Context, tx execer, prID int64, user string, c Comment) error {
	if c.syncKey == "" {
		if _, err := tx.ExecContext(ctx, `UPDATE comments SET sync_key=? WHERE id=? AND sync_key=''`, newSyncKey(), c.ID); err != nil {
			return err
		}
	}
	ck := fmt.Sprintf("comment:%d", c.ID)
	_, err := enqueue(ctx, tx, newJob{Kind: jobCommentCreate, PRID: prID, Entity: ck, Actor: user,
		Payload: commentCreatePayload{Mode: "line", Body: c.Body}, Keys: []jobKey{subj(ck)}})
	return err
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
	// MergeErr explains why GitHub's merge state is unknown (e.g. GitHub unreachable).
	MergeErr string `json:"mergeError,omitempty"`
	// Review changes saved in Unbottle but not yet on GitHub. GitHub's merge rules (and
	// branch protection) only see them once synced; they don't block merging here.
	SyncPending int `json:"syncPending"`
	SyncBlocked int `json:"syncBlocked"`
	// Native is the merge readiness of a PR in a repository hosted by Unbottle.
	Native *nativeStatus `json:"native,omitempty"`
}

type ReviewerState struct {
	User      string `json:"user"`
	AuthorID  int64  `json:"authorId,omitempty"`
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
	now := time.Now()
	c.mu.Lock()
	if len(c.m) >= 512 {
		for k, v := range c.m {
			if now.Sub(v.at) > 5*time.Minute {
				delete(c.m, k)
			}
		}
	}
	c.m[key] = checksEntry{now, cs, err}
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
		key := fmt.Sprintf("review:%d", r.ID)
		if r.AuthorID > 0 {
			key = fmt.Sprintf("user:%d", r.AuthorID)
		} else if r.githubAuthorID > 0 {
			key = fmt.Sprintf("github:%d", r.githubAuthorID)
		}
		prev, seen := latest[key]
		if !seen {
			order = append(order, key)
		}
		if r.State == "COMMENTED" && seen && prev.State != "COMMENTED" {
			continue
		}
		latest[key] = r
	}
	for _, u := range order {
		r := latest[u]
		st.Reviewers = append(st.Reviewers, ReviewerState{User: r.Author, AuthorID: r.AuthorID, State: r.State, CommitSHA: r.CommitSHA, Stale: r.CommitSHA != p.HeadSHA})
		switch r.State {
		case "APPROVED":
			st.Approvals++
		case "CHANGES_REQUESTED":
			st.Changes++
		}
	}
	s.DB.QueryRowContext(ctx, unresolvedThreadsSQL, p.ID).Scan(&st.Unresolved)
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE state IN ('queued','running')), COUNT(*) FILTER (WHERE state='blocked') FROM sync_jobs WHERE pr_id=?`, p.ID).
		Scan(&st.SyncPending, &st.SyncBlocked)

	// Checks and merge state are live GitHub facts. They are fetched with a short bound and
	// skipped while GitHub is known to be down, so the status (and the page) never hangs.
	if s.hasGH(ctx, repo) && repo.GitHubOwner != "" && p.HeadSHA != "" {
		if s.ghDown() {
			st.ChecksErr = "GitHub is unreachable; checks unknown"
			if p.GitHubNumber > 0 && p.State == "open" {
				st.MergeErr = "GitHub is unreachable; merge state unknown"
			}
		} else {
			gctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			cs, err := s.checks.get(repoCacheKey(repo)+"@"+p.HeadSHA, 20*time.Second, func() ([]gh.Check, error) {
				return s.ghc(gctx, repo).Checks(gctx, repo.GitHubOwner, repo.GitHubRepo, p.HeadSHA)
			})
			if err != nil {
				st.ChecksErr = err.Error()
				if gh.Classify(err).Retry && ctx.Err() == nil {
					s.ghFailed(err)
				}
			} else if cs != nil {
				st.Checks = append([]gh.Check(nil), cs...)
			}
			if p.GitHubNumber > 0 && p.State == "open" {
				if mi, err := s.ghc(gctx, repo).MergeInfo(gctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber); err == nil {
					st.Merge = &mi
				} else {
					st.MergeErr = err.Error()
				}
				if am, err := s.ghc(gctx, repo).AutoMergeState(gctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber); err == nil {
					st.AutoMerge = &am
				}
			}
			cancel()
		}
	}
	for i := range st.Checks {
		st.Checks[i].Source = "github"
	}
	hosted, err := s.prHostedChecks(ctx, p, repo)
	if err != nil {
		return st, err
	}
	st.Checks = append(st.Checks, hosted...)
	githubFailed := 0
	for _, c := range st.Checks {
		if c.RevisionsAgo > 0 {
			continue
		}
		if c.Source == "github" && c.Status == "completed" && c.Conclusion != "success" && c.Conclusion != "neutral" && c.Conclusion != "skipped" {
			githubFailed++
		}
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
	case p.GitHubNumber == 0 && !repo.Native:
		st.Blockers = append(st.Blockers, "not opened on GitHub yet")
	case st.Merge == nil && st.MergeErr != "":
		st.Blockers = append(st.Blockers, "merge state unavailable: "+st.MergeErr)
	}
	if st.Changes > 0 {
		st.Blockers = append(st.Blockers, fmt.Sprintf("%d reviewer(s) requested changes", st.Changes))
	}
	if githubFailed > 0 {
		st.Blockers = append(st.Blockers, fmt.Sprintf("%d failing check(s)", githubFailed))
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
	if repo.Native {
		// Unbottle executes the merge: its own readiness and the viewer's write access decide.
		ns, err := s.nativeStatusFor(ctx, p, repo)
		if err != nil {
			return st, err
		}
		if err := s.changeReviewStatus(ctx, p, repo, &ns); err != nil {
			return st, err
		}
		level, _ := s.permission(ctx, repo)
		for _, b := range ns.Blockers {
			if !strings.Contains(strings.Join(st.Blockers, "\n"), b) {
				st.Blockers = append(st.Blockers, b)
			}
		}
		st.Native = &ns
		st.CanMerge = ns.CanMerge && level >= permWrite
		return st, nil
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
		return landBusy(err)
	}
	var in mergeIn // method: merge | squash | rebase (GitHub); merge | squash | fast-forward (native)
	if err := decode(r, &in); err != nil {
		return err
	}
	if review, backed, err := reviewOfPR(r.Context(), s.DB, p.ID); err != nil {
		return landBusy(err)
	} else if backed {
		return withReason(s.landReviewedPR(w, r, p, repo, review, in))
	}
	if repo.Native {
		return withReason(s.mergeNative(w, r, p, repo, in))
	}
	if in.ExpectedHeadSHA != "" && in.ExpectedHeadSHA != p.HeadSHA {
		return errReason(409, "head_changed", map[string]any{"expected": in.ExpectedHeadSHA, "actual": p.HeadSHA}, "the PR head moved to %.12s; review it before merging", p.HeadSHA)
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
		fctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.fetch(fctx, repo); err != nil {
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
	if err := s.refuseForChangeReview(r.Context(), p, "sync the change onto its target, then update the review"); err != nil {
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

// setAutoMerge enables (with a method) or disables GitHub auto-merge as the caller.
func (s *Server) setAutoMerge(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if err := s.refuseForChangeReview(r.Context(), p, "auto-merge doesn't apply; land it when it is ready"); err != nil {
		return err
	}
	var in struct {
		Enabled         bool   `json:"enabled"`
		Method          string `json:"method"`
		Title           string `json:"title"`
		ExpectedHeadSHA string `json:"expectedHeadSha"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	c := s.ghc(r.Context(), repo)
	if c == nil || p.GitHubNumber == 0 {
		return errf(400, "PR isn't on GitHub")
	}
	if in.Enabled && in.ExpectedHeadSHA != "" && in.ExpectedHeadSHA != p.HeadSHA {
		return errReason(409, "head_changed", map[string]any{"expected": in.ExpectedHeadSHA, "actual": p.HeadSHA}, "the PR head moved to %.12s; review it before enabling auto-merge", p.HeadSHA)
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
