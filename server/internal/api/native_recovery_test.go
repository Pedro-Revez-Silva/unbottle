package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// From the parent's integration review (2026-10-25), assertion unchanged. Stage the
// request-boundary interleaving: request A records its merge intent; request B's
// pre-merge reconciliation runs before A moves the ref; A then moves the ref but the
// process ends before its database completion. After restart, the same recovery routine
// must still discover the landed A result.
func TestParentRecoveryDoesNotLoseAnInFlightMergeIntent(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	base := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feature")
	head := h.commit(t, "feature.txt", "feature\n", "feature")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feature")
	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feature", "headRef": "feature"}, &pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	repo := mustRepo(t, e, "notes")
	m, err := e.srv.mirror(repo)
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.srv.DB.Exec(`INSERT INTO native_merges(tenant_id,repo_id,pr_id,method,base_ref,old_base,head_sha,new_sha) VALUES(?,?,?,?,?,?,?,?)`, repo.TenantID, repo.ID, pr.ID, "fast-forward", "refs/heads/main", base, head, head)
	if err != nil {
		t.Fatal(err)
	}
	intent, _ := result.LastInsertId()
	e.srv.recoverNativeMerges(auth.System(context.Background(), "second request pre-merge"), pr.ID)
	// Since migration 15 a request claims its intent, under the ref lock, right before
	// moving the ref (added to the staging; the assertions are the parent's).
	if err := e.srv.claimIntent(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateRefs(context.Background(), []gitx.RefUpdate{{Ref: "refs/heads/main", Old: base, New: head}}); err != nil {
		t.Fatal(err)
	}
	e.srv.recoverNativeMerges(auth.System(context.Background(), "restart"), 0)
	var state, intentState string
	if err := e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, pr.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.DB.QueryRow(`SELECT state FROM native_merges WHERE id=?`, intent).Scan(&intentState); err != nil {
		t.Fatal(err)
	}
	if state != "merged" || intentState != "done" {
		t.Fatalf("landed code lost recovery record: PR=%s intent=%s; base already at %s", state, intentState, head)
	}
	// Startup recovery (no request in flight) still completes it the same way.
	e.srv.recoverNativeMergesAtStartup(auth.System(context.Background(), "startup"))
	e.srv.DB.QueryRow(`SELECT state FROM native_merges WHERE id=?`, intent).Scan(&intentState)
	if intentState != "done" {
		t.Fatalf("startup recovery changed a completed intent: %s", intentState)
	}
}

// Real concurrent requests: several merges of the same PR over HTTP while live recovery
// runs alongside (as each merge's pre-merge reconciliation does). Exactly one merge wins;
// the PR is merged at the base tip; no intent is left pending; and no intent whose
// result landed is ever recorded as abandoned.
func TestConcurrentMergesAndLiveRecovery(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	repo := mustRepo(t, e, "notes")
	m, _ := e.srv.mirror(repo)
	for round := 0; round < 3; round++ {
		mustGit(t, h.clone, carol.token, "fetch", "-q", "origin")
		branch := fmt.Sprintf("f%d", round)
		mustGit(t, h.clone, "", "checkout", "-q", "-B", branch, "origin/main")
		head := h.commit(t, branch+".txt", branch+"\n", branch)
		mustGit(t, h.clone, carol.token, "push", "-q", "origin", branch)
		var pr PR
		if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": branch, "headRef": branch}, &pr); code != 201 {
			t.Fatalf("PR: %d", code)
		}
		var wg sync.WaitGroup
		codes := make([]int, 6)
		stop := make(chan struct{})
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					e.srv.recoverNativeMerges(auth.System(context.Background(), "concurrent"), pr.ID)
				}
			}
		}()
		for i := range codes {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				codes[i], _ = carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", pr.ID), map[string]any{"method": "merge", "expectedHeadSha": head})
			}(i)
		}
		wg.Wait()
		close(stop)
		wins := 0
		for _, c := range codes {
			switch c {
			case 200:
				wins++
			case 409:
			default:
				t.Fatalf("round %d: unexpected status %v", round, codes)
			}
		}
		if wins != 1 {
			t.Fatalf("round %d: %d merges won: %v", round, wins, codes)
		}
		main := refOf(t, e, "notes", "main")
		var state, mergedSHA string
		e.srv.DB.QueryRow(`SELECT state, merged_sha FROM prs WHERE id=?`, pr.ID).Scan(&state, &mergedSHA)
		if state != "merged" || mergedSHA != main {
			t.Fatalf("round %d: PR %s at %s, main at %s", round, state, mergedSHA, main)
		}
		// Losing requests can compute a byte-identical merge commit (same tree, parents,
		// author, message and second), so an abandoned intent may name the landed SHA;
		// what must hold is that the landed result has a completed intent.
		rows, _ := e.srv.DB.Query(`SELECT state, new_sha FROM native_merges WHERE pr_id=?`, pr.ID)
		done := 0
		doneSHA := map[string]bool{}
		var abandoned []string
		for rows.Next() {
			var st, sha string
			rows.Scan(&st, &sha)
			switch st {
			case "pending":
				t.Fatalf("round %d: intent left pending", round)
			case "done":
				done++
				doneSHA[sha] = true
			case "abandoned":
				abandoned = append(abandoned, sha)
			}
		}
		rows.Close()
		for _, sha := range abandoned {
			if m.SafeIsAncestor(context.Background(), sha, main) && !doneSHA[sha] {
				t.Fatalf("round %d: landed result %s has only an abandoned intent", round, sha)
			}
		}
		if done != 1 {
			t.Fatalf("round %d: %d intents done", round, done)
		}
	}
}

// From the parent's integration review (2026-10-25), assertion unchanged. A request can
// begin within the allowed identity lease and finish after it. A long-running upload must
// not turn that old request identity into a new grant.
func TestParentLongWriteRechecksExpiredIdentityLease(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	repo := mustRepo(t, e, "notes")
	m, err := e.srv.mirror(repo)
	if err != nil {
		t.Fatal(err)
	}
	head := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	e.wo.SetDown(true)
	e.advance(50 * time.Minute)
	id, err := e.srv.Auth.AuthenticateToken(context.Background(), carol.token)
	if err != nil {
		t.Fatalf("request should start within identity lease: %v", err)
	}
	ctx := auth.WithIdentity(context.Background(), id)
	e.advance(20 * time.Minute)
	if _, err := e.srv.Auth.AuthenticateToken(context.Background(), carol.token); err == nil {
		t.Fatal("control: a fresh request must fail after the identity lease")
	}
	_, err = e.srv.applyRefChanges(ctx, repo, m, nil, []gitx.RefUpdate{{Ref: "refs/heads/late", Old: gitx.NullOID, New: head}}, refWrite{Source: "push", Atomic: true})
	got, readErr := m.RefValue(context.Background(), "refs/heads/late")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err == nil || got != gitx.NullOID {
		t.Fatalf("expired identity lease allowed a late write: err=%v ref=%s", err, got)
	}
}

// The same over real Git HTTP: a push authenticated while WorkOS was fine stalls in the
// middle of its upload; WorkOS goes down and the identity lease runs out meanwhile; when
// the upload completes, the ref update is refused and nothing is created.
func TestPausedPushRecheckedAfterUpload(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	repo := mustRepo(t, e, "notes")
	m, _ := e.srv.mirror(repo)
	main := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "late")
	late := h.commit(t, "late.txt", "late\n", "late")
	cmd := exec.Command("git", "pack-objects", "--stdout", "--revs", "-q")
	cmd.Dir = h.clone
	cmd.Stdin = strings.NewReader(late + "\n^" + main + "\n")
	pack, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var cmds bytes.Buffer
	pktLine(&cmds, gitx.NullOID+" "+late+" refs/heads/late\x00report-status\n")
	cmds.WriteString("0000")
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", h.url+"/git-receive-pack", pr)
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	req.SetBasicAuth("unbottle", carol.token)
	type result struct {
		body string
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- result{string(b), resp.StatusCode, nil}
	}()
	pw.Write(cmds.Bytes())
	pw.Write(pack[:len(pack)/2])
	// The server has authenticated and is receiving the pack once its quarantine exists.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if q, _ := filepath.Glob(filepath.Join(m.Dir, "objects", "incoming-*")); len(q) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("push never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.wo.SetDown(true)
	e.advance(70 * time.Minute)
	pw.Write(pack[len(pack)/2:])
	pw.Close()
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.code != 200 || !strings.Contains(r.body, "ng refs/heads/late") || !strings.Contains(r.body, "verified") {
		t.Fatalf("push after the lease expired: %d %q", r.code, r.body)
	}
	if got, _ := m.RefValue(context.Background(), "refs/heads/late"); got != gitx.NullOID {
		t.Fatalf("late ref created: %s", got)
	}
	if q, _ := filepath.Glob(filepath.Join(m.Dir, "objects", "incoming-*")); len(q) != 0 {
		t.Fatalf("quarantine left behind: %v", q)
	}
}
