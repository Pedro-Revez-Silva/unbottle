package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=gc.auto", "GIT_CONFIG_VALUE_0=0", "GIT_CONFIG_KEY_1=maintenance.auto", "GIT_CONFIG_VALUE_1=false")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type client struct {
	t     *testing.T
	base  string
	token string // Unbottle API token
}

func (c client) do(method, path string, in any, out any) int {
	c.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			c.t.Fatalf("%s %s: decode %q: %v", method, path, b, err)
		}
	}
	if resp.StatusCode >= 300 && out != nil {
		c.t.Logf("%s %s -> %d %s", method, path, resp.StatusCode, b)
	}
	return resp.StatusCode
}

func TestGitHubReviewFlow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\n\nfunc A() {}\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")
	head := run(t, src, "git", "rev-parse", "HEAD")

	fake := ghfake.New(head)
	ts, srv := newAuthServer(t, tmp, fake)
	database := srv.DB
	author := client{t, ts.URL, signIn(t, ts, "author")}
	rev := client{t, ts.URL, signIn(t, ts, "reviewer")}

	// A GitHub-linked repo whose mirror source is the local fixture.
	repo := Repo{Name: "r"}
	if _, err := database.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r")); err != nil {
		t.Fatal(err)
	}

	var pr PR
	if code := author.do("POST", "/api/prs", map[string]any{"repo": repo.Name, "title": "Feat", "baseRef": "main", "headRef": "feat", "publish": true}, &pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	// Saved in Unbottle at once; GitHub follows from the sync queue.
	if pr.GitHubNumber != 0 || pr.Sync == nil {
		var got PR
		author.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &got)
		if got.Sync == nil || got.Sync.Publish == nil || got.Sync.Publish.State != "queued" {
			t.Fatalf("publication should be queued: %+v", got.Sync)
		}
	}
	drainAll(t, srv)
	author.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	if pr.GitHubNumber != 1 || !strings.Contains(fake.PR(1)["body"].(string), gh.MarkerStart) {
		t.Fatalf("PR not published with managed block: %+v", pr)
	}
	if pr.Author != "author" || fake.PR(1)["user"].(map[string]any)["login"] != "author" {
		t.Fatalf("PR should be opened on GitHub as its author: %+v", fake.PR(1)["user"])
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)

	// Pending comments are private to their author until the review is submitted.
	var c1, c2 Comment
	rev.do("POST", base+"/comments", map[string]any{"body": "why a global?", "filePath": "a.go", "line": 3, "side": "RIGHT", "pending": true}, &c1)
	rev.do("POST", base+"/comments", map[string]any{"body": "line outside GitHub's diff", "filePath": "a.go", "line": 5000, "side": "RIGHT", "pending": true}, &c2)
	var seen []Comment
	author.do("GET", base+"/comments", nil, &seen)
	if len(seen) != 0 {
		t.Fatalf("author can see reviewer's pending comments: %+v", seen)
	}
	drainAll(t, srv)
	if fake.Called("POST /repos/o/r/pulls/1/comments") != 0 {
		t.Fatal("pending comment was posted to GitHub early")
	}
	if code := author.do("POST", base+"/reviews", map[string]any{"event": "APPROVE"}, nil); code != 400 {
		t.Fatalf("author approving own PR should fail, got %d", code)
	}

	var rv Review
	if code := rev.do("POST", base+"/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "please justify the global"}, &rv); code != 201 {
		t.Fatalf("submit review: %d", code)
	}
	if rv.Sync == nil || rv.Sync.State != "queued" || fake.Reviews() != 0 {
		t.Fatalf("review should be saved and queued for GitHub: %+v", rv)
	}
	drainAll(t, srv)
	var rvs []Review
	rev.do("GET", base+"/reviews", nil, &rvs)
	if len(rvs) != 1 || rvs[0].GitHubURL == "" || rvs[0].Sync.State != "synced" || fake.Reviews() != 1 {
		t.Fatalf("review not on GitHub: %+v", rvs)
	}
	if !contains(fake.Actors(), "POST /repos/o/r/pulls/1/reviews by reviewer") {
		t.Fatalf("review should be submitted as the reviewer: %v", fake.Actors())
	}
	if n := len(fake.ReviewComments()); n != 1 {
		t.Fatalf("expected 1 batched line comment on GitHub, got %d", n)
	}
	if ic := fake.IssueComments(); len(ic) != 1 || !strings.Contains(ic[0]["body"].(string), "line 5000") {
		t.Fatalf("unplaceable comment should fall back to a linked conversation comment: %+v", ic)
	}
	author.do("GET", base+"/comments", nil, &seen)
	if len(seen) != 2 || seen[0].Pending || seen[0].GitHubID == 0 {
		t.Fatalf("comments not published/mapped after review: %+v", seen)
	}

	// Reply in Unbottle -> threaded reply on GitHub.
	var reply Comment
	author.do("POST", base+"/comments", map[string]any{"body": "it's a constant really", "parentId": seen[0].ID}, &reply)
	drainAll(t, srv)
	if fake.Called("POST /repos/o/r/pulls/1/comments") != 1 {
		t.Fatalf("reply should use the GitHub reply endpoint")
	}
	rcs := fake.ReviewComments()
	last := rcs[len(rcs)-1]
	if fmt.Sprint(last["in_reply_to_id"]) != fmt.Sprint(seen[0].GitHubID) {
		t.Fatalf("GitHub reply not threaded: %+v", last)
	}
	if last["user"].(map[string]any)["login"] != "author" {
		t.Fatalf("reply should be posted as the author: %v", last["user"])
	}

	// Resolving in Unbottle resolves the GitHub thread, looking its ID up on demand.
	if code := author.do("PATCH", fmt.Sprintf("/api/comments/%d", reply.ID), map[string]any{"resolved": true}, nil); code != 204 {
		t.Fatalf("resolve: %d", code)
	}
	drainAll(t, srv)
	if !fake.Resolved(fmt.Sprintf("T_%d", seen[0].GitHubID)) {
		t.Fatal("thread not resolved on GitHub")
	}
	author.do("GET", base+"/comments", nil, &seen)
	for _, c := range seen {
		if c.FilePath == "a.go" && c.Line == 3 && !c.Resolved {
			t.Fatalf("thread member not resolved: %+v", c)
		}
	}

	// Status: reviewer state, checks with annotations, blockers.
	var st Status
	author.do("GET", base+"/status", nil, &st)
	if st.Changes != 1 || st.Summary.Failed != 1 || st.Summary.Passed != 1 || st.Summary.Pending != 1 {
		t.Fatalf("status wrong: %+v", st)
	}
	var ann bool
	for _, c := range st.Checks {
		ann = ann || len(c.Annotations) == 1 && c.Annotations[0].Path == "a.go"
	}
	if !ann || len(st.Blockers) == 0 || !st.CanMerge {
		t.Fatalf("annotations/blockers/canMerge wrong: %+v", st)
	}
	githubFailing := st.Summary.Failed
	if code := author.do("POST", "/api/repos/r/checks", map[string]any{"commit": head, "name": "review/agent", "status": "failed", "agent": "Opus 5.5",
		"annotations": []map[string]any{{"path": "a.go", "startLine": 3, "level": "warning", "message": "x is unused"}}}, nil); code != 201 {
		t.Fatalf("report a hosted check on a GitHub-linked repository: %d", code)
	}
	var views sync.WaitGroup
	for range 4 {
		views.Add(1)
		go func() {
			defer views.Done()
			var each Status
			author.do("GET", base+"/status", nil, &each)
		}()
	}
	views.Wait()
	author.do("GET", base+"/status", nil, &st)
	sources := map[string][]string{}
	for _, c := range st.Checks {
		sources[c.Source] = append(sources[c.Source], c.Name)
	}
	if len(sources["github"]) != 3 || len(sources["unbottle"]) != 1 || sources["unbottle"][0] != "review/agent" || len(sources) != 2 ||
		st.Summary.Failed != githubFailing+1 {
		t.Fatalf("both sources, each labelled: %v %+v", sources, st.Summary)
	}

	// Approval supersedes the earlier request for changes.
	rev.do("POST", base+"/reviews", map[string]any{"event": "APPROVE"}, &rv)
	author.do("GET", base+"/status", nil, &st)
	if st.Approvals != 1 || st.Changes != 0 {
		t.Fatalf("approval not reflected: %+v", st.Reviewers)
	}

	// Auto-merge: enabled with the reviewed head pinned, visible in status, disabled again.
	var am gh.AutoMerge
	var shown PR
	author.do("GET", base, nil, &shown)
	if code := author.do("PUT", base+"/auto-merge", map[string]any{"enabled": true, "method": "squash", "expectedHeadSha": strings.Repeat("ab", 20)}, nil); code != 409 {
		t.Fatalf("auto-merge for a head the caller didn't see: %d", code)
	}
	if code := author.do("PUT", base+"/auto-merge", map[string]any{"enabled": true, "method": "squash", "expectedHeadSha": shown.HeadSHA}, &am); code != 200 || !am.Enabled || am.Method != "SQUASH" || am.EnabledBy != "author" {
		t.Fatalf("enable auto-merge: %d %+v", code, am)
	}
	author.do("GET", base+"/status", nil, &st)
	if st.AutoMerge == nil || !st.AutoMerge.Enabled {
		t.Fatalf("auto-merge not in status: %+v", st.AutoMerge)
	}
	if code := author.do("PUT", base+"/auto-merge", map[string]any{"enabled": false}, &am); code != 200 || am.Enabled {
		t.Fatalf("disable auto-merge: %d %+v", code, am)
	}
	if code := rev.do("PUT", base+"/auto-merge", map[string]any{"enabled": true, "method": "bogus"}, nil); code != 400 {
		t.Fatalf("bad method = %d", code)
	}

	// Merge pins the reviewed head; a mismatch is refused by GitHub.
	fake.SetHead("somethingnewer")
	if code := author.do("POST", base+"/merge", map[string]any{"method": "squash"}, nil); code != 409 {
		t.Fatalf("merge of unreviewed head should be refused, got %d", code)
	}
	fake.SetHead(head)
	var merged map[string]string
	if code := author.do("POST", base+"/merge", map[string]any{"method": "squash"}, &merged); code != 200 || merged["sha"] != "mergedsha" {
		t.Fatalf("merge failed: %d %v", code, merged)
	}
	author.do("GET", base, nil, &pr)
	if pr.State != "merged" {
		t.Fatalf("state after merge = %s", pr.State)
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// drainAll runs every runnable sync job, as the background workers would, and requires the
// queue to be empty afterwards: nothing may be left waiting, blocked or failing.
func drainAll(t *testing.T, srv *Server) {
	t.Helper()
	if _, err := srv.DrainSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := srv.DB.Query(`SELECT id, kind, state, last_error FROM sync_jobs WHERE state NOT IN ('done','cancelled')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var kind, state, msg string
		rows.Scan(&id, &kind, &state, &msg)
		t.Fatalf("sync job %d (%s) is %s after draining: %s", id, kind, state, msg)
	}
}

// newAuthServer runs Unbottle with GitHub sign-in against the fake, with the fake's
// default token acting as the background bot.
func newAuthServer(t *testing.T, tmp string, fake *ghfake.Fake) (*httptest.Server, *Server) {
	t.Helper()
	ghs := httptest.NewServer(fake)
	t.Cleanup(ghs.Close)
	database, err := db.Open(filepath.Join(tmp, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	a, err := auth.New(database, strings.Repeat("s", 40))
	if err != nil {
		t.Fatal(err)
	}
	a.OAuth = &gh.OAuth{ClientID: "cid", ClientSecret: "csecret", WebURL: ghs.URL}
	a.APIURL = ghs.URL + "/api/v3"
	// As in production, a bot token doesn't need GitHub to answer at start-up.
	bot, err := gh.NewWithToken("bot-token", ghs.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{DB: database, MirrorRoot: filepath.Join(tmp, "mirrors"), Cache: diff.NewCache(1e6), Auth: a, Bot: BotFromToken(bot), Events: NewHub()}
	ts := httptest.NewServer(srv.Routes())
	t.Cleanup(ts.Close)
	srv.PublicURL = ts.URL
	a.PublicURL = ts.URL
	return ts, srv
}

// signIn runs the CLI login hand-off: /auth/login with a loopback port, GitHub's
// authorize step (simulated by calling the callback with the code GitHub would send),
// and the redirect to the CLI carrying an Unbottle API token.
func signIn(t *testing.T, ts *httptest.Server, login string) string {
	t.Helper()
	// The browser that starts sign-in carries its flow cookie back to the callback.
	jar, _ := cookiejar.New(nil)
	noFollow := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(ts.URL + "/auth/login?cli_port=45678&cli_nonce=n1")
	if err != nil {
		t.Fatal(err)
	}
	authz, _ := url.Parse(resp.Header.Get("Location"))
	state := authz.Query().Get("state")
	if authz.Path != "/login/oauth/authorize" || state == "" {
		t.Fatalf("unexpected authorize redirect %s", authz)
	}
	resp, err = noFollow.Get(ts.URL + "/auth/callback?code=code-" + login + "&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatal(err)
	}
	cb, _ := url.Parse(resp.Header.Get("Location"))
	if cb.Host != "127.0.0.1:45678" || cb.Query().Get("nonce") != "n1" || cb.Query().Get("login") != login {
		t.Fatalf("CLI hand-off redirect wrong: %s (%d)", cb, resp.StatusCode)
	}
	return cb.Query().Get("token")
}

func TestAuth(t *testing.T) {
	tmp := t.TempDir()
	fake := ghfake.New("")
	ts, srv := newAuthServer(t, tmp, fake)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Unauthenticated API access is refused, and /api/me tells the SPA where to sign in.
	resp, _ := http.Get(ts.URL + "/api/prs")
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated /api/prs = %d", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/media/1/file")
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated media = %d", resp.StatusCode)
	}

	// Browser flow: state is single-use and bound to the browser that started it, the
	// session cookie is HttpOnly, and the GitHub token is stored encrypted.
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: noFollow.CheckRedirect}
	resp, _ = browser.Get(ts.URL + "/auth/login?return_to=/prs/7")
	authz, _ := url.Parse(resp.Header.Get("Location"))
	state := authz.Query().Get("state")
	if authz.Query().Get("redirect_uri") != ts.URL+"/auth/callback" {
		t.Fatalf("redirect_uri = %s", authz.Query().Get("redirect_uri"))
	}
	// A callback carried to another browser (login CSRF) is refused and burns the state.
	resp, _ = browser.Get(ts.URL + "/auth/login?return_to=/prs/7")
	authz2, _ := url.Parse(resp.Header.Get("Location"))
	if resp, _ = noFollow.Get(ts.URL + "/auth/callback?code=code-mallory&state=" + url.QueryEscape(authz2.Query().Get("state"))); resp.StatusCode != 400 || len(resp.Cookies()) != 0 && resp.Cookies()[0].Name == "unbottle_session" {
		t.Fatalf("callback without the initiating browser's flow cookie = %d", resp.StatusCode)
	}
	resp, _ = browser.Get(ts.URL + "/auth/callback?code=code-alice&state=" + url.QueryEscape(state))
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/prs/7" {
		t.Fatalf("callback = %d -> %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "unbottle_session" {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly {
		t.Fatalf("session cookie missing or not HttpOnly: %+v", resp.Cookies())
	}
	resp, _ = browser.Get(ts.URL + "/auth/callback?code=code-alice&state=" + url.QueryEscape(state))
	if resp.StatusCode != 400 {
		t.Fatalf("reused OAuth state accepted: %d", resp.StatusCode)
	}
	var stored []byte
	srv.DB.QueryRow(`SELECT access_token FROM users WHERE login='alice'`).Scan(&stored)
	if len(stored) == 0 || bytes.Contains(stored, []byte("tok-alice")) {
		t.Fatal("GitHub token not encrypted at rest")
	}
	var sid string
	srv.DB.QueryRow(`SELECT id_hash FROM sessions`).Scan(&sid)
	if sid == cookie.Value {
		t.Fatal("session ID stored in plain text")
	}

	// Cookie requests read fine but writes need the CSRF token from /api/me.
	get := func(path string) (*http.Response, map[string]any) {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		return resp, out
	}
	resp, me := get("/api/me")
	if resp.StatusCode != 200 || me["user"] != "alice" || me["csrf"] == "" {
		t.Fatalf("/api/me = %d %v", resp.StatusCode, me)
	}
	post := func(path, csrf string) int {
		req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(`{"name":"ci"}`))
		req.AddCookie(cookie)
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/api/tokens", ""); code != 403 {
		t.Fatalf("cookie write without CSRF = %d", code)
	}
	if code := post("/api/tokens", "wrong"); code != 403 {
		t.Fatalf("cookie write with bad CSRF = %d", code)
	}
	if code := post("/api/tokens", me["csrf"].(string)); code != 201 {
		t.Fatalf("cookie write with CSRF = %d", code)
	}

	// API tokens: listed without their secret, usable as bearer, revocable.
	tok := signIn(t, ts, "bob")
	bob := client{t, ts.URL, tok}
	var meBob map[string]any
	bob.do("GET", "/api/me", nil, &meBob)
	if meBob["user"] != "bob" {
		t.Fatalf("bearer identity = %v", meBob["user"])
	}
	var toks []map[string]any
	bob.do("GET", "/api/tokens", nil, &toks)
	if len(toks) != 1 || strings.Contains(fmt.Sprint(toks), tok) {
		t.Fatalf("token list leaks secret or wrong: %v", toks)
	}
	if code := bob.do("DELETE", fmt.Sprintf("/api/tokens/%v", toks[0]["id"]), nil, nil); code != 204 {
		t.Fatalf("revoke = %d", code)
	}
	if code := bob.do("GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("revoked token still works: %d", code)
	}

	// Expiring user tokens are refreshed transparently.
	fake.SetTokenTTL(60) // inside the 2-minute refresh window
	carol := client{t, ts.URL, signIn(t, ts, "carol")}
	var meCarol map[string]any
	carol.do("GET", "/api/me", nil, &meCarol)
	// The refresh happens in the background while the current token is still valid.
	eventually(t, "the background token refresh", func() bool { return fake.Called("REFRESH refresh-carol") > 0 })
	if meCarol["user"] != "carol" || fake.Called("REFRESH refresh-carol") != 1 {
		t.Fatalf("token not refreshed: %v %v", meCarol, fake.Called("REFRESH"))
	}

	// Logout ends the browser session.
	req, _ := http.NewRequest("POST", ts.URL+"/auth/logout", nil)
	req.AddCookie(cookie)
	http.DefaultClient.Do(req)
	if resp, _ := get("/api/me"); resp.StatusCode != 401 {
		t.Fatalf("session survives logout: %d", resp.StatusCode)
	}

	// Open redirects are refused.
	for _, target := range []string{"//evil.example", "/\\evil.example", "https://evil.example/", "/\tevil"} {
		resp, _ = browser.Get(ts.URL + "/auth/login?return_to=" + url.QueryEscape(target))
		authz, _ = url.Parse(resp.Header.Get("Location"))
		resp, _ = browser.Get(ts.URL + "/auth/callback?code=code-alice&state=" + url.QueryEscape(authz.Query().Get("state")))
		if resp.Header.Get("Location") != "/" {
			t.Fatalf("open redirect for %q: %s", target, resp.Header.Get("Location"))
		}
	}
}

func TestAccessControl(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar secret = 1\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")

	fake := ghfake.New(run(t, src, "git", "rev-parse", "HEAD"))
	fake.SetPermission("o/r", "outsider", "")
	fake.SetPermission("o/r", "reader", "pull")
	ts, srv := newAuthServer(t, tmp, fake)
	owner := client{t, ts.URL, signIn(t, ts, "owner")}
	outsider := client{t, ts.URL, signIn(t, ts, "outsider")}
	reader := client{t, ts.URL, signIn(t, ts, "reader")}

	// Local paths can't be registered once sign-in is on.
	if code := owner.do("POST", "/api/repos", map[string]string{"source": src}, nil); code != 400 {
		t.Fatalf("local path accepted with sign-in: %d", code)
	}
	// Set up a GitHub-linked repo directly (the mirror source is the local fixture).
	if _, err := srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r")); err != nil {
		t.Fatal(err)
	}
	var pr PR
	if code := owner.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat"}, &pr); code != 201 {
		t.Fatalf("owner create PR: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)

	// Outsiders can't see the repo, the PR, its diff, its agent context or its media.
	var repos []Repo
	outsider.do("GET", "/api/repos", nil, &repos)
	var prs []PR
	outsider.do("GET", "/api/prs?state=all", nil, &prs)
	if len(repos) != 0 || len(prs) != 0 {
		t.Fatalf("outsider sees repos=%d prs=%d", len(repos), len(prs))
	}
	for _, path := range []string{base, base + "/diff", base + "/agent-context?format=markdown", base + "/comments", base + "/walkthrough", "/api/repos/r/branches"} {
		if code := outsider.do("GET", path, nil, nil); code != 404 {
			t.Fatalf("outsider GET %s = %d, want 404", path, code)
		}
	}
	if code := outsider.do("POST", base+"/comments", map[string]string{"body": "hi"}, nil); code != 404 {
		t.Fatalf("outsider comment = %d", code)
	}

	// Readers can read and review but not change the PR or merge.
	reader.do("GET", "/api/prs?state=all", nil, &prs)
	if len(prs) != 1 {
		t.Fatalf("reader sees %d PRs", len(prs))
	}
	if code := reader.do("GET", base+"/diff", nil, nil); code != 200 {
		t.Fatalf("reader diff = %d", code)
	}
	if code := reader.do("POST", base+"/comments", map[string]string{"body": "looks good"}, nil); code != 201 {
		t.Fatalf("reader comment = %d", code)
	}
	if code := reader.do("PATCH", base, map[string]string{"title": "hijacked"}, nil); code != 403 {
		t.Fatalf("reader edit PR = %d, want 403", code)
	}
	if code := reader.do("PUT", base+"/walkthrough", map[string]any{"sections": []any{}}, nil); code != 403 {
		t.Fatalf("reader edit walkthrough = %d, want 403", code)
	}
	if code := reader.do("POST", base+"/merge", map[string]string{"method": "squash"}, nil); code != 403 {
		t.Fatalf("reader merge = %d, want 403", code)
	}
	if code := reader.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "x", "headRef": "feat"}, nil); code != 403 {
		t.Fatalf("reader create PR = %d, want 403", code)
	}
}

func TestPRMetadata(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "branch", "release")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")

	fake := ghfake.New(run(t, src, "git", "rev-parse", "HEAD"))
	ts, srv := newAuthServer(t, tmp, fake)
	srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r"))
	author := client{t, ts.URL, signIn(t, ts, "author")}

	var pr PR
	if code := author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat", "publish": true, "draft": true,
		"reviewers": []string{"reviewer", "o/backend"}, "labels": []string{"bug"}}, &pr); code != 201 {
		t.Fatalf("create: %d", code)
	}
	if !pr.Draft || len(pr.Meta.Reviewers) != 1 || len(pr.Meta.Labels) != 1 {
		t.Fatalf("metadata should be saved in Unbottle before GitHub sync: %+v", pr.Meta)
	}
	drainAll(t, srv)
	author.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	if !pr.Draft || len(pr.Meta.Reviewers) != 1 || pr.Meta.Reviewers[0] != "reviewer" || len(pr.Meta.TeamReviewers) != 1 || len(pr.Meta.Labels) != 1 {
		t.Fatalf("initial meta not applied: draft=%v %+v", pr.Draft, pr.Meta)
	}
	base := fmt.Sprintf("/api/prs/%d/meta", pr.ID)

	var cands map[string]any
	author.do("GET", fmt.Sprintf("/api/prs/%d/candidates", pr.ID), nil, &cands)
	for _, p := range cands["people"].([]any) {
		if p.(map[string]any)["login"] == "author" {
			t.Fatal("author offered as their own reviewer")
		}
	}
	if len(cands["labels"].([]any)) != 2 {
		t.Fatalf("labels: %v", cands["labels"])
	}

	var meta gh.Meta
	f := false
	if code := author.do("PATCH", base, map[string]any{"addReviewers": []string{"carol"}, "removeReviewers": []string{"reviewer", "o/backend"},
		"addAssignees": []string{"author"}, "labels": []string{"needs-video"}, "draft": &f, "baseRef": "release"}, &meta); code != 200 {
		t.Fatalf("update meta: %d", code)
	}
	drainAll(t, srv)
	author.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	meta = pr.Meta
	if len(meta.Reviewers) != 1 || meta.Reviewers[0] != "carol" || len(meta.TeamReviewers) != 0 || meta.Assignees[0] != "author" ||
		meta.Labels[0].Name != "needs-video" || meta.Draft || meta.BaseRef != "release" {
		t.Fatalf("meta after update: %+v", meta)
	}
	author.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	if pr.BaseRef != "release" || pr.Draft {
		t.Fatalf("PR not updated locally: base=%s draft=%v", pr.BaseRef, pr.Draft)
	}
	if !contains(fake.Actors(), "POST /repos/o/r/pulls/1/requested_reviewers by author") {
		t.Fatalf("reviewers not requested as the author: %v", fake.Actors())
	}
	if code := author.do("PATCH", base, map[string]any{"addReviewers": []string{"author"}}, nil); code != 422 {
		t.Fatalf("GitHub rejection should surface as 422, got %d", code)
	}
}

func TestInbox(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	for _, b := range []string{"f1", "f2", "f3"} {
		run(t, src, "git", "checkout", "-qb", b, "main")
		os.WriteFile(filepath.Join(src, b+".go"), []byte("package a\n"), 0o644)
		run(t, src, "git", "add", "-A")
		run(t, src, "git", "commit", "-qm", b)
	}
	fake := ghfake.New(run(t, src, "git", "rev-parse", "f1"))
	ts, srv := newAuthServer(t, tmp, fake)
	srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r"))
	alice := client{t, ts.URL, signIn(t, ts, "alice")}
	bob := client{t, ts.URL, signIn(t, ts, "bob")}

	var p1, p2, p3 PR
	alice.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Alice asks Bob", "baseRef": "main", "headRef": "f1", "publish": true, "reviewers": []string{"bob"}}, &p1)
	alice.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Alice, no reviewers", "baseRef": "main", "headRef": "f2", "publish": true}, &p2)
	bob.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Bob's own", "baseRef": "main", "headRef": "f3", "publish": true}, &p3)
	drainAll(t, srv)

	var in Inbox
	bob.do("GET", "/api/inbox", nil, &in)
	if len(in.ReviewRequested) != 1 || in.ReviewRequested[0].ID != p1.ID {
		t.Fatalf("bob's review requests: %+v", in.ReviewRequested)
	}
	if len(in.Mine) != 1 || in.Mine[0].ID != p3.ID || in.Mine[0].WaitingOn != "me" {
		t.Fatalf("bob's own PRs: %+v", in.Mine)
	}

	// Bob approves; a push afterwards puts it under "updated since your review".
	bob.do("POST", fmt.Sprintf("/api/prs/%d/reviews", p1.ID), map[string]any{"event": "APPROVE"}, nil)
	srv.DB.Exec(`UPDATE prs SET meta='{}' WHERE id=?`, p1.ID) // GitHub drops the request once reviewed
	run(t, src, "git", "checkout", "-q", "f1")
	os.WriteFile(filepath.Join(src, "more.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "more")
	bob.do("POST", fmt.Sprintf("/api/prs/%d/refresh", p1.ID), nil, nil)
	bob.do("GET", "/api/inbox", nil, &in)
	if len(in.UpdatedSince) != 1 || in.UpdatedSince[0].ID != p1.ID || in.UpdatedSince[0].MyReview != "APPROVED" {
		t.Fatalf("updated since review: %+v", in.UpdatedSince)
	}

	alice.do("GET", "/api/inbox", nil, &in)
	waiting := map[int64]string{}
	for _, it := range in.Mine {
		waiting[it.ID] = it.WaitingOn
	}
	if waiting[p1.ID] != "merge" || waiting[p2.ID] != "me" {
		t.Fatalf("alice waiting-on: %v", waiting)
	}
	if len(in.Recent) != 1 || in.Recent[0].ID != p3.ID {
		t.Fatalf("alice recent: %+v", in.Recent)
	}
}

func TestCommentSyncAndSuggestions(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\nvar y = 2\nvar z = 3\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")
	run(t, src, "git", "checkout", "-q", "main") // keep feat's worktree clean so the fake can move it
	head := run(t, src, "git", "rev-parse", "feat")

	fake := ghfake.New(head)
	fake.GitDir = src
	ts, srv := newAuthServer(t, tmp, fake)
	srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r"))
	author := client{t, ts.URL, signIn(t, ts, "author")}
	rev := client{t, ts.URL, signIn(t, ts, "reviewer")}

	var pr PR
	author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat", "publish": true}, &pr)
	drainAll(t, srv)
	base := fmt.Sprintf("/api/prs/%d", pr.ID)

	// Two suggestions on different lines, plus a plain comment.
	var s1, s2, plain Comment
	rev.do("POST", base+"/comments", map[string]any{"body": "Name it better:\n```suggestion\nvar answer = 42\n```", "filePath": "a.go", "line": 3, "side": "RIGHT"}, &s1)
	rev.do("POST", base+"/comments", map[string]any{"body": "```suggestion\n```", "filePath": "a.go", "line": 5, "side": "RIGHT"}, &s2)
	rev.do("POST", base+"/comments", map[string]any{"body": "typo here"}, &plain)
	if len(s1.Suggestions) != 1 || s1.Suggestions[0].Text != "var answer = 42" || len(s2.Suggestions) != 1 || s2.Suggestions[0].Text != "" {
		t.Fatalf("suggestions not parsed: %+v %+v", s1.Suggestions, s2.Suggestions)
	}
	drainAll(t, srv)
	s1, s2, plain = commentByID(t, rev, base, s1.ID), commentByID(t, rev, base, s2.ID), commentByID(t, rev, base, plain.ID)

	// Edit in Unbottle -> GitHub; only the author may edit.
	if code := author.do("PATCH", fmt.Sprintf("/api/comments/%d", plain.ID), map[string]string{"body": "x"}, nil); code != 403 {
		t.Fatalf("non-author edit = %d", code)
	}
	if code := rev.do("PATCH", fmt.Sprintf("/api/comments/%d", plain.ID), map[string]string{"body": "typo here (fixed wording)"}, nil); code != 204 {
		t.Fatalf("edit = %d", code)
	}
	drainAll(t, srv)
	if !containsUnmarked(fake.Edits(), fmt.Sprintf("edit %d: typo here (fixed wording)", plain.GitHubID)) {
		t.Fatalf("edit not sent to GitHub: %v", fake.Edits())
	}

	// Edits and deletions made on github.com flow back on sync.
	fake.EditCommentAs(s1.GitHubID, s1.Body+"\n\n(edited on GitHub)")
	fake.DeleteCommentAs(plain.GitHubID)
	author.do("POST", base+"/sync-comments", nil, nil)
	var cs []Comment
	author.do("GET", base+"/comments", nil, &cs)
	byID := map[int64]Comment{}
	for _, c := range cs {
		byID[c.ID] = c
	}
	if !strings.Contains(byID[s1.ID].Body, "(edited on GitHub)") || byID[s1.ID].EditedAt == "" {
		t.Fatalf("GitHub edit not synced: %+v", byID[s1.ID])
	}
	if !byID[plain.ID].Deleted || byID[plain.ID].Body != "" {
		t.Fatalf("GitHub deletion not synced: %+v", byID[plain.ID])
	}

	// Apply both suggestions as one commit, as the author.
	var res map[string]string
	if code := author.do("POST", base+"/apply-suggestions", map[string]any{"items": []map[string]any{{"commentId": s1.ID, "index": 0}, {"commentId": s2.ID, "index": 0}}}, &res); code != 200 {
		t.Fatalf("apply = %d", code)
	}
	got := run(t, src, "git", "show", "feat:a.go")
	if got != "package a\n\nvar answer = 42\nvar y = 2" {
		t.Fatalf("file after applying suggestions:\n%s", got)
	}
	msg := run(t, src, "git", "log", "-1", "--format=%B", "feat")
	if !strings.Contains(msg, "Apply 2 suggestions") || !strings.Contains(msg, "Co-authored-by: reviewer") {
		t.Fatalf("commit message: %s", msg)
	}
	if run(t, src, "git", "rev-parse", "feat^") != head {
		t.Fatal("suggestion commit not parented on the reviewed head")
	}
	author.do("GET", base+"/comments", nil, &cs)
	for _, c := range cs {
		if c.ID == s1.ID && (c.AppliedSHA != res["sha"] || !c.Resolved) {
			t.Fatalf("applied suggestion not marked: %+v", c)
		}
	}
	author.do("GET", base, nil, &pr)
	if pr.HeadSHA != res["sha"] {
		t.Fatalf("PR head not refreshed after applying: %s vs %s", pr.HeadSHA, res["sha"])
	}

	// Re-applying, or applying an old-push suggestion, is refused.
	if code := author.do("POST", base+"/apply-suggestions", map[string]any{"items": []map[string]any{{"commentId": s1.ID, "index": 0}}}, nil); code != 409 {
		t.Fatalf("re-apply = %d", code)
	}

	// Deleting your own published comment leaves a tombstone and deletes it on GitHub.
	var mine Comment
	rev.do("POST", base+"/comments", map[string]any{"body": "never mind"}, &mine)
	drainAll(t, srv)
	mine = commentByID(t, rev, base, mine.ID)
	if code := author.do("DELETE", fmt.Sprintf("/api/comments/%d", mine.ID), nil, nil); code != 403 {
		t.Fatalf("non-author delete = %d", code)
	}
	if code := rev.do("DELETE", fmt.Sprintf("/api/comments/%d", mine.ID), nil, nil); code != 204 {
		t.Fatalf("delete = %d", code)
	}
	drainAll(t, srv)
	if !contains(fake.Edits(), fmt.Sprintf("delete %d", mine.GitHubID)) {
		t.Fatalf("delete not sent to GitHub: %v", fake.Edits())
	}
}

func TestParseSuggestions(t *testing.T) {
	cases := map[string][]string{
		"no blocks":                                        nil,
		"```suggestion\na\nb\n```":                         {"a\nb"},
		"x\n```suggestion\n```\ny":                         {""},
		"```suggestion\nunterminated":                      nil,
		"```go\nnot a suggestion\n```":                     nil,
		"```suggestion\none\n```\n```suggestion\ntwo\n```": {"one", "two"},
	}
	for in, want := range cases {
		got := parseSuggestions(in)
		if len(got) != len(want) {
			t.Fatalf("%q: got %d suggestions, want %d", in, len(got), len(want))
		}
		for i := range got {
			if got[i].Text != want[i] {
				t.Fatalf("%q: suggestion %d = %q, want %q", in, i, got[i].Text, want[i])
			}
		}
	}
}

func TestViewedSync(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n"), 0o644)
	os.WriteFile(filepath.Join(src, "b.go"), []byte("b\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("one\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\ntwelve\n"), 0o644) // two hunks
	os.WriteFile(filepath.Join(src, "b.go"), []byte("bee\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")
	fake := ghfake.New(run(t, src, "git", "rev-parse", "HEAD"))
	ts, srv := newAuthServer(t, tmp, fake)
	srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r"))
	alice := client{t, ts.URL, signIn(t, ts, "alice")}
	var pr PR
	alice.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat", "publish": true}, &pr)
	drainAll(t, srv)
	alice.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	var d struct {
		Files []struct {
			Path  string
			Hunks []struct{ ID string }
		}
	}
	alice.do("GET", base+"/diff", nil, &d)
	hunks := map[string][]string{}
	for _, f := range d.Files {
		for _, h := range f.Hunks {
			hunks[f.Path] = append(hunks[f.Path], h.ID)
		}
	}
	if len(hunks["a.go"]) != 2 {
		t.Fatalf("expected 2 hunks in a.go: %v", hunks)
	}
	// One of two hunks viewed: not a viewed file on GitHub yet.
	alice.do("PUT", base+"/viewed", map[string]any{"hunks": hunks["a.go"][:1], "viewed": true}, nil)
	drainAll(t, srv)
	if fake.Viewed(1, "alice", "a.go") {
		t.Fatal("file marked viewed on GitHub with a hunk left")
	}
	alice.do("PUT", base+"/viewed", map[string]any{"hunks": hunks["a.go"][1:], "viewed": true}, nil)
	drainAll(t, srv)
	if !fake.Viewed(1, "alice", "a.go") {
		t.Fatal("fully viewed file not marked viewed on GitHub")
	}
	alice.do("PUT", base+"/viewed", map[string]any{"hunks": hunks["a.go"][:1], "viewed": false}, nil)
	drainAll(t, srv)
	if fake.Viewed(1, "alice", "a.go") {
		t.Fatal("file still viewed on GitHub after unviewing a hunk")
	}
	// Viewed on github.com shows up in Unbottle.
	fake.SetViewed(1, "alice", "b.go", true)
	var wt struct{ Viewed []string }
	// The first walkthrough read starts a background pull; a later read shows its result.
	alice.do("GET", base+"/walkthrough", nil, &wt)
	eventually(t, "GitHub's viewed state in the walkthrough", func() bool {
		alice.do("GET", base+"/walkthrough", nil, &wt)
		return contains(wt.Viewed, hunks["b.go"][0])
	})
	if !contains(wt.Viewed, hunks["b.go"][0]) {
		t.Fatalf("GitHub viewed state not pulled: %v", wt.Viewed)
	}
}

func TestStack(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	commit := func(branch, from, file string) {
		run(t, src, "git", "checkout", "-q", "-B", branch, from)
		os.WriteFile(filepath.Join(src, file), []byte(file+"\n"), 0o644)
		run(t, src, "git", "add", "-A")
		run(t, src, "git", "commit", "-qm", file)
	}
	commit("s1", "main", "one.go")
	commit("s2", "s1", "two.go")
	commit("s3", "s2", "three.go")
	fake := ghfake.New("")
	ts, srv := newAuthServer(t, tmp, fake)
	srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r"))
	a := client{t, ts.URL, signIn(t, ts, "alice")}
	var p1, p2, p3 PR
	a.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "One", "baseRef": "main", "headRef": "s1"}, &p1)
	a.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Two", "baseRef": "s1", "headRef": "s2"}, &p2)
	a.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Three", "baseRef": "s2", "headRef": "s3"}, &p3)

	var st Stack
	a.do("GET", fmt.Sprintf("/api/prs/%d/stack", p2.ID), nil, &st)
	if len(st.Layers) != 3 || st.Layers[0].ID != p1.ID || st.Layers[2].ID != p3.ID || !st.Layers[1].Current || st.Trunk != "main" {
		t.Fatalf("stack: %+v", st)
	}
	for _, l := range st.Layers {
		if l.NeedsRebase {
			t.Fatalf("fresh stack flagged for rebase: %+v", l)
		}
	}
	// Each layer's diff contains only its own change.
	var d struct{ Files []struct{ Path string } }
	a.do("GET", fmt.Sprintf("/api/prs/%d/diff", p2.ID), nil, &d)
	if len(d.Files) != 1 || d.Files[0].Path != "two.go" {
		t.Fatalf("layer diff: %+v", d.Files)
	}
	// Amend the bottom layer: layers above now need a rebase.
	commit("s1", "s1", "one-more.go")
	a.do("POST", fmt.Sprintf("/api/prs/%d/refresh", p1.ID), nil, nil)
	a.do("GET", fmt.Sprintf("/api/prs/%d/stack", p3.ID), nil, &st)
	if st.Layers[0].NeedsRebase || !st.Layers[1].NeedsRebase || st.Layers[2].NeedsRebase {
		t.Fatalf("rebase flags after lower layer changed: %+v", st.Layers)
	}
	// A lone PR has no stack.
	var solo PR
	commit("solo", "main", "solo.go")
	a.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Solo", "baseRef": "main", "headRef": "solo"}, &solo)
	a.do("GET", fmt.Sprintf("/api/prs/%d/stack", solo.ID), nil, &st)
	if len(st.Layers) != 0 {
		t.Fatalf("solo PR has a stack: %+v", st)
	}
}

// containsUnmarked compares GitHub-side text without Unbottle's hidden markers.
func containsUnmarked(xs []string, want string) bool {
	for _, x := range xs {
		if _, clean := gh.SplitMarker(x); clean == want {
			return true
		}
	}
	return false
}

func commentByID(t *testing.T, c client, base string, id int64) Comment {
	t.Helper()
	var cs []Comment
	c.do("GET", base+"/comments", nil, &cs)
	for _, x := range cs {
		if x.ID == id {
			return x
		}
	}
	t.Fatalf("comment %d not listed", id)
	return Comment{}
}

// userID is the local account a GitHub login signed in as.
func userID(t *testing.T, srv *Server, login string) int64 {
	t.Helper()
	var id int64
	if err := srv.DB.QueryRow(`SELECT id FROM users WHERE login=?`, login).Scan(&id); err != nil {
		t.Fatalf("user %s: %v", login, err)
	}
	return id
}

// grantLocal gives signed-in users admin access to a local (non-GitHub) repository.
func grantLocal(t *testing.T, srv *Server, repo string, logins ...string) {
	t.Helper()
	for _, l := range logins {
		if _, err := srv.DB.Exec(`INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, verified_at)
			SELECT r.tenant_id, ?, r.id, ?, 'local', 0 FROM repos r WHERE r.name=?`, userID(t, srv, l), int(permAdmin), repo); err != nil {
			t.Fatal(err)
		}
	}
}
