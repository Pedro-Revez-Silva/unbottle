package api

import (
	"context"
	"fmt"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
	"testing"
)

// A transient database failure during recovery must leave the durable intent
// retryable until BOTH its PR and its completion record have been committed.
func TestParentRecoveryCompletionIsAtomic(t *testing.T) {
	e := newWorkOSEnv(t)
	_, c := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, c, "notes")
	base := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feature")
	head := h.commit(t, "feature.txt", "feature\n", "feature")
	mustGit(t, h.clone, c.token, "push", "-q", "origin", "feature")
	var p PR
	if code := c.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feature", "headRef": "feature"}, &p); code != 201 {
		t.Fatalf("create PR %d", code)
	}
	repo := mustRepo(t, e, "notes")
	m, err := e.srv.mirror(repo)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.srv.DB.Exec(`INSERT INTO native_merges(tenant_id,repo_id,pr_id,method,base_ref,old_base,head_sha,new_sha) VALUES(?,?,?,?,?,?,?,?)`, repo.TenantID, repo.ID, p.ID, "fast-forward", "refs/heads/main", base, head, head)
	if err != nil {
		t.Fatal(err)
	}
	intent, _ := res.LastInsertId()
	// Since migration 15 the request claims its intent right before moving the ref (added
	// to the staging; the assertions are the parent's).
	if err := e.srv.claimIntent(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateRefs(context.Background(), []gitx.RefUpdate{{Ref: "refs/heads/main", Old: base, New: head}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.DB.Exec(`CREATE TRIGGER fixture_recovery_failure BEFORE UPDATE OF state ON prs WHEN NEW.state='merged' BEGIN SELECT RAISE(FAIL,'fixture temporary database failure'); END`); err != nil {
		t.Fatal(err)
	}
	e.srv.recoverNativeMerges(auth.System(context.Background(), "fault-injected recovery"), 0)
	var state, ps string
	e.srv.DB.QueryRow(`SELECT state FROM native_merges WHERE id=?`, intent).Scan(&state)
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&ps)
	if state != "pending" || ps != "open" {
		t.Errorf("failed recovery was not atomic/retryable: intent=%s PR=%s", state, ps)
	}
	if _, err := e.srv.DB.Exec(`DROP TRIGGER fixture_recovery_failure`); err != nil {
		t.Fatal(err)
	}
	e.srv.recoverNativeMerges(auth.System(context.Background(), "recovered database"), 0)
	e.srv.DB.QueryRow(`SELECT state FROM native_merges WHERE id=?`, intent).Scan(&state)
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&ps)
	if state != "done" || ps != "merged" {
		t.Fatalf("recovery could not retry: intent=%s PR=%s", state, ps)
	}
}

// The same failure in a real merge request: the base branch moves, recording the merge
// fails, nothing partial is committed, the intent stays pending, and recovery completes it
// once the database works again.
func TestMergeRecordFailureLeftForRecovery(t *testing.T) {
	e := newWorkOSEnv(t)
	_, c := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, c, "notes")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feature")
	head := h.commit(t, "feature.txt", "feature\n", "feature")
	mustGit(t, h.clone, c.token, "push", "-q", "origin", "feature")
	var p PR
	if code := c.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feature", "headRef": "feature"}, &p); code != 201 {
		t.Fatalf("create PR %d", code)
	}
	if _, err := e.srv.DB.Exec(`CREATE TRIGGER fixture_merge_failure BEFORE UPDATE OF state ON prs WHEN NEW.state='merged' BEGIN SELECT RAISE(FAIL,'fixture temporary database failure'); END`); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.raw("POST", fmt.Sprintf("/api/prs/%d/merge", p.ID), map[string]any{"method": "fast-forward", "expectedHeadSha": head}); code != 500 {
		t.Fatalf("merge with a failing record: %d", code)
	}
	var state, ps string
	e.srv.DB.QueryRow(`SELECT state FROM native_merges WHERE pr_id=?`, p.ID).Scan(&state)
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&ps)
	if refOf(t, e, "notes", "main") != head || state != "pending" || ps != "open" {
		t.Fatalf("after the failed record: main %s intent %s PR %s", refOf(t, e, "notes", "main"), state, ps)
	}
	if audited(t, e.srv, "repo.refs_updated") == 0 {
		t.Fatal("the ref update wasn't audited")
	}
	e.srv.DB.Exec(`DROP TRIGGER fixture_merge_failure`)
	e.srv.recoverNativeMerges(auth.System(context.Background(), "retry"), p.ID)
	e.srv.DB.QueryRow(`SELECT state FROM native_merges WHERE pr_id=?`, p.ID).Scan(&state)
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&ps)
	if state != "done" || ps != "merged" {
		t.Fatalf("recovery: intent %s PR %s", state, ps)
	}
}
