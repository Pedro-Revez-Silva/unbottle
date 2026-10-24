package api

import (
	"context"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
)

func proxyConnection(t *testing.T) (*wenv, *browser, int64) {
	t.Helper()
	e := newWorkOSEnv(t)
	e.srv.Bot = nil
	e.member("alice", orgAcme, "member")
	b := e.newBrowser()
	if b.signIn("alice", "").StatusCode != 302 || b.linkGitHub("alice") != 302 {
		t.Fatal("link the OAuth account")
	}
	uid := userID(t, e.srv, "alice")
	if _, err := e.srv.DB.Exec(`UPDATE repos SET created_by=? WHERE id=?`, uid, e.acme.ID); err != nil {
		t.Fatal(err)
	}
	return e, b, uid
}

func TestOAuthProxyPrivateGitFetchUsesRuntimeUserCredentials(t *testing.T) {
	e, _, uid := proxyConnection(t)
	root := t.TempDir()
	bare := filepath.Join(root, "private.git")
	run(t, root, "git", "clone", "--bare", "--quiet", e.src, bare)
	run(t, bare, "git", "update-server-info")
	var authorized atomic.Int32
	files := http.FileServer(http.Dir(root))
	gitServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:tok-alice")) {
			w.Header().Set("WWW-Authenticate", `Basic realm="private repository"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		authorized.Add(1)
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(gitServer.Close)
	ca := filepath.Join(t.TempDir(), "fixture-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gitServer.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
	if _, err := e.srv.DB.Exec(`UPDATE repos SET source=? WHERE id=?`, gitServer.URL+"/private.git", e.acme.ID); err != nil {
		t.Fatal(err)
	}
	repo, _ := e.srv.loadRepo(context.Background(), "id=?", e.acme.ID)
	id, err := e.srv.Auth.ActorIdentity(context.Background(), uid, repo.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.srv.fetch(auth.WithIdentity(context.Background(), id), repo); err != nil {
		t.Fatalf("private fetch without an App or bot: %v", err)
	}
	if authorized.Load() == 0 {
		t.Fatal("git did not authenticate to the private fixture")
	}
	m, err := e.srv.mirror(repo)
	if err != nil || !m.HasCommit(context.Background(), e.head) {
		t.Fatalf("private source was not mirrored: %v", err)
	}
	config, err := os.ReadFile(filepath.Join(m.Dir, "config"))
	if err != nil || strings.Contains(string(config), "tok-") || strings.Contains(string(config), "extraheader") || strings.Contains(string(config), "x-access-token") {
		t.Fatal("credentials were persisted in the git mirror")
	}
	before := authorized.Load()
	if err := e.srv.fetch(context.Background(), repo); err != nil || authorized.Load() <= before {
		t.Fatalf("background private fetch through the connected account: %v", err)
	}
	wrongTenant := *id
	wrongTenant.Tenant.ID = e.beta.TenantID
	if env := e.srv.gitEnv(auth.WithIdentity(context.Background(), &wrongTenant), repo); len(env) != 0 {
		t.Fatal("a cross-workspace identity supplied git credentials")
	}
}

func TestOAuthProxyDiscoveryAndRevocationDoNotBorrowAnotherAccount(t *testing.T) {
	e, b, uid := proxyConnection(t)
	e.member("bob", orgAcme, "member")
	bob := e.newBrowser()
	bob.signIn("bob", "")
	if bob.linkGitHub("bob") != 302 {
		t.Fatal("link second member")
	}
	ctx := context.Background()
	connected, err := e.srv.repositoryReadContext(ctx, e.acme)
	id, ok := auth.FromContext(connected)
	if err != nil || !ok || id.User.ID != uid || id.GH.Login != "alice" {
		t.Fatalf("background identity is not the explicitly connected account: %v", err)
	}
	n := e.gh.AddPR("feat", "main", e.head, "alice")
	run(t, e.src, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", n), e.head)
	if err := e.srv.runInbound(ctx, fmt.Sprintf("list:%d", e.acme.ID), e.acme.ID, 0); err != nil {
		t.Fatalf("OAuth-only PR discovery: %v", err)
	}
	if err := e.srv.runInbound(ctx, fmt.Sprintf("pr:%d:%d", e.acme.ID, n), e.acme.ID, n); err != nil {
		t.Fatalf("OAuth-only incoming PR: %v", err)
	}
	var p PR
	if err := e.srv.DB.QueryRow(`SELECT id FROM prs WHERE repo_id=? AND github_number=?`, e.acme.ID, n).Scan(&p.ID); err != nil {
		t.Fatal("external PR was not imported", err)
	}
	var c Comment
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	if code := b.do("POST", base+"/comments", map[string]any{"body": "OAuth proxy review"}, &c); code != 201 {
		t.Fatalf("save review work: %d", code)
	}
	drainAll(t, e.srv)
	if got := e.gh.IssueComments(); len(got) != 1 || got[0]["user"].(map[string]any)["login"] != "alice" {
		t.Fatal("outgoing comment was not copied by its own author")
	}
	e.gh.SetPermission("o/app", "alice", "")
	if _, err := e.srv.repositoryReadContext(ctx, e.acme); err == nil {
		t.Fatal("revoked GitHub access borrowed Bob's active authorization")
	}
	e.gh.SetPermission("o/app", "alice", "push")
	e.wo.SetMembership("alice", orgAcme, "inactive", "member")
	if code := e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret); code != 200 {
		t.Fatal("signed membership revocation", code)
	}
	if _, err := e.srv.repositoryReadContext(ctx, e.acme); err == nil {
		t.Fatal("revoked workspace membership allowed background reads")
	}
	if code := bob.do("GET", "/api/repos", nil, nil); code != 200 {
		t.Fatalf("second member should retain their own access: %d", code)
	}
}
