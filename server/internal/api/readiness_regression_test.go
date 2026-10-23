package api

import (
	"context"
	"fmt"
	"testing"
)

func reviewerBotRepo(t *testing.T) (*wenv, client, client, int64) {
	t.Helper()
	e := newWorkOSEnv(t)
	e.gh.SetPermission("o/app", "alice", "admin")
	_, alice := e.person("review_alice", orgAcme, "alice")
	_, carol := e.person("review_carol", orgAcme, "")
	uid := e.uid("review_carol")
	toLocal(t, alice)
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", uid), map[string]string{"permission": "write"}, nil); code != 204 {
		t.Fatal(code)
	}
	if code := alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "bot", "confirm": "app"}, nil); code != 204 {
		t.Fatal(code)
	}
	return e, alice, carol, uid
}

func TestReviewerReadinessPRCopyOwner(t *testing.T) {
	e, alice, carol, _ := reviewerBotRepo(t)
	var p PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "original inert title", "headRef": "feat", "publish": true}, &p); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, e.srv)
	carol.do("GET", fmt.Sprintf("/api/prs/%d", p.ID), nil, &p)
	if p.GitHubNumber == 0 {
		t.Fatal("not published")
	}
	var via string
	e.srv.DB.QueryRow(`SELECT github_via FROM prs WHERE id=?`, p.ID).Scan(&via)
	if via != "bot" {
		t.Fatal(via)
	}
	if code := alice.do("PUT", "/api/repos/app/access/transport", map[string]string{"transport": "user", "confirm": "app"}, nil); code != 204 {
		t.Fatal(code)
	}
	code := carol.do("PATCH", fmt.Sprintf("/api/prs/%d", p.ID), map[string]any{"title": "updated inert title", "state": "closed"}, nil)
	if code != 200 {
		t.Fatal(code)
	}
	drainBlocked(t, e.srv)
	rows, err := e.srv.DB.Query(`SELECT kind,transport,state,block_reason FROM sync_jobs WHERE pr_id=? AND kind IN ('pr.text','pr.state') ORDER BY id`, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var kind, tr, st, reason string
		rows.Scan(&kind, &tr, &st, &reason)
		t.Logf("PR owner=%s kind=%s transport=%s state=%s reason=%s", via, kind, tr, st, reason)
	}
	rows.Close()
	gp := e.gh.PR(p.GitHubNumber)
	t.Logf("GitHub retained title=%q state=%v; local PATCH=200", gp["title"], gp["state"])
	if fmt.Sprint(gp["title"]) != "updated inert title" || fmt.Sprint(gp["state"]) != "closed" {
		t.Fatal("PR edits did not follow the bot that owns the copy after the transport toggle")
	}
}

func TestReviewerReadinessResolveOthersThread(t *testing.T) {
	e, alice, carol, uid := reviewerBotRepo(t)
	var p PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "inert review", "headRef": "feat", "publish": true}, &p); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, e.srv)
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	var c Comment
	if code := alice.do("POST", base+"/comments", map[string]any{"body": "inert unresolved thread", "filePath": "a.go", "line": 3, "side": "RIGHT", "commitSha": e.head}, &c); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, e.srv)
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", uid), map[string]string{"permission": "read"}, nil); code != 204 {
		t.Fatal(code)
	}
	code := carol.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"resolved": true}, nil)
	drainBlocked(t, e.srv)
	var resolved bool
	e.srv.DB.QueryRow(`SELECT resolved FROM comments WHERE id=?`, c.ID).Scan(&resolved)
	var st, reason string
	e.srv.DB.QueryRow(`SELECT state,block_reason FROM sync_jobs WHERE kind='thread.resolve' ORDER BY id DESC LIMIT 1`).Scan(&st, &reason)
	t.Logf("non-author reader PATCH=%d local resolved=%v outgoing job=%s/%s", code, resolved, st, reason)
	var comments []Comment
	if cc := alice.do("GET", base+"/comments", nil, &comments); cc != 200 {
		t.Fatal(cc)
	}
	for _, got := range comments {
		if got.ID == c.ID {
			t.Logf("owner's GET sees resolved=%v", got.Resolved)
		}
	}
	if code != 403 || resolved {
		t.Fatal("read grant resolved another person's thread in local state")
	}
	// A reader can still resolve their own thread; the permission check applies
	// to shared state they do not own, before either local mutation or enqueue.
	var own Comment
	if code := carol.do("POST", base+"/comments", map[string]any{"body": "reader-owned thread", "filePath": "a.go", "line": 3, "side": "RIGHT", "commitSha": e.head}, &own); code != 201 {
		t.Fatal(code)
	}
	if code := carol.do("PATCH", fmt.Sprintf("/api/comments/%d", own.ID), map[string]any{"resolved": true}, nil); code != 204 {
		t.Fatalf("reader cannot resolve their own thread: %d", code)
	}
	drainAll(t, e.srv)

}

func TestReviewerReadinessRecoveryFreshChecks(t *testing.T) {
	e, _, carol, uid := reviewerBotRepo(t)
	browser, _ := e.person("review_cookie", orgAcme, "")
	if code := browser.do("GET", "/api/me", nil, nil); code != 200 {
		t.Fatal(code)
	}
	// Equivalent persisted updates performed by standalone prepare-recovery. This does
	// not mutate the fixture provider or any live database.
	if _, err := e.srv.DB.Exec(`UPDATE sessions SET validated_at=0; UPDATE tenant_members SET verified_at=0,version=version+1; DELETE FROM repo_grants WHERE source='github'`); err != nil {
		t.Fatal(err)
	}
	e.wo.SetDown(true)
	if code := browser.do("GET", "/api/me", nil, nil); code != 503 {
		t.Fatalf("old cached cookie bypassed fresh session check: %d", code)
	}
	if code := carol.do("GET", "/api/repos", nil, nil); code != 503 {
		t.Fatalf("old cached bearer bypassed fresh membership check: %d", code)
	}
	if id, err := e.srv.Auth.ActorIdentity(context.Background(), uid, e.acme.TenantID); err == nil || id != nil {
		t.Fatalf("queued actor bypassed fresh membership check: %v %v", id, err)
	}
	e.wo.SetDown(false)
	if code := carol.do("GET", "/api/repos", nil, nil); code != 200 {
		t.Fatal(code)
	}
	if code := browser.do("GET", "/api/me", nil, nil); code != 200 {
		t.Fatal(code)
	}
	t.Log("restored cookie, bearer and queued actor fail closed before WorkOS confirmation; cookie and bearer work after confirmation")
}

func TestReviewerReadinessDistinctReviewerVerdicts(t *testing.T) {
	e, alice, carol, carolID := reviewerBotRepo(t)
	_, sam := e.person("review_sam", orgAcme, "")
	samID := e.uid("review_sam")
	if _, err := e.srv.DB.Exec(`UPDATE users SET name='Sam Lee' WHERE id IN (?,?)`, carolID, samID); err != nil {
		t.Fatal(err)
	}
	if code := alice.do("PUT", fmt.Sprintf("/api/repos/app/access/grants/%d", samID), map[string]string{"permission": "read"}, nil); code != 204 {
		t.Fatal(code)
	}
	var p PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "inert verdict fixture", "headRef": "feat", "publish": true}, &p); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, e.srv)
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	if code := carol.do("POST", base+"/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "inert requested correction"}, nil); code != 201 {
		t.Fatal(code)
	}
	if code := sam.do("POST", base+"/reviews", map[string]any{"event": "APPROVE"}, nil); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, e.srv)
	var reviews []Review
	if code := alice.do("GET", base+"/reviews", nil, &reviews); code != 200 {
		t.Fatal(code)
	}
	var st Status
	if code := alice.do("GET", base+"/status", nil, &st); code != 200 {
		t.Fatal(code)
	}
	var in Inbox
	if code := alice.do("GET", "/api/inbox", nil, &in); code != 200 {
		t.Fatal(code)
	}
	t.Logf("review authorIDs=%d,%d; stored reviews=%+v", carolID, samID, reviews)
	t.Logf("status reviewers=%+v approvals=%d changesRequested=%d blockers=%v", st.Reviewers, st.Approvals, st.Changes, st.Blockers)
	for _, it := range in.Mine {
		if it.ID == p.ID {
			t.Logf("same PR's inbox approvals=%d changesRequested=%d", it.Approvals, it.Changes)
		}
	}
	if len(st.Reviewers) != 2 || st.Changes != 1 || st.Approvals != 1 {
		t.Fatal("distinct no-GitHub accounts overwrite each other's verdict in PR status")
	}
}
