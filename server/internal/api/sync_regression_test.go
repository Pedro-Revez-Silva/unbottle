package api

// Regression tests from the independent review of durable sync (2026-10-23). Each keeps
// the reviewer's scenario and how it is reached; the assertions state the required outcome.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Resolution changes by different people reach GitHub in the order they were made: a later
// change by one person isn't folded into their earlier queued one, ahead of someone else's.
func TestSyncResolutionOrderAcrossActors(t *testing.T) {
	f := newSyncFixture(t)
	var c Comment
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{"body": "thread", "filePath": "a.go", "line": 3}, &c); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, f.srv)
	c = f.comments(f.rev)[c.ID]
	path := fmt.Sprintf("/api/comments/%d", c.ID)
	for _, step := range []struct {
		actor    client
		resolved bool
	}{{f.rev, true}, {f.author, false}, {f.rev, true}} {
		if code := step.actor.do("PATCH", path, map[string]any{"resolved": step.resolved}, nil); code != 204 {
			t.Fatal(code)
		}
	}
	if !f.comments(f.rev)[c.ID].Resolved {
		t.Fatal("latest local intent is not resolved")
	}
	drainAll(t, f.srv)
	local, remote := f.comments(f.rev)[c.ID].Resolved, f.fake.Resolved(fmt.Sprintf("T_%d", c.GitHubID))
	t.Logf("after reviewer resolve / author unresolve / reviewer resolve: local=%v remote=%v; writes=%v", local, remote, f.fake.Actors())
	if !local || !remote {
		t.Errorf("last accepted resolution must win on GitHub too: local=%v remote=%v", local, remote)
	}
	var resolves []string
	for _, a := range f.fake.Actors() {
		if strings.HasPrefix(a, "POST /graphql") {
			resolves = append(resolves, a)
		}
	}
	if len(resolves) != 3 || !strings.HasSuffix(resolves[1], " by author") || !strings.HasSuffix(resolves[2], " by reviewer") {
		t.Errorf("each resolution must be sent as its actor, in order: %v", resolves)
	}
	noBotWrites(t, f.fake)
}

// The review is created on GitHub but reading back its comments' IDs fails: the review job
// isn't done until they are mapped, so a queued edit is applied, not dropped and then
// overwritten by an inbound pull.
func TestSyncReviewMappingFailureKeepsDependentEdit(t *testing.T) {
	f := newSyncFixture(t)
	var c Comment
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{"body": "original submitted text", "filePath": "a.go", "line": 3, "pending": true}, &c); code != 201 {
		t.Fatal(code)
	}
	var rv Review
	if code := f.rev.do("POST", f.base+"/reviews", map[string]any{"event": "COMMENT", "body": "review"}, &rv); code != 201 {
		t.Fatal(code)
	}
	// Fail only the post-submit ID lookup, without failing the review creation.
	f.fake.Fail("GET /repos/o/r/pulls/1/reviews/", 503, 1)
	if code := f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"body": "new locally accepted text"}, nil); code != 204 {
		t.Fatal(code)
	}
	before := f.comments(f.rev)[c.ID]
	t.Logf("before drain: githubID=%d sync=%+v", before.GitHubID, before.Sync)
	// The ID lookup fails transiently: the review job waits to retry (and the edit with it).
	f.attempt()
	if st := f.sync(); st.Queued != 2 || f.fake.Reviews() != 1 {
		t.Fatalf("review and edit should wait for the mapping: %+v reviews=%d", st, f.fake.Reviews())
	}
	f.due()
	drainAll(t, f.srv)
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatal(code)
	}
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatal(code)
	}
	after := f.comments(f.rev)[c.ID]
	remote, _ := f.fake.ReviewComments()[0]["body"].(string)
	_, remote = gh.SplitMarker(remote)
	t.Logf("after accepted edit + two inbound pulls: local=%q remote=%q jobs=%+v", after.Body, remote, f.sync())
	if after.Body != "new locally accepted text" {
		t.Error("queued edit was marked done without being applied, and inbound overwrote it")
	}
	if remote != "new locally accepted text" || after.GitHubID == 0 {
		t.Errorf("edit must reach the mapped GitHub copy: remote=%q githubID=%d", remote, after.GitHubID)
	}
	if f.fake.Reviews() != 1 || len(f.fake.ReviewComments()) != 1 {
		t.Errorf("retrying the mapping duplicated the review: reviews=%d comments=%d", f.fake.Reviews(), len(f.fake.ReviewComments()))
	}
}

// A pull whose complete listing was taken before a comment reached GitHub must not treat
// the comment as deleted there once its sync finishes (response barrier around the fake).
func TestSyncStaleInboundListingKeepsNewComment(t *testing.T) {
	f := newSyncFixture(t)
	listed, release := make(chan struct{}), make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		f.fake.ServeHTTP(rec, r)
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/issues/1/comments") {
			close(listed)
			<-release
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	}))
	defer proxy.Close()
	c, err := gh.NewWithToken("bot-token", proxy.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	p, repo, err := f.srv.loadPR(context.Background(), f.pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, e := f.srv.pullComments(context.Background(), c, p, repo); done <- e }()
	select {
	case <-listed:
	case <-time.After(5 * time.Second):
		t.Fatal("listing did not arrive")
	}
	var note Comment
	code := f.rev.do("POST", f.base+"/comments", map[string]any{"body": "fresh durable comment"}, &note)
	if code != 201 {
		close(release)
		t.Fatal(code)
	}
	drainAll(t, f.srv)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	after := f.comments(f.rev)[note.ID]
	t.Logf("listing snapshot completed before create; inbound applied after create job done: deleted=%v body=%q githubID=%d remote=%q", after.Deleted, after.Body, after.GitHubID, issueBodies(f.fake))
	if after.Deleted || after.Body != "fresh durable comment" {
		t.Error("in-flight stale pull erased the newly synchronized comment")
	}
}

// A comment GitHub couldn't place on its diff is posted with an anchor/link wrapper; pulling
// it back keeps the Unbottle text, while real edits on GitHub still come through.
func TestSyncInboundKeepsAnchoredCommentText(t *testing.T) {
	f := newSyncFixture(t)
	var c Comment
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{"body": "review text", "filePath": "a.go", "line": 5000, "pending": true}, &c); code != 201 {
		t.Fatal(code)
	}
	if code := f.rev.do("POST", f.base+"/reviews", map[string]any{"event": "COMMENT", "body": "review"}, nil); code != 201 {
		t.Fatal(code)
	}
	drainAll(t, f.srv)
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatal(code)
	}
	after := f.comments(f.rev)[c.ID]
	t.Logf("after ordinary pull: local body=%q", after.Body)
	if after.Body != "review text" {
		t.Error("inbound copied GitHub transport wrapper into the original Unbottle comment body")
	}
	ic := f.fake.IssueComments()
	if len(ic) != 1 || !strings.Contains(fmt.Sprint(ic[0]["body"]), "line 5000") {
		t.Fatalf("anchored copy missing: %+v", ic)
	}
	// Someone edits the text on github.com, keeping the wrapper: the edit is imported.
	wrapped, _ := ic[0]["body"].(string)
	f.fake.EditCommentAs(after.GitHubID, strings.Replace(wrapped, "review text", "review text, edited on GitHub", 1))
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatal(code)
	}
	if got := f.comments(f.rev)[c.ID].Body; got != "review text, edited on GitHub" {
		t.Errorf("remote edit of an anchored comment not imported as plain text: %q", got)
	}
}

// A database restored from a backup taken before a comment was sent: GitHub received it
// from the lost process. Deleting it afterwards must delete GitHub's copy, not just cancel
// a create that looks unsent.
func TestSyncRestoredCreateThenDeleteRemovesRemoteCopy(t *testing.T) {
	f := newSyncFixture(t)
	var c Comment
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{"body": "delete this restored comment"}, &c); code != 201 {
		t.Fatal(code)
	}
	backup := filepath.Join(f.tmp, "before-send.db")
	if _, err := f.srv.DB.Exec("VACUUM INTO '" + backup + "'"); err != nil {
		t.Fatal(err)
	}
	f.fake.FailAfter("POST /repos/o/r/issues/1/comments", 502, 1)
	f.attempt()
	if len(f.fake.IssueComments()) != 1 {
		t.Fatal("remote request not applied")
	}
	f.ts.Close()
	f.srv.DB.Close()
	b, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.tmp, "unbottle.db"), b, 0600); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if code := f.rev.do("DELETE", fmt.Sprintf("/api/comments/%d", c.ID), nil, nil); code != 204 {
		t.Fatal(code)
	}
	drainAll(t, f.srv)
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatal(code)
	}
	after := f.comments(f.rev)[c.ID]
	t.Logf("restored pre-send database then deleted before worker: local deleted=%v githubID=%d sync=%+v remote=%q jobs=%+v", after.Deleted, after.GitHubID, after.Sync, issueBodies(f.fake), f.sync())
	if len(f.fake.IssueComments()) != 0 {
		t.Error("restored phase-empty create was cancelled without reconciling/removing its existing remote copy")
	}
	if !after.Deleted || after.Sync == nil || after.Sync.State != "synced" {
		t.Errorf("deleted comment should be a synced tombstone: %+v", after)
	}
	if got := f.fake.Called("POST /repos/o/r/issues/1/comments"); got != 1 {
		t.Errorf("restored create was posted again instead of adopted: %d posts", got)
	}
}

// Successive verdicts by one reviewer are serialized, so with several workers an older
// verdict can't land on GitHub after a newer one.
func TestSyncSameReviewerVerdictsStayOrdered(t *testing.T) {
	f := newSyncFixture(t)
	for _, event := range []string{"APPROVE", "REQUEST_CHANGES"} {
		if code := f.rev.do("POST", f.base+"/reviews", map[string]any{"event": event, "body": event}, nil); code != 201 {
			t.Fatal(code)
		}
	}
	ctx := context.Background()
	first, err := f.srv.claim(ctx)
	if err != nil || first == nil {
		t.Fatalf("claim first: %v", err)
	}
	second, err := f.srv.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// While the first verdict is in flight (a second worker asks for work), the newer one
	// by the same reviewer must not be claimable.
	if second != nil {
		t.Fatalf("second verdict claimed while the first is running: %s %s", first.Entity, second.Entity)
	}
	run := func(j *job) {
		apply, e := f.srv.runJob(ctx, j)
		if e != nil {
			t.Fatal(e)
		}
		if e := f.srv.finishJob(ctx, j, apply, nil); e != nil {
			t.Fatal(e)
		}
	}
	run(first)
	if second, err = f.srv.claim(ctx); err != nil || second == nil {
		t.Fatalf("second verdict not runnable after the first: %v", err)
	}
	run(second)
	// Another reviewer's verdict isn't held back by this reviewer's.
	if code := f.rev.do("POST", f.base+"/reviews", map[string]any{"event": "APPROVE", "body": "again"}, nil); code != 201 {
		t.Fatal(code)
	}
	carol := client{t, f.ts.URL, signIn(t, f.ts, "carol")}
	if code := carol.do("POST", f.base+"/reviews", map[string]any{"event": "COMMENT", "body": "independent"}, nil); code != 201 {
		t.Fatal(code)
	}
	a, _ := f.srv.claim(ctx)
	b, _ := f.srv.claim(ctx)
	if a == nil || b == nil {
		t.Fatalf("different reviewers' verdicts should run concurrently: %v %v", a, b)
	}
	run(a)
	run(b)
	c, err := f.srv.Auth.ActorClient(ctx, userID(t, f.srv, "reviewer"), 0)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := c.ListReviews(ctx, "o", "r", 1)
	if err != nil {
		t.Fatal(err)
	}
	local, err := f.srv.reviews(ctx, f.pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("local verdict order=%s,%s; remote verdict order=%s,%s; writes=%v", local[0].State, local[1].State, rs[0].State, rs[1].State, f.fake.Actors())
	if len(rs) < 2 || rs[0].State != "APPROVED" || rs[1].State != "CHANGES_REQUESTED" || local[1].State != "CHANGES_REQUESTED" {
		t.Error("older review overtook latest verdict and changed the final GitHub decision")
	}
}

// GitHub opened the PR but the answer was lost, and an inbound pull adopts it before the
// publication is retried: the adoption performs the same catch-up as publication, so
// reviewers, labels and earlier comments still reach GitHub.
func TestSyncInboundAdoptionCatchesUpPublication(t *testing.T) {
	f := newSyncFixture(t)
	var p PR
	if code := f.author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "local first", "baseRef": "main", "headRef": "feat2", "reviewers": []string{"carol"}, "labels": []string{"bug"}}, &p); code != 201 {
		t.Fatal(code)
	}
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	var c Comment
	if code := f.rev.do("POST", base+"/comments", map[string]any{"body": "pre-publication published comment"}, &c); code != 201 {
		t.Fatal(code)
	}
	if code := f.author.do("POST", base+"/publish", map[string]any{}, nil); code != 200 {
		t.Fatal(code)
	}
	f.fake.FailAfter("POST /repos/o/r/pulls$", 502, 1)
	f.attempt()
	ctx := context.Background()
	gc, err := f.srv.Auth.ActorClient(ctx, userID(t, f.srv, "author"), 0)
	if err != nil {
		t.Fatal(err)
	}
	_, repo, err := f.srv.loadPR(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A webhook/periodic pull sees the successful remote publication before its retry.
	if _, err := f.srv.pullGitHubPR(ctx, gc, repo, 2); err != nil {
		t.Fatal(err)
	}
	f.due()
	drainAll(t, f.srv)
	if _, err := f.srv.pullGitHubPR(ctx, gc, repo, 2); err != nil {
		t.Fatal(err)
	}
	if code := f.author.do("GET", base, nil, &p); code != 200 {
		t.Fatal(code)
	}
	var comments []Comment
	if code := f.rev.do("GET", base+"/comments", nil, &comments); code != 200 {
		t.Fatal(code)
	}
	t.Logf("after inbound adopts ambiguous publication: githubNumber=%d local metadata=%+v comments=%+v remote metadata=%+v writes=%v", p.GitHubNumber, p.Meta, comments, f.fake.PR(2), f.fake.Actors())
	if !containsFold(p.Meta.Reviewers, "carol") || len(p.Meta.Labels) != 1 || len(f.fake.IssueComments()) != 1 {
		t.Error("publication was marked done without queueing pre-existing comments/metadata; next pull erased local metadata")
	}
	if p.GitHubNumber != 2 || f.fake.PR(3) != nil {
		t.Errorf("adopted PR must not be opened twice: number=%d third=%v", p.GitHubNumber, f.fake.PR(3))
	}
	noBotWrites(t, f.fake)
}
