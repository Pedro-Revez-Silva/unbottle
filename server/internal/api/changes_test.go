package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type changeFixture struct {
	e                       *wenv
	h                       *hosted
	carol, dan, erin, frank client
	bob                     client
	base                    string
}

type changeT struct {
	ID           string           `json:"id"`
	Target       string           `json:"target"`
	State        string           `json:"state"`
	Base         string           `json:"base"`
	Head         string           `json:"head"`
	Saves        int64            `json:"saves"`
	IsOwner      bool             `json:"isOwner"`
	Title        string           `json:"title"`
	LandedCommit string           `json:"landedCommit"`
	Status       *changeStatus    `json:"status"`
	Review       *changeReviewOut `json:"review"`
}

type changeWriteT struct {
	Change       changeT `json:"change"`
	PreviousHead string  `json:"previousHead"`
	Synced       *bool   `json:"synced"`
	Replayed     bool    `json:"replayed"`
	Commit       string  `json:"commit"`
}

func newChangeFixture(t *testing.T) *changeFixture {
	t.Helper()
	e := newWorkOSEnv(t)
	f := &changeFixture{e: e, base: "/api/repos/notes/changes"}
	_, f.carol = e.person("user_carol", orgAcme, "")
	_, f.dan = e.person("user_dan", orgAcme, "")
	_, f.erin = e.person("user_erin", orgAcme, "")
	_, f.frank = e.person("user_frank", orgAcme, "")
	_, f.bob = e.person("user_bob", orgBeta, "")
	f.enable()
	f.h = newHosted(t, e, f.carol, "notes")
	f.grant("user_dan", "write")
	f.grant("user_erin", "read")
	return f
}

func (f *changeFixture) enable() {
	f.e.t.Helper()
	if err := f.e.srv.EnableChanges(context.Background()); err != nil {
		f.e.t.Fatal(err)
	}
	f.e.t.Cleanup(f.e.srv.DisableChanges)
}

func (f *changeFixture) grant(wid, p string) {
	f.e.t.Helper()
	if code := f.carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid(wid)), map[string]string{"permission": p}, nil); code != 204 {
		f.e.t.Fatalf("grant %s %s: %d", wid, p, code)
	}
}

func (f *changeFixture) hook(h func(ctx context.Context, stage string) error) {
	f.e.srv.changeHook.Store(&h)
	f.e.t.Cleanup(func() { f.e.srv.changeHook.Store(nil) })
}

func (f *changeFixture) create(c client, title string) changeT {
	f.e.t.Helper()
	var ch changeT
	if code := c.do("POST", f.base, map[string]any{"title": title}, &ch); code != 201 || ch.Head == "" {
		f.e.t.Fatalf("create change: %d %+v", code, ch)
	}
	return ch
}

var changeKeySeq atomic.Int64

var errInjected = errors.New("injected failure")

func nextKey() string { return fmt.Sprintf("k-%d", changeKeySeq.Add(1)) }

func del(path string) map[string]any { return map[string]any{"op": "delete", "path": path} }

func putMode(path, content, mode string) map[string]any {
	return map[string]any{"op": "put", "path": path, "content": content, "mode": mode}
}

func (f *changeFixture) save(c client, id, head string, ops ...map[string]any) (int, map[string]any) {
	f.e.t.Helper()
	return c.raw("POST", f.base+"/"+id+"/saves", map[string]any{"expectedHead": head, "idempotencyKey": nextKey(), "operations": ops})
}

func (f *changeFixture) mustSave(c client, id, head string, ops ...map[string]any) changeT {
	f.e.t.Helper()
	var out changeWriteT
	body := map[string]any{"expectedHead": head, "idempotencyKey": nextKey(), "operations": ops}
	if code := c.do("POST", f.base+"/"+id+"/saves", body, &out); code != 201 {
		f.e.t.Fatalf("save %s: %d", id, code)
	}
	return out.Change
}

func (f *changeFixture) get(c client, id string) changeT {
	f.e.t.Helper()
	var ch changeT
	if code := c.do("GET", f.base+"/"+id, nil, &ch); code != 200 {
		f.e.t.Fatalf("get %s: %d", id, code)
	}
	return ch
}

func (f *changeFixture) land(c client, id, head string) (int, map[string]any) {
	f.e.t.Helper()
	return c.raw("POST", f.base+"/"+id+"/land", map[string]any{"expectedHead": head})
}

func (f *changeFixture) sync(c client, id, head string, resolutions ...map[string]any) (int, map[string]any) {
	f.e.t.Helper()
	body := map[string]any{"expectedHead": head, "idempotencyKey": nextKey()}
	if resolutions != nil {
		body["resolutions"] = resolutions
	}
	return c.raw("POST", f.base+"/"+id+"/sync", body)
}

func (f *changeFixture) storeDir() string {
	f.e.t.Helper()
	var rel string
	if err := f.e.srv.DB.QueryRow(`SELECT s.path FROM change_stores s JOIN repos r ON r.id=s.repo_id WHERE r.name='notes'`).Scan(&rel); err != nil {
		f.e.t.Fatal(err)
	}
	return filepath.Join(f.e.srv.MirrorRoot, rel)
}

func (f *changeFixture) mainDir() string {
	f.e.t.Helper()
	repo, err := f.e.srv.loadRepo(context.Background(), "name='notes'")
	if err != nil {
		f.e.t.Fatal(err)
	}
	m, err := f.e.srv.mirror(repo)
	if err != nil {
		f.e.t.Fatal(err)
	}
	return m.Dir
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *changeFixture) tip() string {
	f.e.t.Helper()
	return gitIn(f.e.t, f.mainDir(), "rev-parse", "refs/heads/main")
}

func reqJSON(ctx context.Context, c client, method, path string, in any, out any) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, b, err
		}
	}
	return resp.StatusCode, b, nil
}

func TestChangeCreateSaveLandAndClone(t *testing.T) {
	f := newChangeFixture(t)
	start := f.tip()
	ch := f.create(f.dan, "Add notes")
	if ch.Base != start || ch.Head != start || ch.Target != "main" || ch.State != "open" || !ch.IsOwner || ch.Status == nil || ch.Status.Landable {
		t.Fatalf("created: %+v %+v", ch, ch.Status)
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("docs/notes.md", "hello\n"), putMode("bin/run", "#!/bin/sh\n", "executable"))
	if !ch.Status.Mergeable || !ch.Status.Landable || ch.Saves != 1 {
		t.Fatalf("after save: %+v %+v", ch, ch.Status)
	}
	code, body := f.land(f.dan, ch.ID, ch.Head)
	if code != 200 {
		t.Fatalf("land: %d %v", code, body)
	}
	landed := f.get(f.erin, ch.ID)
	if landed.State != "landed" || landed.LandedCommit != f.tip() {
		t.Fatalf("landed: %+v tip %s", landed, f.tip())
	}
	main := f.mainDir()
	if p := gitIn(t, main, "rev-parse", landed.LandedCommit+"^"); p != start {
		t.Fatalf("parent %s, want %s", p, start)
	}
	if n := gitIn(t, main, "rev-list", "--count", start+".."+landed.LandedCommit); n != "1" {
		t.Fatalf("commits landed: %s", n)
	}
	var danName string
	f.e.srv.DB.QueryRow(`SELECT name FROM users WHERE id=?`, f.e.uid("user_dan")).Scan(&danName)
	msg := gitIn(t, main, "log", "-1", "--format=%an <%ae>%n%B", landed.LandedCommit)
	if msg != fmt.Sprintf("%s <user-%d@users.noreply.unbottle>\nAdd notes\n\nUnbottle-Change: %s", danName, f.e.uid("user_dan"), ch.ID) {
		t.Fatalf("message:\n%s", msg)
	}
	clone := t.TempDir()
	mustGit(t, clone, f.erin.token, "clone", "-q", f.h.url, "c")
	if got := gitIn(t, filepath.Join(clone, "c"), "ls-tree", "-r", "HEAD", "--format=%(objectmode) %(path)"); got != "100755 bin/run\n100644 docs/notes.md\n100644 README.md\n100644 src/app.go" && got != "100644 README.md\n100755 bin/run\n100644 docs/notes.md\n100644 src/app.go" {
		t.Fatalf("clone tree:\n%s", got)
	}
	gitIn(t, filepath.Join(clone, "c"), "fsck", "--strict")
}
