package api

import (
	"context"
	"log/slog"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/walkthrough"
)

var shaRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

func (s *Server) diffFor(ctx context.Context, repo Repo, from, to string) (*diff.Diff, error) {
	m, err := s.mirror(repo)
	if err != nil {
		return nil, err
	}
	return s.Cache.Get(ctx, repo.Name+":"+from, to, func(ctx context.Context) (*diff.Diff, error) {
		pr, pw := io.Pipe()
		errc := make(chan error, 1)
		go func() {
			err := m.Diff(ctx, from, to, pw)
			pw.CloseWithError(err)
			errc <- err
		}()
		d, perr := diff.Parse(pr)
		pr.Close()
		if err := <-errc; err != nil {
			return nil, err
		}
		if perr != nil {
			return nil, perr
		}
		d.From, d.To = from, to
		return d, nil
	})
}

// diffRange picks the comparison. Default is the whole PR (merge-base..head).
// ?since=<revision head> shows only what changed after that revision, which powers
// "review changes since your last review" including after force-pushes.
func (s *Server) diffRange(r *http.Request, p PR) (string, string, error) {
	q := r.URL.Query()
	return prRange(p, firstNonEmpty(q.Get("from"), q.Get("since")), q.Get("to"))
}

// prRange validates a comparison for p; empty from/to mean the whole PR (merge-base..head).
func prRange(p PR, from, to string) (string, string, error) {
	if p.HeadSHA == "" {
		return "", "", errf(409, "PR has no resolved head yet; refresh it")
	}
	if from == "" {
		from = p.MergeBase
	}
	if to == "" {
		to = p.HeadSHA
	}
	for _, sha := range []string{from, to} {
		if !shaRe.MatchString(sha) {
			return "", "", errf(400, "invalid revision %q", sha)
		}
	}
	return from, to, nil
}

type fileMeta struct {
	Path      string      `json:"path"`
	OldPath   string      `json:"oldPath,omitempty"`
	Status    string      `json:"status"`
	Binary    bool        `json:"binary,omitempty"`
	Generated bool        `json:"generated,omitempty"`
	Adds      int         `json:"adds"`
	Dels      int         `json:"dels"`
	Hunks     []diff.Hunk `json:"hunks"`
}

// getDiff returns the manifest: files and hunk headers without line bodies. Clients size
// their virtual list from hunk counts and fetch lines lazily via /hunks.
// ?lines=1 includes bodies for small diffs to save a round trip.
func (s *Server) getDiff(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	from, to, err := s.diffRange(r, p)
	if err != nil {
		return err
	}
	d, err := s.diffFor(r.Context(), repo, from, to)
	if err != nil {
		return err
	}
	withLines := r.URL.Query().Get("lines") == "1"
	files := make([]fileMeta, 0, len(d.Files))
	total := 0
	for _, f := range d.Files {
		fm := fileMeta{Path: f.Path, OldPath: f.OldPath, Status: f.Status, Binary: f.Binary, Generated: f.Generated, Adds: f.Adds, Dels: f.Dels, Hunks: make([]diff.Hunk, len(f.Hunks))}
		for i, h := range f.Hunks {
			fm.Hunks[i] = *h
			if !withLines {
				fm.Hunks[i].Lines = nil
			}
			total += h.Count
		}
		files = append(files, fm)
	}
	return ok(w, map[string]any{"from": from, "to": to, "adds": d.Adds, "dels": d.Dels, "lines": total, "files": files})
}

// getHunks returns line bodies for up to 200 hunks per call.
func (s *Server) getHunks(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	from, to, err := s.diffRange(r, p)
	if err != nil {
		return err
	}
	ids := strings.Split(r.URL.Query().Get("ids"), ",")
	if len(ids) > 200 {
		return errf(400, "at most 200 hunks per request")
	}
	d, err := s.diffFor(r.Context(), repo, from, to)
	if err != nil {
		return err
	}
	out := map[string][]diff.Line{}
	for _, id := range ids {
		if h := d.Hunk(id); h != nil {
			out[id] = h.Lines
		}
	}
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	return ok(w, out)
}

// getContext returns file lines at a revision for expanding context around hunks.
func (s *Server) getContext(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	rev := q.Get("rev")
	if rev == "" {
		rev = p.HeadSHA
	}
	if !shaRe.MatchString(rev) {
		return errf(400, "invalid rev")
	}
	path := q.Get("path")
	if path == "" || strings.HasPrefix(path, "-") {
		return errf(400, "invalid path")
	}
	start, _ := strconv.Atoi(q.Get("start"))
	end, _ := strconv.Atoi(q.Get("end"))
	if end-start > 5000 {
		end = start + 5000
	}
	m, err := s.mirror(repo)
	if err != nil {
		return err
	}
	lines, err := m.FileLines(r.Context(), rev, path, start, end)
	if err != nil {
		return errf(404, "file not found at revision")
	}
	if lines == nil {
		lines = []string{}
	}
	return ok(w, map[string]any{"start": start, "lines": lines})
}

func (s *Server) authored(ctx context.Context, prID int64) ([]walkthrough.Authored, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT s.id, s.title, s.body, COALESCE(sh.hunk_id,''), COALESCE(sh.file_path,'') FROM sections s
		LEFT JOIN section_hunks sh ON sh.section_id=s.id
		WHERE s.pr_id=? ORDER BY s.position, sh.position`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []walkthrough.Authored
	for rows.Next() {
		var id int64
		var title, body, hunk, file string
		if err := rows.Scan(&id, &title, &body, &hunk, &file); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != id {
			out = append(out, walkthrough.Authored{ID: id, Title: title, Body: body})
		}
		if hunk != "" {
			out[len(out)-1].HunkIDs = append(out[len(out)-1].HunkIDs, hunk)
			out[len(out)-1].Files = append(out[len(out)-1].Files, file)
		}
	}
	return out, rows.Err()
}

type walkthroughResp struct {
	walkthrough.Walkthrough
	Viewed []string `json:"viewed"`
}

func (s *Server) getWalkthrough(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	from, to, err := s.diffRange(r, p)
	if err != nil {
		return err
	}
	d, err := s.diffFor(r.Context(), repo, from, to)
	if err != nil {
		return err
	}
	a, err := s.authored(r.Context(), p.ID)
	if err != nil {
		return err
	}
	resp := walkthroughResp{Walkthrough: walkthrough.Build(d, a), Viewed: []string{}}
	if from == p.MergeBase && to == p.HeadSHA {
		s.pullViewed(r.Context(), p, repo, d, s.user(r))
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT hunk_id FROM viewed WHERE pr_id=? AND user=?`, p.ID, s.user(r))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		rows.Scan(&id)
		resp.Viewed = append(resp.Viewed, id)
	}
	return ok(w, resp)
}

type sectionIn struct {
	ID    int64    `json:"id,omitempty"`
	Title string   `json:"title"`
	Body  string   `json:"body,omitempty"`
	Hunks []string `json:"hunks"`
}

// putWalkthrough replaces the authored sections. An empty list reverts to the automatic order.
func (s *Server) putWalkthrough(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Sections []sectionIn `json:"sections"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := s.replaceWalkthrough(r.Context(), p, repo, in.Sections); err != nil {
		return err
	}
	return s.getWalkthrough(w, r)
}

func (s *Server) replaceWalkthrough(ctx context.Context, p PR, repo Repo, sections []sectionIn) error {
	if p.HeadSHA == "" {
		return errf(409, "PR has no resolved head yet")
	}
	d, err := s.diffFor(ctx, repo, p.MergeBase, p.HeadSHA)
	if err != nil {
		return err
	}
	for i, sec := range sections {
		if strings.TrimSpace(sec.Title) == "" {
			return errf(400, "section %d needs a title", i+1)
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	keep := map[int64]bool{}
	seen := map[string]bool{}
	for i, sec := range sections {
		id := sec.ID
		if id > 0 {
			res, err := tx.ExecContext(ctx, `UPDATE sections SET position=?, title=?, body=? WHERE id=? AND pr_id=?`, i, sec.Title, sec.Body, id, p.ID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				id = 0
			}
		}
		if id == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO sections(pr_id, position, title, body) VALUES(?,?,?,?)`, p.ID, i, sec.Title, sec.Body)
			if err != nil {
				return err
			}
			id, _ = res.LastInsertId()
		}
		keep[id] = true
		if _, err := tx.ExecContext(ctx, `DELETE FROM section_hunks WHERE section_id=?`, id); err != nil {
			return err
		}
		for j, h := range sec.Hunks {
			if seen[h] {
				continue
			}
			seen[h] = true
			file := d.HunkFile(h)
			if file == "" && strings.HasPrefix(h, "file:") {
				file = strings.TrimPrefix(h, "file:")
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO section_hunks(pr_id, hunk_id, section_id, position, file_path) VALUES(?,?,?,?,?)`, p.ID, h, id, j, file); err != nil {
				return err
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sections WHERE pr_id=?`, p.ID)
	if err != nil {
		return err
	}
	var drop []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		if !keep[id] {
			drop = append(drop, id)
		}
	}
	rows.Close()
	for _, id := range drop {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sections WHERE id=?`, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE prs SET updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, p.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.syncGitHubBody(ctx, p.ID)
	s.Events.Publish(Event{Type: "walkthrough", PR: p.ID})
	return nil
}

func (s *Server) setViewed(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Hunks  []string `json:"hunks"`
		Viewed bool     `json:"viewed"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	u := s.user(r)
	before := s.fullyViewedFiles(r.Context(), p, repo, u)
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, h := range in.Hunks {
		var err error
		if in.Viewed {
			_, err = tx.ExecContext(r.Context(), `INSERT OR IGNORE INTO viewed(pr_id, user, hunk_id) VALUES(?,?,?)`, p.ID, u, h)
		} else {
			_, err = tx.ExecContext(r.Context(), `DELETE FROM viewed WHERE pr_id=? AND user=? AND hunk_id=?`, p.ID, u, h)
		}
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.pushViewed(r.Context(), p, repo, before, s.fullyViewedFiles(r.Context(), p, repo, u))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// fullyViewedFiles returns files of the full PR diff whose every hunk the user has viewed.
// Returns nil when it can't be computed (no head yet).
func (s *Server) fullyViewedFiles(ctx context.Context, p PR, repo Repo, user string) map[string]bool {
	if p.HeadSHA == "" {
		return nil
	}
	d, err := s.diffFor(ctx, repo, p.MergeBase, p.HeadSHA)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT hunk_id FROM viewed WHERE pr_id=? AND user=?`, p.ID, user)
	if err != nil {
		return nil
	}
	for rows.Next() {
		var h string
		rows.Scan(&h)
		seen[h] = true
	}
	rows.Close()
	out := map[string]bool{}
	for _, f := range d.Files {
		all := true
		if len(f.Hunks) == 0 {
			all = seen["file:"+f.Path]
		}
		for _, h := range f.Hunks {
			if !seen[h.ID] {
				all = false
				break
			}
		}
		if all {
			out[f.Path] = true
		}
	}
	return out
}

// pushViewed mirrors file-level viewed changes to GitHub as the user. Best effort: a
// failure leaves Unbottle's state intact and is retried implicitly on the next change.
func (s *Server) pushViewed(ctx context.Context, p PR, repo Repo, before, after map[string]bool) {
	if before == nil || after == nil || p.GitHubNumber == 0 {
		return
	}
	id, ok := auth.FromContext(ctx)
	if !ok || id.GH == nil {
		return
	}
	for f := range after {
		if !before[f] {
			if err := id.GH.SetFileViewed(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, f, true); err != nil {
				slog.Warn("mark viewed on GitHub", "pr", p.ID, "file", f, "err", err)
			}
		}
	}
	for f := range before {
		if !after[f] {
			if err := id.GH.SetFileViewed(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, f, false); err != nil {
				slog.Warn("unmark viewed on GitHub", "pr", p.ID, "file", f, "err", err)
			}
		}
	}
}

// pullViewed copies files viewed on github.com into Unbottle's per-hunk state. Only additive:
// GitHub forgets viewed state when a file changes, while Unbottle keeps unchanged hunks viewed.
func (s *Server) pullViewed(ctx context.Context, p PR, repo Repo, d *diff.Diff, user string) {
	id, ok := auth.FromContext(ctx)
	if !ok || id.GH == nil || p.GitHubNumber == 0 {
		return
	}
	files, err := id.GH.ViewedFiles(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		slog.Debug("read viewed files from GitHub", "pr", p.ID, "err", err)
		return
	}
	for path := range files {
		f := d.File(path)
		if f == nil {
			continue
		}
		if len(f.Hunks) == 0 {
			s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO viewed(pr_id, user, hunk_id) VALUES(?,?,?)`, p.ID, user, "file:"+path)
		}
		for _, h := range f.Hunks {
			s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO viewed(pr_id, user, hunk_id) VALUES(?,?,?)`, p.ID, user, h.ID)
		}
	}
}

func (s *Server) markReviewed(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(r.Context(), `INSERT INTO reviews(pr_id, user, head_sha) VALUES(?,?,?)
		ON CONFLICT(pr_id, user) DO UPDATE SET head_sha=excluded.head_sha, at=strftime('%Y-%m-%dT%H:%M:%SZ','now')`, p.ID, s.user(r), p.HeadSHA)
	if err != nil {
		return err
	}
	return ok(w, map[string]string{"headSha": p.HeadSHA})
}
