package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Synthetic git rewrite: GitHub URLs never leave the local fixture.
func proxyRewriteGit(t *testing.T, source, githubPath string) {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("[url %q]\n insteadOf = https://github.com/%s.git\n[protocol \"file\"]\n allow = always\n", source, githubPath)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

func TestOAuthProxyRegressionReadOnlyConnectAndFailureCleanup(t *testing.T) {
	e := newWorkOSEnv(t)
	e.srv.Bot = nil
	e.srv.PullInterval = -1 // explicit connection still schedules its first import
	e.member("reader", orgAcme, "member")
	b := e.newBrowser()
	if b.signIn("reader", "").StatusCode != 302 || b.linkGitHub("reader") != 302 {
		t.Fatal("sign in/link")
	}
	e.gh.SetRepositoryCatalog("o/read-only")
	e.gh.SetPermission("o/read-only", "reader", "pull")
	proxyRewriteGit(t, e.src, "o/read-only")
	var before, after int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&before)
	if code := b.do("GET", "/api/github/repos", nil, nil); code != 200 {
		t.Fatal(code)
	}
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&after)
	if before != after {
		t.Fatal("browsing imported repository")
	}
	var r Repo
	if code := b.do("POST", "/api/repos", map[string]any{"source": "o/read-only"}, &r); code != 201 {
		t.Fatalf("read-only connect: %d", code)
	}
	stored, err := e.srv.loadRepo(context.Background(), "id=?", r.ID)
	if err != nil || stored.TenantID != e.acme.TenantID || stored.GitHubRepoID == 0 || stored.Authority != "github" || stored.Transport != "user" {
		t.Fatalf("connection metadata: %+v %v", stored, err)
	}
	var creator int64
	e.srv.DB.QueryRow(`SELECT created_by FROM repos WHERE id=?`, r.ID).Scan(&creator)
	if creator != userID(t, e.srv, "reader") {
		t.Fatal("wrong creator")
	}
	var tasks int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM inbound_tasks WHERE repo_id=? AND key=?`, r.ID, fmt.Sprintf("list:%d", r.ID)).Scan(&tasks)
	if tasks != 1 {
		t.Fatal("no first discovery scheduled")
	}
	if code := b.do("POST", "/api/prs", map[string]any{"repo": r.Name, "title": "must deny", "headRef": "feat"}, nil); code != 403 {
		t.Fatalf("reader created PR: %d", code)
	}
	if code := b.do("PUT", "/api/repos/"+r.Name+"/access/authority", map[string]any{"authority": "local", "confirm": r.Name}, nil); code != 403 {
		t.Fatalf("reader became admin: %d", code)
	}
	if code := b.do("POST", "/api/repos/"+r.Name+"/fetch", nil, nil); code != 200 {
		t.Fatalf("reader fetch: %d", code)
	}
	var cipher []byte
	e.srv.DB.QueryRow(`SELECT access_token FROM users WHERE id=?`, creator).Scan(&cipher)
	if len(cipher) == 0 || strings.Contains(string(cipher), "tok-reader") {
		t.Fatal("token not encrypted at rest")
	}
	m, err := e.srv.mirror(stored)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(m.Dir, "config"))
	if err != nil || strings.Contains(string(data), "tok-reader") || strings.Contains(string(data), "extraheader") {
		t.Fatal("persisted git credentials")
	}
	proxyRewriteGit(t, filepath.Join(e.tmp, "nonexistent"), "o/fetch-fail")
	if code := b.do("POST", "/api/repos", map[string]any{"source": "o/fetch-fail"}, nil); code != 400 {
		t.Fatalf("failed fetch response: %d", code)
	}
	var remains int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM repos WHERE github_repo='fetch-fail'`).Scan(&remains)
	if remains != 0 {
		t.Fatal("failed connection retained repository")
	}
}

func TestOAuthProxyRegressionBackgroundDenials(t *testing.T) {
	cases := []string{"missing creator", "missing membership", "inactive membership", "live membership revoked", "disconnected GitHub", "GitHub denied", "GitHub token revoked", "GitHub unavailable", "local grant removed"}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			e, b, uid := proxyConnection(t)
			e.member("bob", orgAcme, "member")
			bob := e.newBrowser()
			bob.signIn("bob", "")
			if bob.linkGitHub("bob") != 302 {
				t.Fatal("link bob")
			}
			if _, err := e.srv.repositoryReadContext(context.Background(), e.acme); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "missing creator":
				proxySQL(t, e, `UPDATE repos SET created_by=0 WHERE id=?`, e.acme.ID)
			case "missing membership":
				proxySQL(t, e, `DELETE FROM tenant_members WHERE user_id=? AND tenant_id=?`, uid, e.acme.TenantID)
			case "inactive membership":
				proxySQL(t, e, `UPDATE tenant_members SET status='removed' WHERE user_id=? AND tenant_id=?`, uid, e.acme.TenantID)
			case "live membership revoked":
				e.wo.SetMembership("alice", orgAcme, "inactive", "member")
				e.advance(6 * time.Minute)
			case "disconnected GitHub":
				if c := b.do("POST", "/api/me/github/disconnect", nil, nil); c != 204 {
					t.Fatal(c)
				}
			case "GitHub denied":
				e.gh.SetPermission("o/app", "alice", "")
			case "GitHub token revoked":
				e.gh.Fail("GET /repos/o/app$", 401, -1)
			case "GitHub unavailable":
				e.gh.SetDown(true)
			case "local grant removed":
				proxySQL(t, e, `UPDATE repos SET authority='local' WHERE id=?`, e.acme.ID)
			}
			before := e.gh.Called("GET /repos/o/app/pulls")
			err := e.srv.runInbound(context.Background(), fmt.Sprintf("list:%d", e.acme.ID), e.acme.ID, 0)
			if err == nil {
				t.Fatal("background discovery not denied")
			}
			if e.gh.Called("GET /repos/o/app/pulls") != before {
				t.Fatal("unauthorized discovery reached GitHub")
			}
			repo, err := e.srv.loadRepo(context.Background(), "id=?", e.acme.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.srv.fetch(context.Background(), repo); err == nil {
				t.Fatal("unauthorized background fetch succeeded")
			}
		})
	}
}

func TestOAuthProxyRegressionLocalGrantAndBotFailure(t *testing.T) {
	e, _, uid := proxyConnection(t)
	proxySQL(t, e, `UPDATE repos SET authority='local' WHERE id=?`, e.acme.ID)
	// A scheduled task can retain a Repo value from before an authority change.
	// Choosing its connected account still uses the current local authority/grant.
	if _, err := e.srv.repositoryReadContext(context.Background(), e.acme); err == nil {
		t.Fatal("a stale repository value bypassed current local grants")
	}
	proxySQL(t, e, `INSERT INTO repo_grants(tenant_id,user_id,repo_id,perm,source,verified_at) VALUES(?,?,?,?, 'local',?)`, e.acme.TenantID, uid, e.acme.ID, int(permRead), nowMS())
	repo, err := e.srv.loadRepo(context.Background(), "id=?", e.acme.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.srv.fetch(context.Background(), repo); err != nil {
		t.Fatalf("valid local grant: %v", err)
	}
	proxySQL(t, e, `DELETE FROM repo_grants WHERE user_id=? AND repo_id=?`, uid, repo.ID)
	if err := e.srv.fetch(context.Background(), repo); err == nil {
		t.Fatal("removed local grant allowed fetch")
	}
	e.srv.Bot = func(context.Context, string, string) *gh.Client { return nil }
	before := len(e.gh.Calls())
	if err := e.srv.fetch(context.Background(), repo); err == nil {
		t.Fatal("failed bot fell back to creator")
	}
	if err := e.srv.runInbound(context.Background(), fmt.Sprintf("list:%d", repo.ID), repo.ID, 0); err != nil {
		t.Fatal(err)
	}
	if len(e.gh.Calls()) != before {
		t.Fatal("failed configured bot borrowed user")
	}
}

func TestOAuthProxyRegressionRenameAndPathReuse(t *testing.T) {
	e, _, _ := proxyConnection(t)
	e.gh.RenameRepo("o/app", "o/renamed")
	if err := e.srv.fetch(context.Background(), e.acme); err != nil {
		t.Fatal(err)
	}
	repo, err := e.srv.loadRepo(context.Background(), "id=?", e.acme.ID)
	if err != nil {
		t.Fatal(err)
	}
	if repo.GitHubRepo != "renamed" || repo.GitHubRepoID != e.acme.GitHubRepoID {
		t.Fatalf("rename: %+v", repo)
	}
	e.gh.ReplaceRepo("o/renamed", 42424242)
	before := e.gh.Called("GET /repos/o/renamed/pulls")
	if err := e.srv.fetch(context.Background(), repo); err == nil {
		t.Fatal("replacement fetch allowed")
	}
	_ = e.srv.runInbound(context.Background(), fmt.Sprintf("list:%d", repo.ID), repo.ID, 0)
	if e.gh.Called("GET /repos/o/renamed/pulls") != before {
		t.Fatal("replacement discovery allowed")
	}
	repo, _ = e.srv.loadRepo(context.Background(), "id=?", repo.ID)
	if repo.IdentityConflict == "" {
		t.Fatal("conflict not recorded")
	}
}

func TestOAuthProxyRegressionQueuedWritesRecheck(t *testing.T) {
	for _, revocation := range []string{"membership", "github", "local"} {
		t.Run(revocation, func(t *testing.T) {
			e, b, uid := proxyConnection(t)
			n := e.gh.AddPR("feat", "main", e.head, "alice")
			run(t, e.src, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", n), e.head)
			if err := e.srv.runInbound(context.Background(), fmt.Sprintf("pr:%d:%d", e.acme.ID, n), e.acme.ID, n); err != nil {
				t.Fatal(err)
			}
			var id int64
			e.srv.DB.QueryRow(`SELECT id FROM prs WHERE repo_id=? AND github_number=?`, e.acme.ID, n).Scan(&id)
			if id == 0 {
				t.Fatal("no PR")
			}
			if revocation == "local" {
				proxySQL(t, e, `UPDATE repos SET authority='local' WHERE id=?`, e.acme.ID)
				proxySQL(t, e, `DELETE FROM repo_grants WHERE user_id=? AND repo_id=?`, uid, e.acme.ID)
				proxySQL(t, e, `INSERT INTO repo_grants(tenant_id,user_id,repo_id,perm,source,verified_at) VALUES(?,?,?,?, 'local',?)`, e.acme.TenantID, uid, e.acme.ID, int(permRead), nowMS())
			}
			if code := b.do("POST", fmt.Sprintf("/api/prs/%d/comments", id), map[string]any{"body": "queued before revocation"}, nil); code != 201 {
				t.Fatal(code)
			}
			switch revocation {
			case "membership":
				e.wo.SetMembership("alice", orgAcme, "inactive", "member")
				if c := e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret); c != 200 {
					t.Fatal(c)
				}
			case "github":
				e.gh.SetPermission("o/app", "alice", "")
			case "local":
				proxySQL(t, e, `DELETE FROM repo_grants WHERE user_id=? AND repo_id=?`, uid, e.acme.ID)
			}
			drainBlocked(t, e.srv)
			if len(e.gh.IssueComments()) != 0 {
				t.Fatal("revoked actor posted queued write")
			}
			var state string
			e.srv.DB.QueryRow(`SELECT state FROM sync_jobs WHERE kind='comment.create' ORDER BY id DESC LIMIT 1`).Scan(&state)
			if state != "blocked" {
				t.Fatalf("job state: %s", state)
			}
		})
	}
}

func TestOAuthProxyRegressionTenantRegistrationMetadata(t *testing.T) {
	e, _, _ := proxyConnection(t)
	e.member("betty", orgBeta, "member")
	b := e.newBrowser()
	if b.signIn("betty", "").StatusCode != 302 || b.linkGitHub("betty") != 302 {
		t.Fatal("beta link")
	}
	e.gh.SetRepositoryCatalog("o/app", "o/svc")
	var out struct {
		Repositories []struct {
			FullName   string
			Registered bool
		}
	}
	if c := b.do("GET", "/api/github/repos", nil, &out); c != 200 {
		t.Fatal(c)
	}
	if len(out.Repositories) != 2 {
		t.Fatalf("catalog: %+v", out)
	}
	for _, r := range out.Repositories {
		if r.Registered != (r.FullName == "o/svc") {
			t.Fatalf("other-tenant registration leaked: %+v", r)
		}
	}
	if c := b.do("POST", "/api/repos", map[string]any{"source": "o/app", "name": "attempt"}, nil); c != 409 {
		t.Fatalf("cross-tenant connect: %d", c)
	}
}

func TestOAuthProxyRegressionInboundDiscussionAndReadOnlyGates(t *testing.T) {
	e, b, _ := proxyConnection(t)
	e.gh.SetPermission("o/app", "alice", "pull")
	n := e.gh.AddPR("feat", "main", e.head, "external")
	run(t, e.src, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", n), e.head)
	ext, err := gh.NewWithToken("tok-external", e.srv.Auth.APIURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ext.IssueComment(context.Background(), "o", "app", n, "external issue discussion"); err != nil {
		t.Fatal(err)
	}
	if _, err := ext.ReviewComment(context.Background(), "o", "app", n, e.head, "a.go", 3, "RIGHT", "external inline discussion"); err != nil {
		t.Fatal(err)
	}
	if _, err := ext.SubmitReview(context.Background(), "o", "app", n, e.head, "COMMENT", "external review", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.runInbound(context.Background(), fmt.Sprintf("list:%d", e.acme.ID), e.acme.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.runInbound(context.Background(), fmt.Sprintf("pr:%d:%d", e.acme.ID, n), e.acme.ID, n); err != nil {
		t.Fatal(err)
	}
	var id int64
	e.srv.DB.QueryRow(`SELECT id FROM prs WHERE repo_id=? AND github_number=?`, e.acme.ID, n).Scan(&id)
	if id == 0 {
		t.Fatal("PR not imported")
	}
	var comments, reviews int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM comments WHERE pr_id=? AND github_id>0`, id).Scan(&comments)
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM pr_reviews WHERE pr_id=? AND github_id>0`, id).Scan(&reviews)
	if comments != 2 || reviews != 1 {
		t.Fatalf("discussion import: comments=%d reviews=%d", comments, reviews)
	}
	base := fmt.Sprintf("/api/prs/%d", id)
	if c := b.do("POST", base+"/comments", map[string]any{"body": "reader review comment"}, nil); c != 201 {
		t.Fatalf("reader comment: %d", c)
	}
	drainAll(t, e.srv)
	cs := e.gh.IssueComments()
	if len(cs) != 2 || cs[1]["user"].(map[string]any)["login"] != "alice" {
		t.Fatal("reader comment not copied as its author")
	}
	if c := b.do("PATCH", base, map[string]any{"title": "reader cannot edit"}, nil); c != 403 {
		t.Fatalf("reader PR mutation: %d", c)
	}
	if c := b.do("POST", base+"/publish", nil, nil); c != 403 {
		t.Fatalf("reader publish: %d", c)
	}
	if c := b.do("POST", base+"/merge", map[string]any{}, nil); c != 403 {
		t.Fatalf("reader merge: %d", c)
	}
}

func proxySQL(t *testing.T, e *wenv, query string, args ...any) {
	t.Helper()
	if _, err := e.srv.DB.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}
