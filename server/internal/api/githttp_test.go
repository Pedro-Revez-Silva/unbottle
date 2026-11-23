package api

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitAuth runs a real git client in dir, authenticating to Unbottle with token through a
// runtime-only header (as `unbottle repo clone`'s credential helper would): never in the
// URL or a config file. An empty token sends no credentials.
func gitAuth(t *testing.T, dir, token string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false")
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("unbottle:" + token))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic)
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustGit(t *testing.T, dir, token string, args ...string) string {
	t.Helper()
	out, err := gitAuth(t, dir, token, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

// nativeRepo creates a native repository as c and returns it with its clone URL.
func (e *wenv) nativeRepo(c client, name string) (repoDetail, string) {
	e.t.Helper()
	var repo Repo
	if code := c.do("POST", "/api/repos/native", map[string]string{"name": name}, &repo); code != 201 {
		e.t.Fatalf("create %s: %d", name, code)
	}
	var d repoDetail
	if code := c.do("GET", "/api/repos/"+name, nil, &d); code != 200 {
		e.t.Fatalf("detail %s: %d", name, code)
	}
	if d.Clone.HTTP == nil || !d.Clone.Enabled {
		e.t.Fatalf("no clone URL for a native repository: %+v", d.Clone)
	}
	return d, *d.Clone.HTTP
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGitHTTPCloneFetchPushAndAccess(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	_, outsider := e.person("user_out", orgBeta, "")
	d, url := e.nativeRepo(carol, "notes")
	if !d.Empty || d.Head != nil || d.DefaultBranch != "main" || d.ReadOnly || !d.CanAdmin {
		t.Fatalf("new repository detail: %+v", d)
	}
	if !strings.HasSuffix(url, fmt.Sprintf("/git/%d.git", d.ID)) {
		t.Fatalf("clone URL %q", url)
	}

	work := t.TempDir()
	mustGit(t, work, carol.token, "clone", "-q", url, "c1")
	c1 := filepath.Join(work, "c1")
	writeFile(t, c1, "README.md", "# Notes\n")
	writeFile(t, c1, "src/main.go", "package main\n")
	mustGit(t, c1, "", "add", "-A")
	mustGit(t, c1, "", "commit", "-qm", "first")
	mustGit(t, c1, carol.token, "push", "-q", "origin", "HEAD:refs/heads/main")
	head := mustGit(t, c1, "", "rev-parse", "HEAD")

	carol.do("GET", "/api/repos/notes", nil, &d)
	if d.Empty || d.Head == nil || d.Head.ID != head || d.Head.Backend != "git" {
		t.Fatalf("detail after push: %+v", d)
	}

	// Nobody else sees it, through Git either.
	if out, err := gitAuth(t, work, dan.token, "clone", "-q", url, "dan"); err == nil {
		t.Fatalf("member without a grant cloned: %s", out)
	}
	if out, err := gitAuth(t, work, outsider.token, "clone", "-q", url, "out"); err == nil {
		t.Fatalf("other workspace cloned: %s", out)
	}
	if out, err := gitAuth(t, work, "", "clone", "-q", url, "anon"); err == nil || !strings.Contains(out, "Authentication failed") && !strings.Contains(out, "could not read Username") {
		t.Fatalf("anonymous clone: %v %s", err, out)
	}
	if out, err := gitAuth(t, work, "unbottle_notatoken", "clone", "-q", url, "bad"); err == nil {
		t.Fatalf("bogus token cloned: %s", out)
	}

	// A reader clones and fetches but can't push.
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "read"}, nil)
	mustGit(t, work, dan.token, "clone", "-q", url, "dan")
	dd := filepath.Join(work, "dan")
	if got := mustGit(t, dd, "", "rev-parse", "HEAD"); got != head {
		t.Fatalf("reader clone at %s, want %s", got, head)
	}
	writeFile(t, dd, "x.txt", "x\n")
	mustGit(t, dd, "", "add", "-A")
	mustGit(t, dd, "", "commit", "-qm", "reader")
	if out, err := gitAuth(t, dd, dan.token, "push", "-q", "origin", "HEAD:refs/heads/main"); err == nil {
		t.Fatalf("reader pushed: %s", out)
	}

	// Carol pushes more; the reader fetches it.
	writeFile(t, c1, "README.md", "# Notes\n\nmore\n")
	mustGit(t, c1, "", "commit", "-qam", "second")
	mustGit(t, c1, carol.token, "push", "-q", "origin", "HEAD:main")
	head2 := mustGit(t, c1, "", "rev-parse", "HEAD")
	mustGit(t, dd, dan.token, "fetch", "-q", "origin")
	if got := mustGit(t, dd, "", "rev-parse", "origin/main"); got != head2 {
		t.Fatalf("fetch saw %s, want %s", got, head2)
	}

	// Revoking the reader's grant stops Git access at once.
	carol.do("DELETE", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), nil, nil)
	if out, err := gitAuth(t, dd, dan.token, "fetch", "-q", "origin"); err == nil {
		t.Fatalf("fetch after revocation: %s", out)
	}
}
