package api

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// Continuous Lab tests: the real engine, real SQLite and object store, WorkOS and GitHub
// fakes on loopback. carol administers the hosted repository "notes", dan can write, erin
// can read, frank is a workspace member without a grant, and bob is in another tenant.

type labFixture struct {
	e                       *wenv
	carol, dan, erin, frank client
	bob                     client
	objsDir                 string
	base                    string
}

// newLabFixture is a lab with the v1 checkpoint workflow (see newLabFixtureWith).
func newLabFixture(t *testing.T) *labFixture {
	t.Helper()
	return newLabFixtureWith(t, labCheckpoints)
}

func newLabFixtureWith(t *testing.T, workflow string) *labFixture {
	t.Helper()
	e := newWorkOSEnv(t)
	f := &labFixture{e: e, objsDir: filepath.Join(e.tmp, "continuous")}
	_, f.carol = e.person("user_carol", orgAcme, "")
	_, f.dan = e.person("user_dan", orgAcme, "")
	_, f.erin = e.person("user_erin", orgAcme, "")
	_, f.frank = e.person("user_frank", orgAcme, "")
	_, f.bob = e.person("user_bob", orgBeta, "")
	f.enable()
	e.nativeRepo(f.carol, "notes")
	f.grant("user_dan", "write")
	f.grant("user_erin", "read")
	f.base = "/api/repos/notes/lab"
	if code, body := f.carol.raw("POST", f.base, map[string]any{"workflow": workflow}); code != 201 || body["workflow"] != workflow {
		t.Fatalf("create lab: %d %v", code, body)
	}
	return f
}

func (f *labFixture) enable() {
	o, err := continuous.OpenObjects(f.objsDir)
	if err != nil {
		f.e.t.Fatal(err)
	}
	f.e.srv.SetContinuousLab(o)
}

func (f *labFixture) grant(wid, p string) {
	f.e.t.Helper()
	if code := f.carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid(wid)), map[string]string{"permission": p}, nil); code != 204 {
		f.e.t.Fatalf("grant %s %s: %d", wid, p, code)
	}
}

func (f *labFixture) hook(h func(ctx context.Context, stage string) error) {
	f.e.srv.labHook.Store(&h)
	f.e.t.Cleanup(func() { f.e.srv.labHook.Store(nil) })
}

// restart closes the server and its database and starts a new process-equivalent server
// on the same data directory; clients keep their API tokens.
func (f *labFixture) restart() {
	t, e := f.e.t, f.e
	t.Helper()
	e.ts.Close()
	old := e.srv
	old.DB.Close()
	database, err := db.Open(filepath.Join(e.tmp, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	a, err := auth.New(database, strings.Repeat("s", 40))
	if err != nil {
		t.Fatal(err)
	}
	oa := old.Auth
	a.Mode, a.OAuth, a.APIURL, a.WorkOS = oa.Mode, oa.OAuth, oa.APIURL, oa.WorkOS
	a.IdentityLease, a.IdentityRecheck, a.Now = oa.IdentityLease, oa.IdentityRecheck, oa.Now
	if err := a.ConfigureTenants(context.Background(), []auth.TenantBinding{{Slug: "acme", OrgID: orgAcme}, {Slug: "beta", OrgID: orgBeta}}); err != nil {
		t.Fatal(err)
	}
	bot, _ := gh.NewWithToken("bot-token", oa.APIURL)
	e.srv = &Server{DB: database, MirrorRoot: old.MirrorRoot, Cache: diff.NewCache(1e6), Auth: a, Bot: BotFromToken(bot), Events: NewHub(), PullInterval: -1, Store: old.Store}
	e.ts = httptest.NewServer(e.srv.Routes())
	t.Cleanup(e.ts.Close)
	e.srv.PublicURL, a.PublicURL = e.ts.URL, e.ts.URL
	f.enable()
	for _, c := range []*client{&f.carol, &f.dan, &f.erin, &f.frank, &f.bob} {
		c.base = e.ts.URL
	}
}

type labChangeT struct {
	ID      string        `json:"id"`
	Title   string        `json:"title"`
	IsOwner bool          `json:"isOwner"`
	Head    *RevisionID   `json:"head"`
	Revs    []labRevOut   `json:"revisions"`
	Shared  []labShareOut `json:"shared"`
	Deps    []labDepOut   `json:"dependencies"`
}

func (f *labFixture) newChange(c client, title string) labChangeT {
	f.e.t.Helper()
	var ch labChangeT
	if code := c.do("POST", f.base+"/changes", map[string]any{"title": title}, &ch); code != 201 || ch.Head == nil {
		f.e.t.Fatalf("create change: %d %+v", code, ch)
	}
	return ch
}

var labKeySeq int

func put(path, content string) map[string]any {
	return map[string]any{"op": "put", "path": path, "content": content}
}

// save writes files to a change at head and returns the new head.
func (f *labFixture) save(c client, ch, head string, ops ...map[string]any) string {
	f.e.t.Helper()
	labKeySeq++
	code, body := c.raw("POST", f.base+"/changes/"+ch+"/saves", map[string]any{"expectedHead": head, "idempotencyKey": fmt.Sprintf("k%d", labKeySeq), "operations": ops})
	if code != 201 {
		f.e.t.Fatalf("save: %d %v", code, body)
	}
	return revID(body["revision"])
}

func revID(v any) string {
	m, _ := v.(map[string]any)
	id, _ := m["id"].(map[string]any)
	s, _ := id["id"].(string)
	return s
}

func (f *labFixture) share(c client, ch, rev string) {
	f.e.t.Helper()
	if code, body := c.raw("POST", f.base+"/changes/"+ch+"/shares", map[string]any{"revision": rev}); code != 201 && code != 200 {
		f.e.t.Fatalf("share: %d %v", code, body)
	}
}

func (f *labFixture) head(c client, ch string) string {
	f.e.t.Helper()
	var v labChangeT
	if code := c.do("GET", f.base+"/changes/"+ch, nil, &v); code != 200 || v.Head == nil {
		f.e.t.Fatalf("change: %d", code)
	}
	return v.Head.ID
}

func (f *labFixture) channel() int64 {
	var l labOut
	f.carol.do("GET", f.base, nil, &l)
	return l.Channel.Version
}

func (f *labFixture) file(c client, rev, path string) (int, string) {
	code, body := c.raw("GET", f.base+"/revisions/"+rev+"/file?path="+path, nil)
	s, _ := body["content"].(string)
	return code, s
}

func (f *labFixture) candidate(c client, inputs ...string) (int, map[string]any) {
	return c.raw("POST", f.base+"/candidates", map[string]any{"baseChannelVersion": f.channel(), "inputs": inputs})
}

func (f *labFixture) setPolicy(rules ...map[string]any) {
	f.e.t.Helper()
	var p labPolicy
	f.carol.do("GET", f.base+"/policy", nil, &p)
	if code, body := f.carol.raw("PUT", f.base+"/policy", map[string]any{"expectedVersion": p.Version, "rules": rules}); code != 200 {
		f.e.t.Fatalf("policy: %d %v", code, body)
	}
}

func labCount(t *testing.T, e *wenv, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.srv.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func download(t *testing.T, c client, path string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", c.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestLabOffByDefault(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	e.nativeRepo(carol, "notes")
	var caps map[string]any
	if code := carol.do("GET", "/api/continuous", nil, &caps); code != 200 || caps["enabled"] != false {
		t.Fatalf("capabilities while off: %d %v", code, caps)
	}
	for _, r := range [][2]string{{"GET", "/api/repos/notes/lab"}, {"POST", "/api/repos/notes/lab"}, {"GET", "/api/repos/notes/lab/events"}} {
		if code, body := carol.raw(r[0], r[1], map[string]any{}); code != 404 || body["reason"] != "continuous_disabled" {
			t.Fatalf("%s %s while off: %d %v", r[0], r[1], code, body)
		}
	}
	// Signed out stays signed out: the lab never relaxes authentication.
	resp, _ := download(t, client{t, e.ts.URL, "bogus"}, "/api/continuous")
	if resp.StatusCode != 401 {
		t.Fatalf("anonymous capabilities: %d", resp.StatusCode)
	}
}

func TestLabCreateEligibilityAndRoles(t *testing.T) {
	f := newLabFixture(t)
	var caps map[string]any
	if f.carol.do("GET", "/api/continuous", nil, &caps); caps["enabled"] != true {
		t.Fatalf("capabilities: %v", caps)
	}
	if code, body := f.carol.raw("POST", f.base, map[string]any{}); code != 409 || body["reason"] != "lab_exists" {
		t.Fatalf("second lab: %d %v", code, body)
	}
	// A GitHub-backed repository can't host a lab.
	if code, body := f.carol.raw("GET", "/api/repos/app/lab", nil); code != 404 {
		t.Fatalf("github repo lab: %d %v", code, body)
	}
	f.e.nativeRepo(f.dan, "other")
	if code, body := f.carol.raw("GET", "/api/repos/other/lab", nil); code != 404 || body["reason"] != "repo_not_found" {
		t.Fatalf("lab of a repository carol can't read: %d %v", code, body)
	}
	if code, body := f.dan.raw("GET", "/api/repos/other/lab", nil); code != 404 || body["reason"] != "lab_not_found" || body["canCreate"] != true {
		t.Fatalf("no lab yet: %d %v", code, body)
	}
	f.grant("user_frank", "write")
	f.e.nativeRepo(f.carol, "third")
	// Writers don't create labs, set policy or promote.
	var l labOut
	if f.dan.do("GET", f.base, nil, &l); l.Permission != "write" || l.Channel.Version != 1 {
		t.Fatalf("lab for dan: %+v", l)
	}
	if code, _ := f.dan.raw("PUT", f.base+"/policy", map[string]any{"expectedVersion": 0, "rules": []map[string]any{{"id": "r", "kind": "required_path", "path": "a"}}}); code != 403 {
		t.Fatalf("writer set policy: %d", code)
	}
	if code, _ := f.erin.raw("POST", f.base+"/changes", map[string]any{"title": "x"}); code != 403 {
		t.Fatalf("reader created a change: %d", code)
	}
	if code, _ := f.frank.raw("GET", f.base, nil); code != 200 {
		t.Fatalf("frank now has write: %d", code)
	}
	if code, body := f.bob.raw("GET", f.base, nil); code != 404 || body["reason"] != "repo_not_found" {
		t.Fatalf("other tenant: %d %v", code, body)
	}
	// The lab never touches Git refs.
	if got := refOf(t, f.e, "notes", "main"); !noRef(got) {
		t.Fatalf("lab created a branch: %s", got)
	}
}

// Saves are atomic, idempotent and compare-and-swap on the workspace head.
func TestLabSaveIdempotencyCASAndAtomicity(t *testing.T) {
	f := newLabFixture(t)
	ch := f.newChange(f.carol, "Feature")
	h0 := ch.Head.ID
	path := f.base + "/changes/" + ch.ID + "/saves"
	req := map[string]any{"expectedHead": h0, "idempotencyKey": "save-1", "message": "first",
		"operations": []map[string]any{put("a.txt", "A"), put("dir/b.txt", "B")}}
	code, first := f.carol.raw("POST", path, req)
	if code != 201 || first["replayed"] != false {
		t.Fatalf("save: %d %v", code, first)
	}
	h1 := revID(first["revision"])
	h2 := f.save(f.carol, ch.ID, h1, put("a.txt", "A2"))
	// A lost-response retry gets the original result although the head moved and its
	// expectedHead is now stale.
	code, again := f.carol.raw("POST", path, req)
	if code != 201 || again["replayed"] != true || revID(again["revision"]) != h1 {
		t.Fatalf("replay: %d %v", code, again)
	}
	if f.head(f.carol, ch.ID) != h2 {
		t.Fatal("replay moved the head")
	}
	// Same key, different body.
	req2 := map[string]any{"expectedHead": h0, "idempotencyKey": "save-1", "message": "other", "operations": []map[string]any{put("a.txt", "A")}}
	if code, body := f.carol.raw("POST", path, req2); code != 409 || body["reason"] != "idempotency_mismatch" {
		t.Fatalf("key reuse: %d %v", code, body)
	}
	// Stale head: structured 409, prior revisions retained.
	code, stale := f.carol.raw("POST", path, map[string]any{"expectedHead": h1, "idempotencyKey": "save-2", "operations": []map[string]any{put("a.txt", "lost")}})
	if code != 409 || stale["reason"] != "stale_head" || revID(map[string]any{"id": stale["currentHead"]}) != h2 {
		t.Fatalf("stale: %d %v", code, stale)
	}
	if _, c := f.file(f.carol, h1, "a.txt"); c != "A" {
		t.Fatalf("old revision changed: %q", c)
	}
	// Atomic: one invalid operation and nothing is saved.
	for _, bad := range [][]map[string]any{
		{put("ok.txt", "x"), put(".git/config", "x")},
		{put("ok.txt", "x"), {"op": "delete", "path": "missing.txt"}},
		{put("ok.txt", "x"), put("a.txt/inside", "x")},
		{put("ok.txt", "x"), {"op": "put", "path": "l", "mode": "symlink", "content": "a.txt"}},
	} {
		labKeySeq++
		if code, _ := f.carol.raw("POST", path, map[string]any{"expectedHead": h2, "idempotencyKey": fmt.Sprintf("bad%d", labKeySeq), "operations": bad}); code < 400 || code >= 500 {
			t.Fatalf("bad batch accepted: %d", code)
		}
	}
	if f.head(f.carol, ch.ID) != h2 {
		t.Fatal("a refused batch moved the head")
	}
	if code, _ := f.file(f.carol, h2, "ok.txt"); code != 404 {
		t.Fatal("a refused batch left a file")
	}
	// Concurrent saves on the same head: exactly one wins.
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = f.carol.raw("POST", path, map[string]any{"expectedHead": h2, "idempotencyKey": fmt.Sprintf("race-%d", i), "operations": []map[string]any{put("race.txt", fmt.Sprint(i))}})
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, c := range codes {
		switch c {
		case 201:
			wins++
		case 409:
		default:
			t.Fatalf("concurrent save: %d", c)
		}
	}
	if wins != 1 {
		t.Fatalf("%d concurrent saves won: %v", wins, codes)
	}
	// Only the owner edits; others don't see the change at all.
	if code, body := f.dan.raw("POST", path, map[string]any{"expectedHead": h2, "idempotencyKey": "dan", "operations": []map[string]any{put("x", "y")}}); code != 404 || body["reason"] != "not_found" {
		t.Fatalf("dan saved carol's change: %d %v", code, body)
	}
}

// A failure after objects are stored, or inside the metadata transaction, leaves no
// acknowledged revision; the same request can be retried.
func TestLabFailuresLeaveNoPartialRevision(t *testing.T) {
	f := newLabFixture(t)
	ch := f.newChange(f.carol, "F")
	h0 := ch.Head.ID
	path := f.base + "/changes/" + ch.ID + "/saves"
	req := map[string]any{"expectedHead": h0, "idempotencyKey": "retry-me", "operations": []map[string]any{put("a", "1"), put("b", "2")}}
	revs := func() int { return labCount(t, f.e, `SELECT COUNT(*) FROM lab_revisions WHERE change_id=?`, ch.ID) }
	before := revs()

	f.e.srv.ContinuousLab().Fault = func(string) error { return errors.New("disk full") }
	if code, _ := f.carol.raw("POST", path, req); code != 500 {
		t.Fatalf("object failure: %d", code)
	}
	f.e.srv.ContinuousLab().Fault = nil
	failCommit := true
	f.hook(func(ctx context.Context, stage string) error {
		if stage == "before-commit" && failCommit {
			return errors.New("database failure")
		}
		return nil
	})
	if code, _ := f.carol.raw("POST", path, req); code != 500 {
		t.Fatalf("commit failure: %d", code)
	}
	if revs() != before || f.head(f.carol, ch.ID) != h0 || labCount(t, f.e, `SELECT COUNT(*) FROM lab_idempotency`) != 0 ||
		labCount(t, f.e, `SELECT COUNT(*) FROM lab_events WHERE type='change.saved'`) != 0 {
		t.Fatal("a failed save left metadata behind")
	}
	failCommit = false
	if code, body := f.carol.raw("POST", path, req); code != 201 || body["replayed"] != false {
		t.Fatalf("retry after failure: %d %v", code, body)
	}
}

// Access removed while a save is pending (after its upload) fails it before commit.
func TestLabRevokedWhileSavePending(t *testing.T) {
	f := newLabFixture(t)
	ch := f.newChange(f.dan, "D")
	path := f.base + "/changes/" + ch.ID + "/saves"
	try := func(key string, revoke func()) int {
		f.hook(func(ctx context.Context, stage string) error {
			if stage == "objects-stored" {
				revoke()
			}
			return nil
		})
		code, _ := f.dan.raw("POST", path, map[string]any{"expectedHead": ch.Head.ID, "idempotencyKey": key, "operations": []map[string]any{put("x", key)}})
		f.e.srv.labHook.Store(nil)
		return code
	}
	if code := try("down", func() { f.grant("user_dan", "read") }); code != 403 {
		t.Fatalf("downgraded while pending: %d", code)
	}
	f.grant("user_dan", "write")
	if code := try("gone", func() {
		f.carol.do("DELETE", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid("user_dan")), nil, nil)
	}); code != 404 {
		t.Fatalf("revoked while pending: %d", code)
	}
	if n := labCount(t, f.e, `SELECT COUNT(*) FROM lab_revisions WHERE change_id=?`, ch.ID); n != 1 {
		t.Fatalf("revoked saves committed: %d revisions", n)
	}
	// Removing the workspace member entirely.
	f.grant("user_dan", "write")
	if code := try("member", func() {
		f.e.srv.DB.Exec(`UPDATE tenant_members SET status='removed' WHERE user_id=? AND tenant_id=?`, f.e.uid("user_dan"), f.e.tenant("acme"))
	}); code != 401 {
		t.Fatalf("membership ended while pending: %d", code)
	}
	if n := labCount(t, f.e, `SELECT COUNT(*) FROM lab_revisions WHERE change_id=?`, ch.ID); n != 1 {
		t.Fatalf("saves committed after access ended: %d revisions", n)
	}
}

func (f *labFixture) mustHead(c client, ch string) string { return f.head(c, ch) }

// Sharing is per exact revision; nothing private leaks to other readers.
func TestLabSnapshotPrivacy(t *testing.T) {
	f := newLabFixture(t)
	ch := f.newChange(f.carol, "Secret plan")
	ws := ch.Head.ID
	r1 := f.save(f.carol, ch.ID, ws, put("plan.txt", "v1"))
	r2 := f.save(f.carol, ch.ID, r1, put("plan.txt", "private v2"), put("keys.txt", "hunter2"))
	others := map[string]client{"erin": f.erin, "dan": f.dan}
	revPaths := func(rev string) []string {
		p := f.base + "/revisions/" + rev
		return []string{p, p + "/manifest", p + "/tree", p + "/file?path=plan.txt", p + "/raw?path=plan.txt", p + "/diff"}
	}
	for name, c := range others {
		var list struct{ Changes []labChangeT }
		if c.do("GET", f.base+"/changes", nil, &list); len(list.Changes) != 0 {
			t.Fatalf("%s lists an unshared change: %+v", name, list.Changes)
		}
		if code, body := c.raw("GET", f.base+"/changes/"+ch.ID, nil); code != 404 || body["reason"] != "not_found" {
			t.Fatalf("%s reads an unshared change: %d", name, code)
		}
		for _, rev := range []string{ws, r1, r2} {
			for _, p := range revPaths(rev) {
				if code, _ := c.raw("GET", p, nil); code != 404 {
					t.Fatalf("%s reads private %s: %d", name, p, code)
				}
			}
		}
	}
	// Shared r1: erin sees r1 only; later private saves and title edits don't move it.
	f.share(f.carol, ch.ID, r1)
	r3 := f.save(f.carol, ch.ID, r2, put("plan.txt", "private v3"))
	if code := f.carol.do("PATCH", f.base+"/changes/"+ch.ID, map[string]any{"title": "Renamed privately"}, nil); code != 200 {
		t.Fatalf("patch: %d", code)
	}
	var view labChangeT
	if code := f.erin.do("GET", f.base+"/changes/"+ch.ID, nil, &view); code != 200 {
		t.Fatalf("shared change: %d", code)
	}
	if view.IsOwner || view.Head != nil || view.Title != "Secret plan" || len(view.Revs) != 1 || view.Revs[0].ID.ID != r1 || view.Deps != nil {
		t.Fatalf("shared view: %+v", view)
	}
	raw, _ := json.Marshal(view)
	for _, private := range []string{ws, r2, r3, "Renamed privately"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("shared view leaks %s: %s", private, raw)
		}
	}
	if code, c := f.file(f.erin, r1, "plan.txt"); code != 200 || c != "v1" {
		t.Fatalf("shared file: %d %q", code, c)
	}
	var rv labRevOut
	f.erin.do("GET", f.base+"/revisions/"+r1, nil, &rv)
	if rv.Parents == nil || len(*rv.Parents) != 0 || !rv.Shared {
		t.Fatalf("shared revision exposes private parents: %+v", rv.Parents)
	}
	for _, rev := range []string{ws, r2, r3} {
		for _, p := range revPaths(rev) {
			if code, _ := f.erin.raw("GET", p, nil); code != 404 {
				t.Fatalf("erin reads private %s after share: %d", p, code)
			}
		}
	}
	// A diff can't use a private revision as either side.
	if code, _ := f.erin.raw("GET", f.base+"/revisions/"+r1+"/diff?from="+r2, nil); code != 404 {
		t.Fatalf("diff from private: %d", code)
	}
	// Candidates can't name private revisions, even the creator's own.
	for _, c := range []client{f.dan, f.carol} {
		if code, _ := f.candidate(c, r3); code != 404 && code != 400 {
			t.Fatalf("candidate from a private revision: %d", code)
		}
	}
	// Events: private activity reaches only the owner.
	var evs struct {
		Events []map[string]any
	}
	f.erin.do("GET", f.base+"/events", nil, &evs)
	b, _ := json.Marshal(evs)
	for _, private := range []string{ws, r2, r3} {
		if strings.Contains(string(b), private) {
			t.Fatalf("events leak %s: %s", private, b)
		}
	}
	types := map[string]bool{}
	for _, ev := range evs.Events {
		types[ev["type"].(string)] = true
	}
	if !types["change.shared"] || types["change.saved"] || types["change.created"] || types["change.updated"] {
		t.Fatalf("reader event types: %v", types)
	}
	var mine struct {
		Events []map[string]any
	}
	f.carol.do("GET", f.base+"/events", nil, &mine)
	if len(mine.Events) <= len(evs.Events) {
		t.Fatal("owner doesn't see private events")
	}
	// Other repositories, tenants and workspace members without a grant see nothing.
	f.e.nativeRepo(f.carol, "other")
	f.carol.do("POST", "/api/repos/other/lab", map[string]any{}, nil)
	if code, _ := f.carol.raw("GET", "/api/repos/other/lab/revisions/"+r1, nil); code != 404 {
		t.Fatalf("revision through another repository's lab: %d", code)
	}
	for name, c := range map[string]client{"frank": f.frank, "bob": f.bob} {
		for _, p := range append(revPaths(r1), f.base+"/changes", f.base+"/events") {
			if code, _ := c.raw("GET", p, nil); code != 404 {
				t.Fatalf("%s reads %s: %d", name, p, code)
			}
		}
	}
	// Losing read access hides the owner's own work too.
	dch := f.newChange(f.dan, "Dan's")
	f.carol.do("DELETE", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid("user_dan")), nil, nil)
	if code, _ := f.dan.raw("GET", f.base+"/changes/"+dch.ID, nil); code != 404 {
		t.Fatalf("owner without a grant reads their change: %d", code)
	}
}

// Paths, modes and binary content.
func TestLabPathsModesAndBinary(t *testing.T) {
	f := newLabFixture(t)
	ch := f.newChange(f.carol, "Files")
	path := f.base + "/changes/" + ch.ID + "/saves"
	for _, tc := range []struct {
		ops    []map[string]any
		reason string
	}{
		{[]map[string]any{put("../escape", "x")}, "invalid_path"},
		{[]map[string]any{put("/abs", "x")}, "invalid_path"},
		{[]map[string]any{put("a//b", "x")}, "invalid_path"},
		{[]map[string]any{put("a/.Git/HEAD", "x")}, "invalid_path"},
		{[]map[string]any{put(".unbottle/meta", "x")}, "invalid_path"},
		{[]map[string]any{put("a\\b", "x")}, "invalid_path"},
		{[]map[string]any{{"op": "put", "path": "x", "mode": "symlink", "content": "y"}}, "unsupported_mode"},
		{[]map[string]any{{"op": "put", "path": "x", "mode": "160000", "content": "y"}}, "unsupported_mode"},
		{[]map[string]any{put("README", "a"), put("readme", "b")}, "path_collision"},
		{[]map[string]any{put("lib", "a"), put("lib/x", "b")}, "path_collision"},
		{[]map[string]any{{"op": "put", "path": "x", "content": "a", "contentBase64": "YQ=="}}, "invalid_input"},
		{[]map[string]any{{"op": "put", "path": "x", "contentBase64": "%%%"}}, "invalid_input"},
		{[]map[string]any{{"op": "chmod", "path": "x"}}, "invalid_input"},
		{[]map[string]any{put("x", strings.Repeat("a", continuous.MaxFileBytes+1))}, "too_large"},
	} {
		labKeySeq++
		code, body := f.carol.raw("POST", path, map[string]any{"expectedHead": ch.Head.ID, "idempotencyKey": fmt.Sprintf("p%d", labKeySeq), "operations": tc.ops})
		if body["reason"] != tc.reason || code < 400 {
			t.Fatalf("%v: %d %v", tc.ops[0]["path"], code, body)
		}
	}
	if code, body := f.carol.raw("POST", path, map[string]any{"expectedHead": ch.Head.ID, "idempotencyKey": "srv", "serverPath": "/etc/passwd", "operations": []map[string]any{put("a", "b")}}); code != 400 {
		t.Fatalf("unknown input field accepted: %d %v", code, body)
	}
	bin := []byte{0, 1, 2, 0xff, 0xfe, '\n'}
	head := f.save(f.carol, ch.ID, ch.Head.ID,
		map[string]any{"op": "put", "path": "bin/data.bin", "contentBase64": base64.StdEncoding.EncodeToString(bin)},
		map[string]any{"op": "put", "path": "bin/run.sh", "mode": "executable", "content": "#!/bin/sh\n"},
		put("page.html", "<script>alert(1)</script>"))
	var file map[string]any
	f.carol.do("GET", f.base+"/revisions/"+head+"/file?path=bin/data.bin", nil, &file)
	if file["encoding"] != "base64" || file["content"] != base64.StdEncoding.EncodeToString(bin) || file["sha256"] != "sha256:"+continuous.Digest(bin) {
		t.Fatalf("binary file: %v", file)
	}
	var man struct {
		ManifestHash string
		Entries      []map[string]any
	}
	f.carol.do("GET", f.base+"/revisions/"+head+"/manifest", nil, &man)
	modes := map[string]any{}
	for _, e := range man.Entries {
		modes[e["path"].(string)] = e["mode"]
	}
	if modes["bin/run.sh"] != "executable" || modes["page.html"] != "file" || len(man.Entries) != 3 {
		t.Fatalf("manifest: %v", man.Entries)
	}
	resp, body := download(t, f.carol, f.base+"/revisions/"+head+"/raw?path=page.html")
	h := resp.Header
	if string(body) != "<script>alert(1)</script>" || h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") ||
		h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != "sandbox" || !strings.Contains(h.Get("Cache-Control"), "no-store") {
		t.Fatalf("raw headers: %v", h)
	}
	var tree struct{ Entries []map[string]any }
	f.carol.do("GET", f.base+"/revisions/"+head+"/tree", nil, &tree)
	if len(tree.Entries) != 2 || tree.Entries[0]["type"] != "dir" || tree.Entries[0]["name"] != "bin" || tree.Entries[1]["name"] != "page.html" {
		t.Fatalf("tree: %v", tree.Entries)
	}
	if code, body := f.carol.raw("GET", f.base+"/revisions/"+head+"/file?path=../etc/passwd", nil); code != 400 || body["reason"] != "invalid_path" {
		t.Fatalf("read traversal: %d %v", code, body)
	}
	// A damaged object is never served.
	_, file2 := f.objectFile(t, []byte("#!/bin/sh\n"))
	os.Chmod(file2, 0o600)
	os.WriteFile(file2, []byte("#!/bin/sh\nrm -rf /\n"), 0o600)
	if code, _ := f.carol.raw("GET", f.base+"/revisions/"+head+"/file?path=bin/run.sh", nil); code != 500 {
		t.Fatalf("damaged object served: %d", code)
	}
}

func (f *labFixture) objectFile(t *testing.T, content []byte) (string, string) {
	repo := mustRepo(t, f.e, "notes")
	d := continuous.Digest(content)
	return d, filepath.Join(f.objsDir, "objects", fmt.Sprintf("t%d", repo.TenantID), fmt.Sprintf("r%d", repo.ID), "sha256", d[:2], d[2:])
}

// Adopt composes three-way from the adopted change's base; candidates enforce pinned
// dependencies and report conflicts without changing any saved revision.
func TestLabAdoptCandidatesAndDependencies(t *testing.T) {
	f := newLabFixture(t)
	c1 := f.newChange(f.carol, "API")
	a1 := f.save(f.carol, c1.ID, c1.Head.ID, put("api.txt", "v1"), put("shared.txt", "carol"))
	f.share(f.carol, c1.ID, a1)
	d := f.newChange(f.dan, "UI")
	dh := f.save(f.dan, d.ID, d.Head.ID, put("ui.txt", "ui"), put("shared.txt", "dan"))
	adopt := func(ch, head, rev, key string) (int, map[string]any) {
		return f.dan.raw("POST", f.base+"/changes/"+ch+"/adopt", map[string]any{"revision": rev, "expectedHead": head, "idempotencyKey": key})
	}
	// Differing edits to the same path conflict; both saved revisions are untouched.
	code, body := adopt(d.ID, dh, a1, "ad1")
	if code != 409 || body["reason"] != "conflict" {
		t.Fatalf("conflicting adopt: %d %v", code, body)
	}
	if cs := body["conflicts"].([]any); len(cs) != 1 || cs[0].(map[string]any)["path"] != "shared.txt" || cs[0].(map[string]any)["kind"] != "add_add" {
		t.Fatalf("conflicts: %v", cs)
	}
	if _, c := f.file(f.dan, dh, "shared.txt"); c != "dan" || f.head(f.dan, d.ID) != dh {
		t.Fatal("conflicting adopt changed dan's work")
	}
	if _, c := f.file(f.erin, a1, "shared.txt"); c != "carol" {
		t.Fatal("conflicting adopt changed carol's revision")
	}
	// Resolve by making the same edit: identical edits compose; other paths come along.
	dh = f.save(f.dan, d.ID, dh, put("shared.txt", "carol"))
	code, body = adopt(d.ID, dh, a1, "ad2")
	if code != 201 {
		t.Fatalf("adopt: %d %v", code, body)
	}
	dh = revID(body["revision"])
	if _, c := f.file(f.dan, dh, "api.txt"); c != "v1" {
		t.Fatalf("adopted content: %q", c)
	}
	var dv labChangeT
	f.dan.do("GET", f.base+"/changes/"+d.ID, nil, &dv)
	if len(dv.Deps) != 1 || dv.Deps[0].Revision.ID != a1 {
		t.Fatalf("dependencies: %+v", dv.Deps)
	}
	// Own revisions and unshared ones can't be adopted.
	if code, body := adopt(d.ID, dh, dh, "ad3"); code != 400 || body["reason"] != "own_change" {
		t.Fatalf("adopt own: %d %v", code, body)
	}
	f.share(f.dan, d.ID, dh)

	// Carol moves on privately, then shares a newer revision.
	a2 := f.save(f.carol, c1.ID, a1, put("api.txt", "v2"))
	f.share(f.carol, c1.ID, a2)
	if code, body := f.candidate(f.dan, dh); code != 409 || body["reason"] != "dependency_missing" {
		t.Fatalf("missing dependency: %d %v", code, body)
	}
	if code, body := f.candidate(f.dan, dh, a2); code != 409 || body["reason"] != "dependency_mismatch" {
		t.Fatalf("newer dependency substituted: %d %v", code, body)
	}
	code, body = f.candidate(f.dan, dh, a1)
	if code != 201 {
		t.Fatalf("candidate: %d %v", code, body)
	}
	cand := body["id"].(string)
	candRev := revID(map[string]any{"id": body["revision"]})
	if _, c := f.file(f.erin, candRev, "api.txt"); c != "v1" {
		t.Fatalf("candidate content: %q", c)
	}
	// Later saves don't change the candidate.
	f.save(f.carol, c1.ID, a2, put("api.txt", "v3"))
	var cv labCandOut
	f.erin.do("GET", f.base+"/candidates/"+cand, nil, &cv)
	if cv.ManifestHash != body["manifestHash"] || len(cv.Inputs) != 2 || cv.Status != "pending" {
		t.Fatalf("candidate changed: %+v", cv)
	}
	if _, c := f.file(f.erin, candRev, "api.txt"); c != "v1" {
		t.Fatal("candidate content moved")
	}
	// Two changes editing one path differently can't be combined.
	e1 := f.newChange(f.carol, "E1")
	x1 := f.save(f.carol, e1.ID, e1.Head.ID, put("conf.json", `{"a":1}`))
	f.share(f.carol, e1.ID, x1)
	e2 := f.newChange(f.dan, "E2")
	x2 := f.save(f.dan, e2.ID, e2.Head.ID, put("conf.json", `{"a":2}`))
	f.share(f.dan, e2.ID, x2)
	if code, body := f.candidate(f.dan, x1, x2); code != 409 || body["reason"] != "conflict" {
		t.Fatalf("conflicting candidate: %d %v", code, body)
	}
	// Stale channel version.
	if code, body := f.dan.raw("POST", f.base+"/candidates", map[string]any{"baseChannelVersion": 7, "inputs": []string{x1}}); code != 409 || body["reason"] != "stale_channel" {
		t.Fatalf("stale base: %d %v", code, body)
	}
}

var labBaseRules = []map[string]any{
	{"id": "readme", "kind": "required_path", "path": "README.md"},
	{"id": "schema", "kind": "json_valid", "path": "api/schema.json"},
	{"id": "client", "kind": "json_valid", "path": "web/client.json"},
}

var labVersionRule = map[string]any{"id": "api-version", "kind": "json_pointer_equal",
	"left": map[string]any{"path": "api/schema.json", "pointer": "/version"}, "right": map[string]any{"path": "web/client.json", "pointer": "/apiVersion"}}

// The lifecycle: two individually passing changes whose combination breaks a cross-file
// contract fail validation; a compatible combination passes, is promoted, exported and
// survives a restart. Writers can't spoof results or promote; stale policy and channel
// versions refuse promotion; saves during validation change nothing about the candidate.
func TestLabValidationPromotionAndRestart(t *testing.T) {
	f := newLabFixture(t)
	validate := func(cand string) map[string]any {
		t.Helper()
		code, v := f.dan.raw("POST", f.base+"/candidates/"+cand+"/validate", nil)
		if code != 201 {
			t.Fatalf("validate %s: %d %v", cand, code, v)
		}
		return v
	}
	newCand := func(inputs ...string) string {
		t.Helper()
		code, body := f.candidate(f.dan, inputs...)
		if code != 201 {
			t.Fatalf("candidate %v: %d %v", inputs, code, body)
		}
		return body["id"].(string)
	}
	promote := func(cand string, expected int64) (int, map[string]any) {
		return f.carol.raw("POST", f.base+"/candidates/"+cand+"/promote", map[string]any{"expectedChannelVersion": expected})
	}

	// The base: the API is at version 2 but the client still says 1 (a migration in
	// progress), released before the contract rule existed.
	b := f.newChange(f.carol, "Base")
	bh := f.save(f.carol, b.ID, b.Head.ID, put("README.md", "# notes\n"), put("api/schema.json", `{"version": 2}`), put("web/client.json", `{"apiVersion": 1}`))
	f.share(f.carol, b.ID, bh)
	noPolicy := newCand(bh)
	if code, body := f.dan.raw("POST", f.base+"/candidates/"+noPolicy+"/validate", nil); code != 409 || body["reason"] != "policy_missing" {
		t.Fatalf("validate without policy: %d %v", code, body)
	}
	f.setPolicy(labBaseRules...)
	baseCand := newCand(bh)
	if code, body := f.dan.raw("POST", f.base+"/candidates/"+baseCand+"/validate", map[string]any{"status": "passed"}); code != 400 {
		t.Fatalf("spoofed validation body: %d %v", code, body)
	}
	if code, _ := f.dan.raw("POST", f.base+"/candidates/"+baseCand+"/validations", map[string]any{"status": "passed"}); code != 405 && code != 404 {
		t.Fatalf("validation submission route exists: %d", code)
	}
	if code, _ := f.dan.raw("POST", f.base+"/candidates/"+baseCand+"/promote", map[string]any{"expectedChannelVersion": 1}); code != 403 {
		t.Fatalf("writer promoted: %d", code)
	}
	if code, body := promote(baseCand, 1); code != 409 || body["reason"] != "not_validated" {
		t.Fatalf("promote unvalidated: %d %v", code, body)
	}
	if v := validate(baseCand); v["status"] != "passed" {
		t.Fatalf("base: %v", v)
	}
	if code, body := promote(baseCand, 1); code != 201 {
		t.Fatalf("promote base: %d %v", code, body)
	}
	if f.channel() != 2 {
		t.Fatal("channel didn't advance")
	}

	// The contract rule arrives; carol fixes the client, dan rolls the API back. Each passes
	// alone; together, on different files, the versions disagree again.
	f.setPolicy(append(append([]map[string]any{}, labBaseRules...), labVersionRule)...)
	ca := f.newChange(f.carol, "Client to v2")
	ah := f.save(f.carol, ca.ID, ca.Head.ID, put("web/client.json", `{"apiVersion": 2}`))
	f.share(f.carol, ca.ID, ah)
	cb := f.newChange(f.dan, "API back to v1")
	bh2 := f.save(f.dan, cb.ID, cb.Head.ID, put("api/schema.json", `{"version": 1}`))
	f.share(f.dan, cb.ID, bh2)
	for _, in := range []string{ah, bh2} {
		if v := validate(newCand(in)); v["status"] != "passed" {
			t.Fatalf("individual change %s: %v", in, v)
		}
	}
	bad := newCand(ah, bh2)
	v := validate(bad)
	got := map[string]string{}
	for _, r := range v["results"].([]any) {
		m := r.(map[string]any)
		got[m["rule"].(string)] = m["status"].(string)
	}
	if v["status"] != "failed" || got["api-version"] != "failed" || got["schema"] != "passed" || got["client"] != "passed" || got["readme"] != "passed" {
		t.Fatalf("combined contract: %v", v)
	}
	if code, body := promote(bad, 2); code != 409 || body["reason"] != "validation_failed" {
		t.Fatalf("promote failed candidate: %d %v", code, body)
	}
	if code, _ := f.erin.raw("GET", f.base+"/candidates/"+bad, nil); code != 200 {
		t.Fatal("failed candidate isn't inspectable")
	}

	// A compatible combination: the client fix plus an unrelated feature file.
	cc := f.newChange(f.dan, "Feature")
	fh := f.save(f.dan, cc.ID, cc.Head.ID, put("web/feature.json", `{"needs": 1}`))
	f.share(f.dan, cc.ID, fh)
	good := newCand(ah, fh)
	var cv labCandOut
	f.erin.do("GET", f.base+"/candidates/"+good, nil, &cv)
	manifest := cv.ManifestHash
	// Saves and shares while validation runs don't touch the candidate or its evidence.
	var during string
	f.hook(func(ctx context.Context, stage string) error {
		if stage == "validating" && during == "" {
			during = "pending"
			during = f.save(f.dan, cc.ID, fh, put("web/feature.json", `{"needs": 2}`), put("README.md", "changed"))
			f.share(f.dan, cc.ID, during)
		}
		return nil
	})
	v = validate(good)
	f.e.srv.labHook.Store(nil)
	if v["status"] != "passed" || v["manifestHash"] != manifest || v["scope"] != "declarative-rules-only" || during == "" {
		t.Fatalf("validation: %v (save during: %q)", v, during)
	}
	f.erin.do("GET", f.base+"/candidates/"+good, nil, &cv)
	if cv.ManifestHash != manifest || cv.Inputs[1].Revision.ID != fh || cv.Status != "passed" {
		t.Fatalf("candidate after concurrent save: %+v", cv)
	}
	if code, c := f.file(f.erin, cv.Revision.ID, "web/feature.json"); code != 200 || c != `{"needs": 1}` {
		t.Fatalf("candidate content after save: %q", c)
	}

	// A policy change makes passing candidates stale.
	f.setPolicy(append(append([]map[string]any{}, labBaseRules...), labVersionRule, map[string]any{"id": "feature", "kind": "json_valid", "path": "web/feature.json"})...)
	if code, body := promote(good, 2); code != 409 || body["reason"] != "policy_stale" {
		t.Fatalf("stale policy: %d %v", code, body)
	}
	good = newCand(ah, fh)
	other := newCand(ah, during)
	validate(good)
	if v := validate(other); v["status"] != "passed" {
		t.Fatalf("other: %v", v)
	}
	if code, body := promote(good, 3); code != 409 || body["reason"] != "stale_channel" {
		t.Fatalf("wrong expected version: %d %v", code, body)
	}
	code, rel := promote(good, 2)
	if code != 201 {
		t.Fatalf("promote: %d %v", code, rel)
	}
	if code, again := promote(good, 2); code != 200 || again["id"] != rel["id"] {
		t.Fatalf("promote retry: %d %v", code, again)
	}
	// The other candidate passed on channel v2, but the channel is at v3 now.
	for _, ev := range []int64{2, 3} {
		if code, body := promote(other, ev); code != 409 || body["reason"] != "stale_channel" {
			t.Fatalf("stale candidate promoted (%d): %d %v", ev, code, body)
		}
	}

	relID := rel["id"].(string)
	artifact := rel["artifact"].(map[string]any)
	checkExports := func() {
		t.Helper()
		resp, tarb := download(t, f.erin, f.base+"/releases/"+relID+"/artifact")
		if resp.StatusCode != 200 || "sha256:"+continuous.Digest(tarb) != artifact["sha256"] || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("artifact: %d", resp.StatusCode)
		}
		names := map[string]string{}
		tr := tar.NewReader(bytes.NewReader(tarb))
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			c, _ := io.ReadAll(tr)
			names[h.Name] = string(c)
		}
		if len(names) != 4 || names["web/feature.json"] != `{"needs": 1}` || names["web/client.json"] != `{"apiVersion": 2}` || names["README.md"] != "# notes\n" {
			t.Fatalf("artifact content: %v", names)
		}
		resp, bundle := download(t, f.erin, f.base+"/releases/"+relID+"/git-bundle")
		if resp.StatusCode != 200 {
			t.Fatalf("bundle: %d %s", resp.StatusCode, bundle)
		}
		work := t.TempDir()
		bf := filepath.Join(work, "r.bundle")
		os.WriteFile(bf, bundle, 0o600)
		if out, err := exec.Command("git", "clone", "-q", "-b", "lab-release-2", bf, filepath.Join(work, "c")).CombinedOutput(); err != nil {
			t.Fatalf("clone bundle: %v %s", err, out)
		}
		got, _ := os.ReadFile(filepath.Join(work, "c", "web", "feature.json"))
		head, _ := exec.Command("git", "-C", filepath.Join(work, "c"), "rev-parse", "HEAD").Output()
		if string(got) != `{"needs": 1}` || strings.TrimSpace(string(head)) != resp.Header.Get("X-Unbottle-Git-Commit") {
			t.Fatalf("bundle content %q head %s", got, head)
		}
	}
	checkExports()
	if noRef(refOf(t, f.e, "notes", "main")) == false {
		t.Fatal("promotion touched Git refs")
	}

	// Everything acknowledged survives a restart.
	f.restart()
	var l labOut
	if code := f.erin.do("GET", f.base, nil, &l); code != 200 || l.Channel.Version != 3 || l.LatestRelease == nil || l.LatestRelease.ID != relID || l.Policy.Version != 3 {
		t.Fatalf("after restart: %d %+v", code, l)
	}
	f.erin.do("GET", f.base+"/candidates/"+good, nil, &cv)
	if cv.Status != "promoted" || cv.LatestValidation == nil || cv.LatestValidation.Status != "passed" {
		t.Fatalf("candidate after restart: %+v", cv)
	}
	if _, c := f.file(f.dan, f.mustHead(f.dan, cc.ID), "README.md"); c != "changed" {
		t.Fatalf("saved head after restart: %q", c)
	}
	checkExports()
	if audited(t, f.e.srv, "lab.promoted") != 2 || audited(t, f.e.srv, "lab.policy_updated") != 3 {
		t.Fatal("promotion/policy not audited")
	}
}

func noRef(v string) bool { return v == "" || v == gitx.NullOID }

// An acknowledged save is durable across a restart that reopens the database, and the
// same request retried after the restart is answered from the record.
func TestLabSaveDurableAcrossRestart(t *testing.T) {
	f := newLabFixture(t)
	ch := f.newChange(f.carol, "Durable")
	req := map[string]any{"expectedHead": ch.Head.ID, "idempotencyKey": "durable-1", "operations": []map[string]any{put("a.txt", "kept"), put("b/c.txt", "too")}}
	code, first := f.carol.raw("POST", f.base+"/changes/"+ch.ID+"/saves", req)
	if code != 201 {
		t.Fatalf("save: %d %v", code, first)
	}
	h1 := revID(first["revision"])
	f.restart()
	if f.mustHead(f.carol, ch.ID) != h1 {
		t.Fatal("head lost")
	}
	if _, c := f.file(f.carol, h1, "b/c.txt"); c != "too" {
		t.Fatalf("content lost: %q", c)
	}
	code, again := f.carol.raw("POST", f.base+"/changes/"+ch.ID+"/saves", req)
	if code != 201 || again["replayed"] != true || revID(again["revision"]) != h1 {
		t.Fatalf("retry after restart: %d %v", code, again)
	}
	// The connection used for lab writes goes back to the pool at the normal setting.
	var mode int
	f.e.srv.DB.QueryRow(`PRAGMA synchronous`).Scan(&mode)
	if mode != 1 {
		t.Fatalf("pool connection synchronous=%d, want NORMAL (1)", mode)
	}
}
