package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// personAs signs a WorkOS user in with a workspace role, optionally linking GitHub.
func (e *wenv) personAs(user, org, role, login string) (*browser, client) {
	e.t.Helper()
	e.member(user, org, role)
	b := e.newBrowser()
	if resp := b.signIn(user, "?tenant=acme"); resp.StatusCode != 302 {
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

func (e *wenv) uid(wid string) int64 { return userIDByWorkOS(e.t, e, wid) }

func audited(t *testing.T, srv *Server, action string) int {
	t.Helper()
	var n int
	srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action=?`, action).Scan(&n)
	return n
}

type accessView struct {
	Authority    string      `json:"authority"`
	Transport    string      `json:"transport"`
	Permission   string      `json:"permission"`
	CanAdmin     bool        `json:"canAdmin"`
	Grants       []grantInfo `json:"grants"`
	ActiveAdmins int         `json:"activeAdmins"`
}

// toLocal moves acme's "app" to Unbottle permissions as alice (GitHub admin).
func toLocal(t *testing.T, alice client) {
	t.Helper()
	if code := alice.do("PUT", "/api/repos/app/access/authority", map[string]string{"authority": "local", "confirm": "app"}, nil); code != 204 {
		t.Fatalf("switch to local authority: %d", code)
	}
}

// GitHub permissions stay the default. Moving a repository to Unbottle permissions needs
// the caller's current (GitHub) admin permission and a typed confirmation, and makes them
// the first local administrator atomically. Only administrators manage grants, only for
// active members of the workspace; nobody escalates themselves; the last administrator
// stays; a WorkOS admin role sees no content and can't appoint itself.
func TestRepositoryAuthorityTransitionAndGrants(t *testing.T) {
	e := newWorkOSEnv(t)
	e.gh.SetPermission("o/app", "alice", "admin")
	_, alice := e.person("user_alice", orgAcme, "alice")
	_, bob := e.person("user_bob", orgAcme, "bob")
	_, carol := e.person("user_carol", orgAcme, "") // no GitHub account
	_, wadmin := e.personAs("user_wadmin", orgAcme, "admin", "")
	_, outsider := e.person("user_out", orgBeta, "out")
	carolID, bobID, aliceID, wadminID, outID := e.uid("user_carol"), e.uid("user_bob"), e.uid("user_alice"), e.uid("user_wadmin"), e.uid("user_out")

	// Defaults: GitHub permissions, user transport; access follows each person's GitHub.
	var v accessView
	if code := bob.do("GET", "/api/repos/app/access", nil, &v); code != 200 || v.Authority != "github" || v.Transport != "user" || v.Permission != "write" || v.CanAdmin || v.Grants != nil {
		t.Fatalf("default access view for a GitHub writer: %d %+v", code, v)
	}
	for _, c := range []client{carol, wadmin, outsider} {
		if code := c.do("GET", "/api/repos/app/access", nil, nil); code != 404 {
			t.Fatalf("repository visible without GitHub permission (or from another workspace): %d", code)
		}
	}
	// A writer, the workspace admin and an outsider can't switch it or grant anything.
	if code := bob.do("PUT", "/api/repos/app/access/authority", map[string]string{"authority": "local", "confirm": "app"}, nil); code != 403 {
		t.Fatalf("writer switched authority: %d", code)
	}
	if code := wadmin.do("PUT", "/api/repos/app/access/authority", map[string]string{"authority": "local", "confirm": "app"}, nil); code != 404 {
		t.Fatalf("workspace admin reached a GitHub-permission repository: %d", code)
	}
	if code := wadmin.do("POST", "/api/admin/repos/app/recover-admin", map[string]any{"userId": wadminID, "confirm": "app"}, nil); code != 409 && code != 403 {
		t.Fatalf("workspace admin appointed itself on a GitHub-permission repository: %d", code)
	}
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "read"}, nil); code != 409 {
		t.Fatalf("local grant on a GitHub-permission repository: %d", code)
	}
	// Confirmation is required.
	if code := alice.do("PUT", "/api/repos/app/access/authority", map[string]string{"authority": "local"}, nil); code != 400 {
		t.Fatalf("switch without confirmation: %d", code)
	}
	toLocal(t, alice)
	if audited(t, e.srv, "repo.authority_changed") != 1 {
		t.Fatal("authority change not audited")
	}
	if code := alice.do("GET", "/api/repos/app/access", nil, &v); code != 200 || v.Authority != "local" || !v.CanAdmin || v.ActiveAdmins != 1 || len(v.Grants) != 1 || v.Grants[0].UserID != aliceID {
		t.Fatalf("after switch: %d %+v", code, v)
	}
	// GitHub permission no longer applies: bob's GitHub write access shows nothing.
	if code := bob.do("GET", "/api/repos/app/access", nil, nil); code != 404 {
		t.Fatalf("GitHub permission still applies after switching to local: %d", code)
	}
	// Grants go to active members of this workspace only.
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", outID), map[string]string{"permission": "read"}, nil); code != 422 {
		t.Fatalf("grant to another workspace's user: %d", code)
	}
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "owner"}, nil); code != 400 {
		t.Fatalf("invalid permission accepted: %d", code)
	}
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "write"}, nil); code != 204 {
		t.Fatalf("grant write: %d", code)
	}
	// A member without GitHub now reads and writes it; a writer can't escalate.
	var repos []Repo
	if carol.do("GET", "/api/repos", nil, &repos); len(repos) != 1 || repos[0].Name != "app" {
		t.Fatalf("granted member's repositories: %+v", repos)
	}
	if code := carol.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "admin"}, nil); code != 403 {
		t.Fatalf("writer escalated themselves: %d", code)
	}
	if code := carol.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "bot", "confirm": "app"}, nil); code != 403 {
		t.Fatalf("writer chose the transport: %d", code)
	}
	// The last administrator can't leave or be demoted.
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", aliceID), map[string]string{"permission": "write"}, nil); code != 409 {
		t.Fatalf("last admin demoted: %d", code)
	}
	if code := alice.do("DELETE", fmt.Sprintf("/api/repos/app/access/grants/%d", aliceID), nil, nil); code != 409 {
		t.Fatalf("last admin removed: %d", code)
	}
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", bobID), map[string]string{"permission": "admin"}, nil); code != 204 {
		t.Fatalf("second admin: %d", code)
	}
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", aliceID), map[string]string{"permission": "read"}, nil); code != 204 {
		t.Fatalf("demote with another admin present: %d", code)
	}
	// Revocation takes effect at once (no cache), and is audited.
	if code := bob.do("DELETE", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), nil, nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	if code := carol.do("GET", "/api/repos/app/access", nil, nil); code != 404 {
		t.Fatalf("revoked member still reads the repository: %d", code)
	}
	if audited(t, e.srv, "grant.local_set") < 3 || audited(t, e.srv, "grant.local_revoked") != 1 {
		t.Fatal("grant changes not audited")
	}

	// Inventory for workspace admins: settings, no content; recovery only when no active
	// administrator is left, never for themselves.
	if code := carol.do("GET", "/api/admin/repos", nil, nil); code != 403 {
		t.Fatalf("inventory for a non-admin: %d", code)
	}
	var inv struct {
		Repos []map[string]any `json:"repos"`
	}
	if code := wadmin.do("GET", "/api/admin/repos", nil, &inv); code != 200 || len(inv.Repos) != 1 || inv.Repos[0]["activeAdmins"] != float64(1) {
		t.Fatalf("inventory: %d %+v", code, inv)
	}
	if code := wadmin.do("GET", "/api/prs?repo=app", nil, nil); code == 200 {
		var prs []PR
		wadmin.do("GET", "/api/prs?repo=app", nil, &prs)
		if len(prs) != 0 {
			t.Fatal("workspace admin role reads repository content")
		}
	}
	if code := wadmin.do("POST", "/api/admin/repos/app/recover-admin", map[string]any{"userId": carolID, "confirm": "app"}, nil); code != 409 {
		t.Fatalf("recovery while an admin remains: %d", code)
	}
	e.srv.DB.Exec(`UPDATE tenant_members SET status='inactive' WHERE user_id=?`, bobID)
	if code := wadmin.do("POST", "/api/admin/repos/app/recover-admin", map[string]any{"userId": wadminID, "confirm": "app"}, nil); code != 403 {
		t.Fatalf("workspace admin appointed itself: %d", code)
	}
	if code := wadmin.do("POST", "/api/admin/repos/app/recover-admin", map[string]any{"userId": carolID, "confirm": "app"}, nil); code != 204 {
		t.Fatalf("recovery: %d", code)
	}
	if code := carol.do("GET", "/api/repos/app/access", nil, &v); code != 200 || !v.CanAdmin {
		t.Fatalf("recovered admin: %d %+v", code, v)
	}
	if audited(t, e.srv, "repo.admin_recovered") != 1 {
		t.Fatal("recovery not audited")
	}
	// Back to GitHub permissions: local grants end.
	if code := carol.do("PUT", "/api/repos/app/access/authority", map[string]string{"authority": "github", "confirm": "app"}, nil); code != 204 {
		t.Fatalf("back to GitHub: %d", code)
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM repo_grants WHERE source='local'`).Scan(&n)
	if n != 0 || carol.do("GET", "/api/repos/app/access", nil, nil) != 404 {
		t.Fatalf("local grants survived the switch back (%d)", n)
	}
}

// Review state is the account's own, keyed by local user ID: two members without GitHub
// don't share it, and it survives disconnecting GitHub; someone who later links the same
// GitHub login doesn't inherit it.
func TestReviewStateIsPerLocalUser(t *testing.T) {
	e := newWorkOSEnv(t)
	e.gh.SetPermission("o/app", "alice", "admin")
	aliceB, alice := e.person("user_alice", orgAcme, "alice")
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	toLocal(t, alice)
	for _, u := range []string{"user_carol", "user_dan"} {
		alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", e.uid(u)), map[string]string{"permission": "write"}, nil)
	}
	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat"}, &pr); code != 201 {
		t.Fatalf("PR by a member without GitHub: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	if code := carol.do("PUT", base+"/viewed", map[string]any{"hunks": []string{"h1"}, "viewed": true}, nil); code != 204 {
		t.Fatalf("viewed: %d", code)
	}
	if code := alice.do("PUT", base+"/viewed", map[string]any{"hunks": []string{"h2"}, "viewed": true}, nil); code != 204 {
		t.Fatalf("viewed: %d", code)
	}
	alice.do("POST", base+"/reviewed", nil, nil)
	viewed := func(c client) []string {
		var w struct {
			Viewed []string `json:"viewed"`
		}
		c.do("GET", base+"/walkthrough", nil, &w)
		return w.Viewed
	}
	if fmt.Sprint(viewed(carol)) != "[h1]" || len(viewed(dan)) != 0 {
		t.Fatalf("viewed state shared between members without GitHub: carol %v dan %v", viewed(carol), viewed(dan))
	}
	var p PR
	if dan.do("GET", base, nil, &p); p.LastReviewed != "" {
		t.Fatal("another member's last review shown")
	}
	// Alice disconnects GitHub; her state stays hers. Mallory links the login "alice".
	aliceB.do("POST", "/api/me/github/disconnect", nil, nil)
	if fmt.Sprint(viewed(alice)) != "[h2]" {
		t.Fatalf("viewed state lost on disconnect: %v", viewed(alice))
	}
	_, mallory := e.person("user_mallory", orgAcme, "alice")
	alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", e.uid("user_mallory")), map[string]string{"permission": "read"}, nil)
	if v := viewed(mallory); len(v) != 0 {
		t.Fatalf("a reused GitHub login inherited another account's viewed state: %v", v)
	}
	if mallory.do("GET", base, nil, &p); p.LastReviewed != "" {
		t.Fatal("a reused GitHub login inherited another account's last review")
	}
	// Alice re-links a different GitHub account: her state stays with her account.
	if code := aliceB.linkGitHub("alice-new"); code != 302 {
		t.Fatalf("relink: %d", code)
	}
	if fmt.Sprint(viewed(alice)) != "[h2]" {
		t.Fatalf("viewed state lost on re-link: %v", viewed(alice))
	}
	if alice.do("GET", base, nil, &p); p.LastReviewed == "" {
		t.Fatal("last review lost on re-link")
	}
	var jobs int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM sync_jobs WHERE kind='viewed.set'`).Scan(&jobs)
	if jobs != 0 {
		t.Fatal("viewed state of an unpublished PR queued for GitHub")
	}
}

// A WorkOS member without GitHub reviews, through the bot, a repository whose access is
// local: the bot opens the PR and posts attributed copies; verdicts become COMMENT reviews
// stating the real verdict (a PR's author can't approve on GitHub, and the bot opened it);
// inbound pulls keep the local text, author and verdict; edits and deletes go through the
// bot that owns the copies. Defaults (user transport) are unchanged.
func TestBotTransportForMemberWithoutGitHub(t *testing.T) {
	e := newWorkOSEnv(t)
	e.gh.SetPermission("o/app", "alice", "admin")
	_, alice := e.person("user_alice", orgAcme, "alice")
	_, carol := e.person("user_carol", orgAcme, "")
	carolID := e.uid("user_carol")
	e.srv.DB.Exec(`UPDATE users SET name='Carol Q <carol@example.test>' WHERE id=?`, carolID)
	e.srv.DB.Exec(`UPDATE users SET name='Carol Q' WHERE id=?`, carolID)
	toLocal(t, alice)
	alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "write"}, nil)

	if code := alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "bot"}, nil); code != 400 {
		t.Fatalf("bot transport without confirmation: %d", code)
	}
	if code := alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "bot", "confirm": "app"}, nil); code != 204 {
		t.Fatalf("bot transport: %d", code)
	}
	var pr PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "Bot PR", "headRef": "feat", "publish": true}, &pr); code != 201 {
		t.Fatalf("PR: %d", code)
	}
	drainAll(t, e.srv)
	carol.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, &pr)
	if pr.GitHubNumber == 0 {
		t.Fatal("PR not published by the bot")
	}
	gp := e.gh.PR(pr.GitHubNumber)
	if !strings.Contains(fmt.Sprint(gp["body"]), fmt.Sprintf(" · Unbottle user %d</sub>", e.uid("user_alice"))) || !strings.Contains(fmt.Sprint(gp["body"]), "Opened in Unbottle by ") ||
		fmt.Sprint(gp["user"].(map[string]any)["login"]) != "reviewer" {
		t.Fatalf("bot PR not opened by the bot with attribution: %v %v", gp["user"], gp["body"])
	}
	// The PR's local author can't approve it (in Unbottle, and GitHub would refuse the bot).
	if code := alice.do("POST", fmt.Sprintf("/api/prs/%d/reviews", pr.ID), map[string]any{"event": "APPROVE"}, nil); code != 400 {
		t.Fatalf("self-approval: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	var c Comment
	if code := carol.do("POST", base+"/comments", map[string]any{"body": "looks fine"}, &c); code != 201 {
		t.Fatalf("comment: %d", code)
	}
	if code := carol.do("POST", base+"/reviews", map[string]any{"event": "APPROVE", "body": "ship it"}, nil); code != 201 {
		t.Fatalf("approve: %d", code)
	}
	drainAll(t, e.srv)
	posted := ""
	for _, ic := range e.gh.IssueComments() {
		posted += fmt.Sprint(ic["body"]) + "|"
	}
	if !strings.Contains(posted, fmt.Sprintf("Posted in Unbottle by Carol Q · Unbottle user %d</sub>\n\nlooks fine", carolID)) || strings.Contains(posted, "@example") {
		t.Fatalf("bot comment not attributed (or leaks an email): %s", posted)
	}
	for _, a := range e.gh.Actors() {
		if !strings.HasSuffix(a, "by bot-token") {
			t.Fatalf("bot-transport work sent as someone else: %s", a)
		}
	}
	if e.gh.Reviews() != 1 {
		t.Fatalf("reviews on GitHub: %d", e.gh.Reviews())
	}
	// Inbound convergence: the local comment, author and verdict stay as they are.
	if code := carol.do("POST", base+"/sync-comments", nil, nil); code != 200 {
		t.Fatalf("sync-comments for a member without GitHub: %d", code)
	}
	e.srv.ReconcileOnce(context.Background())
	var cs []Comment
	carol.do("GET", base+"/comments", nil, &cs)
	if len(cs) != 1 || cs[0].Body != "looks fine" {
		t.Fatalf("comments after inbound pull: %+v", cs)
	}
	var author, ghState string
	e.srv.DB.QueryRow(`SELECT author_id FROM comments WHERE id=?`, c.ID).Scan(&author)
	var state, body, gvia string
	e.srv.DB.QueryRow(`SELECT state, body, github_via FROM pr_reviews WHERE pr_id=?`, pr.ID).Scan(&state, &body, &gvia)
	if author != fmt.Sprint(carolID) || state != "APPROVED" || body != "ship it" || gvia != "bot" {
		t.Fatalf("local authorship/verdict changed by the bot copy: author %s state %s body %q via %q", author, state, body, gvia)
	}
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM pr_reviews WHERE pr_id=?`, pr.ID).Scan(&ghState)
	if ghState != "1" {
		t.Fatalf("bot review imported as a second review: %s", ghState)
	}
	// Edit and delete through the bot that owns the copy, even after switching back to user
	// transport (the copy's owner decides).
	if code := alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "user", "confirm": "app"}, nil); code != 204 {
		t.Fatalf("back to user transport: %d", code)
	}
	if code := carol.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"body": "looks fine, really"}, nil); code != 204 && code != 200 {
		t.Fatalf("edit: %d", code)
	}
	drainAll(t, e.srv)
	edited := false
	for _, ic := range e.gh.IssueComments() {
		if strings.Contains(fmt.Sprint(ic["body"]), "Unbottle user") && strings.Contains(fmt.Sprint(ic["body"]), "looks fine, really") {
			edited = true
		}
	}
	if !edited {
		t.Fatalf("edit of a bot copy not sent by the bot: %v", e.gh.IssueComments())
	}
	if code := carol.do("DELETE", fmt.Sprintf("/api/comments/%d", c.ID), nil, nil); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	drainAll(t, e.srv)
	if len(e.gh.IssueComments()) != 0 {
		t.Fatal("bot copy not deleted")
	}
	for _, a := range e.gh.Actors() {
		if !strings.HasSuffix(a, "by bot-token") {
			t.Fatalf("work on bot copies sent as someone else: %s", a)
		}
	}
	// New work after the switch uses the user's own account: carol has none, so it waits.
	carol.do("POST", base+"/comments", map[string]any{"body": "needs my GitHub now"}, nil)
	drainBlocked(t, e.srv)
	var reason string
	e.srv.DB.QueryRow(`SELECT j.block_reason FROM sync_jobs j JOIN comments c ON j.entity='comment:'||c.id WHERE c.body='needs my GitHub now'`).Scan(&reason)
	if reason != "auth" {
		t.Fatalf("user-transport work of a member without GitHub: %q", reason)
	}
}

// Queued bot work re-checks the actor before sending: a revoked local grant or membership
// blocks it, a transport toggle doesn't redirect it, a rebinding of the GitHub repository
// stops it, and viewed state never goes through the bot.
func TestBotTransportRechecksBeforeSending(t *testing.T) {
	e := newWorkOSEnv(t)
	e.gh.SetPermission("o/app", "alice", "admin")
	_, alice := e.person("user_alice", orgAcme, "alice")
	_, carol := e.person("user_carol", orgAcme, "")
	carolID := e.uid("user_carol")
	toLocal(t, alice)
	alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "read"}, nil)
	alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "bot", "confirm": "app"}, nil)
	var pr PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat", "publish": true}, &pr); code != 201 {
		t.Fatalf("PR: %d", code)
	}
	drainAll(t, e.srv)
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	jobOf := func(body string) (string, string, string) {
		var st, reason, transport string
		e.srv.DB.QueryRow(`SELECT j.state, j.block_reason, j.transport FROM sync_jobs j JOIN comments c ON j.entity='comment:'||c.id WHERE c.body=?`, body).Scan(&st, &reason, &transport)
		return st, reason, transport
	}
	posted := func(body string) bool {
		for _, c := range e.gh.IssueComments() {
			if strings.Contains(fmt.Sprint(c["body"]), body) {
				return true
			}
		}
		return false
	}

	// 1. Revoked local grant before the bot sends.
	e.gh.SetDown(true)
	carol.do("POST", base+"/comments", map[string]any{"body": "before revocation"}, nil)
	e.gh.SetDown(false)
	alice.do("DELETE", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), nil, nil)
	drainBlocked(t, e.srv)
	if st, reason, _ := jobOf("before revocation"); posted("before revocation") || st != "blocked" || reason != "denied" {
		t.Fatalf("bot sent work of a revoked member: %s %s", st, reason)
	}

	// 2. Membership ended before the bot sends.
	alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "read"}, nil)
	carol.do("POST", base+"/comments", map[string]any{"body": "before removal"}, nil)
	e.wo.SetMembership("user_carol", orgAcme, "inactive", "member")
	e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret)
	drainBlocked(t, e.srv)
	if st, reason, _ := jobOf("before removal"); posted("before removal") || st != "blocked" || reason != "denied" {
		t.Fatalf("bot sent work of a removed member: %s %s", st, reason)
	}

	// 3. A transport toggle doesn't redirect saved work.
	alice.do("POST", base+"/comments", map[string]any{"body": "saved for the bot"}, nil)
	alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "user", "confirm": "app"}, nil)
	e.srv.DrainSync(context.Background())
	if _, _, tr := jobOf("saved for the bot"); tr != "bot" || !posted("saved for the bot") {
		t.Fatalf("saved bot work redirected: %s", tr)
	}
	last := e.gh.Actors()[len(e.gh.Actors())-1]
	if !strings.HasSuffix(last, "by bot-token") {
		t.Fatalf("saved bot work sent as %s", last)
	}
	alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "bot", "confirm": "app"}, nil)

	// 4. The repository was rebound to another GitHub repository meanwhile.
	alice.do("POST", base+"/comments", map[string]any{"body": "before rebinding"}, nil)
	e.srv.DB.Exec(`UPDATE repos SET github_repo_id=github_repo_id+1 WHERE id=?`, e.acme.ID)
	drainBlocked(t, e.srv)
	if st, reason, _ := jobOf("before rebinding"); posted("before rebinding") || st != "blocked" || reason != "denied" {
		t.Fatalf("work sent to a rebound repository: %s %s", st, reason)
	}

	// 5. Viewed state stays local with bot transport.
	if code := alice.do("PUT", base+"/viewed", map[string]any{"hunks": []string{"x"}, "viewed": true}, nil); code != 204 {
		t.Fatalf("viewed: %d", code)
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM sync_jobs WHERE kind='viewed.set'`).Scan(&n)
	if n != 0 {
		t.Fatal("viewed state queued for the bot")
	}
}

// Under user transport (the default) a reviewer's verdict is still their own GitHub
// verdict, and GitHub (and the fixture) refuses a PR author approving their own PR.
func TestUserTransportKeepsVerdictsAndSelfApprovalRule(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	_, bob := e.person("user_bob", orgAcme, "bob")
	var pr PR
	alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat", "publish": true}, &pr)
	drainAll(t, e.srv)
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	if code := alice.do("POST", base+"/reviews", map[string]any{"event": "APPROVE"}, nil); code != 400 {
		t.Fatalf("author approved their own PR in Unbottle: %d", code)
	}
	if code := bob.do("POST", base+"/reviews", map[string]any{"event": "APPROVE", "body": "ok"}, nil); code != 201 {
		t.Fatalf("approve: %d", code)
	}
	drainAll(t, e.srv)
	var states []string
	rows, _ := e.srv.DB.Query(`SELECT state FROM pr_reviews WHERE pr_id=?`, pr.ID)
	for rows.Next() {
		var s string
		rows.Scan(&s)
		states = append(states, s)
	}
	rows.Close()
	if fmt.Sprint(states) != "[APPROVED]" || e.gh.Reviews() != 1 {
		t.Fatalf("user-transport verdict: %v (GitHub reviews %d)", states, e.gh.Reviews())
	}
	for _, a := range e.gh.Actors() {
		if strings.Contains(a, "/reviews") && !strings.HasSuffix(a, "by bob") {
			t.Fatalf("user-transport review sent as %s", a)
		}
	}
}

// A WorkOS member without GitHub creates an Unbottle-hosted repository at a generated
// storage path, imports branches as a git bundle and reviews in it; nobody else sees it;
// server paths and non-bundles are refused.
func TestNativeRepositoryForMemberWithoutGitHub(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	_, bob := e.person("user_bob", orgAcme, "bob")
	// Server paths, file URLs and other hosts are not repositories here.
	for _, src := range []string{e.src, "/etc", "file:///etc", "../x", "http://127.0.0.1:1/x.git"} {
		if code := carol.do("POST", "/api/repos", map[string]string{"source": src}, nil); code < 400 || code == 500 {
			t.Fatalf("registered %q: %d", src, code)
		}
	}
	if code := carol.do("POST", "/api/repos/native", map[string]string{"name": "../escape"}, nil); code != 400 {
		t.Fatalf("path-like name: %d", code)
	}
	var repo Repo
	if code := carol.do("POST", "/api/repos/native", map[string]string{"name": "notes"}, &repo); code != 201 || !repo.Native || repo.Authority != "local" || repo.Source != "" {
		t.Fatalf("create native: %d %+v", code, repo)
	}
	var mirror string
	e.srv.DB.QueryRow(`SELECT mirror FROM repos WHERE id=?`, repo.ID).Scan(&mirror)
	if !strings.HasPrefix(mirror, "store/") {
		t.Fatalf("native storage not generated: %q", mirror)
	}
	if code := dan.do("GET", "/api/repos/notes/access", nil, nil); code != 404 {
		t.Fatalf("another member sees the new repository: %d", code)
	}
	bundle := filepath.Join(e.tmp, "src.bundle")
	run(t, e.src, "git", "bundle", "create", bundle, "main", "feat")
	upload := func(c client, path string) int {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		req, _ := http.NewRequest("POST", e.ts.URL+"/api/repos/notes/bundle", f)
		req.Header.Set("Authorization", "Bearer "+c.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := upload(dan, bundle); code != 404 {
		t.Fatalf("bundle from a non-member of the repository: %d", code)
	}
	junk := filepath.Join(e.tmp, "junk")
	os.WriteFile(junk, []byte("not a bundle"), 0o644)
	if code := upload(carol, junk); code != 400 {
		t.Fatalf("non-bundle: %d", code)
	}
	if code := upload(carol, bundle); code != 200 {
		t.Fatalf("bundle: %d", code)
	}
	// Granting read: a reader can't import branches.
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "read"}, nil)
	if code := upload(dan, bundle); code != 403 {
		t.Fatalf("bundle from a reader: %d", code)
	}
	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Native", "headRef": "feat"}, &pr); code != 201 || pr.HeadSHA != e.head {
		t.Fatalf("PR in a native repository: %d %+v", code, pr)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	if code := dan.do("POST", base+"/comments", map[string]any{"body": "native comment"}, nil); code != 201 {
		t.Fatalf("comment: %d", code)
	}
	if code := dan.do("POST", base+"/reviews", map[string]any{"event": "APPROVE"}, nil); code != 201 {
		t.Fatalf("review: %d", code)
	}
	if code := carol.do("PUT", "/api/repos/notes/access/transport", map[string]string{"transport": "bot", "confirm": "notes"}, nil); code != 409 {
		t.Fatalf("bot transport for a repository without GitHub: %d", code)
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM sync_jobs WHERE pr_id=?`, pr.ID).Scan(&n)
	if n != 0 {
		t.Fatal("native repository work queued for GitHub")
	}
	if code := bob.do("GET", base, nil, nil); code != 404 {
		t.Fatalf("GitHub user without a grant reads a native PR: %d", code)
	}
	// A new push arrives as another bundle and refreshes the PR.
	run(t, e.src, "git", "checkout", "-q", "feat")
	os.WriteFile(filepath.Join(e.src, "b.go"), []byte("package a\n"), 0o644)
	run(t, e.src, "git", "add", "-A")
	run(t, e.src, "git", "commit", "-qm", "more")
	run(t, e.src, "git", "bundle", "create", bundle+"2", "feat")
	if code := upload(carol, bundle+"2"); code != 200 {
		t.Fatalf("second bundle: %d", code)
	}
	carol.do("GET", base, nil, &pr)
	if pr.HeadSHA == e.head {
		t.Fatal("PR not refreshed by the bundle")
	}
}

// Claiming a pre-WorkOS account merges the interim account's review state and local grants
// into it (union of viewed hunks, newest last review, higher permission) and leaves nothing
// on the retired account.
func TestAccountClaimMergesReviewStateAndGrants(t *testing.T) {
	e := newWorkOSEnv(t)
	ctx := context.Background()
	res, _ := e.srv.DB.Exec(`INSERT INTO users(github_id, login) VALUES(4242, 'legacy')`)
	legacy, _ := res.LastInsertId()
	e.srv.DB.Exec(`INSERT INTO tenant_members(tenant_id, user_id) VALUES(2, ?)`, legacy)
	e.member("user_new", orgAcme, "member")
	b := e.newBrowser()
	b.signIn("user_new", "?tenant=acme")
	interim := e.uid("user_new")
	pr := e.addPRRow(e.acme, "P", "x", 0)
	e.srv.DB.Exec(`UPDATE repos SET authority='local' WHERE id=?`, e.acme.ID)
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO viewed(pr_id, user_id, hunk_id) VALUES(%d, %d, 'a'), (%d, %d, 'b'), (%d, %d, 'b')`, pr, legacy, pr, legacy, pr, interim),
		fmt.Sprintf(`INSERT INTO viewed(pr_id, user_id, hunk_id) VALUES(%d, %d, 'c')`, pr, interim),
		fmt.Sprintf(`INSERT INTO reviews(pr_id, user_id, head_sha, at) VALUES(%d, %d, 'old', '2026-01-01T00:00:00Z'), (%d, %d, 'new', '2026-02-01T00:00:00Z')`, pr, legacy, pr, interim),
		fmt.Sprintf(`INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, verified_at) VALUES(%d, %d, %d, 2, 'local', 1), (%d, %d, %d, 4, 'local', 1)`,
			e.acme.TenantID, legacy, e.acme.ID, e.acme.TenantID, interim, e.acme.ID),
	} {
		if _, err := e.srv.DB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := e.srv.Auth.ClaimLegacyAccount(ctx, legacy, interim, 4242, "user_new", "operator", map[string]any{"confirmedBy": "test"}); err != nil {
		t.Fatal(err)
	}
	var hunks, head string
	var p, left int
	e.srv.DB.QueryRow(`SELECT group_concat(hunk_id, ',') FROM (SELECT hunk_id FROM viewed WHERE user_id=? ORDER BY hunk_id)`, legacy).Scan(&hunks)
	e.srv.DB.QueryRow(`SELECT head_sha FROM reviews WHERE user_id=?`, legacy).Scan(&head)
	e.srv.DB.QueryRow(`SELECT perm FROM repo_grants WHERE user_id=? AND source='local'`, legacy).Scan(&p)
	e.srv.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM viewed WHERE user_id=?)+(SELECT COUNT(*) FROM reviews WHERE user_id=?)+(SELECT COUNT(*) FROM repo_grants WHERE user_id=?)`, interim, interim, interim).Scan(&left)
	if hunks != "a,b,c" || head != "new" || p != int(permAdmin) || left != 0 {
		t.Fatalf("claim merge: hunks %q head %q perm %d left %d", hunks, head, p, left)
	}
}

// Clients decide what is "theirs" by stable account ID: PRs, comments, reviews and sync
// jobs carry their author's ID, and content nobody in Unbottle owns (an import from an
// unlinked GitHub account) carries none, so no viewer can match it.
func TestOwnershipIsExportedByAccountID(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	_, bob := e.person("user_bob", orgAcme, "bob")
	aliceID, bobID := e.uid("user_alice"), e.uid("user_bob")
	var pr PR
	alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "T", "headRef": "feat", "publish": true}, &pr)
	drainAll(t, e.srv)
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	alice.do("POST", base+"/comments", map[string]any{"body": "by alice"}, nil)
	bob.do("POST", base+"/reviews", map[string]any{"event": "COMMENT", "body": "by bob"}, nil)
	e.srv.DB.Exec(`INSERT INTO comments(pr_id, author, body, github_id, author_github_id) VALUES(?, 'stranger', 'imported', 999, 4242)`, pr.ID)
	e.gh.SetDown(true)
	bob.do("POST", base+"/comments", map[string]any{"body": "queued by bob"}, nil)
	e.gh.SetDown(false)

	var got PR
	if bob.do("GET", base, nil, &got); got.AuthorID != aliceID {
		t.Fatalf("PR authorId %d, want %d", got.AuthorID, aliceID)
	}
	var raw []map[string]any
	bob.do("GET", base+"/comments", nil, &raw)
	ids := map[string]any{}
	for _, c := range raw {
		ids[fmt.Sprint(c["body"])] = c["authorId"]
	}
	if ids["by alice"] != float64(aliceID) || ids["queued by bob"] != float64(bobID) || ids["imported"] != nil {
		t.Fatalf("comment authorIds: %v", ids)
	}
	var reviews []Review
	if alice.do("GET", base+"/reviews", nil, &reviews); len(reviews) != 1 || reviews[0].AuthorID != bobID {
		t.Fatalf("review authorId: %+v", reviews)
	}
	var st PRSync
	bob.do("GET", base+"/sync", nil, &st)
	found := false
	for _, j := range st.Jobs {
		found = found || j.ActorID == bobID
	}
	if !found {
		t.Fatalf("sync jobs don't carry their actor's ID: %+v", st.Jobs)
	}
}

// Follow-ups to the independent review's F1/F2 (readiness_regression_test.go keeps its
// exact scenarios): PR changes held for a later publication take the transport of the copy
// that publication creates; the destination recorded with a PR change still gates it; and
// another member's draft stays invisible to a reader trying to resolve it.
func TestPRChangesFollowTheCopyOwnerAndKeepGates(t *testing.T) {
	e := newWorkOSEnv(t)
	e.gh.SetPermission("o/app", "alice", "admin")
	_, alice := e.person("user_alice", orgAcme, "alice")
	_, carol := e.person("user_carol", orgAcme, "")
	carolID := e.uid("user_carol")
	toLocal(t, alice)
	alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "write"}, nil)

	// User transport: Carol (no GitHub) asks to publish and retitles; both wait on her
	// missing credentials. She keeps the publication in Unbottle, which holds the retitle.
	var p PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "first title", "headRef": "feat", "publish": true}, &p); code != 201 {
		t.Fatalf("PR: %d", code)
	}
	carol.do("PATCH", fmt.Sprintf("/api/prs/%d", p.ID), map[string]any{"title": "held title"}, nil)
	drainBlocked(t, e.srv)
	var publishJob int64
	e.srv.DB.QueryRow(`SELECT id FROM sync_jobs WHERE pr_id=? AND kind='pr.publish' AND state='blocked'`, p.ID).Scan(&publishJob)
	if code := carol.do("POST", fmt.Sprintf("/api/sync/jobs/%d/discard", publishJob), nil, nil); code != 204 {
		t.Fatalf("discard publication (job %d): %d", publishJob, code)
	}
	var state, transport string
	e.srv.DB.QueryRow(`SELECT state, transport FROM sync_jobs WHERE pr_id=? AND kind='pr.text'`, p.ID).Scan(&state, &transport)
	if state != "held" || transport != "user" {
		t.Fatalf("retitle not held as saved: %s %s", state, transport)
	}
	// Bot transport, published again: the bot owns the copy, so the held retitle goes
	// through the bot instead of waiting for credentials Carol doesn't have.
	alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "bot", "confirm": "app"}, nil)
	if code := carol.do("POST", fmt.Sprintf("/api/prs/%d/publish", p.ID), nil, nil); code >= 300 {
		t.Fatalf("publish: %d", code)
	}
	drainBlocked(t, e.srv)
	carol.do("GET", fmt.Sprintf("/api/prs/%d", p.ID), nil, &p)
	e.srv.DB.QueryRow(`SELECT state, transport FROM sync_jobs WHERE pr_id=? AND kind='pr.text'`, p.ID).Scan(&state, &transport)
	if p.GitHubNumber == 0 || state != "done" || transport != "bot" || fmt.Sprint(e.gh.PR(p.GitHubNumber)["title"]) != "held title" {
		t.Fatalf("held retitle after bot publication: #%d %s %s %v", p.GitHubNumber, state, transport, e.gh.PR(p.GitHubNumber)["title"])
	}

	// The destination recorded with a change still gates it, through the bot too.
	carol.do("PATCH", fmt.Sprintf("/api/prs/%d", p.ID), map[string]any{"title": "after rebinding"}, nil)
	e.srv.DB.Exec(`UPDATE repos SET github_repo_id=github_repo_id+1 WHERE id=?`, e.acme.ID)
	drainBlocked(t, e.srv)
	var reason string
	e.srv.DB.QueryRow(`SELECT state, block_reason FROM sync_jobs WHERE pr_id=? AND kind='pr.text' ORDER BY id DESC LIMIT 1`, p.ID).Scan(&state, &reason)
	if state != "blocked" || reason != "denied" || fmt.Sprint(e.gh.PR(p.GitHubNumber)["title"]) != "held title" {
		t.Fatalf("PR change sent to a rebound repository: %s %s", state, reason)
	}
	e.srv.DB.Exec(`UPDATE repos SET github_repo_id=github_repo_id-1 WHERE id=?`, e.acme.ID)

	// A reader resolving someone else's draft learns nothing: it doesn't exist for them.
	var draft Comment
	alice.do("POST", fmt.Sprintf("/api/prs/%d/comments", p.ID), map[string]any{"body": "alice's draft", "filePath": "a.go", "line": 3, "side": "RIGHT", "pending": true}, &draft)
	alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", carolID), map[string]string{"permission": "read"}, nil)
	if code := carol.do("PATCH", fmt.Sprintf("/api/comments/%d", draft.ID), map[string]any{"resolved": true}, nil); code != 404 {
		t.Fatalf("another member's draft revealed to a reader: %d", code)
	}
	var resolved bool
	e.srv.DB.QueryRow(`SELECT resolved FROM comments WHERE id=?`, draft.ID).Scan(&resolved)
	if resolved {
		t.Fatal("another member's draft changed")
	}
}
