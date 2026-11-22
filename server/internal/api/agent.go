package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/walkthrough"
)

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
	opts := contextOpts{Generated: r.URL.Query().Get("generated") == "1"}
	if v, err := strconv.Atoi(r.URL.Query().Get("maxHunkLines")); err == nil && v > 0 {
		opts.MaxHunkLines = v
	}
	if r.URL.Query().Get("format") != "markdown" {
		c, err := s.buildContext(r.Context(), p, repo, from, to)
		if err != nil {
			return err
		}
		return ok(w, map[string]any{"pr": c.pr, "range": map[string]string{"from": from, "to": to}, "walkthrough": c.wt, "comments": c.comments, "media": c.media, "status": c.status})
	}
	md, err := s.agentMarkdown(r.Context(), p, repo, from, to, opts)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, err = io.WriteString(w, md)
	return err
}

type contextOpts struct {
	Generated    bool // include generated files' hunks
	MaxHunkLines int  // truncate longer hunks; 0 means the default
}

type prContext struct {
	pr       PR
	diff     *diff.Diff
	wt       walkthrough.Walkthrough
	comments []Comment
	media    []Media
	status   Status
}

func (s *Server) buildContext(ctx context.Context, p PR, repo Repo, from, to string) (prContext, error) {
	c := prContext{pr: p}
	var err error
	if c.diff, err = s.diffFor(ctx, repo, from, to); err != nil {
		return c, err
	}
	a, err := s.authored(ctx, p.ID)
	if err != nil {
		return c, err
	}
	c.wt = walkthrough.Build(c.diff, a)
	if c.comments, err = s.comments(ctx, p.ID, userIDOf(ctx)); err != nil {
		return c, err
	}
	if c.media, err = s.loadMedia(ctx, "pr_id=?", p.ID); err != nil {
		return c, err
	}
	s.markStale(ctx, repo, p, c.media)
	c.status, _ = s.status(ctx, p, repo)
	return c, nil
}

// agentMarkdown renders the context as compact markdown. Each hunk's fence carries its ID
// (```diff id=…) so agents can reference hunks in walkthrough proposals and get_diff_hunks.
func (s *Server) agentMarkdown(ctx context.Context, p PR, repo Repo, from, to string, opts contextOpts) (string, error) {
	c, err := s.buildContext(ctx, p, repo, from, to)
	if err != nil {
		return "", err
	}
	d, wt, cs, ms, st := c.diff, c.wt, c.comments, c.media, c.status
	// Long hunks are truncated so one data file can't swamp an agent's context window.
	maxHunk := opts.MaxHunkLines
	if maxHunk <= 0 {
		maxHunk = 300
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
		if c.RevisionsAgo > 0 {
			fmt.Fprintf(&b, "  - earlier revision %s (%d revision(s) ago), not this one: %s %s: %s\n", short(c.CommitSHA), c.RevisionsAgo, checkWord(c), c.Name, c.Summary)
			continue
		}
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
			fmt.Fprintf(&b, "- [%s] %s (media %d)%s\n", m.Kind, m.Title, m.ID, stale)
			for _, c := range m.Chapters {
				fmt.Fprintf(&b, "  - %s %s → %s\n", clock(c.StartSec), c.Title, firstNonEmpty(loc(c.FilePath, c.Line), c.SectionKey))
			}
		}
		s.writeTranscripts(ctx, &b, ms)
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
			fmt.Fprintf(&b, "- [comment %d] @%s %s: %s\n", c.ID, c.Author, loc(c.FilePath, c.Line), oneLine(c.Body))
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
				if f.Generated && !opts.Generated {
					b.WriteString("(generated; omitted)\n")
				}
			}
			h := d.Hunk(ref.HunkID)
			if h == nil {
				// Files without hunks (binary, pure renames) still have an ID for walkthroughs.
				fmt.Fprintf(&b, "(no textual diff) id=%s\n", ref.HunkID)
				continue
			}
			if f.Generated && !opts.Generated {
				fmt.Fprintf(&b, "- hunk id=%s @@ -%d,%d +%d,%d @@\n", h.ID, h.OldStart, h.OldLines, h.NewStart, h.NewLines)
				continue
			}
			fmt.Fprintf(&b, "```diff id=%s\n@@ -%d,%d +%d,%d @@ %s\n", h.ID, h.OldStart, h.OldLines, h.NewStart, h.NewLines, h.Header)
			announced := map[int32]bool{}
			for i := 0; i < len(h.Lines); i++ {
				if i >= maxHunk {
					fmt.Fprintf(&b, "… %d more lines (use maxHunkLines or get_diff_hunks for the rest)\n", len(h.Lines)-i)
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
				fmt.Fprintf(&b, "%s[comment %d] @%s on line %d: %s\n", prefix, c.ID, c.Author, c.Line, oneLine(c.Body))
			}
		}
	}
	return b.String(), nil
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
