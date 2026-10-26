package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// ownershipFixture: a native PR whose head fast-forwards main, so every merge intent for
// it computes the same new SHA (the head), as concurrent merge or squash requests can
// also do when their commits are byte-identical.
func ownershipFixture(t *testing.T) (*wenv, client, Repo, *gitx.Mirror, PR, string, string) {
	t.Helper()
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
	return e, c, repo, m, p, base, head
}

func insertIntent(t *testing.T, e *wenv, repo Repo, pr int64, base, newSHA string) int64 {
	t.Helper()
	res, err := e.srv.DB.Exec(`INSERT INTO native_merges(tenant_id,repo_id,pr_id,method,base_ref,old_base,head_sha,new_sha) VALUES(?,?,?,?,?,?,?,?)`,
		repo.TenantID, repo.ID, pr, "fast-forward", "refs/heads/main", base, newSHA, newSHA)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func intentStates(t *testing.T, e *wenv, ids ...int64) []string {
	t.Helper()
	var out []string
	for _, id := range ids {
		var st string
		e.srv.DB.QueryRow(`SELECT state FROM native_merges WHERE id=?`, id).Scan(&st)
		out = append(out, st)
	}
	return out
}

// The interleaving from hosted CI (2026-10-26): a losing request has recorded its intent
// (same new SHA as the winner) but hasn't reached the ref lock when the winning merge
// completes; recovery running meanwhile must not promote the loser because the base
// branch happens to contain its SHA. The loser then settles its own intent.
func TestRecoveryDoesNotPromoteLosingIntentWithSameSHA(t *testing.T) {
	e, c, repo, _, p, base, head := ownershipFixture(t)
	loser := insertIntent(t, e, repo, p.ID, base, head) // recorded before the winner, lower ID
	if code, _ := c.raw("POST", fmt.Sprintf("/api/prs/%d/merge", p.ID), map[string]any{"method": "fast-forward", "expectedHeadSha": head}); code != 200 {
		t.Fatalf("winning merge: %d", code)
	}
	var winner int64
	e.srv.DB.QueryRow(`SELECT id FROM native_merges WHERE pr_id=? AND id<>?`, p.ID, loser).Scan(&winner)
	e.srv.recoverNativeMerges(auth.System(context.Background(), "live"), p.ID)
	e.srv.recoverNativeMerges(auth.System(context.Background(), "live"), 0)
	if st := intentStates(t, e, winner, loser); st[0] != "done" || st[1] != "pending" {
		t.Fatalf("live recovery promoted the losing intent: winner %s loser %s", st[0], st[1])
	}
	// The loser's own request refuses (the base moved) and abandons its intent.
	e.srv.settleOwnIntent(context.Background(), loser, false)
	e.srv.recoverNativeMergesAtStartup(auth.System(context.Background(), "startup"))
	if st := intentStates(t, e, winner, loser); st[0] != "done" || st[1] != "abandoned" {
		t.Fatalf("after settlement: winner %s loser %s", st[0], st[1])
	}
	// A loser whose request ended without settling (crash) is abandoned at startup, never
	// promoted.
	stray := insertIntent(t, e, repo, p.ID, base, head)
	e.srv.recoverNativeMergesAtStartup(auth.System(context.Background(), "startup"))
	if st := intentStates(t, e, stray); st[0] != "abandoned" {
		t.Fatalf("stray losing intent at startup: %s", st[0])
	}
	var done int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM native_merges WHERE pr_id=? AND state='done'`, p.ID).Scan(&done)
	if done != 1 {
		t.Fatalf("%d intents done", done)
	}
}

// Crash with two unsettled intents for the same transition: the one that claimed the ref
// update under the lock (the winner) is completed, even if an unclaimed loser has a lower
// ID and the same SHA; the loser is abandoned at startup.
func TestRecoveryCompletesTheIntentThatClaimedTheRefUpdate(t *testing.T) {
	e, _, repo, m, p, base, head := ownershipFixture(t)
	loser := insertIntent(t, e, repo, p.ID, base, head)
	winner := insertIntent(t, e, repo, p.ID, base, head)
	// The winner claimed the update and moved the ref, then the process ended.
	if err := e.srv.claimIntent(context.Background(), winner); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateRefs(context.Background(), []gitx.RefUpdate{{Ref: "refs/heads/main", Old: base, New: head}}); err != nil {
		t.Fatal(err)
	}
	// Live recovery first (another request's pre-merge reconciliation), then startup.
	e.srv.recoverNativeMerges(auth.System(context.Background(), "live"), 0)
	if st := intentStates(t, e, winner, loser); st[0] != "done" || st[1] != "pending" {
		t.Fatalf("live recovery: winner %s loser %s", st[0], st[1])
	}
	e.srv.recoverNativeMergesAtStartup(auth.System(context.Background(), "startup"))
	if st := intentStates(t, e, winner, loser); st[0] != "done" || st[1] != "abandoned" {
		t.Fatalf("startup recovery: winner %s loser %s", st[0], st[1])
	}
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&state)
	if state != "merged" {
		t.Fatalf("PR %s", state)
	}
}

// A claimed intent whose ref update never happened (the process ended between the claim
// and the update) is abandoned by any recovery: only the claiming request holds the ref
// lock while its claim can still be acted on.
func TestRecoveryAbandonsClaimedIntentThatNeverLanded(t *testing.T) {
	e, _, repo, _, p, base, head := ownershipFixture(t)
	it := insertIntent(t, e, repo, p.ID, base, head)
	if err := e.srv.claimIntent(context.Background(), it); err != nil {
		t.Fatal(err)
	}
	e.srv.recoverNativeMerges(auth.System(context.Background(), "live"), p.ID)
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&state)
	if st := intentStates(t, e, it); st[0] != "abandoned" || state != "open" {
		t.Fatalf("claimed but never landed: intent %s PR %s", st[0], state)
	}
}

// The crash boundary through a real request: another member's losing intent for the same
// fast-forward (same SHA, lower ID) is recorded first; the winning request's ref update
// lands but recording it rolls back. No intent is done. Recovery must complete the winner,
// the one that claimed the ref update, and never the lowest-ID loser.
func TestRecoveryAfterRolledBackRecordPicksTheClaimingRequest(t *testing.T) {
	e, carol, repo, m, p, base, head := ownershipFixture(t)
	e.person("user_dan", orgAcme, "")
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "write"}, nil)
	res, err := e.srv.DB.Exec(`INSERT INTO native_merges(tenant_id,repo_id,pr_id,actor_id,method,base_ref,old_base,head_sha,new_sha) VALUES(?,?,?,?,?,?,?,?,?)`,
		repo.TenantID, repo.ID, p.ID, e.uid("user_dan"), "fast-forward", "refs/heads/main", base, head, head)
	if err != nil {
		t.Fatal(err)
	}
	loser, _ := res.LastInsertId()
	if _, err := e.srv.DB.Exec(`CREATE TRIGGER fixture_record_failure BEFORE UPDATE OF state ON prs WHEN NEW.state='merged' BEGIN SELECT RAISE(FAIL,'fixture temporary database failure'); END`); err != nil {
		t.Fatal(err)
	}
	if code, _ := carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", p.ID), map[string]any{"method": "fast-forward", "expectedHeadSha": head}); code != 500 {
		t.Fatalf("merge with a failing record: %d", code)
	}
	var winner int64
	var claimedAt string
	e.srv.DB.QueryRow(`SELECT id, claimed_at FROM native_merges WHERE pr_id=? AND id<>?`, p.ID, loser).Scan(&winner, &claimedAt)
	if v, _ := m.RefValue(context.Background(), "refs/heads/main"); v != head || claimedAt == "" {
		t.Fatalf("winner: main %s claimed %q", v, claimedAt)
	}
	if st := intentStates(t, e, winner, loser); st[0] != "pending" || st[1] != "pending" {
		t.Fatalf("before recovery: winner %s loser %s", st[0], st[1])
	}
	// While the winner is unsettled, no other request can claim this PR's merge.
	if err := e.srv.claimIntent(context.Background(), loser); err == nil {
		t.Fatal("a second intent claimed while the first is unsettled")
	}
	e.srv.DB.Exec(`DROP TRIGGER fixture_record_failure`)
	e.srv.recoverNativeMerges(auth.System(context.Background(), "live"), 0)
	if st := intentStates(t, e, winner, loser); st[0] != "done" || st[1] != "pending" {
		t.Fatalf("live recovery: winner %s loser %s", st[0], st[1])
	}
	e.srv.recoverNativeMergesAtStartup(auth.System(context.Background(), "startup"))
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&state)
	if st := intentStates(t, e, winner, loser); st[0] != "done" || st[1] != "abandoned" || state != "merged" {
		t.Fatalf("startup recovery: winner %s loser %s PR %s", st[0], st[1], state)
	}
}

// An unclaimed intent never impersonates a ref transition: a stalled merge request's
// intent stays unclaimed while an ordinary push to the (unprotected) base lands the same
// head; recovery must not mark the PR merged from that intent.
func TestUnclaimedIntentIsNeverCompletedByAPush(t *testing.T) {
	e, _, repo, m, p, base, head := ownershipFixture(t)
	stalled := insertIntent(t, e, repo, p.ID, base, head)
	if err := m.UpdateRefs(context.Background(), []gitx.RefUpdate{{Ref: "refs/heads/main", Old: base, New: head}}); err != nil {
		t.Fatal(err) // stands in for the push; the push gate itself is tested elsewhere
	}
	e.srv.recoverNativeMerges(auth.System(context.Background(), "live"), 0)
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&state)
	if st := intentStates(t, e, stalled); st[0] != "pending" || state != "open" {
		t.Fatalf("live recovery: intent %s PR %s", st[0], state)
	}
	e.srv.recoverNativeMergesAtStartup(auth.System(context.Background(), "startup"))
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, p.ID).Scan(&state)
	if st := intentStates(t, e, stalled); st[0] != "abandoned" || state != "open" {
		t.Fatalf("startup recovery: intent %s PR %s", st[0], state)
	}
}
