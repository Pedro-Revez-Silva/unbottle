package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Job payloads are snapshots of intent taken when the action was saved, so later edits
// don't change what an earlier job sends. Anchors (file, line, commit, parent) are fixed
// on the comment row and read from there.

type commentCreatePayload struct {
	Mode string `json:"mode"` // issue | line | reply | anchored
	Body string `json:"body"`
}

type commentEditPayload struct {
	Body string `json:"body"`
}

type resolvePayload struct {
	Resolved bool `json:"resolved"`
}

type reviewPayload struct {
	Event    string          `json:"event"`
	Body     string          `json:"body"`
	Commit   string          `json:"commit"`
	Comments []reviewComment `json:"comments"` // placed on GitHub's diff with the review
	// Separate: GitHub refused to place the comments on its diff, so the review is sent
	// without them and they follow as linked conversation comments. Saved before the
	// second request, so a retry continues the same way.
	Separate bool `json:"separate,omitempty"`
}

type reviewComment struct {
	ID   int64  `json:"id"`
	Key  string `json:"key"`
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

type viewedPayload struct {
	Files map[string]bool `json:"files"`
}

type publishPayload struct {
	Draft bool `json:"draft"`
}

type textPayload struct {
	Title *string `json:"title,omitempty"`
	Body  bool    `json:"body,omitempty"`
}

type statePayload struct {
	State string `json:"state"`
}

func entityID(entity string) int64 {
	i := strings.LastIndex(entity, ":")
	n, _ := strconv.ParseInt(entity[i+1:], 10, 64)
	return n
}

func (s *Server) runJob(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	switch j.Kind {
	case jobCommentCreate:
		return s.syncCommentCreate(ctx, j)
	case jobCommentEdit:
		return s.syncCommentEdit(ctx, j)
	case jobCommentDelete:
		return s.syncCommentDelete(ctx, j)
	case jobThreadResolve:
		return s.syncResolve(ctx, j)
	case jobReviewSubmit:
		return s.syncReview(ctx, j)
	case jobViewed:
		return s.syncViewed(ctx, j)
	case jobPRPublish:
		return s.syncPublish(ctx, j)
	case jobPRText:
		return s.syncText(ctx, j)
	case jobPRState:
		return s.syncState(ctx, j)
	case jobPRMeta:
		return s.syncMeta(ctx, j)
	}
	return nil, blocked("rejected", "unknown sync job kind %q", j.Kind)
}

// jobTarget loads the PR a job applies to and the client acting as the job's user. ok is
// false when there is nothing to do on GitHub (PR deleted, or never published because its
// publication was discarded).
func (s *Server) jobTarget(ctx context.Context, j *job) (PR, Repo, *gh.Client, bool, error) {
	p, repo, err := s.loadPR(ctx, j.PRID)
	if err != nil {
		if isHTTP(err, 404) {
			return p, repo, nil, false, nil
		}
		return p, repo, nil, false, err
	}
	if repo.GitHubOwner == "" || (p.GitHubNumber == 0 && j.Kind != jobPRPublish) {
		return p, repo, nil, false, nil
	}
	c, err := s.actorClient(ctx, j, repo)
	if err != nil {
		return p, repo, nil, false, err
	}
	return p, repo, c, true, nil
}

func (s *Server) syncComment(ctx context.Context, id int64) (Comment, error) {
	return scanComment(s.DB.QueryRowContext(ctx, `SELECT `+commentCols+` FROM comments WHERE id=?`, id))
}

// findMarked looks for the GitHub copy of an Unbottle comment by its hidden marker. The
// listing is complete (all pages) or an error, so "not found" is a real answer.
func findMarked(ctx context.Context, c *gh.Client, repo Repo, number int, key string) (*gh.Comment, error) {
	if key == "" {
		return nil, nil
	}
	cs, err := c.ListComments(ctx, repo.GitHubOwner, repo.GitHubRepo, number)
	if err != nil {
		return nil, err
	}
	for _, gc := range cs {
		if k, _ := gh.SplitMarker(gc.Body); k == key {
			return &gc, nil
		}
	}
	return nil, nil
}

// mapComment records the GitHub copy of comment id and which credentials own it (empty or
// "bot"). A duplicate imported by an inbound pull before the ID was known is folded into
// the original.
func mapComment(id int64, gc gh.Comment, via string) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		var dup int64
		tx.QueryRow(`SELECT id FROM comments WHERE github_id=? AND id<>? AND pr_id=(SELECT pr_id FROM comments WHERE id=?)`, gc.ID, id, id).Scan(&dup)
		if dup > 0 {
			if _, err := tx.Exec(`UPDATE comments SET parent_id=? WHERE parent_id=?`, id, dup); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM comments WHERE id=?`, dup); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE comments SET github_id=?, github_url=CASE WHEN ?<>'' THEN ? ELSE github_url END, github_kind=?, github_via=?, sync_error='' WHERE id=?`,
			gc.ID, gc.URL, gc.URL, gc.Kind, via, id)
		return err
	}
}

func (s *Server) syncCommentCreate(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl commentCreatePayload
	json.Unmarshal(j.Payload, &pl)
	id := entityID(j.Entity)
	c, err := s.syncComment(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if c.GitHubID > 0 {
		return nil, nil // adopted by an inbound pull, or created by an earlier attempt
	}
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	if s.mustReconcile(j) {
		found, err := findMarked(ctx, client, repo, p.GitHubNumber, c.syncKey)
		if err != nil {
			return nil, err
		}
		if found != nil {
			return mapComment(id, *found, via(j)), nil
		}
	}
	if c.Deleted {
		return nil, nil // deleted before it ever reached GitHub
	}
	if err := s.markSent(ctx, j); err != nil {
		return nil, err
	}
	o, n, num := repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber
	// out is what GitHub receives for text t: attributed when the bot sends it.
	out := func(t string) string { return gh.WithMarker(s.outBody(ctx, j, c.AuthorID, t), c.syncKey) }
	var gc gh.Comment
	switch pl.Mode {
	case "reply":
		var parentGH int64
		var parentKind string
		s.DB.QueryRowContext(ctx, `SELECT github_id, github_kind FROM comments WHERE id=?`, c.ParentID).Scan(&parentGH, &parentKind)
		if parentGH > 0 && parentKind == "review" {
			gc, err = client.Reply(ctx, o, n, num, parentGH, out(pl.Body))
		} else {
			gc, err = client.IssueComment(ctx, o, n, num, out(s.githubBody(ctx, p.ID, c, "issue", pl.Body)))
		}
	case "line":
		gc, err = client.ReviewComment(ctx, o, n, num, c.CommitSHA, c.FilePath, c.Line, c.Side, out(pl.Body))
		if err != nil && (gh.IsPlacementError(err) || gh.IsCommitOutsidePR(err)) {
			// Lines outside GitHub's (possibly truncated) diff become a linked conversation comment.
			gc, err = client.IssueComment(ctx, o, n, num, out(s.githubBody(ctx, p.ID, c, "issue", pl.Body)))
		}
	case "anchored":
		gc, err = client.IssueComment(ctx, o, n, num, out(s.githubBody(ctx, p.ID, c, "issue", pl.Body)))
	default:
		gc, err = client.IssueComment(ctx, o, n, num, out(pl.Body))
	}
	if err != nil {
		return nil, err
	}
	return mapComment(id, gc, via(j)), nil
}

func (s *Server) syncCommentEdit(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl commentEditPayload
	json.Unmarshal(j.Payload, &pl)
	c, err := s.syncComment(ctx, entityID(j.Entity))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if c.Deleted || (c.GitHubID == 0 && !s.delivered(ctx, c.ID)) {
		return nil, nil // a deletion follows, or it never went to GitHub (creation discarded)
	}
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	if found, err := s.locateComment(ctx, j, client, repo, p.GitHubNumber, &c); err != nil {
		return nil, err
	} else if !found {
		return nil, blocked("conflict", "GitHub's copy of this comment can't be found (deleted there?); the edit is kept in Unbottle")
	}
	err = client.EditComment(ctx, repo.GitHubOwner, repo.GitHubRepo, c.githubKind, c.GitHubID, gh.WithMarker(s.outBody(ctx, j, c.AuthorID, s.githubBody(ctx, p.ID, c, c.githubKind, pl.Body)), c.syncKey))
	if gh.IsNotFound(err) {
		return nil, blocked("conflict", "GitHub no longer has this comment (deleted there, or access was lost); the edit is kept in Unbottle")
	}
	return nil, err
}

// delivered reports whether a job that creates comment id finished or may have reached
// GitHub. Only then can a GitHub copy exist whose ID Unbottle hasn't recorded yet.
func (s *Server) delivered(ctx context.Context, id int64) bool {
	var n int
	s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_jobs j JOIN sync_job_keys k ON k.job_id=j.id
		WHERE k.key=? AND k.subject=1 AND j.kind IN (?,?) AND (j.state='done' OR j.phase='sent')`,
		fmt.Sprintf("comment:%d", id), jobCommentCreate, jobReviewSubmit).Scan(&n)
	return n > 0
}

// locateComment makes sure c's GitHub ID is known before acting on its copy. A missing ID
// isn't proof there is no copy (the ID lookup after creating it may have failed), so the
// copy is looked up by marker and the mapping recorded.
func (s *Server) locateComment(ctx context.Context, j *job, client *gh.Client, repo Repo, number int, c *Comment) (bool, error) {
	if c.GitHubID > 0 {
		return true, nil
	}
	gc, err := findMarked(ctx, client, repo, number, c.syncKey)
	if err != nil || gc == nil {
		return false, err
	}
	tx, err := s.DB.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := mapComment(c.ID, *gc, via(j))(tx); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	c.GitHubID, c.githubKind = gc.ID, gc.Kind
	return true, nil
}

// githubBody renders what GitHub shows for an Unbottle comment. A line comment GitHub
// couldn't place, or a reply to one, is a conversation comment that names its anchor and
// links back; the Unbottle body stays the plain text (inbound pulls strip the wrapper).
func (s *Server) githubBody(ctx context.Context, prID int64, c Comment, kind, body string) string {
	if kind != "issue" {
		return body
	}
	if c.ParentID > 0 {
		var path string
		var line int
		s.DB.QueryRowContext(ctx, `SELECT file_path, line FROM comments WHERE id=?`, c.ParentID).Scan(&path, &line)
		where := fmt.Sprintf("[a comment](%s)", s.commentLink(prID, c.ParentID))
		if path != "" {
			where = fmt.Sprintf("**`%s` line %d** ([view in Unbottle](%s))", path, line, s.commentLink(prID, c.ParentID))
		}
		return "Reply on " + where + "\n\n" + body
	}
	if c.FilePath != "" && c.Line > 0 {
		snap := c
		snap.Body = body
		return s.anchoredBody(prID, snap)
	}
	return body
}

// transportRe matches the anchor/reply prefix githubBody adds for conversation comments.
var transportRe = regexp.MustCompile("^(?:Reply on )?(?:\\*\\*`[^`\n]*` line \\d+\\*\\*(?: at `[0-9a-f]{4,40}`)? \\(\\[view in Unbottle\\]\\([^)\\s]*\\)\\)|\\[a comment\\]\\([^)\\s]*\\))\n\n")

// stripTransport returns the comment text of a GitHub copy Unbottle wrote.
func stripTransport(body string) string {
	return transportRe.ReplaceAllString(body, "")
}

func (s *Server) syncCommentDelete(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	c, err := s.syncComment(ctx, entityID(j.Entity))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if c.GitHubID == 0 && !s.delivered(ctx, c.ID) {
		return nil, nil
	}
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	if found, err := s.locateComment(ctx, j, client, repo, p.GitHubNumber, &c); err != nil || !found {
		return nil, err // nothing to delete if no copy carries its marker
	}
	err = client.DeleteComment(ctx, repo.GitHubOwner, repo.GitHubRepo, c.githubKind, c.GitHubID)
	if gh.IsNotFound(err) {
		return nil, nil // already gone
	}
	return nil, err
}

func (s *Server) syncResolve(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl resolvePayload
	json.Unmarshal(j.Payload, &pl)
	root := entityID(j.Entity)
	c, err := s.syncComment(ctx, root)
	if err != nil {
		return nil, nil
	}
	if c.GitHubID == 0 && !s.delivered(ctx, root) {
		return nil, nil // never went to GitHub
	}
	if c.GitHubID > 0 && c.githubKind != "review" {
		return nil, nil // conversation comments have no resolvable thread on GitHub
	}
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	if found, err := s.locateComment(ctx, j, client, repo, p.GitHubNumber, &c); err != nil {
		return nil, err
	} else if !found {
		return nil, blocked("conflict", "GitHub's copy of this thread can't be found (deleted there?); the resolution is kept in Unbottle")
	}
	if c.githubKind != "review" {
		return nil, nil
	}
	ghID := c.GitHubID
	var thread string
	s.DB.QueryRowContext(ctx, `SELECT github_thread FROM comments WHERE id=?`, root).Scan(&thread)
	if thread == "" {
		threads, err := client.Threads(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
		if err != nil {
			return nil, err
		}
		for _, t := range threads {
			if len(t.CommentIDs) > 0 && t.CommentIDs[0] == ghID {
				thread = t.ID
				s.DB.ExecContext(ctx, `UPDATE comments SET github_thread=? WHERE id=?`, thread, root)
			}
		}
		if thread == "" {
			if j.Attempts >= 6 {
				return nil, blocked("conflict", "GitHub doesn't list a review thread for this comment")
			}
			return nil, &retryError{"waiting for GitHub to list the review thread", 30 * time.Second}
		}
	}
	return nil, client.ResolveThread(ctx, thread, pl.Resolved)
}

func (s *Server) syncReview(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl reviewPayload
	json.Unmarshal(j.Payload, &pl)
	rid := entityID(j.Entity)
	var ghID int64
	var key, ghURL string
	if err := s.DB.QueryRowContext(ctx, `SELECT github_id, github_url, sync_key FROM pr_reviews WHERE id=?`, rid).Scan(&ghID, &ghURL, &key); err != nil {
		return nil, nil
	}
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	o, n, num := repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber
	reconcile := s.mustReconcile(j)
	var res *gh.Review
	if ghID > 0 {
		// Adopted by an inbound pull: the review exists; its comments still need mapping
		// (or, when placed separately, may still need posting).
		res, reconcile = &gh.Review{ID: ghID, URL: ghURL}, true
	} else if reconcile {
		rs, err := client.ListReviews(ctx, o, n, num)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if k, _ := gh.SplitMarker(r.Body); k == key && key != "" {
				res = &gh.Review{ID: r.ID, URL: r.URL}
				break
			}
		}
	}
	if res == nil {
		if err := s.markSent(ctx, j); err != nil {
			return nil, err
		}
		// The bot never casts a verdict on GitHub: it posts a COMMENT review stating the
		// reviewer's Unbottle verdict. The job keeps the real verdict.
		event, body := pl.Event, pl.Body
		if j.Transport == transportBot {
			event, body = "COMMENT", s.attribution(ctx, j.ActorID, "Reviewed", botVerdict(pl.Event, pl.Commit))+pl.Body
		}
		var drafts []gh.DraftComment
		if !pl.Separate {
			for _, c := range pl.Comments {
				drafts = append(drafts, gh.DraftComment{Path: c.Path, Line: c.Line, Side: c.Side, Body: gh.WithMarker(s.outBody(ctx, j, j.ActorID, c.Body), c.Key)})
			}
		}
		r, err := client.SubmitReview(ctx, o, n, num, pl.Commit, event, gh.WithMarker(body, key), drafts)
		if err != nil && len(drafts) > 0 && gh.IsPlacementError(err) {
			// GitHub's diff can't hold an inline anchor (it may be smaller than the one the
			// review was placed on). The verdict goes without them; they follow with links.
			pl.Separate = true
			if err := s.saveJobPayload(ctx, j, pl); err != nil {
				return nil, err
			}
			slog.Info("review comments couldn't be placed on GitHub's diff; posting them separately", "job", j.ID, "pr", j.PRID, "err", gh.Describe(err))
			r, err = client.SubmitReview(ctx, o, n, num, pl.Commit, event, gh.WithMarker(body, key), nil)
		}
		if err != nil {
			return nil, err
		}
		res = &r
	}
	if pl.Separate {
		return s.postReviewComments(ctx, j, client, p, repo, rid, pl, *res, reconcile)
	}
	return s.mapReview(ctx, j, client, repo, num, rid, pl, *res)
}

func (s *Server) saveJobPayload(ctx context.Context, j *job, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(context.WithoutCancel(ctx), `UPDATE sync_jobs SET payload=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, string(b), j.ID); err != nil {
		return err
	}
	j.Payload = b
	return nil
}

// postReviewComments posts a review's comments as linked conversation comments after
// GitHub refused their inline placement, as the reviewer and with each comment's own
// marker, so a retry adopts what an earlier attempt already posted.
func (s *Server) postReviewComments(ctx context.Context, j *job, client *gh.Client, p PR, repo Repo, rid int64, pl reviewPayload, res gh.Review, reconcile bool) (func(*sql.Tx) error, error) {
	o, n, num := repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber
	existing := map[string]gh.Comment{}
	if reconcile {
		cs, err := client.ListComments(ctx, o, n, num)
		if err != nil {
			return nil, err
		}
		for _, gc := range cs {
			if k, _ := gh.SplitMarker(gc.Body); k != "" {
				existing[k] = gc
			}
		}
	}
	type posted struct {
		id int64
		gc gh.Comment
	}
	var out []posted
	for _, rc := range pl.Comments {
		if gc, ok := existing[rc.Key]; ok && rc.Key != "" {
			out = append(out, posted{rc.ID, gh.Comment{ID: gc.ID, URL: gc.URL, Kind: gc.Kind}})
			continue
		}
		snap := Comment{ID: rc.ID, FilePath: rc.Path, Line: rc.Line, Side: rc.Side, CommitSHA: pl.Commit}
		gc, err := client.IssueComment(ctx, o, n, num, gh.WithMarker(s.outBody(ctx, j, j.ActorID, s.githubBody(ctx, p.ID, snap, "issue", rc.Body)), rc.Key))
		if err != nil {
			return nil, err
		}
		out = append(out, posted{rc.ID, gc})
	}
	return func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE pr_reviews SET github_id=?, github_url=CASE WHEN ?<>'' THEN ? ELSE github_url END, github_via=? WHERE id=?`, res.ID, res.URL, res.URL, via(j), rid); err != nil {
			return err
		}
		for _, x := range out {
			if err := mapComment(x.id, x.gc, via(j))(tx); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// mapReview records the GitHub review and the IDs of the line comments created with it,
// matched by marker. Until they are mapped the job isn't done: later edits, deletions and
// resolutions of those comments wait for it.
func (s *Server) mapReview(ctx context.Context, j *job, client *gh.Client, repo Repo, num int, rid int64, pl reviewPayload, res gh.Review) (func(*sql.Tx) error, error) {
	var created []gh.Comment
	if len(pl.Comments) > 0 {
		var err error
		created, err = client.ListReviewComments(ctx, repo.GitHubOwner, repo.GitHubRepo, num, res.ID)
		if err != nil {
			return nil, fmt.Errorf("read the new review's comments: %w", err)
		}
	}
	return func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE pr_reviews SET github_id=?, github_url=CASE WHEN ?<>'' THEN ? ELSE github_url END, github_via=? WHERE id=?`, res.ID, res.URL, res.URL, via(j), rid); err != nil {
			return err
		}
		for _, g := range created {
			k, _ := gh.SplitMarker(g.Body)
			for _, c := range pl.Comments {
				if k != "" && k == c.Key {
					if err := mapComment(c.ID, gh.Comment{ID: g.ID, URL: g.URL, Kind: "review"}, via(j))(tx); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}, nil
}

func (s *Server) syncViewed(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl viewedPayload
	json.Unmarshal(j.Payload, &pl)
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	files := make([]string, 0, len(pl.Files))
	for f := range pl.Files {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		if err := client.SetFileViewed(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, f, pl.Files[f]); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
	}
	return nil, nil
}

var metaMarkerRe = regexp.MustCompile(`<!-- unbottle:meta (\{[^}]*\}) -->`)

// prMarker reads the Unbottle PR marker from a GitHub PR body.
func prMarker(body string) (id int64, key string) {
	m := metaMarkerRe.FindStringSubmatch(body)
	if m == nil {
		return 0, ""
	}
	var v struct {
		ID  int64  `json:"id"`
		Key string `json:"key"`
	}
	json.Unmarshal([]byte(m[1]), &v)
	return v.ID, v.Key
}

func (s *Server) syncPublish(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl publishPayload
	json.Unmarshal(j.Payload, &pl)
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	if p.GitHubNumber > 0 {
		return nil, nil // adopted by an inbound pull, which also did the catch-up
	}
	var key string
	s.DB.QueryRowContext(ctx, `SELECT sync_key FROM prs WHERE id=?`, p.ID).Scan(&key)
	find := func() (*gh.PR, *gh.PR, error) {
		prs, err := client.ListOpenPRs(ctx, repo.GitHubOwner, repo.GitHubRepo)
		if err != nil {
			return nil, nil, err
		}
		var sameHead *gh.PR
		for i, gp := range prs {
			if _, k := prMarker(gp.Body); k != "" && k == key {
				return &prs[i], nil, nil
			}
			if gp.HeadRef == p.HeadRef {
				sameHead = &prs[i]
			}
		}
		return nil, sameHead, nil
	}
	if s.mustReconcile(j) {
		mine, _, err := find()
		if err != nil {
			return nil, err
		}
		if mine != nil {
			return s.applyPublished(ctx, j, p, repo, *mine), nil
		}
	}
	if err := s.markSent(ctx, j); err != nil {
		return nil, err
	}
	body := gh.MergeBody("", s.jobBlock(ctx, j, p))
	gp, err := client.CreatePR(ctx, repo.GitHubOwner, repo.GitHubRepo, p.Title, body, p.BaseRef, p.HeadRef, pl.Draft)
	if err != nil {
		if f := gh.Classify(err); f.Status == 422 {
			mine, other, ferr := find()
			if ferr == nil && mine != nil {
				return s.applyPublished(ctx, j, p, repo, *mine), nil
			}
			if ferr == nil && other != nil {
				return nil, blocked("conflict", "GitHub already has PR #%d for branch %s; import it instead of publishing this one", other.Number, p.HeadRef)
			}
		}
		return nil, err
	}
	return s.applyPublished(ctx, j, p, repo, gp), nil
}

// applyPublished records the GitHub PR and catches up on what Unbottle already holds for it.
func (s *Server) applyPublished(ctx context.Context, j *job, p PR, repo Repo, gp gh.PR) func(*sql.Tx) error {
	ctx = context.WithoutCancel(ctx)
	return func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE prs SET github_via=? WHERE id=? AND github_number=0`, via(j), p.ID); err != nil {
			return err
		}
		_, err := s.published(ctx, tx, p.ID, repo, gp, j.Actor, j.ActorID)
		return err
	}
}

// jobBlock is the Unbottle-managed part of the GitHub PR body; through the bot it names
// the PR's local author.
func (s *Server) jobBlock(ctx context.Context, j *job, p PR) string {
	block := s.githubBlock(ctx, p)
	if j.Transport != transportBot {
		return block
	}
	var author int64
	s.DB.QueryRowContext(ctx, `SELECT author_id FROM prs WHERE id=?`, p.ID).Scan(&author)
	return s.attribution(ctx, author, "Opened", "") + block
}

// published records that a local PR is on GitHub as gp and, the first time only, catches
// up in the same transaction: review work held for publication is released in its original
// order, and reviewers, assignees and labels chosen in Unbottle are queued (as actor), plus
// comments from before held jobs existed. Publication and inbound adoption both go through
// here, so whichever sees the GitHub PR first does the catch-up exactly once.
func (s *Server) published(ctx context.Context, tx *sql.Tx, prID int64, repo Repo, gp gh.PR, actor string, actorID int64) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE prs SET github_number=?, github_url=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND github_number=0`, gp.Number, gp.URL, prID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	// A publication still waiting (its outcome was unknown) has nothing left to do.
	if _, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET state='done', phase='', last_error='', block_reason='', done_at=strftime('%Y-%m-%dT%H:%M:%SZ','now'), updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		WHERE pr_id=? AND kind=? AND state IN ('queued','blocked')`, prID, jobPRPublish); err != nil {
		return false, err
	}
	// Changes to the PR itself held until now go through whoever owns the new copy
	// (github_via is set by the publication or adoption before this runs): a bot-opened
	// PR is edited by the bot, a PR opened by a person through their own account.
	var owner string
	tx.QueryRowContext(ctx, `SELECT github_via FROM prs WHERE id=?`, prID).Scan(&owner)
	if owner != transportBot {
		owner = transportUser
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET transport=? WHERE pr_id=? AND state='held' AND kind IN (?,?,?)`, owner, prID, jobPRText, jobPRState, jobPRMeta); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET state='queued', run_after=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE pr_id=? AND state='held'`, nowMS(), prID); err != nil {
		return false, err
	}
	var rawMeta, author string
	var authorID int64
	if err := tx.QueryRowContext(ctx, `SELECT meta, author, author_id FROM prs WHERE id=?`, prID).Scan(&rawMeta, &author, &authorID); err != nil {
		return false, err
	}
	if actor == "" {
		actor, actorID = author, authorID
	}
	{
		m := parseMeta(rawMeta)
		var in metaIn
		for _, u := range m.Reviewers {
			in.AddReviewers = append(in.AddReviewers, u)
		}
		for _, t := range m.TeamReviewers {
			in.AddReviewers = append(in.AddReviewers, repo.GitHubOwner+"/"+t)
		}
		in.AddAssignees = m.Assignees
		if len(m.Labels) > 0 {
			for _, l := range m.Labels {
				in.Labels = append(in.Labels, l.Name)
			}
		}
		if len(in.AddReviewers)+len(in.AddAssignees)+len(in.Labels) > 0 {
			if _, err := enqueue(ctx, tx, newJob{Kind: jobPRMeta, PRID: prID, Entity: fmt.Sprintf("pr:%d", prID), Actor: actor, ActorID: actorID, Payload: in,
				Keys: []jobKey{subj(fmt.Sprintf("pr:%d:meta", prID))}}); err != nil {
				return false, err
			}
		}
	}
	{
		rows, err := tx.QueryContext(ctx, `SELECT id, parent_id, author, body, file_path, line, author_id FROM comments c WHERE pr_id=? AND pending=0 AND deleted=0 AND github_id=0
			AND NOT `+fmt.Sprintf(dirtySQL, `'comment:'||c.id`)+` ORDER BY id`, prID)
		if err != nil {
			return false, err
		}
		type pc struct {
			id, parent   int64
			authorID     int64
			author, body string
			path         string
			line         int
		}
		var cs []pc
		for rows.Next() {
			var c pc
			rows.Scan(&c.id, &c.parent, &c.author, &c.body, &c.path, &c.line, &c.authorID)
			cs = append(cs, c)
		}
		rows.Close()
		for _, c := range cs {
			keys := []jobKey{subj(fmt.Sprintf("comment:%d", c.id))}
			mode := "issue"
			switch {
			case c.parent > 0:
				mode = "reply"
				keys = append(keys, dep(fmt.Sprintf("comment:%d", c.parent)))
			case c.path != "" && c.line > 0:
				mode = "line"
			}
			if _, err := enqueue(ctx, tx, newJob{Kind: jobCommentCreate, PRID: prID, Entity: fmt.Sprintf("comment:%d", c.id), Actor: c.author, ActorID: c.authorID,
				Payload: commentCreatePayload{Mode: mode, Body: c.body}, Keys: keys}); err != nil {
				return false, err
			}
		}
	}
	s.kickSync()
	return true, nil
}

func (s *Server) syncText(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl textPayload
	json.Unmarshal(j.Payload, &pl)
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	var body *string
	if pl.Body {
		cur, err := client.GetPR(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
		if err != nil {
			return nil, err
		}
		b := gh.MergeBody(cur.Body, s.jobBlock(ctx, j, p))
		if b != cur.Body {
			body = &b
		}
	}
	if pl.Title == nil && body == nil {
		return nil, nil
	}
	return nil, client.EditPR(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, pl.Title, body)
}

func (s *Server) syncState(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var pl statePayload
	json.Unmarshal(j.Payload, &pl)
	p, repo, client, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	return nil, client.SetState(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, pl.State)
}

func (s *Server) syncMeta(ctx context.Context, j *job) (func(*sql.Tx) error, error) {
	var in metaIn
	json.Unmarshal(j.Payload, &in)
	p, repo, c, ok, err := s.jobTarget(ctx, j)
	if !ok || err != nil {
		return nil, err
	}
	o, n, num := repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber
	if users, teams := splitTeams(in.AddReviewers); len(users)+len(teams) > 0 {
		if err := c.RequestReviewers(ctx, o, n, num, users, teams); err != nil {
			return nil, fmt.Errorf("request reviewers: %w", err)
		}
	}
	if users, teams := splitTeams(in.RemoveReviewers); len(users)+len(teams) > 0 {
		if err := c.RemoveReviewers(ctx, o, n, num, users, teams); err != nil {
			return nil, fmt.Errorf("remove reviewers: %w", err)
		}
	}
	if len(in.AddAssignees) > 0 {
		if err := c.AddAssignees(ctx, o, n, num, in.AddAssignees); err != nil {
			return nil, fmt.Errorf("assign: %w", err)
		}
	}
	if len(in.RemoveAssignees) > 0 {
		if err := c.RemoveAssignees(ctx, o, n, num, in.RemoveAssignees); err != nil {
			return nil, fmt.Errorf("unassign: %w", err)
		}
	}
	if in.Labels != nil {
		if err := c.SetLabels(ctx, o, n, num, in.Labels); err != nil {
			return nil, fmt.Errorf("labels: %w", err)
		}
	}
	if in.Draft != nil {
		if err := c.SetDraft(ctx, o, n, num, *in.Draft); err != nil {
			return nil, fmt.Errorf("draft: %w", err)
		}
	}
	if in.BaseRef != "" {
		if err := c.SetBase(ctx, o, n, num, in.BaseRef); err != nil {
			return nil, fmt.Errorf("change base: %w", err)
		}
	}
	// Store GitHub's view (it may drop requests, e.g. for the author) unless newer local
	// changes are still waiting to sync.
	m, err := c.Meta(ctx, o, n, num)
	if err != nil {
		return nil, nil
	}
	return func(tx *sql.Tx) error {
		b, _ := json.Marshal(m)
		_, err := tx.Exec(`UPDATE prs SET meta=?, draft=? WHERE id=? AND NOT EXISTS (
			SELECT 1 FROM sync_jobs WHERE pr_id=prs.id AND kind=? AND id<>? AND state IN `+openStates+`)`, string(b), m.Draft, p.ID, jobPRMeta, j.ID)
		return err
	}, nil
}
