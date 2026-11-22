package api

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

type diffFileT struct {
	Path    string      `json:"path"`
	OldPath string      `json:"oldPath"`
	Status  string      `json:"status"`
	Binary  bool        `json:"binary"`
	Adds    int         `json:"adds"`
	Dels    int         `json:"dels"`
	Hunks   []diff.Hunk `json:"hunks"`
}

type diffT struct {
	From  string      `json:"from"`
	To    string      `json:"to"`
	Adds  int         `json:"adds"`
	Dels  int         `json:"dels"`
	Lines int         `json:"lines"`
	Files []diffFileT `json:"files"`
}

func hunkText(h diff.Hunk) string {
	var b strings.Builder
	for _, l := range h.Lines {
		b.WriteString(l.Kind + l.Text + "\n")
	}
	return b.String()
}

func TestChangeDiffShowsWhatTheChangeAlters(t *testing.T) {
	f := newChangeFixture(t)
	f.h.commit(t, "docs/guide.md", strings.Repeat("guide line\n", 30), "guide")
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", "main")
	ch := f.create(f.dan, "Reshape the notes")
	ch = f.mustSave(f.dan, ch.ID, ch.Head,
		put("docs/new.md", "fresh\nnotes\n"),
		put("src/app.go", "package app\n\nfunc App() int { return 2 }\n"),
		del("README.md"),
		del("docs/guide.md"),
		put("docs/handbook.md", strings.Repeat("guide line\n", 30)))

	var d diffT
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/diff?lines=1", nil, &d); code != 200 {
		t.Fatalf("diff as a reader: %d", code)
	}
	if d.From != ch.Base || d.To != ch.Head {
		t.Fatalf("diff range %s..%s, want %s..%s", d.From, d.To, ch.Base, ch.Head)
	}
	got := map[string]diffFileT{}
	for _, file := range d.Files {
		got[file.Path] = file
	}
	if len(got) != 4 {
		t.Fatalf("files: %+v", d.Files)
	}
	if a := got["docs/new.md"]; a.Status != "added" || a.Adds != 2 || a.Dels != 0 || hunkText(a.Hunks[0]) != "+fresh\n+notes\n" {
		t.Fatalf("added file: %+v", a)
	}
	if m := got["src/app.go"]; m.Status != "modified" || m.Adds != 1 || m.Dels != 1 ||
		hunkText(m.Hunks[0]) != " package app\n \n-func App() int { return 1 }\n+func App() int { return 2 }\n" {
		t.Fatalf("modified file: %+v %q", m, hunkText(m.Hunks[0]))
	}
	if r := got["README.md"]; r.Status != "deleted" || r.Dels != 1 || hunkText(r.Hunks[0]) != "-# notes\n" {
		t.Fatalf("deleted file: %+v", r)
	}
	if r := got["docs/handbook.md"]; r.Status != "renamed" || r.OldPath != "docs/guide.md" || r.Adds != 0 || r.Dels != 0 || len(r.Hunks) != 0 {
		t.Fatalf("renamed file: %+v", r)
	}
	if d.Adds != 3 || d.Dels != 2 || d.Lines != 2+4+1 {
		t.Fatalf("totals: +%d -%d %d lines", d.Adds, d.Dels, d.Lines)
	}

	var manifest diffT
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/diff", nil, &manifest); code != 200 {
		t.Fatalf("manifest: %d", code)
	}
	var ids []string
	for _, file := range manifest.Files {
		for _, h := range file.Hunks {
			if len(h.Lines) != 0 {
				t.Fatalf("the manifest carries line bodies without lines=1: %+v", h)
			}
			ids = append(ids, h.ID)
		}
	}
	var bodies map[string][]diff.Line
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/hunks?ids="+strings.Join(ids, ","), nil, &bodies); code != 200 || len(bodies) != len(ids) {
		t.Fatalf("hunks: %d %d of %d", code, len(bodies), len(ids))
	}
	for _, file := range d.Files {
		for _, h := range file.Hunks {
			if fmt.Sprint(bodies[h.ID]) != fmt.Sprint(h.Lines) {
				t.Fatalf("hunk %s: %v, want %v", h.ID, bodies[h.ID], h.Lines)
			}
		}
	}

	code, body := f.land(f.dan, ch.ID, ch.Head)
	if code != 200 {
		t.Fatalf("land: %d %v", code, body)
	}
	var landed diffT
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/diff?lines=1", nil, &landed); code != 200 || fmt.Sprint(landed) != fmt.Sprint(d) {
		t.Fatalf("a landed change keeps its diff: %d %+v", code, landed)
	}
}

func TestChangeDiffBounds(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Big")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("big.txt", strings.Repeat("0123456789abcdef\n", 4096)))
	ids := make([]string, changeMaxHunksPerCall+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("h%d", i)
	}
	if code, body := f.erin.raw("GET", f.base+"/"+ch.ID+"/hunks?ids="+strings.Join(ids, ","), nil); code != 400 || body["reason"] != "invalid_input" {
		t.Fatalf("201 hunks: %d %v", code, body)
	}
	limit := changeMaxDiffBytes
	changeMaxDiffBytes = 32 << 10
	t.Cleanup(func() { changeMaxDiffBytes = limit })
	if code, body := f.erin.raw("GET", f.base+"/"+ch.ID+"/diff", nil); code != 413 || body["reason"] != "too_large" {
		t.Fatalf("diff over the limit: %d %v", code, body)
	}
	small := f.create(f.dan, "Small")
	small = f.mustSave(f.dan, small.ID, small.Head, put("small.txt", "small\n"))
	if code := f.erin.do("GET", f.base+"/"+small.ID+"/diff", nil, nil); code != 200 {
		t.Fatalf("a diff under the limit: %d", code)
	}
	if code, body := f.erin.raw("GET", f.base+"/"+ch.ID+"/diff", nil); code != 413 || body["reason"] != "too_large" {
		t.Fatalf("a refused diff is not cached as a success: %d %v", code, body)
	}
}

type indexRowT struct {
	ID             string            `json:"id"`
	Title          string            `json:"title"`
	IsOwner        bool              `json:"isOwner"`
	Head           string            `json:"head"`
	Touched        int               `json:"touched"`
	Paths          []string          `json:"paths"`
	PathsTruncated bool              `json:"pathsTruncated"`
	UpdatedAt      string            `json:"updatedAt"`
	Status         changeIndexStatus `json:"status"`
}

type indexT struct {
	Changes    []indexRowT        `json:"changes"`
	NextBefore *string            `json:"nextBefore"`
	Summary    changeIndexSummary `json:"summary"`
}

func TestChangeIndexStatesOverlapsAndSummary(t *testing.T) {
	f := newChangeFixture(t)
	ready := f.create(f.dan, "Ready")
	ready = f.mustSave(f.dan, ready.ID, ready.Head, put("docs/ready.md", "ready\n"), put("shared.txt", "dan\n"))
	empty := f.create(f.dan, "Empty")
	conflicting := f.create(f.carol, "Conflicting")
	conflicting = f.mustSave(f.carol, conflicting.ID, conflicting.Head, put("README.md", "# carol\n"), put("shared.txt", "carol\n"))
	landing := f.create(f.dan, "Lands first")
	landing = f.mustSave(f.dan, landing.ID, landing.Head, put("README.md", "# dan\n"))
	if code, body := f.land(f.dan, landing.ID, landing.Head); code != 200 {
		t.Fatalf("land: %d %v", code, body)
	}
	untouched := f.create(f.dan, "Untouched")
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", "main:dev")
	if code := f.dan.do("POST", f.base, map[string]any{"title": "Other branch", "target": "dev"}, nil); code != 201 {
		t.Fatalf("create on dev: %d", code)
	}

	var idx indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=main", nil, &idx); code != 200 {
		t.Fatalf("index as a reader: %d", code)
	}
	rows := map[string]indexRowT{}
	for _, r := range idx.Changes {
		rows[r.ID] = r
	}
	if len(idx.Changes) != 4 || idx.NextBefore != nil {
		t.Fatalf("rows: %+v", idx.Changes)
	}
	want := map[string]struct {
		blockers  string
		conflicts int
		overlaps  int
		touched   int
	}{
		ready.ID:       {"", 0, 1, 2},
		empty.ID:       {"nothing_to_land", 0, 0, 0},
		conflicting.ID: {"conflict", 1, 1, 2},
		untouched.ID:   {"nothing_to_land", 0, 0, 0},
	}
	for id, w := range want {
		r := rows[id]
		if strings.Join(r.Status.Blockers, ",") != w.blockers || r.Status.ConflictCount != w.conflicts || r.Status.OverlapCount != w.overlaps ||
			r.Touched != w.touched || r.Status.Landable != (w.blockers == "") || r.IsOwner {
			t.Errorf("%s: %+v, want %+v", r.Title, r, w)
		}
	}
	if fmt.Sprint(rows[ready.ID].Paths) != "[docs/ready.md shared.txt]" || rows[ready.ID].Head != ready.Head {
		t.Errorf("ready paths: %+v", rows[ready.ID])
	}
	full := f.get(f.erin, conflicting.ID)
	if fmt.Sprint(full.Status.Conflicts) != "[README.md]" || full.Status.Mergeable {
		t.Fatalf("the change itself agrees with the index: %+v", full.Status)
	}
	s := idx.Summary
	if s.Target != "main" || s.Open != 4 || s.LandedLastHour != 1 || fmt.Sprint(s.Targets) != "[{dev 1} {main 4}]" {
		t.Fatalf("summary: %+v", s)
	}
	if len(s.Files) != 1 || s.Files[0].Path != "shared.txt" || s.Files[0].Count != 2 || len(s.Files[0].Changes) != 2 || s.FilesNext != nil {
		t.Fatalf("files: %+v", s.Files)
	}
	if len(s.Landed) != 1 || s.Landed[0].ID != landing.ID || s.Landed[0].LandedCommit != f.tip() || s.Landed[0].Owner.ID != f.e.uid("user_dan") {
		t.Fatalf("landed: %+v", s.Landed)
	}

	var mine indexT
	if code := f.dan.do("GET", f.base+"?view=index&target=main&owner=me", nil, &mine); code != 200 || len(mine.Changes) != 3 {
		t.Fatalf("mine: %d %+v", code, mine.Changes)
	}
	for _, r := range mine.Changes {
		if !r.IsOwner {
			t.Fatalf("owner=me returned someone else's change: %+v", r)
		}
	}
	var page indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=main&limit=3", nil, &page); code != 200 || len(page.Changes) != 3 || page.NextBefore == nil {
		t.Fatalf("first page: %d %+v", code, page)
	}
	var rest indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=main&limit=3&before="+*page.NextBefore, nil, &rest); code != 200 || len(rest.Changes) != 1 || rest.NextBefore != nil {
		t.Fatalf("second page: %d %+v", code, rest)
	}
	for _, bad := range []string{"?view=index", "?view=index&target=main&state=landed", "?view=index&target=main&limit=5001"} {
		if code, body := f.erin.raw("GET", f.base+bad, nil); code != 400 || body["reason"] != "invalid_input" {
			t.Errorf("%s: %d %v", bad, code, body)
		}
	}
	if code := f.erin.do("GET", f.base+"?target=main&limit=201", nil, nil); code != 400 {
		t.Fatalf("the plain list keeps its limit of 200: %d", code)
	}
	var plain struct {
		Changes []changeT `json:"changes"`
	}
	if code := f.erin.do("GET", f.base+"?target=main&view=table", nil, &plain); code != 200 || len(plain.Changes) != 4 || plain.Changes[0].Status == nil {
		t.Fatalf("another view value still answers the plain list, as before: %d %+v", code, plain)
	}
}

func TestChangeIndexReportsProtection(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Protected")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("p.txt", "p\n"))
	if code := f.carol.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "main", "requiredApprovals": 1}, nil); code != 201 {
		t.Fatalf("protect main: %d", code)
	}
	var idx indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=main", nil, &idx); code != 200 || len(idx.Changes) != 1 {
		t.Fatalf("index: %d %+v", code, idx)
	}
	if r := idx.Changes[0]; strings.Join(r.Status.Blockers, ",") != "protected_branch" || r.Status.Landable || !r.Status.Mergeable {
		t.Fatalf("protected row: %+v", r)
	}
}

func TestChangeIndexTouchingAndTarget(t *testing.T) {
	f := newChangeFixture(t)
	f.create(f.dan, "Quiet")
	f.create(f.carol, "Also quiet")
	busy := f.create(f.dan, "Busy")
	var ops []map[string]any
	for i := 0; i < changeIndexPaths+1; i++ {
		ops = append(ops, put(fmt.Sprintf("docs/many/page-%02d.md", i), "x\n"))
	}
	busy = f.mustSave(f.dan, busy.ID, busy.Head, ops...)

	var first indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=main", nil, &first); code != 200 || len(first.Changes) != 3 {
		t.Fatalf("first index: %d %+v", code, first)
	}
	if !first.Changes[0].PathsTruncated && !first.Changes[1].PathsTruncated && !first.Changes[2].PathsTruncated {
		t.Fatal("a change with more paths than the index lists is marked truncated")
	}
	var found struct {
		Touching []string `json:"touching"`
	}
	last := fmt.Sprintf("docs/many/PAGE-%02d", changeIndexPaths)
	if code := f.erin.do("GET", f.base+"?view=index&target=main&limit=1&touching="+last, nil, &found); code != 200 || fmt.Sprint(found.Touching) != "["+busy.ID+"]" {
		t.Fatalf("touching finds a path past the listed ones, ignoring case: %d %+v", code, found)
	}
	for _, bad := range []string{"main%3AREADME.md", "-main", "a..b", "main%0Ainfo"} {
		if code, body := f.erin.raw("GET", f.base+"?view=index&target="+bad, nil); code != 400 || body["reason"] != "invalid_input" {
			t.Errorf("target %s: %d %v", bad, code, body)
		}
	}
	for _, bad := range []string{"filesAfter=x", "filesAfter=1:a", "filesAfter=two:a"} {
		if code, body := f.erin.raw("GET", f.base+"?view=index&target=main&"+bad, nil); code != 400 || body["reason"] != "invalid_input" {
			t.Errorf("%s: %d %v", bad, code, body)
		}
	}
	var absent indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=no-such-branch", nil, &absent); code != 200 || len(absent.Changes) != 0 {
		t.Fatalf("a valid branch with no changes: %d %+v", code, absent)
	}
}

func TestChangeDiffPinsTheHead(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Pinned")
	first := f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	second := f.mustSave(f.dan, ch.ID, first.Head, put("b.txt", "two\n"))
	for _, route := range []string{"/diff?head=", "/hunks?ids=x&head="} {
		code, body := f.erin.raw("GET", f.base+"/"+ch.ID+route+first.Head, nil)
		if code != 409 || body["reason"] != "stale_head" || body["currentHead"] != second.Head {
			t.Fatalf("%s with an old head: %d %v", route, code, body)
		}
		if code := f.erin.do("GET", f.base+"/"+ch.ID+route+second.Head, nil, nil); code != 200 {
			t.Fatalf("%s with the current head: %d", route, code)
		}
	}
	lines := changeMaxDiffLines
	changeMaxDiffLines = 3
	t.Cleanup(func() { changeMaxDiffLines = lines })
	long := f.create(f.dan, "Many lines")
	long = f.mustSave(f.dan, long.ID, long.Head, put("lines.txt", "1\n2\n3\n4\n5\n"))
	if code, body := f.erin.raw("GET", f.base+"/"+long.ID+"/diff", nil); code != 413 || body["reason"] != "too_large" {
		t.Fatalf("a diff over the line limit: %d %v", code, body)
	}
}

func TestChangeIndexPathAndFileSearch(t *testing.T) {
	f := newChangeFixture(t)
	long := strings.Repeat("W", 200) + ".md"
	var ops []map[string]any
	ops = append(ops, put("a", "x\n"), put(long, "x\n"))
	for i := 0; i < changeIndexFiles; i++ {
		ops = append(ops, put(fmt.Sprintf("%03d-a", i), "x\n"))
	}
	a := f.create(f.dan, "Both of us")
	f.mustSave(f.dan, a.ID, a.Head, ops...)
	b := f.create(f.carol, "Me too")
	f.mustSave(f.carol, b.ID, b.Head, ops...)
	c := f.create(f.dan, "Three of us")
	f.mustSave(f.dan, c.ID, c.Head, put("010-a", "x\n"), put("a.backup", "x\n"))
	d := f.create(f.carol, "A near miss")
	f.mustSave(f.carol, d.ID, d.Head, put("a.backup", "y\n"))

	page := func(query string) indexT {
		t.Helper()
		var out indexT
		if code := f.erin.do("GET", f.base+"?view=index&target=main&limit=1"+query, nil, &out); code != 200 {
			t.Fatalf("%s: %d", query, code)
		}
		return out
	}
	var walked []changeIndexFile
	cursor := ""
	for pages := 0; ; pages++ {
		got := page(cursor)
		if len(got.Summary.Files) > changeIndexFiles || pages > 3 {
			t.Fatalf("a page holds at most %d shared paths: %d", changeIndexFiles, len(got.Summary.Files))
		}
		walked = append(walked, got.Summary.Files...)
		if got.Summary.FilesNext == nil {
			break
		}
		cursor = "&filesAfter=" + url.QueryEscape(*got.Summary.FilesNext)
	}
	var order []string
	seen := map[string]bool{}
	for _, file := range walked {
		if seen[file.Path] {
			t.Fatalf("%s came back twice", file.Path)
		}
		seen[file.Path] = true
		order = append(order, fmt.Sprintf("%d %s", file.Count, file.Path))
	}
	if len(walked) != changeIndexFiles+3 || order[0] != "3 010-a" || order[1] != "2 000-a" || order[len(order)-3] != "2 "+long || order[len(order)-2] != "2 a" || order[len(order)-1] != "2 a.backup" {
		t.Fatalf("every shared path, busiest first then by name, across pages: %d first %v last %v", len(walked), order[:2], order[len(order)-3:])
	}
	if found := page("&files=A"); len(found.Summary.Files) != changeIndexFiles || found.Summary.FilesNext == nil {
		t.Fatalf("a search pages too: %d", len(found.Summary.Files))
	}
	var byA []string
	for cursor := ""; ; {
		got := page("&files=a" + cursor)
		for _, file := range got.Summary.Files {
			byA = append(byA, file.Path)
		}
		if got.Summary.FilesNext == nil {
			break
		}
		cursor = "&filesAfter=" + url.QueryEscape(*got.Summary.FilesNext)
	}
	if len(byA) != changeIndexFiles+2 || byA[len(byA)-2] != "a" || byA[len(byA)-1] != "a.backup" {
		t.Fatalf("the one-letter path that ties with 200 longer ones is reachable by paging its search: %d %v", len(byA), byA[len(byA)-2:])
	}

	var exact struct {
		PathChanges []string `json:"pathChanges"`
	}
	if code := f.erin.do("GET", f.base+"?view=index&target=main&limit=1&path=a", nil, &exact); code != 200 {
		t.Fatalf("path: %d", code)
	}
	want := []string{a.ID, b.ID}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	if fmt.Sprint(exact.PathChanges) != fmt.Sprint(want) {
		t.Fatalf("path= lists exactly the changes touching that path: %v, want %v", exact.PathChanges, want)
	}
}

func TestChangeDiffCacheChargesParsedSize(t *testing.T) {
	if diffCharge(0, 0) <= 0 {
		t.Fatal("an empty diff still costs its entry")
	}
	if got := diffCharge(560_196, 280_000); got < 280_000*56 {
		t.Fatalf("short lines are charged for their line records: %d", got)
	}
}
