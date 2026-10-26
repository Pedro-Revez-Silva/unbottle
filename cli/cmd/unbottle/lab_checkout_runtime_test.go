package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The local client against the real server: built from this tree into the test's own
// scratch directory and run in loopback dev mode with the lab enabled. GitHub is a loopback
// fake that refuses the synthetic token, so nothing borrows real credentials. A proxy in
// front of the server can drop an answer after the server has committed the save.
func TestLabCheckoutAgainstTheRealServer(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the server")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	_, self, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(self), "..", "..", "..")
	scratch := t.TempDir()
	bin := filepath.Join(scratch, "unbottle-server")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "./server/cmd/unbottle")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the server: %v\n%s", err, out)
	}

	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"message":"Bad credentials"}`)
	}))
	defer github.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	for _, d := range []string{"data", "home", "web"} {
		os.MkdirAll(filepath.Join(scratch, d), 0o700)
	}
	os.WriteFile(filepath.Join(scratch, "web", "index.html"), []byte("<!doctype html>"), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := exec.CommandContext(ctx, bin)
	srv.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(scratch, "home"), "TMPDIR=" + scratch,
		"UNBOTTLE_AUTH_MODE=dev", "UNBOTTLE_ADDR=" + addr, "UNBOTTLE_DATA_DIR=" + filepath.Join(scratch, "data"),
		"UNBOTTLE_WEB_DIR=" + filepath.Join(scratch, "web"), "UNBOTTLE_CONTINUOUS_POC=1",
		"GITHUB_TOKEN=synthetic-not-a-real-token", "UNBOTTLE_GITHUB_API_URL=" + github.URL + "/",
		"UNBOTTLE_LOG_LEVEL=warn",
	}
	var logs lcSyncBuffer
	srv.Stdout, srv.Stderr = &logs, &logs
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		srv.Wait()
		if t.Failed() {
			t.Logf("server log:\n%s", logs.String())
		}
	}()
	upstream, _ := url.Parse("http://" + addr)
	lcWaitHealthy(t, upstream.String()+"/healthz")

	// The proxy: drops the answer to the next save after the server has committed it.
	var dropNextSave atomic.Bool
	rp := httputil.NewSingleHostReverseProxy(upstream)
	rp.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.Method == "POST" && strings.HasSuffix(resp.Request.URL.Path, "/saves") && resp.StatusCode == 201 && dropNextSave.CompareAndSwap(true, false) {
			return fmt.Errorf("dropping the answer")
		}
		return nil
	}
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if conn, _, herr := w.(http.Hijacker).Hijack(); herr == nil {
			conn.Close()
		}
	}
	proxy := httptest.NewServer(rp)
	defer proxy.Close()
	old := base
	defer func() { base = old }()
	base = proxy.URL
	t.Setenv("UNBOTTLE_TOKEN", "unbottle_synthetic_runtime_token")

	api := func(method, path string, in any, want int) map[string]any {
		t.Helper()
		var body io.Reader
		if in != nil {
			b, _ := json.Marshal(in)
			body = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, upstream.String()+path, body)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d, want %d: %v", method, path, resp.StatusCode, want, out)
		}
		return out
	}
	api("POST", "/api/repos/native", map[string]string{"name": "labrt"}, 201)
	api("POST", "/api/repos/labrt/lab", map[string]any{}, 201)
	changeA := api("POST", "/api/repos/labrt/lab/changes", map[string]string{"title": "agent A"}, 201)["id"].(string)
	changeB := api("POST", "/api/repos/labrt/lab/changes", map[string]string{"title": "agent B"}, 201)["id"].(string)
	revisions := func(change string) int {
		return len(api("GET", "/api/repos/labrt/lab/changes/"+change, nil, 200)["revisions"].([]any))
	}

	dirA := filepath.Join(scratch, "agent-a")
	dirB := filepath.Join(scratch, "agent-b")
	if out, err := lcRun(t, "checkout", "labrt", changeA, dirA); err != nil {
		t.Fatalf("checkout A: %v %s", err, out)
	}
	if out, err := lcRun(t, "checkout", "labrt", changeB, dirB); err != nil {
		t.Fatalf("checkout B: %v %s", err, out)
	}

	// Agent A writes text, binary and an executable; one sync is one revision.
	lcWrite(t, filepath.Join(dirA, "README.md"), "# runtime\n", 0o644)
	lcWrite(t, filepath.Join(dirA, "assets/blob.bin"), string(lcBinary), 0o644)
	lcWrite(t, filepath.Join(dirA, "bin/run"), "#!/bin/sh\necho ok\n", 0o755)
	lcWrite(t, filepath.Join(dirA, "docs/a.txt"), "a\n", 0o644)
	before := revisions(changeA)
	if out, err := lcRun(t, "sync", dirA, "-m", "first"); err != nil {
		t.Fatalf("sync A: %v %s", err, out)
	}
	if got := revisions(changeA); got != before+1 {
		t.Fatalf("one save, one revision: %d -> %d", before, got)
	}
	headA := lcHead(t, dirA)
	man := api("GET", "/api/repos/labrt/lab/revisions/"+headA+"/manifest", nil, 200)
	modes := map[string]string{}
	for _, e := range man["entries"].([]any) {
		m := e.(map[string]any)
		modes[m["path"].(string)] = m["mode"].(string)
	}
	if len(modes) != 4 || modes["bin/run"] != "executable" || modes["assets/blob.bin"] != "file" {
		t.Fatalf("server manifest: %v", modes)
	}
	resp, err := http.Get(upstream.String() + "/api/repos/labrt/lab/revisions/" + headA + "/raw?path=assets/blob.bin")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(raw, lcBinary) {
		t.Fatal("binary bytes changed on the server")
	}

	// Rename + delete + mode change; the server commits but the answer is lost.
	os.Rename(filepath.Join(dirA, "docs/a.txt"), filepath.Join(dirA, "docs/renamed.txt"))
	os.Remove(filepath.Join(dirA, "README.md"))
	os.Chmod(filepath.Join(dirA, "bin/run"), 0o644)
	before = revisions(changeA)
	dropNextSave.Store(true)
	if _, err := lcRun(t, "sync", dirA); lcReason(err) != "unreachable" {
		t.Fatalf("lost answer: %v", err)
	}
	if got := revisions(changeA); got != before+1 {
		t.Fatalf("the server did commit: %d -> %d", before, got)
	}
	out, err := lcRun(t, "sync", dirA)
	if err != nil || !strings.Contains(out, `"replayed"`) {
		t.Fatalf("retry must replay: %v %s", err, out)
	}
	if got := revisions(changeA); got != before+1 {
		t.Fatalf("the retry must not save twice: %d -> %d", before, got)
	}

	// Someone else (the browser) saves to A's workspace: the local sync is stale.
	cur := lcHead(t, dirA)
	api("POST", "/api/repos/labrt/lab/changes/"+changeA+"/saves", map[string]any{"expectedHead": cur, "idempotencyKey": "browser-1", "message": "from the browser",
		"operations": []map[string]any{{"op": "put", "path": "web.txt", "content": "browser\n"}}}, 201)
	lcWrite(t, filepath.Join(dirA, "local.txt"), "local\n", 0o644)
	if _, err := lcRun(t, "sync", dirA); lcReason(err) != "stale_head" {
		t.Fatalf("stale: %v", err)
	}
	if out, err := lcRun(t, "pull", dirA); err != nil {
		t.Fatalf("pull: %v %s", err, out)
	}
	if lcRead(t, filepath.Join(dirA, "web.txt")) != "browser\n" || lcRead(t, filepath.Join(dirA, "local.txt")) != "local\n" {
		t.Fatal("pull must bring the browser's file and keep the local one")
	}
	if out, err := lcRun(t, "sync", dirA); err != nil {
		t.Fatalf("sync after pull: %v %s", err, out)
	}

	// Restore README.md from the first revision as a new edit, then save it.
	if out, err := lcRun(t, "restore", "-C", dirA, headA, "README.md"); err != nil {
		t.Fatalf("restore: %v %s", err, out)
	}
	if out, err := lcRun(t, "sync", dirA, "-m", "restore README"); err != nil {
		t.Fatalf("sync restore: %v %s", err, out)
	}
	final := lcHead(t, dirA)
	resp, err = http.Get(upstream.String() + "/api/repos/labrt/lab/revisions/" + final + "/raw?path=README.md")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(raw) != "# runtime\n" || final == headA {
		t.Fatal("restore must become a new revision with the old content")
	}

	// Agent B's workspace is separate.
	lcWrite(t, filepath.Join(dirB, "b.txt"), "b\n", 0o644)
	if out, err := lcRun(t, "sync", dirB); err != nil {
		t.Fatalf("sync B: %v %s", err, out)
	}
	if out, _ := lcRun(t, "local", "status", dirA); !strings.Contains(out, `"added": []`) {
		t.Fatalf("A must be clean and unaffected by B: %s", out)
	}
	lcNoToken(t, dirA)
}

func lcHead(t *testing.T, dir string) string {
	t.Helper()
	var st lcState
	if err := json.Unmarshal([]byte(lcRead(t, filepath.Join(dir, ".unbottle/checkout.json"))), &st); err != nil {
		t.Fatal(err)
	}
	return st.Head
}

func lcWaitHealthy(t *testing.T, u string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(u); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("server didn't become healthy")
}
