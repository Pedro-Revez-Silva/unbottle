package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

type Comment struct {
	ID        int64  `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	FilePath  string `json:"filePath,omitempty"`
	Line      int    `json:"line,omitempty"`
	Side      string `json:"side,omitempty"`
	HunkID    string `json:"hunkId,omitempty"`
	CommitSHA string `json:"commitSha,omitempty"`
	Resolved  bool   `json:"resolved"`
	GitHubID  int64  `json:"githubId,omitempty"`
	GitHubURL string `json:"githubUrl,omitempty"`
	SyncError string `json:"syncError,omitempty"`
	CreatedAt string `json:"createdAt"`
}

func (s *Server) comments(ctx context.Context, prID int64) ([]Comment, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, author, body, file_path, line, side, hunk_id, commit_sha, resolved, github_id, github_url, sync_error, created_at
		FROM comments WHERE pr_id=? ORDER BY created_at, id`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Comment{}
	for rows.Next() {
		var c Comment
		if err := rows.Scan(&c.ID, &c.Author, &c.Body, &c.FilePath, &c.Line, &c.Side, &c.HunkID, &c.CommitSHA, &c.Resolved, &c.GitHubID, &c.GitHubURL, &c.SyncError, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Server) listComments(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	c, err := s.comments(r.Context(), p.ID)
	if err != nil {
		return err
	}
	return ok(w, c)
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Body     string `json:"body"`
		FilePath string `json:"filePath"`
		Line     int    `json:"line"`
		Side     string `json:"side"`
		HunkID   string `json:"hunkId"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Body) == "" {
		return errf(400, "body is required")
	}
	if in.Side != "LEFT" {
		in.Side = "RIGHT"
	}
	res, err := s.DB.ExecContext(r.Context(), `INSERT INTO comments(pr_id, author, body, file_path, line, side, hunk_id, commit_sha) VALUES(?,?,?,?,?,?,?,?)`,
		p.ID, s.user(r), in.Body, in.FilePath, in.Line, in.Side, in.HunkID, p.HeadSHA)
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	if s.GH != nil && p.GitHubNumber > 0 {
		s.pushComment(r.Context(), p, repo, id)
	}
	s.Events.Publish(Event{Type: "comments", PR: p.ID})
	cs, err := s.comments(r.Context(), p.ID)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.ID == id {
			return writeJSON(w, http.StatusCreated, c)
		}
	}
	return errf(500, "comment vanished")
}

// pushComment mirrors a Lens comment to GitHub. Line comments go on the diff when GitHub
// accepts the position; otherwise (e.g. lines outside GitHub's truncated diff) they become
// a conversation comment that links to the exact spot in Lens.
func (s *Server) pushComment(ctx context.Context, p PR, repo Repo, id int64) {
	var c Comment
	if err := s.DB.QueryRowContext(ctx, `SELECT body, file_path, line, side, commit_sha, author FROM comments WHERE id=?`, id).
		Scan(&c.Body, &c.FilePath, &c.Line, &c.Side, &c.CommitSHA, &c.Author); err != nil {
		return
	}
	link := fmt.Sprintf("%s/prs/%d#comment-%d", strings.TrimRight(s.PublicURL, "/"), p.ID, id)
	var ghID int64
	var url string
	var err error
	if c.FilePath != "" && c.Line > 0 {
		gc, e := s.GH.ReviewComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, c.CommitSHA, c.FilePath, c.Line, c.Side, c.Body)
		if e != nil {
			slog.Info("line comment rejected by GitHub; falling back to conversation comment", "comment", id, "err", e)
			body := fmt.Sprintf("**`%s` line %d** ([view in Lens](%s))\n\n%s", c.FilePath, c.Line, link, c.Body)
			gc, e = s.GH.IssueComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, body)
		}
		ghID, url, err = gc.ID, gc.URL, e
	} else {
		gc, e := s.GH.IssueComment(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, c.Body)
		ghID, url, err = gc.ID, gc.URL, e
	}
	if err != nil {
		s.DB.ExecContext(ctx, `UPDATE comments SET sync_error=? WHERE id=?`, err.Error(), id)
		return
	}
	s.DB.ExecContext(ctx, `UPDATE comments SET github_id=?, github_url=?, sync_error='' WHERE id=?`, ghID, url, id)
}

func (s *Server) updateComment(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "cid")
	if err != nil {
		return err
	}
	var in struct {
		Resolved *bool `json:"resolved"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	var prID int64
	if err := s.DB.QueryRowContext(r.Context(), `SELECT pr_id FROM comments WHERE id=?`, id).Scan(&prID); err != nil {
		return err
	}
	if in.Resolved != nil {
		if _, err := s.DB.ExecContext(r.Context(), `UPDATE comments SET resolved=? WHERE id=?`, *in.Resolved, id); err != nil {
			return err
		}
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
	return ok(w, map[string]int{"imported": n})
}

// pullComments imports comments made on github.com. The unique github_id index makes this idempotent.
func (s *Server) pullComments(ctx context.Context, p PR, repo Repo) (int, error) {
	if s.GH == nil || p.GitHubNumber == 0 {
		return 0, nil
	}
	cs, err := s.GH.ListComments(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range cs {
		side := c.Side
		if side == "" {
			side = "RIGHT"
		}
		res, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO comments(pr_id, author, body, file_path, line, side, commit_sha, github_id, github_url)
			VALUES(?,?,?,?,?,?,?,?,?)`, p.ID, c.Author, c.Body, c.Path, c.Line, side, c.Commit, c.ID, c.URL)
		if err != nil {
			return n, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
		}
	}
	if n > 0 {
		s.Events.Publish(Event{Type: "comments", PR: p.ID})
	}
	return n, nil
}
