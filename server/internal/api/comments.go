package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

type Comment struct {
	ID        int64  `json:"id"`
	ParentID  int64  `json:"parentId,omitempty"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	FilePath  string `json:"filePath,omitempty"`
	Line      int    `json:"line,omitempty"`
	Side      string `json:"side,omitempty"`
	HunkID    string `json:"hunkId,omitempty"`
	CommitSHA string `json:"commitSha,omitempty"`
	Resolved  bool   `json:"resolved"`
	Pending   bool   `json:"pending,omitempty"`
	GitHubID  int64  `json:"githubId,omitempty"`
	GitHubURL string `json:"githubUrl,omitempty"`
	SyncError string `json:"syncError,omitempty"`
	CreatedAt string `json:"createdAt"`
	EditedAt  string `json:"editedAt,omitempty"`
	Deleted   bool   `json:"deleted,omitempty"`
	// AppliedSHA is the commit that applied this comment's suggestion, if any.
	AppliedSHA  string       `json:"appliedSha,omitempty"`
	Suggestions []Suggestion `json:"suggestions,omitempty"`
	githubKind  string
}

const commentCols = `id, parent_id, author, body, file_path, line, side, hunk_id, commit_sha, resolved, pending, github_id, github_url, sync_error, created_at, edited_at, deleted, applied_sha, github_kind`

func scanComment(sc interface{ Scan(...any) error }) (Comment, error) {
	var c Comment
	err := sc.Scan(&c.ID, &c.ParentID, &c.Author, &c.Body, &c.FilePath, &c.Line, &c.Side, &c.HunkID, &c.CommitSHA, &c.Resolved, &c.Pending, &c.GitHubID, &c.GitHubURL, &c.SyncError, &c.CreatedAt,
		&c.EditedAt, &c.Deleted, &c.AppliedSHA, &c.githubKind)
	if c.Deleted {
		c.Body = ""
	}
	if err == nil && !c.Deleted && c.FilePath != "" && c.Line > 0 {
		c.Suggestions = parseSuggestions(c.Body)
	}
	return c, err
}

// comments returns published comments plus the viewer's own pending (draft review) ones.
// Replies inherit their root's anchor and resolution so clients can thread them simply.
func (s *Server) comments(ctx context.Context, prID int64, viewer string) ([]Comment, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+commentCols+` FROM comments WHERE pr_id=? AND (pending=0 OR author=?) ORDER BY created_at, id`, prID, viewer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Comment{}
	byID := map[int64]int{}
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		byID[c.ID] = len(out)
		out = append(out, c)
	}
	for i := range out {
		if out[i].ParentID == 0 {
			continue
		}
		if ri, ok := byID[out[i].ParentID]; ok {
			root := out[ri]
			out[i].FilePath, out[i].Line, out[i].Side, out[i].HunkID, out[i].Resolved = root.FilePath, root.Line, root.Side, root.HunkID, root.Resolved
		}
	}
	return out, rows.Err()
}

func (s *Server) comment(ctx context.Context, id int64) (Comment, error) {
	return scanComment(s.DB.QueryRowContext(ctx, `SELECT `+commentCols+` FROM comments WHERE id=?`, id))
}

func (s *Server) listComments(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	c, err := s.comments(r.Context(), p.ID, s.user(r))
	if err != nil {
		return err
	}
	return ok(w, c)
}

type commentIn struct {
	Body     string `json:"body"`
	ParentID int64  `json:"parentId"`
	FilePath string `json:"filePath"`
	Line     int    `json:"line"`
	Side     string `json:"side"`
	HunkID   string `json:"hunkId"`
	Pending  bool   `json:"pending"`
}

// createComment adds a comment, a reply (parentId), or a pending review comment (pending=true).
// Pending comments stay private until the author submits a review, which posts them together.
func (s *Server) createComment(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in commentIn
	if err := decode(r, &in); err != nil {
		return err
	}
	c, err := s.addComment(r.Context(), p, repo, in)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, c)
}

func (s *Server) addComment(ctx context.Context, p PR, repo Repo, in commentIn) (Comment, error) {
	if strings.TrimSpace(in.Body) == "" {
		return Comment{}, errf(400, "body is required")
	}
	if in.Side != "LEFT" {
		in.Side = "RIGHT"
	}
	if in.ParentID > 0 {
		parent, err := s.comment(ctx, in.ParentID)
		if err != nil {
			return Comment{}, errf(404, "parent comment not found")
		}
		var parentPR int64
		s.DB.QueryRowContext(ctx, `SELECT pr_id FROM comments WHERE id=?`, in.ParentID).Scan(&parentPR)
		if parentPR != p.ID {
			return Comment{}, errf(404, "parent comment not found")
		}
		for parent.ParentID > 0 {
			if parent, err = s.comment(ctx, parent.ParentID); err != nil {
				return Comment{}, err
			}
		}
		// Replies are published immediately, like on GitHub, and always target the thread root.
		in.ParentID, in.Pending = parent.ID, false
		in.FilePath, in.Line, in.Side, in.HunkID = parent.FilePath, parent.Line, parent.Side, parent.HunkID
	}
	if in.Pending && (in.FilePath == "" || in.Line == 0) {
		return Comment{}, errf(400, "only line comments can be pending")
	}
	user := userOf(ctx)
	res, err := s.DB.ExecContext(ctx, `INSERT INTO comments(pr_id, parent_id, author, body, file_path, line, side, hunk_id, commit_sha, pending) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		p.ID, in.ParentID, user, in.Body, in.FilePath, in.Line, in.Side, in.HunkID, p.HeadSHA, in.Pending)
	if err != nil {
		return Comment{}, err
	}
	id, _ := res.LastInsertId()
	if !in.Pending && s.hasGH(ctx, repo) && p.GitHubNumber > 0 {
		s.pushComment(ctx, p, repo, id)
	}
	if in.Pending {
		s.Events.PublishTo(user, Event{Type: "comments", PR: p.ID})
	} else {
		s.Events.Publish(Event{Type: "comments", PR: p.ID})
	}
	return s.comment(ctx, id)
}

func (s *Server) commentLink(prID, id int64) string {
	return fmt.Sprintf("%s/prs/%d#comment-%d", strings.TrimRight(s.PublicURL, "/"), prID, id)
}

// pushComment mirrors an Unbottle comment to GitHub. Line comments go on the diff when GitHub
// accepts the position; otherwise (e.g. lines outside GitHub's truncated diff) they become
// a conversation comment that links to the exact spot in Unbottle.
func (s *Server) pushComment(ctx context.Context, p PR, repo Repo, id int64) {
	c, err := s.comment(ctx, id)
	if err != nil {
		return
	}
	var gc gh.Comment
	switch {
	case c.ParentID > 0:
		var parentGH int64
		var parentKind string
		s.DB.QueryRowContext(ctx, `SELECT github_id, github_kind FROM comments WHERE id=?`, c.ParentID).Scan(&parentGH, &parentKind)
		if parentGH > 0 && parentKind == "review" {
			gc, err = s.ghc(ctx, repo).Reply(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, parentGH, c.Body)
		} else {
			body := fmt.Sprintf("Reply on **`%s` line %d** ([view in Unbottle](%s))\n\n%s", c.FilePath, c.Line, s.commentLink(p.ID, c.ParentID), c.Body)
			gc, err = s.ghc(ctx, repo).IssueComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, body)
		}
	case c.FilePath != "" && c.Line > 0:
		gc, err = s.ghc(ctx, repo).ReviewComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, c.CommitSHA, c.FilePath, c.Line, c.Side, c.Body)
		if err != nil {
			slog.Info("line comment rejected by GitHub; falling back to conversation comment", "comment", id, "err", err)
			gc, err = s.ghc(ctx, repo).IssueComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, s.anchoredBody(p.ID, c))
		}
	default:
		gc, err = s.ghc(ctx, repo).IssueComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, c.Body)
	}
	if err != nil {
		s.DB.ExecContext(ctx, `UPDATE comments SET sync_error=? WHERE id=?`, err.Error(), id)
		return
	}
	s.DB.ExecContext(ctx, `UPDATE comments SET github_id=?, github_url=?, github_kind=?, sync_error='' WHERE id=?`, gc.ID, gc.URL, gc.Kind, id)
}

func (s *Server) anchoredBody(prID int64, c Comment) string {
	return fmt.Sprintf("**`%s` line %d** ([view in Unbottle](%s))\n\n%s", c.FilePath, c.Line, s.commentLink(prID, c.ID), c.Body)
}

// updateComment edits, resolves or unresolves. Resolution applies to the whole thread and
// is mirrored to GitHub's review thread when there is one.
func (s *Server) updateComment(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "cid")
	if err != nil {
		return err
	}
	var in struct {
		Resolved *bool   `json:"resolved"`
		Body     *string `json:"body"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	c, err := s.comment(r.Context(), id)
	if err != nil {
		return err
	}
	var prID int64
	s.DB.QueryRowContext(r.Context(), `SELECT pr_id FROM comments WHERE id=?`, id).Scan(&prID)
	// Editing and resolving are review actions: read access is enough, as on GitHub.
	if err := s.authorizeReview(r, prID); err != nil {
		return err
	}
	if in.Body != nil {
		if !strings.EqualFold(c.Author, s.user(r)) {
			return errf(403, "only the author can edit a comment")
		}
		if c.Deleted {
			return errf(409, "comment was deleted")
		}
		if strings.TrimSpace(*in.Body) == "" {
			return errf(400, "body is required")
		}
		if c.GitHubID > 0 {
			_, repo, err := s.loadPR(r.Context(), prID)
			if err != nil {
				return err
			}
			gc := s.ghc(r.Context(), repo)
			if gc == nil {
				return errf(409, "GitHub isn't reachable; can't edit a synced comment")
			}
			if err := gc.EditComment(r.Context(), repo.GitHubOwner, repo.GitHubRepo, c.githubKind, c.GitHubID, *in.Body); err != nil {
				return errf(502, "GitHub: %v", err)
			}
		}
		edited := ""
		if !c.Pending {
			edited = time.Now().UTC().Format(time.RFC3339)
		}
		if _, err := s.DB.ExecContext(r.Context(), `UPDATE comments SET body=?, edited_at=CASE WHEN ?<>'' THEN ? ELSE edited_at END WHERE id=?`, *in.Body, edited, edited, id); err != nil {
			return err
		}
	}
	if in.Resolved != nil {
		root := id
		if c.ParentID > 0 {
			root = c.ParentID
		}
		if _, err := s.DB.ExecContext(r.Context(), `UPDATE comments SET resolved=? WHERE id=?`, *in.Resolved, root); err != nil {
			return err
		}
		var thread, kind string
		var ghID int64
		s.DB.QueryRowContext(r.Context(), `SELECT github_thread, github_kind, github_id FROM comments WHERE id=?`, root).Scan(&thread, &kind, &ghID)
		_, repo, err := s.loadPR(r.Context(), prID)
		if err != nil {
			return err
		}
		if s.hasGH(r.Context(), repo) && thread == "" && kind == "review" && ghID > 0 {
			thread = s.lookupThread(r.Context(), prID, ghID)
		}
		if s.hasGH(r.Context(), repo) && thread != "" {
			if err := s.ghc(r.Context(), repo).ResolveThread(r.Context(), thread, *in.Resolved); err != nil {
				slog.Warn("resolve on GitHub", "comment", root, "err", err)
			}
		}
	}
	s.Events.Publish(Event{Type: "comments", PR: prID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// deleteComment removes a pending comment outright, or deletes a published one (on
// GitHub too) leaving a tombstone so its replies keep their thread.
func (s *Server) deleteComment(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "cid")
	if err != nil {
		return err
	}
	c, err := s.comment(r.Context(), id)
	if err != nil {
		return err
	}
	var prID int64
	s.DB.QueryRowContext(r.Context(), `SELECT pr_id FROM comments WHERE id=?`, id).Scan(&prID)
	if err := s.authorizeReview(r, prID); err != nil {
		return err
	}
	if !strings.EqualFold(c.Author, s.user(r)) {
		return errf(403, "only the author can delete a comment")
	}
	if c.Pending {
		if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM comments WHERE id=?`, id); err != nil {
			return err
		}
		s.Events.PublishTo(s.user(r), Event{Type: "comments", PR: prID})
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if c.GitHubID > 0 {
		_, repo, err := s.loadPR(r.Context(), prID)
		if err != nil {
			return err
		}
		if gc := s.ghc(r.Context(), repo); gc != nil {
			if err := gc.DeleteComment(r.Context(), repo.GitHubOwner, repo.GitHubRepo, c.githubKind, c.GitHubID); err != nil && !isNotFound(err) {
				return errf(502, "GitHub: %v", err)
			}
		}
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE comments SET deleted=1, body='' WHERE id=?`, id); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "comments", PR: prID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) syncComments(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	n, err := s.pullComments(r.Context(), p, repo)
	if err != nil {
		return err
	}
	if _, err := s.pullReviews(r.Context(), p, repo); err != nil {
		return err
	}
	return ok(w, map[string]int{"imported": n})
}

// pullComments imports comments made on github.com, rebuilds reply threads and copies
// thread resolution. Unique github_id makes it idempotent.
func (s *Server) pullComments(ctx context.Context, p PR, repo Repo) (int, error) {
	if !s.hasGH(ctx, repo) || p.GitHubNumber == 0 {
		return 0, nil
	}
	cs, err := s.ghc(ctx, repo).ListComments(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return 0, err
	}
	n := 0
	seen := map[int64]bool{}
	for _, c := range cs {
		side := c.Side
		if side == "" {
			side = "RIGHT"
		}
		var parent int64
		if c.InReplyTo > 0 {
			s.DB.QueryRowContext(ctx, `SELECT id FROM comments WHERE github_id=?`, c.InReplyTo).Scan(&parent)
		}
		created := c.Created.UTC().Format("2006-01-02T15:04:05Z")
		seen[c.ID] = true
		res, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO comments(pr_id, parent_id, author, body, file_path, line, side, commit_sha, github_id, github_url, github_kind, created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, p.ID, parent, c.Author, c.Body, c.Path, c.Line, side, c.Commit, c.ID, c.URL, c.Kind, created)
		if err != nil {
			return n, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
			continue
		}
		// Existing comment: pick up edits made on github.com.
		edited := ""
		if !c.Updated.IsZero() && c.Updated.Sub(c.Created) > time.Second {
			edited = c.Updated.UTC().Format(time.RFC3339)
		}
		if res, err := s.DB.ExecContext(ctx, `UPDATE comments SET body=?, edited_at=CASE WHEN ?<>'' THEN ? ELSE edited_at END
			WHERE github_id=? AND pr_id=? AND deleted=0 AND body<>?`, c.Body, edited, edited, c.ID, p.ID, c.Body); err == nil {
			if k, _ := res.RowsAffected(); k > 0 {
				n++
			}
		}
	}
	// Comments that disappeared from GitHub were deleted there.
	if rows, err := s.DB.QueryContext(ctx, `SELECT id, github_id FROM comments WHERE pr_id=? AND github_id>0 AND deleted=0`, p.ID); err == nil {
		var gone []int64
		for rows.Next() {
			var id, gid int64
			rows.Scan(&id, &gid)
			if !seen[gid] {
				gone = append(gone, id)
			}
		}
		rows.Close()
		for _, id := range gone {
			s.DB.ExecContext(ctx, `UPDATE comments SET deleted=1, body='' WHERE id=?`, id)
			n++
		}
	}
	if threads, err := s.ghc(ctx, repo).Threads(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber); err == nil {
		for _, t := range threads {
			if len(t.CommentIDs) == 0 {
				continue
			}
			s.DB.ExecContext(ctx, `UPDATE comments SET github_thread=?, resolved=? WHERE github_id=? AND pr_id=?`, t.ID, t.Resolved, t.CommentIDs[0], p.ID)
		}
	} else {
		slog.Warn("read review threads", "pr", p.ID, "err", err)
	}
	s.Events.Publish(Event{Type: "comments", PR: p.ID})
	return n, nil
}

// lookupThread finds the GitHub review thread for a comment created from Unbottle, whose
// thread ID GitHub doesn't return on creation.
func (s *Server) lookupThread(ctx context.Context, prID, githubID int64) string {
	p, repo, err := s.loadPR(ctx, prID)
	if err == nil && !s.hasGH(ctx, repo) {
		return ""
	}
	if err != nil || p.GitHubNumber == 0 {
		return ""
	}
	threads, err := s.ghc(ctx, repo).Threads(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		slog.Warn("read review threads", "pr", prID, "err", err)
		return ""
	}
	for _, t := range threads {
		if len(t.CommentIDs) > 0 {
			s.DB.ExecContext(ctx, `UPDATE comments SET github_thread=? WHERE github_id=? AND pr_id=?`, t.ID, t.CommentIDs[0], prID)
			if t.CommentIDs[0] == githubID {
				return t.ID
			}
		}
	}
	return ""
}

func (s *Server) authorizeReview(r *http.Request, prID int64) error {
	_, repo, err := s.loadPR(r.Context(), prID)
	if err != nil {
		return err
	}
	if err := s.canRead(r.Context(), repo); err != nil {
		return errf(404, "not found")
	}
	return nil
}
