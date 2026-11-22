package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"sort"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Suggestion is a ```suggestion block in a line comment: replacement text for the
// commented line (or range), applied by the PR author as a commit.
type Suggestion struct {
	Index int    `json:"index"`
	Text  string `json:"text"`
}

func parseSuggestions(body string) []Suggestion {
	var out []Suggestion
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(t, "```suggestion") || strings.TrimSpace(strings.TrimPrefix(t, "```suggestion")) != "" {
			continue
		}
		fence := lines[i][:strings.Index(lines[i], "```")+3]
		var b []string
		j := i + 1
		for ; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == strings.TrimSpace(fence) {
				break
			}
			b = append(b, lines[j])
		}
		if j == len(lines) {
			break // unterminated block: not a valid suggestion
		}
		out = append(out, Suggestion{Index: len(out), Text: strings.Join(b, "\n")})
		i = j
	}
	return out
}

type suggestionEdit struct {
	commentID int64
	path      string
	start     int // 1-based, inclusive, in the head version
	end       int
	text      string
}

type suggestionRef struct {
	CommentID int64 `json:"commentId"`
	Index     int   `json:"index"`
}

func (s *Server) applySuggestions(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if err := s.refuseForChangeReview(r.Context(), p, "suggestions can't be committed to a review; save the edits to the change, then update the review"); err != nil {
		return err
	}
	var in struct {
		Items   []suggestionRef `json:"items"`
		Message string          `json:"message"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	sha, err := s.applySuggestionsFor(r.Context(), p, repo, in.Items, in.Message)
	if err != nil {
		return err
	}
	return ok(w, map[string]string{"sha": sha})
}

// applySuggestionsFor commits one or more suggestions as a single commit on the PR branch,
// as the caller. Only the PR's author (or someone with write access) can apply, and only
// against the current head; overlapping suggestions are rejected.
func (s *Server) applySuggestionsFor(ctx context.Context, p PR, repo Repo, items []suggestionRef, message string) (string, error) {
	if len(items) == 0 {
		return "", errf(400, "nothing to apply")
	}
	c := s.ghc(ctx, repo)
	if c == nil || p.GitHubNumber == 0 {
		return "", errf(400, "open the PR on GitHub first")
	}
	if strings.HasPrefix(p.HeadRef, "refs/pull/") {
		return "", errf(409, "can't push to this PR's branch (it comes from a fork)")
	}
	var edits []suggestionEdit
	authors := map[string]bool{}
	for _, it := range items {
		// Another person's draft doesn't exist for the caller; a deleted comment has no
		// suggestion left to apply.
		cm, err := s.visibleComment(ctx, it.CommentID)
		var prID int64
		s.DB.QueryRowContext(ctx, `SELECT pr_id FROM comments WHERE id=?`, it.CommentID).Scan(&prID)
		if err != nil || prID != p.ID || cm.Deleted {
			return "", errf(404, "comment %d not found", it.CommentID)
		}
		if cm.AppliedSHA != "" {
			return "", errf(409, "suggestion in comment %d was already applied", it.CommentID)
		}
		if it.Index < 0 || it.Index >= len(cm.Suggestions) {
			return "", errf(400, "comment %d has no suggestion #%d", it.CommentID, it.Index)
		}
		if cm.Side == "LEFT" {
			return "", errf(400, "suggestions on deleted lines can't be applied")
		}
		if cm.CommitSHA != p.HeadSHA {
			return "", errf(409, "the suggestion in comment %d was made on an older push; it may no longer fit", it.CommentID)
		}
		edits = append(edits, suggestionEdit{commentID: cm.ID, path: cm.FilePath, start: cm.Line, end: cm.Line, text: cm.Suggestions[it.Index].Text})
		authors[cm.Author] = true
	}
	files, err := s.applyEdits(ctx, repo, p.HeadSHA, edits)
	if err != nil {
		return "", err
	}
	msg := message
	if msg == "" {
		msg = "Apply suggestion"
		if len(edits) > 1 {
			msg = fmt.Sprintf("Apply %d suggestions", len(edits))
		}
		msg += " from code review"
	}
	var trailers []string
	for a := range authors {
		trailers = append(trailers, "Co-authored-by: "+a+" <"+a+"@users.noreply.github.com>")
	}
	sort.Strings(trailers)
	msg += "\n\n" + strings.Join(trailers, "\n")
	sha, err := c.CommitFiles(ctx, repo.GitHubOwner, repo.GitHubRepo, p.HeadRef, p.HeadSHA, msg, files)
	if err != nil {
		if strings.Contains(err.Error(), "moved") {
			return "", errf(409, "%v", err)
		}
		return "", errf(502, "GitHub: %v", err)
	}
	for _, e := range edits {
		s.DB.ExecContext(ctx, `UPDATE comments SET applied_sha=?, resolved=1 WHERE id=?`, sha, e.commentID)
	}
	if _, err := s.refresh(ctx, p.ID, true); err != nil {
		return "", err
	}
	s.Events.Publish(Event{Type: "comments", PR: p.ID})
	return sha, nil
}

// applyEdits returns new file contents with all edits applied, reading from the mirror.
func (s *Server) applyEdits(ctx context.Context, repo Repo, head string, edits []suggestionEdit) ([]gh.FileChange, error) {
	m, err := s.mirror(repo)
	if err != nil {
		return nil, err
	}
	byFile := map[string][]suggestionEdit{}
	for _, e := range edits {
		byFile[e.path] = append(byFile[e.path], e)
	}
	var out []gh.FileChange
	for path, es := range byFile {
		content, mode, err := blobAt(ctx, m.Dir, head, path)
		if err != nil {
			return nil, errf(409, "can't read %s at the PR head: %v", path, err)
		}
		trailingNL := strings.HasSuffix(content, "\n")
		lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
		// Apply bottom-up so earlier line numbers stay valid; reject overlaps.
		sort.Slice(es, func(i, j int) bool { return es[i].start > es[j].start })
		for i, e := range es {
			if e.start < 1 || e.end > len(lines) {
				return nil, errf(409, "suggestion for %s:%d no longer fits the file", path, e.start)
			}
			if i > 0 && e.end >= es[i-1].start {
				return nil, errf(409, "suggestions overlap at %s:%d; apply them one at a time", path, e.start)
			}
			repl := []string{}
			if e.text != "" {
				repl = strings.Split(e.text, "\n")
			}
			lines = append(lines[:e.start-1], append(repl, lines[e.end:]...)...)
		}
		nc := strings.Join(lines, "\n")
		if trailingNL {
			nc += "\n"
		}
		out = append(out, gh.FileChange{Path: path, Content: nc, Mode: mode})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func blobAt(ctx context.Context, gitDir, rev, path string) (string, string, error) {
	ls, err := exec.CommandContext(ctx, "git", "-C", gitDir, "ls-tree", rev, "--", path).Output()
	if err != nil || len(ls) == 0 {
		return "", "", fmt.Errorf("not found")
	}
	mode := strings.Fields(string(ls))[0]
	if mode != "100644" && mode != "100755" {
		return "", "", fmt.Errorf("not a regular file")
	}
	out, err := exec.CommandContext(ctx, "git", "-C", gitDir, "show", rev+":"+path).Output()
	if err != nil {
		return "", "", err
	}
	if bytes.IndexByte(out, 0) >= 0 {
		return "", "", fmt.Errorf("binary file")
	}
	return string(out), mode, nil
}
