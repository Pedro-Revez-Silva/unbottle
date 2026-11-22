package api

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func (f *changeFixture) pushMain(file, content string) string {
	f.e.t.Helper()
	mustGit(f.e.t, f.h.clone, f.carol.token, "pull", "-q", "--rebase", "origin", "main")
	sha := f.h.commit(f.e.t, file, content, "push "+file)
	mustGit(f.e.t, f.h.clone, f.carol.token, "push", "-q", "origin", "main")
	return sha
}

func (f *changeFixture) fileAt(c client, id, at, path string) string {
	f.e.t.Helper()
	var out struct {
		Files []changeFileOut `json:"files"`
	}
	if code := c.do("GET", f.base+"/"+id+"/files?at="+at+"&path="+path, nil, &out); code != 200 || len(out.Files) != 1 {
		f.e.t.Fatalf("read %s at %s: %d %+v", path, at, code, out)
	}
	if out.Files[0].Text == nil {
		return "<" + out.Files[0].Error + ">"
	}
	return *out.Files[0].Text
}

const readme = "# notes\n"

func TestChangeStatusConflictsAndOverlaps(t *testing.T) {
	f := newChangeFixture(t)
	a := f.create(f.dan, "Edit readme")
	a = f.mustSave(f.dan, a.ID, a.Head, put("README.md", "# notes by dan\n"), put("shared/list.txt", "dan\n"))
	if s := a.Status; !s.Mergeable || !s.UpToDate || len(s.Conflicts) != 0 || len(s.Overlaps) != 0 || !s.Landable {
		t.Fatalf("clean status: %+v", s)
	}

	b := f.create(f.carol, "Also the list")
	b = f.mustSave(f.carol, b.ID, b.Head, put("shared/list.txt", "carol\n"), put("other.txt", "x\n"))
	if s := b.Status; !s.Mergeable || len(s.Overlaps) != 1 || s.Overlaps[0].Change != a.ID || !reflect.DeepEqual(s.Overlaps[0].Paths, []string{"shared/list.txt"}) ||
		s.Overlaps[0].Title != "Edit readme" || s.Overlaps[0].Owner.ID != f.e.uid("user_dan") {
		t.Fatalf("overlap seen by carol: %+v", s)
	}
	if s := f.get(f.erin, a.ID).Status; len(s.Overlaps) != 1 || s.Overlaps[0].Change != b.ID || !s.Mergeable {
		t.Fatalf("overlap seen on dan's change: %+v", s)
	}

	f.pushMain("README.md", "# notes by carol\n")
	s := f.get(f.dan, a.ID).Status
	if s.Mergeable || s.UpToDate || !reflect.DeepEqual(s.Conflicts, []string{"README.md"}) || s.Landable || s.Tip != f.tip() ||
		!reflect.DeepEqual(s.Blockers, []string{"conflict"}) {
		t.Fatalf("conflict after the target moved: %+v", s)
	}
	if s := f.get(f.dan, b.ID).Status; !s.Mergeable || s.UpToDate {
		t.Fatalf("unrelated change after the target moved: %+v", s)
	}
	if code := f.carol.do("POST", f.base+"/"+b.ID+"/abandon", nil, nil); code != 200 {
		t.Fatalf("abandon: %d", code)
	}
	if s := f.get(f.dan, a.ID).Status; len(s.Overlaps) != 0 {
		t.Fatalf("an abandoned change still overlaps: %+v", s)
	}
	if ch := f.get(f.dan, b.ID); ch.State != "abandoned" || ch.Status != nil {
		t.Fatalf("abandoned: %+v", ch)
	}
}

func TestChangeSync(t *testing.T) {
	f := newChangeFixture(t)
	clean := f.create(f.dan, "Clean")
	clean = f.mustSave(f.dan, clean.ID, clean.Head, put("mine.txt", "mine\n"))
	conflicted := f.create(f.dan, "Conflicted")
	conflicted = f.mustSave(f.dan, conflicted.ID, conflicted.Head, put("README.md", "# dan\n"), put("src/app.go", "package app\n\nfunc App() int { return 2 }\n"))

	tip := f.pushMain("theirs.txt", "theirs\n")
	code, body := f.sync(f.dan, clean.ID, clean.Head)
	if code != 201 || body["synced"] != true {
		t.Fatalf("clean sync: %d %v", code, body)
	}
	synced := f.get(f.dan, clean.ID)
	if synced.Base != tip || !synced.Status.UpToDate || f.fileAt(f.dan, clean.ID, "head", "theirs.txt") != "theirs\n" ||
		f.fileAt(f.dan, clean.ID, "head", "mine.txt") != "mine\n" {
		t.Fatalf("after clean sync: %+v", synced)
	}
	if parents := gitIn(t, f.storeDir(), "log", "-1", "--format=%P", synced.Head); parents != clean.Head+" "+tip {
		t.Fatalf("sync parents %q", parents)
	}
	if code, body := f.sync(f.dan, clean.ID, synced.Head); code != 200 || body["synced"] != false {
		t.Fatalf("sync when up to date: %d %v", code, body)
	}

	f.pushMain("README.md", "# carol\n")
	f.pushMain("src/app.go", "package app\n\nfunc App() int { return 3 }\n")
	tip = f.tip()
	code, body = f.sync(f.dan, conflicted.ID, conflicted.Head)
	if code != 409 || body["reason"] != "conflict" || fmt.Sprint(body["conflicts"]) != "[README.md src/app.go]" {
		t.Fatalf("conflicting sync without resolutions: %d %v", code, body)
	}
	code, body = f.sync(f.dan, conflicted.ID, conflicted.Head, put("README.md", "# both\n"))
	if code != 409 || fmt.Sprint(body["unresolved"]) != "[src/app.go]" {
		t.Fatalf("partial resolutions: %d %v", code, body)
	}
	if ch := f.get(f.dan, conflicted.ID); ch.Head != conflicted.Head || ch.Base == tip {
		t.Fatalf("a refused sync changed the change: %+v", ch)
	}
	code, body = f.sync(f.dan, conflicted.ID, conflicted.Head, put("README.md", "# both\n"), del("src/app.go"))
	if code != 201 {
		t.Fatalf("complete resolutions: %d %v", code, body)
	}
	resolved := f.get(f.dan, conflicted.ID)
	if resolved.Base != tip || !resolved.Status.Mergeable || !resolved.Status.UpToDate || f.fileAt(f.dan, conflicted.ID, "head", "README.md") != "# both\n" ||
		f.fileAt(f.dan, conflicted.ID, "head", "src/app.go") != "<path_not_found>" || f.fileAt(f.dan, conflicted.ID, "head", "theirs.txt") != "theirs\n" {
		t.Fatalf("after resolving: %+v", resolved)
	}
	if code, _ := f.land(f.dan, conflicted.ID, resolved.Head); code != 200 {
		t.Fatalf("land after resolving: %d", code)
	}
	if audited(t, f.e.srv, "change.synced") != 2 {
		t.Fatalf("syncs audited: %d", audited(t, f.e.srv, "change.synced"))
	}
}

func TestChangeLanding(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Conflicting")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("README.md", "# dan\n"))
	moved := f.pushMain("README.md", "# carol\n")
	code, body := f.land(f.dan, ch.ID, ch.Head)
	if code != 409 || body["reason"] != "conflict" || fmt.Sprint(body["conflicts"]) != "[README.md]" {
		t.Fatalf("conflicting land: %d %v", code, body)
	}
	if f.tip() != moved {
		t.Fatal("a conflicting land moved the branch")
	}
	if after := f.get(f.dan, ch.ID); after.State != "open" || after.Head != ch.Head || changeCount(t, f.e, `SELECT COUNT(*) FROM changes WHERE landing<>''`) != 0 {
		t.Fatalf("a conflicting land changed the change: %+v", after)
	}

	other := f.create(f.dan, "Behind but clean")
	if code, body := f.land(f.dan, other.ID, other.Head); code != 409 || body["reason"] != "nothing_to_land" {
		t.Fatalf("empty land: %d %v", code, body)
	}
	other = f.mustSave(f.dan, other.ID, other.Head, put("later.txt", "later\n"))
	f.pushMain("pushed.txt", "pushed\n")
	if code, body := f.land(f.carol, other.ID, "0000"); code != 409 || body["reason"] != "stale_head" {
		t.Fatalf("land with a stale head: %d %v", code, body)
	}
	before := f.tip()
	code, body = f.land(f.carol, other.ID, other.Head)
	if code != 200 {
		t.Fatalf("land behind the tip: %d %v", code, body)
	}
	landed := body["commit"].(string)
	main := f.mainDir()
	if p := gitIn(t, main, "rev-parse", landed+"^@"); p != before {
		t.Fatalf("landed commit parents %q, want %s", p, before)
	}
	if want := gitIn(t, main, "rev-parse", before+"^{tree}"); gitIn(t, main, "diff-tree", "-r", "--name-only", "--no-commit-id", before, landed) != "later.txt" || want == "" {
		t.Fatal("the landed commit should add exactly later.txt")
	}
	if who := gitIn(t, main, "log", "-1", "--format=%ae %ce", landed); who != fmt.Sprintf("user-%d@users.noreply.unbottle user-%d@users.noreply.unbottle", f.e.uid("user_dan"), f.e.uid("user_carol")) {
		t.Fatalf("author and committer: %s", who)
	}
	if code, body := f.land(f.dan, other.ID, other.Head); code != 200 || body["replayed"] != true || body["commit"] != landed {
		t.Fatalf("land again: %d %v", code, body)
	}
	if code, body := f.save(f.dan, other.ID, other.Head, put("x", "x")); code != 409 || body["reason"] != "change_closed" {
		t.Fatalf("save after land: %d %v", code, body)
	}
	if audited(t, f.e.srv, "change.landed") != 1 || audited(t, f.e.srv, "change.created") != 2 {
		t.Fatal("land not audited")
	}

	protected := f.create(f.dan, "Protected")
	protected = f.mustSave(f.dan, protected.ID, protected.Head, put("p.txt", "p\n"))
	if code := f.carol.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "main"}, nil); code != 201 {
		t.Fatalf("protect: %d", code)
	}
	if s := f.get(f.dan, protected.ID).Status; s.Landable || !strings.Contains(fmt.Sprint(s.Blockers), "protected_branch") {
		t.Fatalf("status on a protected target: %+v", s)
	}
	tip := f.tip()
	if code, body := f.land(f.dan, protected.ID, protected.Head); code != 409 || body["reason"] != "protected_branch" || f.tip() != tip {
		t.Fatalf("land on a protected branch: %d %v", code, body)
	}
}

func TestChangeLandRecovery(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Recorded late")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("r.txt", "r\n"))
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-commit" {
			return errInjected
		}
		return nil
	})
	code, body := f.land(f.dan, ch.ID, ch.Head)
	f.e.srv.changeHook.Store(nil)
	landed := f.get(f.dan, ch.ID)
	if code != 200 || landed.State != "landed" || landed.LandedCommit != f.tip() {
		t.Fatalf("a failed record after the move: %d %v %+v", code, body, landed)
	}

	f.e.srv.DB.Exec(`UPDATE changes SET state='open', landing=landed_commit, landed_commit='' WHERE id=?`, ch.ID)
	ghost := f.create(f.dan, "Never moved")
	ghost = f.mustSave(f.dan, ghost.ID, ghost.Head, put("g.txt", "g\n"))
	f.e.srv.DB.Exec(`UPDATE changes SET landing=? WHERE id=?`, ghost.Head, ghost.ID)
	f.e.srv.DisableChanges()
	f.enable()
	if got := f.get(f.dan, ch.ID); got.State != "landed" || got.LandedCommit != landed.LandedCommit {
		t.Fatalf("restart recovery of a moved branch: %+v", got)
	}
	if changeCount(t, f.e, `SELECT COUNT(*) FROM changes WHERE landing<>''`) != 0 || f.get(f.dan, ghost.ID).State != "open" {
		t.Fatal("restart recovery left an intent or closed an unmoved change")
	}
}

func TestChangeCopyFailureLeavesBranch(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Many objects")
	var ops []map[string]any
	for i := 0; i < 30; i++ {
		ops = append(ops, put(fmt.Sprintf("dir%d/sub/file%d.txt", i%5, i), fmt.Sprintf("content %d\n", i)))
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, ops...)
	tip := f.tip()
	copies := 0
	f.hook(func(_ context.Context, stage string) error {
		if stage == "copy-object" {
			if copies++; copies == 12 {
				return errInjected
			}
		}
		return nil
	})
	if code, _ := f.land(f.dan, ch.ID, ch.Head); code != 500 {
		t.Fatalf("land with a failed copy: %d", code)
	}
	f.e.srv.changeHook.Store(nil)
	if f.tip() != tip || f.get(f.dan, ch.ID).State != "open" {
		t.Fatal("a failed copy moved the branch or closed the change")
	}
	main := f.mainDir()
	gitIn(t, main, "fsck", "--strict", "--no-dangling")
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 {
		t.Fatalf("land after the failure: %d %v", code, body)
	}
	gitIn(t, main, "fsck", "--strict", "--no-dangling")
	clone := t.TempDir()
	mustGit(t, clone, f.erin.token, "clone", "-q", f.h.url, "c")
	if n := gitIn(t, clone+"/c", "ls-files", "dir0/sub"); strings.Count(n, "\n") != 5 {
		t.Fatalf("cloned files under dir0/sub:\n%s", n)
	}
}

func TestChangeOverlapsReadOnlyTheChangesOwnPaths(t *testing.T) {
	f := newChangeFixture(t)
	for i := 0; i < 40; i++ {
		ch := f.create(f.dan, fmt.Sprintf("crowd %d", i))
		var ops []map[string]any
		for j := 0; j < 10; j++ {
			ops = append(ops, put(fmt.Sprintf("crowd/c%02d/f%02d.txt", i, j), "x\n"))
		}
		f.mustSave(f.dan, ch.ID, ch.Head, ops...)
	}
	assertOverlapPlan(t, f.e.srv.DB)
	if _, err := f.e.srv.DB.Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}
	assertOverlapPlan(t, f.e.srv.DB)
}

func assertOverlapPlan(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+overlapQuery, "ch_x", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if len(plan) < 2 || !strings.HasPrefix(plan[0], "SEARCH mine USING PRIMARY KEY (change_id=?") ||
		!strings.Contains(plan[1], "SEARCH o USING COVERING INDEX change_paths_target (repo_id=? AND target=? AND path=?)") {
		t.Fatalf("the overlap query does not start from the change's own paths:\n%s", strings.Join(plan, "\n"))
	}
	for _, step := range plan {
		if strings.HasPrefix(step, "SCAN") {
			t.Fatalf("the overlap query scans a table:\n%s", strings.Join(plan, "\n"))
		}
	}
}
