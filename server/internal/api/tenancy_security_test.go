package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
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
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth/workosfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

// A WorkOS-mode server with two tenants (acme, beta), each with its own repository, a fake
// GitHub and the WorkOS protocol fixture. Every GitHub user has push access to every
// repository unless a test says otherwise, so tenant isolation can't lean on GitHub.

const (
	orgAcme = "org_acme01"
	orgBeta = "org_beta01"
	orgEvil = "org_evil01"
)

type wenv struct {
	t        *testing.T
	tmp, src string
	head     string
	gh       *ghfake.Fake
	wo       *workosfake.Fake
	ts       *httptest.Server
	srv      *Server
	mu       sync.Mutex
	offset   time.Duration
	acme     Repo
	beta     Repo
}

func (e *wenv) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Now().Add(e.offset)
}

// advance moves Unbottle's identity clock forward (WorkOS tokens keep real time).
func (e *wenv) advance(d time.Duration) {
	e.mu.Lock()
	e.offset += d
	e.mu.Unlock()
}

func newWorkOSEnv(t *testing.T) *wenv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := &wenv{t: t, tmp: t.TempDir()}
	e.src = filepath.Join(e.tmp, "src")
	os.MkdirAll(e.src, 0o755)
	run(t, e.src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(e.src, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	run(t, e.src, "git", "add", "-A")
	run(t, e.src, "git", "commit", "-qm", "init")
	run(t, e.src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(e.src, "a.go"), []byte("package a\n\nvar secret = 1\n\nfunc A() {}\n"), 0o644)
	run(t, e.src, "git", "commit", "-qam", "feat")
	e.head = run(t, e.src, "git", "rev-parse", "HEAD")

	e.gh = ghfake.New(e.head)
	ghs := httptest.NewServer(e.gh)
	t.Cleanup(ghs.Close)
	// A unique client ID per environment: the SDK caches signing keys process-wide by JWKS
	// URL, and test servers reuse ports.
	clientID := fmt.Sprintf("client_test%d", time.Now().UnixNano())
	e.wo = workosfake.New(clientID)
	wsrv := httptest.NewServer(e.wo)
	t.Cleanup(wsrv.Close)

	database, err := db.Open(filepath.Join(e.tmp, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	a, err := auth.New(database, strings.Repeat("s", 40))
	if err != nil {
		t.Fatal(err)
	}
	a.Mode = auth.ModeWorkOS
	a.OAuth = &gh.OAuth{ClientID: "cid", ClientSecret: "csecret", WebURL: ghs.URL}
	a.APIURL = ghs.URL + "/api/v3"
	if a.WorkOS, err = auth.NewWorkOS(auth.WorkOSConfig{APIKey: "sk_test_key", ClientID: clientID, BaseURL: wsrv.URL, WebhookSecret: e.wo.WebhookSecret, NoRetry: true}); err != nil {
		t.Fatal(err)
	}
	a.IdentityLease, a.IdentityRecheck = time.Hour, 5*time.Minute
	a.Now = e.clock
	if err := a.ConfigureTenants(context.Background(), []auth.TenantBinding{{Slug: "acme", OrgID: orgAcme}, {Slug: "beta", OrgID: orgBeta}}); err != nil {
		t.Fatal(err)
	}
	bot, _ := gh.NewWithToken("bot-token", ghs.URL+"/api/v3")
	e.srv = &Server{DB: database, MirrorRoot: filepath.Join(e.tmp, "mirrors"), Cache: diff.NewCache(1e6), Auth: a, Bot: BotFromToken(bot), Events: NewHub(),
		PullInterval: -1}
	e.ts = httptest.NewServer(e.srv.Routes())
	t.Cleanup(e.ts.Close)
	e.srv.PublicURL, a.PublicURL = e.ts.URL, e.ts.URL
	st, err := storage.NewDir(filepath.Join(e.tmp, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Store = st
	e.acme = e.addRepo("acme", "app", "o", "app")
	e.beta = e.addRepo("beta", "svc", "o", "svc")
	return e
}

func (e *wenv) tenant(slug string) int64 {
	var id int64
	if err := e.srv.DB.QueryRow(`SELECT id FROM tenants WHERE slug=?`, slug).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *wenv) addRepo(tenant, name, owner, ghName string) Repo {
	tid := e.tenant(tenant)
	res, err := e.srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, authority, mirror, github_repo_id) VALUES(?,?,?,?,?, 'github', ?, ?)`,
		tid, name, e.src, owner, ghName, newMirrorName(), ghfake.RepoID(owner+"/"+ghName))
	if err != nil {
		e.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	r, err := e.srv.loadRepo(context.Background(), "id=?", id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// member makes a WorkOS user an active member of org.
func (e *wenv) member(user, org, role string) {
	e.wo.AddUser(user, strings.TrimPrefix(user, "user_")+"@example.test")
	e.wo.SetMembership(user, org, "active", role)
}

type browser struct {
	e    *wenv
	c    *http.Client
	csrf string
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (e *wenv) newBrowser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{e: e, c: &http.Client{Jar: jar, CheckRedirect: noRedirect}}
}

func (b *browser) get(u string) *http.Response {
	b.e.t.Helper()
	resp, err := b.c.Get(u)
	if err != nil {
		b.e.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

// startSignIn goes to /auth/login and returns WorkOS's authorize URL.
func (b *browser) startSignIn(query string) string {
	b.e.t.Helper()
	resp := b.get(b.e.ts.URL + "/auth/login" + query)
	if resp.StatusCode != 302 {
		b.e.t.Fatalf("login: %d", resp.StatusCode)
	}
	return resp.Header.Get("Location")
}

// signIn completes AuthKit as user. It returns the callback response.
func (b *browser) signIn(user, query string) *http.Response {
	b.e.t.Helper()
	cb, err := b.e.wo.Authorize(b.startSignIn(query), user)
	if err != nil {
		b.e.t.Fatal(err)
	}
	resp := b.get(cb)
	if resp.StatusCode == 302 {
		b.refreshCSRF()
	}
	return resp
}

func (b *browser) refreshCSRF() {
	var me map[string]any
	if b.do("GET", "/api/me", nil, &me) == 200 {
		b.csrf, _ = me["csrf"].(string)
	}
}

func (b *browser) do(method, path string, in, out any) int {
	b.e.t.Helper()
	var body io.Reader
	if in != nil {
		j, _ := json.Marshal(in)
		body = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, b.e.ts.URL+path, body)
	if method != "GET" {
		req.Header.Set("X-CSRF-Token", b.csrf)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		json.Unmarshal(data, out)
	}
	return resp.StatusCode
}

// linkGitHub links GitHub account login to the browser's session; it returns the
// callback's status.
func (b *browser) linkGitHub(login string) int {
	b.e.t.Helper()
	var out struct {
		URL string `json:"url"`
	}
	if code := b.do("POST", "/api/me/github/link", map[string]string{"returnTo": "/"}, &out); code != 200 {
		return code
	}
	u, _ := url.Parse(out.URL)
	resp := b.get(b.e.ts.URL + "/auth/callback?code=code-" + login + "&state=" + url.QueryEscape(u.Query().Get("state")))
	return resp.StatusCode
}

// signInToken runs the CLI sign-in hand-off and returns the API token.
func (e *wenv) signInToken(user string) client {
	e.t.Helper()
	b := e.newBrowser()
	resp := b.signIn(user, "?cli_port=45678&cli_nonce=n1")
	cb, _ := url.Parse(resp.Header.Get("Location"))
	if cb.Host != "127.0.0.1:45678" || cb.Query().Get("token") == "" {
		e.t.Fatalf("CLI hand-off for %s: %d %s", user, resp.StatusCode, resp.Header.Get("Location"))
	}
	return client{e.t, e.ts.URL, cb.Query().Get("token")}
}

// person signs in (browser) and links GitHub; returns the browser and an API token client.
func (e *wenv) person(user, org, login string) (*browser, client) {
	e.t.Helper()
	e.member(user, org, "member")
	b := e.newBrowser()
	slug := map[string]string{orgAcme: "acme", orgBeta: "beta"}[org]
	if resp := b.signIn(user, "?tenant="+slug); resp.StatusCode != 302 {
		e.t.Fatalf("sign in %s: %d", user, resp.StatusCode)
	}
	if login != "" {
		if code := b.linkGitHub(login); code != 302 {
			e.t.Fatalf("link %s: %d", login, code)
		}
	}
	var tok struct {
		Token string `json:"token"`
	}
	if code := b.do("POST", "/api/tokens", map[string]string{"name": "test"}, &tok); code != 201 {
		e.t.Fatalf("token for %s: %d", user, code)
	}
	return b, client{e.t, e.ts.URL, tok.Token}
}

func (e *wenv) webhook(ev any, ts time.Time, secret string) int {
	e.t.Helper()
	evs, _ := json.Marshal(ev)
	var schema = e.wo.LastEvent()
	json.Unmarshal(evs, &schema)
	resp, err := http.DefaultClient.Do(e.wo.Webhook(e.ts.URL+"/webhooks/workos", schema, ts, secret))
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func uploadImage(t *testing.T, c client, prID int64, name string, content []byte, ct string) int {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(map[string][]string)
	h["Content-Disposition"] = []string{fmt.Sprintf(`form-data; name="file"; filename=%q`, name)}
	h["Content-Type"] = []string{ct}
	pw, _ := mw.CreatePart(h)
	pw.Write(content)
	mw.Close()
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/prs/%d/media", c.base, prID), &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")

// Two tenants with disjoint users and repositories: guessing another tenant's IDs reveals
// and changes nothing on any surface, even for someone with GitHub access to its repository.
func TestTenantIsolationAcrossSurfaces(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	_, bob := e.person("user_bob", orgBeta, "bob")

	var pr PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "Acme secret", "baseRef": "main", "headRef": "feat"}, &pr); code != 201 {
		t.Fatalf("acme PR: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	var cm, draft Comment
	alice.do("POST", base+"/comments", map[string]any{"body": "acme discussion"}, &cm)
	alice.do("POST", base+"/comments", map[string]any{"body": "acme draft", "filePath": "a.go", "line": 3, "pending": true}, &draft)
	if code := uploadImage(t, alice, pr.ID, "shot.png", pngBytes, "image/png"); code != 201 {
		t.Fatalf("upload: %d", code)
	}
	var mid int64
	e.srv.DB.QueryRow(`SELECT id FROM media WHERE pr_id=?`, pr.ID).Scan(&mid)
	alice.do("POST", base+"/walkthrough/proposals", map[string]any{"sections": []map[string]any{{"title": "x", "hunks": []string{}}}}, nil)
	// A held sync job (the PR isn't on GitHub) to probe the job surfaces.
	e.srv.DB.Exec(`UPDATE prs SET github_number=0 WHERE id=?`, pr.ID)
	var jid int64
	e.srv.DB.QueryRow(`SELECT id FROM sync_jobs WHERE pr_id=? ORDER BY id LIMIT 1`, pr.ID).Scan(&jid)
	if jid == 0 {
		e.srv.DB.Exec(`INSERT INTO sync_jobs(kind, pr_id, entity, actor, actor_id, tenant_id, state) VALUES('comment.create', ?, ?, 'alice', ?, ?, 'blocked')`,
			pr.ID, fmt.Sprintf("comment:%d", cm.ID), userID(t, e.srv, "alice"), e.tenant("acme"))
		e.srv.DB.QueryRow(`SELECT id FROM sync_jobs WHERE pr_id=?`, pr.ID).Scan(&jid)
	}

	// Bob has GitHub push access to o/app, but works in beta.
	reads := []string{
		base, base + "/diff", base + "/hunks", base + "/context?file=a.go", base + "/walkthrough", base + "/walkthrough/proposals",
		base + "/comments", base + "/reviews", base + "/status", base + "/sync", base + "/media", base + "/media/search?q=x",
		base + "/candidates", base + "/stack", base + "/agent-context", fmt.Sprintf("/api/media/%d/transcript", mid),
		fmt.Sprintf("/media/%d/file", mid), fmt.Sprintf("/media/%d/poster", mid), "/api/repos/app/branches",
	}
	for _, p := range reads {
		if code := bob.do("GET", p, nil, nil); code != 404 {
			t.Errorf("GET %s from another tenant = %d, want 404", p, code)
		}
	}
	writes := []struct {
		method, path string
		body         any
	}{
		{"POST", base + "/comments", map[string]any{"body": "x"}},
		{"POST", base + "/comments", map[string]any{"body": "x", "parentId": cm.ID}},
		{"PATCH", fmt.Sprintf("/api/comments/%d", cm.ID), map[string]any{"resolved": true}},
		{"PATCH", fmt.Sprintf("/api/comments/%d", draft.ID), map[string]any{"body": "x"}},
		{"DELETE", fmt.Sprintf("/api/comments/%d", cm.ID), nil},
		{"POST", base + "/reviews", map[string]any{"event": "COMMENT", "body": "x"}},
		{"PATCH", base, map[string]any{"title": "pwned"}},
		{"PATCH", base + "/meta", map[string]any{"labels": []string{"x"}}},
		{"PUT", base + "/viewed", map[string]any{"hunks": []string{"h"}, "viewed": true}},
		{"POST", base + "/reviewed", nil},
		{"POST", base + "/refresh", nil},
		{"POST", base + "/publish", nil},
		{"POST", base + "/merge", map[string]any{"method": "merge"}},
		{"POST", base + "/apply-suggestions", map[string]any{"items": []map[string]any{{"commentId": cm.ID, "index": 0}}}},
		{"PATCH", fmt.Sprintf("/api/media/%d", mid), map[string]any{"title": "x"}},
		{"DELETE", fmt.Sprintf("/api/media/%d", mid), nil},
		{"PUT", fmt.Sprintf("/api/media/%d/chapters", mid), []any{}},
		{"POST", fmt.Sprintf("/api/sync/jobs/%d/retry", jid), nil},
		{"POST", fmt.Sprintf("/api/sync/jobs/%d/discard", jid), nil},
		{"POST", "/api/repos/app/fetch", nil},
		{"POST", "/api/repos/app/import", nil},
		{"POST", "/api/prs", map[string]any{"repo": "app", "title": "x", "headRef": "feat"}},
	}
	for _, w := range writes {
		if code := bob.do(w.method, w.path, w.body, nil); code != 404 {
			t.Errorf("%s %s from another tenant = %d, want 404", w.method, w.path, code)
		}
	}
	var title string
	var resolved, deleted int
	e.srv.DB.QueryRow(`SELECT title FROM prs WHERE id=?`, pr.ID).Scan(&title)
	e.srv.DB.QueryRow(`SELECT resolved, deleted FROM comments WHERE id=?`, cm.ID).Scan(&resolved, &deleted)
	if title != "Acme secret" || resolved != 0 || deleted != 0 {
		t.Fatalf("another tenant changed data: %q %d %d", title, resolved, deleted)
	}
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM sync_jobs WHERE id=?`, jid).Scan(&state)
	if state == "cancelled" {
		t.Fatal("another tenant discarded a sync job")
	}

	// Lists show only the caller's tenant.
	var repos []Repo
	bob.do("GET", "/api/repos", nil, &repos)
	if len(repos) != 1 || repos[0].Name != "svc" {
		t.Errorf("repos listed to beta: %+v", repos)
	}
	var prs []PR
	bob.do("GET", "/api/prs?state=all", nil, &prs)
	var inbox map[string][]map[string]any
	bob.do("GET", "/api/inbox", nil, &inbox)
	b, _ := json.Marshal(inbox)
	if len(prs) != 0 || strings.Contains(string(b), "Acme secret") {
		t.Errorf("acme PRs listed to beta: %+v %s", prs, b)
	}
	// Registering acme's GitHub repository in beta is refused.
	if code := bob.do("POST", "/api/repos", map[string]any{"source": "o/app", "name": "app2"}, nil); code != 409 {
		t.Errorf("binding acme's GitHub repository to beta: %d", code)
	}
	// Local paths can't be imported in hosted mode.
	if code := alice.do("POST", "/api/repos", map[string]any{"source": e.src, "name": "local"}, nil); code != 400 {
		t.Errorf("local path import in WorkOS mode: %d", code)
	}

	// MCP: the same rules apply to agents.
	mcpCall := func(c client, tool string, args map[string]any) string {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
		req, _ := http.NewRequest("POST", e.ts.URL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return string(out)
	}
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"get_pr_context", map[string]any{"pr": pr.ID}},
		{"list_comments", map[string]any{"pr": pr.ID}},
		{"add_comment", map[string]any{"pr": pr.ID, "body": "x"}},
		{"get_sync_status", map[string]any{"pr": pr.ID}},
		{"retry_sync", map[string]any{"job": jid}},
	} {
		if out := mcpCall(bob, call.tool, call.args); !strings.Contains(out, `"isError":true`) || strings.Contains(out, "acme discussion") || strings.Contains(out, "secret") {
			t.Errorf("MCP %s across tenants: %s", call.tool, out)
		}
	}
	if out := mcpCall(bob, "list_prs", map[string]any{"state": "all"}); strings.Contains(out, "Acme secret") {
		t.Errorf("MCP list_prs leaks: %s", out)
	}
	if out := mcpCall(alice, "list_comments", map[string]any{"pr": pr.ID}); !strings.Contains(out, "acme discussion") {
		t.Errorf("MCP for the owning tenant: %s", out)
	}

	// SSE: beta's stream never hears about acme's PR or repositories.
	got := make(chan string, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.ts.URL+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+bob.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data:") {
				got <- sc.Text()
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	alice.do("POST", base+"/comments", map[string]any{"body": "another"}, nil)
	e.srv.Events.Publish(Event{Type: "repos", Tenant: e.tenant("acme")})
	e.srv.Events.Publish(Event{Type: "repos"})
	e.srv.Events.Publish(Event{Type: "pr", PR: pr.ID})
	select {
	case ev := <-got:
		t.Fatalf("beta's stream received an acme event: %s", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

// WorkOS sign-in requires an active membership of a configured organization; an AuthKit
// account alone, an unconfigured organization or a tenant role grant no repository access.
func TestWorkOSSignInRequirements(t *testing.T) {
	e := newWorkOSEnv(t)

	// No membership at all.
	e.wo.AddUser("user_nomember", "nomember@example.test")
	b := e.newBrowser()
	if resp := b.signIn("user_nomember", ""); resp.StatusCode != 403 || b.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatalf("user without membership signed in: %d", resp.StatusCode)
	}
	// Member of an organization this server doesn't serve.
	e.member("user_evil", orgEvil, "admin")
	b = e.newBrowser()
	if resp := b.signIn("user_evil", ""); resp.StatusCode != 403 {
		t.Fatalf("unconfigured organization signed in: %d", resp.StatusCode)
	}
	// An inactive membership.
	e.wo.AddUser("user_gone", "gone@example.test")
	e.wo.SetMembership("user_gone", orgAcme, "inactive", "member")
	if resp := e.newBrowser().signIn("user_gone", ""); resp.StatusCode != 403 {
		t.Fatalf("inactive member signed in: %d", resp.StatusCode)
	}

	// The callback only works in the browser that started sign-in, once.
	e.member("user_carol", orgAcme, "admin")
	b = e.newBrowser()
	cb, _ := e.wo.Authorize(b.startSignIn(""), "user_carol")
	if resp := e.newBrowser().get(cb); resp.StatusCode != 400 {
		t.Fatalf("callback in another browser: %d", resp.StatusCode)
	}
	if resp := b.get(cb); resp.StatusCode != 400 {
		t.Fatalf("state reused after a refused attempt: %d", resp.StatusCode)
	}
	// A token issued to another WorkOS application is refused.
	e.wo.TokenClientID = "client_other"
	if resp := e.newBrowser().signIn("user_carol", ""); resp.StatusCode != 403 {
		t.Fatalf("token for another application accepted: %d", resp.StatusCode)
	}
	e.wo.TokenClientID = ""
	// Impersonated sessions are refused unless allowed.
	e.wo.SetImpersonation(true)
	if resp := e.newBrowser().signIn("user_carol", ""); resp.StatusCode != 403 {
		t.Fatalf("impersonated session accepted: %d", resp.StatusCode)
	}
	e.wo.SetImpersonation(false)

	// Carol is a workspace admin without a linked GitHub account: no repository access.
	carol := e.newBrowser()
	if resp := carol.signIn("user_carol", ""); resp.StatusCode != 302 {
		t.Fatalf("carol: %d", resp.StatusCode)
	}
	var me map[string]any
	carol.do("GET", "/api/me", nil, &me)
	if me["tenant"].(map[string]any)["slug"] != "acme" || me["githubLink"].(map[string]any)["linked"] != false {
		t.Fatalf("/api/me: %v", me)
	}
	_, alice := e.person("user_alice", orgAcme, "alice")
	var pr PR
	alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat"}, &pr)
	var repos []Repo
	carol.do("GET", "/api/repos", nil, &repos)
	if len(repos) != 0 || carol.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, nil) != 404 {
		t.Fatalf("WorkOS sign-in or admin role granted repository access: %+v", repos)
	}
	// The audit log is for workspace admins, and shows identifiers, not content.
	var items []map[string]any
	if code := carol.do("GET", "/api/audit", nil, &items); code != 200 || len(items) == 0 {
		t.Fatalf("admin audit log: %d %d", code, len(items))
	}
	ab, _ := json.Marshal(items)
	if strings.Contains(string(ab), "tok-") || strings.Contains(string(ab), alice.token) {
		t.Fatalf("audit log contains secrets: %s", ab)
	}
	if code := alice.do("GET", "/api/audit", nil, nil); code != 403 {
		t.Fatalf("member read the audit log: %d", code)
	}
	// No email-based merging: two WorkOS users with the same email stay separate accounts.
	e.wo.AddUser("user_twin", "alice@example.test")
	e.wo.SetMembership("user_twin", orgAcme, "active", "member")
	twin := e.newBrowser()
	twin.signIn("user_twin", "")
	twin.do("GET", "/api/me", nil, &me)
	if me["githubLink"].(map[string]any)["linked"] != false || int64(me["userId"].(float64)) == userIDByWorkOS(t, e, "user_alice") {
		t.Fatalf("same email merged accounts: %v", me)
	}
	if twin.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, nil) != 404 {
		t.Fatal("same-email account inherited access")
	}
}

func userIDByWorkOS(t *testing.T, e *wenv, wid string) int64 {
	var id int64
	e.srv.DB.QueryRow(`SELECT id FROM users WHERE workos_user_id=?`, wid).Scan(&id)
	return id
}

// GitHub accounts are linked explicitly, verified by OAuth, never shared, and unlinking
// removes the access they verified.
func TestGitHubAccountLinking(t *testing.T) {
	e := newWorkOSEnv(t)
	alice, aliceTok := e.person("user_alice", orgAcme, "alice")
	var pr PR
	if code := aliceTok.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat"}, &pr); code != 201 {
		t.Fatalf("linked user can't create PR: %d", code)
	}
	// Another user can't link the same GitHub account.
	e.member("user_mallory", orgAcme, "member")
	mallory := e.newBrowser()
	mallory.signIn("user_mallory", "")
	if code := mallory.linkGitHub("alice"); code != 409 {
		t.Fatalf("second account linked an already-linked GitHub account: %d", code)
	}
	if mallory.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, nil) != 404 {
		t.Fatal("refused link still granted access")
	}
	// The link callback must come back to the same session.
	var out struct{ URL string }
	mallory.do("POST", "/api/me/github/link", map[string]string{}, &out)
	u, _ := url.Parse(out.URL)
	if resp := alice.get(e.ts.URL + "/auth/callback?code=code-mallory&state=" + url.QueryEscape(u.Query().Get("state"))); resp.StatusCode != 400 {
		t.Fatalf("link completed in another session: %d", resp.StatusCode)
	}
	// API tokens can't start a link.
	if code := aliceTok.do("POST", "/api/me/github/link", map[string]string{}, nil); code != 400 {
		t.Fatalf("token started a GitHub link: %d", code)
	}
	// Linking a different account needs a disconnect first.
	if code := alice.linkGitHub("alice2"); code != 409 {
		t.Fatalf("relinked to another GitHub account without disconnecting: %d", code)
	}
	// Disconnecting removes GitHub-verified access at once.
	if code := alice.do("POST", "/api/me/github/disconnect", nil, nil); code != 204 {
		t.Fatalf("disconnect: %d", code)
	}
	var grants int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM repo_grants WHERE user_id=?`, userIDByWorkOS(t, e, "user_alice")).Scan(&grants)
	if grants != 0 || aliceTok.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, nil) != 404 {
		t.Fatalf("access survived disconnect: grants=%d", grants)
	}
	if code := alice.linkGitHub("alice"); code != 302 || aliceTok.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, nil) != 200 {
		t.Fatalf("relink: %d", code)
	}
	var actions []string
	rows, _ := e.srv.DB.Query(`SELECT action FROM audit_log ORDER BY id`)
	for rows.Next() {
		var a string
		rows.Scan(&a)
		actions = append(actions, a)
	}
	rows.Close()
	all := strings.Join(actions, ",")
	for _, want := range []string{"github.linked", "github.link_refused", "github.unlinked", "membership.active", "session.signed_in", "api_token.created"} {
		if !strings.Contains(all, want) {
			t.Errorf("audit log lacks %s: %s", want, all)
		}
	}
}

// Removing someone from the organization ends their sessions and API tokens at once when
// the webhook arrives, within the recheck interval when it doesn't, and WorkOS outages are
// bridged only within the identity lease.
func TestMembershipRevocation(t *testing.T) {
	e := newWorkOSEnv(t)
	alice, aliceTok := e.person("user_alice", orgAcme, "alice")
	var pr PR
	aliceTok.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat"}, &pr)
	prPath := fmt.Sprintf("/api/prs/%d", pr.ID)

	// Webhooks need a valid, fresh signature.
	e.wo.SetMembership("user_alice", orgAcme, "inactive", "member")
	ev := e.wo.LastEvent()
	if code := e.webhook(ev, time.Now(), "wrong-secret"); code != 401 {
		t.Fatalf("badly signed webhook: %d", code)
	}
	if code := e.webhook(ev, time.Now().Add(-10*time.Minute), e.wo.WebhookSecret); code != 401 {
		t.Fatalf("stale webhook: %d", code)
	}
	if aliceTok.do("GET", prPath, nil, nil) != 200 {
		t.Fatal("rejected webhooks changed access")
	}
	if code := e.webhook(ev, time.Now(), e.wo.WebhookSecret); code != 200 {
		t.Fatalf("webhook: %d", code)
	}
	if alice.do("GET", "/api/me", nil, nil) != 401 || aliceTok.do("GET", prPath, nil, nil) != 401 {
		t.Fatal("deactivated member kept access")
	}
	// A replayed or reordered "active" event doesn't restore access: only WorkOS's current
	// state does.
	e.wo.SetMembership("user_alice", orgAcme, "active", "member")
	reactivated := e.wo.LastEvent()
	e.wo.SetMembership("user_alice", orgAcme, "inactive", "member")
	if code := e.webhook(reactivated, time.Now(), e.wo.WebhookSecret); code != 200 {
		t.Fatalf("webhook: %d", code)
	}
	var status string
	e.srv.DB.QueryRow(`SELECT status FROM tenant_members WHERE user_id=?`, userIDByWorkOS(t, e, "user_alice")).Scan(&status)
	if status != "inactive" {
		t.Fatalf("out-of-order activation applied: %s", status)
	}
	if e.webhook(reactivated, time.Now(), e.wo.WebhookSecret) != 200 {
		t.Fatal("duplicate delivery refused")
	}

	// Reinstated; then removed with the webhook lost: the next check after the recheck
	// interval notices.
	e.wo.SetMembership("user_alice", orgAcme, "active", "member")
	alice, aliceTok = e.person("user_alice", orgAcme, "")
	if aliceTok.do("GET", prPath, nil, nil) != 200 {
		t.Fatal("reinstated member has no access")
	}
	e.wo.DeleteMembership("user_alice", orgAcme)
	if aliceTok.do("GET", prPath, nil, nil) != 200 {
		t.Fatal("membership re-checked before the recheck interval")
	}
	e.advance(6 * time.Minute)
	if aliceTok.do("GET", prPath, nil, nil) != 401 || alice.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("removal not noticed after the recheck interval")
	}

	// Polling picks up removals for idle holders of tokens.
	e.member("user_bea", orgAcme, "member")
	_, beaTok := e.person("user_bea", orgAcme, "")
	e.wo.DeleteMembership("user_bea", orgAcme)
	e.advance(6 * time.Minute)
	e.srv.Auth.ReconcileOnce(context.Background())
	var tokens int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE user_id=?`, userIDByWorkOS(t, e, "user_bea")).Scan(&tokens)
	if tokens != 0 || beaTok.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatalf("reconciliation left the removed member's tokens: %d", tokens)
	}

	// WorkOS outage: verified access continues within the identity lease, flagged.
	_, cTok := e.person("user_cy", orgAcme, "")
	cy := e.newBrowser()
	cy.signIn("user_cy", "")
	e.wo.SetDown(true)
	e.advance(30 * time.Minute)
	var me map[string]any
	if code := cy.do("GET", "/api/me", nil, &me); code != 200 || me["identity"].(map[string]any)["degraded"] != true {
		t.Fatalf("within the identity lease: %d %v", code, me)
	}
	if cTok.do("GET", "/api/me", nil, nil) != 200 {
		t.Fatal("token within the identity lease")
	}
	e.advance(31 * time.Minute)
	if code := cy.do("GET", "/api/me", nil, nil); code != 503 {
		t.Fatalf("beyond the identity lease: %d", code)
	}
	if code := cTok.do("GET", "/api/me", nil, nil); code != 503 {
		t.Fatalf("token beyond the identity lease: %d", code)
	}
	// With a zero lease, an unverifiable session is refused as soon as it is due.
	e.wo.SetDown(false)
	cy = e.newBrowser()
	cy.signIn("user_cy", "")
	e.srv.Auth.IdentityLease = 0
	e.wo.SetDown(true)
	e.advance(6 * time.Minute)
	if code := cy.do("GET", "/api/me", nil, nil); code != 503 {
		t.Fatalf("zero lease: %d", code)
	}
	e.srv.Auth.IdentityLease = time.Hour
	e.wo.SetDown(false)

	// A session revoked in WorkOS ends at the next re-verification.
	dee := e.newBrowser()
	e.member("user_dee", orgAcme, "member")
	dee.signIn("user_dee", "")
	e.wo.RevokeSessions("user_dee")
	e.advance(6 * time.Minute)
	if code := dee.do("GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("WorkOS-revoked session: %d", code)
	}
	// ... and immediately with the session.revoked webhook.
	dee = e.newBrowser()
	dee.signIn("user_dee", "")
	e.wo.RevokeSessions("user_dee")
	if code := e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret); code != 200 || dee.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("session.revoked webhook didn't end the session")
	}
}

// Tokens and sessions are bound to one tenant; switching workspaces re-verifies with WorkOS
// and issues a new session.
func TestTenantBindingOfTokensAndSessions(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("user_dana", orgBeta, "member")
	dana, danaTok := e.person("user_dana", orgAcme, "dana")
	var acmePR, betaPR PR
	if code := danaTok.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "A", "headRef": "feat"}, &acmePR); code != 201 {
		t.Fatalf("acme PR: %d", code)
	}
	// The acme token can't name beta's repository.
	if code := danaTok.do("POST", "/api/prs", map[string]any{"repo": "svc", "title": "B", "headRef": "feat"}, nil); code != 404 {
		t.Fatalf("acme token used beta's repo: %d", code)
	}
	// Without a requested workspace, a member of several chooses on a page; only offered
	// workspaces can be chosen, and the choice is single-use and bound to the browser.
	chooser := e.newBrowser()
	cb, _ := e.wo.Authorize(chooser.startSignIn(""), "user_dana")
	resp, _ := chooser.c.Get(cb)
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	flow := ""
	if i := strings.Index(string(page), `name="flow" value="`); i >= 0 {
		flow = string(page[i+len(`name="flow" value="`):])
		flow = flow[:strings.Index(flow, `"`)]
	}
	if resp.StatusCode != 200 || !strings.Contains(string(page), `value="beta"`) || flow == "" {
		t.Fatalf("workspace chooser: %d %s", resp.StatusCode, page)
	}
	post := func(c *http.Client, tenant string) int {
		resp, err := c.PostForm(e.ts.URL+"/auth/workos/select", url.Values{"flow": {flow}, "tenant": {tenant}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(e.newBrowser().c, "beta"); code != 400 {
		t.Fatalf("choice from another browser: %d", code)
	}
	cb, _ = e.wo.Authorize(chooser.startSignIn(""), "user_dana")
	resp, _ = chooser.c.Get(cb)
	page, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	flow = string(page[strings.Index(string(page), `name="flow" value="`)+len(`name="flow" value="`):])
	flow = flow[:strings.Index(flow, `"`)]
	if code := post(chooser.c, "legacy"); code != 403 {
		t.Fatalf("choosing a workspace that wasn't offered: %d", code)
	}
	// Switch the browser to beta: WorkOS re-issues the session, Unbottle a new cookie.
	oldCookies := dana.c.Jar.Cookies(mustURL(e.ts.URL))
	if code := dana.do("POST", "/api/me/tenant", map[string]string{"tenant": "beta"}, nil); code != 204 {
		t.Fatalf("switch: %d", code)
	}
	dana.refreshCSRF()
	if code := dana.do("POST", "/api/prs", map[string]any{"repo": "svc", "title": "B", "headRef": "feat"}, &betaPR); code != 201 {
		t.Fatalf("beta PR after switch: %d", code)
	}
	if dana.do("GET", fmt.Sprintf("/api/prs/%d", acmePR.ID), nil, nil) != 404 || danaTok.do("GET", fmt.Sprintf("/api/prs/%d", betaPR.ID), nil, nil) != 404 {
		t.Fatal("tenant binding leaked after switching")
	}
	old := e.newBrowser()
	old.c.Jar.SetCookies(mustURL(e.ts.URL), oldCookies)
	if old.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("the pre-switch session still works")
	}
	// Cookie writes from another origin are refused even with the CSRF token.
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/tokens", strings.NewReader(`{"name":"x"}`))
	req.Header.Set("X-CSRF-Token", dana.csrf)
	req.Header.Set("Origin", "https://evil.example")
	resp, _ = dana.c.Do(req)
	if resp.StatusCode != 403 {
		t.Fatalf("cross-origin cookie write: %d", resp.StatusCode)
	}
	// Switching to a workspace you aren't in is refused.
	e.wo.DeleteMembership("user_dana", orgAcme)
	if code := dana.do("POST", "/api/me/tenant", map[string]string{"tenant": "acme"}, nil); code != 403 {
		t.Fatalf("switch to a workspace after removal: %d", code)
	}
	// API tokens expire.
	_, eveTok := e.person("user_eve", orgBeta, "")
	e.advance(auth.DefaultTokenTTL + time.Hour)
	if eveTok.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("expired API token accepted")
	}
	// A token from the GitHub-compatibility tenant (e.g. from before WorkOS) is refused.
	tok, err := e.srv.Auth.CreateAPIToken(context.Background(), userIDByWorkOS(t, e, "user_dana"), auth.TenantGitHub, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if (client{t, e.ts.URL, tok}).do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("compatibility-tenant token accepted in WorkOS mode")
	}
}

func mustURL(s string) *url.URL {
	u, _ := url.Parse(s)
	return u
}

// Queued GitHub work re-checks its author's membership, GitHub account and repository
// permission right before sending: nothing is published after a local revocation.
func TestOutboxRechecksAuthorityBeforeSending(t *testing.T) {
	e := newWorkOSEnv(t)
	alice, aliceTok := e.person("user_alice", orgAcme, "alice")
	var pr PR
	if code := aliceTok.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat", "publish": true}, &pr); code != 201 {
		t.Fatalf("PR: %d", code)
	}
	drainAll(t, e.srv)
	aliceTok.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	if pr.GitHubNumber == 0 {
		t.Fatal("PR not published")
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	comment := func(body string) {
		aliceTok.do("GET", base, nil, nil) // verified while GitHub is up
		e.gh.SetDown(true)
		if code := aliceTok.do("POST", base+"/comments", map[string]any{"body": body}, nil); code != 201 {
			t.Fatalf("comment %q: %d", body, code)
		}
		e.gh.SetDown(false)
	}
	posted := func(body string) bool {
		for _, c := range e.gh.IssueComments() {
			if strings.Contains(fmt.Sprint(c["body"]), body) {
				return true
			}
		}
		return false
	}
	jobState := func(body string) (string, string) {
		var st, reason string
		e.srv.DB.QueryRow(`SELECT j.state, j.block_reason FROM sync_jobs j JOIN comments c ON j.entity='comment:'||c.id WHERE c.body=?`, body).Scan(&st, &reason)
		return st, reason
	}

	// 1. Removed from the organization while the comment waited.
	comment("queued before removal")
	e.wo.DeleteMembership("user_alice", orgAcme)
	e.wo.SetMembership("user_alice", orgAcme, "inactive", "member")
	e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret)
	drainBlocked(t, e.srv)
	if st, reason := jobState("queued before removal"); posted("queued before removal") || st != "blocked" || reason != "denied" {
		t.Fatalf("job of a removed member: posted=%v %s %s", posted("queued before removal"), st, reason)
	}

	// 2. GitHub revoked the repository permission while it waited.
	e.wo.SetMembership("user_alice", orgAcme, "active", "member")
	alice, aliceTok = e.person("user_alice", orgAcme, "")
	_ = alice
	comment("queued before GitHub revocation")
	e.gh.SetPermission("o/app", "alice", "")
	e.srv.perms.drop(0, 0)
	drainBlocked(t, e.srv)
	if st, reason := jobState("queued before GitHub revocation"); posted("queued before GitHub revocation") || st != "blocked" || reason != "denied" {
		t.Fatalf("job after GitHub revocation: %s %s", st, reason)
	}
	e.gh.SetPermission("o/app", "alice", "push")

	// 3. The GitHub account was swapped for another while it waited.
	e.srv.perms.drop(0, 0)
	comment("queued before relink")
	browser := e.newBrowser()
	browser.signIn("user_alice", "")
	browser.do("POST", "/api/me/github/disconnect", nil, nil)
	if code := browser.linkGitHub("alice-other"); code != 302 {
		t.Fatalf("relink: %d", code)
	}
	drainBlocked(t, e.srv)
	if st, reason := jobState("queued before relink"); posted("queued before relink") || st != "blocked" || reason != "auth" {
		t.Fatalf("job after the GitHub account changed: %s %s", st, reason)
	}
	for _, a := range e.gh.Actors() {
		if strings.Contains(a, "alice-other") {
			t.Fatalf("work saved as one GitHub account was sent as another: %s", a)
		}
	}
}

// Without an identity in the context nothing is permitted; trusted background work has to
// say so explicitly.
func TestNoIdentityIsNotAdmin(t *testing.T) {
	e := newWorkOSEnv(t)
	if p, err := e.srv.permission(context.Background(), e.acme); p != permNone || err == nil {
		t.Fatalf("no identity: %v %v", p, err)
	}
	if p, _ := e.srv.permission(auth.System(context.Background(), "test"), e.acme); p != permAdmin {
		t.Fatalf("system scope: %v", p)
	}
	if ids, _ := e.srv.readableRepoIDs(context.Background()); len(ids) != 0 {
		t.Fatalf("no identity lists repos: %v", ids)
	}
	if e.srv.ghc(context.Background(), e.acme) != nil {
		t.Fatal("bot client handed out without a system scope")
	}
}

// The development mode answers only on loopback Host and Origin (DNS rebinding).
func TestDevModeRejectsForeignHosts(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	a, _ := auth.New(database, strings.Repeat("d", 40))
	a.Mode = auth.ModeDev
	if err := a.EnsureDevUser(context.Background(), "local"); err != nil {
		t.Fatal(err)
	}
	srv := &Server{DB: database, MirrorRoot: filepath.Join(tmp, "m"), Cache: diff.NewCache(1e6), Auth: a, Events: NewHub()}
	h := srv.Routes()
	for _, c := range []struct {
		host, origin string
		want         int
	}{
		{"127.0.0.1:7420", "", 200},
		{"localhost:7420", "http://localhost:5173", 200},
		{"attacker.invalid", "", 403},
		{"127.0.0.1:7420", "http://attacker.invalid", 403},
	} {
		req := httptest.NewRequest("GET", "/api/repos", nil)
		req.Host = c.host
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("host %s origin %s: %d, want %d", c.host, c.origin, rec.Code, c.want)
		}
	}
}

// The public readiness endpoint reveals no tenant activity or error details.
func TestPublicReadinessIsCoarse(t *testing.T) {
	e := newWorkOSEnv(t)
	resp, err := http.Get(e.ts.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), "sync") || strings.Contains(string(b), "pending") || strings.Contains(string(b), "error") {
		t.Fatalf("/readyz reveals details: %s", b)
	}
}

// Authenticated responses aren't cached; internal errors don't echo their causes.
func TestResponsesAreNotCachedOrVerbose(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/repos", nil)
	req.Header.Set("Authorization", "Bearer "+alice.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("API response cacheable: %q", resp.Header.Get("Cache-Control"))
	}
	rec := httptest.NewRecorder()
	writeErr(rec, httptest.NewRequest("GET", "/", nil), fmt.Errorf("open /data/secret/path: token ghs_abcdefabcdefabcdefabcdefabcdef"))
	if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "ghs_") {
		t.Fatalf("internal error leaked: %s", rec.Body.String())
	}
}

// Uploads are typed by content, not by name: an HTML page can't be stored as an image.
func TestUploadContentMustMatchType(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	var pr PR
	alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat"}, &pr)
	html := []byte("<!doctype html><script>fetch('/api/tokens')</script>")
	for _, c := range []struct{ name, ct string }{{"audit.png", "image/png"}, {"audit.png", "text/HTML"}, {"x.svg", "image/png"}, {"x.png", "application/octet-stream"}} {
		if code := uploadImage(t, alice, pr.ID, c.name, html, c.ct); code != 415 && !(c.ct == "text/HTML" && code == 201) {
			t.Errorf("HTML uploaded as %s %s: %d", c.name, c.ct, code)
		}
	}
	// HTML declared as HTML is accepted, but served only inside a script sandbox with no
	// network or same-origin access.
	var mid int64
	e.srv.DB.QueryRow(`SELECT id FROM media WHERE pr_id=? AND kind='html'`, pr.ID).Scan(&mid)
	if mid != 0 {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/media/%d/file", e.ts.URL, mid), nil)
		req.Header.Set("Authorization", "Bearer "+alice.token)
		resp, _ := http.DefaultClient.Do(req)
		resp.Body.Close()
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-same-origin") || !strings.Contains(csp, "connect-src 'none'") {
			t.Fatalf("HTML media CSP: %s", csp)
		}
	}
	if code := uploadImage(t, alice, pr.ID, "ok.png", pngBytes, "image/png"); code != 201 {
		t.Fatalf("real PNG refused: %d", code)
	}
}

// drainBlocked runs every runnable job; blocked jobs are expected.
func drainBlocked(t *testing.T, srv *Server) {
	t.Helper()
	if _, err := srv.DrainSync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// UNBOTTLE_ACCESS_LEASE=0: access GitHub can't confirm right now is refused, even with a
// recent stored grant; a definitive GitHub answer revokes at once.
func TestZeroGitHubLeaseFailsClosed(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	var pr PR
	alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat"}, &pr)
	path := fmt.Sprintf("/api/prs/%d", pr.ID)
	e.srv.perms.drop(0, 0)
	e.gh.SetDown(true)
	if code := alice.do("GET", path, nil, nil); code != 200 {
		t.Fatalf("default lease during an outage: %d", code)
	}
	var me map[string]any
	alice.do("GET", "/api/me", nil, &me)
	if me["accessVerifiedAt"] == nil || me["accessLeaseHours"] != float64(24) {
		t.Fatalf("degraded GitHub access not reported: %v", me)
	}
	e.srv.AccessGrace = -1
	if code := alice.do("GET", path, nil, nil); code != 503 {
		t.Fatalf("zero lease during an outage: %d", code)
	}
	e.srv.AccessGrace = 0
	e.gh.SetDown(false)
	e.srv.ghOK() // GitHub answered again (skips the 30-second outage back-off)
	e.gh.SetPermission("o/app", "alice", "")
	e.srv.perms.drop(0, 0)
	if code := alice.do("GET", path, nil, nil); code != 404 {
		t.Fatalf("GitHub revocation: %d", code)
	}
	e.gh.SetDown(true)
	e.srv.perms.drop(0, 0)
	if code := alice.do("GET", path, nil, nil); code != 503 {
		t.Fatalf("revoked grant used during a later outage: %d", code)
	}
}

// Data from before tenancy stays quarantined: nobody signing in sees it, and its queued
// GitHub work waits instead of running as anyone.
func TestLegacyDataIsQuarantined(t *testing.T) {
	f := newSyncFixture(t)
	var jobs int
	// Simulate an upgrade: the fixture's repository and its work become legacy data.
	f.srv.DB.Exec(`UPDATE repos SET tenant_id=1`)
	f.srv.DB.Exec(`UPDATE sync_jobs SET tenant_id=1`)
	f.rev.do("GET", f.base, nil, nil)
	f.srv.DB.Exec(`INSERT INTO sync_jobs(kind, pr_id, entity, actor, actor_id, tenant_id, state) VALUES('comment.create', ?, 'comment:999', 'author', ?, 1, 'queued')`,
		f.pr.ID, userID(t, f.srv, "author"))
	for _, c := range []client{f.author, f.rev} {
		var repos []Repo
		var prs []PR
		c.do("GET", "/api/repos", nil, &repos)
		c.do("GET", "/api/prs?state=all", nil, &prs)
		if len(repos) != 0 || len(prs) != 0 || c.do("GET", f.base, nil, nil) != 404 {
			t.Fatalf("legacy data visible: %d repos, %d PRs", len(repos), len(prs))
		}
	}
	newcomer := client{t, f.ts.URL, signIn(t, f.ts, "newcomer")}
	if newcomer.do("GET", f.base, nil, nil) != 404 {
		t.Fatal("first sign-in after the upgrade was given legacy data")
	}
	f.srv.DrainSync(context.Background())
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM sync_jobs WHERE entity='comment:999' AND state='queued' AND run_after > ?`, nowMS()).Scan(&jobs)
	if jobs != 1 || len(f.fake.IssueComments()) != 0 {
		t.Fatalf("quarantined work ran or was dropped: deferred=%d posted=%d", jobs, len(f.fake.IssueComments()))
	}
}
