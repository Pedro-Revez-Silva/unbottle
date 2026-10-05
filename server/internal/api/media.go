package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type Chapter struct {
	StartSec   float64 `json:"startSec"`
	Title      string  `json:"title"`
	SectionKey string  `json:"sectionKey,omitempty"`
	FilePath   string  `json:"filePath,omitempty"`
	Line       int     `json:"line,omitempty"`
}

type Media struct {
	ID          int64           `json:"id"`
	Kind        string          `json:"kind"`
	Title       string          `json:"title"`
	ContentType string          `json:"contentType"`
	Size        int64           `json:"size"`
	Duration    float64         `json:"duration"`
	Status      string          `json:"status"`
	Error       string          `json:"error,omitempty"`
	HeadSHA     string          `json:"headSha"`
	URL         string          `json:"url,omitempty"`
	PosterURL   string          `json:"posterUrl,omitempty"`
	Diagram     json.RawMessage `json:"diagram,omitempty"`
	Chapters    []Chapter       `json:"chapters"`
	// Stale: files this media points at changed after it was attached.
	Stale      bool     `json:"stale"`
	StaleFiles []string `json:"staleFiles,omitempty"`
	CreatedAt  string   `json:"createdAt"`
}

func (s *Server) loadMedia(ctx context.Context, where string, args ...any) ([]Media, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, kind, title, content_type, size, duration, status, error, head_sha, poster_key, diagram, created_at
		FROM media WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	out := []Media{}
	for rows.Next() {
		var m Media
		var poster, diagram string
		if err := rows.Scan(&m.ID, &m.Kind, &m.Title, &m.ContentType, &m.Size, &m.Duration, &m.Status, &m.Error, &m.HeadSHA, &poster, &diagram, &m.CreatedAt); err != nil {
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
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if s.Store == nil {
		return errf(503, "object storage is not configured")
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return errf(400, "expected multipart/form-data")
	}
	title := ""
	var created []int64
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errf(400, "bad upload: %v", err)
		}
		if part.FormName() == "title" {
			b, _ := io.ReadAll(io.LimitReader(part, 1024))
			title = strings.TrimSpace(string(b))
			continue
		}
		if part.FileName() == "" {
			continue
		}
		name := path.Base(part.FileName())
		ct := part.Header.Get("Content-Type")
		if ct == "" || ct == "application/octet-stream" {
			ct = mime.TypeByExtension(filepath.Ext(name))
		}
		kind := kindFor(ct, name)
		if kind == "" {
			return errf(415, "unsupported file type %q", name)
		}
		key := fmt.Sprintf("prs/%d/%d-%s", p.ID, time.Now().UnixNano(), safeName(name))
		if err := s.Store.Put(r.Context(), key, part, -1, ct); err != nil {
			return fmt.Errorf("store upload: %w", err)
		}
		info, err := s.Store.Stat(r.Context(), key)
		if err != nil {
			return err
		}
		status := "ready"
		if kind == "video" {
			status = "processing"
		}
		res, err := s.DB.ExecContext(r.Context(), `INSERT INTO media(pr_id, kind, title, object_key, content_type, size, status, head_sha) VALUES(?,?,?,?,?,?,?,?)`,
			p.ID, kind, firstNonEmpty(title, strings.TrimSuffix(name, filepath.Ext(name))), key, ct, info.Size, status, p.HeadSHA)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		created = append(created, id)
		if kind == "video" {
			s.Media.Enqueue(id)
		}
	}
	if len(created) == 0 {
		return errf(400, "no files in upload")
	}
	s.Events.Publish(Event{Type: "media", PR: p.ID})
	ms, err := s.loadMedia(r.Context(), fmt.Sprintf("id IN (%s)", placeholders(len(created))), toAny(created)...)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, ms)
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
	if len(in.Steps) == 0 {
		return errf(400, "a diagram needs at least one step")
	}
	b, _ := json.Marshal(map[string]any{"steps": in.Steps})
	res, err := s.DB.ExecContext(r.Context(), `INSERT INTO media(pr_id, kind, title, diagram, content_type, head_sha) VALUES(?,?,?,?,?,?)`,
		p.ID, "diagram", firstNonEmpty(in.Title, "Diagram"), string(b), "application/vnd.lens.diagram+json", p.HeadSHA)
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

// mediaPR resolves a media item's PR and applies the same access rules as the PR itself.
func (s *Server) mediaPR(r *http.Request, mid int64) (int64, error) {
	var prID int64
	if err := s.DB.QueryRowContext(r.Context(), `SELECT pr_id FROM media WHERE id=?`, mid).Scan(&prID); err != nil {
		return 0, err
	}
	return prID, s.authorizePR(r, prID)
}

func (s *Server) authorizePR(r *http.Request, prID int64) error {
	_, repo, err := s.loadPR(r.Context(), prID)
	if err != nil {
		return err
	}
	if err := s.authorize(r, repo); err != nil {
		if isHTTP(err, 404) {
			return errf(404, "not found")
		}
		return err
	}
	return nil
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
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.Context(), `DELETE FROM chapters WHERE media_id=?`, mid); err != nil {
		return err
	}
	for i, c := range in {
		if strings.TrimSpace(c.Title) == "" {
			return errf(400, "chapter %d needs a title", i+1)
		}
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO chapters(media_id, position, start_sec, title, section_key, file_path, line) VALUES(?,?,?,?,?,?,?)`,
			mid, i, c.StartSec, c.Title, c.SectionKey, c.FilePath, c.Line); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "media", PR: prID})
	ms, err := s.loadMedia(r.Context(), "id=?", mid)
	if err != nil {
		return err
	}
	return ok(w, ms[0])
}

// serveMedia proxies objects from storage with Range support so video seeking works.
// HTML is served with a CSP sandbox, giving it an opaque origin with no access to Lens.
func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request) {
	mid, err := pathID(r, "mid")
	if err != nil {
		writeErr(w, err)
		return
	}
	if s.Store == nil {
		http.Error(w, "storage not configured", http.StatusServiceUnavailable)
		return
	}
	var key, poster, ct, kind string
	if err := s.DB.QueryRowContext(r.Context(), `SELECT object_key, poster_key, content_type, kind FROM media WHERE id=?`, mid).Scan(&key, &poster, &ct, &kind); err != nil {
		writeErr(w, err)
		return
	}
	if _, err := s.mediaPR(r, mid); err != nil {
		writeErr(w, err)
		return
	}
	switch r.PathValue("variant") {
	case "file":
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
	if kind == "html" || strings.Contains(ct, "svg") {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'self' data: blob: 'unsafe-inline' 'unsafe-eval'")
	}
	http.ServeContent(w, r, "", info.LastModified, obj)
}
