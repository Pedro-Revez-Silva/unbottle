package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type ctProxy struct {
	URL  string
	mu   sync.Mutex
	hook func(req *http.Request, body []byte, resp *http.Response) error
}

func (p *ctProxy) set(h func(req *http.Request, body []byte, resp *http.Response) error) {
	p.mu.Lock()
	p.hook = h
	p.mu.Unlock()
}

type ctBodyKey struct{}

func (e *ctEnv) proxy() *ctProxy {
	e.t.Helper()
	upstream, _ := url.Parse(e.server)
	p := &ctProxy{}
	rp := httputil.NewSingleHostReverseProxy(upstream)
	rp.ModifyResponse = func(resp *http.Response) error {
		p.mu.Lock()
		h := p.hook
		p.mu.Unlock()
		if h == nil {
			return nil
		}
		body, _ := resp.Request.Context().Value(ctBodyKey{}).([]byte)
		return h(resp.Request, body, resp)
	}
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if conn, _, herr := w.(http.Hijacker).Hijack(); herr == nil {
			conn.Close()
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), ctBodyKey{}, body))
		rp.ServeHTTP(w, r)
	}))
	e.t.Cleanup(srv.Close)
	p.URL = srv.URL
	return p
}

func failWith(resp *http.Response, code int) error {
	resp.Body.Close()
	resp.StatusCode = code
	resp.Status = fmt.Sprintf("%d injected", code)
	resp.Body = io.NopCloser(strings.NewReader(`{"error":"injected failure"}`))
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	return nil
}

var errDrop = errors.New("dropping the answer")

func (e *ctEnv) mustAt(server string, args ...string) string {
	e.t.Helper()
	out, err := e.runAt(server, args...)
	if err != nil {
		e.t.Fatalf("unbottle change %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (e *ctEnv) failsAt(server, reason string, args ...string) map[string]any {
	e.t.Helper()
	out, err := e.runAt(server, append(args, "-json")...)
	if err == nil {
		e.t.Fatalf("unbottle change %s succeeded, want %s:\n%s", strings.Join(args, " "), reason, out)
	}
	var m map[string]any
	json.NewDecoder(strings.NewReader(out)).Decode(&m)
	if m["reason"] != reason {
		e.t.Fatalf("unbottle change %s: reason %v, want %s:\n%s", strings.Join(args, " "), m["reason"], reason, out)
	}
	return m
}

func TestChangeCLISyncWithALostAnswerFailsCleanlyAndReplays(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	p := e.proxy()
	id := e.create("Lost sync")
	dir := filepath.Join(e.scratch, "lost")
	e.mustAt(p.URL, "checkout", e.repo, id, dir)
	e.landViaREST("Moves main", restPut("docs/moved.md", "m\n"))
	var once sync.Once
	p.set(func(r *http.Request, _ []byte, resp *http.Response) error {
		var err error
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/sync") {
			once.Do(func() { err = errDrop })
		}
		return err
	})
	out, err := e.runAt(p.URL, "sync", dir, "-json")
	if err == nil || strings.Contains(out, "panic") || strings.Contains(out, "goroutine") {
		t.Fatalf("a lost sync answer: %v\n%s", err, out)
	}
	var m map[string]any
	if json.NewDecoder(strings.NewReader(out)).Decode(&m) != nil || m["error"] == nil {
		t.Fatalf("no JSON failure on stdout:\n%s", out)
	}
	p.set(nil)
	e.mustAt(p.URL, "status", dir)
	if e.read(filepath.Join(dir, "docs/moved.md")) != "m\n" {
		t.Fatal("the replayed sync didn't update the directory")
	}
}

func TestChangeCLIFinishesAnAcceptedSyncWhenTheUpdateFailed(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	p := e.proxy()
	id := e.create("Handoff")
	dir := filepath.Join(e.scratch, "handoff")
	e.mustAt(p.URL, "checkout", e.repo, id, dir)
	e.landViaREST("Adds a file", restPut("docs/added.md", "added\n"))
	var synced sync.Once
	p.set(func(r *http.Request, _ []byte, resp *http.Response) error {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/sync") {
			synced.Do(func() {})
			return nil
		}
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/tree") && r.URL.Query().Get("at") == "head" {
			return failWith(resp, 503)
		}
		return nil
	})
	out, err := e.runAt(p.URL, "sync", dir)
	if err == nil || !strings.Contains(out, "accepted") {
		t.Fatalf("the first sync must report the accepted sync and the failed update: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, chMetaDir, chWriteJournal)); err != nil {
		t.Fatal("the accepted sync lost its journal before the directory was updated")
	}
	p.set(nil)
	var st struct {
		DirHead string `json:"dirHead"`
		Local   struct{ Dirty bool }
	}
	raw := e.mustAt(p.URL, "status", dir, "-json")
	json.Unmarshal([]byte(raw), &st)
	ch := e.change(id)
	if st.DirHead != ch.Head || st.Local.Dirty || e.read(filepath.Join(dir, "docs/added.md")) != "added\n" || ch.Saves != 1 {
		t.Fatalf("the next command must finish the update: %+v server %+v\n%s", st, ch, raw)
	}
}

type ctHold struct {
	held, release chan struct{}
	once          sync.Once
}

func (p *ctProxy) holdFirst(match func(r *http.Request, body []byte) bool) *ctHold {
	h := &ctHold{held: make(chan struct{}), release: make(chan struct{})}
	p.set(func(r *http.Request, body []byte, resp *http.Response) error {
		if match(r, body) {
			h.once.Do(func() {
				close(h.held)
				<-h.release
			})
		}
		return nil
	})
	return h
}

func isExport(at string) func(*http.Request, []byte) bool {
	return func(r *http.Request, body []byte) bool {
		return r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/export") && (at == "" || strings.Contains(string(body), `"at":"`+at+`"`))
	}
}

func (e *ctEnv) runHeld(server string, h *ctHold, during func(), args ...string) (string, error) {
	e.t.Helper()
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := e.runAt(server, args...)
		done <- result{out, err}
	}()
	select {
	case <-h.held:
	case r := <-done:
		e.t.Fatalf("unbottle change %s finished before the held request: %v\n%s", strings.Join(args, " "), r.err, r.out)
	}
	during()
	close(h.release)
	r := <-done
	return r.out, r.err
}

type ctKept struct {
	Path, Name, Reason string
}

func (e *ctEnv) keptIn(dir string) map[string]string {
	e.t.Helper()
	var st struct {
		Kept []ctKept `json:"kept"`
	}
	e.mustJSON(&st, "status", dir)
	out := map[string]string{}
	for _, k := range st.Kept {
		out[k.Path+" "+k.Reason] = e.read(filepath.Join(dir, chMetaDir, chKeptDir, k.Name))
	}
	return out
}

func TestChangeCLIKeepsAnEditMadeWhileSyncDownloads(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	p := e.proxy()
	id := e.create("Edit during sync")
	dir := filepath.Join(e.scratch, "during")
	e.mustAt(p.URL, "checkout", e.repo, id, dir)
	e.landViaREST("Target edits the guide", restPut("docs/guide.md", "guide, from the target\n"))
	h := p.holdFirst(isExport("head"))
	guide := filepath.Join(dir, "docs/guide.md")
	out, err := e.runHeld(p.URL, h, func() {
		info, _ := os.Stat(guide)
		os.WriteFile(guide, []byte("GUIDE\n"), 0o644)
		os.Chtimes(guide, info.ModTime(), info.ModTime())
	}, "sync", dir)
	if err != nil || !strings.Contains(out, "kept: docs/guide.md edited here") {
		t.Fatalf("the sync must finish and report the kept edit: %v\n%s", err, out)
	}
	p.set(nil)
	if e.read(guide) != "guide, from the target\n" {
		t.Fatal("the directory doesn't hold the synced version")
	}
	if k := e.keptIn(dir); k["docs/guide.md edited"] != "GUIDE\n" {
		t.Fatalf("the edit, which kept size and modification time, must be kept and listed: %v", k)
	}
}

func TestChangeCLIAddPathsKeepsAFileThatAppears(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	p := e.proxy()
	id := e.create("Appears")
	dir := filepath.Join(e.scratch, "appears")
	e.mustAt(p.URL, "checkout", e.repo, id, dir, "src/app.go")
	h := p.holdFirst(isExport(""))
	out, err := e.runHeld(p.URL, h, func() {
		writeTestFile(t, filepath.Join(dir, "README.md"), "written by a tool meanwhile\n")
	}, "add-paths", dir, "README.md")
	if err != nil || !strings.Contains(out, "kept: README.md appeared") {
		t.Fatalf("add-paths must keep the file that appeared: %v\n%s", err, out)
	}
	p.set(nil)
	if e.read(filepath.Join(dir, "README.md")) != "# work\n" || e.keptIn(dir)["README.md appeared"] != "written by a tool meanwhile\n" {
		t.Fatal("the file that appeared was lost or the server version wasn't placed")
	}
}

func TestChangeCLIStaysPartialAndReportsFilesTooLargeToFollow(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Partial stays partial")
	dir := filepath.Join(e.scratch, "stays")
	e.must("checkout", e.repo, id, dir, "src/app.go")
	e.must("add-paths", dir, "README.md", "assets")
	e.landViaREST("New files", restPut("docs/new.md", "new\n"))
	e.git(e.clone, "fetch", "-q", "origin", "main")
	e.git(e.clone, "reset", "-q", "--hard", "FETCH_HEAD")
	big := bytes.Repeat([]byte("0123456789abcdef"), (64<<20)/16+1)
	os.WriteFile(filepath.Join(e.clone, "assets/logo.bin"), big, 0o644)
	e.git(e.clone, "add", "-A")
	e.git(e.clone, "commit", "-qm", "a large logo")
	e.git(e.clone, "push", "-q", "origin", "HEAD:main")
	e.must("sync", dir)
	if _, err := os.Stat(filepath.Join(dir, "docs/new.md")); err == nil {
		t.Fatal("a partial directory brought down a file nobody asked for")
	}
	if _, err := os.Stat(filepath.Join(dir, "assets/logo.bin")); err == nil {
		t.Fatal("the stale copy of a file too large to follow stayed")
	}
	var st struct {
		Skipped map[string]string `json:"skipped"`
	}
	raw := e.must("status", dir, "-json")
	json.Unmarshal([]byte(raw), &st)
	if st.Skipped["assets/logo.bin"] != "too_large" || !strings.Contains(e.must("status", dir), "skipped assets/logo.bin: larger than the server sends") {
		t.Fatalf("status must say the large file isn't here: %v", st.Skipped)
	}
}

func conflictFixture(t *testing.T, extra map[string]string) (*ctEnv, string, string) {
	seed := map[string]string{}
	for k, v := range ctSeed {
		seed[k] = v
	}
	for k, v := range extra {
		seed[k] = v
	}
	e := newCtEnv(t, seed)
	id := e.create("Conflicting")
	dir := filepath.Join(e.scratch, "conflicting")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 7 }\n")
	e.must("save", dir)
	e.landViaREST("Target edits the app", restPut("src/app.go", "package app\n\nfunc App() int { return 9 }\n"))
	return e, id, dir
}

func TestChangeCLIConflictLeavesANeighborNamedLikeAVersionAlone(t *testing.T) {
	e, id, dir := conflictFixture(t, map[string]string{"src/app.go~base": "package app\n\nfunc App() int { return 1 }\n"})
	neighbor := filepath.Join(dir, "src/app.go~base")
	e.must("sync", dir)
	e.must("sync", dir, "-abort")
	if e.read(neighbor) != "package app\n\nfunc App() int { return 1 }\n" {
		t.Fatal("abort touched a tracked file named like a version")
	}
	e.must("sync", dir)
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 16 }\n")
	e.must("sync", dir)
	e.must("save", dir)
	if e.read(neighbor) != "package app\n\nfunc App() int { return 1 }\n" || e.must("cat", e.repo, id, "src/app.go~base") != "package app\n\nfunc App() int { return 1 }\n" {
		t.Fatal("resolving touched a tracked file named like a version, here or on the server")
	}
}

func TestChangeCLIKeepsAnEditMadeWhileConflictVersionsDownload(t *testing.T) {
	e, _, dir := conflictFixture(t, nil)
	p := e.proxy()
	st := filepath.Join(dir, chMetaDir, chStateFile)
	b, _ := os.ReadFile(st)
	os.WriteFile(st, bytes.Replace(b, []byte(e.server), []byte(p.URL), 1), 0o600)
	h := p.holdFirst(isExport("base"))
	out, err := e.runHeld(p.URL, h, func() {
		writeTestFile(t, filepath.Join(dir, "src/app.go"), "my edit while the versions download\n")
	}, "sync", dir)
	if err != nil || !strings.Contains(out, "kept: src/app.go edited here") {
		t.Fatalf("the conflict must be written and the edit kept: %v\n%s", err, out)
	}
	p.set(nil)
	if !strings.Contains(e.read(filepath.Join(dir, "src/app.go")), "<<<<<<< target") || e.keptIn(dir)["src/app.go edited"] != "my edit while the versions download\n" {
		t.Fatal("the edit made during the download wasn't kept")
	}
}

func TestChangeCLIAMarkerPendingDirectory(t *testing.T) {
	e, id, dir := conflictFixture(t, nil)
	e.must("sync", dir)
	app := filepath.Join(dir, "src/app.go")
	out := e.must("status", dir)
	if !strings.Contains(out, "src/app.go: edit out the conflict markers") || !strings.Contains(out, "now sends unresolved: conflict markers left") {
		t.Fatalf("status lists what remains:\n%s", out)
	}
	writeTestFile(t, filepath.Join(dir, "docs/guide.md"), "guide, saved while the sync waits\n")
	var saved map[string]any
	e.mustJSON(&saved, "save", dir)
	if saved["saved"] != true || e.must("cat", e.repo, id, "docs/guide.md") != "guide, saved while the sync waits\n" ||
		!strings.Contains(e.must("cat", e.repo, id, "src/app.go"), "return 7") || strings.Contains(e.must("cat", e.repo, id, "src/app.go"), "<<<<<<<") {
		t.Fatalf("save sends other edits and never the conflicting file: %v", saved)
	}
	w := e.watch(dir)
	if ev := w.next(t, "sync_pending"); fmt.Sprint(ev["paths"]) != "[src/app.go]" {
		t.Fatalf("watch: %v", ev)
	}
	writeTestFile(t, app, "package app\n\nfunc App() int { return 16 }\n")
	writeTestFile(t, filepath.Join(dir, "README.md"), "# saved by watch\n")
	if ev := w.next(t, "saved"); fmt.Sprint(ev["paths"]) != "[README.md]" {
		t.Fatalf("watch saves other edits only: %v", ev)
	}
	w.cmd.Process.Signal(os.Interrupt)
	w.next(t, "stopped")
	writeTestFile(t, app, "<<<<<<< still here\n")
	e.fails("unresolved", "sync", dir)
	writeTestFile(t, app, "package app\n\nfunc App() int { return 16 }\n")
	var ab struct {
		Aborted bool     `json:"aborted"`
		Kept    []ctKept `json:"kept"`
	}
	e.mustJSON(&ab, "sync", dir, "-abort")
	if !ab.Aborted || len(ab.Kept) != 1 || ab.Kept[0].Path != "src/app.go" || ab.Kept[0].Reason != "edited" {
		t.Fatalf("abort: %+v", ab)
	}
	if !strings.Contains(e.read(app), "return 7") || e.keptIn(dir)["src/app.go edited"] != "package app\n\nfunc App() int { return 16 }\n" {
		t.Fatal("abort must put the change's version back and keep the edit")
	}
	if des, _ := os.ReadDir(filepath.Join(dir, chMetaDir, chConflictDir)); len(des) != 0 {
		t.Fatal("abort left the conflict versions")
	}
	e.must("sync", dir)
	writeTestFile(t, app, "package app\n\nfunc App() int { return 16 }\n")
	var resolved map[string]any
	e.mustJSON(&resolved, "sync", dir)
	if resolved["synced"] != true || e.must("cat", e.repo, id, "src/app.go") != "package app\n\nfunc App() int { return 16 }\n" {
		t.Fatalf("the second sync sends the resolution: %v", resolved)
	}
}

func TestChangeCLISyncStopsOnAnEditItCannotSave(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Unsaveable")
	dir := filepath.Join(e.scratch, "unsaveable")
	e.must("checkout", e.repo, id, dir)
	e.landViaREST("Target edits the guide", restPut("docs/guide.md", "guide, from the target\n"))
	big := strings.Repeat("g", 9<<20)
	writeTestFile(t, filepath.Join(dir, "docs/guide.md"), big)
	before := e.change(id)
	if m := e.fails("unsaved_edits", "sync", dir); fmt.Sprint(m["paths"]) != "[docs/guide.md]" || !strings.Contains(fmt.Sprint(m["error"]), "larger than the 8 MiB") || strings.Contains(fmt.Sprint(m["error"]), "-include") {
		t.Fatalf("sync with an edit too large to save: %v", m)
	}
	if after := e.change(id); after.Head != before.Head || after.Base != before.Base || e.read(filepath.Join(dir, "docs/guide.md")) != big {
		t.Fatal("a refused sync changed something")
	}
	writeTestFile(t, filepath.Join(dir, "docs/guide.md"), "guide\n")
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "*.log\nbuild/\n")
	e.must("save", dir, "-include", ".gitignore")
	e.landViaREST("Adds an env file", restPut(".env.local", "X=1\n"))
	e.must("sync", dir)
	writeTestFile(t, filepath.Join(dir, ".env.local"), "X=2\n")
	if m := e.fails("unsaved_edits", "sync", dir); !strings.Contains(fmt.Sprint(m["error"]), "-include .env.local") {
		t.Fatalf("a credential-named edit: %v", m)
	}
	e.must("sync", dir, "-include", ".env.local")
	if e.must("cat", e.repo, id, ".env.local") != "X=2\n" {
		t.Fatal("-include on sync didn't send the named edit")
	}
}

func TestChangeCLITakeChangePutsTheChangeBytesBack(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Take")
	dir := filepath.Join(e.scratch, "take")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "assets/logo.bin"), "\x00change\n")
	e.must("save", dir)
	e.landViaREST("Target logo", map[string]any{"op": "put", "path": "assets/logo.bin", "contentBase64": "AHRhcmdldAo="})
	e.must("sync", dir)
	writeTestFile(t, filepath.Join(dir, "assets/logo.bin"), "\x00an edit I decided to drop\n")
	var res map[string]any
	e.mustJSON(&res, "sync", dir, "-take", "assets/logo.bin=change")
	if res["synced"] != true || e.read(filepath.Join(dir, "assets/logo.bin")) != "\x00change\n" || e.must("cat", e.repo, id, "assets/logo.bin") != "\x00change\n" {
		t.Fatalf("-take change must put the change's bytes back here and on the server: %v", res)
	}
	if k := e.keptIn(dir); k["assets/logo.bin edited"] != "\x00an edit I decided to drop\n" {
		t.Fatalf("the dropped edit is kept: %v", k)
	}
	if out := e.must("status", dir); !strings.Contains(out, "local: no unsaved edits") {
		t.Fatalf("status after -take:\n%s", out)
	}
}

func TestChangeCLIAConflictingIgnoreFileHoldsBackWhatItGoverns(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Ignore conflict")
	dir := filepath.Join(e.scratch, "ignore-conflict")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "*.log\nbuild/\nchange-only\n")
	e.must("save", dir)
	e.landViaREST("Target ignore", restPut(".gitignore", "*.log\nbuild/\ntarget-only\n"))
	e.must("sync", dir)
	writeTestFile(t, filepath.Join(dir, "generated.log"), "noise\n")
	writeTestFile(t, filepath.Join(dir, "README.md"), "# edited while the ignore file conflicts\n")
	var st struct {
		Local struct {
			Held []chHeld `json:"held"`
		} `json:"local"`
	}
	e.mustJSON(&st, "status", dir)
	held := map[string]string{}
	for _, h := range st.Local.Held {
		held[h.Path] = h.Reason
	}
	if held["generated.log"] != "unsupported_ignore_rule" {
		t.Fatalf("a new file under a conflicting .gitignore: %v", held)
	}
	e.must("save", dir)
	if tree := e.serverTree(id, "head"); strings.Contains(tree, "generated.log") || !strings.Contains(e.must("cat", e.repo, id, "README.md"), "edited while") {
		t.Fatalf("save while the ignore file conflicts:\n%s", tree)
	}
}

func TestChangeCLIRefusesAConflictUnderTheMetadataFolder(t *testing.T) {
	e := newCtEnv(t, map[string]string{"README.md": "# r\n", ".unbottle-change/note": "tracked\n"})
	id := e.create("Reserved")
	dir := filepath.Join(e.scratch, "reserved")
	out := e.must("checkout", e.repo, id, dir)
	if !strings.Contains(out, "skipped .unbottle-change/note") {
		t.Fatalf("checkout:\n%s", out)
	}
	writeTestFile(t, filepath.Join(dir, "README.md"), "# change\n")
	e.must("save", dir)
	e.api("POST", "/api/repos/"+e.repo+"/changes/"+id+"/saves", map[string]any{"expectedHead": e.change(id).Head, "idempotencyKey": "rest-reserved",
		"operations": []map[string]any{restPut(".unbottle-change/note", "change\n")}}, 201, nil)
	e.landViaREST("Target note", restPut(".unbottle-change/note", "target\n"))
	b, _ := os.ReadFile(filepath.Join(dir, chMetaDir, chStateFile))
	var st chState
	json.Unmarshal(b, &st)
	st.Head = e.change(id).Head
	nb, _ := json.Marshal(st)
	os.WriteFile(filepath.Join(dir, chMetaDir, chStateFile), nb, 0o600)
	e.fails("unsupported_conflict", "sync", dir)
	if _, err := os.Stat(filepath.Join(dir, chMetaDir, "note")); err == nil {
		t.Fatal("a conflict wrote into the metadata folder")
	}
}
