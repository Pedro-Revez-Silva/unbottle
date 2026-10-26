package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// An in-memory lab that follows the v1 contract for the routes a checkout uses: who am I,
// change (owner view only), manifest, raw, and saves with idempotency keys and stale-head CAS.

const lcTestToken = "unbottle_synthetic_local_client_token"

type lcFakeFile struct {
	mode string
	data []byte
}

type lcFakeSave struct {
	hash   string
	status int
	resp   []byte
}

type lcFake struct {
	t       *testing.T
	mu      sync.Mutex
	ts      *httptest.Server
	userID  int64
	user    string
	tenant  string
	owner   int64 // owner of every change
	heads   map[string]string
	revs    map[string]map[string]lcFakeFile
	keys    map[string]lcFakeSave
	nextRev int
	// Accounting.
	log       []string // "METHOD path"
	saveBody  [][]byte // raw bodies of every save attempt
	created   int      // revisions created by saves
	inFlight  int32
	maxFlight int32
	// Fault injection: return true when the request was handled here.
	hook func(w http.ResponseWriter, r *http.Request, body []byte) bool
	// After a save commits: drop the connection instead of answering.
	dropAfterCommit int
	saveDelay       time.Duration
}

func lcNewFake(t *testing.T, files map[string]lcFakeFile) *lcFake {
	f := &lcFake{t: t, userID: 7, user: "agent-a", tenant: "acme", owner: 7,
		heads: map[string]string{}, revs: map[string]map[string]lcFakeFile{}, keys: map[string]lcFakeSave{}}
	f.revs["lrev_base"] = files
	f.heads["chg_1"] = "lrev_base"
	f.ts = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.ts.Close)
	old := base
	t.Cleanup(func() { base = old })
	base = f.ts.URL
	t.Setenv("UNBOTTLE_TOKEN", lcTestToken)
	return f
}

func (f *lcFake) newRev(files map[string]lcFakeFile) string {
	f.nextRev++
	id := fmt.Sprintf("lrev_%04d", f.nextRev)
	f.revs[id] = files
	return id
}

// fakeManifestHash is the contract's formula, written out independently of the client.
func fakeManifestHash(files map[string]lcFakeFile) string {
	var paths []string
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var b strings.Builder
	b.WriteString("unbottle-lab-manifest-v1\n")
	for _, p := range paths {
		mode := "100644"
		if files[p].mode == "executable" {
			mode = "100755"
		}
		sum := sha256.Sum256(files[p].data)
		fmt.Fprintf(&b, "%s %x %d %s\n", mode, sum, len(files[p].data), p)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func fakeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fakeRefuse(w http.ResponseWriter, status int, reason string, extra map[string]any) {
	m := map[string]any{"error": reason, "reason": reason}
	for k, v := range extra {
		m[k] = v
	}
	fakeJSON(w, status, m)
}

func (f *lcFake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+lcTestToken {
		w.WriteHeader(401)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	if r.Method == "POST" {
		f.saveBody = append(f.saveBody, append([]byte(nil), body...))
	}
	hook := f.hook
	f.mu.Unlock()
	if hook != nil && hook(w, r, body) {
		return
	}
	p := r.URL.Path
	switch {
	case r.Method == "GET" && p == "/api/me":
		f.mu.Lock()
		defer f.mu.Unlock()
		fakeJSON(w, 200, map[string]any{"user": f.user, "userId": f.userID, "tenant": map[string]any{"slug": f.tenant}})
	case r.Method == "GET" && strings.HasPrefix(p, "/api/repos/notes/lab/changes/") && !strings.HasSuffix(p, "/saves"):
		f.mu.Lock()
		defer f.mu.Unlock()
		id := strings.TrimPrefix(p, "/api/repos/notes/lab/changes/")
		head, ok := f.heads[id]
		if !ok || f.owner != f.userID {
			fakeRefuse(w, 404, "not_found", nil)
			return
		}
		fakeJSON(w, 200, map[string]any{"id": id, "isOwner": true, "owner": map[string]any{"id": f.owner, "name": f.user},
			"head": map[string]any{"backend": "lab", "id": head}})
	case r.Method == "GET" && strings.HasPrefix(p, "/api/repos/notes/lab/revisions/"):
		f.mu.Lock()
		defer f.mu.Unlock()
		rest := strings.TrimPrefix(p, "/api/repos/notes/lab/revisions/")
		rev, route, _ := strings.Cut(rest, "/")
		files, ok := f.revs[rev]
		if !ok || f.owner != f.userID {
			fakeRefuse(w, 404, "not_found", nil)
			return
		}
		switch route {
		case "manifest":
			entries := []map[string]any{}
			for path, file := range files {
				sum := sha256.Sum256(file.data)
				entries = append(entries, map[string]any{"path": path, "mode": file.mode, "size": len(file.data), "sha256": "sha256:" + hex.EncodeToString(sum[:])})
			}
			fakeJSON(w, 200, map[string]any{"revision": map[string]any{"backend": "lab", "id": rev}, "manifestHash": fakeManifestHash(files), "entries": entries})
		case "raw":
			file, ok := files[r.URL.Query().Get("path")]
			if !ok {
				fakeRefuse(w, 404, "path_not_found", nil)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(file.data)
		default:
			fakeRefuse(w, 404, "not_found", nil)
		}
	case r.Method == "POST" && strings.HasPrefix(p, "/api/repos/notes/lab/changes/") && strings.HasSuffix(p, "/saves"):
		f.save(w, r, strings.TrimSuffix(strings.TrimPrefix(p, "/api/repos/notes/lab/changes/"), "/saves"), body)
	default:
		fakeRefuse(w, 404, "not_found", nil)
	}
}

func (f *lcFake) save(w http.ResponseWriter, r *http.Request, change string, body []byte) {
	n := atomic.AddInt32(&f.inFlight, 1)
	defer atomic.AddInt32(&f.inFlight, -1)
	for {
		m := atomic.LoadInt32(&f.maxFlight)
		if n <= m || atomic.CompareAndSwapInt32(&f.maxFlight, m, n) {
			break
		}
	}
	f.mu.Lock()
	delay := f.saveDelay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	var in struct {
		ExpectedHead   string `json:"expectedHead"`
		IdempotencyKey string `json:"idempotencyKey"`
		Message        string `json:"message"`
		Operations     []struct {
			Op            string  `json:"op"`
			Path          string  `json:"path"`
			Mode          string  `json:"mode"`
			Content       *string `json:"content"`
			ContentBase64 *string `json:"contentBase64"`
		} `json:"operations"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || in.IdempotencyKey == "" {
		fakeRefuse(w, 400, "invalid_input", nil)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.owner != f.userID {
		fakeRefuse(w, 404, "not_found", nil)
		return
	}
	canon, _ := json.Marshal(in)
	sum := sha256.Sum256(append([]byte(change+"\n"), canon...))
	hash := hex.EncodeToString(sum[:])
	if prev, ok := f.keys[in.IdempotencyKey]; ok {
		if prev.hash != hash {
			fakeRefuse(w, 409, "idempotency_mismatch", nil)
			return
		}
		var replay map[string]any
		json.Unmarshal(prev.resp, &replay)
		replay["replayed"] = true
		fakeJSON(w, prev.status, replay)
		return
	}
	head := f.heads[change]
	if in.ExpectedHead != head {
		fakeRefuse(w, 409, "stale_head", map[string]any{"currentHead": map[string]any{"backend": "lab", "id": head}})
		return
	}
	next := map[string]lcFakeFile{}
	for k, v := range f.revs[head] {
		next[k] = v
	}
	seen := map[string]bool{}
	for _, op := range in.Operations {
		if seen[op.Path] || lcCheckPath(op.Path) != nil {
			fakeRefuse(w, 400, "invalid_path", nil)
			return
		}
		seen[op.Path] = true
		switch op.Op {
		case "delete":
			if _, ok := next[op.Path]; !ok {
				fakeRefuse(w, 400, "invalid_input", nil)
				return
			}
			delete(next, op.Path)
		case "put":
			var data []byte
			switch {
			case op.Content != nil && op.ContentBase64 == nil:
				data = []byte(*op.Content)
			case op.ContentBase64 != nil && op.Content == nil:
				var err error
				if data, err = base64.StdEncoding.DecodeString(*op.ContentBase64); err != nil {
					fakeRefuse(w, 400, "invalid_input", nil)
					return
				}
			default:
				fakeRefuse(w, 400, "invalid_input", nil)
				return
			}
			mode := op.Mode
			if mode == "" {
				mode = "file"
			}
			next[op.Path] = lcFakeFile{mode: mode, data: data}
		default:
			fakeRefuse(w, 400, "invalid_input", nil)
			return
		}
	}
	id := f.newRev(next)
	f.heads[change] = id
	f.created++
	resp, _ := json.Marshal(map[string]any{"revision": map[string]any{"id": map[string]any{"backend": "lab", "id": id}, "manifestHash": fakeManifestHash(next)}, "replayed": false})
	f.keys[in.IdempotencyKey] = lcFakeSave{hash: hash, status: 201, resp: resp}
	if f.dropAfterCommit > 0 {
		f.dropAfterCommit--
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)
	w.Write(resp)
}

func (f *lcFake) headFiles(change string) map[string]lcFakeFile {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revs[f.heads[change]]
}

func (f *lcFake) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *lcFake) setHook(h func(w http.ResponseWriter, r *http.Request, body []byte) bool) {
	f.set(func() { f.hook = h })
}

func (f *lcFake) bodies() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.saveBody...)
}

func (f *lcFake) createdN() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created
}

func (f *lcFake) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, l := range f.log {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// lcRun runs one lab command and returns its stdout.
func lcRun(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = out
	err = labMain(args)
	os.Stdout = old
	b, _ := os.ReadFile(out.Name())
	return string(b), err
}

func lcReason(err error) string {
	var le *labError
	if errors.As(err, &le) {
		return le.Reason
	}
	return ""
}

func lcWrite(t *testing.T, path string, data string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

func lcRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var lcBinary = func() []byte {
	b := make([]byte, 512)
	for i := range b {
		b[i] = byte(i * 7)
	}
	b[3] = 0
	return b
}()

func lcBaseFiles() map[string]lcFakeFile {
	return map[string]lcFakeFile{
		"README.md":           {mode: "file", data: []byte("# notes\n")},
		"bin/run":             {mode: "executable", data: []byte("#!/bin/sh\necho hi\n")},
		"assets/logo.bin":     {mode: "file", data: lcBinary},
		"docs/guide/a.txt":    {mode: "file", data: []byte("alpha\n")},
		"docs/guide/b.txt":    {mode: "file", data: []byte("beta\n")},
		"config/app.json":     {mode: "file", data: []byte(`{"version":1}` + "\n")},
		".unbottleignore":     {mode: "file", data: []byte("*.log\nbuild/\n")},
		"nested/.unbottle/ok": {mode: "file", data: []byte("only the top-level .unbottle is reserved\n")},
	}
}

func lcTestCheckout(t *testing.T, f *lcFake) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "work")
	if _, err := lcRun(t, "checkout", "notes", "chg_1", dir); err != nil {
		t.Fatalf("checkout: %v", err)
	}
	return dir
}

func lcFileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// A checkout holds the exact bytes and modes, private metadata without the token, and a
// sync of local adds, edits, deletes, a rename and a mode change sends one atomic save.
func TestLabCheckoutRoundTripsFilesAndSyncsOneAtomicSave(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)

	for p, want := range lcBaseFiles() {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
		if err != nil || !bytes.Equal(got, want.data) {
			t.Fatalf("%s: got %q, %v", p, got, err)
		}
	}
	if runtime.GOOS != "windows" {
		if m := lcFileMode(t, filepath.Join(dir, "bin/run")); m != 0o755 {
			t.Fatalf("executable mode lost: %v", m)
		}
		if m := lcFileMode(t, filepath.Join(dir, "README.md")); m != 0o644 {
			t.Fatalf("file mode: %v", m)
		}
		if m := lcFileMode(t, dir); m != 0o700 {
			t.Fatalf("checkout dir mode: %v", m)
		}
		if m := lcFileMode(t, filepath.Join(dir, ".unbottle")); m != 0o700 {
			t.Fatalf("metadata dir mode: %v", m)
		}
		if m := lcFileMode(t, filepath.Join(dir, ".unbottle/checkout.json")); m != 0o600 {
			t.Fatalf("metadata file mode: %v", m)
		}
	}
	lcNoToken(t, dir)

	out, err := lcRun(t, "sync", dir)
	if err != nil || !strings.Contains(out, `"status": "clean"`) || f.count("POST") != 0 {
		t.Fatalf("a fresh checkout must be clean: %s %v", out, err)
	}

	// Edits with ordinary file tools.
	lcWrite(t, filepath.Join(dir, "README.md"), "# notes\nmore\n", 0o644)
	os.Remove(filepath.Join(dir, "docs/guide/b.txt"))
	os.MkdirAll(filepath.Join(dir, "img"), 0o755)
	os.Rename(filepath.Join(dir, "assets/logo.bin"), filepath.Join(dir, "img/logo.bin"))
	os.Chmod(filepath.Join(dir, "bin/run"), 0o644)
	os.Chmod(filepath.Join(dir, "config/app.json"), 0o755)
	lcWrite(t, filepath.Join(dir, "src/new.go"), "package src\n", 0o644)
	lcWrite(t, filepath.Join(dir, "debug.log"), "ignored by .unbottleignore\n", 0o644)
	lcWrite(t, filepath.Join(dir, "build/out.o"), "ignored folder\n", 0o644)
	lcWrite(t, filepath.Join(dir, "node_modules/x/index.js"), "ignored by default\n", 0o644)
	lcWrite(t, filepath.Join(dir, ".git/HEAD"), "ref: refs/heads/main\n", 0o644)

	out, err = lcRun(t, "sync", dir, "-m", "agent edits")
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	if n := f.count("POST"); n != 1 {
		t.Fatalf("want exactly one save request, got %d", n)
	}
	var sent lcSaveBody
	json.Unmarshal(f.bodies()[0], &sent)
	if sent.ExpectedHead != "lrev_base" || sent.Message != "agent edits" || !strings.HasPrefix(sent.IdempotencyKey, "lcsync-") {
		t.Fatalf("save body: %+v", sent)
	}
	var ops []string
	for _, op := range sent.Operations {
		ops = append(ops, op.Op+" "+op.Path)
	}
	want := []string{"put README.md", "delete assets/logo.bin", "put bin/run", "put config/app.json", "delete docs/guide/b.txt", "put img/logo.bin", "put src/new.go"}
	sort.Strings(want)
	sorted := append([]string(nil), ops...)
	sort.Strings(sorted)
	if strings.Join(sorted, ",") != strings.Join(want, ",") {
		t.Fatalf("operations:\n got %v\nwant %v", ops, want)
	}
	head := f.headFiles("chg_1")
	if !bytes.Equal(head["img/logo.bin"].data, lcBinary) || head["img/logo.bin"].mode != "file" {
		t.Fatal("binary file didn't round-trip through the rename")
	}
	if runtime.GOOS != "windows" && (head["bin/run"].mode != "file" || head["config/app.json"].mode != "executable") {
		t.Fatalf("mode changes not saved: %+v %+v", head["bin/run"].mode, head["config/app.json"].mode)
	}
	for _, p := range []string{"debug.log", "build/out.o", "node_modules/x/index.js", ".git/HEAD", "docs/guide/b.txt", "assets/logo.bin"} {
		if _, ok := head[p]; ok {
			t.Fatalf("%s must not be in the new revision", p)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".unbottle/pending.json")); !os.IsNotExist(err) {
		t.Fatal("journal must be cleared after the save is acknowledged")
	}
	out, _ = lcRun(t, "sync", dir)
	if !strings.Contains(out, `"status": "clean"`) || f.count("POST") != 1 {
		t.Fatalf("after an acknowledged save the tree is clean: %s", out)
	}
	lcNoToken(t, dir)
}

func lcNoToken(t *testing.T, dir string) {
	t.Helper()
	filepath.Walk(filepath.Join(dir, ".unbottle"), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			if strings.Contains(lcRead(t, p), lcTestToken) {
				t.Fatalf("token stored in %s", p)
			}
		}
		return nil
	})
}

// The server commits a save but the connection drops before the answer. The request was
// journaled first; a new process sends the identical body with the same key, the server
// replays, and only one revision exists. Edits made meanwhile go in a later request.
func TestLabSyncLostAnswerRetriesTheJournaledRequestOnce(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "README.md"), "first edit\n", 0o644)

	f.set(func() { f.dropAfterCommit = 1 })
	// An agent keeps editing while the request is in flight.
	lcTestHookAfterSend = func() {
		lcWrite(t, filepath.Join(dir, "README.md"), "second edit, while the first was in flight\n", 0o644)
		lcWrite(t, filepath.Join(dir, "later.txt"), "added in flight\n", 0o644)
		lcTestHookAfterSend = nil
	}
	t.Cleanup(func() { lcTestHookAfterSend = nil })
	_, err := lcRun(t, "sync", dir)
	if err == nil || lcReason(err) != "unreachable" {
		t.Fatalf("a dropped answer is reported as unreachable, got %v", err)
	}
	journal := lcRead(t, filepath.Join(dir, ".unbottle/pending.json"))
	if strings.Contains(journal, lcTestToken) {
		t.Fatal("journal leaks the token")
	}
	if f.createdN() != 1 {
		t.Fatalf("the server did commit once: %d", f.createdN())
	}

	// "Restart": a new command reads only the disk.
	out, err := lcRun(t, "sync", dir)
	if err != nil {
		t.Fatalf("retry: %v\n%s", err, out)
	}
	if len(f.bodies()) != 3 {
		t.Fatalf("want first attempt, its retry and one new save; got %d attempts", len(f.bodies()))
	}
	if !bytes.Equal(f.bodies()[0], f.bodies()[1]) {
		t.Fatalf("the retry must send the identical body:\n%s\n%s", f.bodies()[0], f.bodies()[1])
	}
	if !strings.Contains(string(f.bodies()[0]), "first edit") || strings.Contains(string(f.bodies()[0]), "in flight") {
		t.Fatal("the journaled body must hold the bytes read when it was built")
	}
	var res struct {
		Results []lcSyncResult `json:"results"`
	}
	json.Unmarshal([]byte(out), &res)
	if len(res.Results) != 2 || res.Results[0].Status != "replayed" || !res.Results[0].FromJournal || res.Results[1].Status != "saved" {
		t.Fatalf("results: %s", out)
	}
	var second lcSaveBody
	json.Unmarshal(f.bodies()[2], &second)
	if second.ExpectedHead != res.Results[0].Revision || second.IdempotencyKey == res.Results[0].IdempotencyKey {
		t.Fatalf("the later edits go on top of the replayed revision with a new key: %+v", second)
	}
	if f.createdN() != 2 {
		t.Fatalf("no duplicate revision: created %d", f.createdN())
	}
	head := f.headFiles("chg_1")
	if string(head["README.md"].data) != "second edit, while the first was in flight\n" || string(head["later.txt"].data) != "added in flight\n" {
		t.Fatal("edits made while in flight must be saved by the later request")
	}
}

// A stale head refuses the save; the edited files and the journal stay, and a retry never
// swaps in the new head. Pull brings in the server's change (keeping the unrelated local
// edit), and the next sync saves on top of it.
func TestLabSyncStaleHeadKeepsFilesAndJournal(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "README.md"), "local edit\n", 0o644)

	// Someone (the browser, or a rebase) moved the head, changing another file.
	f.mu.Lock()
	moved := map[string]lcFakeFile{}
	for k, v := range f.revs["lrev_base"] {
		moved[k] = v
	}
	moved["config/app.json"] = lcFakeFile{mode: "file", data: []byte(`{"version":2}` + "\n")}
	f.heads["chg_1"] = f.newRev(moved)
	newHead := f.heads["chg_1"]
	f.mu.Unlock()

	_, err := lcRun(t, "sync", dir)
	if lcReason(err) != "stale_head" {
		t.Fatalf("want stale_head, got %v", err)
	}
	var le *labError
	errors.As(err, &le)
	if !strings.Contains(string(le.Body), newHead) || !strings.Contains(string(le.Body), `"localFilesKept":true`) {
		t.Fatalf("refusal must name the current head and say the files are kept: %s", le.Body)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "local edit\n" {
		t.Fatal("local edit lost")
	}
	journal := lcRead(t, filepath.Join(dir, ".unbottle/pending.json"))
	if !strings.Contains(journal, `"stale_head"`) || !strings.Contains(journal, `"expectedHead": "lrev_base"`) {
		t.Fatalf("journal must stay with its refusal: %s", journal)
	}
	attempts := len(f.bodies())
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "stale_head" || len(f.bodies()) != attempts {
		t.Fatalf("sync again must not resend or rewrite expectedHead: %v, %d attempts", err, len(f.bodies()))
	}

	out, err := lcRun(t, "pull", dir)
	if err != nil {
		t.Fatalf("pull: %v\n%s", err, out)
	}
	if lcRead(t, filepath.Join(dir, "config/app.json")) != `{"version":2}`+"\n" || lcRead(t, filepath.Join(dir, "README.md")) != "local edit\n" {
		t.Fatal("pull must bring in the server change and keep the unrelated local edit")
	}
	if !strings.Contains(out, "archivedRefusedRequest") {
		t.Fatalf("the refused request is archived, not deleted: %s", out)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, ".unbottle/refused")); len(ents) != 1 {
		t.Fatal("refused request must be kept under .unbottle/refused")
	}
	if _, err := lcRun(t, "sync", dir); err != nil {
		t.Fatal(err)
	}
	var last lcSaveBody
	json.Unmarshal(f.bodies()[len(f.bodies())-1], &last)
	if last.ExpectedHead != newHead || len(last.Operations) != 1 || last.Operations[0].Path != "README.md" {
		t.Fatalf("the save after pull: %+v", last)
	}
}

// Another user's change, a different signed-in user or tenant, or a different server are
// refused before any file content is requested.
func TestLabCheckoutIdentityIsCheckedBeforeContent(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	f.set(func() { f.owner = 99 })
	dir := filepath.Join(t.TempDir(), "theirs")
	if _, err := lcRun(t, "checkout", "notes", "chg_1", dir); err == nil {
		t.Fatal("checkout of a change I don't own must fail")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("no directory may be created for a refused checkout")
	}
	if f.count("GET /api/repos/notes/lab/revisions/") != 0 {
		t.Fatal("no content may be downloaded")
	}

	f.set(func() { f.owner = 7 })
	dir = lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "README.md"), "edit\n", 0o644)
	before := f.count("")
	contentBefore := f.count("GET /api/repos/notes/lab/revisions/")

	f.mu.Lock()
	f.userID, f.user = 8, "agent-b"
	f.mu.Unlock()
	for _, cmd := range [][]string{{"sync", dir}, {"pull", dir}, {"restore", "-C", dir, "lrev_base", "README.md"}} {
		if _, err := lcRun(t, cmd...); lcReason(err) != "identity_mismatch" {
			t.Fatalf("%v as another user: %v", cmd, err)
		}
	}
	f.mu.Lock()
	f.userID, f.tenant = 7, "other-tenant"
	f.mu.Unlock()
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "identity_mismatch" {
		t.Fatalf("other tenant: %v", err)
	}
	if got := f.count("") - before; got != 4 || f.count("POST") != 0 || f.count("GET /api/repos/notes/lab/revisions/") != contentBefore {
		t.Fatalf("only /api/me may be asked: %d requests, log %v", got, f.log)
	}

	f.set(func() { f.tenant = "acme" })
	base = "http://127.0.0.1:1" // configured for another server
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "server_mismatch" {
		t.Fatalf("other server: %v", err)
	}
}

// Server paths are checked locally before anything is written: traversal, .git, the
// metadata folder (in any case or spelling that maps onto it), case and file/folder clashes.
func TestLabCheckoutRefusesUnsafeServerPaths(t *testing.T) {
	bad := []map[string]lcFakeFile{
		{"../escape": {mode: "file"}},
		{"a/../../escape": {mode: "file"}},
		{"/etc/passwd": {mode: "file"}},
		{`a\b`: {mode: "file"}},
		{".git/config": {mode: "file"}},
		{"src/.GIT/hooks/pre-commit": {mode: "executable"}},
		{"git~1/x": {mode: "file"}},
		{".unbottle/checkout.json": {mode: "file"}},
		{".Unbottle/pending.json": {mode: "file"}},
		{".unbottle./x": {mode: "file"}},
		{"README.md": {mode: "file"}, "readme.md": {mode: "file"}},
		{"a": {mode: "file"}, "a/b": {mode: "file"}},
		{"A": {mode: "file"}, "a/b": {mode: "file"}},
		{"x\x00y": {mode: "file"}},
		{"link": {mode: "symlink"}},
		{"dir/": {mode: "file"}},
	}
	for i, files := range bad {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			f := lcNewFake(t, files)
			parent := t.TempDir()
			dir := filepath.Join(parent, "work")
			_, err := lcRun(t, "checkout", "notes", "chg_1", dir)
			if err == nil {
				t.Fatalf("%v must be refused", files)
			}
			if f.count("GET /api/repos/notes/lab/revisions/lrev_base/raw") != 0 {
				t.Fatal("nothing may be downloaded")
			}
			if ents, _ := os.ReadDir(parent); len(ents) != 0 {
				t.Fatalf("nothing may be created: %v", ents)
			}
		})
	}
}

// Local symlinks are never followed or synced; ignored ones are skipped.
func TestLabSyncRefusesSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	lcWrite(t, secret, "outside the checkout\n", 0o600)

	os.Symlink(secret, filepath.Join(dir, "leak.txt"))
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "unsupported_file" {
		t.Fatalf("symlink to a file: %v", err)
	}
	os.Remove(filepath.Join(dir, "leak.txt"))
	os.Symlink(filepath.Dir(secret), filepath.Join(dir, "outside"))
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "unsupported_file" {
		t.Fatalf("symlink to a folder: %v", err)
	}
	os.Remove(filepath.Join(dir, "outside"))
	// A tracked file replaced by a link.
	os.Remove(filepath.Join(dir, "README.md"))
	os.Symlink(secret, filepath.Join(dir, "README.md"))
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "unsupported_file" {
		t.Fatalf("tracked file replaced by a symlink: %v", err)
	}
	os.Remove(filepath.Join(dir, "README.md"))
	lcWrite(t, filepath.Join(dir, "README.md"), "# notes\n", 0o644)
	// Inside an ignored folder: skipped.
	os.MkdirAll(filepath.Join(dir, "node_modules/.bin"), 0o755)
	os.Symlink(secret, filepath.Join(dir, "node_modules/.bin/tool"))
	out, err := lcRun(t, "sync", dir)
	if err != nil || !strings.Contains(out, `"clean"`) {
		t.Fatalf("ignored symlink: %v %s", err, out)
	}
	for _, b := range f.bodies() {
		if strings.Contains(string(b), "outside the checkout") {
			t.Fatal("a symlink target was sent")
		}
	}
	if f.count("POST") != 0 {
		t.Fatal("no save may happen")
	}
}

// A checkout never goes into an occupied directory, a file, or through a symlink.
func TestLabCheckoutNeedsANewOrEmptyDirectory(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	parent := t.TempDir()
	occupied := filepath.Join(parent, "repo")
	lcWrite(t, filepath.Join(occupied, "keep.txt"), "mine\n", 0o644)
	if _, err := lcRun(t, "checkout", "notes", "chg_1", occupied); lcReason(err) != "dir_not_empty" {
		t.Fatalf("occupied: %v", err)
	}
	if lcRead(t, filepath.Join(occupied, "keep.txt")) != "mine\n" {
		t.Fatal("touched an existing file")
	}
	file := filepath.Join(parent, "file")
	lcWrite(t, file, "x", 0o644)
	if _, err := lcRun(t, "checkout", "notes", "chg_1", file); lcReason(err) != "dir_exists" {
		t.Fatalf("file: %v", err)
	}
	if runtime.GOOS != "windows" {
		empty := filepath.Join(parent, "empty")
		os.Mkdir(empty, 0o755)
		link := filepath.Join(parent, "link")
		os.Symlink(empty, link)
		if _, err := lcRun(t, "checkout", "notes", "chg_1", link); err == nil {
			t.Fatal("checkout through a symlink must fail")
		}
		if out, err := lcRun(t, "checkout", "notes", "chg_1", empty); err != nil {
			t.Fatalf("empty dir: %v %s", err, out)
		}
	}
	if f.count("POST") != 0 {
		t.Fatal("no writes")
	}
	// Sync refuses a directory that isn't a checkout, without scanning it.
	if _, err := lcRun(t, "sync", occupied); lcReason(err) != "not_a_checkout" {
		t.Fatalf("not a checkout: %v", err)
	}
}

// Pull applies the server's changes to a clean tree, and refuses (changing nothing) when a
// local edit or an untracked file is in the way.
func TestLabPullCleanAndRefusals(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	move := func(edit func(m map[string]lcFakeFile)) {
		f.mu.Lock()
		defer f.mu.Unlock()
		m := map[string]lcFakeFile{}
		for k, v := range f.revs[f.heads["chg_1"]] {
			m[k] = v
		}
		edit(m)
		f.heads["chg_1"] = f.newRev(m)
	}
	move(func(m map[string]lcFakeFile) {
		m["README.md"] = lcFakeFile{mode: "file", data: []byte("server edit\n")}
		delete(m, "docs/guide/a.txt")
		delete(m, "docs/guide/b.txt")
		m["docs"] = lcFakeFile{mode: "file", data: []byte("docs is a file now\n")}
		m["bin/run"] = lcFakeFile{mode: "file", data: m["bin/run"].data}
		m["new/deep/file.bin"] = lcFakeFile{mode: "executable", data: lcBinary}
	})
	out, err := lcRun(t, "pull", dir)
	if err != nil {
		t.Fatalf("clean pull: %v %s", err, out)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "server edit\n" || lcRead(t, filepath.Join(dir, "docs")) != "docs is a file now\n" ||
		!bytes.Equal([]byte(lcRead(t, filepath.Join(dir, "new/deep/file.bin"))), lcBinary) {
		t.Fatal("pull didn't apply the server's files")
	}
	if runtime.GOOS != "windows" && (lcFileMode(t, filepath.Join(dir, "bin/run")) != 0o644 || lcFileMode(t, filepath.Join(dir, "new/deep/file.bin")) != 0o755) {
		t.Fatal("pull didn't apply modes")
	}
	if out, _ := lcRun(t, "sync", dir); !strings.Contains(out, `"clean"`) {
		t.Fatalf("after a pull the tree is clean: %s", out)
	}

	// Overlapping local edit: refused, nothing changed.
	move(func(m map[string]lcFakeFile) {
		m["README.md"] = lcFakeFile{mode: "file", data: []byte("server again\n")}
	})
	lcWrite(t, filepath.Join(dir, "README.md"), "my edit\n", 0o644)
	if _, err := lcRun(t, "pull", dir); lcReason(err) != "local_conflict" {
		t.Fatalf("dirty overlap: %v", err)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "my edit\n" {
		t.Fatal("dirty file overwritten")
	}
	lcWrite(t, filepath.Join(dir, "README.md"), "server edit\n", 0o644) // back to acknowledged

	// An ignored, untracked file where the server adds one: refused.
	move(func(m map[string]lcFakeFile) { m["trace.log"] = lcFakeFile{mode: "file", data: []byte("server log\n")} })
	lcWrite(t, filepath.Join(dir, "trace.log"), "my ignored log\n", 0o644)
	if _, err := lcRun(t, "pull", dir); lcReason(err) != "local_conflict" {
		t.Fatalf("untracked collision: %v", err)
	}
	if lcRead(t, filepath.Join(dir, "trace.log")) != "my ignored log\n" || lcRead(t, filepath.Join(dir, "README.md")) != "server edit\n" {
		t.Fatal("a refused pull must change nothing")
	}
	os.Remove(filepath.Join(dir, "trace.log"))

	// An ignored file where the server needs a folder: refused.
	move(func(m map[string]lcFakeFile) { m["build/x/y.txt"] = lcFakeFile{mode: "file", data: []byte("y\n")} })
	os.MkdirAll(filepath.Join(dir, "build"), 0o755)
	lcWrite(t, filepath.Join(dir, "build/x"), "ignored file in the way\n", 0o644)
	if _, err := lcRun(t, "pull", dir); lcReason(err) != "local_conflict" {
		t.Fatalf("file/folder collision: %v", err)
	}
	os.Remove(filepath.Join(dir, "build/x"))
	if out, err := lcRun(t, "pull", dir); err != nil {
		t.Fatalf("pull after clearing the way: %v %s", err, out)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "server again\n" || lcRead(t, filepath.Join(dir, "build/x/y.txt")) != "y\n" {
		t.Fatal("final pull incomplete")
	}
}

// A pull interrupted after its journal (with some files already in place) is finished by
// the next command; local edits made in between stop it instead of being overwritten.
func TestLabPullInterruptedResumes(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	f.mu.Lock()
	m := map[string]lcFakeFile{}
	for k, v := range f.revs["lrev_base"] {
		m[k] = v
	}
	m["README.md"] = lcFakeFile{mode: "file", data: []byte("v2\n")}
	m["config/app.json"] = lcFakeFile{mode: "file", data: []byte("{}\n")}
	delete(m, "docs/guide/a.txt")
	f.heads["chg_1"] = f.newRev(m)
	target := f.heads["chg_1"]
	f.mu.Unlock()

	lcTestHookAfterPullJournal = func(tr *lcTree) error {
		var plan lcPullPlan
		if err := tr.readMeta(lcPullFile, &plan); err != nil {
			return err
		}
		tr.apply(plan.Ops[:1]) // one file landed, then the process died
		return errors.New("simulated crash")
	}
	_, err := lcRun(t, "pull", dir)
	lcTestHookAfterPullJournal = nil
	if err == nil {
		t.Fatal("the simulated crash must surface")
	}
	if _, err := os.Stat(filepath.Join(dir, ".unbottle/pull.json")); err != nil {
		t.Fatal("pull journal must remain")
	}
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "pull_incomplete" {
		t.Fatalf("sync must not run over a half-applied pull: %v", err)
	}
	out, err := lcRun(t, "pull", dir)
	if err != nil || !strings.Contains(out, `"resumedInterruptedPull": true`) {
		t.Fatalf("resume: %v %s", err, out)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "v2\n" || lcRead(t, filepath.Join(dir, "config/app.json")) != "{}\n" {
		t.Fatal("resume didn't finish")
	}
	if _, err := os.Stat(filepath.Join(dir, "docs/guide/a.txt")); !os.IsNotExist(err) {
		t.Fatal("deletion not applied")
	}
	if _, err := os.Stat(filepath.Join(dir, ".unbottle/staging")); !os.IsNotExist(err) {
		t.Fatal("staging must be cleared")
	}
	out, _ = lcRun(t, "local", "status", dir)
	if !strings.Contains(out, `"head": "`+target+`"`) {
		t.Fatalf("head not recorded: %s", out)
	}

	// Interrupted again, but this time the agent edits a file the plan still has to write.
	f.mu.Lock()
	m2 := map[string]lcFakeFile{}
	for k, v := range m {
		m2[k] = v
	}
	m2["README.md"] = lcFakeFile{mode: "file", data: []byte("v3\n")}
	f.heads["chg_1"] = f.newRev(m2)
	f.mu.Unlock()
	lcTestHookAfterPullJournal = func(*lcTree) error { return errors.New("simulated crash") }
	lcRun(t, "pull", dir)
	lcTestHookAfterPullJournal = nil
	lcWrite(t, filepath.Join(dir, "README.md"), "edited during the crash\n", 0o644)
	if _, err := lcRun(t, "pull", dir); lcReason(err) != "local_conflict" {
		t.Fatalf("resume over a local edit must stop: %v", err)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "edited during the crash\n" {
		t.Fatal("local edit overwritten by resume")
	}
}

// Watch saves one request at a time, backs off through an outage with the same journaled
// request, and on cancel keeps unsent files and the request in flight.
func TestLabWatchSerializesRetriesAndCancelKeepsDrafts(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	f.set(func() { f.saveDelay = 50 * time.Millisecond })
	var outage atomic.Int32
	outage.Store(2)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method == "POST" && outage.Load() > 0 {
			outage.Add(-1)
			w.WriteHeader(503)
			return true
		}
		return false
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var buf lcSyncBuffer
	done := make(chan error, 1)
	go func() {
		done <- lcWatch(ctx, dir, lcWatchOpts{Interval: 250 * time.Millisecond, MaxBackoff: 500 * time.Millisecond, Settle: true}, &buf)
	}()
	lcWrite(t, filepath.Join(dir, "a.txt"), "one\n", 0o644)
	lcEventually(t, func() bool { return f.headFiles("chg_1")["a.txt"].data != nil })
	if !strings.Contains(buf.String(), `"event":"retrying"`) {
		t.Fatalf("outage must be reported as retrying: %s", buf.String())
	}
	keys := map[string]bool{}
	for _, b := range f.bodies() {
		var s lcSaveBody
		json.Unmarshal(b, &s)
		keys[s.IdempotencyKey] = true
	}
	if len(keys) != 1 || len(f.bodies()) != 3 {
		t.Fatalf("retries must resend one journaled request: %d keys, %d attempts", len(keys), len(f.bodies()))
	}
	for i := 0; i < 3; i++ {
		lcWrite(t, filepath.Join(dir, fmt.Sprintf("burst-%d.txt", i)), "x\n", 0o644)
		time.Sleep(120 * time.Millisecond)
	}
	lcEventually(t, func() bool { return f.headFiles("chg_1")["burst-2.txt"].data != nil })
	if m := atomic.LoadInt32(&f.maxFlight); m != 1 {
		t.Fatalf("saves must be serialized, saw %d at once", m)
	}

	// The server hangs on the next save; Ctrl-C while it's in flight.
	release := make(chan struct{})
	var hung atomic.Bool
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method == "POST" {
			hung.Store(true)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return true
		}
		return false
	})
	lcWrite(t, filepath.Join(dir, "draft.txt"), "unsent draft\n", 0o644)
	lcEventually(t, hung.Load)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancel is a clean stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch didn't stop on cancel")
	}
	close(release)
	if !strings.Contains(buf.String(), `"reason":"interrupted"`) || !strings.Contains(buf.String(), `"pending":"lcsync-`) {
		t.Fatalf("stop event must name the journaled request: %s", buf.String())
	}
	if lcRead(t, filepath.Join(dir, "draft.txt")) != "unsent draft\n" {
		t.Fatal("draft lost")
	}
	pending := lcRead(t, filepath.Join(dir, ".unbottle/pending.json"))
	f.set(func() { f.hook = nil })
	if _, err := lcRun(t, "sync", dir); err != nil {
		t.Fatal(err)
	}
	if string(f.headFiles("chg_1")["draft.txt"].data) != "unsent draft\n" {
		t.Fatal("the draft must be saved by the next sync")
	}
	var p lcPending
	json.Unmarshal([]byte(pending), &p)
	last := f.bodies()[len(f.bodies())-1]
	if string(last) != p.Body || p.Body == "" {
		t.Fatal("the next sync must send the journaled request unchanged")
	}
}

// Watch stops (with a machine-readable reason) on a stale head and on an identity change.
func TestLabWatchStopsOnStaleHeadAndIdentity(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	f.mu.Lock()
	f.heads["chg_1"] = f.newRev(f.revs["lrev_base"])
	f.mu.Unlock()
	lcWrite(t, filepath.Join(dir, "a.txt"), "one\n", 0o644)
	var buf lcSyncBuffer
	err := lcWatch(context.Background(), dir, lcWatchOpts{Interval: 250 * time.Millisecond}, &buf)
	if lcReason(err) != "stale_head" || !strings.Contains(buf.String(), `"reason":"stale_head"`) {
		t.Fatalf("stale: %v %s", err, buf.String())
	}
	if lcRead(t, filepath.Join(dir, "a.txt")) != "one\n" {
		t.Fatal("file lost")
	}
	f.mu.Lock()
	f.userID = 8
	f.mu.Unlock()
	buf = lcSyncBuffer{}
	if err := lcWatch(context.Background(), dir, lcWatchOpts{Interval: 250 * time.Millisecond}, &buf); lcReason(err) != "identity_mismatch" {
		t.Fatalf("identity: %v %s", err, buf.String())
	}
}

// Restore copies an exact revision's file in as a new local edit; sync then saves it as a
// new revision, and the history is left as it was.
func TestLabRestoreBecomesANewRevision(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "README.md"), "v2\n", 0o644)
	os.Remove(filepath.Join(dir, "bin/run"))
	if _, err := lcRun(t, "sync", dir); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	v2 := f.heads["chg_1"]
	f.mu.Unlock()

	// An unsent edit is never replaced.
	lcWrite(t, filepath.Join(dir, "README.md"), "unsent\n", 0o644)
	if _, err := lcRun(t, "restore", "-C", dir, "lrev_base", "README.md"); lcReason(err) != "local_changes" {
		t.Fatalf("restore over an unsent edit: %v", err)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "unsent\n" {
		t.Fatal("unsent edit replaced")
	}
	lcWrite(t, filepath.Join(dir, "README.md"), "v2\n", 0o644)

	out, err := lcRun(t, "restore", "-C", dir, "lrev_base", "README.md", "bin")
	if err != nil {
		t.Fatalf("restore: %v %s", err, out)
	}
	if lcRead(t, filepath.Join(dir, "README.md")) != "# notes\n" || lcRead(t, filepath.Join(dir, "bin/run")) != "#!/bin/sh\necho hi\n" {
		t.Fatal("restore didn't write the old files")
	}
	if runtime.GOOS != "windows" && lcFileMode(t, filepath.Join(dir, "bin/run")) != 0o755 {
		t.Fatal("restore lost the mode")
	}
	if f.count("POST") != 1 {
		t.Fatal("restore alone must not save")
	}
	out, err = lcRun(t, "sync", dir, "-m", "restore README and bin from base")
	if err != nil {
		t.Fatal(err)
	}
	var last lcSaveBody
	json.Unmarshal(f.bodies()[len(f.bodies())-1], &last)
	if last.ExpectedHead != v2 || len(last.Operations) != 2 {
		t.Fatalf("restore is saved on top of the current head: %+v", last)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if string(f.revs[v2]["README.md"].data) != "v2\n" || string(f.revs["lrev_base"]["README.md"].data) != "# notes\n" {
		t.Fatal("history changed")
	}
	if f.heads["chg_1"] == v2 || string(f.revs[f.heads["chg_1"]]["README.md"].data) != "# notes\n" {
		t.Fatal("restore must produce a new revision")
	}
}

// Whole-snapshot restore needs a clean tree and deletes what the revision doesn't have.
func TestLabRestoreAll(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "extra.txt"), "added later\n", 0o644)
	lcWrite(t, filepath.Join(dir, "README.md"), "changed\n", 0o644)
	if _, err := lcRun(t, "restore", "-C", dir, "-all", "lrev_base"); lcReason(err) != "local_changes" {
		t.Fatalf("restore -all over unsent edits: %v", err)
	}
	if _, err := lcRun(t, "sync", dir); err != nil {
		t.Fatal(err)
	}
	if out, err := lcRun(t, "restore", "-C", dir, "-all", "lrev_base"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "extra.txt")); !os.IsNotExist(err) || lcRead(t, filepath.Join(dir, "README.md")) != "# notes\n" {
		t.Fatal("snapshot not restored")
	}
	lcRun(t, "sync", dir)
	got := f.headFiles("chg_1")
	if fakeManifestHash(got) != fakeManifestHash(lcBaseFiles()) {
		t.Fatal("the new revision must equal the restored snapshot")
	}
}

// Tampered or exposed metadata is refused.
func TestLabCheckoutMetadataGuards(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "README.md"), "edit\n", 0o644)
	f.set(func() { f.dropAfterCommit = 1 })
	lcRun(t, "sync", dir)
	pending := filepath.Join(dir, ".unbottle/pending.json")
	orig := lcRead(t, pending)
	var p map[string]any
	json.Unmarshal([]byte(orig), &p)
	p["expectedHead"] = "lrev_other"
	b, _ := json.Marshal(p)
	os.WriteFile(pending, b, 0o600)
	p["body"] = strings.Replace(p["body"].(string), "lrev_base", "lrev_other", 1)
	b, _ = json.Marshal(p)
	os.WriteFile(pending, b, 0o600)
	if _, err := lcRun(t, "sync", dir); lcReason(err) != "metadata_unsafe" {
		t.Fatalf("altered journal: %v", err)
	}
	os.WriteFile(pending, []byte(orig), 0o600)
	if runtime.GOOS != "windows" {
		os.Chmod(pending, 0o644)
		if _, err := lcRun(t, "sync", dir); lcReason(err) != "metadata_unsafe" {
			t.Fatalf("readable journal: %v", err)
		}
		os.Chmod(pending, 0o600)
		os.Chmod(filepath.Join(dir, ".unbottle"), 0o755)
		if _, err := lcRun(t, "sync", dir); lcReason(err) != "metadata_unsafe" {
			t.Fatalf("open metadata folder: %v", err)
		}
		os.Chmod(filepath.Join(dir, ".unbottle"), 0o700)
		state := filepath.Join(dir, ".unbottle/checkout.json")
		saved := lcRead(t, state)
		os.Remove(state)
		other := filepath.Join(t.TempDir(), "checkout.json")
		lcWrite(t, other, saved, 0o600)
		os.Symlink(other, state)
		if _, err := lcRun(t, "sync", dir); lcReason(err) != "metadata_unsafe" {
			t.Fatalf("symlinked metadata: %v", err)
		}
		os.Remove(state)
		lcWrite(t, state, saved, 0o600)
	}
	if _, err := lcRun(t, "sync", dir); err != nil {
		t.Fatalf("restored metadata: %v", err)
	}
	if f.createdN() != 1 {
		t.Fatalf("one revision: %d", f.createdN())
	}
}

func TestLabCheckPathRules(t *testing.T) {
	for _, p := range []string{"a", "a/b.txt", "nested/.unbottle/x", ".unbottleignore", ".github/workflows/ci.yml", "dir.d/x", "unicodé/ß"} {
		if err := lcCheckPath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "/a", "a/", "a//b", "./a", "a/./b", "..", "a/..", `a\b`, "a\x01", "a\u0085", ".git", "x/.Git/y", ".git./x", "GIT~1", ".unbottle", ".UNBOTTLE/x", ".unbottle /x", "a./b", "a /b", strings.Repeat("a", 256), strings.Repeat("a/", 600) + "a", string([]byte{0xff})} {
		if lcCheckPath(p) == nil {
			t.Errorf("%q must be refused", p)
		}
	}
}

func TestLabIgnoreRules(t *testing.T) {
	ig := &lcIgnore{rules: lcParseIgnore("# comment\n*.log\nbuild/\n/top.txt\ndocs/*.tmp\n!keep.log\n[\n")}
	cases := map[string]bool{
		"x.log": true, "a/b/x.log": true, "build/out": true, "a/build/out": true, "build": false,
		"top.txt": true, "a/top.txt": false, "docs/x.tmp": true, "docs/a/x.tmp": false, "src/main.go": false, "keep.log": true,
	}
	for p, want := range cases {
		if got := ig.match(p, false); got != want {
			t.Errorf("%s: got %v want %v", p, got, want)
		}
	}
	if !ig.match("build", true) {
		t.Error("build/ matches the folder")
	}
}

// A tracked file inside an ignored folder stays tracked.
func TestLabTrackedFilesInIgnoredFoldersStayTracked(t *testing.T) {
	files := lcBaseFiles()
	files["node_modules/vendored.js"] = lcFakeFile{mode: "file", data: []byte("tracked\n")}
	f := lcNewFake(t, files)
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "node_modules/vendored.js"), "tracked, edited\n", 0o644)
	lcWrite(t, filepath.Join(dir, "node_modules/untracked.js"), "ignored\n", 0o644)
	if _, err := lcRun(t, "sync", dir); err != nil {
		t.Fatal(err)
	}
	head := f.headFiles("chg_1")
	if string(head["node_modules/vendored.js"].data) != "tracked, edited\n" {
		t.Fatal("tracked file in ignored folder not synced")
	}
	if _, ok := head["node_modules/untracked.js"]; ok {
		t.Fatal("untracked ignored file synced")
	}
}

func TestLabCheckoutCommandsAreRegistered(t *testing.T) {
	help := labHelp()
	for _, c := range []string{"checkout <repo> <change> <new-dir>", "sync [<dir>]", "pull [<dir>]", "watch [<dir>]", "restore [-C DIR]", "local status [<dir>]"} {
		if !strings.Contains(help, c) {
			t.Errorf("help lacks %q", c)
		}
	}
	dir := t.TempDir()
	if _, err := lcRun(t, "local", "status", dir); lcReason(err) != "not_a_checkout" {
		t.Fatalf("local status dispatch: %v", err)
	}
}

func lcEventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type lcSyncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *lcSyncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *lcSyncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// One writer per checkout: a running command's lock refuses a second one with a clear
// reason; a lock left by a process that is gone is taken over.
func TestLabCheckoutLockSerializesCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process liveness check is POSIX")
	}
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "README.md"), "edit\n", 0o644)
	lock := filepath.Join(dir, ".unbottle/lock")
	os.WriteFile(lock, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
	for _, cmd := range [][]string{{"sync", dir}, {"pull", dir}, {"restore", "-C", dir, "lrev_base", "README.md"}} {
		if _, err := lcRun(t, cmd...); lcReason(err) != "checkout_busy" {
			t.Fatalf("%v while locked: %v", cmd, err)
		}
	}
	if f.count("POST") != 0 || lcRead(t, filepath.Join(dir, "README.md")) != "edit\n" {
		t.Fatal("a locked checkout must not be written")
	}
	os.WriteFile(lock, []byte("2147483646\n"), 0o600) // no such process
	if _, err := lcRun(t, "sync", dir); err != nil {
		t.Fatalf("stale lock: %v", err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("lock must be released")
	}
}

// --- Follow-up 1 regressions ---
//
// The two TestReviewSol* tests below are the independent reviewer's tests, copied unchanged
// (gofmt only) from review-client/review_sol_client_test.go.

func reviewSolRemote(f *lcFake, files map[string]lcFakeFile) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	rev := f.newRev(files)
	f.heads["chg_1"] = rev
	return rev
}

func TestReviewSolPullFileToDirectoryRestart(t *testing.T) {
	f := lcNewFake(t, map[string]lcFakeFile{"a": {mode: "file", data: []byte("before")}})
	dir := lcTestCheckout(t, f)
	target := reviewSolRemote(f, map[string]lcFakeFile{"a/b": {mode: "file", data: []byte("after")}})
	lcTestHookAfterPullJournal = func(tr *lcTree) error {
		var plan lcPullPlan
		if err := tr.readMeta(lcPullFile, &plan); err != nil {
			return err
		}
		if err := tr.apply(plan.Ops); err != nil {
			return err
		}
		return errors.New("owned interruption after file application, before state save")
	}
	t.Cleanup(func() { lcTestHookAfterPullJournal = nil })
	_, err := lcRun(t, "pull", dir)
	lcTestHookAfterPullJournal = nil
	if err == nil {
		t.Fatal("interruption missing")
	}
	t.Logf("first pull: %v; landed a/b=%q", err, lcRead(t, filepath.Join(dir, "a/b")))
	out, err := lcRun(t, "pull", dir)
	t.Logf("restart pull: %v %s", err, out)
	if err != nil {
		t.Errorf("pull must resume an already-applied valid file-to-directory transition to %s: %v", target, err)
	}
	_, err = lcRun(t, "sync", dir)
	t.Logf("normal sync after restart: %v", err)
}

func TestReviewSolResumeDoesNotFollowSymlinkIntoGit(t *testing.T) {
	f := lcNewFake(t, map[string]lcFakeFile{"src/keep": {mode: "file", data: []byte("owned bytes")}})
	dir := lcTestCheckout(t, f)
	reviewSolRemote(f, map[string]lcFakeFile{})
	lcTestHookAfterPullJournal = func(*lcTree) error { return errors.New("owned interruption before apply") }
	t.Cleanup(func() { lcTestHookAfterPullJournal = nil })
	if _, err := lcRun(t, "pull", dir); err == nil {
		t.Fatal("interruption missing")
	}
	lcTestHookAfterPullJournal = nil
	if err := os.Rename(filepath.Join(dir, "src"), filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, "src")); err != nil {
		t.Fatal(err)
	}
	t.Logf("owned .git/keep before resumed pull: %q", lcRead(t, filepath.Join(dir, ".git/keep")))
	out, err := lcRun(t, "pull", dir)
	t.Logf("resumed pull: %v %s", err, out)
	if _, statErr := os.Lstat(filepath.Join(dir, ".git/keep")); os.IsNotExist(statErr) {
		t.Error("resumed pull deleted owned .git/keep through parent symlink")
	}
}

// The reverse change, folder -> file, interrupted after it was applied, resumes too; files
// added locally elsewhere in the meantime are kept as unsent edits.
func TestLabPullFolderToFileRestartKeepsUnrelatedEdits(t *testing.T) {
	f := lcNewFake(t, map[string]lcFakeFile{"a/b": {mode: "file", data: []byte("before")}, "other.txt": {mode: "file", data: []byte("o\n")}})
	dir := lcTestCheckout(t, f)
	target := reviewSolRemote(f, map[string]lcFakeFile{"a": {mode: "executable", data: []byte("after")}, "other.txt": {mode: "file", data: []byte("o\n")}})
	lcTestHookAfterPullJournal = func(tr *lcTree) error {
		var plan lcPullPlan
		if err := tr.readMeta(lcPullFile, &plan); err != nil {
			return err
		}
		if err := tr.apply(plan.Ops); err != nil {
			return err
		}
		return errors.New("interrupted after applying, before the state was saved")
	}
	t.Cleanup(func() { lcTestHookAfterPullJournal = nil })
	if _, err := lcRun(t, "pull", dir); err == nil {
		t.Fatal("interruption missing")
	}
	lcTestHookAfterPullJournal = nil
	lcWrite(t, filepath.Join(dir, "new-local.txt"), "made during the interruption\n", 0o644)
	if out, err := lcRun(t, "pull", dir); err != nil || !strings.Contains(out, `"resumedInterruptedPull": true`) {
		t.Fatalf("resume folder -> file: %v %s", err, out)
	}
	if lcRead(t, filepath.Join(dir, "a")) != "after" || lcHead(t, dir) != target {
		t.Fatal("not at the target")
	}
	if runtime.GOOS != "windows" && lcFileMode(t, filepath.Join(dir, "a")) != 0o755 {
		t.Fatal("mode")
	}
	if lcRead(t, filepath.Join(dir, "new-local.txt")) != "made during the interruption\n" {
		t.Fatal("unrelated local file lost")
	}
	out, err := lcRun(t, "sync", dir)
	if err != nil {
		t.Fatalf("sync after resume: %v %s", err, out)
	}
	var last lcSaveBody
	b := f.bodies()
	json.Unmarshal(b[len(b)-1], &last)
	if last.ExpectedHead != target || len(last.Operations) != 1 || last.Operations[0].Path != "new-local.txt" {
		t.Fatalf("only the unrelated local file is sent, on the target: %+v", last)
	}
}

// Both directions after a partial interruption (deletions done, writes not) also finish.
func TestLabPullShapeChangePartialRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to map[string]lcFakeFile
		check    string
	}{
		{"file-to-folder", map[string]lcFakeFile{"a": {mode: "file", data: []byte("x")}}, map[string]lcFakeFile{"a/b": {mode: "file", data: []byte("y")}}, "a/b"},
		{"folder-to-file", map[string]lcFakeFile{"a/b": {mode: "file", data: []byte("x")}}, map[string]lcFakeFile{"a": {mode: "file", data: []byte("y")}}, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := lcNewFake(t, tc.from)
			dir := lcTestCheckout(t, f)
			reviewSolRemote(f, tc.to)
			lcTestHookAfterPullJournal = func(tr *lcTree) error {
				var plan lcPullPlan
				if err := tr.readMeta(lcPullFile, &plan); err != nil {
					return err
				}
				var dels []lcOp
				for _, op := range plan.Ops {
					if op.New == nil {
						dels = append(dels, op)
					}
				}
				if err := tr.apply(dels); err != nil {
					return err
				}
				return errors.New("interrupted between deletions and writes")
			}
			t.Cleanup(func() { lcTestHookAfterPullJournal = nil })
			lcRun(t, "pull", dir)
			lcTestHookAfterPullJournal = nil
			if _, err := lcRun(t, "pull", dir); err != nil {
				t.Fatalf("resume: %v", err)
			}
			if lcRead(t, filepath.Join(dir, tc.check)) != "y" {
				t.Fatal("not applied")
			}
		})
	}
}

// Obstacles to a shape change are refused, before and after an interruption, and kept.
func TestLabPullShapeChangeObstaclesAreRefused(t *testing.T) {
	// folder -> file with an untracked (ignored) file left in the folder: refused up front.
	f := lcNewFake(t, map[string]lcFakeFile{"a/b": {mode: "file", data: []byte("x")}})
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "a/trace.log"), "ignored, untracked\n", 0o644)
	lcWrite(t, filepath.Join(dir, ".unbottle/ignore"), "*.log\n", 0o600)
	reviewSolRemote(f, map[string]lcFakeFile{"a": {mode: "file", data: []byte("y")}})
	if _, err := lcRun(t, "pull", dir); lcReason(err) != "local_conflict" {
		t.Fatalf("untracked file in a folder that becomes a file: %v", err)
	}
	if lcRead(t, filepath.Join(dir, "a/b")) != "x" || lcRead(t, filepath.Join(dir, "a/trace.log")) != "ignored, untracked\n" {
		t.Fatal("refused pull changed files")
	}

	// file -> folder, interrupted before applying; meanwhile the file is edited (dirty): the
	// resume stops and keeps the edit.
	f2 := lcNewFake(t, map[string]lcFakeFile{"a": {mode: "file", data: []byte("x")}})
	dir2 := lcTestCheckout(t, f2)
	reviewSolRemote(f2, map[string]lcFakeFile{"a/b": {mode: "file", data: []byte("y")}})
	lcTestHookAfterPullJournal = func(*lcTree) error { return errors.New("interrupted before applying") }
	t.Cleanup(func() { lcTestHookAfterPullJournal = nil })
	lcRun(t, "pull", dir2)
	lcTestHookAfterPullJournal = nil
	lcWrite(t, filepath.Join(dir2, "a"), "dirty\n", 0o644)
	if _, err := lcRun(t, "pull", dir2); lcReason(err) != "local_conflict" {
		t.Fatalf("dirty file during resume: %v", err)
	}
	if lcRead(t, filepath.Join(dir2, "a")) != "dirty\n" {
		t.Fatal("dirty file lost")
	}

	// file -> folder applied, then a different file is put in the folder's place: refused.
	f3 := lcNewFake(t, map[string]lcFakeFile{"a": {mode: "file", data: []byte("x")}})
	dir3 := lcTestCheckout(t, f3)
	reviewSolRemote(f3, map[string]lcFakeFile{"a/b": {mode: "file", data: []byte("y")}})
	lcTestHookAfterPullJournal = func(tr *lcTree) error {
		var plan lcPullPlan
		tr.readMeta(lcPullFile, &plan)
		tr.apply(plan.Ops)
		return errors.New("interrupted after applying")
	}
	lcRun(t, "pull", dir3)
	lcTestHookAfterPullJournal = nil
	lcWrite(t, filepath.Join(dir3, "a/b"), "edited after the interruption\n", 0o644)
	if _, err := lcRun(t, "pull", dir3); lcReason(err) != "local_conflict" {
		t.Fatalf("edited new file during resume: %v", err)
	}
	if lcRead(t, filepath.Join(dir3, "a/b")) != "edited after the interruption\n" {
		t.Fatal("edit lost")
	}
}

// A folder replaced by a link (to .git, or outside the checkout) is never written, deleted,
// chmod'ed or read through, by pull, resume, restore or sync.
func TestLabNoOperationFollowsALinkedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	files := map[string]lcFakeFile{"src/keep": {mode: "file", data: []byte("k")}, "src/run": {mode: "file", data: []byte("r")}, "src/edit": {mode: "file", data: []byte("e")}}
	swap := func(t *testing.T, dir, to string) string {
		t.Helper()
		if err := os.Rename(filepath.Join(dir, "src"), filepath.Join(dir, to)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, filepath.Join(dir, "src")); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, to)
	}
	snapshot := func(t *testing.T, d string) string {
		var b strings.Builder
		filepath.Walk(d, func(p string, info os.FileInfo, err error) error {
			if err == nil {
				fmt.Fprintf(&b, "%s %v %d\n", strings.TrimPrefix(p, d), info.Mode(), info.Size())
				if info.Mode().IsRegular() {
					b.WriteString(lcRead(t, p))
				}
			}
			return nil
		})
		return b.String()
	}
	// Each case: interrupt a pull after its journal, swap src for a link, run a public command.
	for _, tc := range []struct {
		name   string
		target map[string]lcFakeFile
		cmd    func(dir string) []string
	}{
		{"resume-delete", map[string]lcFakeFile{"src/run": files["src/run"], "src/edit": files["src/edit"]}, nil},
		{"resume-write", map[string]lcFakeFile{"src/keep": files["src/keep"], "src/run": files["src/run"], "src/edit": {mode: "file", data: []byte("new")}, "src/new": {mode: "file", data: []byte("n")}}, nil},
		{"resume-chmod", map[string]lcFakeFile{"src/keep": files["src/keep"], "src/run": {mode: "executable", data: []byte("r")}, "src/edit": files["src/edit"]}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := lcNewFake(t, files)
			dir := lcTestCheckout(t, f)
			reviewSolRemote(f, tc.target)
			lcTestHookAfterPullJournal = func(*lcTree) error { return errors.New("interrupted") }
			t.Cleanup(func() { lcTestHookAfterPullJournal = nil })
			lcRun(t, "pull", dir)
			lcTestHookAfterPullJournal = nil
			moved := swap(t, dir, ".git")
			before := snapshot(t, moved)
			if _, err := lcRun(t, "pull", dir); lcReason(err) != "local_conflict" {
				t.Fatalf("resume through a link: %v", err)
			}
			if after := snapshot(t, moved); after != before {
				t.Fatalf(".git changed:\n%s\n---\n%s", before, after)
			}
			if _, err := os.Stat(filepath.Join(dir, ".unbottle/pull.json")); err != nil {
				t.Fatal("the journal must stay for a later resume")
			}
		})
	}
	// A fresh pull and a restore: the precheck refuses before anything is written.
	t.Run("fresh-pull-and-restore", func(t *testing.T) {
		f := lcNewFake(t, files)
		dir := lcTestCheckout(t, f)
		outside := filepath.Join(t.TempDir(), "outside")
		if err := os.Rename(filepath.Join(dir, "src"), outside); err != nil {
			t.Fatal(err)
		}
		os.Symlink(outside, filepath.Join(dir, "src"))
		before := snapshot(t, outside)
		reviewSolRemote(f, map[string]lcFakeFile{"src/keep": {mode: "file", data: []byte("changed")}, "src/run": files["src/run"], "src/edit": files["src/edit"]})
		if _, err := lcRun(t, "pull", dir); err == nil {
			t.Fatal("pull through a linked folder must fail")
		}
		if _, err := lcRun(t, "restore", "-C", dir, "lrev_base", "src/keep"); err == nil {
			t.Fatal("restore through a linked folder must fail")
		}
		if _, err := lcRun(t, "sync", dir); lcReason(err) != "unsupported_file" {
			t.Fatalf("sync must refuse the link: %v", err)
		}
		if after := snapshot(t, outside); after != before {
			t.Fatal("files outside changed")
		}
		if f.count("POST") != 0 {
			t.Fatal("nothing may be sent")
		}
	})
}

// A write interrupted between its temporary file and the rename leaves a temporary name the
// next sync ignores.
func TestLabSyncIgnoresUnfinishedWrites(t *testing.T) {
	f := lcNewFake(t, lcBaseFiles())
	dir := lcTestCheckout(t, f)
	lcWrite(t, filepath.Join(dir, "docs", lcTmpPrefix+"0123abcd"), "half-written\n", 0o600)
	if out, err := lcRun(t, "sync", dir); err != nil || !strings.Contains(out, `"clean"`) {
		t.Fatalf("%v %s", err, out)
	}
}
