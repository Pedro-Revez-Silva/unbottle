package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Regressions from the independent review of the tenant layer (2026-10-23, report in
// security/review-implementation). Each TestReviewRegression* keeps the reviewer's scenario
// and assertions; the legacy-account case follows the chosen resolution (an explicit,
// verified claim) instead of a plain link.

func reviewSource(t *testing.T, root, marker string) string {
	t.Helper()
	dir := filepath.Join(root, marker)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(dir, "b.go"), []byte("package b\n"), 0o644)
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-qm", "base")
	run(t, dir, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(dir, "b.go"), []byte("package b\nvar "+marker+" = 2\n"), 0o644)
	run(t, dir, "git", "commit", "-qam", "feature")
	return dir
}

func reviewPR(t *testing.T, c client, repo string) PR {
	t.Helper()
	var p PR
	if code := c.do("POST", "/api/prs", map[string]any{"repo": repo, "title": "Synthetic review", "baseRef": "main", "headRef": "feat"}, &p); code != 201 {
		t.Fatalf("create: %d", code)
	}
	if code := c.do("GET", fmt.Sprintf("/api/prs/%d", p.ID), nil, &p); code != 200 {
		t.Fatalf("read: %d", code)
	}
	return p
}

// F1: same-named repositories in different tenants never share cached source.
func TestReviewRegressionTenantDiffCache(t *testing.T) {
	e := newWorkOSEnv(t)
	_, a := e.person("user_a", orgAcme, "alice")
	_, b := e.person("user_b", orgBeta, "bob")
	other := reviewSource(t, e.tmp, "betaOnly")
	if _, err := e.srv.DB.Exec(`UPDATE repos SET name='app',source=? WHERE id=?`, other, e.beta.ID); err != nil {
		t.Fatal(err)
	}
	pa := reviewPR(t, a, "app")
	pb := reviewPR(t, b, "app")
	var prime map[string]any
	if code := a.do("GET", fmt.Sprintf("/api/prs/%d/diff?lines=1", pa.ID), nil, &prime); code != 200 {
		t.Fatalf("prime: %d", code)
	}
	rb, _ := e.srv.loadRepo(context.Background(), "id=?", e.beta.ID)
	m, _ := e.srv.mirror(rb)
	if m.HasCommit(context.Background(), pa.HeadSHA) {
		t.Fatal("invalid setup: A's commit is in B")
	}
	if code := b.do("GET", fmt.Sprintf("/api/prs/%d", pa.ID), nil, nil); code != 404 {
		t.Fatalf("A must be hidden from B, got %d", code)
	}
	var got map[string]any
	code := b.do("GET", fmt.Sprintf("/api/prs/%d/diff?lines=1&from=%s&to=%s", pb.ID, pa.MergeBase, pa.HeadSHA), nil, &got)
	data, _ := json.Marshal(got)
	if code == 200 && strings.Contains(string(data), "var secret = 1") {
		t.Fatalf("tenant B received cached tenant A lines (A commit absent from B mirror), status=%d", code)
	}
	if code != 404 {
		t.Fatalf("a revision that isn't in B's repository: %d, want 404", code)
	}
	// The same through hunks (content-addressed IDs from A's diff).
	var hunk string
	for _, f := range prime["files"].([]any) {
		for _, h := range f.(map[string]any)["hunks"].([]any) {
			hunk = h.(map[string]any)["id"].(string)
		}
	}
	var lines map[string]any
	code = b.do("GET", fmt.Sprintf("/api/prs/%d/hunks?ids=%s&from=%s&to=%s", pb.ID, hunk, pa.MergeBase, pa.HeadSHA), nil, &lines)
	data, _ = json.Marshal(lines)
	if code == 200 && strings.Contains(string(data), "secret") {
		t.Fatalf("tenant B received tenant A hunks: %s", data)
	}
}

// F1 (checks cache): GitHub check results are cached per repository identity, not name.
func TestReviewRegressionTenantChecksCache(t *testing.T) {
	e := newWorkOSEnv(t)
	_, a := e.person("user_a", orgAcme, "alice")
	_, b := e.person("user_b", orgBeta, "bob")
	if _, err := e.srv.DB.Exec(`UPDATE repos SET name='app' WHERE id=?`, e.beta.ID); err != nil {
		t.Fatal(err)
	}
	pa := reviewPR(t, a, "app")
	pb := reviewPR(t, b, "app")
	if pa.HeadSHA != pb.HeadSHA {
		t.Fatal("invalid setup: the two repositories should share the head commit")
	}
	a.do("GET", fmt.Sprintf("/api/prs/%d/status", pa.ID), nil, nil)
	b.do("GET", fmt.Sprintf("/api/prs/%d/status", pb.ID), nil, nil)
	if n := e.gh.Called("GET /repos/o/svc/commits/" + pb.HeadSHA + "/check-runs"); n != 1 {
		t.Fatalf("beta's checks were served from acme's cache (beta fetches: %d)", n)
	}
}

// F2: a repository from before tenancy whose name looks like a generated mirror name, and a
// new repository, never share a mirror.
func TestReviewRegressionAdoptedMirrorCollision(t *testing.T) {
	e := newWorkOSEnv(t)
	_, a := e.person("user_a", orgAcme, "alice")
	_, b := e.person("user_b", orgBeta, "bob")
	other := reviewSource(t, e.tmp, "betaPrivate")
	// Migration preserves the old repository name as mirror; adoption only changes tenant_id.
	// Thus a legacy repository called t4--app adopted into beta has this exact persisted row.
	legacyName := fmt.Sprintf("t%d--app", e.acme.TenantID)
	if _, err := e.srv.DB.Exec(`UPDATE repos SET name=?,mirror=?,source=? WHERE id=?`, legacyName, legacyName, other, e.beta.ID); err != nil {
		t.Fatal(err)
	}
	_ = reviewPR(t, b, legacyName) // warms the migrated mirror
	pa := reviewPR(t, a, "app")
	var got map[string]any
	code := a.do("GET", fmt.Sprintf("/api/prs/%d/diff?lines=1", pa.ID), nil, &got)
	data, _ := json.Marshal(got)
	if code == 200 && strings.Contains(string(data), "betaPrivate") {
		t.Fatalf("tenant A's app reads tenant B's adopted mirror (mirror=%s), status=%d", legacyName, code)
	}
	// Every repository's storage is distinct and enforced by the database.
	if _, err := e.srv.DB.Exec(`UPDATE repos SET mirror=(SELECT mirror FROM repos WHERE id=?) WHERE id=?`, e.beta.ID, e.acme.ID); err == nil {
		t.Fatal("two repositories can be given the same mirror")
	}
}

// F5: a person from GitHub sign-in moves into WorkOS by proving both identities and
// confirming; the old account keeps its ID, history, drafts and queued work.
func TestReviewRegressionLegacyGitHubLink(t *testing.T) {
	e := newWorkOSEnv(t)
	// Use the numeric identity verified by the fixture's normal /user endpoint.
	gc, _ := gh.NewWithToken("tok-legacy", e.srv.Auth.APIURL)
	u, err := gc.Me(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.srv.DB.Exec(`INSERT INTO users(github_id,login) VALUES(?,?)`, u.ID, u.Login)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := res.LastInsertId()
	e.srv.DB.Exec(`INSERT INTO tenant_members(tenant_id,user_id) VALUES(2,?)`, old)
	// History from before WorkOS: a published comment, a private draft and queued work, in a
	// repository adopted into acme.
	pr := e.addPRRow(e.acme, "Legacy PR", "legacy", old)
	e.srv.DB.Exec(`INSERT INTO comments(pr_id, author, author_id, body) VALUES(?, 'legacy', ?, 'legacy published')`, pr, old)
	e.srv.DB.Exec(`INSERT INTO comments(pr_id, author, author_id, body, file_path, line, pending) VALUES(?, 'legacy', ?, 'legacy draft', 'a.go', 3, 1)`, pr, old)
	e.srv.DB.Exec(`INSERT INTO sync_jobs(kind, pr_id, entity, actor, actor_id, actor_github_id, tenant_id, state, block_reason) VALUES('comment.create', ?, 'comment:1', 'legacy', ?, ?, ?, 'blocked', 'auth')`,
		pr, old, u.ID, e.acme.TenantID)
	compatTok, _ := e.srv.Auth.CreateAPIToken(context.Background(), old, auth.TenantGitHub, "old CLI")

	e.member("user_migrating", orgAcme, "member")
	b := e.newBrowser()
	if r := b.signIn("user_migrating", "?tenant=acme"); r.StatusCode != 302 {
		t.Fatal(r.StatusCode)
	}
	// Linking the same, verified GitHub account offers the claim (not a silent merge).
	var out struct{ URL string }
	if code := b.do("POST", "/api/me/github/link", map[string]string{"returnTo": "/"}, &out); code != 200 {
		t.Fatalf("start link: %d", code)
	}
	st, _ := url.Parse(out.URL)
	resp, err := b.c.Get(e.ts.URL + "/auth/callback?code=code-legacy&state=" + url.QueryEscape(st.Query().Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	flow := between(string(page), `name="flow" value="`, `"`)
	if resp.StatusCode != 200 || flow == "" || !strings.Contains(string(page), "existing Unbottle account") {
		t.Fatalf("normal WorkOS link for existing compatibility GitHub account failed: %d (legacy account id %d retained by migration)", resp.StatusCode, old)
	}
	// The confirmation only works in this browser and session.
	if r, _ := e.newBrowser().c.PostForm(e.ts.URL+"/auth/github/claim", url.Values{"flow": {flow}}); r.StatusCode != 400 {
		t.Fatalf("claim from another browser: %d", r.StatusCode)
	}
	// (The refused attempt consumed that flow; start again.)
	b.do("POST", "/api/me/github/link", map[string]string{"returnTo": "/"}, &out)
	st, _ = url.Parse(out.URL)
	resp, _ = b.c.Get(e.ts.URL + "/auth/callback?code=code-legacy&state=" + url.QueryEscape(st.Query().Get("state")))
	page, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	resp, err = b.c.PostForm(e.ts.URL+"/auth/github/claim", url.Values{"flow": {between(string(page), `name="flow" value="`, `"`)}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatalf("claim: %d", resp.StatusCode)
	}
	b.refreshCSRF()
	var me map[string]any
	if b.do("GET", "/api/me", nil, &me) != 200 || int64(me["userId"].(float64)) != old || me["githubLink"].(map[string]any)["linked"] != true {
		t.Fatalf("session after claim isn't the old account: %v", me)
	}
	var cs []Comment
	b.do("GET", fmt.Sprintf("/api/prs/%d/comments", pr), nil, &cs)
	bodies := ""
	for _, c := range cs {
		bodies += c.Body + "|"
	}
	if !strings.Contains(bodies, "legacy published") || !strings.Contains(bodies, "legacy draft") {
		t.Fatalf("claimed account lost its history or drafts: %s", bodies)
	}
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM sync_jobs WHERE actor_id=?`, old).Scan(&state)
	if state != "queued" {
		t.Fatalf("queued work of the claimed account wasn't resumed: %s", state)
	}
	var newStatus string
	e.srv.DB.QueryRow(`SELECT status FROM users WHERE workos_user_id IS NULL AND id<>? AND email LIKE 'migrating%'`, old).Scan(&newStatus)
	if newStatus != "merged" {
		t.Fatalf("the interim WorkOS account wasn't retired: %q", newStatus)
	}
	if (client{t, e.ts.URL, compatTok}).do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("the old account's GitHub sign-in token still works")
	}
	var audited int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action='account.claimed'`).Scan(&audited)
	if audited != 1 {
		t.Fatal("claim not audited")
	}
	// An account already tied to a WorkOS user can't be claimed by someone else.
	e.member("user_mallory", orgAcme, "member")
	mal := e.newBrowser()
	mal.signIn("user_mallory", "?tenant=acme")
	if code := mal.linkGitHub("legacy"); code != 409 {
		t.Fatalf("claimed account offered to another WorkOS user: %d", code)
	}
}

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	s = s[i+len(start):]
	if j := strings.Index(s, end); j >= 0 {
		return s[:j]
	}
	return ""
}

// addPRRow inserts a PR directly (history from before WorkOS).
func (e *wenv) addPRRow(repo Repo, title, author string, authorID int64) int64 {
	res, err := e.srv.DB.Exec(`INSERT INTO prs(repo_id, title, author, author_id, base_ref, head_ref, head_sha, merge_base) VALUES(?,?,?,?, 'main', 'feat', ?, ?)`,
		repo.ID, title, author, authorID, e.head, run(e.t, e.src, "git", "rev-parse", "main"))
	if err != nil {
		e.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

type reviewDelayedMembership struct {
	auth.WorkOS
	once             atomic.Bool
	started, release chan struct{}
}

func (w *reviewDelayedMembership) Membership(ctx context.Context, u, o string) (*auth.Membership, error) {
	m, err := w.WorkOS.Membership(ctx, u, o)
	if w.once.CompareAndSwap(false, true) {
		close(w.started)
		<-w.release
	}
	return m, err
}

// F3: a membership read that started before a signed revocation can't undo it, and no
// outgoing work runs after it.
func TestReviewRegressionDelayedMembershipAfterRevocation(t *testing.T) {
	e := newWorkOSEnv(t)
	_, a := e.person("user_race", orgAcme, "alice")
	p := reviewPR(t, a, "app")
	n := e.gh.AddPR("feat", "main", e.head, "alice")
	e.srv.DB.Exec(`UPDATE prs SET github_number=? WHERE id=?`, n, p.ID)
	if code := a.do("POST", fmt.Sprintf("/api/prs/%d/comments", p.ID), map[string]string{"body": "benign queued comment"}, nil); code != 201 {
		t.Fatal(code)
	}
	var me struct {
		UserID int64 `json:"userId"`
	}
	if a.do("GET", "/api/me", nil, &me) != 200 {
		t.Fatal("me")
	}
	w := &reviewDelayedMembership{WorkOS: e.srv.Auth.WorkOS, started: make(chan struct{}), release: make(chan struct{})}
	e.srv.Auth.WorkOS = w
	e.advance(6 * time.Minute)
	done := make(chan error, 1)
	go func() {
		_, err := e.srv.Auth.ActorIdentity(context.Background(), me.UserID, e.acme.TenantID)
		done <- err
	}()
	select {
	case <-w.started:
	case <-time.After(3 * time.Second):
		t.Fatal("read did not start")
	}
	e.wo.SetMembership("user_race", orgAcme, "inactive", "member")
	if code := e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret); code != 200 {
		t.Fatal(code)
	}
	var before string
	e.srv.DB.QueryRow(`SELECT status FROM tenant_members WHERE user_id=? AND tenant_id=?`, me.UserID, e.acme.TenantID).Scan(&before)
	close(w.release)
	err := <-done
	var after string
	e.srv.DB.QueryRow(`SELECT status FROM tenant_members WHERE user_id=? AND tenant_id=?`, me.UserID, e.acme.TenantID).Scan(&after)
	if before != "inactive" {
		t.Fatalf("invalid setup: webhook state=%s", before)
	}
	if _, runErr := e.srv.DrainSync(context.Background()); runErr != nil {
		t.Fatal(runErr)
	}
	writes := len(e.gh.IssueComments())
	if !errors.Is(err, auth.ErrNotMember) || after != "inactive" || writes != 0 {
		t.Fatalf("old active response reversed signed revocation: before=%s after=%s ActorIdentity error=%v outgoing synthetic comments=%d", before, after, err, writes)
	}
	// Only a genuinely later activation restores access, through an authoritative read when
	// the person signs in again.
	e.srv.Auth.WorkOS = w.WorkOS
	e.wo.SetMembership("user_race", orgAcme, "active", "member")
	if code := e.newBrowser().signIn("user_race", "?tenant=acme").StatusCode; code != 302 {
		t.Fatalf("sign-in after a later activation: %d", code)
	}
	if _, err := e.srv.Auth.ActorIdentity(context.Background(), me.UserID, e.acme.TenantID); err != nil {
		t.Fatalf("a later activation in WorkOS isn't honoured: %v", err)
	}
}

// F3, other paths: the background reconciler and a sign-in in progress can't undo a
// revocation with a read that started before it.
func TestStaleMembershipReadsLoseOnEveryPath(t *testing.T) {
	for _, path := range []string{"reconciler", "sign-in"} {
		t.Run(path, func(t *testing.T) {
			e := newWorkOSEnv(t)
			_, tok := e.person("user_race", orgAcme, "alice")
			uid := userIDByWorkOS(t, e, "user_race")
			w := &reviewDelayedMembership{WorkOS: e.srv.Auth.WorkOS, started: make(chan struct{}), release: make(chan struct{})}
			e.srv.Auth.WorkOS = w
			e.advance(6 * time.Minute)
			done := make(chan int, 1)
			b := e.newBrowser()
			go func() {
				if path == "reconciler" {
					e.srv.Auth.ReconcileOnce(context.Background())
					done <- 0
					return
				}
				done <- b.signIn("user_race", "?tenant=acme").StatusCode
			}()
			select {
			case <-w.started:
			case <-time.After(3 * time.Second):
				t.Fatal("read did not start")
			}
			e.wo.SetMembership("user_race", orgAcme, "inactive", "member")
			if code := e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret); code != 200 {
				t.Fatal(code)
			}
			close(w.release)
			code := <-done
			var status string
			e.srv.DB.QueryRow(`SELECT status FROM tenant_members WHERE user_id=? AND tenant_id=?`, uid, e.acme.TenantID).Scan(&status)
			if status != "inactive" || tok.do("GET", "/api/me", nil, nil) != 401 {
				t.Fatalf("stale read reversed the revocation: status=%s", status)
			}
			if path == "sign-in" && (code == 302 || b.do("GET", "/api/me", nil, nil) == 200) {
				t.Fatalf("sign-in completed after the revocation: %d", code)
			}
		})
	}
}

// F4: authenticated company data is never cacheable, whatever the endpoint or outcome.
func TestReviewRegressionAuthenticatedHunksNoStore(t *testing.T) {
	e := newWorkOSEnv(t)
	_, a := e.person("user_a", orgAcme, "alice")
	p := reviewPR(t, a, "app")
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/prs/%d/hunks?ids=unused", e.ts.URL, p.ID), nil)
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("authenticated company source response overrides no-store: %q", resp.Header.Get("Cache-Control"))
	}
	if code := uploadImage(t, a, p.ID, "shot.png", pngBytes, "image/png"); code != 201 {
		t.Fatal(code)
	}
	var mid int64
	e.srv.DB.QueryRow(`SELECT id FROM media WHERE pr_id=?`, p.ID).Scan(&mid)
	for _, path := range []string{
		fmt.Sprintf("/api/prs/%d", p.ID), fmt.Sprintf("/api/prs/%d/diff", p.ID), fmt.Sprintf("/api/prs/%d/context?file=a.go&sha=%s&start=1&end=3", p.ID, p.HeadSHA),
		fmt.Sprintf("/api/prs/%d/comments", p.ID), fmt.Sprintf("/media/%d/file", mid), "/api/prs/999999", "/api/me", "/api/repos",
	} {
		req, _ := http.NewRequest("GET", e.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+a.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
			t.Errorf("%s (%d): Cache-Control %q", path, resp.StatusCode, resp.Header.Get("Cache-Control"))
		}
	}
}

// F6: content written on GitHub belongs to the local account that linked that (verified,
// numeric) GitHub account, including when the link comes after the import.
func TestReviewRegressionImportedCommentKeepsOwner(t *testing.T) {
	e := newWorkOSEnv(t)
	_, a := e.person("user_a", orgAcme, "alice")
	p := reviewPR(t, a, "app")
	n := e.gh.AddPR("feat", "main", e.head, "alice")
	if _, err := e.srv.DB.Exec(`UPDATE prs SET github_number=? WHERE id=?`, n, p.ID); err != nil {
		t.Fatal(err)
	}
	gc, _ := gh.NewWithToken("tok-alice", e.srv.Auth.APIURL)
	remote, err := gc.IssueComment(context.Background(), "o", "app", n, "inert comment created on GitHub")
	if err != nil {
		t.Fatal(err)
	}
	if code := a.do("POST", fmt.Sprintf("/api/prs/%d/sync-comments", p.ID), nil, nil); code != 200 {
		t.Fatal(code)
	}
	var cid, aid int64
	if err := e.srv.DB.QueryRow(`SELECT id,author_id FROM comments WHERE pr_id=? AND github_id=?`, p.ID, remote.ID).Scan(&cid, &aid); err != nil {
		t.Fatal(err)
	}
	code := a.do("PATCH", fmt.Sprintf("/api/comments/%d", cid), map[string]string{"body": "benign edited text"}, nil)
	if code != 204 {
		t.Fatalf("GitHub comment's verified linked author cannot edit their imported comment: status=%d imported author_id=%d", code, aid)
	}

	// Someone else (a reader of the same repository) can't edit it.
	_, carl := e.person("user_carl", orgAcme, "carl")
	if code := carl.do("PATCH", fmt.Sprintf("/api/comments/%d", cid), map[string]string{"body": "not mine"}, nil); code != 403 {
		t.Fatalf("another member edited an imported comment: %d", code)
	}
	// A comment by a GitHub user nobody has linked yet stays unowned; linking later binds it
	// by numeric ID (never by login).
	gd, _ := gh.NewWithToken("tok-dora", e.srv.Auth.APIURL)
	dremote, err := gd.IssueComment(context.Background(), "o", "app", n, "dora wrote this on GitHub")
	if err != nil {
		t.Fatal(err)
	}
	a.do("POST", fmt.Sprintf("/api/prs/%d/sync-comments", p.ID), nil, nil)
	var did, downer, dgh int64
	e.srv.DB.QueryRow(`SELECT id, author_id, author_github_id FROM comments WHERE pr_id=? AND github_id=?`, p.ID, dremote.ID).Scan(&did, &downer, &dgh)
	if downer != 0 || dgh == 0 {
		t.Fatalf("unlinked GitHub author: owner %d, recorded GitHub id %d", downer, dgh)
	}
	// A local account named like her GitHub login, linked to a different GitHub account,
	// doesn't get it.
	e.srv.DB.Exec(`UPDATE users SET login='dora' WHERE id=?`, userIDByWorkOS(t, e, "user_carl"))
	a.do("POST", fmt.Sprintf("/api/prs/%d/sync-comments", p.ID), nil, nil)
	e.srv.DB.QueryRow(`SELECT author_id FROM comments WHERE id=?`, did).Scan(&downer)
	if downer != 0 {
		t.Fatal("imported comment bound by login")
	}
	_, dora := e.person("user_dora", orgAcme, "dora")
	e.srv.DB.QueryRow(`SELECT author_id FROM comments WHERE id=?`, did).Scan(&downer)
	if downer != userIDByWorkOS(t, e, "user_dora") || dora.do("PATCH", fmt.Sprintf("/api/comments/%d", did), map[string]string{"body": "dora edits"}, nil) != 204 {
		t.Fatalf("comment not bound to its author after she linked GitHub: owner %d", downer)
	}
}

// Repository lifecycle: GitHub's immutable repository ID, not owner/name, identifies the
// repository. A path that later resolves to another repository authorizes nothing and
// syncs nothing; a same-ID rename is followed.
func TestGitHubRepositoryIdentity(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	var pr PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "Retained", "headRef": "feat", "publish": true}, &pr); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, e.srv)
	alice.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	path := fmt.Sprintf("/api/prs/%d", pr.ID)

	// Same ID under a new name: followed, access continues.
	e.gh.RenameRepo("o/app", "o/app-renamed")
	e.srv.perms.drop(0, 0)
	if code := alice.do("GET", path, nil, nil); code != 200 {
		t.Fatalf("same-ID rename: %d", code)
	}
	r, _ := e.srv.loadRepo(context.Background(), "id=?", e.acme.ID)
	if r.GitHubRepo != "app-renamed" || r.IdentityConflict != "" {
		t.Fatalf("rename not recorded: %+v", r)
	}

	// The path now resolves to a different repository, which alice can read: the retained
	// data stays denied, nothing is pulled or sent, and the conflict is recorded.
	e.gh.ReplaceRepo("o/app-renamed", 42424242)
	e.gh.SetPermission("o/app-renamed", "alice", "pull")
	e.srv.perms.drop(0, 0)
	e.srv.repoChecked.Delete(e.acme.ID)
	e.gh.SetDown(true)
	if code := alice.do("POST", path+"/comments", map[string]any{"body": "queued before the swap was noticed"}, nil); code != 201 {
		t.Fatalf("comment within the outage lease: %d", code)
	}
	e.gh.SetDown(false)
	e.srv.ghOK()
	if code := alice.do("GET", path, nil, nil); code != 404 {
		t.Fatalf("retained data authorized by a replacement repository: %d", code)
	}
	var repos []Repo
	alice.do("GET", "/api/repos", nil, &repos)
	if len(repos) != 0 {
		t.Fatalf("conflicting repository listed: %+v", repos)
	}
	r, _ = e.srv.loadRepo(context.Background(), "id=?", e.acme.ID)
	if r.IdentityConflict == "" {
		t.Fatal("conflict not recorded")
	}
	before := len(e.gh.IssueComments())
	pulls := e.gh.Called("GET /repos/o/app-renamed/pulls")
	drainBlocked(t, e.srv)
	e.srv.runInbound(context.Background(), fmt.Sprintf("pr:%d:%d", e.acme.ID, pr.GitHubNumber), e.acme.ID, pr.GitHubNumber)
	e.srv.runInbound(context.Background(), fmt.Sprintf("list:%d", e.acme.ID), e.acme.ID, 0)
	if err := e.srv.fetch(context.Background(), r); !errors.Is(err, errRepoIdentity) {
		t.Fatalf("fetch from a replaced path: %v", err)
	}
	if len(e.gh.IssueComments()) != before || e.gh.Called("GET /repos/o/app-renamed/pulls") != pulls {
		t.Fatal("work sent to or pulled from the replacement repository")
	}
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM sync_jobs WHERE kind='comment.create' ORDER BY id DESC LIMIT 1`).Scan(&state)
	if state != "blocked" {
		t.Fatalf("queued comment after the swap: %s", state)
	}
	var audited int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action IN ('repo.renamed','repo.identity_conflict')`).Scan(&audited)
	if audited != 2 {
		t.Fatalf("rename and conflict not audited: %d", audited)
	}
	// Webhooks are matched by repository ID: the replacement's deliveries don't reach it.
	if _, err := e.srv.loadRepo(context.Background(), "github_repo_id=? AND github_repo_id>0 AND identity_conflict=''", int64(42424242)); err == nil {
		t.Fatal("replacement repository matched")
	}
	// A repository whose GitHub identity was never recorded (data from before) is denied.
	e.srv.DB.Exec(`UPDATE repos SET identity_conflict='', github_repo_id=0 WHERE id=?`, e.acme.ID)
	e.srv.perms.drop(0, 0)
	if code := alice.do("GET", path, nil, nil); code != 404 {
		t.Fatalf("unbound repository authorized by owner/name: %d", code)
	}
	_ = ghfake.RepoID
}

// F7 (server side): when a browser signs in again or switches workspace, its previous
// session ends at once, and an event stream opened with it is told so.
func TestReplacedSessionSignsOutItsStream(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("user_dana", orgBeta, "member")
	dana, _ := e.person("user_dana", orgAcme, "dana")
	e.srv.Events.Recheck = 50 * time.Millisecond
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/events", nil)
	resp, err := dana.c.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %d", err, resp.StatusCode)
	}
	defer resp.Body.Close()
	got := make(chan string, 4)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				got <- string(buf[:n])
			}
			if err != nil {
				close(got)
				return
			}
		}
	}()
	old := dana.c.Jar.Cookies(mustURL(e.ts.URL))
	if code := dana.do("POST", "/api/me/tenant", map[string]string{"tenant": "beta"}, nil); code != 204 {
		t.Fatalf("switch: %d", code)
	}
	deadline := time.After(3 * time.Second)
	for seen := ""; !strings.Contains(seen, "event: signed-out"); {
		select {
		case s, ok := <-got:
			if !ok {
				t.Fatalf("stream closed without signed-out: %q", seen)
			}
			seen += s
		case <-deadline:
			t.Fatalf("stream of the replaced session wasn't signed out: %q", seen)
		}
	}
	stale := e.newBrowser()
	stale.c.Jar.SetCookies(mustURL(e.ts.URL), old)
	if stale.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("the replaced session still works")
	}
	// Signing in again in the same browser (e.g. as someone else) also ends the old session.
	before := dana.c.Jar.Cookies(mustURL(e.ts.URL))
	dana.signIn("user_dana", "?tenant=acme")
	again := e.newBrowser()
	again.c.Jar.SetCookies(mustURL(e.ts.URL), before)
	if again.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatal("a new sign-in left the browser's previous session valid")
	}
}
