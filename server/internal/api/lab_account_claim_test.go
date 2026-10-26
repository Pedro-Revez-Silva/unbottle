package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
)

// Claiming a pre-WorkOS account (auth.ClaimLegacyAccount) moves the interim account's
// Continuous Lab work to the claimed account: private workspaces stay private and
// editable by the same person, attribution follows, nothing else changes.

func labLegacyAccount(t *testing.T, e *wenv, githubID int64) int64 {
	t.Helper()
	res, err := e.srv.DB.Exec(`INSERT INTO users(github_id, login) VALUES(?, ?)`, githubID, fmt.Sprintf("legacy%d", githubID))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// labFingerprint is everything a claim must leave alone: revision IDs and manifests,
// candidates, validation receipts, releases and their artifacts.
func labFingerprint(t *testing.T, e *wenv) string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT id || ' ' || kind || ' ' || manifest_hash || ' ' || manifest FROM lab_revisions ORDER BY id`,
		`SELECT id || ' ' || revision_id || ' ' || manifest_hash || ' ' || policy_hash FROM lab_candidates ORDER BY id`,
		`SELECT id || ' ' || status || ' ' || receipt || ' ' || results FROM lab_validations ORDER BY id`,
		`SELECT id || ' ' || revision_id || ' ' || artifact_sha256 FROM lab_releases ORDER BY id`,
		`SELECT version || ' ' || revision_id || ' ' || source_revision FROM lab_integration_history ORDER BY lab_id, version`,
		`SELECT revision_id || ' ' || title FROM lab_shares ORDER BY revision_id`,
	} {
		rows, err := e.srv.DB.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			rows.Scan(&s)
			out = append(out, s)
		}
		rows.Close()
	}
	return strings.Join(out, "\n")
}

func labRowsOf(t *testing.T, e *wenv, uid int64) map[string]int {
	t.Helper()
	got := map[string]int{}
	for _, col := range [][2]string{
		{"lab_labs", "created_by"}, {"lab_revisions", "created_by"}, {"lab_changes", "owner_id"}, {"lab_shares", "shared_by"},
		{"lab_policies", "created_by"}, {"lab_candidates", "created_by"}, {"lab_validations", "run_by"}, {"lab_releases", "promoted_by"},
		{"lab_events", "actor_id"}, {"lab_events", "visible_to"}, {"lab_integration_history", "author_id"}, {"lab_integration_history", "integrated_by"},
		{"lab_idempotency", "user_id"},
	} {
		if n := labCount(t, e, `SELECT COUNT(*) FROM `+col[0]+` WHERE `+col[1]+`=?`, uid); n > 0 {
			got[col[0]+"."+col[1]] = n
		}
	}
	return got
}

func TestLabAccountClaimKeepsLabWork(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	f.grant("user_dan", "admin")
	interim := f.e.uid("user_dan")
	// dan's work: a policy, an integrated change, a validated and promoted release, and a
	// private workspace with unshared saves.
	f.dan.do("PUT", f.base+"/policy", map[string]any{"expectedVersion": 0, "rules": []map[string]any{{"id": "r", "kind": "required_path", "path": "shared.txt"}}}, nil)
	pub := f.newIntChange(f.dan, "Published")
	f.mustIntegrate(f.dan, f.save(f.dan, pub.ID, pub.Head.ID, put("shared.txt", "public")))
	code, cand := f.dan.raw("POST", f.base+"/candidates", map[string]any{"baseChannelVersion": 1, "integrationVersion": f.intVersion()})
	if code != 201 {
		t.Fatalf("candidate: %d %v", code, cand)
	}
	if code, v := f.dan.raw("POST", f.base+"/candidates/"+cand["id"].(string)+"/validate", nil); code != 201 || v["status"] != "passed" {
		t.Fatalf("validate: %d %v", code, v)
	}
	if code, rel := f.dan.raw("POST", f.base+"/candidates/"+cand["id"].(string)+"/promote", map[string]any{"expectedChannelVersion": 1}); code != 201 {
		t.Fatalf("promote: %d %v", code, rel)
	}
	priv := f.newIntChange(f.dan, "Private")
	saveReq := map[string]any{"expectedHead": priv.Head.ID, "idempotencyKey": "claim-save", "operations": []map[string]any{put("secret.txt", "private source")}}
	code, saved := f.dan.raw("POST", f.base+"/changes/"+priv.ID+"/saves", saveReq)
	if code != 201 {
		t.Fatalf("save: %d %v", code, saved)
	}
	head := revID(saved["revision"])
	before := labFingerprint(t, f.e)
	if len(labRowsOf(t, f.e, interim)) == 0 {
		t.Fatal("fixture has no lab rows for the interim account")
	}

	legacy := labLegacyAccount(t, f.e, 99001)
	if err := f.e.srv.Auth.ClaimLegacyAccount(context.Background(), legacy, interim, 99001, "user_dan", "operator", map[string]any{"confirmation": "test"}); err != nil {
		t.Fatal(err)
	}

	// Nothing references the retired account; content and identities are unchanged.
	if left := labRowsOf(t, f.e, interim); len(left) != 0 {
		t.Fatalf("lab rows left on the retired account: %v", left)
	}
	if after := labFingerprint(t, f.e); after != before {
		t.Fatalf("claim changed lab content:\nbefore %s\nafter  %s", before, after)
	}
	// The same person (same token, now on the claimed account) still owns and edits the
	// private workspace; a lost-response retry still replays.
	var ch labChangeT
	if code := f.dan.do("GET", f.base+"/changes/"+priv.ID, nil, &ch); code != 200 || !ch.IsOwner || ch.Head == nil || ch.Head.ID != head {
		t.Fatalf("private change after claim: %d %+v", code, ch)
	}
	if _, c := f.file(f.dan, head, "secret.txt"); c != "private source" {
		t.Fatalf("private file after claim: %q", c)
	}
	if code, again := f.dan.raw("POST", f.base+"/changes/"+priv.ID+"/saves", saveReq); code != 201 || again["replayed"] != true || revID(again["revision"]) != head {
		t.Fatalf("retry after claim: %d %v", code, again)
	}
	saveReq["message"] = "changed body"
	if code, body := f.dan.raw("POST", f.base+"/changes/"+priv.ID+"/saves", saveReq); code != 409 || body["reason"] != "idempotency_mismatch" {
		t.Fatalf("key reuse after claim: %d %v", code, body)
	}
	next := f.save(f.dan, priv.ID, head, put("secret.txt", "edited after claim"))
	// Owner-only events stay the owner's; others still see nothing private.
	var evs struct{ Events []map[string]any }
	f.dan.do("GET", f.base+"/events", nil, &evs)
	privateSeen := false
	for _, ev := range evs.Events {
		privateSeen = privateSeen || ev["type"] == "change.saved" && ev["change"] == priv.ID
	}
	if !privateSeen {
		t.Fatal("owner lost their private events")
	}
	for name, c := range map[string]client{"carol": f.carol, "erin": f.erin} {
		if code, _ := c.raw("GET", f.base+"/changes/"+priv.ID, nil); code != 404 {
			t.Fatalf("%s reads the private change: %d", name, code)
		}
		for _, rev := range []string{head, next} {
			if code, _ := c.raw("GET", f.base+"/revisions/"+rev+"/file?path=secret.txt", nil); code != 404 {
				t.Fatalf("%s reads a private file: %d", name, code)
			}
		}
		var theirs struct{ Events []map[string]any }
		c.do("GET", f.base+"/events", nil, &theirs)
		for _, ev := range theirs.Events {
			if ev["change"] == priv.ID {
				t.Fatalf("%s sees a private event: %v", name, ev)
			}
		}
	}
	// Attribution follows the account.
	var hist struct{ History []labIntEntry }
	f.erin.do("GET", f.base+"/integration", nil, &hist)
	if e := hist.History[0]; e.Author == nil || e.Author.ID != legacy || e.IntegratedBy.ID != legacy {
		t.Fatalf("integration attribution: %+v", hist.History[0])
	}
	var l labOut
	f.erin.do("GET", f.base, nil, &l)
	if l.LatestRelease == nil || l.LatestRelease.PromotedBy.ID != legacy || l.CreatedBy.ID != f.e.uid("user_carol") {
		t.Fatalf("lab attribution: %+v", l)
	}
	var cv labCandOut
	f.erin.do("GET", f.base+"/candidates/"+cand["id"].(string), nil, &cv)
	if cv.CreatedBy.ID != legacy || cv.LatestValidation.RunBy.ID != legacy {
		t.Fatalf("candidate attribution: %+v", cv)
	}
}

// Both accounts used the same request key in the same lab: the claim is refused and
// nothing changes. Keys in other labs, or different keys, don't block it.
func TestLabAccountClaimRefusesRequestKeyClash(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	interim := f.e.uid("user_dan")
	ch := f.newIntChange(f.dan, "Work")
	code, saved := f.dan.raw("POST", f.base+"/changes/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head.ID, "idempotencyKey": "same-key", "operations": []map[string]any{put("a.txt", "a")}})
	if code != 201 {
		t.Fatalf("save: %d %v", code, saved)
	}
	legacy := labLegacyAccount(t, f.e, 99002)
	var lab int64
	f.e.srv.DB.QueryRow(`SELECT id FROM lab_labs`).Scan(&lab)
	// The legacy account's own acknowledged request with the same key in the same lab.
	if _, err := f.e.srv.DB.Exec(`INSERT INTO lab_idempotency(lab_id, user_id, key, request_hash, status, response, created_at) VALUES(?,?,?,?,201,'{}','t')`,
		lab, legacy, "same-key", "other-request"); err != nil {
		t.Fatal(err)
	}
	before := labFingerprint(t, f.e)
	err := f.e.srv.Auth.ClaimLegacyAccount(context.Background(), legacy, interim, 99002, "user_dan", "operator", map[string]any{"confirmation": "test"})
	if !errors.Is(err, auth.ErrNotClaimable) || !strings.Contains(err.Error(), "request key") {
		t.Fatalf("claim with clashing keys: %v", err)
	}
	// Rolled back: accounts, ownership, keys and content as before.
	var status, wid string
	f.e.srv.DB.QueryRow(`SELECT status, COALESCE(workos_user_id,'') FROM users WHERE id=?`, interim).Scan(&status, &wid)
	if status != "active" || wid != "user_dan" || labCount(t, f.e, `SELECT COUNT(*) FROM users WHERE id=? AND workos_user_id IS NULL`, legacy) != 1 {
		t.Fatalf("accounts changed: %s %s", status, wid)
	}
	if labCount(t, f.e, `SELECT COUNT(*) FROM lab_idempotency WHERE key='same-key'`) != 2 || labCount(t, f.e, `SELECT COUNT(*) FROM lab_changes WHERE owner_id=?`, interim) != 1 {
		t.Fatal("refused claim changed lab rows")
	}
	if labFingerprint(t, f.e) != before {
		t.Fatal("refused claim changed lab content")
	}
	if code, again := f.dan.raw("POST", f.base+"/changes/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head.ID, "idempotencyKey": "same-key", "operations": []map[string]any{put("a.txt", "a")}}); code != 201 || again["replayed"] != true {
		t.Fatalf("interim account's retry after a refused claim: %d %v", code, again)
	}
	if audited(t, f.e.srv, "account.claimed") != 0 {
		t.Fatal("refused claim audited as done")
	}

	// The same key in another lab, or another key here, doesn't clash.
	f.e.nativeRepo(f.carol, "other")
	f.carol.do("POST", "/api/repos/other/lab", map[string]any{}, nil)
	var otherLab int64
	f.e.srv.DB.QueryRow(`SELECT id FROM lab_labs WHERE id<>?`, lab).Scan(&otherLab)
	f.e.srv.DB.Exec(`UPDATE lab_idempotency SET lab_id=? WHERE user_id=?`, otherLab, legacy)
	f.e.srv.DB.Exec(`INSERT INTO lab_idempotency(lab_id, user_id, key, request_hash, status, response, created_at) VALUES(?,?,'legacy-only','h',201,'{}','t')`, lab, legacy)
	if err := f.e.srv.Auth.ClaimLegacyAccount(context.Background(), legacy, interim, 99002, "user_dan", "operator", map[string]any{"confirmation": "test"}); err != nil {
		t.Fatalf("claim without a clash: %v", err)
	}
	if n := labCount(t, f.e, `SELECT COUNT(*) FROM lab_idempotency WHERE user_id=?`, legacy); n != 3 {
		t.Fatalf("legacy account keys after claim: %d", n)
	}
	if code, again := f.dan.raw("POST", f.base+"/changes/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head.ID, "idempotencyKey": "same-key", "operations": []map[string]any{put("a.txt", "a")}}); code != 201 || again["replayed"] != true {
		t.Fatalf("retry after the claim: %d %v", code, again)
	}
}
