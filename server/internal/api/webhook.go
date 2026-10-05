package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/lens/server/internal/diff"
	"github.com/Pedro-Revez-Silva/lens/server/internal/walkthrough"
)

// webhook keeps Lens in sync with GitHub: pushes refresh PR heads, and PRs/comments
// opened on github.com flow in. Deliveries are deduplicated by GitHub's delivery ID.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 25<<20))
	if err != nil {
		return err
	}
	if s.WebhookSecret == "" {
		return errf(503, "webhooks disabled: LENS_WEBHOOK_SECRET not set")
	}
	mac := hmac.New(sha256.New, []byte(s.WebhookSecret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(r.Header.Get("X-Hub-Signature-256"))) {
		return errf(401, "bad signature")
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if delivery != "" {
		res, err := s.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO webhook_deliveries(id) VALUES(?)`, delivery)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ok(w, map[string]string{"status": "duplicate"})
		}
	}
	var ev struct {
		Action     string `json:"action"`
		Repository struct {
			Name  string `json:"name"`
			Owner struct {
				Login string `json:"login"`
			} `json:"owner"`
		} `json:"repository"`
		PullRequest *struct {
			Number int `json:"number"`
		} `json:"pull_request"`
		Issue *struct {
			Number      int       `json:"number"`
			PullRequest *struct{} `json:"pull_request"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return errf(400, "invalid payload")
	}
	repo, err := s.loadRepo(r.Context(), "github_owner=? COLLATE NOCASE AND github_repo=? COLLATE NOCASE", ev.Repository.Owner.Login, ev.Repository.Name)
	if err != nil {
		return ok(w, map[string]string{"status": "ignored: repo not registered"})
	}
	kind := r.Header.Get("X-GitHub-Event")
	// Respond quickly; GitHub times out after 10s and fetches can take longer.
	go s.handleEvent(context.Background(), repo, kind, ev.PullRequest, ev.Issue)
	return writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued", "event": kind})
}

func (s *Server) handleEvent(ctx context.Context, repo Repo, kind string, pr *struct {
	Number int `json:"number"`
}, issue *struct {
	Number      int       `json:"number"`
	PullRequest *struct{} `json:"pull_request"`
}) {
	log := slog.With("repo", repo.Name, "event", kind)
	switch kind {
	case "push":
		if err := s.fetch(ctx, repo); err != nil {
			log.Error("fetch", "err", err)
			return
		}
		rows, err := s.DB.QueryContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
		if err != nil {
			return
		}
		var ids []int64
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			if _, err := s.refresh(ctx, id, false); err != nil {
				log.Warn("refresh", "pr", id, "err", err)
			}
		}
	case "pull_request":
		if pr == nil || !s.hasGH(ctx, repo) {
			return
		}
		gp, err := s.ghc(ctx, repo).GetPR(ctx, repo.GitHubOwner, repo.GitHubRepo, pr.Number)
		if err != nil {
			log.Error("get PR", "err", err)
			return
		}
		if err := s.fetch(ctx, repo); err != nil {
			log.Error("fetch", "err", err)
			return
		}
		id, _, err := s.upsertGitHubPR(ctx, repo, gp)
		if err != nil {
			log.Error("upsert PR", "err", err)
			return
		}
		s.refresh(ctx, id, false)
		s.Events.Publish(Event{Type: "pr", PR: id})
	case "check_run", "check_suite", "status":
		s.checks.invalidate("")
		rows, err := s.DB.QueryContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
		if err != nil {
			return
		}
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			s.Events.Publish(Event{Type: "status", PR: id})
		}
		rows.Close()
	case "pull_request_review_comment", "issue_comment", "pull_request_review", "pull_request_review_thread":
		n := 0
		if pr != nil {
			n = pr.Number
		} else if issue != nil && issue.PullRequest != nil {
			n = issue.Number
		}
		if n == 0 {
			return
		}
		var id int64
		if err := s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, n).Scan(&id); err != nil {
			return
		}
		p, _, err := s.loadPR(ctx, id)
		if err != nil {
			return
		}
		if _, err := s.pullComments(ctx, p, repo); err != nil {
			log.Error("pull comments", "err", err)
		}
		if kind == "pull_request_review" {
			if _, err := s.pullReviews(ctx, p, repo); err != nil {
				log.Error("pull reviews", "err", err)
			}
		}
	}
}

// agentContext is the one-call bundle for agents: metadata, walkthrough order, the diff in
// that order, open comments and media. format=markdown returns a compact text rendering.
func (s *Server) agentContext(w http.ResponseWriter, r *http.Request) error {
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
	wt := walkthrough.Build(d, a)
	cs, err := s.comments(r.Context(), p.ID, s.user(r))
	if err != nil {
		return err
	}
	ms, err := s.loadMedia(r.Context(), "pr_id=?", p.ID)
	if err != nil {
		return err
	}
	s.markStale(r.Context(), repo, p, ms)
	skipGenerated := r.URL.Query().Get("generated") != "1"
	// Long hunks are truncated so one data file can't swamp an agent's context window.
	maxHunk := 300
	if v, err := strconv.Atoi(r.URL.Query().Get("maxHunkLines")); err == nil && v > 0 {
		maxHunk = v
	}

	st, _ := s.status(r.Context(), p, repo)
	if r.URL.Query().Get("format") != "markdown" {
		return ok(w, map[string]any{"pr": p, "range": map[string]string{"from": from, "to": to}, "walkthrough": wt, "comments": cs, "media": ms, "status": st})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\nPR %d in %s · %s → %s · %s..%s · +%d −%d\n", p.Title, p.ID, p.Repo, p.HeadRef, p.BaseRef, short(from), short(to), d.Adds, d.Dels)
	if p.GitHubURL != "" {
		fmt.Fprintf(&b, "GitHub: %s\n", p.GitHubURL)
	}
	if strings.TrimSpace(p.Body) != "" {
		fmt.Fprintf(&b, "\n%s\n", strings.TrimSpace(p.Body))
	}
	b.WriteString("\n## Status\n")
	for _, rv := range st.Reviewers {
		stale := ""
		if rv.Stale {
			stale = " (on an older push)"
		}
		fmt.Fprintf(&b, "- @%s: %s%s\n", rv.User, strings.ToLower(strings.ReplaceAll(rv.State, "_", " ")), stale)
	}
	if st.Summary.Total > 0 {
		fmt.Fprintf(&b, "- Checks: %d passed, %d failed, %d pending\n", st.Summary.Passed, st.Summary.Failed, st.Summary.Pending)
	}
	for _, c := range st.Checks {
		if c.Status == "completed" && c.Conclusion != "success" && c.Conclusion != "neutral" && c.Conclusion != "skipped" {
			fmt.Fprintf(&b, "  - FAILED %s: %s %s\n", c.Name, c.Summary, c.URL)
			for _, a := range c.Annotations {
				fmt.Fprintf(&b, "    - %s:%d %s\n", a.Path, a.StartLine, oneLine(firstNonEmpty(a.Title+": "+a.Message, a.Message)))
			}
		}
	}
	for _, bl := range st.Blockers {
		fmt.Fprintf(&b, "- Blocker: %s\n", bl)
	}
	if len(ms) > 0 {
		b.WriteString("\n## Media\n")
		for _, m := range ms {
			stale := ""
			if m.Stale {
				stale = " (stale: code changed since attached)"
			}
			if m.Group != "" {
				stale = " (" + m.Group + ")" + stale
			}
			fmt.Fprintf(&b, "- [%s] %s%s\n", m.Kind, m.Title, stale)
			for _, c := range m.Chapters {
				fmt.Fprintf(&b, "  - %s %s → %s\n", clock(c.StartSec), c.Title, firstNonEmpty(loc(c.FilePath, c.Line), c.SectionKey))
			}
		}
		s.writeTranscripts(r.Context(), &b, ms)
	}
	open := map[string][]Comment{}
	var general []Comment
	for _, c := range cs {
		if c.Resolved || c.Pending {
			continue
		}
		if c.HunkID != "" && d.Hunk(c.HunkID) != nil {
			open[c.HunkID] = append(open[c.HunkID], c)
		} else {
			general = append(general, c)
		}
	}
	if len(general) > 0 {
		b.WriteString("\n## Unresolved comments\n")
		for _, c := range general {
			fmt.Fprintf(&b, "- @%s %s: %s\n", c.Author, loc(c.FilePath, c.Line), oneLine(c.Body))
		}
	}
	moves := map[int32]*diff.Move{}
	if len(d.Moves) > 0 {
		b.WriteString("\n## Moved code\n")
		for _, m := range d.Moves {
			moves[int32(m.ID)] = m
			fmt.Fprintf(&b, "- %s:%d-%d → %s:%d-%d (%s)\n", m.From.Path, m.From.Start, m.From.End, m.To.Path, m.To.Start, m.To.End, moveKind(m))
		}
	}
	for i, sec := range wt.Sections {
		fmt.Fprintf(&b, "\n## %d. %s\n", i+1, sec.Title)
		if sec.Body != "" {
			fmt.Fprintf(&b, "%s\n", sec.Body)
		}
		lastFile := ""
		for _, ref := range sec.Hunks {
			f := d.File(ref.File)
			if f == nil {
				continue
			}
			if ref.File != lastFile {
				fmt.Fprintf(&b, "\n### %s (%s, +%d −%d)\n", f.Path, f.Status, f.Adds, f.Dels)
				lastFile = ref.File
				if f.Generated && skipGenerated {
					b.WriteString("(generated; omitted)\n")
				}
			}
			if f.Generated && skipGenerated {
				continue
			}
			h := d.Hunk(ref.HunkID)
			if h == nil {
				continue
			}
			fmt.Fprintf(&b, "```diff\n@@ -%d,%d +%d,%d @@ %s\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines, h.Header)
			announced := map[int32]bool{}
			for i := 0; i < len(h.Lines); i++ {
				if i >= maxHunk {
					fmt.Fprintf(&b, "… %d more lines (use maxHunkLines to raise the limit)\n", len(h.Lines)-i)
					break
				}
				l := h.Lines[i]
				if m := moves[l.Move]; m != nil {
					// Exact moves show their code once, at the destination.
					if l.Kind == "-" && m.Exact {
						n := 1
						for i+n < len(h.Lines) && h.Lines[i+n].Move == l.Move {
							n++
						}
						fmt.Fprintf(&b, "… %d lines moved to %s:%d (%s)\n", n, m.To.Path, m.To.Start, moveKind(m))
						i += n - 1
						continue
					}
					if !announced[l.Move] {
						announced[l.Move] = true
						if l.Kind == "-" {
							fmt.Fprintf(&b, "… lines %d-%d moved to %s:%d (%s):\n", m.From.Start, m.From.End, m.To.Path, m.To.Start, moveKind(m))
						} else {
							fmt.Fprintf(&b, "… lines %d-%d moved from %s:%d-%d (%s):\n", m.To.Start, m.To.End, m.From.Path, m.From.Start, m.From.End, moveKind(m))
						}
					}
				}
				b.WriteString(l.Kind)
				b.WriteString(l.Text)
				b.WriteByte('\n')
			}
			b.WriteString("```\n")
			for _, c := range open[h.ID] {
				prefix := "> "
				if c.ParentID > 0 {
					prefix = ">   ↳ "
				}
				fmt.Fprintf(&b, "%s@%s on line %d: %s\n", prefix, c.Author, c.Line, oneLine(c.Body))
			}
		}
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, err = io.WriteString(w, b.String())
	return err
}

func moveKind(m *diff.Move) string {
	switch {
	case m.Reindent:
		return "reindented"
	case m.Exact:
		return "unchanged"
	}
	return "edited"
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func clock(sec float64) string {
	t := int(sec)
	return fmt.Sprintf("%d:%02d", t/60, t%60)
}

func loc(path string, line int) string {
	if path == "" {
		return ""
	}
	if line > 0 {
		return fmt.Sprintf("%s:%d", path, line)
	}
	return path
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}
