package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type ctEnv struct {
	t       *testing.T
	scratch string
	server  string
	cli     string
	home    string
	repo    string
	clone   string
	gitURL  string
}

var ctBuild struct {
	once        sync.Once
	dir         string
	server, cli string
	err         error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if ctBuild.dir != "" {
		if err := os.RemoveAll(ctBuild.dir); err != nil {
			fmt.Fprintf(os.Stderr, "removing the binaries the tests built: %v\n", err)
		}
	}
	os.Exit(code)
}

func ctBinaries(t *testing.T) (string, string) {
	t.Helper()
	ctBuild.once.Do(func() {
		_, self, _, _ := runtime.Caller(0)
		root := filepath.Join(filepath.Dir(self), "..", "..", "..")
		dir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "unbottle-change-cli-bin-")
		if err != nil {
			ctBuild.err = err
			return
		}
		ctBuild.dir = dir
		ctBuild.server, ctBuild.cli = filepath.Join(dir, "unbottle-server"), filepath.Join(dir, "unbottle")
		for out, pkg := range map[string]string{ctBuild.server: "./server/cmd/unbottle", ctBuild.cli: "./cli/cmd/unbottle"} {
			cmd := exec.Command("go", "build", "-buildvcs=false", "-o", out, pkg)
			cmd.Dir = root
			if b, err := cmd.CombinedOutput(); err != nil {
				ctBuild.err = fmt.Errorf("building %s: %v\n%s", pkg, err, b)
				return
			}
		}
	})
	if ctBuild.err != nil {
		t.Fatal(ctBuild.err)
	}
	return ctBuild.server, ctBuild.cli
}

func newCtEnv(t *testing.T, files map[string]string) *ctEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the server")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	for _, tool := range []string{"go", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is needed on PATH: %v", tool, err)
		}
	}
	srvBin, cliBin := ctBinaries(t)
	e := &ctEnv{t: t, scratch: t.TempDir(), cli: cliBin, repo: "work"}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(github.Close)
	port := reservePort(t)
	addr := port.addr
	e.home = filepath.Join(e.scratch, "home")
	for _, d := range []string{"data", "home", "web"} {
		os.MkdirAll(filepath.Join(e.scratch, d), 0o700)
	}
	os.WriteFile(filepath.Join(e.scratch, "web", "index.html"), []byte("<!doctype html>"), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	srv := exec.CommandContext(ctx, srvBin)
	srv.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + e.home, "TMPDIR=" + e.scratch,
		"UNBOTTLE_AUTH_MODE=dev", "UNBOTTLE_ADDR=" + addr, "UNBOTTLE_DATA_DIR=" + filepath.Join(e.scratch, "data"),
		"UNBOTTLE_WEB_DIR=" + filepath.Join(e.scratch, "web"), "UNBOTTLE_CHANGES=on",
		"GITHUB_TOKEN=synthetic-not-a-real-token", "UNBOTTLE_GITHUB_API_URL=" + github.URL + "/", "UNBOTTLE_LOG_LEVEL=warn",
	}
	srv.ExtraFiles = []*os.File{port.lock}
	var logs lcSyncBuffer
	srv.Stdout, srv.Stderr = &logs, &logs
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		srv.Wait()
		if t.Failed() {
			t.Logf("server log:\n%s", logs.String())
		}
	})
	e.server = "http://" + addr
	lcWaitHealthy(t, e.server+"/healthz")
	var repo map[string]any
	e.api("POST", "/api/repos/native", map[string]string{"name": e.repo}, 201, &repo)
	var detail struct {
		Clone struct {
			HTTP *string `json:"http"`
		} `json:"clone"`
	}
	e.api("GET", "/api/repos/"+e.repo, nil, 200, &detail)
	e.gitURL = *detail.Clone.HTTP
	e.clone = filepath.Join(e.scratch, "seed")
	e.git(e.scratch, "clone", "-q", e.gitURL, e.clone)
	e.git(e.clone, "checkout", "-q", "-b", "main")
	for p, content := range files {
		writeTestFile(t, filepath.Join(e.clone, p), content)
	}
	e.git(e.clone, "add", "-A")
	e.git(e.clone, "commit", "-qm", "seed")
	e.git(e.clone, "push", "-q", "origin", "main")
	return e
}

func writeTestFile(t *testing.T, p, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	mode := os.FileMode(0o644)
	if strings.HasPrefix(content, "#!") {
		mode = 0o755
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func (e *ctEnv) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "HOME="+e.home,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *ctEnv) api(method, p string, in any, want int, out any) {
	e.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.server+p, body)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		e.t.Fatalf("%s %s: %d, want %d: %s", method, p, resp.StatusCode, want, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatalf("%s %s: %v", method, p, err)
		}
	}
}

func (e *ctEnv) cmd(server string, args ...string) *exec.Cmd {
	c := exec.Command(e.cli, append([]string{"change"}, args...)...)
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.home, "TMPDIR=" + e.scratch, "UNBOTTLE_URL=" + server, "UNBOTTLE_TOKEN=unbottle_synthetic_runtime_token"}
	return c
}

func (e *ctEnv) run(args ...string) (string, error) {
	e.t.Helper()
	return e.runAt(e.server, args...)
}

func (e *ctEnv) runAt(server string, args ...string) (string, error) {
	e.t.Helper()
	var out, errb bytes.Buffer
	c := e.cmd(server, args...)
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	if err != nil {
		return out.String() + errb.String(), fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func (e *ctEnv) must(args ...string) string {
	e.t.Helper()
	out, err := e.run(args...)
	if err != nil {
		e.t.Fatalf("unbottle change %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (e *ctEnv) mustJSON(out any, args ...string) {
	e.t.Helper()
	raw := e.must(append(args, "-json")...)
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		e.t.Fatalf("unbottle change %s: not JSON: %v\n%s", strings.Join(args, " "), err, raw)
	}
}

func (e *ctEnv) fails(reason string, args ...string) map[string]any {
	e.t.Helper()
	out, err := e.run(append(args, "-json")...)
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

func (e *ctEnv) create(title string) string {
	e.t.Helper()
	var ch chChange
	e.mustJSON(&ch, "create", e.repo, "-title", title)
	return ch.ID
}

func (e *ctEnv) change(id string) chChange {
	e.t.Helper()
	var ch chChange
	e.api("GET", "/api/repos/"+e.repo+"/changes/"+id, nil, 200, &ch)
	return ch
}

func (e *ctEnv) serverTree(id, at string) string {
	e.t.Helper()
	var l chListing
	e.api("GET", "/api/repos/"+e.repo+"/changes/"+id+"/tree?recursive=true&at="+at, nil, 200, &l)
	var lines []string
	for _, x := range l.Entries {
		lines = append(lines, x.Mode+" "+x.OID+" "+x.Path)
	}
	return strings.Join(lines, "\n")
}

func (e *ctEnv) landViaREST(title string, ops ...map[string]any) {
	e.t.Helper()
	var ch chChange
	e.api("POST", "/api/repos/"+e.repo+"/changes", map[string]any{"title": title}, 201, &ch)
	var saved chWriteAnswer
	e.api("POST", "/api/repos/"+e.repo+"/changes/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head, "idempotencyKey": "rest-" + randHex(6), "operations": ops}, 201, &saved)
	e.api("POST", "/api/repos/"+e.repo+"/changes/"+ch.ID+"/land", map[string]any{"expectedHead": saved.Change.Head}, 200, nil)
}

func restPut(p, content string) map[string]any {
	return map[string]any{"op": "put", "path": p, "content": content}
}

func (e *ctEnv) read(p string) string {
	e.t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() && rel == chMetaDir {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

var ctSeed = map[string]string{
	"README.md":           "# work\n",
	"src/app.go":          "package app\n\nfunc App() int { return 1 }\n",
	"src/util/strings.go": "package util\n",
	"docs/guide.md":       "guide\n",
	"docs/.gitignore":     "*.draft\n",
	".gitignore":          "*.log\nbuild/\n",
	"bin/run":             "#!/bin/sh\necho run\n",
	"assets/logo.bin":     "\x00\x01\x02logo",
}

func TestChangeCLIRoundTripEqualsGit(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	os.Symlink("README.md", filepath.Join(e.clone, "link"))
	e.git(e.clone, "add", "-A")
	e.git(e.clone, "commit", "-qm", "a symlink")
	e.git(e.clone, "push", "-q", "origin", "main")
	id := e.create("Round trip")
	dir := filepath.Join(e.scratch, "rt")
	var co map[string]any
	e.mustJSON(&co, "checkout", e.repo, id, dir)
	if co["files"].(float64) != 8 || co["treeFiles"].(float64) != 9 || co["skipped"].(map[string]any)["link"] != "symlink" {
		t.Fatalf("checkout: %v", co)
	}
	if got := dirFiles(t, dir); strings.Join(got, ",") != ".gitignore,README.md,assets/logo.bin,bin/run,docs/.gitignore,docs/guide.md,src/app.go,src/util/strings.go" {
		t.Fatalf("files on disk: %v", got)
	}
	if info, _ := os.Stat(filepath.Join(dir, "bin/run")); info.Mode().Perm() != 0o755 {
		t.Fatalf("bin/run mode %v", info.Mode())
	}
	ls := e.must("ls", e.repo, id, "-r")
	if !strings.Contains(ls, "120000 symlink") || !strings.Contains(ls, "link  (symlink, listed but never checked out)") {
		t.Fatalf("ls lists the symlink:\n%s", ls)
	}

	edits := func(root string) {
		writeTestFile(t, filepath.Join(root, "src/app.go"), "package app\n\nfunc App() int { return 2 }\n")
		writeTestFile(t, filepath.Join(root, "docs/new.md"), "new\n")
		os.Remove(filepath.Join(root, "docs/guide.md"))
		os.Chmod(filepath.Join(root, "bin/run"), 0o644)
		os.Chmod(filepath.Join(root, "README.md"), 0o755)
		os.WriteFile(filepath.Join(root, "assets/logo.bin"), []byte("\x00\xffnew logo"), 0o644)
	}
	edits(dir)
	var st struct {
		Local struct {
			Modified, Added, Deleted []string
		} `json:"local"`
	}
	e.mustJSON(&st, "status", dir)
	if strings.Join(st.Local.Modified, ",") != "README.md,assets/logo.bin,bin/run,src/app.go" || strings.Join(st.Local.Added, ",") != "docs/new.md" || strings.Join(st.Local.Deleted, ",") != "docs/guide.md" {
		t.Fatalf("status: %+v", st.Local)
	}
	var saved map[string]any
	e.mustJSON(&saved, "save", dir, "-m", "round trip")
	if saved["saved"] != true {
		t.Fatalf("save: %v", saved)
	}
	edits(e.clone)
	e.git(e.clone, "add", "-A")
	want := e.git(e.clone, "ls-tree", "-r", "--format=%(objectmode) %(objectname) %(path)", e.git(e.clone, "write-tree"))
	if got := e.serverTree(id, "head"); got != want {
		t.Fatalf("the change's tree after one save:\n%s\nwhat Git makes of the same edits:\n%s", got, want)
	}
	if ch := e.change(id); ch.Saves != 1 {
		t.Fatalf("saves: %d", ch.Saves)
	}
	if out := e.must("status", dir); !strings.Contains(out, "local: no unsaved edits") {
		t.Fatalf("status after save:\n%s", out)
	}
	var nothing map[string]any
	e.mustJSON(&nothing, "save", dir)
	if nothing["saved"] != false || e.change(id).Saves != 1 {
		t.Fatalf("a second save with nothing to save: %v", nothing)
	}
	if out := e.must("cat", e.repo, id, "src/app.go"); out != "package app\n\nfunc App() int { return 2 }\n" {
		t.Fatalf("cat: %q", out)
	}
	if out := e.must("cat", e.repo, id, "src/app.go", "-at", "base"); !strings.Contains(out, "return 1") {
		t.Fatalf("cat at base: %q", out)
	}
	var landed chWriteAnswer
	e.mustJSON(&landed, "land", dir)
	if landed.Change.State != "landed" || landed.Commit == "" {
		t.Fatalf("land: %+v", landed)
	}
	e.git(e.clone, "fetch", "-q", "origin", "main")
	if e.git(e.clone, "rev-parse", "FETCH_HEAD") != landed.Commit || e.git(e.clone, "rev-parse", "FETCH_HEAD^{tree}") != e.git(e.clone, "write-tree") {
		t.Fatal("main after the land is not the tree Git made")
	}
	e.fails("change_closed", "save", dir)
}

func TestChangeCLIPartialCheckout(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Partial")
	dir := filepath.Join(e.scratch, "partial")
	e.must("checkout", e.repo, id, dir, "src/app.go", "docs/*.md")
	if got := dirFiles(t, dir); strings.Join(got, ",") != ".gitignore,docs/.gitignore,docs/guide.md,src/app.go" {
		t.Fatalf("partial checkout brought down: %v", got)
	}
	e.fails("no_match", "add-paths", dir, "nothing/here")
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 3 }\n")
	os.Remove(filepath.Join(dir, "docs/guide.md"))
	writeTestFile(t, filepath.Join(dir, "src/extra.go"), "package app\n")
	writeTestFile(t, filepath.Join(dir, "README.md"), "a local file where the change has one\n")
	var st struct {
		Local struct {
			Held []chHeld `json:"held"`
		} `json:"local"`
	}
	e.mustJSON(&st, "status", dir)
	if len(st.Local.Held) != 1 || st.Local.Held[0].Path != "README.md" || st.Local.Held[0].Reason != "not_checked_out" {
		t.Fatalf("a new local file over a path never brought down: %+v", st.Local.Held)
	}
	os.Remove(filepath.Join(dir, "README.md"))
	before := e.serverTree(id, "head")
	e.must("save", dir)
	var changed struct {
		Paths []struct{ Path, Status string } `json:"paths"`
	}
	e.api("GET", "/api/repos/"+e.repo+"/changes/"+id+"/changed", nil, 200, &changed)
	var got []string
	for _, p := range changed.Paths {
		got = append(got, p.Status+" "+p.Path)
	}
	if strings.Join(got, ",") != "deleted docs/guide.md,modified src/app.go,added src/extra.go" {
		t.Fatalf("the save touched: %v", got)
	}
	after := e.serverTree(id, "head")
	for _, line := range strings.Split(before, "\n") {
		if p := line[strings.LastIndex(line, " ")+1:]; p != "src/app.go" && p != "docs/guide.md" && !strings.Contains(after, line) {
			t.Fatalf("a path never brought down changed: %s", line)
		}
	}
	var added map[string]any
	e.mustJSON(&added, "add-paths", dir, "src/**", "bin")
	if got := dirFiles(t, dir); strings.Join(got, ",") != ".gitignore,bin/run,docs/.gitignore,src/app.go,src/extra.go,src/util/strings.go" {
		t.Fatalf("after add-paths: %v", got)
	}
	writeTestFile(t, filepath.Join(dir, "src/util/strings.go"), "package util\n\nvar edited = true\n")
	e.must("add-paths", dir, "src")
	if e.read(filepath.Join(dir, "src/util/strings.go")) != "package util\n\nvar edited = true\n" {
		t.Fatal("add-paths touched a present file with unsaved edits")
	}
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("in the way\n"), 0o644)
	if m := e.fails("exists", "add-paths", dir, "README.md"); !strings.Contains(fmt.Sprint(m["paths"]), "README.md") {
		t.Fatalf("add-paths over a local file: %v", m)
	}
	if e.read(filepath.Join(dir, "README.md")) != "in the way\n" {
		t.Fatal("add-paths overwrote a local file")
	}
}

func TestChangeCLIIgnoreRulesSecretsAndSpecialFiles(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Guards")
	dir := filepath.Join(e.scratch, "guards")
	e.must("checkout", e.repo, id, dir, "src")
	if got := dirFiles(t, dir); strings.Join(got, ",") != ".gitignore,src/app.go,src/util/strings.go" {
		t.Fatalf("the root ignore file comes with any path: %v", got)
	}
	writeTestFile(t, filepath.Join(dir, "src/debug.log"), "noise\n")
	writeTestFile(t, filepath.Join(dir, "build/out.o"), "obj\n")
	writeTestFile(t, filepath.Join(dir, "docs/notes.draft"), "draft\n")
	writeTestFile(t, filepath.Join(dir, ".env"), "TOKEN=x\n")
	writeTestFile(t, filepath.Join(dir, "src/server.pem"), "-----BEGIN-----\n")
	writeTestFile(t, filepath.Join(dir, "src/ok.go"), "package app\n")
	os.Symlink("app.go", filepath.Join(dir, "src/alias.go"))
	syscall.Mkfifo(filepath.Join(dir, "src/pipe"), 0o644)
	var st struct {
		Local struct {
			Added       []string `json:"added"`
			Held        []chHeld `json:"held"`
			Unsupported []chHeld `json:"unsupported"`
			Ignored     int      `json:"ignored"`
		} `json:"local"`
	}
	e.mustJSON(&st, "status", dir)
	if _, err := os.Stat(filepath.Join(dir, "docs/.gitignore")); err != nil {
		t.Fatal("a new file under docs/ must bring down docs/.gitignore, which governs it")
	}
	var held []string
	for _, h := range st.Local.Held {
		held = append(held, h.Path+":"+h.Reason)
	}
	var unsup []string
	for _, h := range st.Local.Unsupported {
		unsup = append(unsup, h.Path+":"+h.Reason)
	}
	if strings.Join(st.Local.Added, ",") != "src/ok.go" || strings.Join(held, ",") != ".env:likely_secret,src/server.pem:likely_secret" ||
		strings.Join(unsup, ",") != "src/alias.go:symlink,src/pipe:special file" || st.Local.Ignored != 3 {
		t.Fatalf("status: added %v held %v unsupported %v ignored %d", st.Local.Added, held, unsup, st.Local.Ignored)
	}
	e.must("save", dir)
	tree := e.serverTree(id, "head")
	if !strings.Contains(tree, " src/ok.go") || strings.Contains(tree, ".env") || strings.Contains(tree, ".pem") || strings.Contains(tree, ".log") || strings.Contains(tree, "alias") || strings.Contains(tree, "draft") {
		t.Fatalf("what was saved:\n%s", tree)
	}
	e.must("save", dir, "-include", ".env")
	tree = e.serverTree(id, "head")
	if !strings.Contains(tree, " .env") || strings.Contains(tree, ".pem") {
		t.Fatalf("-include .env sends only .env:\n%s", tree)
	}

	os.Remove(filepath.Join(dir, "src/ok.go"))
	os.Remove(filepath.Join(dir, "src/app.go"))
	writeTestFile(t, filepath.Join(dir, "src/app.go/main.go"), "package main\n")
	os.RemoveAll(filepath.Join(dir, "src/util"))
	writeTestFile(t, filepath.Join(dir, "src/util"), "now a file\n")
	e.must("save", dir)
	tree = e.serverTree(id, "head")
	if !strings.Contains(tree, " src/app.go/main.go") || strings.Contains(tree, " src/app.go\n") || !strings.Contains(tree, " src/util\n") && !strings.HasSuffix(tree, " src/util") || strings.Contains(tree, "src/util/") {
		t.Fatalf("file to directory and back:\n%s", tree)
	}
	if out := e.must("status", dir); !strings.Contains(out, "local: no unsaved edits") {
		t.Fatalf("after the shape changes:\n%s", out)
	}

	writeTestFile(t, filepath.Join(dir, ".env"), "TOKEN=changed\n")
	e.mustJSON(&st, "status", dir)
	if len(st.Local.Held) != 2 || st.Local.Held[0].Path != ".env" || st.Local.Held[0].Reason != "likely_secret" {
		t.Fatalf("an edit of a tracked file named like a credential: %+v", st.Local.Held)
	}
	e.must("save", dir)
	if e.must("cat", e.repo, id, ".env") != "TOKEN=x\n" {
		t.Fatal("an edit of .env was saved without -include")
	}
	e.must("save", dir, "-include", ".env")
	if e.must("cat", e.repo, id, ".env") != "TOKEN=changed\n" {
		t.Fatal("-include .env didn't send the edit")
	}

	writeTestFile(t, filepath.Join(dir, "build/keep/explicit.txt"), "named\n")
	e.must("save", dir, "-include", "build/keep/explicit.txt")
	if !strings.Contains(e.serverTree(id, "head"), " build/keep/explicit.txt") {
		t.Fatal("-include of a file in an ignored directory didn't send it")
	}

	before := e.serverTree(id, "head")
	os.Rename(filepath.Join(dir, "src/app.go"), filepath.Join(dir, "moved-aside"))
	os.Symlink("moved-aside", filepath.Join(dir, "src/app.go"))
	e.mustJSON(&st, "status", dir)
	var obstructed []string
	for _, h := range st.Local.Held {
		if h.Reason == "obstructed" {
			obstructed = append(obstructed, h.Path)
		}
	}
	if strings.Join(obstructed, ",") != "src/app.go/main.go" {
		t.Fatalf("a symlink over a tracked directory: %+v", st.Local.Held)
	}
	e.must("save", dir)
	if after := e.serverTree(id, "head"); !strings.Contains(after, " src/app.go/main.go") || after != before && !strings.Contains(after, " moved-aside/") {
		t.Fatalf("a save deleted files below a symlink:\n%s", after)
	}
}

func TestChangeCLIReplaysAJournaledSaveAfterAKill(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	upstream, _ := url.Parse(e.server)
	hold := make(chan struct{})
	committed := make(chan struct{}, 1)
	rp := newBufferedProxy(upstream)
	var holding sync.Once
	rp.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.Method == "POST" && strings.HasSuffix(resp.Request.URL.Path, "/saves") {
			first := false
			holding.Do(func() { first = true })
			if first {
				committed <- struct{}{}
				<-hold
			}
		}
		return nil
	}
	proxy := httptest.NewServer(rp)
	t.Cleanup(func() { close(hold); proxy.Close() })
	id := e.create("Crash")
	dir := filepath.Join(e.scratch, "crash")
	if out, err := e.runAt(proxy.URL, "checkout", e.repo, id, dir); err != nil {
		t.Fatalf("checkout through the proxy: %v\n%s", err, out)
	}
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 42 }\n")
	c := e.cmd(proxy.URL, "save", dir)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-committed:
	case <-time.After(30 * time.Second):
		c.Process.Kill()
		t.Fatal("the save never reached the server")
	}
	if _, err := os.Stat(filepath.Join(dir, chMetaDir, chWriteJournal)); err != nil {
		t.Fatalf("no journal while the answer is held: %v", err)
	}
	c.Process.Kill()
	c.Wait()
	if ch := e.change(id); ch.Saves != 1 {
		t.Fatalf("the server committed the save before the kill: %d saves", ch.Saves)
	}
	var out map[string]any
	e.mustJSON(&out, "save", dir)
	replayed, _ := out["replayed"].([]any)
	if len(replayed) != 1 || replayed[0].(map[string]any)["replayed"] != true || out["saved"] != false {
		t.Fatalf("the next run replays the journaled save: %v", out)
	}
	ch := e.change(id)
	if ch.Saves != 1 {
		t.Fatalf("the replay saved again: %d saves", ch.Saves)
	}
	if _, err := os.Stat(filepath.Join(dir, chMetaDir, chWriteJournal)); err == nil {
		t.Fatal("the journal is kept after its answer arrived")
	}
	var st struct {
		DirHead string `json:"dirHead"`
		Local   struct{ Dirty bool }
	}
	e.mustJSON(&st, "status", dir)
	if st.DirHead != ch.Head || st.Local.Dirty {
		t.Fatalf("after the replay the directory reflects %s (server %s), dirty %v", st.DirHead, ch.Head, st.Local.Dirty)
	}
}

type ctWatch struct {
	cmd    *exec.Cmd
	events chan map[string]any
	lines  []string
	mu     sync.Mutex
}

func (e *ctEnv) watch(dir string) *ctWatch {
	e.t.Helper()
	w := &ctWatch{events: make(chan map[string]any, 100)}
	w.cmd = e.cmd(e.server, "watch", dir, "-json", "-interval", "100ms", "-settle", "300ms", "-poll", "200ms")
	stdout, _ := w.cmd.StdoutPipe()
	var errb lcSyncBuffer
	w.cmd.Stderr = &errb
	if err := w.cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			w.mu.Lock()
			w.lines = append(w.lines, line)
			w.mu.Unlock()
			var ev map[string]any
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				ev = map[string]any{"event": "unparseable", "line": line}
			}
			w.events <- ev
		}
		close(w.events)
	}()
	e.t.Cleanup(func() {
		w.cmd.Process.Signal(os.Interrupt)
		w.cmd.Wait()
		if e.t.Failed() {
			e.t.Logf("watch %s stderr:\n%s", dir, errb.String())
		}
	})
	return w
}

func (w *ctWatch) next(t *testing.T, event string) map[string]any {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		select {
		case ev, ok := <-w.events:
			if !ok {
				t.Fatalf("watch exited before %s", event)
			}
			if ev["event"] == "unparseable" {
				t.Fatalf("watch printed a line that isn't one JSON record: %v", ev["line"])
			}
			if ev["event"] == event {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s event within 30s", event)
		}
	}
}

func TestChangeCLIWatchSavesAndReportsOverlapsAndConflicts(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	a, b := e.create("Agent A"), e.create("Agent B")
	dirA, dirB := filepath.Join(e.scratch, "a"), filepath.Join(e.scratch, "b")
	e.must("checkout", e.repo, a, dirA)
	e.must("checkout", e.repo, b, dirB, "README.md")
	w := e.watch(dirA)
	if ev := w.next(t, "watching"); ev["change"] != a {
		t.Fatalf("watching: %v", ev)
	}
	writeTestFile(t, filepath.Join(dirA, "README.md"), "# work, by A\n")
	saved := w.next(t, "saved")
	if fmt.Sprint(saved["paths"]) != "[README.md]" {
		t.Fatalf("saved: %v", saved)
	}
	if ch := e.change(a); ch.Saves != 1 || ch.Head != saved["head"] {
		t.Fatalf("server after the watch save: %+v", ch)
	}
	writeTestFile(t, filepath.Join(dirB, "README.md"), "# work, by B\n")
	e.must("save", dirB)
	ov := w.next(t, "overlap")
	if ov["with"] != b || fmt.Sprint(ov["paths"]) != "[README.md]" {
		t.Fatalf("overlap: %v", ov)
	}
	e.must("land", dirB)
	moved := w.next(t, "target_moved")
	conflict := w.next(t, "conflict")
	if fmt.Sprint(conflict["paths"]) != "[README.md]" || conflict["tip"] != moved["tip"] {
		t.Fatalf("conflict: %v after %v", conflict, moved)
	}
	w.next(t, "overlap_cleared")
	writeTestFile(t, filepath.Join(dirA, ".env"), "SECRET=1\n")
	if h := w.next(t, "held"); h["path"] != ".env" || h["reason"] != "likely_secret" {
		t.Fatalf("held: %v", h)
	}
	w.cmd.Process.Signal(os.Interrupt)
	w.next(t, "stopped")
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, line := range w.lines {
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil || ev["event"] == nil || ev["time"] == nil || ev["change"] != a {
			t.Fatalf("not one record per event: %q", line)
		}
	}
}

func TestChangeCLISync(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Sync")
	dir := filepath.Join(e.scratch, "sync")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 7 }\n")
	e.must("save", dir)

	e.landViaREST("Unrelated", restPut("docs/other.md", "other\n"))
	var clean map[string]any
	e.mustJSON(&clean, "sync", dir)
	if clean["synced"] != true || clean["saved"] != false || e.read(filepath.Join(dir, "docs/other.md")) != "other\n" {
		t.Fatalf("clean sync: %v", clean)
	}
	if e.change(id).Base != e.git(e.clone, "ls-remote", e.gitURL, "refs/heads/main")[:40] {
		t.Fatal("the base is not the tip after a clean sync")
	}

	writeTestFile(t, filepath.Join(dir, "docs/guide.md"), "guide, edited here and not saved\n")
	e.landViaREST("Touches the readme", restPut("README.md", "# readme, landed\n"))
	var first map[string]any
	e.mustJSON(&first, "sync", dir)
	if first["saved"] != true || first["synced"] != true || e.must("cat", e.repo, id, "docs/guide.md") != "guide, edited here and not saved\n" ||
		e.read(filepath.Join(dir, "README.md")) != "# readme, landed\n" {
		t.Fatalf("sync with unsaved edits saves them first: %v", first)
	}

	e.landViaREST("Also edits the app", restPut("src/app.go", "package app\n\nfunc App() int { return 9 }\n"),
		map[string]any{"op": "put", "path": "assets/logo.bin", "contentBase64": "AAH/dGFyZ2V0"})
	writeTestFile(t, filepath.Join(dir, "assets/logo.bin"), "\x00\x01change logo")
	var conflict map[string]any
	e.mustJSON(&conflict, "sync", dir)
	if conflict["synced"] != false || conflict["saved"] != nil && conflict["saved"] != true {
		t.Fatalf("conflicting sync: %v", conflict)
	}
	app := e.read(filepath.Join(dir, "src/app.go"))
	if !strings.Contains(app, "<<<<<<< target main at ") || !strings.Contains(app, "return 9") || !strings.Contains(app, ">>>>>>> change "+id) || !strings.Contains(app, "return 7") {
		t.Fatalf("conflict markers:\n%s", app)
	}
	if e.read(filepath.Join(dir, "assets/logo.bin")) != "\x00\x01change logo" {
		t.Fatal("a conflict without a text merge keeps the change's version in the directory")
	}
	if got := dirFiles(t, dir); strings.Contains(strings.Join(got, ","), "~") {
		t.Fatalf("conflict versions must stay out of the working tree: %v", got)
	}
	out := e.must("status", dir)
	if !strings.Contains(out, "sync waiting for resolution") || !strings.Contains(out, ".unbottle-change/conflict/") || strings.Contains(out, "M src/app.go") {
		t.Fatalf("status during the resolution:\n%s", out)
	}
	e.fails("unresolved", "sync", dir)
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 7 + 9 }\n")
	var resolved map[string]any
	e.mustJSON(&resolved, "sync", dir, "-take", "assets/logo.bin=target")
	if resolved["synced"] != true {
		t.Fatalf("resolved sync: %v", resolved)
	}
	if des, _ := os.ReadDir(filepath.Join(dir, chMetaDir, chConflictDir)); len(des) != 0 {
		t.Fatal("the conflict versions stay after the resolution")
	}
	ch := e.change(id)
	if !ch.Status.Mergeable || !ch.Status.UpToDate || e.read(filepath.Join(dir, "assets/logo.bin")) != "\x00\x01\xfftarget" {
		t.Fatalf("after resolving: %+v", ch.Status)
	}
	if out := e.must("status", dir); !strings.Contains(out, "local: no unsaved edits") || strings.Contains(out, "kept:") {
		t.Fatalf("status after the resolution:\n%s", out)
	}
	e.must("land", dir)
	e.git(e.clone, "fetch", "-q", "origin", "main")
	if e.git(e.clone, "show", "FETCH_HEAD:src/app.go") != "package app\n\nfunc App() int { return 7 + 9 }" {
		t.Fatal("main doesn't hold the resolution")
	}
}

func TestChangeCLIScale(t *testing.T) {
	e := newCtEnv(t, map[string]string{"README.md": "# scale\n"})
	for i := 0; i < 5000; i++ {
		writeTestFile(t, filepath.Join(e.clone, fmt.Sprintf("pkg%02d/sub%02d/file%04d.txt", i%50, i%7, i)), fmt.Sprintf("file %d\n%s", i, strings.Repeat("x", i%300)))
	}
	e.git(e.clone, "add", "-A")
	e.git(e.clone, "commit", "-qm", "5000 files")
	e.git(e.clone, "push", "-q", "origin", "main")
	id := e.create("Scale")
	dir := filepath.Join(e.scratch, "scale")
	var co map[string]any
	start := time.Now()
	e.mustJSON(&co, "checkout", e.repo, id, dir)
	wall := time.Since(start)
	if co["files"].(float64) != 5001 || co["requests"].(float64) != 3 {
		t.Fatalf("checkout: %v", co)
	}
	t.Logf("checkout of 5001 files: %v requests, %.2fs in the command, %.2fs including process start", co["requests"], co["seconds"], wall.Seconds())
	status := func(label string) {
		start := time.Now()
		var st struct {
			Local    struct{ Dirty bool }
			Requests int
		}
		e.mustJSON(&st, "status", dir)
		if st.Local.Dirty || st.Requests != 1 {
			t.Fatalf("%s: dirty %v after %d requests", label, st.Local.Dirty, st.Requests)
		}
		t.Logf("%s: %.2fs", label, time.Since(start).Seconds())
	}
	status("status right after the checkout (every file was recorded within 2s of being written, so each is hashed)")
	old := time.Now().Add(-time.Hour)
	filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if err == nil && !de.IsDir() && !strings.Contains(p, chMetaDir) {
			os.Chtimes(p, old, old)
		}
		return nil
	})
	status("status after every modification time moved (each file is hashed again and its record refreshed)")
	status("status after that (size and modification time only, no hashing)")
	writeTestFile(t, filepath.Join(dir, "pkg01/sub01/file0001.txt"), "edited\n")
	start = time.Now()
	var saved map[string]any
	e.mustJSON(&saved, "save", dir)
	t.Logf("save of one edit in 5001 files: %.2fs", time.Since(start).Seconds())
	if saved["saved"] != true {
		t.Fatalf("save: %v", saved)
	}
}
