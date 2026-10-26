package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A fake lab API that records every request. Handlers decide the answer per route.
type fakeLab struct {
	t    *testing.T
	mu   sync.Mutex
	reqs []recorded
}

type recorded struct {
	Method, Path, RawPath string
	Body                  map[string]any
}

func (f *fakeLab) serve(h func(w http.ResponseWriter, r *http.Request, body map[string]any)) *httptest.Server {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer unbottle_tok" {
			w.WriteHeader(401)
			return
		}
		var body map[string]any
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			if len(b) > 0 {
				if err := json.Unmarshal(b, &body); err != nil {
					f.t.Errorf("request body isn't JSON: %s", b)
				}
			}
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{r.Method, r.URL.Path, r.URL.EscapedPath(), body})
		f.mu.Unlock()
		h(w, r, body)
	}))
	f.t.Cleanup(ts.Close)
	oldBase := base
	f.t.Cleanup(func() { base = oldBase })
	base = ts.URL
	f.t.Setenv("UNBOTTLE_TOKEN", "unbottle_tok")
	return ts
}

// log copies the recorded requests; handlers append to them on the server's goroutines.
func (f *fakeLab) log() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

// runLab runs one lab command and returns its stdout.
func runLab(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, _ := os.CreateTemp(t.TempDir(), "out")
	old := os.Stdout
	os.Stdout = out
	err := labMain(args)
	os.Stdout = old
	b, _ := os.ReadFile(out.Name())
	return string(b), err
}

// hangUp closes the connection without an answer: the request may or may not have been
// applied, as after a dropped network link.
func hangUp(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// A save whose answer is lost is retried by running the same command again: the key was
// written into the request file before the first attempt, so both attempts carry the same
// key and body, and the server's replay is reported.
func TestLabSaveRetryReusesTheKeyInTheRequestFile(t *testing.T) {
	f := &fakeLab{t: t}
	attempts := 0
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if r.URL.Path != "/api/repos/notes/lab/changes/chg_1/saves" {
			w.WriteHeader(404)
			return
		}
		attempts++
		if attempts == 1 {
			hangUp(w)
			return
		}
		writeJSON(w, 201, map[string]any{"revision": map[string]any{"id": map[string]string{"backend": "lab", "id": "lrev_2"}}, "replayed": true})
	})
	dir := t.TempDir()
	req := filepath.Join(dir, "save.json")
	os.WriteFile(req, []byte(`{"expectedHead":"lrev_1","message":"bump","operations":[{"op":"put","path":"api/schema.json","content":"{\"version\":2}\n"}]}`), 0o600)

	if _, err := runLab(t, "save", "notes", "chg_1", req); err == nil {
		t.Fatal("a lost answer must be reported as a failure")
	}
	saved, _ := os.ReadFile(req)
	var file map[string]any
	json.Unmarshal(saved, &file)
	key, _ := file["idempotencyKey"].(string)
	if !strings.HasPrefix(key, "cli-") {
		t.Fatalf("key not saved in the request file before sending: %s", saved)
	}
	if info, _ := os.Stat(req); info.Mode().Perm() != 0o600 {
		t.Fatalf("request file permissions changed: %v", info.Mode())
	}
	out, err := runLab(t, "save", "notes", "chg_1", req)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.log()) != 2 {
		t.Fatalf("%d requests", len(f.log()))
	}
	a, _ := json.Marshal(f.log()[0].Body)
	b, _ := json.Marshal(f.log()[1].Body)
	if string(a) != string(b) || f.log()[0].Body["idempotencyKey"] != key {
		t.Fatalf("retry differs:\n%s\n%s", a, b)
	}
	var res map[string]any
	json.Unmarshal([]byte(out), &res)
	if res["replayed"] != true || res["idempotencyKey"] != key || res["keySource"] != "file" {
		t.Fatalf("output %s", out)
	}
}

// Editing the operations without changing the key is refused by the server, not sent as a
// new save; an explicit -key that contradicts the file is refused before anything is sent.
func TestLabSaveKeyIsNeverSilentlyReplaced(t *testing.T) {
	f := &fakeLab{t: t}
	var firstBody string
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		b, _ := json.Marshal(body["operations"])
		if firstBody == "" {
			firstBody = string(b)
			writeJSON(w, 201, map[string]any{"replayed": false})
			return
		}
		if string(b) != firstBody {
			writeJSON(w, 409, map[string]any{"error": "idempotency key reused with a different request", "reason": "idempotency_mismatch"})
			return
		}
		writeJSON(w, 201, map[string]any{"replayed": true})
	})
	req := filepath.Join(t.TempDir(), "save.json")
	os.WriteFile(req, []byte(`{"expectedHead":"lrev_1","operations":[{"op":"delete","path":"a"}]}`), 0o644)
	if _, err := runLab(t, "save", "notes", "chg_1", req); err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	b, _ := os.ReadFile(req)
	json.Unmarshal(b, &file)
	file["operations"] = []any{map[string]any{"op": "delete", "path": "b"}}
	nb, _ := json.Marshal(file)
	os.WriteFile(req, nb, 0o644)
	_, err := runLab(t, "save", "notes", "chg_1", req)
	var le *labError
	if !errors.As(err, &le) || le.Reason != "idempotency_mismatch" || le.Status != 409 {
		t.Fatalf("changed body with the old key: %v", err)
	}
	n := len(f.log())
	if _, err := runLab(t, "save", "notes", "chg_1", req, "-key", "other-key"); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("contradicting -key: %v", err)
	}
	if len(f.log()) != n {
		t.Fatal("a contradicting -key was sent")
	}
}

// A stale head comes back as a structured refusal with the current head for the agent.
func TestLabSaveStaleHeadIsStructured(t *testing.T) {
	f := &fakeLab{t: t}
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		writeJSON(w, 409, map[string]any{"error": "workspace head moved", "reason": "stale_head", "currentHead": map[string]string{"backend": "lab", "id": "lrev_9"}})
	})
	in, _ := os.CreateTemp(t.TempDir(), "in")
	in.WriteString(`{"operations":[{"op":"put","path":"a.txt","content":"mine"}]}`)
	in.Seek(0, 0)
	oldIn := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = oldIn }()
	_, err := runLab(t, "save", "notes", "chg_1", "-", "-key", "k1", "-expected-head", "lrev_1")
	var le *labError
	if !errors.As(err, &le) || le.Reason != "stale_head" {
		t.Fatalf("%v", err)
	}
	var details map[string]any
	json.Unmarshal(le.Body, &details)
	if details["currentHead"].(map[string]any)["id"] != "lrev_9" {
		t.Fatalf("details %s", le.Body)
	}
}

// -expected-head current reads the head once and keeps it in the request file with the key,
// so a retry sends the same body even if the workspace moved meanwhile.
func TestLabSaveExpectedHeadCurrentIsPersisted(t *testing.T) {
	f := &fakeLab{t: t}
	head := "lrev_5"
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/repos/notes/lab/changes/chg_1":
			writeJSON(w, 200, map[string]any{"id": "chg_1", "head": map[string]string{"backend": "lab", "id": head}})
		case "POST /api/repos/notes/lab/changes/chg_1/saves":
			hangUp(w)
		}
	})
	dir := t.TempDir()
	local := filepath.Join(dir, "logo.bin")
	os.WriteFile(local, []byte{0x89, 'P', 'N', 'G', 0}, 0o644)
	req := filepath.Join(dir, "save.json")
	os.WriteFile(req, []byte(`{"operations":[{"op":"put","path":"logo.png","file":"`+local+`"}]}`), 0o644)
	runLab(t, "save", "notes", "chg_1", req, "-expected-head", "current")
	head = "lrev_6"
	runLab(t, "save", "notes", "chg_1", req, "-expected-head", "current")
	var saves []recorded
	for _, r := range f.log() {
		if r.Method == "POST" {
			saves = append(saves, r)
		}
	}
	if len(saves) != 2 || saves[0].Body["expectedHead"] != "lrev_5" || saves[1].Body["expectedHead"] != "lrev_5" {
		t.Fatalf("saves %+v", saves)
	}
	op := saves[0].Body["operations"].([]any)[0].(map[string]any)
	if op["contentBase64"] != "iVBORwA=" || op["file"] != nil || op["content"] != nil {
		t.Fatalf("binary file operation %v", op)
	}
}

// Names in URLs are escaped: a repository or ID can't change the route.
func TestLabPathsAreEscaped(t *testing.T) {
	f := &fakeLab{t: t}
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) { writeJSON(w, 200, map[string]any{}) })
	if _, err := runLab(t, "change", "show", "a/b c", "../x?y"); err != nil {
		t.Fatal(err)
	}
	if got := f.log()[0].RawPath; got != "/api/repos/a%2Fb%20c/lab/changes/..%2Fx%3Fy" {
		t.Fatalf("path %s", got)
	}
	if _, err := runLab(t, "cat", "notes", "lrev_1", "dir/a&b.txt"); err != nil {
		t.Fatal(err)
	}
	if got := f.log()[1].Path; got != "/api/repos/notes/lab/revisions/lrev_1/file" {
		t.Fatalf("path %s", got)
	}
}

// Exports never overwrite or follow a link, and a checksum mismatch leaves no file.
func TestLabExportIsSafe(t *testing.T) {
	f := &fakeLab{t: t}
	payload := []byte("ustar archive bytes")
	sum := sha256.Sum256(payload)
	good := "sha256:" + hex.EncodeToString(sum[:])
	header := good
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		w.Header().Set("Content-Type", "application/x-tar")
		w.Header().Set("X-Unbottle-Artifact-SHA256", header)
		w.Write(payload)
	})
	dir := t.TempDir()
	out := filepath.Join(dir, "release.tar")
	res, err := runLab(t, "export", "notes", "rel_1", "-o", out)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); string(b) != string(payload) || !strings.Contains(res, `"verified": true`) {
		t.Fatalf("export %q %s", b, res)
	}
	if _, err := runLab(t, "export", "notes", "rel_1", "-o", out); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("overwrite: %v", err)
	}
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link.tar")
	os.Symlink(target, link) // dangling
	if _, err := runLab(t, "export", "notes", "rel_1", "-o", link); err == nil {
		t.Fatal("followed a symlink")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("wrote through the symlink")
	}
	header = "sha256:" + strings.Repeat("0", 64)
	bad := filepath.Join(dir, "bad.tar")
	if _, err := runLab(t, "export", "notes", "rel_1", "-o", bad); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("mismatch: %v", err)
	}
	if _, err := os.Lstat(bad); !os.IsNotExist(err) {
		t.Fatal("kept a corrupt download")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".unbottle-download-") {
			t.Fatalf("left a temporary file: %s", e.Name())
		}
	}
}

// A promote retried after a lost answer reports the release instead of a bare refusal.
func TestLabPromoteRetryReportsTheRelease(t *testing.T) {
	f := &fakeLab{t: t}
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/repos/notes/lab/candidates/cand_1/promote":
			if body["expectedChannelVersion"] != float64(3) {
				t.Errorf("body %v", body)
			}
			writeJSON(w, 409, map[string]any{"error": "channel moved", "reason": "stale_channel", "channelVersion": 4})
		case "GET /api/repos/notes/lab/candidates/cand_1":
			writeJSON(w, 200, map[string]any{"id": "cand_1", "status": "promoted", "release": "rel_7"})
		case "GET /api/repos/notes/lab/releases/rel_7":
			writeJSON(w, 200, map[string]any{"id": "rel_7", "number": 3})
		}
	})
	out, err := runLab(t, "promote", "notes", "cand_1", "-expected-version", "3")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"alreadyPromoted": true`) || !strings.Contains(out, `"rel_7"`) {
		t.Fatalf("%s", out)
	}
}

// Candidate inputs from flags; the generated key is reported for a retry with -key.
func TestLabCandidateFromFlags(t *testing.T) {
	f := &fakeLab{t: t}
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		writeJSON(w, 201, map[string]any{"id": "cand_1"})
	})
	out, err := runLab(t, "candidate", "create", "notes", "-base-version", "2", "-input", "lrev_a,lrev_b", "-input", "lrev_c")
	if err != nil {
		t.Fatal(err)
	}
	b := f.log()[0].Body
	if b["baseChannelVersion"] != float64(2) || len(b["inputs"].([]any)) != 3 || !strings.HasPrefix(b["idempotencyKey"].(string), "cli-") {
		t.Fatalf("body %v", b)
	}
	if !strings.Contains(out, `"keySource": "generated"`) {
		t.Fatalf("%s", out)
	}
}

// Commands from other files register without editing the dispatch; built-ins win.
func TestLabExtensionsRegister(t *testing.T) {
	var got []string
	registerLabCommand("testext run", labExtension{Usage: "unbottle lab testext run <x>   an extension", Run: func(a []string) error { got = a; return nil }})
	defer delete(labExtensions, "testext run")
	if _, err := runLab(t, "testext", "run", "a", "b"); err != nil || strings.Join(got, ",") != "a,b" {
		t.Fatalf("%v %v", err, got)
	}
	if h := labHelp(); !strings.Contains(h, "More commands:\n") || !strings.Contains(h, "\n  unbottle lab testext run <x>") {
		t.Fatal(labHelp())
	}
}

// Rebase settles the target version and head once, in the request file with the key, and
// reads custom resolution content from local files; an integration conflict is structured.
func TestLabRebaseAndIntegrate(t *testing.T) {
	f := &fakeLab{t: t}
	version := 7
	f.serve(func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/repos/notes/lab/integration":
			writeJSON(w, 200, map[string]any{"integration": map[string]any{"version": version}, "history": []any{}})
		case "GET /api/repos/notes/lab/changes/chg_1":
			writeJSON(w, 200, map[string]any{"head": map[string]string{"backend": "lab", "id": "lrev_h"}})
		case "POST /api/repos/notes/lab/changes/chg_1/rebase":
			hangUp(w)
		case "POST /api/repos/notes/lab/integrate":
			writeJSON(w, 409, map[string]any{"error": "conflict", "reason": "integration_conflict", "integrationVersion": 7,
				"base": map[string]string{"id": "lrev_b"}, "current": map[string]string{"id": "lrev_c"}, "proposed": map[string]string{"id": "lrev_h"},
				"conflicts": []any{map[string]string{"path": "a.txt", "kind": "both_modified"}}})
		case "POST /api/repos/notes/lab/candidates":
			writeJSON(w, 201, map[string]any{"id": "cand_9"})
		}
	})
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "merged.txt"), []byte("both\n"), 0o644)
	req := filepath.Join(dir, "rebase.json")
	os.WriteFile(req, []byte(`{"resolutions":[{"path":"a.txt","choice":"custom","file":"`+filepath.Join(dir, "merged.txt")+`"}]}`), 0o644)
	runLab(t, "rebase", "notes", "chg_1", req, "-target", "current", "-expected-head", "current")
	version = 8 // development moves; the retry must still send the settled body
	runLab(t, "rebase", "notes", "chg_1", req, "-target", "current", "-expected-head", "current")
	var posts []recorded
	for _, r := range f.log() {
		if r.Method == "POST" {
			posts = append(posts, r)
		}
	}
	if len(posts) != 2 {
		t.Fatalf("%d posts", len(posts))
	}
	a, _ := json.Marshal(posts[0].Body)
	b, _ := json.Marshal(posts[1].Body)
	if string(a) != string(b) || posts[0].Body["targetIntegrationVersion"] != float64(7) || posts[0].Body["expectedHead"] != "lrev_h" {
		t.Fatalf("rebase bodies:\n%s\n%s", a, b)
	}
	res := posts[0].Body["resolutions"].([]any)[0].(map[string]any)
	if res["content"] != "both\n" || res["file"] != nil {
		t.Fatalf("resolution %v", res)
	}
	_, err := runLab(t, "integrate", "notes", "-revision", "lrev_h", "-key", "k-int")
	var le *labError
	if !errors.As(err, &le) || le.Reason != "integration_conflict" || !strings.Contains(string(le.Body), `"current"`) {
		t.Fatalf("%v", err)
	}
	if _, err := runLab(t, "candidate", "create", "notes", "-base-version", "1", "-integration", "current"); err != nil {
		t.Fatal(err)
	}
	last := f.log()[len(f.log())-1].Body
	if last["integrationVersion"] != float64(8) || last["inputs"] != nil {
		t.Fatalf("freeze body %v", last)
	}
}
