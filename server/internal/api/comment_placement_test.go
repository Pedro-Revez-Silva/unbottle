package api

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

func TestEveryPlacedLineHasTheTextItWasWrittenOnAndEveryUnplacedLineChanged(t *testing.T) {
	src := t.TempDir()
	run(t, src, "git", "init", "-q", "-b", "main")
	m, err := gitx.Open(t.TempDir(), "m", src)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(7))
	words := []string{"alpha", "beta", "gamma", "delta", "return x", "}", "", "x := 1", "x  := 1", "\tx := 1", "x := 1 "}
	for round := 0; round < 60; round++ {
		path := fmt.Sprintf("f%d.go", round)
		before := make([]string, 5+rng.Intn(40))
		for i := range before {
			before[i] = words[rng.Intn(len(words))]
		}
		after := append([]string(nil), before...)
		for e := 0; e < 1+rng.Intn(6); e++ {
			i := rng.Intn(len(after) + 1)
			switch rng.Intn(4) {
			case 0:
				after = append(after[:i], append([]string{words[rng.Intn(len(words))]}, after[i:]...)...)
			case 1:
				if i < len(after) {
					after = append(after[:i], after[i+1:]...)
				}
			case 2:
				if i < len(after) {
					after[i] = words[rng.Intn(len(words))]
				}
			case 3:
				if i < len(after) {
					after[i] = after[i] + " "
				}
			}
		}
		write := func(lines []string) string {
			os.WriteFile(filepath.Join(src, path), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
			run(t, src, "git", "add", "-A")
			run(t, src, "git", "commit", "-qm", "c", "--allow-empty")
			return run(t, src, "git", "rev-parse", "HEAD")
		}
		a := write(before)
		h := write(after)
		if err := m.Fetch(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := m.Diff(context.Background(), a, h, &out); err != nil {
			t.Fatal(err)
		}
		d, err := diff.Parse(&out)
		if err != nil {
			t.Fatal(err)
		}
		for line := 1; line <= len(before); line++ {
			got := mapLine(d, path, line)
			if got.reason == "" {
				if got.path != path || got.line < 1 || got.line > len(after) || after[got.line-1] != before[line-1] {
					t.Fatalf("round %d: line %d %q placed at %s:%d, whose text is not the same\nbefore %q\nafter %q", round, line, before[line-1], got.path, got.line, before, after)
				}
				continue
			}
			if got.reason != placeChanged || !removedInDiff(d, path, line) {
				t.Fatalf("round %d: line %d not placed (%s) although the diff leaves it alone", round, line, got.reason)
			}
		}
	}
}

func removedInDiff(d *diff.Diff, path string, line int) bool {
	for _, f := range d.Files {
		if f.Path != path {
			continue
		}
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				if l.Kind == "-" && l.Old == line {
					return true
				}
			}
		}
	}
	return false
}

func TestAWhitespaceOnlyChangeOnTheCommentedLineIsNotPlaced(t *testing.T) {
	f := newSyncFixture(t)
	written := f.head
	c := f.lineComment(f.rev, "a.go", 4, "RIGHT", "On y.", written)
	f.pushAndRefresh("package a\n\nvar x = 1\nvar y  = 2\n\nfunc A() {}\n")
	p := f.placementOf(c.ID)
	if p == nil || p.Reason != placeChanged || p.Line != 0 || p.WrittenText == nil || *p.WrittenText != "var y = 2" {
		t.Fatalf("placement: %+v", p)
	}
}

func TestAnEarlierCommentIsPlacedOnItsOwnTextOrNotAtAll(t *testing.T) {
	t.Run("same hunk shifted", func(t *testing.T) {
		f := newSyncFixture(t)
		c := f.lineComment(f.rev, "a.go", 4, "RIGHT", "On y.", f.head)
		head := f.pushAndRefresh("package a\n// moved down\n\nvar x = 1\nvar y = 2\n\nfunc A() {}\n")
		f.expectPlaced(c.ID, head, "a.go", 5, "var y = 2")
	})
	t.Run("hunk changed", func(t *testing.T) {
		f := newSyncFixture(t)
		c := f.lineComment(f.rev, "a.go", 4, "RIGHT", "On y.", f.head)
		head := f.pushAndRefresh(insertedAbove)
		f.expectPlaced(c.ID, head, "a.go", 5, "var y = 2")
	})
	t.Run("its line changed", func(t *testing.T) {
		f := newSyncFixture(t)
		c := f.lineComment(f.rev, "a.go", 4, "RIGHT", "On y.", f.head)
		f.pushAndRefresh("package a\n\nvar x = 1\nvar y = 3\n\nfunc A() {}\n")
		p := f.placementOf(c.ID)
		if p == nil || p.Reason != placeChanged || p.Line != 0 || p.Side != "" || p.WrittenText == nil || *p.WrittenText != "var y = 2" {
			t.Fatalf("placement: %+v", p)
		}
	})
}

func TestACommentOnTheShownRevisionIsReturnedAsBefore(t *testing.T) {
	f := newSyncFixture(t)
	c := f.lineComment(f.rev, "a.go", 4, "RIGHT", "On the head.", f.head)
	reply := f.reply(f.author, c.ID, "Answered.")
	var raw []map[string]any
	if code := f.rev.do("GET", f.base+"/comments", nil, &raw); code != 200 {
		t.Fatalf("list: %d", code)
	}
	for _, r := range raw {
		if _, ok := r["placement"]; ok {
			t.Fatalf("a comment on the shown revision has a placement: %v", r)
		}
	}
	moved := f.pushAndRefresh(insertedAbove)
	later := f.lineComment(f.rev, "a.go", 5, "RIGHT", "On the new head.", moved)
	if f.placementOf(later.ID) != nil || f.placementOf(reply.ID) != nil {
		t.Fatal("a comment on the head, or a reply, has a placement")
	}
	if f.placementOf(c.ID) == nil {
		t.Fatal("the earlier comment has no placement")
	}
}

func TestPlacementFollowsARenameAndReportsADeletedFileAndTheLeftSide(t *testing.T) {
	f := newSyncFixture(t)
	written := f.head
	onY := f.lineComment(f.rev, "a.go", 4, "RIGHT", "On y.", written)
	left := f.lineComment(f.rev, "a.go", 1, "LEFT", "On the old side.", written)
	run(t, f.src, "git", "mv", "a.go", "c.go")
	run(t, f.src, "git", "commit", "-qm", "rename")
	head := f.refreshTo()
	f.expectPlaced(onY.ID, head, "c.go", 4, "var y = 2")
	if p := f.placementOf(left.ID); p == nil || p.Reason != placeLeftSide || p.Line != 0 {
		t.Fatalf("left-side placement: %+v", p)
	}

	g := newSyncFixture(t)
	gone := g.lineComment(g.rev, "a.go", 3, "RIGHT", "On x.", g.head)
	run(t, g.src, "git", "rm", "-q", "a.go")
	run(t, g.src, "git", "commit", "-qm", "remove")
	g.refreshTo()
	if p := g.placementOf(gone.ID); p == nil || p.Reason != placeFileGone || p.WrittenText == nil || *p.WrittenText != "var x = 1" {
		t.Fatalf("deleted-file placement: %+v", p)
	}
}

func TestAnUnreadableRevisionMarksOnlyItsOwnComment(t *testing.T) {
	f := newSyncFixture(t)
	readable := f.lineComment(f.rev, "a.go", 4, "RIGHT", "Readable.", f.head)
	lost := f.lineComment(f.rev, "a.go", 3, "RIGHT", "Its commit is gone.", f.head)
	if _, err := f.srv.DB.Exec(`UPDATE comments SET commit_sha=? WHERE id=?`, strings.Repeat("ab", 20), lost.ID); err != nil {
		t.Fatal(err)
	}
	head := f.pushAndRefresh(insertedAbove)
	if p := f.placementOf(lost.ID); p == nil || p.Reason != placeUnavailable {
		t.Fatalf("unreadable placement: %+v", p)
	}
	f.expectPlaced(readable.ID, head, "a.go", 5, "var y = 2")
}

func TestPlacementDoesAtMostSixteenNewPiecesOfGitWorkPerRequest(t *testing.T) {
	f := newSyncFixture(t)
	var ids []int64
	content := []string{"package a", "", "var x = 1", "var y = 2", "", "func A() {}"}
	for i := 0; i < placementBudget+2; i++ {
		ids = append(ids, f.lineComment(f.rev, "a.go", 4, "RIGHT", fmt.Sprintf("Round %d.", i), f.currentHead()).ID)
		content = append([]string{fmt.Sprintf("// %d", i)}, content...)
		f.pushAndRefresh(strings.Join(content, "\n") + "\n")
	}
	counts := func() (placed, notPlaced, texts int) {
		all := f.placements()
		for _, id := range ids {
			p := all[id]
			switch {
			case p == nil:
				t.Fatalf("comment %d has no placement", id)
			case p.Reason == placeNotPlaced:
				notPlaced++
			case p.Reason == "" && p.Line > 0:
				placed++
				if p.WrittenText != nil {
					texts++
				}
			default:
				t.Fatalf("comment %d: %+v", id, p)
			}
		}
		return
	}
	placed, notPlaced, texts := counts()
	if placed+notPlaced != len(ids) || notPlaced == 0 || placed == 0 {
		t.Fatalf("first read: %d placed, %d not placed", placed, notPlaced)
	}
	for i := 0; i < 4 && notPlaced > 0; i++ {
		placed, notPlaced, texts = counts()
	}
	if notPlaced != 0 || placed != len(ids) || texts == 0 {
		t.Fatalf("after reading again: %d placed, %d not placed, %d texts", placed, notPlaced, texts)
	}
}

func TestAPathThatIsNotValidUTF8IsNeverPlaced(t *testing.T) {
	f := newSyncFixture(t)
	raw := filepath.Join(f.src, "raw\xff.go")
	write := func(content string) {
		os.WriteFile(raw, []byte(content+"\n"), 0o644)
		run(t, f.src, "git", "add", "-A")
		run(t, f.src, "git", "commit", "-qm", content)
	}
	write("original line")
	written := f.refreshTo()
	c := f.lineComment(f.rev, "raw\ufffd.go", 1, "RIGHT", "Review the original.", written)
	write("replacement line")
	f.refreshTo()
	if p := f.placementOf(c.ID); p == nil || p.Reason != placeUnavailable || p.Line != 0 {
		t.Fatalf("placement: %+v", p)
	}
}

func TestARenameOntoAPathThatIsNotValidUTF8IsNeverPlaced(t *testing.T) {
	f := newSyncFixture(t)
	os.WriteFile(filepath.Join(f.src, "raw\xfe.txt"), []byte("an unrelated line in a different file\n"), 0o644)
	os.WriteFile(filepath.Join(f.src, "source.txt"), []byte("the original reviewed line\n"), 0o644)
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "two files")
	written := f.refreshTo()
	c := f.lineComment(f.rev, "source.txt", 1, "RIGHT", "Keep this anchor on the source line.", written)
	os.Rename(filepath.Join(f.src, "source.txt"), filepath.Join(f.src, "raw\xff.txt"))
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "rename onto a raw byte")
	f.refreshTo()
	if p := f.placementOf(c.ID); p == nil || p.Reason != placeUnavailable || p.Line != 0 || p.Path != "" {
		t.Fatalf("placement: %+v", p)
	}
}

func TestAChangedLineInARenamedFileNamesTheFileOnScreen(t *testing.T) {
	f := newSyncFixture(t)
	c := f.lineComment(f.rev, "a.go", 4, "RIGHT", "On y.", f.head)
	run(t, f.src, "git", "mv", "a.go", "c.go")
	os.WriteFile(filepath.Join(f.src, "c.go"), []byte("package a\n\nvar x = 1\nvar y = 3\n\nfunc A() {}\n"), 0o644)
	run(t, f.src, "git", "commit", "-qam", "rename and change")
	head := f.refreshTo()
	if p := f.placementOf(c.ID); p == nil || p.Reason != placeChanged || p.Path != "c.go" || p.Line != 0 || p.Revision != head {
		t.Fatalf("placement: %+v", p)
	}
}

func (f *syncFixture) lineComment(c client, path string, line int, side, body, head string) Comment {
	f.t.Helper()
	var out Comment
	if code := c.do("POST", f.base+"/comments", map[string]any{"body": body, "filePath": path, "line": line, "side": side, "expectedHeadSha": head}, &out); code != 201 {
		f.t.Fatalf("line comment: %d", code)
	}
	return out
}

func (f *syncFixture) reply(c client, parent int64, body string) Comment {
	f.t.Helper()
	var out Comment
	if code := c.do("POST", f.base+"/comments", map[string]any{"body": body, "parentId": parent}, &out); code != 201 {
		f.t.Fatalf("reply: %d", code)
	}
	return out
}

func (f *syncFixture) currentHead() string {
	f.t.Helper()
	var p PR
	f.author.do("GET", f.base, nil, &p)
	return p.HeadSHA
}

func (f *syncFixture) refreshTo() string {
	f.t.Helper()
	head := run(f.t, f.src, "git", "rev-parse", "HEAD")
	f.fake.SetHead(head)
	if code := f.author.do("POST", f.base+"/refresh", nil, nil); code != 200 {
		f.t.Fatalf("refresh: %d", code)
	}
	if got := f.currentHead(); got != head {
		f.t.Fatalf("the PR did not move to %s: %s", head, got)
	}
	return head
}

func (f *syncFixture) placements() map[int64]*Placement {
	f.t.Helper()
	var cs []Comment
	if code := f.rev.do("GET", f.base+"/comments", nil, &cs); code != 200 {
		f.t.Fatalf("list comments: %d", code)
	}
	out := map[int64]*Placement{}
	for _, c := range cs {
		out[c.ID] = c.Placement
	}
	return out
}

func (f *syncFixture) placementOf(id int64) *Placement {
	f.t.Helper()
	var cs []Comment
	if code := f.rev.do("GET", f.base+"/comments", nil, &cs); code != 200 {
		f.t.Fatalf("list comments: %d", code)
	}
	for _, c := range cs {
		if c.ID == id {
			return c.Placement
		}
	}
	f.t.Fatalf("comment %d is missing from the list", id)
	return nil
}

func (f *syncFixture) expectPlaced(id int64, head, path string, line int, text string) {
	f.t.Helper()
	p := f.placementOf(id)
	if p == nil || p.Reason != "" || p.Revision != head || p.Path != path || p.Line != line || p.Side != "RIGHT" || p.WrittenText == nil || *p.WrittenText != text {
		f.t.Fatalf("placement of %d: %+v, want %s:%d on %s with text %q", id, p, path, line, head, text)
	}
	lines, err := f.headLines(head, path)
	if err != nil {
		f.t.Fatal(err)
	}
	if shown := lines[line-1]; shown != text {
		f.t.Fatalf("%s:%d at %s is %q, not %q", path, line, head, shown, text)
	}
}

func (f *syncFixture) headLines(rev, path string) ([]string, error) {
	_, repo, err := f.srv.loadPR(context.Background(), f.pr.ID)
	if err != nil {
		return nil, err
	}
	m, err := f.srv.mirror(repo)
	if err != nil {
		return nil, err
	}
	return m.FileLines(context.Background(), rev, path, 1, 1<<30)
}
