package api

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Review work saved before a PR is on GitHub keeps its submitted snapshots (verdict, body,
// reviewed commit, batched comments) and its later edits, deletions and replies, and all of
// it is copied in order once the PR is published, including work added while publication
// was queued but not yet done. Repositories without GitHub keep everything local.
func TestSyncPrePublicationHistoryKeepsSnapshotsAndLaterChanges(t *testing.T) {
	f := newSyncFixture(t)
	var p PR
	if code := f.author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Local first", "baseRef": "main", "headRef": "feat2"}, &p); code != 201 {
		t.Fatalf("create local PR: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	pending := func(body string) Comment {
		var c Comment
		if code := f.rev.do("POST", base+"/comments", map[string]any{"body": body, "filePath": "b.go", "line": 1, "pending": true}, &c); code != 201 {
			t.Fatalf("draft %q: %d", body, code)
		}
		return c
	}
	review := func(event, body string) Review {
		var rv Review
		if code := f.rev.do("POST", base+"/reviews", map[string]any{"event": event, "body": body}, &rv); code != 201 {
			t.Fatalf("review %s: %d", event, code)
		}
		return rv
	}
	c1 := pending("first as submitted")
	r1 := review("COMMENT", "first pass")
	if r1.Sync == nil || r1.Sync.State != "local" {
		t.Fatalf("review on an unpublished PR should read as saved locally: %+v", r1.Sync)
	}
	if code := f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", c1.ID), map[string]any{"body": "first, edited later"}, nil); code != 204 {
		t.Fatalf("edit after submission: %d", code)
	}
	var reply Comment
	if code := f.author.do("POST", base+"/comments", map[string]any{"body": "answering", "parentId": c1.ID}, &reply); code != 201 {
		t.Fatalf("reply: %d", code)
	}
	c2 := pending("second, deleted later")
	review("APPROVE", "")
	if code := f.rev.do("DELETE", fmt.Sprintf("/api/comments/%d", c2.ID), nil, nil); code != 204 {
		t.Fatalf("delete after submission: %d", code)
	}
	var st PRSync
	f.author.do("GET", base+"/sync", nil, &st)
	if st.Held == 0 || st.Queued+st.Syncing+st.Blocked != 0 {
		t.Fatalf("unpublished PR should hold its review work without pending/blocked jobs: %+v", st)
	}
	if f.fake.Reviews() != 0 || len(f.fake.ReviewComments()) != 0 || len(f.fake.IssueComments()) != 0 {
		t.Fatal("held work leaked to GitHub before publication")
	}
	var reviewedHead string
	f.srv.DB.QueryRow(`SELECT head_sha FROM prs WHERE id=?`, p.ID).Scan(&reviewedHead)

	// Publication is queued while GitHub is down; more review work arrives meanwhile.
	f.fake.SetDown(true)
	if code := f.author.do("POST", base+"/publish", map[string]any{}, nil); code != 200 {
		t.Fatalf("publish: %d", code)
	}
	f.attempt()
	pending("third, while publishing")
	review("REQUEST_CHANGES", "one more thing")
	f.fake.SetDown(false)
	f.due()
	drainAll(t, f.srv)

	ctx := context.Background()
	gc, err := f.srv.Auth.ActorClient(ctx, userID(t, f.srv, "reviewer"), 0)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := gc.ListReviews(ctx, "o", "r", 2)
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, r := range rs {
		states = append(states, r.State)
		if r.Author != "reviewer" || r.Commit != reviewedHead {
			t.Errorf("review not sent as its reviewer at the reviewed head: %+v (head %s)", r, reviewedHead)
		}
	}
	if strings.Join(states, ",") != "COMMENTED,APPROVED,CHANGES_REQUESTED" {
		t.Errorf("verdicts out of order on GitHub: %v", states)
	}
	edits := strings.Join(f.fake.Edits(), "\n")
	var c1gh, c2gh int64
	f.srv.DB.QueryRow(`SELECT github_id FROM comments WHERE id=?`, c1.ID).Scan(&c1gh)
	f.srv.DB.QueryRow(`SELECT github_id FROM comments WHERE id=?`, c2.ID).Scan(&c2gh)
	if c1gh == 0 || c2gh == 0 {
		t.Fatalf("submitted comments not mapped: %d %d", c1gh, c2gh)
	}
	// The snapshot was submitted, then the later edit and deletion followed it.
	if !strings.Contains(edits, fmt.Sprintf("edit %d: first, edited later", c1gh)) || !strings.Contains(edits, fmt.Sprintf("delete %d", c2gh)) {
		t.Errorf("later edit/deletion not applied after the submitted snapshot: %s", edits)
	}
	var replyGH int64
	var replyKind string
	f.srv.DB.QueryRow(`SELECT github_id, github_kind FROM comments WHERE id=?`, reply.ID).Scan(&replyGH, &replyKind)
	if replyGH == 0 || replyKind != "review" {
		t.Errorf("reply not posted into the review thread after its parent: id=%d kind=%q", replyGH, replyKind)
	}
	bodies := map[string]bool{}
	for _, c := range f.fake.ReviewComments() {
		_, b := gh.SplitMarker(fmt.Sprint(c["body"]))
		bodies[b] = true
	}
	if !bodies["first, edited later"] || !bodies["answering"] || !bodies["third, while publishing"] || bodies["second, deleted later"] {
		t.Errorf("GitHub's review comments don't match Unbottle: %v", bodies)
	}
	if len(f.fake.IssueComments()) != 0 {
		t.Errorf("review comments were turned into loose conversation comments: %v", issueBodies(f.fake))
	}
	noBotWrites(t, f.fake)

	// A repository without GitHub keeps its reviews entirely local.
	if _, err := f.srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, authority) VALUES(2, 'local', ?, 'local')`, f.src); err != nil {
		t.Fatal(err)
	}
	// Local repositories are visible only through explicit local grants.
	grantLocal(t, f.srv, "local", "author", "reviewer")
	var lp PR
	if code := f.author.do("POST", "/api/prs", map[string]any{"repo": "local", "title": "Local only", "baseRef": "main", "headRef": "feat2"}, &lp); code != 201 {
		t.Fatalf("local repo PR: %d", code)
	}
	lbase := fmt.Sprintf("/api/prs/%d", lp.ID)
	f.rev.do("POST", lbase+"/comments", map[string]any{"body": "local only", "filePath": "b.go", "line": 1, "pending": true}, nil)
	if code := f.rev.do("POST", lbase+"/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "local verdict"}, nil); code != 201 {
		t.Fatalf("local review: %d", code)
	}
	var jobs int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM sync_jobs WHERE pr_id=?`, lp.ID).Scan(&jobs)
	if jobs != 0 {
		t.Errorf("unlinked repository recorded %d sync jobs", jobs)
	}
}

// Discarding a queued publication keeps the review work that waited for it, held for a
// later publication, instead of letting it run against a PR GitHub doesn't have.
func TestSyncDiscardedPublicationKeepsHeldWork(t *testing.T) {
	f := newSyncFixture(t)
	var p PR
	f.author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Later", "baseRef": "main", "headRef": "feat2"}, &p)
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	f.fake.SetDown(true)
	f.author.do("POST", base+"/publish", map[string]any{}, nil)
	var c Comment
	f.rev.do("POST", base+"/comments", map[string]any{"body": "kept"}, &c)
	f.attempt()
	jid, state, _, _, _ := f.job(fmt.Sprintf("pr:%d", p.ID))
	if state != "queued" {
		t.Fatalf("publication should wait for GitHub: %s", state)
	}
	if code := f.author.do("POST", fmt.Sprintf("/api/sync/jobs/%d/discard", jid), nil, nil); code != 204 {
		t.Fatalf("discard publication: %d", code)
	}
	f.fake.SetDown(false)
	f.due()
	f.attempt()
	if _, st, _, _, _ := f.job(fmt.Sprintf("comment:%d", c.ID)); st != "held" || len(f.fake.IssueComments()) != 0 {
		t.Fatalf("comment should stay held after publication was discarded: %s %v", st, issueBodies(f.fake))
	}
	if code := f.author.do("POST", base+"/publish", map[string]any{}, nil); code != 200 {
		t.Fatalf("publish again: %d", code)
	}
	drainAll(t, f.srv)
	if b := issueBodies(f.fake); len(b) != 1 || b[0] != "kept" {
		t.Fatalf("held comment not copied by the later publication: %v", b)
	}
}

// When GitHub refuses inline placement, the verdict is still copied and the comments follow
// as linked conversation comments, as the reviewer. Ambiguous outcomes during the fallback
// are reconciled by marker: no second review or comment. An edit queued behind the review
// keeps the anchor wrapper on GitHub.
func TestSyncPlacementFallbackSurvivesAmbiguousOutcomes(t *testing.T) {
	f := newSyncFixture(t)
	var c Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "Rename x", "filePath": "a.go", "line": 3, "pending": true}, &c)
	f.fake.RejectReviewPlacement("POST /repos/o/r/pulls/1/reviews$", 1)
	f.fake.FailAfter("POST /repos/o/r/pulls/1/reviews$", 502, 1)
	f.fake.FailAfter("POST /repos/o/r/issues/1/comments", 502, 1)
	var rv Review
	if code := f.rev.do("POST", f.base+"/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "Names matter."}, &rv); code != 201 {
		t.Fatalf("review: %d", code)
	}
	if code := f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"body": "Rename x to count"}, nil); code != 204 {
		t.Fatalf("edit: %d", code)
	}
	for i := 0; i < 4; i++ {
		f.attempt()
		f.due()
	}
	drainAll(t, f.srv)
	if f.fake.Reviews() != 1 || len(f.fake.IssueComments()) != 1 || len(f.fake.ReviewComments()) != 0 {
		t.Fatalf("fallback duplicated or lost copies: reviews=%d issue=%v review comments=%d", f.fake.Reviews(), issueBodies(f.fake), len(f.fake.ReviewComments()))
	}
	got := f.comments(f.rev)[c.ID]
	body := issueBodies(f.fake)[0]
	if got.GitHubID == 0 || got.Body != "Rename x to count" || !strings.Contains(body, "`a.go` line 3") || !strings.Contains(body, "Rename x to count") || !strings.Contains(body, "view in Unbottle") {
		t.Fatalf("anchored copy or mapping wrong: local=%+v remote=%q", got, body)
	}
	var reviews []Review
	f.rev.do("GET", f.base+"/reviews", nil, &reviews)
	if len(reviews) != 1 || reviews[0].GitHubURL == "" || reviews[0].Sync == nil || reviews[0].Sync.State != "synced" {
		t.Fatalf("review not mapped: %+v", reviews)
	}
	for _, a := range f.fake.Actors() {
		if strings.Contains(a, "/reviews") || strings.Contains(a, "/issues/1/comments") {
			if !strings.HasSuffix(a, " by reviewer") {
				t.Errorf("fallback not sent as the reviewer: %s", a)
			}
		}
	}
	// A pull keeps the Unbottle text, not the wrapper.
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatal(code)
	}
	if b := f.comments(f.rev)[c.ID].Body; b != "Rename x to count" {
		t.Errorf("pull replaced the comment with GitHub's wrapper: %q", b)
	}
}

// A 422 that isn't about inline placement (here, no detail at all) still blocks the review:
// it isn't silently re-sent without its comments.
func TestSyncUnrelatedReviewRejectionStaysBlocked(t *testing.T) {
	f := newSyncFixture(t)
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "inline", "filePath": "a.go", "line": 3, "pending": true}, nil)
	f.fake.Fail("POST /repos/o/r/pulls/1/reviews$", 422, 1)
	var rv Review
	f.rev.do("POST", f.base+"/reviews", map[string]any{"event": "COMMENT", "body": "x"}, &rv)
	f.attempt()
	if _, st, _, reason, _ := f.job(fmt.Sprintf("review:%d", rv.ID)); st != "blocked" || reason != "rejected" {
		t.Fatalf("generic 422 should block the review: %s %s", st, reason)
	}
	if f.fake.Reviews() != 0 || len(f.fake.IssueComments()) != 0 {
		t.Fatal("review copied despite an unrelated rejection")
	}
}

// Periodic reconciliation: PRs closed on GitHub without a webhook are noticed; a failing
// listing keeps its error and backoff across a restart; without a bot no user's credentials
// are borrowed; and a disabled interval makes no periodic GitHub reads at all.
func TestSyncPeriodicDiscoveryBoundsAndDisable(t *testing.T) {
	f := newSyncFixture(t)
	ctx := context.Background()
	lists := func() int { return f.fake.Called("GET /repos/o/r/pulls") - f.fake.Called("GET /repos/o/r/pulls/") }

	f.srv.PullInterval = -1
	before := len(f.fake.Calls())
	f.srv.ReconcileOnce(ctx)
	f.srv.ReconcileOnce(ctx)
	if after := len(f.fake.Calls()); after != before {
		t.Fatalf("disabled periodic reconciliation still read GitHub: %v", f.fake.Calls()[before:])
	}

	// Closed on GitHub, webhook missed.
	f.srv.PullInterval = time.Nanosecond
	f.fake.PR(1)["state"] = "closed"
	f.srv.ReconcileOnce(ctx)
	f.srv.ReconcileOnce(ctx)
	var state string
	f.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, f.pr.ID).Scan(&state)
	if state != "closed" {
		t.Fatalf("closure on GitHub not reconciled: %s", state)
	}

	// Listing fails: error recorded, retry backed off, and the backoff survives a restart.
	f.srv.DB.Exec(`DELETE FROM inbound_tasks`)
	f.srv.DB.Exec(`UPDATE repo_sync SET attempted_at=''`)
	f.fake.SetDown(true)
	f.srv.ReconcileOnce(ctx)
	var attempts int
	var due int64
	f.srv.DB.QueryRow(`SELECT attempts, due_at FROM inbound_tasks WHERE key LIKE 'list:%'`).Scan(&attempts, &due)
	var listErr string
	f.srv.DB.QueryRow(`SELECT error FROM repo_sync`).Scan(&listErr)
	if attempts != 1 || due <= nowMS() || listErr == "" {
		t.Fatalf("failed listing not backed off/recorded: attempts=%d due=%d err=%q", attempts, due, listErr)
	}
	f.fake.SetDown(false)
	f.restart()
	f.srv.PullInterval = time.Nanosecond
	n := lists()
	f.srv.ReconcileOnce(ctx)
	if lists() != n {
		t.Fatal("restart ignored the listing's backoff")
	}

	// No bot: discovery records why it can't run and borrows nobody's token.
	f.srv.Bot = nil
	f.srv.DB.Exec(`DELETE FROM inbound_tasks`)
	f.srv.DB.Exec(`UPDATE repo_sync SET attempted_at='', error=''`)
	n = lists()
	f.srv.ReconcileOnce(ctx)
	f.srv.DB.QueryRow(`SELECT error FROM repo_sync`).Scan(&listErr)
	if lists() != n || !strings.Contains(listErr, "bot") {
		t.Fatalf("discovery without a bot: lists %d->%d err=%q", n, lists(), listErr)
	}
}
