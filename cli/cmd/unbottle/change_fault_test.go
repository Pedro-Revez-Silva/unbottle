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

func TestChangeCLIConflictFilesAreRecordedBeforeTheyAreWritten(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	p := e.proxy()
	id := e.create("Interrupted conflict")
	dir := filepath.Join(e.scratch, "interrupted")
	e.mustAt(p.URL, "checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "README.md"), "# change\n")
	writeTestFile(t, filepath.Join(dir, "assets/logo.bin"), "\x00change")
	e.mustAt(p.URL, "save", dir)
	e.landViaREST("Target", restPut("README.md", "# target\n"), map[string]any{"op": "put", "path": "assets/logo.bin", "contentBase64": "AHRhcmdldA=="})
	exports := 0
	var mu sync.Mutex
	p.set(func(r *http.Request, _ []byte, resp *http.Response) error {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/export") {
			mu.Lock()
			defer mu.Unlock()
			if exports++; exports == 2 {
				return errDrop
			}
		}
		return nil
	})
	if out, err := e.runAt(p.URL, "sync", dir); err == nil {
		t.Fatalf("the interrupted sync succeeded:\n%s", out)
	}
	if out := e.mustAt(p.URL, "status", dir); !strings.Contains(out, "aren't all written yet") {
		t.Fatalf("status reports the unfinished conflict files without touching them:\n%s", out)
	}
	e.failsAt(p.URL, "sync_pending", "save", dir)
	writeTestFile(t, filepath.Join(dir, "README.md"), "# my resolution, written early\n")
	writeTestFile(t, filepath.Join(dir, "assets/logo.bin~base"), "my notes in a side file\n")
	exports = 0
	p.set(func(r *http.Request, _ []byte, resp *http.Response) error {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/export") {
			mu.Lock()
			defer mu.Unlock()
			if exports++; exports == 3 {
				return failWith(resp, 503)
			}
		}
		return nil
	})
	if out, err := e.runAt(p.URL, "sync", dir); err == nil {
		t.Fatalf("finishing with the target side failing succeeded:\n%s", out)
	}
	p.set(func(r *http.Request, body []byte, resp *http.Response) error {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/export") && strings.Contains(string(body), `"at":"target"`) {
			return failWith(resp, 503)
		}
		return nil
	})
	var ab struct {
		Aborted bool     `json:"aborted"`
		Kept    []string `json:"kept"`
	}
	raw := e.mustAt(p.URL, "sync", dir, "-abort", "-json")
	json.Unmarshal([]byte(raw), &ab)
	if !ab.Aborted {
		t.Fatalf("abort while the target side can't be downloaded:\n%s", raw)
	}
	if len(ab.Kept) != 0 {
		t.Fatalf("the edits were already kept by the attempt to finish; abort kept more: %v", ab.Kept)
	}
	if e.read(filepath.Join(dir, "README.md~resolved")) != "# my resolution, written early\n" || e.read(filepath.Join(dir, "README.md")) != "# change\n" {
		t.Fatal("abort lost the early resolution or didn't restore the change's version")
	}
	p.set(nil)
	var st struct {
		Local struct {
			Held []chHeld `json:"held"`
		} `json:"local"`
	}
	json.Unmarshal([]byte(e.mustAt(p.URL, "status", dir, "-json")), &st)
	kinds := map[string]string{}
	for _, h := range st.Local.Held {
		kinds[h.Path] = h.Reason
	}
	if kinds["README.md~resolved"] != "kept_copy" || kinds["assets/logo.bin~base~resolved"] != "kept_copy" {
		t.Fatalf("kept copies must be held back from saves: %+v", st.Local.Held)
	}
	os.Remove(filepath.Join(dir, "README.md~resolved"))
	os.Remove(filepath.Join(dir, "assets/logo.bin~base~resolved"))
	if out := e.mustAt(p.URL, "sync", dir); !strings.Contains(out, "sync waiting for resolution") {
		t.Fatalf("sync after the abort:\n%s", out)
	}
	for _, side := range []string{"base", "change", "target"} {
		if _, err := os.Stat(filepath.Join(dir, "assets/logo.bin~"+side)); err != nil {
			t.Fatalf("the %s side: %v", side, err)
		}
	}
	if !strings.Contains(e.read(filepath.Join(dir, "README.md")), "<<<<<<< target") {
		t.Fatal("the markers are missing")
	}
	if e.change(id).Saves != 1 {
		t.Fatal("generated conflict markers were saved")
	}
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

func TestChangeCLIUpdateNeverOverwritesAFileThatAppears(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	p := e.proxy()
	id := e.create("Race")
	dir := filepath.Join(e.scratch, "race")
	e.mustAt(p.URL, "checkout", e.repo, id, dir, "src/app.go")
	held := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	p.set(func(r *http.Request, _ []byte, resp *http.Response) error {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/export") {
			once.Do(func() {
				close(held)
				<-release
			})
		}
		return nil
	})
	done := make(chan error, 1)
	var out string
	go func() {
		var err error
		out, err = e.runAt(p.URL, "add-paths", dir, "README.md")
		done <- err
	}()
	<-held
	writeTestFile(t, filepath.Join(dir, "README.md"), "written by a tool while add-paths downloads\n")
	close(release)
	if err := <-done; err == nil || !strings.Contains(out, "README.md") {
		t.Fatalf("add-paths must refuse the file that appeared: %v\n%s", err, out)
	}
	if e.read(filepath.Join(dir, "README.md")) != "written by a tool while add-paths downloads\n" {
		t.Fatal("add-paths overwrote a file that appeared during the download")
	}
}

func TestChangeCLIStaysPartialAndDropsFilesTooLargeToFollow(t *testing.T) {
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
	out := e.must("sync", dir)
	if _, err := os.Stat(filepath.Join(dir, "docs/new.md")); err == nil {
		t.Fatal("a partial directory brought down a file nobody asked for")
	}
	if _, err := os.Stat(filepath.Join(dir, "assets/logo.bin")); err == nil {
		t.Fatalf("the stale copy of a file too large to follow stayed:\n%s", out)
	}
	writeTestFile(t, filepath.Join(dir, "assets/logo.bin"), "small again\n")
	var st struct {
		Local struct {
			Held  []chHeld `json:"held"`
			Dirty bool
		} `json:"local"`
	}
	e.mustJSON(&st, "status", dir)
	if st.Local.Dirty || len(st.Local.Held) != 1 || st.Local.Held[0].Reason != "not_checked_out" {
		t.Fatalf("a file written where the large file is: %+v", st.Local)
	}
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

func TestChangeCLITargetMovingDuringAResolution(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Moving target")
	dir := filepath.Join(e.scratch, "moving")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "README.md"), "# change\n")
	e.must("save", dir)
	e.landViaREST("First target edit", restPut("README.md", "# target one\n"))
	e.must("sync", dir)
	writeTestFile(t, filepath.Join(dir, "README.md"), "# resolved by hand\n")
	e.landViaREST("Unrelated", restPut("docs/unrelated.md", "u\n"))
	var ok map[string]any
	e.mustJSON(&ok, "sync", dir)
	if ok["synced"] != true || e.read(filepath.Join(dir, "README.md")) != "# resolved by hand\n" {
		t.Fatalf("a target move that leaves the conflict as it was is followed: %v", ok)
	}
	if e.must("cat", e.repo, id, "README.md") != "# resolved by hand\n" {
		t.Fatal("the resolution wasn't sent")
	}

	writeTestFile(t, filepath.Join(dir, "docs/guide.md"), "guide, change\n")
	e.must("save", dir)
	e.landViaREST("Second target edit", restPut("docs/guide.md", "guide, target two\n"))
	e.must("sync", dir)
	writeTestFile(t, filepath.Join(dir, "docs/guide.md"), "guide, my resolution\n")
	writeTestFile(t, filepath.Join(dir, "docs/guide.md~resolved"), "an unrelated file with that name\n")
	e.landViaREST("Third target edit", restPut("docs/guide.md", "guide, target three\n"))
	e.fails("target_moved", "sync", dir)
	if e.read(filepath.Join(dir, "docs/guide.md")) != "guide, my resolution\n" {
		t.Fatal("a refused resolution changed the resolved file")
	}
	var ab struct {
		Aborted bool     `json:"aborted"`
		Kept    []string `json:"kept"`
	}
	e.mustJSON(&ab, "sync", dir, "-abort")
	if !ab.Aborted || len(ab.Kept) != 1 || ab.Kept[0] != "docs/guide.md~resolved.1" {
		t.Fatalf("abort: %+v", ab)
	}
	if e.read(filepath.Join(dir, "docs/guide.md~resolved")) != "an unrelated file with that name\n" || e.read(filepath.Join(dir, "docs/guide.md~resolved.1")) != "guide, my resolution\n" ||
		e.read(filepath.Join(dir, "docs/guide.md")) != "guide, change\n" {
		t.Fatal("abort lost or overwrote a file")
	}
	os.Remove(filepath.Join(dir, "docs/guide.md~resolved"))
	os.Remove(filepath.Join(dir, "docs/guide.md~resolved.1"))
	e.must("sync", dir)
	if !strings.Contains(e.read(filepath.Join(dir, "docs/guide.md")), "guide, target three") {
		t.Fatal("the next sync doesn't show the new target version")
	}
}

func TestChangeCLIAnEditDuringTheDownloadIsNeverOverwritten(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	p := e.proxy()
	id := e.create("Edit during update")
	dir := filepath.Join(e.scratch, "during")
	e.mustAt(p.URL, "checkout", e.repo, id, dir)
	e.landViaREST("Target edits the guide", restPut("docs/guide.md", "guide, from the target\n"))
	held := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	p.set(func(r *http.Request, _ []byte, resp *http.Response) error {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/export") {
			once.Do(func() {
				close(held)
				<-release
			})
		}
		return nil
	})
	done := make(chan error, 1)
	var out string
	go func() {
		var err error
		out, err = e.runAt(p.URL, "sync", dir)
		done <- err
	}()
	<-held
	guide := filepath.Join(dir, "docs/guide.md")
	info, _ := os.Stat(guide)
	os.WriteFile(guide, []byte("GUIDE\n"), 0o644)
	os.Chtimes(guide, info.ModTime(), info.ModTime())
	close(release)
	if err := <-done; err == nil || !strings.Contains(out, "docs/guide.md") {
		t.Fatalf("the update must refuse the edited file: %v\n%s", err, out)
	}
	if e.read(guide) != "GUIDE\n" {
		t.Fatal("an edit that kept the size and modification time was overwritten")
	}
	p.set(nil)
	e.failsAt(p.URL, "dirty", "status", dir)
	os.Rename(guide, filepath.Join(e.scratch, "guide-aside.md"))
	var st struct {
		DirHead string `json:"dirHead"`
	}
	json.Unmarshal([]byte(e.mustAt(p.URL, "status", dir, "-json")), &st)
	if st.DirHead != e.change(id).Head || e.read(guide) != "guide, from the target\n" {
		t.Fatalf("moving the edit aside lets the accepted sync finish: %s", st.DirHead)
	}
}
