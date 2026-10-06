package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

type Chapter struct {
	StartSec   float64 `json:"startSec"`
	Title      string  `json:"title"`
	SectionKey string  `json:"sectionKey,omitempty"`
	FilePath   string  `json:"filePath,omitempty"`
	Line       int     `json:"line,omitempty"`
}

type Media struct {
	ID          int64   `json:"id"`
	Kind        string  `json:"kind"`
	Title       string  `json:"title"`
	ContentType string  `json:"contentType"`
	Size        int64   `json:"size"`
	Duration    float64 `json:"duration"`
	Status      string  `json:"status"`
	Error       string  `json:"error,omitempty"`
	HeadSHA     string  `json:"headSha"`
	URL         string  `json:"url,omitempty"`
	PosterURL   string  `json:"posterUrl,omitempty"`
	BeforeURL   string  `json:"beforeUrl,omitempty"` // compare: the "before" image; URL is "after"
	Group       string  `json:"group,omitempty"`
	// Transcript: "" (not transcribed), "none" (no speech/audio), "ready" or "failed".
	Transcript      string          `json:"transcript,omitempty"`
	TranscriptError string          `json:"transcriptError,omitempty"`
	CaptionsURL     string          `json:"captionsUrl,omitempty"`
	Diagram         json.RawMessage `json:"diagram,omitempty"`
	Chapters        []Chapter       `json:"chapters"`
	// Stale: files this media points at changed after it was attached.
	Stale      bool     `json:"stale"`
	StaleFiles []string `json:"staleFiles,omitempty"`
	CreatedAt  string   `json:"createdAt"`
}

func (s *Server) loadMedia(ctx context.Context, where string, args ...any) ([]Media, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, kind, title, content_type, size, duration, status, error, head_sha, poster_key, diagram, created_at,
		group_name, before_key, transcript_status, transcript_error
		FROM media WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	out := []Media{}
	for rows.Next() {
		var m Media
		var poster, diagram, before string
		if err := rows.Scan(&m.ID, &m.Kind, &m.Title, &m.ContentType, &m.Size, &m.Duration, &m.Status, &m.Error, &m.HeadSHA, &poster, &diagram, &m.CreatedAt,
			&m.Group, &before, &m.Transcript, &m.TranscriptError); err != nil {
			rows.Close()
			return nil, err
		}
		if m.Kind != "diagram" && m.Status == "ready" {
			m.URL = fmt.Sprintf("/media/%d/file", m.ID)
		}
		if poster != "" {
			m.PosterURL = fmt.Sprintf("/media/%d/poster", m.ID)
		}
		if diagram != "" {
			m.Diagram = json.RawMessage(diagram)
		}
		if before != "" {
			m.BeforeURL = fmt.Sprintf("/media/%d/before", m.ID)
		}
		if m.Transcript == "ready" {
			m.CaptionsURL = fmt.Sprintf("/media/%d/captions.vtt", m.ID)
		}
		m.Chapters = []Chapter{}
		out = append(out, m)
	}
	rows.Close()
	for i := range out {
		crows, err := s.DB.QueryContext(ctx, `SELECT start_sec, title, section_key, file_path, line FROM chapters WHERE media_id=? ORDER BY position`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for crows.Next() {
			var c Chapter
			crows.Scan(&c.StartSec, &c.Title, &c.SectionKey, &c.FilePath, &c.Line)
			out[i].Chapters = append(out[i].Chapters, c)
		}
		crows.Close()
	}
	return out, nil
}

func (s *Server) listMedia(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	ms, err := s.loadMedia(r.Context(), "pr_id=?", p.ID)
	if err != nil {
		return err
	}
	s.markStale(r.Context(), repo, p, ms)
	return ok(w, ms)
}

// markStale flags media whose referenced files changed since it was attached. Media without
// code anchors is checked against the whole PR, since it describes the change as a whole.
func (s *Server) markStale(ctx context.Context, repo Repo, p PR, ms []Media) {
	m, err := s.mirror(repo)
	if err != nil {
		return
	}
	changed := map[string][]string{}
	for i := range ms {
		x := &ms[i]
		if x.HeadSHA == "" || x.HeadSHA == p.HeadSHA {
			continue
		}
		files, ok := changed[x.HeadSHA]
		if !ok {
			files, _ = m.ChangedFiles(ctx, x.HeadSHA, p.HeadSHA)
			changed[x.HeadSHA] = files
		}
		refs := map[string]bool{}
		for _, c := range x.Chapters {
			if c.FilePath != "" {
				refs[c.FilePath] = true
			}
		}
		for _, f := range diagramFiles(x.Diagram) {
			refs[f] = true
		}
		for _, f := range files {
			if len(refs) == 0 || refs[f] {
				x.StaleFiles = append(x.StaleFiles, f)
			}
		}
		x.Stale = len(x.StaleFiles) > 0
	}
}

func diagramFiles(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var d struct {
		Steps []struct {
			FilePath string `json:"filePath"`
		} `json:"steps"`
	}
	json.Unmarshal(raw, &d)
	var out []string
	for _, st := range d.Steps {
		if st.FilePath != "" {
			out = append(out, st.FilePath)
		}
	}
	return out
}

func kindFor(ct, name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case strings.HasPrefix(ct, "video/") || ext == ".mp4" || ext == ".webm" || ext == ".mov" || ext == ".mkv":
		return "video"
	case strings.HasPrefix(ct, "image/") || ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".gif" || ext == ".webp" || ext == ".svg":
		return "image"
	case ct == "text/html" || ext == ".html" || ext == ".htm":
		return "html"
	}
	return ""
}

// uploadMedia streams a multipart upload straight to object storage; nothing is buffered
// on local disk, so there is no size limit beyond the store's own.
func (s *Server) uploadMedia(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	return s.receiveUpload(w, r, p, repo)
}

// uploadRepoMedia is the CI entry point: CI knows the repository, branch or GitHub PR
// number and commit, not the Unbottle PR id. PRs opened on github.com are imported on demand.
func (s *Server) uploadRepoMedia(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.loadRepo(r.Context(), "name=?", r.PathValue("repo"))
	if errors.Is(err, sql.ErrNoRows) {
		return errf(404, "repo not found")
	}
	if err != nil {
		return err
	}
	if err := s.canRead(r.Context(), repo); err != nil {
		return err
	}
	q := r.URL.Query()
	p, err := s.ciPR(r.Context(), repo, q.Get("pr"), q.Get("branch"), q.Get("commit"))
	if err != nil {
		return err
	}
	return s.receiveUpload(w, r, p, repo)
}

func (s *Server) ciPR(ctx context.Context, repo Repo, num, branch, commit string) (PR, error) {
	var id int64
	err := sql.ErrNoRows
	linked := repo.GitHubOwner != "" && s.hasGH(ctx, repo)
	switch {
	case num != "":
		n, perr := strconv.Atoi(num)
		if perr != nil || n <= 0 {
			return PR{}, errf(400, "pr must be a GitHub PR number")
		}
		err = s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, n).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) && linked {
			if gp, gerr := s.ghc(ctx, repo).GetPR(ctx, repo.GitHubOwner, repo.GitHubRepo, n); gerr == nil && gp.Number == n {
				id, err = s.importForCI(ctx, repo, gp)
			}
		}
		if errors.Is(err, sql.ErrNoRows) {
			return PR{}, errf(404, "PR #%d not found in %s", n, repo.Name)
		}
	case branch != "":
		err = s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open' AND head_ref IN (?, ?) ORDER BY updated_at DESC, id DESC LIMIT 1`,
			repo.ID, branch, "refs/heads/"+branch).Scan(&id)
		// PRs imported from GitHub track refs/pull/N/head, so match them by head commit.
		if commit = strings.ToLower(commit); errors.Is(err, sql.ErrNoRows) && shaRe.MatchString(commit) {
			err = s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open' AND head_sha LIKE ? ORDER BY updated_at DESC, id DESC LIMIT 1`,
				repo.ID, commit+"%").Scan(&id)
		}
		if errors.Is(err, sql.ErrNoRows) && linked {
			if prs, gerr := s.ghc(ctx, repo).ListOpenPRs(ctx, repo.GitHubOwner, repo.GitHubRepo); gerr == nil {
				for _, gp := range prs {
					if gp.HeadRef == branch {
						id, err = s.importForCI(ctx, repo, gp)
						break
					}
				}
			}
		}
		if errors.Is(err, sql.ErrNoRows) {
			return PR{}, errf(404, "no open PR for branch %q in %s", branch, repo.Name)
		}
	default:
		return PR{}, errf(400, "pass pr=<GitHub PR number> or branch=<head branch>")
	}
	if err != nil {
		return PR{}, err
	}
	p, _, err := s.loadPR(ctx, id)
	return p, err
}

func (s *Server) importForCI(ctx context.Context, repo Repo, gp gh.PR) (int64, error) {
	if err := s.fetch(ctx, repo); err != nil {
		return 0, err
	}
	id, _, err := s.upsertGitHubPR(ctx, repo, gp)
	if err != nil {
		return 0, err
	}
	if _, err := s.refresh(ctx, id, false); err != nil {
		return 0, err
	}
	s.Events.Publish(Event{Type: "repos"})
	return id, nil
}

// prCommit resolves sha to a full commit belonging to the PR: on the current head's history
// since the merge base, or on a revision pushed earlier. An unknown commit triggers one
// fetch, since CI often finishes before Unbottle has seen the push.
func (s *Server) prCommit(ctx context.Context, p PR, repo Repo, sha string) (string, error) {
	if sha = strings.ToLower(strings.TrimSpace(sha)); !shaRe.MatchString(sha) {
		return "", errf(400, "commit must be a hex SHA")
	}
	m, err := s.mirror(repo)
	if err != nil {
		return "", err
	}
	if !m.HasCommit(ctx, sha) {
		if err := s.fetch(ctx, repo); err != nil {
			slog.Warn("fetch for CI commit", "repo", repo.Name, "err", err)
		} else if _, err := s.refresh(ctx, p.ID, false); err != nil {
			slog.Warn("refresh for CI commit", "pr", p.ID, "err", err)
		}
	}
	full, err := m.ResolveRef(ctx, sha)
	if err != nil {
		return "", errf(422, "commit %s not found in %s", sha, repo.Name)
	}
	type rev struct{ head, base string }
	var revs []rev
	var cur PR
	if cur, _, err = s.loadPR(ctx, p.ID); err == nil {
		revs = append(revs, rev{cur.HeadSHA, cur.MergeBase})
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT head_sha, base_sha FROM revisions WHERE pr_id=? ORDER BY seen_at DESC, rowid DESC`, p.ID)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var v rev
		rows.Scan(&v.head, &v.base)
		revs = append(revs, v)
	}
	rows.Close()
	for _, v := range revs {
		if v.head == "" {
			continue
		}
		if full == v.head || m.IsAncestor(ctx, full, v.head) && (v.base == "" || !m.IsAncestor(ctx, full, v.base)) {
			return full, nil
		}
	}
	return "", errf(422, "commit %s is not part of PR %d (%s)", short(full), p.ID, p.HeadRef)
}

type stored struct {
	key, ct, kind, name string
	size                int64
}

// storePart streams one uploaded file to object storage.
func (s *Server) storePart(ctx context.Context, prID int64, part *multipart.Part) (stored, error) {
	name := path.Base(part.FileName())
	ct := part.Header.Get("Content-Type")
	if ct == "" || ct == "application/octet-stream" {
		ct = mime.TypeByExtension(filepath.Ext(name))
	}
	kind := kindFor(ct, name)
	if kind == "" {
		return stored{}, errf(415, "unsupported file type %q", name)
	}
	key := fmt.Sprintf("prs/%d/%d-%s", prID, time.Now().UnixNano(), safeName(name))
	if err := s.Store.Put(ctx, key, part, -1, ct); err != nil {
		return stored{}, fmt.Errorf("store upload: %w", err)
	}
	info, err := s.Store.Stat(ctx, key)
	if err != nil {
		return stored{}, err
	}
	return stored{key: key, ct: ct, kind: kind, name: name, size: info.Size}, nil
}

func readField(part *multipart.Part, limit int64) string {
	b, _ := io.ReadAll(io.LimitReader(part, limit))
	return strings.TrimSpace(string(b))
}

// receiveUpload stores every file in a multipart body. Fields: title, group (e.g. "playwright
// run 123", shown collapsed in the UI) and commit (the SHA the media was produced for, which
// staleness is measured from). group, commit and title may also be passed as query
// parameters. Fields apply to every file in the request, whatever their order.
func (s *Server) receiveUpload(w http.ResponseWriter, r *http.Request, p PR, repo Repo) error {
	if s.Store == nil {
		return errf(503, "object storage is not configured")
	}
	q := r.URL.Query()
	title, group, head := q.Get("title"), q.Get("group"), p.HeadSHA
	if c := q.Get("commit"); c != "" {
		full, err := s.prCommit(r.Context(), p, repo, c)
		if err != nil {
			return err
		}
		head = full
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return errf(400, "expected multipart/form-data")
	}
	var created []int64
	var videos []int64
	fail := func(err error) error {
		// Objects are left in storage, as with deleteMedia.
		if len(created) > 0 {
			s.DB.Exec(fmt.Sprintf(`DELETE FROM media WHERE id IN (%s)`, placeholders(len(created))), toAny(created)...)
		}
		return err
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(errf(400, "bad upload: %v", err))
		}
		if part.FileName() == "" {
			switch part.FormName() {
			case "title":
				title = readField(part, 1024)
			case "group":
				group = readField(part, 200)
			case "commit":
				full, err := s.prCommit(r.Context(), p, repo, readField(part, 100))
				if err != nil {
					return fail(err)
				}
				head = full
			}
			continue
		}
		st, err := s.storePart(r.Context(), p.ID, part)
		if err != nil {
			return fail(err)
		}
		status := "ready"
		if st.kind == "video" {
			status = "processing"
		}
		res, err := s.DB.ExecContext(r.Context(), `INSERT INTO media(pr_id, kind, title, object_key, content_type, size, status, head_sha) VALUES(?,?,?,?,?,?,?,?)`,
			p.ID, st.kind, strings.TrimSuffix(st.name, filepath.Ext(st.name)), st.key, st.ct, st.size, status, p.HeadSHA)
		if err != nil {
			return fail(err)
		}
		id, _ := res.LastInsertId()
		created = append(created, id)
		if st.kind == "video" {
			videos = append(videos, id)
		}
	}
	if len(created) == 0 {
		return errf(400, "no files in upload")
	}
	in := fmt.Sprintf("id IN (%s)", placeholders(len(created)))
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE media SET head_sha=?, group_name=? WHERE `+in, append([]any{head, group}, toAny(created)...)...); err != nil {
		return fail(err)
	}
	if title != "" {
		if _, err := s.DB.ExecContext(r.Context(), `UPDATE media SET title=? WHERE `+in, append([]any{title}, toAny(created)...)...); err != nil {
			return fail(err)
		}
	}
	for _, id := range videos {
		s.Media.Enqueue(id)
	}
	s.Events.Publish(Event{Type: "media", PR: p.ID})
	ms, err := s.loadMedia(r.Context(), in, toAny(created)...)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, ms)
}

// createCompare builds a before/after image comparison, either from two images already
// attached to the PR (JSON {"before": id, "after": id}) or from two uploaded files
// (multipart parts named "before" and "after", plus optional title, group and commit).
func (s *Server) createCompare(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var before, after stored
	var title, group string
	head := p.HeadSHA
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if s.Store == nil {
			return errf(503, "object storage is not configured")
		}
		mr, err := r.MultipartReader()
		if err != nil {
			return errf(400, "expected multipart/form-data")
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return errf(400, "bad upload: %v", err)
			}
			switch name := part.FormName(); {
			case part.FileName() != "" && (name == "before" || name == "after"):
				st, err := s.storePart(r.Context(), p.ID, part)
				if err != nil {
					return err
				}
				if st.kind != "image" {
					return errf(415, "%s must be an image", name)
				}
				if name == "before" {
					before = st
				} else {
					after = st
				}
			case name == "title":
				title = readField(part, 1024)
			case name == "group":
				group = readField(part, 200)
			case name == "commit":
				if head, err = s.prCommit(r.Context(), p, repo, readField(part, 100)); err != nil {
					return err
				}
			}
		}
	} else {
		var in struct {
			Before int64  `json:"before"`
			After  int64  `json:"after"`
			Title  string `json:"title"`
			Group  string `json:"group"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		title, group = in.Title, in.Group
		for _, x := range []struct {
			id  int64
			dst *stored
		}{{in.Before, &before}, {in.After, &after}} {
			var kind, status string
			err := s.DB.QueryRowContext(r.Context(), `SELECT object_key, content_type, kind, status, size, title, head_sha FROM media WHERE id=? AND pr_id=?`, x.id, p.ID).
				Scan(&x.dst.key, &x.dst.ct, &kind, &status, &x.dst.size, &x.dst.name, &head)
			if errors.Is(err, sql.ErrNoRows) {
				return errf(400, "media %d is not attached to this PR", x.id)
			}
			if err != nil {
				return err
			}
			if kind != "image" || status != "ready" {
				return errf(400, "media %d is not an image", x.id)
			}
		}
		title = firstNonEmpty(title, before.name+" → "+after.name)
	}
	if before.key == "" || after.key == "" {
		return errf(400, "a comparison needs a before and an after image")
	}
	res, err := s.DB.ExecContext(r.Context(), `INSERT INTO media(pr_id, kind, title, object_key, before_key, content_type, size, status, head_sha, group_name) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		p.ID, "compare", firstNonEmpty(title, "Before / after"), after.key, before.key, after.ct, after.size, "ready", head, group)
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	s.Events.Publish(Event{Type: "media", PR: p.ID})
	ms, err := s.loadMedia(r.Context(), "id=?", id)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, ms[0])
}

// OnMediaDone is wired to the processor so the UI refreshes and the GitHub preview updates.
func (s *Server) OnMediaDone(prID, mediaID int64, ok bool) {
	s.Events.Publish(Event{Type: "media", PR: prID})
	if ok {
		if err := s.syncGitHubBody(context.Background(), prID); err != nil {
			slog.Warn("update GitHub body after media", "pr", prID, "err", err)
		}
	}
}

// OnMediaPlayable lets the UI show a video while its transcript is still being made.
func (s *Server) OnMediaPlayable(mediaID int64) {
	var prID int64
	if s.DB.QueryRow(`SELECT pr_id FROM media WHERE id=?`, mediaID).Scan(&prID) == nil {
		s.Events.Publish(Event{Type: "media", PR: prID})
	}
}

func safeName(n string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, n)
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func toAny(ids []int64) []any {
	out := make([]any, len(ids))
	for i, v := range ids {
		out[i] = v
	}
	return out
}

// DiagramStep is one frame of an animated diagram. Each step is a full Mermaid source;
// the viewer morphs between consecutive steps and can jump to the linked code.
type DiagramStep struct {
	Title      string  `json:"title"`
	Caption    string  `json:"caption,omitempty"`
	Source     string  `json:"source"`
	Duration   float64 `json:"duration,omitempty"` // seconds when auto-playing
	SectionKey string  `json:"sectionKey,omitempty"`
	FilePath   string  `json:"filePath,omitempty"`
	Line       int     `json:"line,omitempty"`
}

type diagramIn struct {
	Title string        `json:"title"`
	Steps []DiagramStep `json:"steps"`
}

func (s *Server) createDiagram(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in diagramIn
	if err := decode(r, &in); err != nil {
		return err
	}
	m, err := s.addDiagram(r.Context(), p, in)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, m)
}

func (s *Server) addDiagram(ctx context.Context, p PR, in diagramIn) (Media, error) {
	if len(in.Steps) == 0 {
		return Media{}, errf(400, "a diagram needs at least one step")
	}
	b, _ := json.Marshal(map[string]any{"steps": in.Steps})
	res, err := s.DB.ExecContext(ctx, `INSERT INTO media(pr_id, kind, title, diagram, content_type, head_sha) VALUES(?,?,?,?,?,?)`,
		p.ID, "diagram", firstNonEmpty(in.Title, "Diagram"), string(b), "application/vnd.unbottle.diagram+json", p.HeadSHA)
	if err != nil {
		return Media{}, err
	}
	id, _ := res.LastInsertId()
	s.Events.Publish(Event{Type: "media", PR: p.ID})
	ms, err := s.loadMedia(ctx, "id=?", id)
	if err != nil {
		return Media{}, err
	}
	return ms[0], nil
}

// mediaPR resolves a media item's PR and applies the same access rules as the PR itself.
func (s *Server) mediaPR(r *http.Request, mid int64) (int64, error) {
	return s.mediaPRFor(r.Context(), mid, needsWrite(r))
}

func (s *Server) mediaPRFor(ctx context.Context, mid int64, write bool) (int64, error) {
	var prID int64
	if err := s.DB.QueryRowContext(ctx, `SELECT pr_id FROM media WHERE id=?`, mid).Scan(&prID); err != nil {
		return 0, err
	}
	if _, _, err := s.openPR(ctx, prID, write); err != nil {
		if isHTTP(err, 404) {
			return 0, errf(404, "not found")
		}
		return 0, err
	}
	return prID, nil
}

func (s *Server) updateMedia(w http.ResponseWriter, r *http.Request) error {
	mid, err := pathID(r, "mid")
	if err != nil {
		return err
	}
	prID, err := s.mediaPR(r, mid)
	if err != nil {
		return err
	}
	var in struct {
		Title  *string       `json:"title"`
		Steps  []DiagramStep `json:"steps"`
		Rebase bool          `json:"rebase"` // acknowledge staleness: re-anchor to the current head
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Title != nil {
		s.DB.ExecContext(r.Context(), `UPDATE media SET title=? WHERE id=?`, *in.Title, mid)
	}
	if in.Steps != nil {
		b, _ := json.Marshal(map[string]any{"steps": in.Steps})
		s.DB.ExecContext(r.Context(), `UPDATE media SET diagram=? WHERE id=? AND kind='diagram'`, string(b), mid)
	}
	if in.Rebase {
		s.DB.ExecContext(r.Context(), `UPDATE media SET head_sha=(SELECT head_sha FROM prs WHERE id=?) WHERE id=?`, prID, mid)
	}
	s.Events.Publish(Event{Type: "media", PR: prID})
	ms, err := s.loadMedia(r.Context(), "id=?", mid)
	if err != nil {
		return err
	}
	return ok(w, ms[0])
}

func (s *Server) deleteMedia(w http.ResponseWriter, r *http.Request) error {
	mid, err := pathID(r, "mid")
	if err != nil {
		return err
	}
	prID, err := s.mediaPR(r, mid)
	if err != nil {
		return err
	}
	// Objects are kept in storage for now; a retention job can sweep unreferenced keys later.
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM media WHERE id=?`, mid); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "media", PR: prID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) putChapters(w http.ResponseWriter, r *http.Request) error {
	mid, err := pathID(r, "mid")
	if err != nil {
		return err
	}
	prID, err := s.mediaPR(r, mid)
	if err != nil {
		return err
	}
	var in []Chapter
	if err := decode(r, &in); err != nil {
		return err
	}
	m, err := s.setChapters(r.Context(), prID, mid, in)
	if err != nil {
		return err
	}
	return ok(w, m)
}

func (s *Server) setChapters(ctx context.Context, prID, mid int64, in []Chapter) (Media, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Media{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM chapters WHERE media_id=?`, mid); err != nil {
		return Media{}, err
	}
	for i, c := range in {
		if strings.TrimSpace(c.Title) == "" {
			return Media{}, errf(400, "chapter %d needs a title", i+1)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chapters(media_id, position, start_sec, title, section_key, file_path, line) VALUES(?,?,?,?,?,?,?)`,
			mid, i, c.StartSec, c.Title, c.SectionKey, c.FilePath, c.Line); err != nil {
			return Media{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Media{}, err
	}
	s.Events.Publish(Event{Type: "media", PR: prID})
	ms, err := s.loadMedia(ctx, "id=?", mid)
	if err != nil {
		return Media{}, err
	}
	return ms[0], nil
}

// serveMedia proxies objects from storage with Range support so video seeking works.
// HTML is served with a CSP sandbox, giving it an opaque origin with no access to Unbottle.
func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request) {
	mid, err := pathID(r, "mid")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var key, poster, before, ct, kind string
	if err := s.DB.QueryRowContext(r.Context(), `SELECT object_key, poster_key, before_key, content_type, kind FROM media WHERE id=?`, mid).Scan(&key, &poster, &before, &ct, &kind); err != nil {
		writeErr(w, r, err)
		return
	}
	if _, err := s.mediaPR(r, mid); err != nil {
		writeErr(w, r, err)
		return
	}
	if r.PathValue("variant") == "captions.vtt" {
		s.serveCaptions(w, r, mid)
		return
	}
	if s.Store == nil {
		http.Error(w, "storage not configured", http.StatusServiceUnavailable)
		return
	}
	switch r.PathValue("variant") {
	case "file":
	case "before":
		key = before
		if t := mime.TypeByExtension(filepath.Ext(before)); strings.HasPrefix(t, "image/") {
			ct = t
		}
	case "poster":
		key, ct = poster, "image/jpeg"
	case "preview":
		if poster == "" {
			http.NotFound(w, r)
			return
		}
		key, ct = path.Dir(poster)+"/preview.gif", "image/gif"
	default:
		http.NotFound(w, r)
		return
	}
	if key == "" {
		http.NotFound(w, r)
		return
	}
	obj, info, err := s.Store.Open(r.Context(), key)
	if err != nil {
		http.Error(w, "media not found", http.StatusNotFound)
		return
	}
	defer obj.Close()
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if kind == "html" || strings.Contains(ct, "svg") || strings.Contains(ct, "html") {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'self' data: blob: 'unsafe-inline' 'unsafe-eval'")
	}
	http.ServeContent(w, r, "", info.LastModified, obj)
}
