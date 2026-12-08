package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func (f *changeFixture) blockLandedRecord() func() {
	f.e.t.Helper()
	if _, err := f.e.srv.DB.Exec(`CREATE TRIGGER block_landed BEFORE UPDATE OF state ON changes WHEN NEW.state='landed' BEGIN SELECT RAISE(ABORT, 'blocked'); END`); err != nil {
		f.e.t.Fatal(err)
	}
	return func() { f.e.srv.DB.Exec(`DROP TRIGGER block_landed`) }
}

func (f *changeFixture) openPR(branch string) int64 {
	f.e.t.Helper()
	mustGit(f.e.t, f.h.clone, f.carol.token, "pull", "-q", "--rebase", "origin", "main")
	mustGit(f.e.t, f.h.clone, "", "checkout", "-q", "-b", branch, "main")
	f.h.commit(f.e.t, branch+".txt", "f\n", branch)
	mustGit(f.e.t, f.h.clone, f.carol.token, "push", "-q", "origin", branch)
	mustGit(f.e.t, f.h.clone, "", "checkout", "-q", "main")
	var pr PR
	if code := f.carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": branch, "headRef": branch, "baseRef": "main"}, &pr); code != 201 {
		f.e.t.Fatalf("PR %s: %d", branch, code)
	}
	return pr.ID
}

func (f *changeFixture) prBase(id int64) string {
	var base string
	f.e.srv.DB.QueryRow(`SELECT base_sha FROM prs WHERE id=?`, id).Scan(&base)
	return base
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestChangeUnrecordedLandBlocksSavesUntilSettled(t *testing.T) {
	f := newChangeFixture(t)
	pr := f.openPR("feat")
	ch := f.create(f.dan, "Recorded later")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("late.txt", "late\n"))
	unblock := f.blockLandedRecord()
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 202 || body["recorded"] != false || body["commit"] != f.tip() {
		t.Fatalf("land with the record refused: %d %v", code, body)
	}
	moved := f.tip()
	if code, body := f.save(f.dan, ch.ID, ch.Head, put("after.txt", "x\n")); code != 409 || body["reason"] != "landing" {
		t.Fatalf("save while the land is unsettled: %d %v", code, body)
	}
	if code, body := f.sync(f.dan, ch.ID, ch.Head); code != 409 || body["reason"] != "landing" {
		t.Fatalf("sync while the land is unsettled: %d %v", code, body)
	}
	unblock()
	f.e.srv.DisableChanges()
	f.enable()
	got := f.get(f.dan, ch.ID)
	if got.State != "landed" || got.LandedCommit != moved || got.Head != ch.Head {
		t.Fatalf("after restart: %+v, branch at %s", got, moved)
	}
	eventually(t, "the PR refresh after recovery", func() bool { return f.prBase(pr) == moved })
	var tenant int64
	var detail string
	f.e.srv.DB.QueryRow(`SELECT tenant_id, detail FROM audit_log WHERE action='change.landed'`).Scan(&tenant, &detail)
	if tenant != f.e.tenant("acme") || !strings.Contains(detail, `"recovered":true`) || !strings.Contains(detail, fmt.Sprintf(`"by":%d`, f.e.uid("user_dan"))) {
		t.Fatalf("recovered audit: tenant %d detail %s", tenant, detail)
	}
	var refs string
	f.e.srv.DB.QueryRow(`SELECT detail FROM audit_log WHERE action='repo.refs_updated' AND detail LIKE '%"source":"change"%' AND tenant_id=?`, tenant).Scan(&refs)
	if !strings.Contains(refs, moved) || !strings.Contains(refs, ch.Base) {
		t.Fatalf("recovered ref audit: %q", refs)
	}
}

func TestChangeLandSettlesInterruptedLandOfSameChange(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Settle by landing")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("s.txt", "s\n"))
	unblock := f.blockLandedRecord()
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 202 || body["commit"] != f.tip() {
		t.Fatalf("land with the record refused: %d %v", code, body)
	}
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 202 || body["commit"] != f.tip() {
		t.Fatalf("the same land while its record is refused: %d %v", code, body)
	}
	unblock()
	eventually(t, "the land queue to record the land", func() bool { return f.get(f.dan, ch.ID).State == "landed" })
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 || body["commit"] != f.tip() || body["replayed"] != true {
		t.Fatalf("landing again once recorded: %d %v", code, body)
	}
	if n := gitIn(t, f.mainDir(), "rev-list", "--count", ch.Base+"..main"); n != "1" {
		t.Fatalf("%s commits landed", n)
	}
}

func TestChangeRefreshSerializesWithPushes(t *testing.T) {
	f := newChangeFixture(t)
	pr := f.openPR("feat")
	ch := f.create(f.dan, "Before a push")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("l.txt", "l\n"))
	inRefresh, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "pr-refresh" {
			once.Do(func() { close(inRefresh); <-release })
		}
		return nil
	})
	if code, _ := f.land(f.dan, ch.ID, ch.Head); code != 200 {
		t.Fatalf("land: %d", code)
	}
	<-inRefresh
	waiters := f.e.refLockWaiters(t, mustRepo(t, f.e, "notes").ID)
	pushed := make(chan error, 1)
	go func() {
		work := t.TempDir()
		if out, err := gitAuth(t, work, f.carol.token, "clone", "-q", f.h.url, "p"); err != nil {
			pushed <- fmt.Errorf("%v %s", err, out)
			return
		}
		writeFile(t, work+"/p", "pushed.txt", "p\n")
		gitAuth(t, work+"/p", "", "add", "-A")
		gitAuth(t, work+"/p", "", "commit", "-qm", "push during refresh")
		out, err := gitAuth(t, work+"/p", f.carol.token, "push", "-q", "origin", "HEAD:main")
		if err != nil {
			err = fmt.Errorf("%v %s", err, out)
		}
		pushed <- err
	}()
	select {
	case err := <-pushed:
		t.Fatalf("a push completed while a land refresh held the repository: %v", err)
	case <-waiters:
	case <-time.After(hangGuard):
		t.Fatalf("the push neither finished nor waited for the repository's lock within %s", hangGuard)
	}
	close(release)
	if err := <-pushed; err != nil {
		t.Fatal(err)
	}
	eventually(t, "the PR to follow the push", func() bool { return f.prBase(pr) == f.tip() })
	f.e.branchRefreshesIdle(t)
	if f.prBase(pr) != f.tip() {
		t.Fatal("an older refresh overwrote the PR after the push")
	}
}

func readEvents(t *testing.T, c client) (<-chan string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", c.base+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 64)
	connected := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			switch {
			case sc.Text() == ": connected":
				close(connected)
			case strings.HasPrefix(sc.Text(), "data:"):
				got <- sc.Text()
			}
		}
	}()
	select {
	case <-connected:
	case <-time.After(hangGuard):
		t.Fatal("the event stream never said it was connected")
	}
	return got, func() { cancel(); resp.Body.Close() }
}

func TestChangeEventsOnlyReachReaders(t *testing.T) {
	f := newChangeFixture(t)
	frank, stopFrank := readEvents(t, f.frank)
	defer stopFrank()
	erin, stopErin := readEvents(t, f.erin)
	defer stopErin()
	ch := f.create(f.dan, "Visible to readers")
	select {
	case ev := <-erin:
		if !strings.Contains(ev, `"changes"`) {
			t.Fatalf("reader event: %s", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a reader got no change event")
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("e.txt", "e\n"))
	failed := false
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-commit" && !failed {
			failed = true
			return errInjected
		}
		return nil
	})
	if code, _ := f.land(f.dan, ch.ID, ch.Head); code != 200 {
		t.Fatalf("land recorded by recovery: %d", code)
	}
	changesSeen := 0
	timeout := time.After(time.Second)
	for done := false; !done; {
		select {
		case ev := <-erin:
			if strings.Contains(ev, `"changes"`) {
				changesSeen++
			}
		case <-timeout:
			done = true
		}
	}
	if changesSeen != 1 {
		t.Fatalf("a reader got %d change events for one land", changesSeen)
	}
	select {
	case ev := <-frank:
		t.Fatalf("a member without a grant got %s", ev)
	default:
	}
}

func TestChangeQueuedLandRechecksAccess(t *testing.T) {
	f := newChangeFixture(t)
	_, gina := f.e.person("user_gina", orgAcme, "")
	f.grant("user_gina", "write")
	first := f.create(f.dan, "First")
	first = f.mustSave(f.dan, first.ID, first.Head, put("README.md", "# first\n"))
	second := f.create(f.dan, "Second")
	second = f.mustSave(f.dan, second.ID, second.Head, put("README.md", "# second\n"))
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-copied" {
			once.Do(func() { close(held); <-release })
		}
		return nil
	})
	done := make(chan int, 1)
	go func() {
		code, _, _ := reqJSON(context.Background(), f.dan, "POST", f.base+"/"+first.ID+"/land", map[string]any{"expectedHead": first.Head}, nil)
		done <- code
	}()
	<-held
	type answer struct {
		code int
		body []byte
	}
	queued := make(chan answer, 1)
	go func() {
		code, body, _ := reqJSON(context.Background(), gina, "POST", f.base+"/"+second.ID+"/land", map[string]any{"expectedHead": second.Head}, nil)
		queued <- answer{code, body}
	}()
	f.e.landQueued(t)
	if code := f.carol.do("DELETE", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid("user_gina")), nil, nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	close(release)
	if code := <-done; code != 200 {
		t.Fatalf("first land: %d", code)
	}
	a := <-queued
	if a.code != 404 || strings.Contains(string(a.body), "README") || !strings.Contains(string(a.body), "repo_not_found") {
		t.Fatalf("a revoked writer's queued land: %d %s", a.code, a.body)
	}

	pending := f.create(f.dan, "Pending intent")
	pending = f.mustSave(f.dan, pending.ID, pending.Head, put("p.txt", "p\n"))
	f.grant("user_gina", "write")
	f.e.srv.DB.Exec(`UPDATE changes SET landing=? WHERE id=?`, pending.Head, pending.ID)
	held2, release2 := make(chan struct{}), make(chan struct{})
	var once2 sync.Once
	third := f.create(f.dan, "Third")
	third = f.mustSave(f.dan, third.ID, third.Head, put("t.txt", "t\n"))
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-copied" {
			once2.Do(func() { close(held2); <-release2 })
		}
		return nil
	})
	go func() {
		code, _, _ := reqJSON(context.Background(), f.dan, "POST", f.base+"/"+third.ID+"/land", map[string]any{"expectedHead": third.Head}, nil)
		done <- code
	}()
	<-held2
	go func() {
		code, body, _ := reqJSON(context.Background(), gina, "POST", f.base+"/"+pending.ID+"/land", map[string]any{"expectedHead": pending.Head}, nil)
		queued <- answer{code, body}
	}()
	f.e.landQueued(t)
	if code := f.carol.do("DELETE", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid("user_gina")), nil, nil); code != 204 {
		t.Fatalf("revoke again: %d", code)
	}
	close(release2)
	<-done
	if a := <-queued; a.code != 404 || strings.Contains(string(a.body), "landedCommit") {
		t.Fatalf("a revoked writer's queued land: %d %s", a.code, a.body)
	}
	eventually(t, "the land queue to settle the stale intent", func() bool {
		return changeCount(t, f.e, `SELECT COUNT(*) FROM changes WHERE id=? AND landing<>''`, pending.ID) == 0
	})
	if got := f.get(f.dan, pending.ID); got.State != "open" || got.Head != pending.Head {
		t.Fatalf("settling a stale intent changed the change: %+v", got)
	}
}

func TestChangeRequestBodiesAreBoundedAndAuthorizedFirst(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Bodies")
	p := f.base + "/" + ch.ID
	for _, route := range []string{p + "/saves", p + "/sync", p + "/land", f.base} {
		for _, c := range []client{f.frank, f.bob} {
			req, _ := http.NewRequest("POST", c.base+route, strings.NewReader("{"))
			req.Header.Set("Authorization", "Bearer "+c.token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 404 {
				t.Errorf("malformed body to %s without access: %d, want 404", route, resp.StatusCode)
			}
		}
	}
	body := `{"expectedHead":"` + ch.Head + `","idempotencyKey":"pad","operations":[{"op":"put","path":"x","content":"x"}]}`
	req, _ := http.NewRequest("POST", f.dan.base+p+"/saves", io.MultiReader(strings.NewReader(body), bytes.NewReader(bytes.Repeat([]byte(" "), changeMaxRequestBytes))))
	req.Header.Set("Authorization", "Bearer "+f.dan.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 413 || f.get(f.dan, ch.ID).Saves != 0 {
		t.Fatalf("a body padded past the limit: %d", resp.StatusCode)
	}
	if code, b := f.dan.raw("POST", p+"/saves", json.RawMessage(body+`{}`)); code != 400 || f.get(f.dan, ch.ID).Saves != 0 {
		t.Fatalf("two JSON values: %d %v", code, b)
	}
	envelope := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save_change","arguments":{"repo":"notes","change":"` + ch.ID +
		`","expectedHead":"` + ch.Head + `","idempotencyKey":"mcp-big","operations":[{"op":"put","path":"big","content":"`
	req, _ = http.NewRequest("POST", f.dan.base+"/mcp", io.MultiReader(strings.NewReader(envelope), bytes.NewReader(bytes.Repeat([]byte("x"), mcpMaxRequestBytes)), strings.NewReader(`"}]}}}`)))
	req.Header.Set("Authorization", "Bearer "+f.dan.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reply, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 400 || f.get(f.dan, ch.ID).Saves != 0 {
		t.Fatalf("an oversized MCP request: %d %.200s", resp.StatusCode, reply)
	}
	cs, err := mcpSession(t, f.e.ts.URL, f.dan.token)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("y", 6<<20)
	res := callTool(t, cs, "save_change", map[string]any{"repo": "notes", "change": ch.ID, "expectedHead": ch.Head, "idempotencyKey": "mcp-6mib",
		"operations": []any{put("six.txt", big)}})
	if res.IsError || f.get(f.dan, ch.ID).Saves != 1 {
		t.Fatalf("a 6 MiB file over MCP: %.300s", resultText(res))
	}
}

func mcpError(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("MCP error is not structured: %s", text)
	}
	return out
}

func TestChangeMCPErrorsAndReplaysMatchREST(t *testing.T) {
	f := newChangeFixture(t)
	cs, err := mcpSession(t, f.e.ts.URL, f.dan.token)
	if err != nil {
		t.Fatal(err)
	}
	ch := f.create(f.dan, "Conflicts")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("README.md", "# dan\n"))
	res := callTool(t, cs, "save_change", map[string]any{"repo": "notes", "change": ch.ID, "expectedHead": "stale", "idempotencyKey": "m1", "operations": []any{put("x", "x")}})
	if e := mcpError(t, resultText(res)); !res.IsError || e["reason"] != "stale_head" || e["currentHead"] != ch.Head {
		t.Fatalf("stale save over MCP: %v", e)
	}
	f.pushMain("README.md", "# carol\n")
	res = callTool(t, cs, "sync_change", map[string]any{"repo": "notes", "change": ch.ID, "expectedHead": ch.Head, "idempotencyKey": "m2"})
	if e := mcpError(t, resultText(res)); !res.IsError || e["reason"] != "conflict" || fmt.Sprint(e["conflicts"]) != "[README.md]" || fmt.Sprint(e["unresolved"]) != "[README.md]" {
		t.Fatalf("conflicting sync over MCP: %v", e)
	}

	clean := f.create(f.dan, "Clean")
	clean = f.mustSave(f.dan, clean.ID, clean.Head, put("c.txt", "c\n"))
	code, body := f.dan.raw("POST", f.base+"/"+clean.ID+"/sync", map[string]any{"expectedHead": clean.Head, "idempotencyKey": "same"})
	if code != 200 || body["synced"] != false {
		t.Fatalf("no-op sync: %d %v", code, body)
	}
	f.pushMain("c.txt", "theirs\n")
	code, body = f.dan.raw("POST", f.base+"/"+clean.ID+"/sync", map[string]any{"expectedHead": clean.Head, "idempotencyKey": "same"})
	if code != 200 || body["replayed"] != true || body["synced"] != false || f.get(f.dan, clean.ID).Head != clean.Head {
		t.Fatalf("no-op sync replay after the target moved: %d %v", code, body)
	}
	res = callTool(t, cs, "sync_change", map[string]any{"repo": "notes", "change": clean.ID, "expectedHead": clean.Head, "idempotencyKey": "same"})
	if res.IsError || !strings.Contains(resultText(res), `"replayed":true`) {
		t.Fatalf("the same sync over MCP: %s", resultText(res))
	}
	other := f.create(f.dan, "Other")
	other = f.mustSave(f.dan, other.ID, other.Head, put("o.txt", "o\n"))
	f.pushMain("elsewhere.txt", "e\n")
	code, body = f.dan.raw("POST", f.base+"/"+other.ID+"/sync", map[string]any{"expectedHead": other.Head, "idempotencyKey": "rest-then-mcp"})
	if code != 201 {
		t.Fatalf("clean sync: %d %v", code, body)
	}
	res = callTool(t, cs, "sync_change", map[string]any{"repo": "notes", "change": other.ID, "expectedHead": other.Head, "idempotencyKey": "rest-then-mcp"})
	if res.IsError || !strings.Contains(resultText(res), `"replayed":true`) {
		t.Fatalf("a REST sync replayed over MCP: %s", resultText(res))
	}

	secret := f.e.srv.MirrorRoot + "/secret-path"
	f.hook(func(_ context.Context, stage string) error {
		if stage == "objects-written" {
			return fmt.Errorf("writing %s failed", secret)
		}
		return nil
	})
	cur := f.get(f.dan, other.ID)
	res = callTool(t, cs, "save_change", map[string]any{"repo": "notes", "change": other.ID, "expectedHead": cur.Head, "idempotencyKey": "m-internal", "operations": []any{put("z", "z")}})
	if e := mcpError(t, resultText(res)); !res.IsError || strings.Contains(resultText(res), "secret-path") || e["reason"] != "internal" {
		t.Fatalf("an internal error over MCP: %s", resultText(res))
	}
}

func TestChangeSyncResolvesFileDirectoryAndManyConflicts(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "File where a directory lands")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("collision", "mine\n"))
	f.pushMain("collision/child.txt", "theirs\n")
	code, body := f.sync(f.dan, ch.ID, ch.Head)
	if code != 409 {
		t.Fatalf("file/directory sync: %d %v", code, body)
	}
	var ops []map[string]any
	for _, p := range body["conflicts"].([]any) {
		if p != "collision" {
			ops = append(ops, del(p.(string)))
		}
	}
	ops = append(ops, del("collision/child.txt"), put("collision", "resolved\n"))
	if code, body := f.sync(f.dan, ch.ID, ch.Head, ops...); code != 201 {
		t.Fatalf("resolving with the involved paths: %d %v", code, body)
	}
	resolved := f.get(f.dan, ch.ID)
	if tree := gitIn(t, f.storeDir(), "ls-tree", "--name-only", resolved.Head); strings.Contains(tree, "~") || f.fileAt(f.dan, ch.ID, "head", "collision") != "resolved\n" {
		t.Fatalf("resolved tree:\n%s", tree)
	}

	many := f.create(f.dan, "Many conflicts")
	var mine, theirs []map[string]any
	for i := 0; i < changeMaxConflicts+1; i++ {
		mine = append(mine, put(fmt.Sprintf("many/f%03d.txt", i), "mine\n"))
		theirs = append(theirs, put(fmt.Sprintf("many/f%03d.txt", i), "theirs\n"))
	}
	base := f.mustSave(f.dan, many.ID, many.Head, put("many/seed.txt", "s\n"))
	if code, _ := f.land(f.dan, base.ID, base.Head); code != 200 {
		t.Fatal("seed land")
	}
	writer := f.create(f.carol, "Theirs")
	writer = f.mustSave(f.carol, writer.ID, writer.Head, theirs...)
	ours := f.create(f.dan, "Ours")
	ours = f.mustSave(f.dan, ours.ID, ours.Head, mine...)
	if code, _ := f.land(f.carol, writer.ID, writer.Head); code != 200 {
		t.Fatal("their land")
	}
	var resolutions []map[string]any
	for i := 0; i < changeMaxConflicts+1; i++ {
		resolutions = append(resolutions, put(fmt.Sprintf("many/f%03d.txt", i), "both\n"))
	}
	if code, body := f.sync(f.dan, ours.ID, ours.Head, resolutions...); code != 201 {
		t.Fatalf("resolving %d conflicts at once: %d %v", len(resolutions), code, body["reason"])
	}
}

func TestChangeConcurrentSavesSeeEachOthersOverlap(t *testing.T) {
	f := newChangeFixture(t)
	a := f.create(f.dan, "A")
	b := f.create(f.carol, "B")
	var arrived sync.WaitGroup
	arrived.Add(2)
	gate := make(chan struct{})
	f.hook(func(_ context.Context, stage string) error {
		if stage == "objects-written" {
			arrived.Done()
			<-gate
		}
		return nil
	})
	results := make([]changeWriteT, 2)
	var wg sync.WaitGroup
	for i, job := range []struct {
		c  client
		ch changeT
	}{{f.dan, a}, {f.carol, b}} {
		wg.Add(1)
		go func(i int, c client, ch changeT) {
			defer wg.Done()
			reqJSON(context.Background(), c, "POST", f.base+"/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head, "idempotencyKey": nextKey(),
				"operations": []map[string]any{put("shared.txt", fmt.Sprint(i))}}, &results[i])
		}(i, job.c, job.ch)
	}
	arrived.Wait()
	writer, err := f.e.srv.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	close(gate)
	time.Sleep(time.Second)
	writer.ExecContext(context.Background(), `ROLLBACK`)
	writer.Close()
	wg.Wait()
	if results[0].Change.Status == nil || results[1].Change.Status == nil {
		t.Fatalf("saves failed: %+v", results)
	}
	seen := len(results[0].Change.Status.Overlaps) + len(results[1].Change.Status.Overlaps)
	if seen != 1 {
		t.Fatal("neither concurrent save saw the other's overlap")
	}
}

func (f *changeFixture) refusedAsNothing(c client, ch changeT, what string) {
	f.e.t.Helper()
	got := f.get(c, ch.ID)
	if s := got.Status; s.Landable || fmt.Sprint(s.Blockers) != "[nothing_to_land]" {
		f.e.t.Fatalf("%s: status %+v", what, s)
	}
	tip := f.tip()
	if code, body := f.land(c, ch.ID, got.Head); code != 409 || body["reason"] != "nothing_to_land" || f.tip() != tip {
		f.e.t.Fatalf("%s: land %d %v", what, code, body)
	}
}

func TestChangeNothingToLand(t *testing.T) {
	f := newChangeFixture(t)
	f.refusedAsNothing(f.dan, f.create(f.dan, "No saves"), "no saves")

	synced := f.create(f.dan, "Only synced")
	f.pushMain("pushed.txt", "p\n")
	if code, body := f.sync(f.dan, synced.ID, synced.Head); code != 201 {
		t.Fatalf("clean sync: %d %v", code, body)
	}
	f.refusedAsNothing(f.dan, synced, "no saves then a clean sync")

	reverted := f.create(f.dan, "Reverted")
	reverted = f.mustSave(f.dan, reverted.ID, reverted.Head, put("tmp.txt", "x\n"))
	reverted = f.mustSave(f.dan, reverted.ID, reverted.Head, del("tmp.txt"))
	f.refusedAsNothing(f.dan, reverted, "saves that were reverted")

	first := f.create(f.dan, "First")
	first = f.mustSave(f.dan, first.ID, first.Head, put("same.txt", "same\n"))
	twin := f.create(f.carol, "Twin")
	twin = f.mustSave(f.carol, twin.ID, twin.Head, put("same.txt", "same\n"))
	if code, _ := f.land(f.dan, first.ID, first.Head); code != 200 {
		t.Fatal("first land")
	}
	f.refusedAsNothing(f.carol, twin, "saves identical to a landed change")

	real := f.create(f.dan, "Real")
	real = f.mustSave(f.dan, real.ID, real.Head, put("real.txt", "r\n"))
	if s := real.Status; !s.Landable {
		t.Fatalf("a real edit: %+v", s)
	}
	if code, _ := f.land(f.dan, real.ID, real.Head); code != 200 {
		t.Fatal("a real edit should land")
	}
}

func TestChangeRecoveryKeepsIntentWhenAncestryIsUnknown(t *testing.T) {
	f := newChangeFixture(t)
	repo, err := f.e.srv.loadRepo(context.Background(), "name='notes'")
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.e.srv.mirror(repo)
	if err != nil {
		t.Fatal(err)
	}
	f.pushMain("later.txt", "l\n")
	tip := f.tip()
	parent := gitIn(t, f.mainDir(), "rev-parse", tip+"^")
	tree := gitIn(t, f.mainDir(), "rev-parse", tip+"^{tree}")
	for _, c := range []struct {
		commit string
		landed bool
		fails  bool
	}{{tip, true, false}, {parent, true, false}, {tree, false, true}} {
		landed, err := landedOn(context.Background(), m, c.commit, tip)
		if landed != c.landed || (err != nil) != c.fails {
			t.Errorf("%s on %s: %v %v", c.commit, tip, landed, err)
		}
	}
	ch := f.create(f.dan, "Unknown")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("u.txt", "u\n"))
	f.e.srv.DB.Exec(`UPDATE changes SET landing=? WHERE id=?`, tree, ch.ID)
	before := f.tip()
	if a := f.landAnswer(ch.ID, ch.Head); a.code != 503 || a.retryAfter != "1" || f.tip() != before {
		t.Fatalf("land with an unknown intent: %d %v", a.code, a.body)
	}
	if changeCount(t, f.e, `SELECT COUNT(*) FROM changes WHERE id=? AND landing<>''`, ch.ID) != 1 {
		t.Fatal("an intent whose outcome is unknown was cleared")
	}
}

func mcpPost(t *testing.T, c client, body io.Reader) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", c.base+"/mcp", body)
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func unescapedJSON(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (f *changeFixture) restSaveAsSent(t *testing.T, ch changeT, key string, ops []any) (int, string) {
	t.Helper()
	body := unescapedJSON(t, map[string]any{"expectedHead": ch.Head, "idempotencyKey": key, "operations": ops})
	req, _ := http.NewRequest("POST", f.dan.base+f.base+"/"+ch.ID+"/saves", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.dan.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	reason, _ := out["reason"].(string)
	return resp.StatusCode, reason
}

func (f *changeFixture) mcpSaveAsSent(t *testing.T, ch changeT, key string, ops []any) (bool, string) {
	t.Helper()
	body := unescapedJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "save_change",
		"arguments": map[string]any{"repo": "notes", "change": ch.ID, "expectedHead": ch.Head, "idempotencyKey": key, "operations": ops}}})
	code, reply := mcpPost(t, f.dan, bytes.NewReader(body))
	if code != 200 {
		return true, fmt.Sprintf("http %d", code)
	}
	var out struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(reply, &out); err != nil {
		t.Fatalf("MCP reply: %.300s", reply)
	}
	if !out.Result.IsError {
		return false, ""
	}
	var e map[string]any
	json.Unmarshal([]byte(out.Result.Content[0].Text), &e)
	reason, _ := e["reason"].(string)
	return true, reason
}

func TestChangeSizeIsMeasuredAsSent(t *testing.T) {
	f := newChangeFixture(t)
	angle := []any{put("angle.txt", strings.Repeat("<", 6<<20))}
	restCh := f.create(f.dan, "REST")
	if code, reason := f.restSaveAsSent(t, restCh, "angle", angle); code != 201 {
		t.Fatalf("6 MiB of < over REST: %d %s", code, reason)
	}
	mcpCh := f.create(f.dan, "MCP")
	if failed, reason := f.mcpSaveAsSent(t, mcpCh, "angle-mcp", angle); failed {
		t.Fatalf("6 MiB of < over MCP: %s", reason)
	}
	if gitIn(t, f.storeDir(), "rev-parse", f.get(f.dan, mcpCh.ID).Head+":angle.txt") != gitIn(t, f.storeDir(), "rev-parse", f.get(f.dan, restCh.ID).Head+":angle.txt") {
		t.Fatal("REST and MCP stored different content")
	}

	var big []any
	for i := 0; i < 5; i++ {
		big = append(big, put(fmt.Sprintf("big%d.txt", i), strings.Repeat("a", 13<<19)))
	}
	restBig := f.create(f.dan, "REST big")
	if code, reason := f.restSaveAsSent(t, restBig, "big", big); code != 413 || reason != "too_large" {
		t.Fatalf("a request over 32 MiB over REST: %d %s", code, reason)
	}
	mcpBig := f.create(f.dan, "MCP big")
	if failed, reason := f.mcpSaveAsSent(t, mcpBig, "big-mcp", big); !failed || reason != "too_large" {
		t.Fatalf("arguments over 32 MiB over MCP: %v %s", failed, reason)
	}
	if f.get(f.dan, restBig.ID).Saves != 0 || f.get(f.dan, mcpBig.ID).Saves != 0 {
		t.Fatal("an oversized save was applied")
	}

	cur := f.get(f.dan, restCh.ID)
	if code, body := f.dan.raw("POST", f.base+"/"+restCh.ID+"/saves", map[string]any{"repo": "other", "expectedHead": cur.Head,
		"idempotencyKey": "wrong-repo", "operations": []any{put("x", "x")}}); code != 400 {
		t.Fatalf("a body naming another repository: %d %v", code, body)
	}
}

func TestMCPRequestLimitFollowsTheSwitch(t *testing.T) {
	f := newChangeFixture(t)
	ping := func() int {
		pad := strings.Repeat("p", 5<<20)
		code, _ := mcpPost(t, f.dan, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":{"pad":"`+pad+`"}}}`))
		return code
	}
	if code := ping(); code != 200 {
		t.Fatalf("a 5 MiB MCP request with changes on: %d", code)
	}
	f.e.srv.DisableChanges()
	if code := ping(); code != 413 {
		t.Fatalf("a 5 MiB MCP request with changes off: %d, want the SDK's 413", code)
	}
}
