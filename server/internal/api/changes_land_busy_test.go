package api

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

func (f *changeFixture) landingOf(id string) string {
	var landing string
	f.e.srv.DB.QueryRow(`SELECT landing FROM changes WHERE id=?`, id).Scan(&landing)
	return landing
}

func (f *changeFixture) landAnswer(id, head string) busyAnswer {
	f.e.t.Helper()
	return f.dan.answerOf("POST", f.base+"/"+id+"/land", map[string]any{"expectedHead": head})
}

func (f *changeFixture) landedRecords(id string) int {
	var n int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action='change.landed' AND detail LIKE ?`, "%"+id+"%").Scan(&n)
	return n
}

type heldBody struct {
	io.Reader
	started chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (b *heldBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.resume
	})
	return b.Reader.Read(p)
}

func wantBusy(t *testing.T, what string, a busyAnswer) {
	t.Helper()
	if a.code != http.StatusServiceUnavailable || a.body["reason"] != "busy" || a.retryAfter != "1" || a.body["retryAfter"] != float64(1) {
		t.Fatalf("%s: %d %v (Retry-After %q), want 503 busy with Retry-After 1", what, a.code, a.body, a.retryAfter)
	}
}

func wantMoved(t *testing.T, what string, a busyAnswer, field, commit string) {
	t.Helper()
	if a.code != http.StatusAccepted || a.body["recorded"] != false || a.body[field] != commit || a.retryAfter != "1" {
		t.Fatalf("%s: %d %v (Retry-After %q), want 202 with %s %s and recorded false", what, a.code, a.body, a.retryAfter, field, commit)
	}
}

func (f *changeFixture) busyBeforeTheMove(t *testing.T, ch changeT) (busyAnswer, func()) {
	t.Helper()
	repo := mustRepo(t, f.e, "notes")
	unlock := f.e.srv.refLock.lock(repo.ID)
	done := make(chan busyAnswer, 1)
	go func() { done <- f.landAnswer(ch.ID, ch.Head) }()
	eventually(t, "the landing intent", func() bool { return f.landingOf(ch.ID) != "" })
	release := holdWriteLock(t, f.e.srv.DB)
	unlock()
	return <-done, release
}

func TestReproBusyBeforeTheMoveAnswersBusyAndTheQueueClearsTheIntent(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Before the move")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	before := f.tip()
	a, release := f.busyBeforeTheMove(t, ch)
	wantBusy(t, "a land stopped by a busy database before the move", a)
	if f.tip() != before {
		t.Fatal("a land answered busy moved the branch")
	}
	release()
	eventually(t, "the land queue to clear the intent with no land or restart", func() bool { return f.landingOf(ch.ID) == "" })
	if got := f.get(f.dan, ch.ID); got.State != "open" || f.tip() != before {
		t.Fatalf("after settling: %+v, tip moved %v", got, f.tip() != before)
	}
	if code, body := f.save(f.dan, ch.ID, ch.Head, put("b.txt", "b\n")); code != 201 {
		t.Fatalf("a save after the intent was settled: %d %v", code, body)
	}
	head := f.get(f.dan, ch.ID).Head
	if code, body := f.land(f.dan, ch.ID, head); code != 200 || f.landedRecords(ch.ID) != 1 {
		t.Fatalf("the land sent again: %d %v, %d records", code, body, f.landedRecords(ch.ID))
	}
}

func TestReproBusyAfterTheMoveAnswersAcceptedAndRecordsOnce(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "After the move")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	before := f.tip()
	var release func()
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		switch stage {
		case "land-commit":
			return errInjected
		case "land-record":
			once.Do(func() { release = holdWriteLock(t, f.e.srv.DB) })
		}
		return nil
	})
	a := f.landAnswer(ch.ID, ch.Head)
	moved := f.tip()
	if moved == before {
		t.Fatal("the branch did not move")
	}
	wantMoved(t, "a land whose record meets a busy database", a, "commit", moved)
	f.e.srv.changeHook.Store(nil)
	start := time.Now()
	again := f.landAnswer(ch.ID, ch.Head)
	wantMoved(t, "the same land while the database stays busy", again, "commit", moved)
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("the same-head retry waited %s for the database", waited)
	}
	release()
	eventually(t, "the land queue to record the land", func() bool { return f.get(f.dan, ch.ID).State == "landed" })
	if got := f.get(f.dan, ch.ID); got.LandedCommit != moved || f.landedRecords(ch.ID) != 1 || f.tip() != moved {
		t.Fatalf("recorded as %+v with %d records, tip %s, want %s once", got, f.landedRecords(ch.ID), f.tip(), moved)
	}
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 || body["replayed"] != true || body["commit"] != moved {
		t.Fatalf("the same land once recorded: %d %v", code, body)
	}
}

func TestLandAnIdleIntentIsRefusedRetryablyAndNudgesTheQueue(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Idle intent")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	if _, err := f.e.srv.DB.Exec(`UPDATE changes SET landing=? WHERE id=?`, ch.Head, ch.ID); err != nil {
		t.Fatal(err)
	}
	release := holdWriteLock(t, f.e.srv.DB)
	save := f.dan.answerOf("POST", f.base+"/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head, "idempotencyKey": nextKey(), "operations": []any{put("b.txt", "b\n")}})
	if save.code != 409 || save.body["reason"] != "landing" || save.retryAfter != "1" {
		t.Fatalf("a save meeting an intent no land is working on: %d %v", save.code, save.body)
	}
	abandon := f.dan.answerOf("POST", f.base+"/"+ch.ID+"/abandon", nil)
	if abandon.code != 409 || abandon.body["reason"] != "landing" || abandon.retryAfter != "1" {
		t.Fatalf("an abandon meeting an intent no land is working on: %d %v", abandon.code, abandon.body)
	}
	release()
	eventually(t, "the nudged queue to clear the intent", func() bool { return f.landingOf(ch.ID) == "" })
	if code, body := f.save(f.dan, ch.ID, ch.Head, put("b.txt", "b\n")); code != 201 {
		t.Fatalf("the save sent again: %d %v", code, body)
	}
}

func TestReproUnknownOutcomeIsNeverConfirmedForAnotherHead(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Two heads")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	first := ch.Head
	a, release := f.busyBeforeTheMove(t, ch)
	wantBusy(t, "the first land", a)
	release()
	eventually(t, "the intent cleared", func() bool { return f.landingOf(ch.ID) == "" })
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "b\n"))
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 {
		t.Fatalf("second land: %d %v", code, body)
	}
	again := f.landAnswer(ch.ID, first)
	if again.code != 409 || again.body["reason"] != "change_closed" || again.body["head"] != ch.Head || again.body["head"] == first {
		t.Fatalf("the first caller's land sent again: %d %v, want change_closed with head %s", again.code, again.body, ch.Head)
	}
}

func TestLandUnknownMoveIsSettledFromTheBranchAndAnsweredForItsOwnHead(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Unknown")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("u.txt", "u\n"))
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		var err error
		if stage == "land-ack" {
			once.Do(func() { err = errInjected })
		}
		return err
	})
	a := f.landAnswer(ch.ID, ch.Head)
	if a.code != 503 || a.body["reason"] != "unavailable" || a.retryAfter != "1" || strings.Contains(fmt.Sprint(a.body["error"]), "nothing") {
		t.Fatalf("an unknown outcome: %d %v", a.code, a.body)
	}
	moved := f.tip()
	eventually(t, "the queue to record the move it found on the branch", func() bool { return f.get(f.dan, ch.ID).State == "landed" })
	if got := f.get(f.dan, ch.ID); got.LandedCommit != moved || got.Head != ch.Head || f.landedRecords(ch.ID) != 1 {
		t.Fatalf("settled as %+v with %d records, tip %s", got, f.landedRecords(ch.ID), moved)
	}
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 || body["replayed"] != true || body["commit"] != moved {
		t.Fatalf("the same land once settled: %d %v", code, body)
	}
}

func TestReview4RetryAnswersWithoutWaitingForBackgroundSettlement(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Sweep delay")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("sweep.txt", "one\n"))
	unblock := sync.OnceFunc(f.blockLandedRecord())
	defer unblock()
	sweep := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-settle" {
			once.Do(func() {
				close(sweep)
				<-resume
			})
		}
		return nil
	})
	initial := f.landAnswer(ch.ID, ch.Head)
	moved := f.tip()
	wantMoved(t, "initial land", initial, "commit", moved)
	<-sweep
	done := make(chan busyAnswer, 1)
	go func() { done <- f.landAnswer(ch.ID, ch.Head) }()
	select {
	case retry := <-done:
		wantMoved(t, "same-head retry while a sweep is stalled", retry, "commit", moved)
	case <-time.After(3 * time.Second):
		release()
		t.Fatalf("the retry waited for unrelated background settlement: %v", <-done)
	}
	release()
	unblock()
	eventually(t, "the record", func() bool { return f.get(f.dan, ch.ID).State == "landed" })
	if f.landedRecords(ch.ID) != 1 {
		t.Fatalf("%d landed records", f.landedRecords(ch.ID))
	}
}

func TestReview4ShutdownTellsAQueuedRetryItsHeadMoved(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Stopping")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("stopping.txt", "one\n"))
	unblock := sync.OnceFunc(f.blockLandedRecord())
	defer unblock()
	record := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-ack" {
			once.Do(func() {
				close(record)
				<-resume
			})
		}
		return nil
	})
	first := make(chan busyAnswer, 1)
	go func() { first <- f.landAnswer(ch.ID, ch.Head) }()
	<-record
	moved := f.tip()
	second := make(chan busyAnswer, 1)
	go func() { second <- f.landAnswer(ch.ID, ch.Head) }()
	eng := f.e.srv.changes.Load()
	repo := mustRepo(t, f.e, "notes")
	eventually(t, "same-head retry to enqueue", func() bool {
		eng.qmu.Lock()
		defer eng.qmu.Unlock()
		q := eng.queues[landKey(repo, "main")]
		return q != nil && len(q.jobs) == 1
	})
	stopped := make(chan struct{})
	go func() { f.e.srv.DisableChanges(); close(stopped) }()
	<-eng.stop
	release()
	initial, retry := <-first, <-second
	<-stopped
	wantMoved(t, "initial land", initial, "commit", moved)
	wantMoved(t, "same-head retry queued at shutdown", retry, "commit", moved)
}

func TestReview4ShutdownAnswersAnUnmovedQueuedLandUnavailableWithoutClaimingNothingLanded(t *testing.T) {
	f := newChangeFixture(t)
	held := f.create(f.dan, "Held")
	held = f.mustSave(f.dan, held.ID, held.Head, put("held.txt", "one\n"))
	queued := f.create(f.dan, "Queued")
	queued = f.mustSave(f.dan, queued.ID, queued.Head, put("queued.txt", "one\n"))
	before := f.tip()
	in := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-copied" {
			once.Do(func() { close(in); <-resume })
		}
		return nil
	})
	first := make(chan busyAnswer, 1)
	go func() { first <- f.landAnswer(held.ID, held.Head) }()
	<-in
	second := make(chan busyAnswer, 1)
	go func() { second <- f.landAnswer(queued.ID, queued.Head) }()
	f.e.landQueued(t)
	eng := f.e.srv.changes.Load()
	stopped := make(chan struct{})
	go func() { f.e.srv.DisableChanges(); close(stopped) }()
	<-eng.stop
	release()
	a, b := <-first, <-second
	<-stopped
	for name, ans := range map[string]busyAnswer{"the running land": a, "the queued land": b} {
		if ans.code != 503 || ans.body["reason"] != "unavailable" || ans.retryAfter != "1" || strings.Contains(fmt.Sprint(ans.body["error"]), "nothing was landed") {
			t.Fatalf("%s at shutdown: %d %v", name, ans.code, ans.body)
		}
	}
	if f.tip() != before {
		t.Fatal("a land moved the branch after changes stopped")
	}
}

func TestReview4StartupKeepsChangesAndRetriesAfterAGitFailure(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Restart")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("restart.txt", "one\n"))
	f.e.srv.DisableChanges()
	if _, err := f.e.srv.DB.Exec("UPDATE changes SET landing=? WHERE id=?", ch.Head, ch.ID); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		var err error
		if stage == "land-inspect" {
			once.Do(func() { err = errInjected })
		}
		return err
	})
	t.Cleanup(f.e.srv.DisableChanges)
	if err := f.e.srv.EnableChanges(context.Background()); err != nil || f.e.srv.changes.Load() == nil {
		t.Fatalf("one Git inspection error at start-up: %v, engine %v", err, f.e.srv.changes.Load() != nil)
	}
	eventually(t, "the retry to settle the intent once Git answers", func() bool { return f.landingOf(ch.ID) == "" })
	if got := f.get(f.dan, ch.ID); got.State != "open" {
		t.Fatalf("after the retry: %+v", got)
	}
}

func TestReview4ReviewedRetryAfterQueueRecordsItAnswersOK(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Review retry")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("review-retry.txt", "one\n"))
	rev := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	sha := f.pr(f.erin, rev.PR).HeadSHA
	unblock := sync.OnceFunc(f.blockLandedRecord())
	defer unblock()
	merge := func(body map[string]any) busyAnswer {
		return f.carol.answerOf("POST", fmt.Sprintf("/api/prs/%d/merge", rev.PR), body)
	}
	pinned := map[string]any{"method": "land", "expectedHeadSha": sha}
	initial := merge(pinned)
	moved := f.tip()
	wantMoved(t, "initial merge", initial, "sha", moved)
	if again := merge(pinned); again.code != http.StatusAccepted || again.body["sha"] != moved {
		t.Fatalf("the same merge while its record is pending: %d %v", again.code, again.body)
	}
	unblock()
	eventually(t, "the review to be recorded", func() bool {
		state, _ := f.prState(rev.PR)
		return state == "merged"
	})
	retry := merge(pinned)
	if retry.code != http.StatusOK || retry.body["sha"] != moved || retry.body["replayed"] != true {
		t.Fatalf("same reviewed merge after recording = %d %v", retry.code, retry.body)
	}
	if other := merge(map[string]any{"method": "land", "expectedHeadSha": ch.Base}); other.code != 409 || other.body["reason"] != "review_changed" {
		t.Fatalf("a merge pinned to another head of the merged review: %d %v", other.code, other.body)
	}
	closedCh := f.create(f.dan, "Closed review")
	closedCh = f.mustSave(f.dan, closedCh.ID, closedCh.Head, put("closed.txt", "one\n"))
	cr := f.mustReview(f.dan, closedCh.ID, closedCh.Head, 201)
	csha := f.pr(f.erin, cr.PR).HeadSHA
	if code := f.carol.do("PATCH", fmt.Sprintf("/api/prs/%d", cr.PR), map[string]any{"state": "closed"}, nil); code != 200 {
		t.Fatalf("close: %d", code)
	}
	if a := f.carol.answerOf("POST", fmt.Sprintf("/api/prs/%d/merge", cr.PR), map[string]any{"method": "land", "expectedHeadSha": csha}); a.code != 409 || a.body["reason"] != "review_changed" {
		t.Fatalf("a pinned merge of a closed review: %d %v", a.code, a.body)
	}
}

func TestReview4BusyTargetLookupBeforeMoveAnswersBusy(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Before dequeue")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("before-dequeue.txt", "one\n"))
	before := f.tip()
	f.e.srv.DB.SetMaxIdleConns(0)
	t.Cleanup(func() { f.e.srv.DB.SetMaxIdleConns(2) })
	body := &heldBody{Reader: strings.NewReader(`{"expectedHead":"` + ch.Head + `"}`), started: make(chan struct{}), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(body.resume) })
	defer resume()
	req := httptest.NewRequest("POST", f.base+"/"+ch.ID+"/land", body)
	req.Header.Set("Authorization", "Bearer "+f.dan.token)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		f.e.srv.Routes().ServeHTTP(rec, req)
		close(done)
	}()
	<-body.started
	release, err := holdExclusiveLock(t, f.e.srv.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	resume()
	<-done
	release()
	if f.tip() != before {
		t.Fatal("a land that failed before the move moved the branch")
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), `"reason":"busy"`) {
		t.Fatalf("exclusive SQLite lock before the move: %d %s", rec.Code, rec.Body.String())
	}
	if f.landingOf(ch.ID) != "" {
		t.Fatal("a busy answer before the move left an intent")
	}
}

func TestReview4ClosingAReviewWhileItsMergeIsPendingKeepsTheMerge(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Reviewed merge pending")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("merged-then-closed.txt", "one\n"))
	rev := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	sha := f.pr(f.erin, rev.PR).HeadSHA
	unblock := sync.OnceFunc(f.blockLandedRecord())
	defer unblock()
	prPath := fmt.Sprintf("/api/prs/%d", rev.PR)
	a := f.carol.answerOf("POST", prPath+"/merge", map[string]any{"method": "land", "expectedHeadSha": sha})
	wantMoved(t, "initial merge", a, "sha", f.tip())
	closed := f.carol.answerOf("PATCH", prPath, map[string]any{"state": "closed"})
	if closed.code != 409 || closed.body["reason"] != "landing" {
		t.Fatalf("closing a review whose merge is pending: %d %v", closed.code, closed.body)
	}
	unblock()
	eventually(t, "the change's record to settle", func() bool { return f.get(f.dan, ch.ID).State == "landed" })
	if state, merged := f.prState(rev.PR); state != "merged" || merged != a.body["sha"] {
		t.Fatalf("accepted merge SHA %s but PR record is state=%s, merged_sha=%q", a.body["sha"], state, merged)
	}
	if again := f.carol.answerOf("PATCH", prPath, map[string]any{"state": "closed"}); again.code != 409 {
		t.Fatalf("closing a merged review: %d %v", again.code, again.body)
	}
}

func TestReview4CommittedLandAnswersOKWhenReadbackWouldBeBusy(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Readback")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("readback.txt", "one\n"))
	before := f.tip()
	s := f.e.srv
	s.DB.SetMaxIdleConns(0)
	t.Cleanup(func() { s.DB.SetMaxIdleConns(2) })
	var release func()
	var held error
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-committed" {
			once.Do(func() { release, held = holdExclusiveLock(t, s.DB) })
		}
		return nil
	})
	answer := f.landAnswer(ch.ID, ch.Head)
	if release != nil {
		release()
	}
	if held != nil || release == nil {
		t.Fatalf("taking the exclusive lock after the commit: %v (taken %v)", held, release != nil)
	}
	moved := f.tip()
	if moved == before || f.landedRecords(ch.ID) != 1 {
		t.Fatalf("the land did not move and record exactly once, before=%s after=%s", before, moved)
	}
	if answer.code != http.StatusOK || answer.body["commit"] != moved || answer.body["replayed"] != false {
		t.Fatalf("branch moved to %s and record committed once, but land answered %d %v", moved, answer.code, answer.body)
	}
	if ch, ok := answer.body["change"].(map[string]any); !ok || ch["state"] != "landed" || ch["landedCommit"] != moved {
		t.Fatalf("the answer's change: %v", answer.body["change"])
	}
}

func TestReview4StartupSettlementNeverWritesAfterDisableReturns(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Restart and stop")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("restart-stop.txt", "one\n"))
	s := f.e.srv
	s.DisableChanges()
	if _, err := s.DB.Exec("UPDATE changes SET landing=? WHERE id=?", ch.Head, ch.ID); err != nil {
		t.Fatal(err)
	}
	inspecting := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-inspect" {
			once.Do(func() { close(inspecting); <-resume })
		}
		return nil
	})
	enabled := make(chan error, 1)
	go func() { enabled <- s.EnableChanges(context.Background()) }()
	<-inspecting
	disabled := make(chan struct{})
	go func() { s.DisableChanges(); close(disabled) }()
	select {
	case <-disabled:
		t.Fatal("DisableChanges returned while start-up settlement was still running")
	case <-time.After(250 * time.Millisecond):
	}
	release()
	<-enabled
	<-disabled
	if f.landingOf(ch.ID) == "" {
		t.Fatal("start-up settlement cleared the intent after changes were stopped")
	}
}

type fakeTimer struct {
	fire    func()
	stopped bool
}

func (t *fakeTimer) Stop() bool {
	was := !t.stopped
	t.stopped = true
	return was
}

func TestLandRetryTimerGenerationKeepsOnePendingTimerPerBranch(t *testing.T) {
	f := newChangeFixture(t)
	s := f.e.srv
	eng := s.changes.Load()
	var mu sync.Mutex
	var timers []*fakeTimer
	eng.qmu.Lock()
	eng.afterFunc = func(_ time.Duration, fn func()) landTimer {
		mu.Lock()
		defer mu.Unlock()
		ft := &fakeTimer{fire: fn}
		timers = append(timers, ft)
		return ft
	}
	eng.qmu.Unlock()
	seed := simSeed(t)
	t.Logf("SIM_SEED=%d", seed)
	rng := rand.New(rand.NewPCG(seed, seed+1))
	repo := mustRepo(t, f.e, "notes")
	pending := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, ft := range timers {
			if !ft.stopped {
				n++
			}
		}
		return n
	}
	eng.qmu.Lock()
	q := eng.queueLocked(repo, "nowhere")
	s.armRetryLocked(eng, q)
	old := timers[0]
	s.armRetryLocked(eng, q)
	replacement := q.timer
	eng.qmu.Unlock()
	if pending() != 1 || !old.stopped {
		t.Fatalf("re-arming left %d pending timers", pending())
	}
	old.fire()
	eng.qmu.Lock()
	detached := q.timer != replacement
	eng.qmu.Unlock()
	if detached {
		t.Fatal("an expired timer's callback detached its replacement")
	}
	if pending() != 1 {
		t.Fatalf("%d pending timers after a stale callback, want 1", pending())
	}
	for i := 0; i < 50; i++ {
		eng.qmu.Lock()
		if rng.IntN(2) == 0 {
			s.armRetryLocked(eng, q)
		} else if q.timer != nil {
			q.cancelRetry()
		}
		eng.qmu.Unlock()
		if n := pending(); n > 1 {
			t.Fatalf("step %d: %d pending timers", i, n)
		}
		mu.Lock()
		stale := timers[rng.IntN(len(timers))]
		mu.Unlock()
		if stale.stopped {
			stale.fire()
		}
		if n := pending(); n > 1 {
			t.Fatalf("step %d after a stale callback: %d pending timers", i, n)
		}
	}
	eng.qmu.Lock()
	if q.timer == nil {
		s.armRetryLocked(eng, q)
	}
	cur := q.timer
	eng.qmu.Unlock()
	if ft, ok := cur.(*fakeTimer); ok {
		ft.fire()
		eventually(t, "the timer's pass to finish", func() bool {
			eng.qmu.Lock()
			defer eng.qmu.Unlock()
			return !q.settling
		})
	}
	eng.qmu.Lock()
	gone := eng.queues[landKey(repo, "nowhere")] == nil
	eng.qmu.Unlock()
	if !gone {
		t.Fatal("an idle branch with no pending timer kept its queue")
	}
}

func simSeed(t *testing.T) uint64 {
	if v := os.Getenv("SIM_SEED"); v != "" {
		seed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("SIM_SEED: %v", err)
		}
		return seed
	}
	return uint64(time.Now().UnixNano())
}

type simLand struct {
	change string
	head   string
	code   int
	commit string
	reason string
	landed string
}

func TestSimLandsUnderBusyBurstsHoldTheirInvariants(t *testing.T) {
	seed := simSeed(t)
	t.Logf("SIM_SEED=%d", seed)
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	f := newChangeFixture(t)
	start := f.tip()
	const changes = 6
	ids := make([]string, changes)
	heads := make([]string, changes)
	prs := map[int]int64{}
	for i := range ids {
		ch := f.create(f.dan, fmt.Sprintf("sim %d", i))
		ch = f.mustSave(f.dan, ch.ID, ch.Head, put(fmt.Sprintf("sim/%d.txt", i), fmt.Sprintf("v0 %d\n", i)))
		ids[i], heads[i] = ch.ID, ch.Head
		if rng.IntN(3) == 0 {
			prs[i] = f.mustReview(f.dan, ch.ID, ch.Head, 201).PR
		}
	}
	var faults atomic.Int64
	var burst sync.Mutex
	var releaseBurst func()
	var commitFails, ackFails atomic.Int64
	commitFails.Store(int64(rng.IntN(3)))
	ackFails.Store(int64(rng.IntN(2)))
	f.hook(func(_ context.Context, stage string) error {
		switch stage {
		case "land-commit":
			if commitFails.Add(-1) >= 0 {
				faults.Add(1)
				return errInjected
			}
		case "land-ack":
			if ackFails.Add(-1) >= 0 {
				faults.Add(1)
				return errInjected
			}
		}
		return nil
	})
	var answers []simLand
	var amu sync.Mutex
	record := func(l simLand) {
		amu.Lock()
		answers = append(answers, l)
		amu.Unlock()
	}
	land := func(i int, head string) {
		a := f.landAnswer(ids[i], head)
		l := simLand{change: ids[i], head: head, code: a.code}
		l.reason, _ = a.body["reason"].(string)
		switch a.code {
		case 200:
			l.commit, _ = a.body["commit"].(string)
		case 202:
			l.commit, _ = a.body["commit"].(string)
		case 409:
			l.landed, _ = a.body["head"].(string)
		}
		record(l)
	}
	steps := 14 + rng.IntN(8)
	longAt := rng.IntN(steps / 2)
	var wg sync.WaitGroup
	for step := 0; step < steps; step++ {
		i := rng.IntN(changes)
		switch op := rng.IntN(10); {
		case step == longAt:
			burst.Lock()
			if releaseBurst != nil {
				releaseBurst()
				releaseBurst = nil
			}
			releaseBurst = holdWriteLock(t, f.e.srv.DB)
			faults.Add(1)
			rel := releaseBurst
			time.AfterFunc(time.Duration(5500+rng.IntN(1500))*time.Millisecond, func() {
				burst.Lock()
				rel()
				if releaseBurst != nil {
					releaseBurst = nil
				}
				burst.Unlock()
			})
			burst.Unlock()
			for k := 0; k < 3; k++ {
				j, head := rng.IntN(changes), ""
				head = heads[j]
				wg.Add(1)
				go func() { defer wg.Done(); land(j, head) }()
			}
		case op < 4:
			head := heads[i]
			wg.Add(1)
			go func() { defer wg.Done(); land(i, head) }()
		case op < 6:
			code, body := f.save(f.dan, ids[i], heads[i], put(fmt.Sprintf("sim/%d.txt", i), fmt.Sprintf("v%d %d\n", step, i)))
			if code == 201 {
				if ch, ok := body["change"].(map[string]any); ok {
					heads[i] = ch["head"].(string)
				}
			}
		case op < 7:
			if pr, ok := prs[i]; ok {
				f.carol.answerOf("PATCH", fmt.Sprintf("/api/prs/%d", pr), map[string]any{"state": "closed"})
			}
		case op < 9:
			burst.Lock()
			if releaseBurst == nil {
				releaseBurst = holdWriteLock(t, f.e.srv.DB)
				faults.Add(1)
				hold := time.Duration(200+rng.IntN(1500)) * time.Millisecond
				rel := releaseBurst
				time.AfterFunc(hold, func() {
					burst.Lock()
					rel()
					if releaseBurst != nil {
						releaseBurst = nil
					}
					burst.Unlock()
				})
			}
			burst.Unlock()
		default:
			head := heads[i]
			wg.Add(1)
			go func() { defer wg.Done(); land(i, head) }()
			wg.Add(1)
			go func() { defer wg.Done(); land(i, head) }()
		}
		time.Sleep(time.Duration(rng.IntN(120)) * time.Millisecond)
	}
	wg.Wait()
	burst.Lock()
	if releaseBurst != nil {
		releaseBurst()
		releaseBurst = nil
	}
	burst.Unlock()
	f.e.srv.changeHook.Store(nil)
	eventually(t, "every land intent to settle once the database is free", func() bool {
		return changeCount(t, f.e, `SELECT COUNT(*) FROM changes WHERE landing<>''`) == 0
	})
	tip := f.tip()
	landedCommits := map[string]bool{}
	for _, id := range ids {
		var state, landed, head string
		f.e.srv.DB.QueryRow(`SELECT state, landed_commit, head FROM changes WHERE id=?`, id).Scan(&state, &landed, &head)
		n := f.landedRecords(id)
		switch {
		case n > 1:
			t.Fatalf("seed %d: %s has %d landed records", seed, id, n)
		case state == "landed" && n != 1:
			t.Fatalf("seed %d: %s is landed with %d records", seed, id, n)
		case state != "landed" && n != 0:
			t.Fatalf("seed %d: %s is %s with %d landed records", seed, id, state, n)
		}
		if state == "landed" {
			if landedOn, err := landedOn(context.Background(), notesMirror(t, f), landed, tip); err != nil || !landedOn {
				t.Fatalf("seed %d: %s landed as %s, which is not on main at %s", seed, id, landed, tip)
			}
			landedCommits[landed] = true
		}
	}
	commits := strings.Fields(gitIn(t, f.mainDir(), "rev-list", start+".."+tip))
	if len(commits) != len(landedCommits) {
		t.Fatalf("seed %d: %d commits on main since the start, %d recorded lands", seed, len(commits), len(landedCommits))
	}
	for _, c := range commits {
		if !landedCommits[c] {
			t.Fatalf("seed %d: commit %s on main is no change's recorded land", seed, c)
		}
	}
	for _, l := range answers {
		var state, landed, head string
		f.e.srv.DB.QueryRow(`SELECT state, landed_commit, head FROM changes WHERE id=?`, l.change).Scan(&state, &landed, &head)
		switch {
		case l.code == 500:
			t.Fatalf("seed %d: a land answered a generic 500: %+v", seed, l)
		case (l.code == 200 || l.code == 202) && (state != "landed" || head != l.head || landed != l.commit):
			t.Fatalf("seed %d: a land of %s at %s was confirmed as %s, but the change is %s at head %s landed as %s", seed, l.change, l.head, l.commit, state, head, landed)
		case l.code == 409 && l.reason == "change_closed" && state == "landed" && l.landed != head:
			t.Fatalf("seed %d: change_closed named head %s, but %s landed", seed, l.landed, head)
		case l.code == 503 && l.reason != "busy" && l.reason != "unavailable":
			t.Fatalf("seed %d: a 503 without a retry reason: %+v", seed, l)
		}
	}
	for i, pr := range prs {
		var state, merged string
		f.e.srv.DB.QueryRow(`SELECT state, merged_sha FROM prs WHERE id=?`, pr).Scan(&state, &merged)
		var chState, landed string
		f.e.srv.DB.QueryRow(`SELECT state, landed_commit FROM changes WHERE id=?`, ids[i]).Scan(&chState, &landed)
		if chState == "landed" && state == "merged" && merged != landed {
			t.Fatalf("seed %d: PR %d merged as %s, change landed as %s", seed, pr, merged, landed)
		}
		if chState == "landed" && state == "closed" && merged != "" {
			t.Fatalf("seed %d: PR %d closed with merged_sha %s", seed, pr, merged)
		}
	}
	t.Logf("seed %d: %d steps, %d answers, %d faults, %d lands recorded", seed, steps, len(answers), faults.Load(), len(landedCommits))
}

func notesMirror(t *testing.T, f *changeFixture) *gitx.Mirror {
	t.Helper()
	m, err := f.e.srv.mirror(mustRepo(t, f.e, "notes"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestReviewedMergeBindsPendingAndRecordedOutcomesToReviewRevision(t *testing.T) {
	f := newChangeFixture(t)
	ch1 := f.create(f.dan, "Stale pin vs newer review")
	ch1 = f.mustSave(f.dan, ch1.ID, ch1.Head, put("pin1.txt", "one\n"))
	rev1 := f.mustReview(f.dan, ch1.ID, ch1.Head, 201)
	shaA := f.pr(f.erin, rev1.PR).HeadSHA
	prPath1 := fmt.Sprintf("/api/prs/%d", rev1.PR)
	body1 := &heldBody{Reader: strings.NewReader(`{"method":"land","expectedHeadSha":"` + shaA + `"}`), started: make(chan struct{}), resume: make(chan struct{})}
	resume1 := sync.OnceFunc(func() { close(body1.resume) })
	defer resume1()
	req1 := httptest.NewRequest("POST", prPath1+"/merge", body1)
	req1.Header.Set("Authorization", "Bearer "+f.carol.token)
	rec1 := httptest.NewRecorder()
	done1 := make(chan struct{})
	go func() {
		f.e.srv.Routes().ServeHTTP(rec1, req1)
		close(done1)
	}()
	<-body1.started
	if c := f.carol.answerOf("PATCH", prPath1, map[string]any{"state": "closed"}); c.code != 200 {
		t.Fatalf("close review: %d %v", c.code, c.body)
	}
	f.mustReview(f.dan, ch1.ID, ch1.Head, 200)
	shaB := f.pr(f.erin, rev1.PR).HeadSHA
	if shaB == shaA {
		if _, err := f.e.srv.DB.Exec(`UPDATE prs SET head_sha=? WHERE id=?`, strings.Repeat("b", 40), rev1.PR); err != nil {
			t.Fatal(err)
		}
		shaB = strings.Repeat("b", 40)
	}
	unblock1 := sync.OnceFunc(f.blockLandedRecord())
	defer unblock1()
	mB := f.carol.answerOf("POST", prPath1+"/merge", map[string]any{"method": "land", "expectedHeadSha": shaB})
	if mB.code != http.StatusAccepted {
		t.Fatalf("merge B = %d %v", mB.code, mB.body)
	}
	resume1()
	<-done1
	if rec1.Code != http.StatusConflict {
		t.Fatalf("stale review pin A answered %d %s while B was pending, want 409", rec1.Code, rec1.Body.String())
	}
	unblock1()
	eventually(t, "review 1 settlement", func() bool { return f.get(f.dan, ch1.ID).State == "landed" })

	ch2 := f.create(f.dan, "Paused retry replays after commit")
	ch2 = f.mustSave(f.dan, ch2.ID, ch2.Head, put("pin2.txt", "two\n"))
	rev2 := f.mustReview(f.dan, ch2.ID, ch2.Head, 201)
	sha2 := f.pr(f.erin, rev2.PR).HeadSHA
	prPath2 := fmt.Sprintf("/api/prs/%d", rev2.PR)
	body2 := &heldBody{Reader: strings.NewReader(`{"method":"land","expectedHeadSha":"` + sha2 + `"}`), started: make(chan struct{}), resume: make(chan struct{})}
	resume2 := sync.OnceFunc(func() { close(body2.resume) })
	defer resume2()
	req2 := httptest.NewRequest("POST", prPath2+"/merge", body2)
	req2.Header.Set("Authorization", "Bearer "+f.carol.token)
	rec2 := httptest.NewRecorder()
	done2 := make(chan struct{})
	go func() {
		f.e.srv.Routes().ServeHTTP(rec2, req2)
		close(done2)
	}()
	<-body2.started
	first := f.carol.answerOf("POST", prPath2+"/merge", map[string]any{"method": "land", "expectedHeadSha": sha2})
	if first.code != http.StatusOK {
		t.Fatalf("first merge = %d %v", first.code, first.body)
	}
	resume2()
	<-done2
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"replayed":true`) {
		t.Fatalf("paused valid retry after commit = %d %s, want 200 replayed", rec2.Code, rec2.Body.String())
	}
}

func TestKnownMoveRetryBypassesUnrelatedActiveLand(t *testing.T) {
	f := newChangeFixture(t)
	ch1 := f.create(f.dan, "First moved")
	ch1 = f.mustSave(f.dan, ch1.ID, ch1.Head, put("first.txt", "one\n"))
	ch2 := f.create(f.dan, "Second blocks queue")
	ch2 = f.mustSave(f.dan, ch2.ID, ch2.Head, put("second.txt", "two\n"))
	unblock := sync.OnceFunc(f.blockLandedRecord())
	defer unblock()
	initial := f.landAnswer(ch1.ID, ch1.Head)
	moved := f.tip()
	wantMoved(t, "initial land", initial, "commit", moved)
	entered := make(chan struct{})
	release := make(chan struct{})
	doneRelease := sync.OnceFunc(func() { close(release) })
	defer doneRelease()
	var once sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-copied" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		return nil
	})
	secondDone := make(chan busyAnswer, 1)
	go func() { secondDone <- f.landAnswer(ch2.ID, ch2.Head) }()
	<-entered
	retryDone := make(chan busyAnswer, 1)
	go func() { retryDone <- f.landAnswer(ch1.ID, ch1.Head) }()
	select {
	case retry := <-retryDone:
		wantMoved(t, "fast-path retry", retry, "commit", moved)
	case <-time.After(300 * time.Millisecond):
		doneRelease()
		t.Fatal("confirmed-move retry waited behind an unrelated active land")
	}
	doneRelease()
	<-secondDone
	unblock()
	eventually(t, "both lands to settle", func() bool {
		return f.get(f.dan, ch1.ID).State == "landed"
	})
}

func TestReviewedMergeBusyPRLookupReturns503WithRetryAfter(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Busy PR lookup")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("busypr.txt", "one\n"))
	rev := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	sha := f.pr(f.erin, rev.PR).HeadSHA
	before := f.tip()
	f.e.srv.DB.SetMaxIdleConns(0)
	t.Cleanup(func() { f.e.srv.DB.SetMaxIdleConns(2) })
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/prs/%d/merge", rev.PR), strings.NewReader(`{"method":"land","expectedHeadSha":"`+sha+`"}`))
	req.Header.Set("Authorization", "Bearer "+f.carol.token)
	id, err := f.e.srv.Auth.Authenticate(req)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	req = req.WithContext(auth.WithIdentity(req.Context(), id))
	req.SetPathValue("id", strconv.FormatInt(rev.PR, 10))
	release, err := holdExclusiveLock(t, f.e.srv.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rec := httptest.NewRecorder()
	if err := f.e.srv.mergePR(rec, req); err != nil {
		writeErr(rec, req, err)
	}
	release()
	if f.tip() != before {
		t.Fatal("branch moved despite busy PR lookup")
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("busy PR lookup = %d %s (Retry-After %q), want 503 with Retry-After", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
}

func TestDirectLandCachesValidatedOpenReviewAndRecoveryIgnoresClosedReview(t *testing.T) {
	f := newChangeFixture(t)
	ch1 := f.create(f.dan, "Direct land under open review")
	ch1 = f.mustSave(f.dan, ch1.ID, ch1.Head, put("direct-open.txt", "one\n"))
	rev1 := f.mustReview(f.dan, ch1.ID, ch1.Head, 201)
	sha1 := f.pr(f.erin, rev1.PR).HeadSHA
	unblock1 := sync.OnceFunc(f.blockLandedRecord())
	defer unblock1()
	direct := f.landAnswer(ch1.ID, ch1.Head)
	moved1 := f.tip()
	wantMoved(t, "direct land under open review", direct, "commit", moved1)
	prMerge := f.carol.answerOf("POST", fmt.Sprintf("/api/prs/%d/merge", rev1.PR), map[string]any{"method": "land", "expectedHeadSha": sha1})
	wantMoved(t, "pinned merge while direct land pending", prMerge, "sha", moved1)
	unblock1()
	eventually(t, "direct land settled", func() bool {
		st, _ := f.prState(rev1.PR)
		return st == "merged"
	})
	replayed := f.carol.answerOf("POST", fmt.Sprintf("/api/prs/%d/merge", rev1.PR), map[string]any{"method": "land", "expectedHeadSha": sha1})
	if replayed.code != http.StatusOK || replayed.body["sha"] != moved1 {
		t.Fatalf("replayed merge after direct land = %d %v", replayed.code, replayed.body)
	}

	ch2 := f.create(f.dan, "Recovery does not credit closed review")
	ch2 = f.mustSave(f.dan, ch2.ID, ch2.Head, put("closed-rev.txt", "two\n"))
	rev2 := f.mustReview(f.dan, ch2.ID, ch2.Head, 201)
	sha2 := f.pr(f.erin, rev2.PR).HeadSHA
	prPath2 := fmt.Sprintf("/api/prs/%d", rev2.PR)
	body2 := &heldBody{Reader: strings.NewReader(`{"method":"land","expectedHeadSha":"` + sha2 + `"}`), started: make(chan struct{}), resume: make(chan struct{})}
	resume2 := sync.OnceFunc(func() { close(body2.resume) })
	defer resume2()
	req2 := httptest.NewRequest("POST", prPath2+"/merge", body2)
	req2.Header.Set("Authorization", "Bearer "+f.carol.token)
	rec2 := httptest.NewRecorder()
	done2 := make(chan struct{})
	go func() {
		f.e.srv.Routes().ServeHTTP(rec2, req2)
		close(done2)
	}()
	<-body2.started
	if c := f.carol.answerOf("PATCH", prPath2, map[string]any{"state": "closed"}); c.code != 200 {
		t.Fatalf("close review 2: %d %v", c.code, c.body)
	}
	unblock2 := sync.OnceFunc(f.blockLandedRecord())
	defer unblock2()
	var ackOnce sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-ack" {
			var err error
			ackOnce.Do(func() { err = errInjected })
			return err
		}
		return nil
	})
	unk := f.landAnswer(ch2.ID, ch2.Head)
	if unk.code != http.StatusServiceUnavailable {
		t.Fatalf("unknown ack direct land = %d %v", unk.code, unk.body)
	}
	f.e.srv.changeHook.Store(nil)
	eng := f.e.srv.changes.Load()
	f.e.srv.nudgeLands(eng, mustRepo(t, f.e, "notes"), "main")
	eventually(t, "recovery cached move", func() bool {
		_, ok := eng.knownMove(ch2.ID)
		return ok
	})
	resume2()
	<-done2
	if rec2.Code != http.StatusConflict {
		t.Fatalf("paused merge of closed PR answered %d %s, want 409", rec2.Code, rec2.Body.String())
	}
	unblock2()
	eventually(t, "closed review change settled", func() bool {
		return f.get(f.dan, ch2.ID).State == "landed"
	})
	if st, merged := f.prState(rev2.PR); st != "closed" || merged != "" {
		t.Fatalf("closed PR was unexpectedly merged: state=%s merged_sha=%q", st, merged)
	}

	ch3 := f.create(f.dan, "Recovery keeps open review after reverted save")
	ch3 = f.mustSave(f.dan, ch3.ID, ch3.Head, put("reverted.txt", "orig\n"))
	rev3 := f.mustReview(f.dan, ch3.ID, ch3.Head, 201)
	sha3 := f.pr(f.erin, rev3.PR).HeadSHA
	ch3 = f.mustSave(f.dan, ch3.ID, ch3.Head, put("reverted.txt", "temp\n"))
	ch3 = f.mustSave(f.dan, ch3.ID, ch3.Head, put("reverted.txt", "orig\n"))
	unblock3 := sync.OnceFunc(f.blockLandedRecord())
	defer unblock3()
	var ackOnce3 sync.Once
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-ack" {
			var err error
			ackOnce3.Do(func() { err = errInjected })
			return err
		}
		return nil
	})
	unk3 := f.carol.answerOf("POST", fmt.Sprintf("/api/prs/%d/merge", rev3.PR), map[string]any{"method": "land", "expectedHeadSha": sha3})
	if unk3.code != http.StatusServiceUnavailable {
		t.Fatalf("unknown ack reverted-save merge = %d %v", unk3.code, unk3.body)
	}
	f.e.srv.changeHook.Store(nil)
	moved3 := f.tip()
	f.e.srv.nudgeLands(eng, mustRepo(t, f.e, "notes"), "main")
	eventually(t, "recovery cached reverted-save move", func() bool {
		_, ok := eng.knownMove(ch3.ID)
		return ok
	})
	retry3 := f.carol.answerOf("POST", fmt.Sprintf("/api/prs/%d/merge", rev3.PR), map[string]any{"method": "land", "expectedHeadSha": sha3})
	wantMoved(t, "pinned retry after reverted-save recovery", retry3, "sha", moved3)
	unblock3()
	eventually(t, "reverted-save review settled", func() bool {
		st, _ := f.prState(rev3.PR)
		return st == "merged"
	})
	replay3 := f.carol.answerOf("POST", fmt.Sprintf("/api/prs/%d/merge", rev3.PR), map[string]any{"method": "land", "expectedHeadSha": sha3})
	if replay3.code != http.StatusOK || replay3.body["sha"] != moved3 {
		t.Fatalf("replayed merge after reverted-save settlement = %d %v", replay3.code, replay3.body)
	}
}
