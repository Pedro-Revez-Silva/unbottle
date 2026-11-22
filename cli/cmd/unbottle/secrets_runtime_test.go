package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

var srBuild struct {
	once sync.Once
	fake string
	err  error
}

type srEnv struct {
	t       *testing.T
	scratch string
	server  string
	fake    string
	cli     string
	home    string
	tokens  map[string]string
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func srStart(t *testing.T, bin string, env []string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	var logs lcSyncBuffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		cmd.Wait()
		if t.Failed() {
			t.Logf("%s log:\n%s", filepath.Base(bin), logs.String())
		}
	})
}

func newSecretsEnv(t *testing.T) *srEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the server")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	srvBin, cliBin := ctBinaries(t)
	srBuild.once.Do(func() {
		_, self, _, _ := runtime.Caller(0)
		root := filepath.Join(filepath.Dir(self), "..", "..", "..")
		srBuild.fake = filepath.Join(filepath.Dir(srvBin), "unbottle-fakeworkos")
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", srBuild.fake, "./server/cmd/unbottle-fakeworkos")
		cmd.Dir = root
		if b, err := cmd.CombinedOutput(); err != nil {
			srBuild.err = fmt.Errorf("building the fake WorkOS: %v\n%s", err, b)
		}
	})
	if srBuild.err != nil {
		t.Fatal(srBuild.err)
	}
	e := &srEnv{t: t, scratch: t.TempDir(), cli: cliBin, tokens: map[string]string{}}
	e.home = filepath.Join(e.scratch, "home")
	for _, d := range []string{"data", "home", "web"} {
		os.MkdirAll(filepath.Join(e.scratch, d), 0o700)
	}
	os.WriteFile(filepath.Join(e.scratch, "web", "index.html"), []byte("<!doctype html>"), 0o600)
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	t.Cleanup(github.Close)
	client := fmt.Sprintf("client_secrets%d", os.Getpid())
	fakeAddr, addr := freeAddr(t), freeAddr(t)
	srStart(t, srBuild.fake, []string{"PATH=" + os.Getenv("PATH")}, "-addr", fakeAddr, "-client", client,
		"-member", "user_carol=carol@example.test:org_acme01:member:Carol Writer",
		"-member", "user_rita=rita@example.test:org_acme01:member:Rita Reader")
	e.fake = "http://" + fakeAddr
	lcWaitHealthy(t, e.fake+"/user_management/authorize")
	secret := make([]byte, 32)
	rand.Read(secret)
	srStart(t, srvBin, []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + e.home, "TMPDIR=" + e.scratch,
		"UNBOTTLE_AUTH_MODE=workos", "UNBOTTLE_ADDR=" + addr, "UNBOTTLE_PUBLIC_URL=http://" + addr,
		"UNBOTTLE_DATA_DIR=" + filepath.Join(e.scratch, "data"), "UNBOTTLE_WEB_DIR=" + filepath.Join(e.scratch, "web"),
		"UNBOTTLE_WORKOS_API_KEY=sk_test_synthetic", "UNBOTTLE_WORKOS_CLIENT_ID=" + client, "UNBOTTLE_WORKOS_BASE_URL=" + e.fake,
		"UNBOTTLE_WORKOS_TENANTS=acme=org_acme01", "UNBOTTLE_WORKOS_WEBHOOK_SECRET=whsec_test_secret", "UNBOTTLE_SECRET=" + hex.EncodeToString(secret),
		"UNBOTTLE_CHANGES=on", "UNBOTTLE_SECRET_FILES=on", "UNBOTTLE_GITHUB_API_URL=" + github.URL + "/", "UNBOTTLE_LOG_LEVEL=warn",
	})
	e.server = "http://" + addr
	lcWaitHealthy(t, e.server+"/healthz")
	for _, u := range []string{"user_carol", "user_rita"} {
		e.tokens[u] = e.signIn(u)
	}
	return e
}

func (e *srEnv) signIn(user string) string {
	e.t.Helper()
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Get(e.server + "/auth/login?tenant=acme")
	if err != nil || resp.StatusCode != 302 {
		e.t.Fatalf("login: %v %v", resp, err)
	}
	resp.Body.Close()
	authorize, _ := url.Parse(resp.Header.Get("Location"))
	resp, err = hc.PostForm(e.fake+"/_fake/authorize", url.Values{"url": {authorize.RequestURI()}, "user": {user}})
	if err != nil || resp.StatusCode != 302 {
		e.t.Fatalf("authorize: %v %v", resp, err)
	}
	resp.Body.Close()
	resp, err = hc.Get(resp.Header.Get("Location"))
	if err != nil || resp.StatusCode != 302 {
		e.t.Fatalf("callback: %v %v", resp, err)
	}
	resp.Body.Close()
	var me struct {
		CSRF string `json:"csrf"`
	}
	resp, err = hc.Get(e.server + "/api/me")
	if err != nil {
		e.t.Fatal(err)
	}
	json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	req, _ := http.NewRequest("POST", e.server+"/api/tokens", strings.NewReader(`{"name":"cli"}`))
	req.Header.Set("X-CSRF-Token", me.CSRF)
	req.Header.Set("Content-Type", "application/json")
	resp, err = hc.Do(req)
	if err != nil || resp.StatusCode != 201 {
		e.t.Fatalf("token: %v %v", resp, err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	json.NewDecoder(resp.Body).Decode(&tok)
	resp.Body.Close()
	return tok.Token
}

func (e *srEnv) api(user, method, p string, in any, want int, out any) {
	e.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.server+p, body)
	req.Header.Set("Authorization", "Bearer "+e.tokens[user])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		e.t.Fatalf("%s %s: %d %s", method, p, resp.StatusCode, raw)
	}
	if out != nil {
		json.Unmarshal(raw, out)
	}
}

func (e *srEnv) run(user string, args ...string) (string, error) {
	e.t.Helper()
	c := exec.Command(e.cli, args...)
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.home, "TMPDIR=" + e.scratch, "UNBOTTLE_URL=" + e.server, "UNBOTTLE_TOKEN=" + e.tokens[user]}
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.Run()
	return out.String(), err
}

func (e *srEnv) must(user string, args ...string) string {
	e.t.Helper()
	out, err := e.run(user, args...)
	if err != nil {
		e.t.Fatalf("unbottle %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (e *srEnv) git(dir, token string, args ...string) {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.home, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("unbottle:"+token))}
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (e *srEnv) hostedRepo(name string) {
	e.t.Helper()
	e.api("user_carol", "POST", "/api/repos/native", map[string]string{"name": name}, 201, nil)
	var detail struct {
		Clone struct {
			HTTP *string `json:"http"`
		} `json:"clone"`
	}
	e.api("user_carol", "GET", "/api/repos/"+name, nil, 200, &detail)
	seed := filepath.Join(e.scratch, "seed-"+name)
	e.git(e.scratch, e.tokens["user_carol"], "clone", "-q", *detail.Clone.HTTP, seed)
	e.git(seed, "", "checkout", "-q", "-b", "main")
	writeTestFile(e.t, filepath.Join(seed, "README.md"), "# "+name+"\n")
	writeTestFile(e.t, filepath.Join(seed, ".gitignore"), "*.log\n")
	e.git(seed, "", "add", "-A")
	e.git(seed, "", "commit", "-qm", "seed")
	e.git(seed, e.tokens["user_carol"], "push", "-q", "origin", "main")
	var rita struct {
		ID int64 `json:"userId"`
	}
	e.api("user_rita", "GET", "/api/me", nil, 200, &rita)
	e.api("user_carol", "PUT", fmt.Sprintf("/api/repos/%s/access/grants/%d", name, rita.ID), map[string]string{"permission": "read"}, 204, nil)
}

const (
	srEnvValue = "SYNTHETIC_DATABASE_URL=postgres://synthetic:sv-41c9-not-real@db.invalid/app\n"
	srKeyValue = "-----SYNTHETIC PRIVATE KEY sk-77ad-not-real-----\n"
)

func assertNoValues(t *testing.T, label, out string) {
	t.Helper()
	for _, v := range []string{"sv-41c9", "sk-77ad", "sv-second"} {
		if strings.Contains(out, v) {
			t.Fatalf("%s printed a value:\n%s", label, out)
		}
	}
}

func readPrivate(t *testing.T, p string) string {
	t.Helper()
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v %v", p, info, err)
	}
	b, _ := os.ReadFile(p)
	return string(b)
}

func TestSecretsCLIRoundTrip(t *testing.T) {
	e := newSecretsEnv(t)
	e.hostedRepo("work")
	src := filepath.Join(e.scratch, "src")
	writeTestFile(t, filepath.Join(src, "config/.env"), srEnvValue)
	writeTestFile(t, filepath.Join(src, "deploy/app.key"), srKeyValue)
	out := e.must("user_carol", "secrets", "push", "work", "-dir", src, "config/.env", "deploy/app.key")
	assertNoValues(t, "push", out)
	if !strings.Contains(out, "pushed config/.env: version 1") || !strings.Contains(out, "pushed deploy/app.key: version 1") {
		t.Fatalf("push:\n%s", out)
	}
	out = e.must("user_carol", "secrets", "list", "work")
	assertNoValues(t, "list", out)
	if !strings.Contains(out, "config/.env") || !strings.Contains(out, "deploy/app.key") || !strings.Contains(out, "Carol Writer") {
		t.Fatalf("list:\n%s", out)
	}
	dst := filepath.Join(e.scratch, "pulled")
	out = e.must("user_carol", "secrets", "pull", "work", dst)
	assertNoValues(t, "pull", out)
	if readPrivate(t, filepath.Join(dst, "config/.env")) != srEnvValue || readPrivate(t, filepath.Join(dst, "deploy/app.key")) != srKeyValue {
		t.Fatal("the pulled files differ from what was pushed")
	}
	second := srEnvValue + "SYNTHETIC_FLAG=sv-second\n"
	writeTestFile(t, filepath.Join(src, "config/.env"), second)
	if out := e.must("user_carol", "secrets", "push", "work", "-dir", src, "config/.env"); !strings.Contains(out, "version 2") {
		t.Fatalf("second push:\n%s", out)
	}
	if out, err := e.run("user_carol", "secrets", "pull", "work", dst); err == nil || !strings.Contains(out, "pass -force") {
		t.Fatalf("a pull over a different file:\n%s", out)
	}
	if readPrivate(t, filepath.Join(dst, "config/.env")) != srEnvValue {
		t.Fatal("a refused pull changed the file")
	}
	e.must("user_carol", "secrets", "pull", "work", dst, "-force")
	if readPrivate(t, filepath.Join(dst, "config/.env")) != second {
		t.Fatal("a forced pull didn't bring version 2")
	}
	if out := e.must("user_carol", "secrets", "remove", "work", "deploy/app.key"); !strings.Contains(out, "removed deploy/app.key: version 2") {
		t.Fatalf("remove:\n%s", out)
	}
	if out := e.must("user_carol", "secrets", "list", "work"); strings.Contains(out, "deploy/app.key") || !strings.Contains(out, "config/.env") {
		t.Fatalf("list after remove:\n%s", out)
	}
	out = e.must("user_carol", "secrets", "history", "work", "config/.env")
	if strings.Count(out, "written") != 2 || !strings.Contains(out, "Carol Writer") {
		t.Fatalf("history:\n%s", out)
	}
	if out := e.must("user_carol", "secrets", "history", "work", "deploy/app.key"); !strings.Contains(out, "removed") {
		t.Fatalf("history of a removed file:\n%s", out)
	}
	var ch chChange
	if err := json.Unmarshal([]byte(e.must("user_carol", "change", "create", "work", "-title", "work", "-json")), &ch); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(e.scratch, "checkout")
	e.must("user_carol", "change", "checkout", "work", ch.ID, checkout)
	for _, dest := range []string{checkout, filepath.Join(checkout, "config")} {
		out, err := e.run("user_carol", "secrets", "pull", "work", dest)
		if err == nil || !strings.Contains(out, "change directory") {
			t.Fatalf("a pull into %s: %v\n%s", dest, err, out)
		}
	}
	if _, err := os.Lstat(filepath.Join(checkout, "config", ".env")); err == nil {
		t.Fatal("a pull wrote into a change directory")
	}
	for _, args := range [][]string{{"list", "work"}, {"pull", "work", filepath.Join(e.scratch, "rita")}, {"history", "work", "config/.env"}} {
		out, err := e.run("user_rita", append([]string{"secrets"}, args...)...)
		if err == nil || !strings.Contains(out, "repo not found") {
			t.Fatalf("a reader's secrets %v: %v\n%s", args, err, out)
		}
		assertNoValues(t, "a reader", out)
	}
}
