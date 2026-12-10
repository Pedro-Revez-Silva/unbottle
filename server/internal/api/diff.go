package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/walkthrough"
)

var shaRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

func (s *Server) diffFor(ctx context.Context, repo Repo, from, to string) (*diff.Diff, error) {
	m, err := s.mirror(repo)
	if err != nil {
		return nil, err
	}
	// Keyed by the repository's immutable ID (which belongs to one tenant), never its
	// name: names are only unique within a tenant.
	return s.Cache.Get(ctx, repoCacheKey(repo)+":"+from, to, func(ctx context.Context) (*diff.Diff, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		// Caller-supplied revisions must exist in this repository's own mirror.
		for _, sha := range []string{from, to} {
			if !m.HasCommit(ctx, sha) {
				return nil, errf(404, "revision %s isn't in this repository", short(sha))
			}
		}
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
	s.saveFullDiffStats(r.Context(), p, from, to, len(d.Files), d.Adds, d.Dels)
	return ok(w, diffManifest(d, from, to, r.URL.Query().Get("lines") == "1"))
}

func diffManifest(d *diff.Diff, from, to string, withLines bool) map[string]any {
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
	return map[string]any{"from": from, "to": to, "adds": d.Adds, "dels": d.Dels, "lines": total, "files": files}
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
	s.saveFullDiffStats(r.Context(), p, from, to, len(d.Files), d.Adds, d.Dels)
	resp := walkthroughResp{Walkthrough: walkthrough.Build(d, a), Viewed: []string{}}
	if from == p.MergeBase && to == p.HeadSHA {
		s.pullViewedLater(r.Context(), p, repo, d)
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT hunk_id FROM viewed WHERE pr_id=? AND user_id=?`, p.ID, userIDOf(r.Context()))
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
	unplaced := false
	for _, id := range drop {
		res, err := tx.ExecContext(ctx, `UPDATE media_section_placements SET section_id=NULL WHERE section_id=?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			unplaced = true
		}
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
	s.queueBodySync(ctx, p.ID, userOf(ctx), userIDOf(ctx))
	s.Events.Publish(Event{Type: "walkthrough", PR: p.ID})
	if unplaced {
		s.Events.Publish(Event{Type: "media", PR: p.ID})
	}
	return nil
}

// setViewed saves the caller's viewed state per hunk, keyed by their stable local user ID.
// Files that became fully (un)viewed are queued for GitHub's per-file viewed state, as the
// user, in the same transaction. Viewed state is personal on GitHub, so a repository whose
// GitHub copies are sent by the bot keeps it in Unbottle only.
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
	ctx := r.Context()
	u := userIDOf(ctx)
	if u == 0 {
		return errf(403, "viewed state needs a signed-in user")
	}
	var d *diff.Diff
	if p.HeadSHA != "" {
		d, _ = s.diffFor(ctx, repo, p.MergeBase, p.HeadSHA)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before := fullyViewedFiles(ctx, tx, d, p.ID, u)
	for _, h := range in.Hunks {
		var err error
		if in.Viewed {
			_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO viewed(pr_id, user_id, hunk_id) VALUES(?,?,?)`, p.ID, u, h)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM viewed WHERE pr_id=? AND user_id=? AND hunk_id=?`, p.ID, u, h)
		}
		if err != nil {
			return err
		}
	}
	after := fullyViewedFiles(ctx, tx, d, p.ID, u)
	changes := map[string]bool{}
	if before != nil && after != nil {
		for f := range after {
			if !before[f] {
				changes[f] = true
			}
		}
		for f := range before {
			if !after[f] {
				changes[f] = false
			}
		}
	}
	queued := false
	if len(changes) > 0 && s.linked(repo) && repo.Transport != transportBot {
		if err := queueViewed(ctx, tx, p.ID, u, changes); err != nil {
			return err
		}
		queued = true
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if queued {
		s.afterEnqueue(p.ID)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// queueViewed merges per-file viewed changes into the user's queued job for the PR (the
// latest state per file is what matters), or queues a new one.
func queueViewed(ctx context.Context, tx execer, prID, uid int64, changes map[string]bool) error {
	entity := viewedEntity(prID, uid)
	if jid, payload := queuedJob(ctx, tx, jobViewed, entity, uid); jid > 0 {
		var pl viewedPayload
		json.Unmarshal([]byte(payload), &pl)
		if pl.Files == nil {
			pl.Files = map[string]bool{}
		}
		for f, v := range changes {
			pl.Files[f] = v
		}
		b, _ := json.Marshal(pl)
		_, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET payload=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, string(b), jid)
		return err
	}
	_, err := enqueue(ctx, tx, newJob{Kind: jobViewed, PRID: prID, Entity: entity, Actor: userOf(ctx), ActorID: uid, Payload: viewedPayload{Files: changes},
		Keys: []jobKey{subj(entity)}})
	return err
}

// viewedEntity names one user's viewed state on a PR in the sync queue.
func viewedEntity(prID, uid int64) string { return fmt.Sprintf("viewed:%d:u%d", prID, uid) }

// fullyViewedFiles returns files of the full PR diff whose every hunk the user has viewed.
// Returns nil when it can't be computed (no head yet).
func fullyViewedFiles(ctx context.Context, q execer, d *diff.Diff, prID, uid int64) map[string]bool {
	if d == nil {
		return nil
	}
	seen := map[string]bool{}
	rows, err := q.QueryContext(ctx, `SELECT hunk_id FROM viewed WHERE pr_id=? AND user_id=?`, prID, uid)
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

// pullViewedLater copies files viewed on github.com into Unbottle in the background, at
// most once a minute per user and PR, so opening a PR never waits on GitHub. Results
// arrive as a walkthrough event.
func (s *Server) pullViewedLater(ctx context.Context, p PR, repo Repo, d *diff.Diff) {
	id, ok := auth.FromContext(ctx)
	if !ok || id.User.ID == 0 || id.GH == nil || id.GHStale || p.GitHubNumber == 0 || repo.GitHubOwner == "" || repo.Transport == transportBot || s.ghDown() {
		return
	}
	uid := id.User.ID
	k := viewedEntity(p.ID, uid)
	now := time.Now()
	if last, ok := s.viewedPulls.Load(k); ok && now.Sub(last.(time.Time)) < time.Minute {
		return
	}
	s.viewedPulls.Store(k, now)
	// Periodically prune stale entries so viewedPulls stays bounded over long uptimes.
	n := 0
	s.viewedPulls.Range(func(key, val any) bool {
		n++
		if ts, ok := val.(time.Time); ok && now.Sub(ts) > 10*time.Minute {
			s.viewedPulls.Delete(key)
		}
		return n < 1024
	})
	client := id.GH
	key := userKeyOf(id.User.ID)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if n := s.pullViewed(ctx, client, p, repo, d, uid); n > 0 {
			s.Events.PublishTo(key, Event{Type: "walkthrough", PR: p.ID})
		}
	}()
}

// pullViewed adds files viewed on github.com to Unbottle's per-hunk state. Only additive:
// GitHub forgets viewed state when a file changes, while Unbottle keeps unchanged hunks
// viewed. Skipped while the user's own viewed changes are still syncing, so an unview made
// in Unbottle isn't undone by GitHub's older state.
func (s *Server) pullViewed(ctx context.Context, client *gh.Client, p PR, repo Repo, d *diff.Diff, uid int64) int {
	entity := viewedEntity(p.ID, uid)
	if hasOpenJob(ctx, s.DB, entity, jobViewed) {
		return 0
	}
	files, err := client.ViewedFiles(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		slog.Debug("read viewed files from GitHub", "pr", p.ID, "err", err)
		return 0
	}
	n := 0
	for path := range files {
		f := d.File(path)
		if f == nil {
			continue
		}
		ids := []string{"file:" + path}
		if len(f.Hunks) > 0 {
			ids = ids[:0]
			for _, h := range f.Hunks {
				ids = append(ids, h.ID)
			}
		}
		for _, h := range ids {
			// Re-check per row: a local change queued meanwhile wins.
			res, err := s.DB.ExecContext(ctx, `INSERT INTO viewed(pr_id, user_id, hunk_id) SELECT ?,?,? WHERE NOT `+fmt.Sprintf(dirtySQL, "?")+`
				ON CONFLICT DO NOTHING`, p.ID, uid, h, entity)
			if err == nil {
				if k, _ := res.RowsAffected(); k > 0 {
					n++
				}
			}
		}
	}
	return n
}

func (s *Server) markReviewed(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if err := markReviewedBy(r.Context(), s.DB, p.ID, userIDOf(r.Context()), p.HeadSHA); err != nil {
		return err
	}
	return ok(w, map[string]string{"headSha": p.HeadSHA})
}

// markReviewedBy records head as the last head uid reviewed ("changes since your review").
func markReviewedBy(ctx context.Context, q execer, prID, uid int64, head string) error {
	if uid == 0 {
		return nil
	}
	_, err := q.ExecContext(ctx, `INSERT INTO reviews(pr_id, user_id, head_sha) VALUES(?,?,?)
		ON CONFLICT(pr_id, user_id) DO UPDATE SET head_sha=excluded.head_sha, at=strftime('%Y-%m-%dT%H:%M:%SZ','now')`, prID, uid, head)
	return err
}
