package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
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
	// ReviewID is the Unbottle review that published this comment, if any.
	ReviewID int64 `json:"reviewId,omitempty"`
	// Sync is how far this comment has got to GitHub; nil when it isn't mirrored at all.
	Sync *SyncState `json:"sync,omitempty"`
	// AuthorID is the author's stable local account (0: unowned, e.g. imported from a
	// GitHub account nobody linked). Clients decide "mine" by it, never by name.
	AuthorID   int64      `json:"authorId,omitempty"`
	Placement  *Placement `json:"placement,omitempty"`
	githubKind string
	syncKey    string
}

const commentCols = `id, parent_id, author, body, file_path, line, side, hunk_id, commit_sha, resolved, pending, github_id, github_url, sync_error, created_at, edited_at, deleted, applied_sha, github_kind, sync_key, review_id, author_id`

func scanComment(sc interface{ Scan(...any) error }) (Comment, error) {
	var c Comment
	err := sc.Scan(&c.ID, &c.ParentID, &c.Author, &c.Body, &c.FilePath, &c.Line, &c.Side, &c.HunkID, &c.CommitSHA, &c.Resolved, &c.Pending, &c.GitHubID, &c.GitHubURL, &c.SyncError, &c.CreatedAt,
		&c.EditedAt, &c.Deleted, &c.AppliedSHA, &c.githubKind, &c.syncKey, &c.ReviewID, &c.AuthorID)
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
func (s *Server) comments(ctx context.Context, prID int64, viewer int64) ([]Comment, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+commentCols+` FROM comments WHERE pr_id=? AND (pending=0 OR (author_id=? AND author_id<>0)) ORDER BY created_at, id`, prID, viewer)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		if out[i].ParentID == 0 {
			continue
		}
		if ri, ok := byID[out[i].ParentID]; ok {
			root := out[ri]
			out[i].FilePath, out[i].Line, out[i].Side, out[i].HunkID, out[i].Resolved = root.FilePath, root.Line, root.Side, root.HunkID, root.Resolved
		}
	}
	return out, s.attachCommentSync(ctx, prID, out)
}

// attachCommentSync fills in each comment's GitHub sync state.
func (s *Server) attachCommentSync(ctx context.Context, prID int64, cs []Comment) error {
	if len(cs) == 0 {
		return nil
	}
	_, repo, err := s.loadPR(ctx, prID)
	if err != nil {
		return err
	}
	linked := repo.GitHubOwner != "" && s.githubConfigured()
	states, err := s.entityStates(ctx, prID)
	if err != nil {
		return err
	}
	for i := range cs {
		c := &cs[i]
		switch st := states[fmt.Sprintf("comment:%d", c.ID)]; {
		case c.Pending:
		case st != nil:
			c.Sync = st
		case c.GitHubID > 0:
			c.Sync = &SyncState{State: "synced"}
		case linked && !c.Deleted:
			// Saved in Unbottle only: the PR isn't on GitHub yet, or copying was discarded.
			c.Sync = &SyncState{State: "local"}
		}
	}
	return nil
}

func (s *Server) comment(ctx context.Context, id int64) (Comment, error) {
	return scanComment(s.DB.QueryRowContext(ctx, `SELECT `+commentCols+` FROM comments WHERE id=?`, id))
}

// ownComment: the caller wrote c (by stable user ID).
func ownComment(ctx context.Context, c Comment) bool {
	uid := userIDOf(ctx)
	return uid != 0 && c.AuthorID == uid
}

// visibleComment loads a comment the caller may see: another person's draft is not found,
// whatever its ID, for every operation (read, reply, edit, resolve, delete, suggestions).
func (s *Server) visibleComment(ctx context.Context, id int64) (Comment, error) {
	c, err := s.comment(ctx, id)
	if err != nil || (c.Pending && !ownComment(ctx, c)) {
		return Comment{}, errf(404, "comment not found")
	}
	return c, nil
}

// commentWithSync loads one comment with its sync state, as returned to clients.
func (s *Server) commentWithSync(ctx context.Context, prID, id int64) (Comment, error) {
	c, err := s.comment(ctx, id)
	if err != nil {
		return c, err
	}
	cs := []Comment{c}
	err = s.attachCommentSync(ctx, prID, cs)
	return cs[0], err
}

func (s *Server) listComments(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	c, err := s.comments(r.Context(), p.ID, userIDOf(r.Context()))
	if err != nil {
		return err
	}
	s.placeComments(r.Context(), p, repo, c)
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

	ExpectedHeadSHA string `json:"expectedHeadSha"`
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
		parent, err := s.visibleComment(ctx, in.ParentID)
		if err != nil {
			return Comment{}, errf(404, "parent comment not found")
		}
		var parentPR int64
		s.DB.QueryRowContext(ctx, `SELECT pr_id FROM comments WHERE id=?`, in.ParentID).Scan(&parentPR)
		if parentPR != p.ID {
			return Comment{}, errf(404, "parent comment not found")
		}
		for parent.ParentID > 0 {
			if parent, err = s.visibleComment(ctx, parent.ParentID); err != nil {
				return Comment{}, errf(404, "parent comment not found")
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
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Comment{}, err
	}
	defer tx.Rollback()
	head := p.HeadSHA
	if in.ParentID == 0 && in.ExpectedHeadSHA != "" {
		if err := tx.QueryRowContext(ctx, `SELECT head_sha FROM prs WHERE id=?`, p.ID).Scan(&head); err != nil {
			return Comment{}, err
		}
		if in.ExpectedHeadSHA != head {
			return Comment{}, errReason(409, "head_changed", map[string]any{"expected": in.ExpectedHeadSHA, "actual": head},
				"the PR moved to %.12s after the version you commented on; reload it to comment on the current version", head)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO comments(pr_id, parent_id, author, author_id, body, file_path, line, side, hunk_id, commit_sha, pending, sync_key) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, in.ParentID, user, userIDOf(ctx), in.Body, in.FilePath, in.Line, in.Side, in.HunkID, head, in.Pending, newSyncKey())
	if err != nil {
		return Comment{}, err
	}
	id, _ := res.LastInsertId()
	queued := false
	if !in.Pending && s.linked(repo) {
		mode := "issue"
		keys := []jobKey{subj(fmt.Sprintf("comment:%d", id))}
		switch {
		case in.ParentID > 0:
			mode = "reply"
			keys = append(keys, dep(fmt.Sprintf("comment:%d", in.ParentID)))
		case in.FilePath != "" && in.Line > 0:
			mode = "line"
		}
		if _, err := enqueue(ctx, tx, newJob{Kind: jobCommentCreate, PRID: p.ID, Entity: fmt.Sprintf("comment:%d", id), Actor: user,
			Payload: commentCreatePayload{Mode: mode, Body: in.Body}, Keys: keys}); err != nil {
			return Comment{}, err
		}
		queued = true
	}
	if err := tx.Commit(); err != nil {
		return Comment{}, err
	}
	if queued {
		s.afterEnqueue(p.ID)
	}
	if in.Pending {
		s.Events.PublishTo(userKey(ctx), Event{Type: "comments", PR: p.ID})
	} else {
		s.Events.Publish(Event{Type: "comments", PR: p.ID})
	}
	return s.commentWithSync(ctx, p.ID, id)
}

func (s *Server) commentLink(prID, id int64) string {
	return fmt.Sprintf("%s/prs/%d#comment-%d", strings.TrimRight(s.PublicURL, "/"), prID, id)
}

// anchoredBody is a line comment as a GitHub conversation comment: file, line and the
// reviewed commit, with a link to the thread in Unbottle.
func (s *Server) anchoredBody(prID int64, c Comment) string {
	at := ""
	if len(c.CommitSHA) >= 7 {
		at = fmt.Sprintf(" at `%s`", c.CommitSHA[:7])
	}
	return fmt.Sprintf("**`%s` line %d**%s ([view in Unbottle](%s))\n\n%s", c.FilePath, c.Line, at, s.commentLink(prID, c.ID), c.Body)
}

// unsentCreate finds a comment's creation job that has never been attempted by this
// process, so a later edit or deletion can change or cancel it instead of
// following it. A job inherited from before start-up (e.g. a restored backup) may have
// been delivered by a process whose record was lost, so it is never treated as unsent.
func (s *Server) unsentCreate(ctx context.Context, tx execer, id int64) int64 {
	var jid int64
	var created string
	tx.QueryRowContext(ctx, `SELECT id, created_at FROM sync_jobs WHERE kind=? AND entity=? AND state IN ('queued','blocked','held') AND phase='' AND attempts=0`,
		jobCommentCreate, fmt.Sprintf("comment:%d", id)).Scan(&jid, &created)
	if jid == 0 || s.inherited(jid, created) {
		return 0
	}
	return jid
}

// queuedJob finds a not-yet-running job of kind for entity whose payload can still be
// updated in place (idempotent operations whose latest intent is all that matters). Only
// the newest unfinished job on its keys qualifies: rewriting an older one would move this
// intent ahead of a later change by someone else.
func queuedJob(ctx context.Context, tx execer, kind, entity string, actorID int64) (int64, string) {
	var jid int64
	var payload string
	tx.QueryRowContext(ctx, `SELECT j.id, j.payload FROM sync_jobs j WHERE j.kind=? AND j.entity=? AND j.actor_id=? AND j.actor_id<>0 AND j.state IN ('queued','held')
		AND NOT EXISTS (SELECT 1 FROM sync_job_keys k JOIN sync_job_keys k2 ON k2.key=k.key AND k2.job_id>k.job_id JOIN sync_jobs j2 ON j2.id=k2.job_id
			WHERE k.job_id=j.id AND j2.state IN `+openStates+`)
		ORDER BY j.id DESC LIMIT 1`, kind, entity, actorID).Scan(&jid, &payload)
	return jid, payload
}

// updateComment edits, resolves or unresolves. Resolution applies to the whole thread. The
// change is saved in Unbottle; GitHub's copy follows through the sync queue.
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
	ctx := r.Context()
	var prID int64
	if err := s.DB.QueryRowContext(ctx, `SELECT pr_id FROM comments WHERE id=?`, id).Scan(&prID); err != nil {
		return errf(404, "comment not found")
	}
	// Authors may edit their comments with read access. Resolving someone else's
	// thread requires write access unless the caller owns the PR.
	if err := s.authorizeReview(r, prID); err != nil {
		return err
	}
	c, err := s.visibleComment(ctx, id)
	if err != nil {
		return err
	}
	if in.Resolved != nil {
		p, repo, err := s.loadPR(ctx, prID)
		if err != nil {
			return err
		}
		root := c
		if c.ParentID > 0 {
			root, err = s.visibleComment(ctx, c.ParentID)
			if err != nil {
				return err
			}
		}
		if !ownComment(ctx, root) && p.AuthorID != userIDOf(ctx) {
			if err := s.canWrite(ctx, repo); err != nil {
				return err
			}
		}
	}
	user := s.user(r)
	if in.Body != nil {
		if !ownComment(ctx, c) {
			return errf(403, "only the author can edit a comment")
		}
		if c.Deleted {
			return errf(409, "comment was deleted")
		}
		if strings.TrimSpace(*in.Body) == "" {
			return errf(400, "body is required")
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	queued := false
	if in.Body != nil {
		edited := ""
		if !c.Pending {
			edited = time.Now().UTC().Format(time.RFC3339)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE comments SET body=?, edited_at=CASE WHEN ?<>'' THEN ? ELSE edited_at END WHERE id=?`, *in.Body, edited, edited, id); err != nil {
			return err
		}
		key := fmt.Sprintf("comment:%d", id)
		switch {
		case c.Pending:
		case s.unsentCreate(ctx, tx, id) > 0:
			// Not on GitHub yet: post the edited text in the first place.
			jid := s.unsentCreate(ctx, tx, id)
			var payload string
			tx.QueryRowContext(ctx, `SELECT payload FROM sync_jobs WHERE id=?`, jid).Scan(&payload)
			var pl commentCreatePayload
			json.Unmarshal([]byte(payload), &pl)
			pl.Body = *in.Body
			b, _ := json.Marshal(pl)
			if _, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET payload=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, string(b), jid); err != nil {
				return err
			}
			queued = true
		case c.GitHubID > 0 || hasOpenJob(ctx, tx, key, ""):
			if _, err := enqueue(ctx, tx, newJob{Kind: jobCommentEdit, PRID: prID, Entity: key, Actor: user,
				Payload: commentEditPayload{Body: *in.Body}, Keys: []jobKey{subj(key)}}); err != nil {
				return err
			}
			queued = true
		}
	}
	if in.Resolved != nil {
		root := id
		if c.ParentID > 0 {
			root = c.ParentID
		}
		if _, err := tx.ExecContext(ctx, `UPDATE comments SET resolved=? WHERE id=?`, *in.Resolved, root); err != nil {
			return err
		}
		var ghID int64
		var path string
		tx.QueryRowContext(ctx, `SELECT github_id, file_path FROM comments WHERE id=?`, root).Scan(&ghID, &path)
		key := fmt.Sprintf("comment:%d", root)
		if path != "" && (ghID > 0 || hasOpenJob(ctx, tx, key, "")) {
			if jid, _ := queuedJob(ctx, tx, jobThreadResolve, key, userIDOf(ctx)); jid > 0 {
				b, _ := json.Marshal(resolvePayload{*in.Resolved})
				if _, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET payload=? WHERE id=?`, string(b), jid); err != nil {
					return err
				}
			} else if _, err := enqueue(ctx, tx, newJob{Kind: jobThreadResolve, PRID: prID, Entity: key, Actor: user,
				Payload: resolvePayload{*in.Resolved}, Keys: []jobKey{subj(key)}}); err != nil {
				return err
			}
			queued = true
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if queued {
		s.afterEnqueue(prID)
	}
	if c.Pending {
		s.Events.PublishTo(userKey(ctx), Event{Type: "comments", PR: prID})
	} else {
		s.Events.Publish(Event{Type: "comments", PR: prID})
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// deleteComment removes a pending comment outright, or deletes a published one leaving a
// tombstone so its replies keep their thread. A comment that never reached GitHub has its
// creation cancelled; otherwise the GitHub copy is deleted through the sync queue.
func (s *Server) deleteComment(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "cid")
	if err != nil {
		return err
	}
	ctx := r.Context()
	var prID int64
	if err := s.DB.QueryRowContext(ctx, `SELECT pr_id FROM comments WHERE id=?`, id).Scan(&prID); err != nil {
		return errf(404, "comment not found")
	}
	if err := s.authorizeReview(r, prID); err != nil {
		return err
	}
	c, err := s.visibleComment(ctx, id)
	if err != nil {
		return err
	}
	user := s.user(r)
	if !ownComment(ctx, c) {
		return errf(403, "only the author can delete a comment")
	}
	if c.Pending {
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM comments WHERE id=?`, id); err != nil {
			return err
		}
		s.Events.PublishTo(userKey(ctx), Event{Type: "comments", PR: prID})
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if c.Deleted {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE comments SET deleted=1, body='' WHERE id=?`, id); err != nil {
		return err
	}
	key := fmt.Sprintf("comment:%d", id)
	queued := false
	if jid := s.unsentCreate(ctx, tx, id); jid > 0 {
		// Never sent: cancel the creation and anything queued after it for this comment.
		if _, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET state='cancelled', done_at=strftime('%Y-%m-%dT%H:%M:%SZ','now'), updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
			WHERE state IN ('queued','blocked','held') AND id IN (SELECT job_id FROM sync_job_keys WHERE key=? AND subject=1) AND kind IN (?,?,?)`,
			key, jobCommentCreate, jobCommentEdit, jobThreadResolve); err != nil {
			return err
		}
		queued = true
	} else if c.GitHubID > 0 || hasOpenJob(ctx, tx, key, "") {
		if _, err := enqueue(ctx, tx, newJob{Kind: jobCommentDelete, PRID: prID, Entity: key, Actor: user, Payload: struct{}{},
			Keys: []jobKey{subj(key)}}); err != nil {
			return err
		}
		queued = true
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if queued {
		s.afterEnqueue(prID)
	}
	s.Events.Publish(Event{Type: "comments", PR: prID})
	w.WriteHeader(http.StatusNoContent)
	return nil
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
