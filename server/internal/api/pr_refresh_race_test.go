package api

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

type refreshRace struct {
	e      *wenv
	carol  client
	h      *hosted
	pr     PR
	mirror string
	repo   int64
	first  string
	second string
}

func newRefreshRace(t *testing.T) *refreshRace {
	t.Helper()
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feat")
	first := h.commit(t, "feat.txt", "one\n", "feat one")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feat", "headRef": "feat", "baseRef": "main"}, &pr); code != 201 || pr.HeadSHA != first {
		t.Fatalf("PR: %d %+v", code, pr)
	}
	repo, err := e.srv.loadRepo(context.Background(), "name=?", "notes")
	if err != nil {
		t.Fatal(err)
	}
	r := &refreshRace{e: e, carol: carol, h: h, pr: pr, mirror: e.srv.MirrorRoot + "/" + mustMirror(t, e, "notes"), repo: repo.ID, first: first}
	if _, err := e.srv.DB.Exec(`CREATE TRIGGER refuse_revision BEFORE INSERT ON revisions BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	r.second = h.commit(t, "feat.txt", "two\n", "feat two")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	if _, err := e.srv.DB.Exec(`DROP TRIGGER refuse_revision`); err != nil {
		t.Fatal(err)
	}
	if head := r.head(t); head != first {
		t.Fatalf("setup: PR head %s, want the unrecorded push to leave %s", head, first)
	}
	return r
}

func (r *refreshRace) head(t *testing.T) string {
	t.Helper()
	var head string
	if err := r.e.srv.DB.QueryRow(`SELECT head_sha FROM prs WHERE id=?`, r.pr.ID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	return head
}

func (r *refreshRace) revision(t *testing.T, head string) (string, bool) {
	t.Helper()
	var mb string
	err := r.e.srv.DB.QueryRow(`SELECT base_sha FROM revisions WHERE pr_id=? AND head_sha=?`, r.pr.ID, head).Scan(&mb)
	return mb, err == nil
}

func (r *refreshRace) pauseAfterRead(t *testing.T) (paused <-chan struct{}, release func()) {
	t.Helper()
	p := make(chan struct{})
	gate := make(chan struct{})
	var once atomic.Bool
	hook := func(_ context.Context, stage string) error {
		if stage == "pr-refresh-read" && once.CompareAndSwap(false, true) {
			close(p)
			<-gate
		}
		return nil
	}
	r.e.srv.changeHook.Store(&hook)
	var released atomic.Bool
	rel := func() {
		if released.CompareAndSwap(false, true) {
			close(gate)
		}
	}
	t.Cleanup(func() {
		rel()
		r.e.srv.changeHook.Store(nil)
	})
	return p, rel
}

func (r *refreshRace) startRefresh() <-chan error {
	done := make(chan error, 1)
	go func() {
		code, body, err := reqJSON(context.Background(), r.carol, "POST", fmt.Sprintf("/api/prs/%d/refresh", r.pr.ID), nil, nil)
		if err == nil && code != 200 {
			err = fmt.Errorf("refresh: %d %s", code, body)
		}
		done <- err
	}()
	return done
}

func waitFor[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(hangGuard):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

func TestRefreshPausedAfterReadingGitKeepsNewerPushedHead(t *testing.T) {
	r := newRefreshRace(t)
	waiters := r.e.refLockWaiters(t, r.repo)
	paused, release := r.pauseAfterRead(t)
	refreshed := r.startRefresh()
	waitFor(t, paused, "the refresh to read Git")
	third := r.h.commit(t, "feat.txt", "three\n", "feat three")
	pushed := make(chan error, 1)
	go func() {
		out, err := gitAuth(t, r.h.clone, r.carol.token, "push", "-q", "origin", "feat")
		if err != nil {
			err = fmt.Errorf("push: %v\n%s", err, out)
		}
		pushed <- err
	}()
	var pushErr error
	pushDone := false
	select {
	case <-waiters:
	case pushErr = <-pushed:
		pushDone = true
	case <-time.After(hangGuard):
		t.Fatal("the push neither finished nor waited for the repository lock")
	}
	release()
	if err := waitFor(t, refreshed, "the paused refresh"); err != nil {
		t.Fatal(err)
	}
	if !pushDone {
		pushErr = waitFor(t, pushed, "the push")
	}
	if pushErr != nil {
		t.Fatal(pushErr)
	}
	if head := r.head(t); head != third {
		t.Fatalf("PR head %s after a paused refresh of %s raced a push of %s; want the newer push", head, r.second, third)
	}
	if _, ok := r.revision(t, third); !ok {
		t.Fatalf("no revision row for the pushed head %s", third)
	}
}

func TestRefreshDoesNotOverwriteAHeadRecordedWhileItWasPaused(t *testing.T) {
	r := newRefreshRace(t)
	third := r.h.commit(t, "feat.txt", "three\n", "feat three")
	mustGit(t, r.h.clone, r.carol.token, "push", "-q", "origin", "HEAD:refs/heads/side")
	base := gitIn(t, r.mirror, "rev-parse", "refs/heads/main")
	mb := gitIn(t, r.mirror, "merge-base", base, third)
	paused, release := r.pauseAfterRead(t)
	refreshed := r.startRefresh()
	waitFor(t, paused, "the refresh to read Git")
	gitIn(t, r.mirror, "update-ref", "refs/heads/feat", third, r.second)
	if _, err := r.e.srv.DB.Exec(`UPDATE prs SET head_sha=?, base_sha=?, merge_base=? WHERE id=?`, third, base, mb, r.pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.e.srv.DB.Exec(`INSERT INTO revisions(pr_id, head_sha, base_sha) VALUES(?,?,?)`, r.pr.ID, third, mb); err != nil {
		t.Fatal(err)
	}
	release()
	if err := waitFor(t, refreshed, "the paused refresh"); err != nil {
		t.Fatal(err)
	}
	if head := r.head(t); head != third {
		t.Fatalf("PR head %s after a paused refresh of %s; want %s, recorded while it was paused", head, r.second, third)
	}
	if _, ok := r.revision(t, r.second); ok {
		t.Fatalf("the stale refresh recorded a revision for %s after the head moved on", r.second)
	}
}

func TestRefreshRestoresAMissingRevisionRow(t *testing.T) {
	r := newRefreshRace(t)
	if code := r.carol.do("POST", fmt.Sprintf("/api/prs/%d/refresh", r.pr.ID), nil, nil); code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	var mb string
	r.e.srv.DB.QueryRow(`SELECT merge_base FROM prs WHERE id=?`, r.pr.ID).Scan(&mb)
	if head := r.head(t); head != r.second || mb == "" {
		t.Fatalf("setup: head %s merge base %q", head, mb)
	}
	if _, err := r.e.srv.DB.Exec(`DELETE FROM revisions WHERE pr_id=? AND head_sha=?`, r.pr.ID, r.second); err != nil {
		t.Fatal(err)
	}
	pin := fmt.Sprintf("refs/unbottle/pr/%d/%s", r.pr.ID, r.second)
	gitIn(t, r.mirror, "update-ref", "-d", pin)
	var out struct {
		Changed bool `json:"changed"`
	}
	if code := r.carol.do("POST", fmt.Sprintf("/api/prs/%d/refresh", r.pr.ID), nil, &out); code != 200 || !out.Changed {
		t.Fatalf("refresh: %d %+v", code, out)
	}
	got, ok := r.revision(t, r.second)
	if !ok || got != mb {
		t.Fatalf("revision row for %s: present %v base %q, want merge base %s", r.second, ok, got, mb)
	}
	if gitIn(t, r.mirror, "for-each-ref", pin) == "" {
		t.Fatal("the repaired head has no pin ref")
	}
	if code := r.carol.do("POST", fmt.Sprintf("/api/prs/%d/refresh", r.pr.ID), nil, &out); code != 200 || out.Changed {
		t.Fatalf("a second refresh with nothing to repair: %d %+v", code, out)
	}
}

func TestRefreshRacingBaseRetargetDoesNotFreezeOldMergeBase(t *testing.T) {
	r := newRefreshRace(t)
	mustGit(t, r.h.clone, r.carol.token, "checkout", "-q", "-b", "release", "feat~1")
	mustGit(t, r.h.clone, r.carol.token, "push", "-q", "origin", "release")
	mustGit(t, r.h.clone, r.carol.token, "checkout", "-q", "feat")
	newBase := gitIn(t, r.mirror, "rev-parse", "refs/heads/release")
	oldBase := gitIn(t, r.mirror, "rev-parse", "refs/heads/main")
	if newBase == oldBase {
		t.Fatalf("setup: release base %s equals main %s", newBase, oldBase)
	}
	wantMB := gitIn(t, r.mirror, "merge-base", newBase, r.second)
	if wantMB == oldBase {
		t.Fatalf("setup: merge base %s did not change", wantMB)
	}
	paused, release := r.pauseAfterRead(t)
	refreshed := r.startRefresh()
	waitFor(t, paused, "the refresh to read the old base")
	retargeted := make(chan int, 1)
	go func() {
		retargeted <- r.carol.do("PATCH", fmt.Sprintf("/api/prs/%d/meta", r.pr.ID), map[string]any{"baseRef": "release"}, nil)
	}()
	eventually(t, "retarget base_ref committed", func() bool {
		var b string
		return r.e.srv.DB.QueryRow(`SELECT base_ref FROM prs WHERE id=?`, r.pr.ID).Scan(&b) == nil && b == "release"
	})
	release()
	if err := waitFor(t, refreshed, "the paused refresh"); err != nil {
		t.Fatal(err)
	}
	if code := waitFor(t, retargeted, "the retarget request"); code != 200 {
		t.Fatalf("retarget: %d", code)
	}
	gotMB, ok := r.revision(t, r.second)
	if !ok || gotMB != wantMB {
		t.Fatalf("revision for %s has base %q (present=%v), want new merge base %s", r.second, gotMB, ok, wantMB)
	}
}
