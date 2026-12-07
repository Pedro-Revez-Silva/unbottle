package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The credential helper answers only for the configured server, with the token as the
// password, and stores nothing.
func TestGitCredentialHelper(t *testing.T) {
	answer := func(op, input string) string {
		t.Helper()
		in, _ := os.CreateTemp(t.TempDir(), "in")
		in.WriteString(input)
		in.Seek(0, 0)
		out, _ := os.CreateTemp(t.TempDir(), "out")
		oldIn, oldOut := os.Stdin, os.Stdout
		os.Stdin, os.Stdout = in, out
		err := gitCredential([]string{op})
		os.Stdin, os.Stdout = oldIn, oldOut
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(out.Name())
		return string(b)
	}
	oldBase := base
	defer func() { base = oldBase }()
	base = "https://unbottle.example"
	t.Setenv("UNBOTTLE_TOKEN", "unbottle_secret")
	if got := answer("get", "protocol=https\nhost=unbottle.example\npath=git/7.git\n\n"); got != "username=unbottle\npassword=unbottle_secret\n" {
		t.Fatalf("matching host: %q", got)
	}
	for _, in := range []string{"protocol=https\nhost=evil.example\n\n", "protocol=http\nhost=unbottle.example\n\n", "protocol=https\nhost=unbottle.example.evil\n\n"} {
		if got := answer("get", in); got != "" {
			t.Fatalf("answered %q for %q", got, in)
		}
	}
	if got := answer("store", "protocol=https\nhost=unbottle.example\nusername=u\npassword=p\n\n"); got != "" {
		t.Fatalf("store wrote %q", got)
	}
}

func TestSplitFlags(t *testing.T) {
	f, pos, err := splitFlags([]string{"notes", "-rev", "main", "src", "-n=5"}, "rev", "n")
	if err != nil || f["rev"] != "main" || f["n"] != "5" || strings.Join(pos, ",") != "notes,src" {
		t.Fatalf("%v %v %v", f, pos, err)
	}
	if _, _, err := splitFlags([]string{"notes", "-unknown"}, "rev"); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if _, _, err := splitFlags([]string{"notes", "-rev"}, "rev"); err == nil {
		t.Fatal("expected error for missing flag value")
	}
}

func TestParseRemoteHTTPSCredentialsAndSlashes(t *testing.T) {
	for _, u := range []string{
		"https://github.com/acme/unbottle.git",
		"https://user:tok@github.com/acme/unbottle.git/",
		"https://github.com/acme/unbottle/",
		"git@github.com:acme/unbottle.git",
	} {
		o, r := parseRemote(u)
		if o != "acme" || r != "unbottle" {
			t.Fatalf("parseRemote(%q) = %q, %q", u, o, r)
		}
	}
}

// Only this server's own hosted-repository URL is recognised, strictly.
func TestNativeRemoteID(t *testing.T) {
	for _, c := range []struct {
		remote, server string
		id             int64
	}{
		{"https://unbottle.example/git/7.git", "https://unbottle.example", 7},
		{"https://unbottle.example/git/7", "https://unbottle.example", 7},
		{"https://UNBOTTLE.example/git/42.git/", "https://unbottle.example/", 42},
		{"http://127.0.0.1:7420/git/3.git", "http://127.0.0.1:7420", 3},
		{"https://x.example/ub/git/5.git", "https://x.example/ub", 5},
		{"https://user@unbottle.example/git/7.git", "https://unbottle.example", 7},
	} {
		if id, ok := nativeRemoteID(c.remote, c.server); !ok || id != c.id {
			t.Fatalf("%s on %s: %d %v", c.remote, c.server, id, ok)
		}
	}
	for _, c := range [][2]string{
		{"https://evil.example/git/7.git", "https://unbottle.example"},
		{"https://unbottle.example.evil/git/7.git", "https://unbottle.example"},
		{"http://unbottle.example/git/7.git", "https://unbottle.example"},
		{"https://unbottle.example:8443/git/7.git", "https://unbottle.example"},
		{"https://unbottle.example/git/07.git", "https://unbottle.example"},
		{"https://unbottle.example/git/0.git", "https://unbottle.example"},
		{"https://unbottle.example/git/7a.git", "https://unbottle.example"},
		{"https://unbottle.example/git/7.git/info/refs", "https://unbottle.example"},
		{"https://unbottle.example/other/git/7.git", "https://unbottle.example"},
		{"https://unbottle.example/git/7.git?x=1", "https://unbottle.example"},
		{"https://unbottle.example/git/-7.git", "https://unbottle.example"},
		{"git@unbottle.example:git/7.git", "https://unbottle.example"},
		{"https://github.com/o/r.git", "https://unbottle.example"},
		{"", "https://unbottle.example"},
	} {
		if id, ok := nativeRemoteID(c[0], c[1]); ok {
			t.Fatalf("matched %s on %s as %d", c[0], c[1], id)
		}
	}
}

// pr create in a clone made by `unbottle repo clone` finds the hosted repository by the
// stable ID in its origin URL (it has no GitHub remote and no registered local path),
// requires the branch to be pushed there, and refuses a hosted repository it can't see.
func TestPRCreateInNativeClone(t *testing.T) {
	var created map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer unbottle_tok" {
			w.WriteHeader(401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/repos":
			json.NewEncoder(w).Encode([]map[string]any{
				{"id": 3, "name": "decoy", "native": true, "source": ""},
				{"id": 7, "name": "smoke", "native": true, "source": ""},
			})
		case "POST /api/prs":
			json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"id": 11, "title": created["title"], "repo": created["repo"]})
		default:
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()
	oldBase := base
	defer func() { base = oldBase }()
	base = ts.URL
	t.Setenv("UNBOTTLE_TOKEN", "unbottle_tok")
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1", "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"} {
		t.Setenv(k, v)
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("commit", "-q", "--allow-empty", "-m", "base")
	run("checkout", "-q", "-b", "feature")
	run("commit", "-q", "--allow-empty", "-m", "Native image smoke")
	run("remote", "add", "origin", ts.URL+"/git/7.git")
	t.Chdir(dir)

	if err := prCreate([]string{"-base", "main", "-no-github"}); err == nil || !strings.Contains(err.Error(), "isn't pushed") {
		t.Fatalf("unpushed branch: %v", err)
	}
	run("update-ref", "refs/remotes/origin/feature", "HEAD")
	if err := prCreate([]string{"-title", "Native image smoke", "-base", "main", "-no-github"}); err != nil {
		t.Fatalf("pr create in a native clone: %v", err)
	}
	if created["repo"] != "smoke" || created["headRef"] != "feature" || created["baseRef"] != "main" || created["publish"] != false {
		t.Fatalf("created %v", created)
	}
	run("remote", "set-url", "origin", ts.URL+"/git/9.git")
	if err := prCreate([]string{"-base", "main"}); err == nil || strings.Contains(err.Error(), "repo add") {
		t.Fatalf("unknown hosted repository: %v", err)
	}
	run("remote", "set-url", "origin", "https://evil.example/git/7.git")
	if err := prCreate([]string{"-base", "main"}); err == nil || !strings.Contains(err.Error(), "isn't registered") {
		t.Fatalf("look-alike host: %v", err)
	}
}
