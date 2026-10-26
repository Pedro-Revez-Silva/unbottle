package api

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
)

// Development integration (contract v2): concurrent agents integrate exact revisions into
// one shared head; the first accepted change to a path wins, later conflicting ones get a
// structured base/current/proposed conflict, keep their work and resolve by rebasing.

func (f *labFixture) intVersion() int64 {
	var l labOut
	f.carol.do("GET", f.base, nil, &l)
	return l.Integration.Version
}

func (f *labFixture) intHead() string {
	var l labOut
	f.carol.do("GET", f.base, nil, &l)
	return l.Integration.Revision.ID
}

// newIntChange starts a change from the current integration head.
func (f *labFixture) newIntChange(c client, title string) labChangeT {
	f.e.t.Helper()
	var ch labChangeT
	if code := c.do("POST", f.base+"/changes", map[string]any{"title": title, "baseIntegrationVersion": f.intVersion()}, &ch); code != 201 {
		f.e.t.Fatalf("create change: %d", code)
	}
	return ch
}

func (f *labFixture) integrate(c client, rev, key string) (int, map[string]any) {
	return c.raw("POST", f.base+"/integrate", map[string]any{"revision": rev, "idempotencyKey": key})
}

func (f *labFixture) mustIntegrate(c client, rev string) int64 {
	f.e.t.Helper()
	labKeySeq++
	code, body := f.integrate(c, rev, fmt.Sprintf("int%d", labKeySeq))
	if code != 201 {
		f.e.t.Fatalf("integrate %s: %d %v", rev, code, body)
	}
	return int64(body["integration"].(map[string]any)["version"].(float64))
}

func idOf(v any) string {
	m, _ := v.(map[string]any)
	s, _ := m["id"].(string)
	return s
}

func TestLabIntegrationConcurrentDisjointAndFirstWins(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	if f.intVersion() != 1 || f.intHead() == "" {
		t.Fatal("no initial integration head")
	}
	// A shared base everyone starts from.
	b := f.newIntChange(f.carol, "Base")
	bh := f.save(f.carol, b.ID, b.Head.ID, put("src/app.go", "package app\n\nfunc App() int { return 1 }\n"), put("README.md", "# notes\n"))
	if v := f.mustIntegrate(f.carol, bh); v != 2 {
		t.Fatalf("version %d", v)
	}

	// N agents on disjoint files, all from version 2, integrating at once: all accepted, in
	// some server order, each version exactly once.
	const n = 8
	revs := make([]string, n)
	for i := range revs {
		c := f.carol
		if i%2 == 1 {
			c = f.dan
		}
		ch := f.newIntChange(c, fmt.Sprintf("agent %d", i))
		revs[i] = f.save(c, ch.ID, ch.Head.ID, put(fmt.Sprintf("pkg/agent%d.go", i), fmt.Sprintf("package pkg // %d\n", i)))
	}
	var wg sync.WaitGroup
	codes, versions := make([]int, n), make([]int64, n)
	for i := range revs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := f.carol
			if i%2 == 1 {
				c = f.dan
			}
			code, body := f.integrate(c, revs[i], fmt.Sprintf("conc-%d", i))
			codes[i] = code
			if code == 201 {
				versions[i] = int64(body["integration"].(map[string]any)["version"].(float64))
			}
		}(i)
	}
	wg.Wait()
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	for i, c := range codes {
		if c != 201 || versions[i] != int64(3+i) {
			t.Fatalf("concurrent disjoint integrations: codes %v versions %v", codes, versions)
		}
	}
	head := f.intHead()
	var man struct{ Entries []map[string]any }
	f.erin.do("GET", f.base+"/revisions/"+head+"/manifest", nil, &man)
	if len(man.Entries) != n+2 {
		t.Fatalf("head has %d files", len(man.Entries))
	}
	var hist struct {
		Integration labIntHead
		History     []labIntEntry
	}
	f.erin.do("GET", f.base+"/integration", nil, &hist)
	if hist.Integration.Version != n+2 || len(hist.History) != n+2 || hist.History[0].Version != n+2 || hist.History[len(hist.History)-1].Source != nil {
		t.Fatalf("history: %+v", hist.Integration)
	}

	// Two agents edit the same function from the same base. The first accepted wins; the
	// second gets base/current/proposed and keeps its work, still private.
	v := f.intVersion()
	ca := f.newIntChange(f.carol, "Return 2")
	cb := f.newIntChange(f.dan, "Return 3")
	ra := f.save(f.carol, ca.ID, ca.Head.ID, put("src/app.go", "package app\n\nfunc App() int { return 2 }\n"))
	rb := f.save(f.dan, cb.ID, cb.Head.ID, put("src/app.go", "package app\n\nfunc App() int { return 3 }\n"), put("docs/three.md", "three"))
	cc := f.newIntChange(f.dan, "Also 2")
	rc := f.save(f.dan, cc.ID, cc.Head.ID, put("src/app.go", "package app\n\nfunc App() int { return 2 }\n"))
	f.mustIntegrate(f.carol, ra)
	code, conflict := f.integrate(f.dan, rb, "b-1")
	if code != 409 || conflict["reason"] != "integration_conflict" || int64(conflict["integrationVersion"].(float64)) != v+1 ||
		idOf(conflict["proposed"]) != rb || idOf(conflict["current"]) != f.intHead() {
		t.Fatalf("conflict: %d %v", code, conflict)
	}
	cs := conflict["conflicts"].([]any)
	if len(cs) != 1 || cs[0].(map[string]any)["path"] != "src/app.go" || cs[0].(map[string]any)["kind"] != "both_modified" {
		t.Fatalf("conflicts: %v", cs)
	}
	// The head keeps the first accepted content; the refused proposal changed nothing.
	if _, c := f.file(f.erin, f.intHead(), "src/app.go"); !strings.Contains(c, "return 2") {
		t.Fatalf("head content: %q", c)
	}
	if code, _ := f.file(f.erin, f.intHead(), "docs/three.md"); code != 404 {
		t.Fatal("a refused integration merged its other files")
	}
	if f.intVersion() != v+1 {
		t.Fatal("refused integration advanced the version")
	}
	// All three snapshots are readable by the proposer; the proposal stays private.
	for _, k := range []string{"base", "current", "proposed"} {
		if code, _ := f.dan.raw("GET", f.base+"/revisions/"+idOf(conflict[k]), nil); code != 200 {
			t.Fatalf("%s not readable by dan: %d", k, code)
		}
	}
	if code, _ := f.erin.raw("GET", f.base+"/revisions/"+rb, nil); code != 404 {
		t.Fatal("refused private revision became visible")
	}
	if _, c := f.file(f.dan, rb, "src/app.go"); !strings.Contains(c, "return 3") {
		t.Fatal("refused revision lost its content")
	}
	// Identical edits coalesce.
	f.mustIntegrate(f.dan, rc)

	// Rebase: a stale target and incomplete or unrelated resolutions are refused.
	rebase := func(key string, target int64, res ...map[string]any) (int, map[string]any) {
		return f.dan.raw("POST", f.base+"/changes/"+cb.ID+"/rebase", map[string]any{"expectedHead": rb, "targetIntegrationVersion": target, "idempotencyKey": key, "resolutions": res})
	}
	cur := f.intVersion()
	if code, body := rebase("rb-stale", cur-1); code != 409 || body["reason"] != "stale_integration" {
		t.Fatalf("stale target: %d %v", code, body)
	}
	if code, body := rebase("rb-none", cur); code != 409 || body["reason"] != "integration_conflict" || len(body["unresolved"].([]any)) != 1 {
		t.Fatalf("unresolved: %d %v", code, body)
	}
	if code, _ := rebase("rb-extra", cur, map[string]any{"path": "src/app.go", "choice": "proposed"}, map[string]any{"path": "README.md", "choice": "current"}); code != 400 {
		t.Fatalf("resolution for a clean path: %d", code)
	}
	merged := "package app\n\nfunc App() int { return 2 + 1 }\n"
	code, rebased := rebase("rb-ok", cur, map[string]any{"path": "src/app.go", "choice": "custom", "content": merged})
	if code != 201 {
		t.Fatalf("rebase: %d %v", code, rebased)
	}
	r2 := revID(rebased["revision"])
	if again, body := rebase("rb-ok", cur, map[string]any{"path": "src/app.go", "choice": "custom", "content": merged}); again != 201 || body["replayed"] != true || revID(body["revision"]) != r2 {
		t.Fatalf("rebase replay: %d %v", again, body)
	}
	var rv labRevOut
	f.dan.do("GET", f.base+"/revisions/"+r2, nil, &rv)
	if rv.Kind != "rebase" || rv.Base == nil || rv.Base.Kind != "integration" || *rv.Base.IntegrationVersion != cur || rv.Shared {
		t.Fatalf("rebased revision: %+v %+v", rv, rv.Base)
	}
	// Others don't learn about the private rebase from the change's base.
	var shared map[string]any
	f.erin.do("GET", f.base+"/changes/"+cc.ID, nil, &shared)
	if code, body := f.erin.raw("GET", f.base+"/changes/"+cb.ID, nil); code != 404 {
		t.Fatalf("unshared change visible: %d %v", code, body)
	}
	// The original proposal keeps its meaning (own base) after the change's base moved.
	f.dan.do("GET", f.base+"/revisions/"+rb, nil, &rv)
	if *rv.Base.IntegrationVersion != v {
		t.Fatalf("old revision's base changed: %+v", rv.Base)
	}
	if _, c := f.file(f.dan, r2, "docs/three.md"); c != "three" {
		t.Fatal("rebase lost a clean file")
	}
	if code, body := f.integrate(f.dan, r2, "b-2"); code != 201 {
		t.Fatalf("integrate resolved: %d %v", code, body)
	}
	if _, c := f.file(f.erin, f.intHead(), "src/app.go"); c != merged {
		t.Fatalf("resolved content: %q", c)
	}
	if !noRef(refOf(t, f.e, "notes", "main")) {
		t.Fatal("integration touched Git refs")
	}
}

// One agent integrates a checkpoint, keeps editing the same file and integrates again
// without conflicting with itself; an older checkpoint can't be integrated afterwards; a
// private save made while an integration runs is untouched by it.
func TestLabIntegrationOwnSuccessiveCheckpoints(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	ch := f.newIntChange(f.carol, "Iterate")
	r1 := f.save(f.carol, ch.ID, ch.Head.ID, put("f.txt", "one"))
	f.mustIntegrate(f.carol, r1)
	r2 := f.save(f.carol, ch.ID, r1, put("f.txt", "two"))
	var r3 string
	f.hook(func(ctx context.Context, stage string) error {
		if stage == "integrating" && r3 == "" {
			r3 = "pending"
			r3 = f.save(f.carol, ch.ID, r2, put("f.txt", "three (private)"))
		}
		return nil
	})
	f.mustIntegrate(f.carol, r2)
	f.e.srv.labHook.Store(nil)
	if _, c := f.file(f.erin, f.intHead(), "f.txt"); c != "two" {
		t.Fatalf("head: %q", c)
	}
	if f.head(f.carol, ch.ID) != r3 {
		t.Fatal("integration moved the workspace head")
	}
	if code, _ := f.erin.raw("GET", f.base+"/revisions/"+r3, nil); code != 404 {
		t.Fatal("private save during integration became visible")
	}
	labKeySeq++
	if code, body := f.integrate(f.carol, r1, fmt.Sprintf("old%d", labKeySeq)); code != 409 || body["reason"] != "already_integrated" {
		t.Fatalf("older checkpoint: %d %v", code, body)
	}
	f.mustIntegrate(f.carol, r3)
	if _, c := f.file(f.erin, f.intHead(), "f.txt"); c != "three (private)" {
		t.Fatalf("head: %q", c)
	}
	// Another change from a stale base editing the same file still conflicts.
	var stale labChangeT
	if code := f.dan.do("POST", f.base+"/changes", map[string]any{"title": "From the release channel", "baseChannelVersion": 1}, &stale); code != 201 {
		t.Fatalf("change from the channel: %d", code)
	}
	s1 := f.save(f.dan, stale.ID, stale.Head.ID, put("f.txt", "dan"))
	if code, body := f.integrate(f.dan, s1, "stale-1"); code != 409 || body["reason"] != "integration_conflict" {
		t.Fatalf("stale other change: %d %v", code, body)
	}
}

// Paths each proposal adds independently but that can't coexist (a file and a directory
// of the same name) are a structured conflict; both proposals keep their content.
func TestLabIntegrationPathCollision(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	a := f.newIntChange(f.carol, "file lib")
	b := f.newIntChange(f.dan, "dir lib")
	c2 := f.newIntChange(f.dan, "case")
	ra := f.save(f.carol, a.ID, a.Head.ID, put("lib", "a file"))
	rb := f.save(f.dan, b.ID, b.Head.ID, put("lib/x.go", "package lib"))
	f.mustIntegrate(f.carol, ra)
	code, body := f.integrate(f.dan, rb, "col")
	if code != 409 || body["reason"] != "integration_conflict" {
		t.Fatalf("collision: %d %v", code, body)
	}
	kinds := ""
	for _, c := range body["conflicts"].([]any) {
		kinds += c.(map[string]any)["kind"].(string) + ","
	}
	if !strings.Contains(kinds, "path_collision") {
		t.Fatalf("kinds %s", kinds)
	}
	if _, c := f.file(f.dan, rb, "lib/x.go"); c != "package lib" {
		t.Fatal("proposal lost")
	}
	if _, c := f.file(f.erin, f.intHead(), "lib"); c != "a file" {
		t.Fatal("head changed")
	}
	// Case-only collisions too.
	r2 := f.save(f.dan, c2.ID, c2.Head.ID, put("LIB", "upper"))
	if code, body := f.integrate(f.dan, r2, "case"); code != 409 || body["reason"] != "integration_conflict" {
		t.Fatalf("case collision: %d %v", code, body)
	}
}

// Who may integrate, attribution, idempotency and visibility of integrated snapshots.
func TestLabIntegrationAccessAndRetry(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	ch := f.newIntChange(f.carol, "Carol's")
	r1 := f.save(f.carol, ch.ID, ch.Head.ID, put("a.txt", "a"))
	// Others can't integrate (or even see) an unshared revision; readers can't integrate.
	if code, body := f.integrate(f.dan, r1, "d1"); code != 404 || body["reason"] != "not_found" {
		t.Fatalf("dan integrated a private revision: %d %v", code, body)
	}
	f.share(f.carol, ch.ID, r1)
	if code, _ := f.integrate(f.erin, r1, "e1"); code != 403 {
		t.Fatalf("reader integrated: %d", code)
	}
	code, out := f.integrate(f.dan, r1, "d2")
	if code != 201 || out["sharedNow"] != false {
		t.Fatalf("dan integrates carol's shared revision: %d %v", code, out)
	}
	entry := out["entry"].(map[string]any)
	if entry["author"].(map[string]any)["id"].(float64) != float64(f.e.uid("user_carol")) || entry["integratedBy"].(map[string]any)["id"].(float64) != float64(f.e.uid("user_dan")) {
		t.Fatalf("attribution: %v", entry)
	}
	// Lost-response retry gets the same version, even though the head moved since.
	r2 := f.save(f.carol, ch.ID, r1, put("b.txt", "b"))
	f.mustIntegrate(f.carol, r2) // owner integrates an unshared revision: shared now
	if code, again := f.integrate(f.dan, r1, "d2"); code != 201 || again["replayed"] != true || again["entry"].(map[string]any)["version"] != entry["version"] {
		t.Fatalf("retry: %d %v", code, again)
	}
	if code, body := f.integrate(f.dan, r2, "d2"); code != 409 || body["reason"] != "idempotency_mismatch" {
		t.Fatalf("key reuse: %d %v", code, body)
	}
	var v labChangeT
	f.erin.do("GET", f.base+"/changes/"+ch.ID, nil, &v)
	if len(v.Revs) != 2 {
		t.Fatalf("integrated revisions aren't shared: %+v", v.Revs)
	}
	if code, _ := f.erin.raw("GET", f.base+"/revisions/"+f.intHead()+"/file?path=b.txt", nil); code != 200 {
		t.Fatal("integrated snapshot not readable by a reader")
	}
	if code, _ := f.bob.raw("GET", f.base+"/integration", nil); code != 404 {
		t.Fatal("other tenant reads integration")
	}
	// Only change revisions integrate.
	if code, _ := f.integrate(f.carol, f.intHead(), "snap"); code != 400 {
		t.Fatalf("integrated a snapshot: %d", code)
	}
	// baseIntegrationVersion: exact versions only, not combined with baseChannelVersion.
	if code, _ := f.carol.raw("POST", f.base+"/changes", map[string]any{"title": "x", "baseIntegrationVersion": 99}); code != 404 {
		t.Fatalf("missing version: %d", code)
	}
	if code, _ := f.carol.raw("POST", f.base+"/changes", map[string]any{"title": "x", "baseIntegrationVersion": 1, "baseChannelVersion": 1}); code != 400 {
		t.Fatalf("both bases: %d", code)
	}
	var old labChangeT
	if code := f.carol.do("POST", f.base+"/changes", map[string]any{"title": "from v2", "baseIntegrationVersion": 2}, &old); code != 201 {
		t.Fatalf("change from an older version: %d", code)
	}
	if _, c := f.file(f.carol, old.Head.ID, "a.txt"); c != "a" {
		t.Fatal("wrong base content")
	}
	if code, _ := f.file(f.carol, old.Head.ID, "b.txt"); code != 404 {
		t.Fatal("base isn't version 2")
	}
	// Durable across restart.
	before := f.intVersion()
	f.restart()
	if f.intVersion() != before {
		t.Fatal("integration head lost")
	}
}

// A candidate freezes an exact integration snapshot; integration continues meanwhile
// without affecting its validation or what promotion releases.
func TestLabCandidateFromIntegration(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	f.setPolicy(map[string]any{"id": "readme", "kind": "required_path", "path": "README.md"})
	ch := f.newIntChange(f.carol, "Docs")
	r1 := f.save(f.carol, ch.ID, ch.Head.ID, put("README.md", "v1"))
	snapV := f.mustIntegrate(f.carol, r1)
	if code, _ := f.carol.raw("POST", f.base+"/candidates", map[string]any{"baseChannelVersion": 1, "integrationVersion": snapV, "inputs": []string{r1}}); code != 400 {
		t.Fatalf("inputs with integrationVersion: %d", code)
	}
	code, cand := f.dan.raw("POST", f.base+"/candidates", map[string]any{"baseChannelVersion": 1, "integrationVersion": snapV})
	if code != 201 || len(cand["inputs"].([]any)) != 0 || int64(cand["integration"].(map[string]any)["version"].(float64)) != snapV {
		t.Fatalf("candidate: %d %v", code, cand)
	}
	id := cand["id"].(string)
	// Development moves on, including deleting the required file.
	r2 := f.save(f.carol, ch.ID, r1, map[string]any{"op": "delete", "path": "README.md"}, put("NEW.md", "later"))
	f.mustIntegrate(f.carol, r2)
	_, v := f.dan.raw("POST", f.base+"/candidates/"+id+"/validate", nil)
	if v["status"] != "passed" || v["manifestHash"] != cand["manifestHash"] {
		t.Fatalf("validation of the frozen snapshot: %v", v)
	}
	if code, rel := f.carol.raw("POST", f.base+"/candidates/"+id+"/promote", map[string]any{"expectedChannelVersion": 1}); code != 201 {
		t.Fatalf("promote: %d %v", code, rel)
	}
	var l labOut
	f.erin.do("GET", f.base, nil, &l)
	if _, c := f.file(f.erin, l.Channel.Revision.ID, "README.md"); c != "v1" {
		t.Fatalf("release content: %q", c)
	}
	if code, _ := f.file(f.erin, l.Channel.Revision.ID, "NEW.md"); code != 404 {
		t.Fatal("later integration leaked into the release")
	}
	if l.Integration.Version != snapV+1 {
		t.Fatal("promotion moved the integration head")
	}
	// The latest integration snapshot fails the policy: not releasable.
	_, cand2 := f.dan.raw("POST", f.base+"/candidates", map[string]any{"baseChannelVersion": 2, "integrationVersion": snapV + 1})
	_, v = f.dan.raw("POST", f.base+"/candidates/"+cand2["id"].(string)+"/validate", nil)
	if v["status"] != "failed" {
		t.Fatalf("snapshot without README: %v", v)
	}
}

// A lab's workflow is fixed: the other workflow's integration, rebase, candidates and
// promotions are refused before anything changes.
func TestLabWorkflowSeparation(t *testing.T) {
	cp := newLabFixture(t)
	ch := cp.newChange(cp.carol, "C")
	r := cp.save(cp.carol, ch.ID, ch.Head.ID, put("a", "1"))
	cp.share(cp.carol, ch.ID, r)
	mismatch := func(code int, body map[string]any, what string) {
		t.Helper()
		if code != 409 || body["reason"] != "workflow_mismatch" {
			t.Fatalf("%s: %d %v", what, code, body)
		}
	}
	code, body := cp.integrate(cp.carol, r, "x")
	mismatch(code, body, "integrate in a checkpoint lab")
	code, body = cp.carol.raw("POST", cp.base+"/changes/"+ch.ID+"/rebase", map[string]any{"expectedHead": r, "targetIntegrationVersion": 1, "idempotencyKey": "x"})
	mismatch(code, body, "rebase in a checkpoint lab")
	code, body = cp.carol.raw("POST", cp.base+"/candidates", map[string]any{"baseChannelVersion": 1, "integrationVersion": 1})
	mismatch(code, body, "integration candidate in a checkpoint lab")
	code, body = cp.carol.raw("POST", cp.base+"/changes", map[string]any{"title": "x", "baseIntegrationVersion": 1})
	mismatch(code, body, "integration base in a checkpoint lab")
	if cp.intVersion() != 1 {
		t.Fatal("integration head moved in a checkpoint lab")
	}

	il := newLabFixtureWith(t, labIntegration)
	var l labOut
	il.carol.do("GET", il.base, nil, &l)
	if l.Workflow != labIntegration {
		t.Fatalf("workflow %q", l.Workflow)
	}
	ich := il.newChange(il.carol, "I") // defaults to the integration head
	var cv labChangeT
	il.carol.do("GET", il.base+"/changes/"+ich.ID, nil, &cv)
	ir := il.save(il.carol, ich.ID, ich.Head.ID, put("a", "1"))
	il.share(il.carol, ich.ID, ir)
	code, body = il.candidate(il.dan, ir)
	mismatch(code, body, "selected-input candidate in an integration lab")
	if n := labCount(t, il.e, `SELECT COUNT(*) FROM lab_candidates`); n != 0 {
		t.Fatal("refused candidate recorded")
	}
	// Defaults: an empty body creates an integration lab; workflows are validated.
	il.e.nativeRepo(il.carol, "fresh")
	if code, body := il.carol.raw("POST", "/api/repos/fresh/lab", map[string]any{"workflow": "both"}); code != 400 {
		t.Fatalf("bad workflow: %d %v", code, body)
	}
	if code, body := il.carol.raw("POST", "/api/repos/fresh/lab", map[string]any{}); code != 201 || body["workflow"] != labIntegration {
		t.Fatalf("default workflow: %d %v", code, body)
	}
	// A promotion of the other workflow's candidate is refused even if one existed.
	il.e.srv.DB.Exec(`INSERT INTO lab_candidates(id, lab_id, revision_id, base_version, base_revision, manifest_hash, policy_version, policy_hash, created_by, created_at)
		SELECT 'cand_forged', id, channel_revision, 1, channel_revision, 'x', 0, '', 1, 't' FROM lab_labs WHERE workflow='integration' LIMIT 1`)
	code, body = il.carol.raw("POST", il.base+"/candidates/cand_forged/promote", map[string]any{"expectedChannelVersion": 1})
	if code != 409 || (body["reason"] != "workflow_mismatch" && body["reason"] != "not_found") {
		t.Fatalf("cross-workflow promotion: %d %v", code, body)
	}
}

// A private rebase doesn't show in what others see of a shared change.
func TestLabRebaseStaysPrivate(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	ch := f.newIntChange(f.carol, "Shared then rebased")
	r1 := f.save(f.carol, ch.ID, ch.Head.ID, put("mine.txt", "1"))
	f.share(f.carol, ch.ID, r1)
	o := f.newIntChange(f.dan, "Other")
	f.mustIntegrate(f.dan, f.save(f.dan, o.ID, o.Head.ID, put("other.txt", "x")))
	code, body := f.carol.raw("POST", f.base+"/changes/"+ch.ID+"/rebase", map[string]any{"expectedHead": r1, "targetIntegrationVersion": f.intVersion(), "idempotencyKey": "rb"})
	if code != 201 {
		t.Fatalf("rebase: %d %v", code, body)
	}
	rebased := revID(body["revision"])
	var view map[string]any
	f.erin.do("GET", f.base+"/changes/"+ch.ID, nil, &view)
	base := view["base"].(map[string]any)
	if base["integrationVersion"].(float64) != 1 {
		t.Fatalf("shared view shows the private rebase: %v", base)
	}
	if code, _ := f.erin.raw("GET", f.base+"/revisions/"+rebased, nil); code != 404 {
		t.Fatal("rebased revision visible")
	}
	var mine map[string]any
	f.carol.do("GET", f.base+"/changes/"+ch.ID, nil, &mine)
	if mine["base"].(map[string]any)["integrationVersion"].(float64) != 2 {
		t.Fatalf("owner view: %v", mine["base"])
	}
}
