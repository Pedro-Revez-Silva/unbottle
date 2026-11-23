package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// syncFixture is a published PR whose author and reviewer have each read it once while
// GitHub was up, so their access is verified and stored.
type syncFixture struct {
	t           *testing.T
	tmp, src    string
	head        string
	fake        *ghfake.Fake
	ts          *httptest.Server
	srv         *Server
	author, rev client
	pr          PR
	base        string
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	f := &syncFixture{t: t, tmp: t.TempDir()}
	f.src = filepath.Join(f.tmp, "src")
	os.MkdirAll(f.src, 0o755)
	run(t, f.src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(f.src, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "init")
	run(t, f.src, "git", "checkout", "-qb", "feat2")
	os.WriteFile(filepath.Join(f.src, "b.go"), []byte("package a\n"), 0o644)
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "feat2")
	run(t, f.src, "git", "checkout", "-qb", "feat", "main")
	os.WriteFile(filepath.Join(f.src, "a.go"), []byte("package a\n\nvar x = 1\nvar y = 2\n\nfunc A() {}\n"), 0o644)
	run(t, f.src, "git", "commit", "-qam", "feat")
	f.head = run(t, f.src, "git", "rev-parse", "HEAD")
	f.fake = ghfake.New(f.head)
	f.fake.SetPermission("o/r", "reader", "pull")
	f.ts, f.srv = newAuthServer(t, f.tmp, f.fake)
	if _, err := f.srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, f.src, ghfake.RepoID("o/r")); err != nil {
		t.Fatal(err)
	}
	f.author = client{t, f.ts.URL, signIn(t, f.ts, "author")}
	f.rev = client{t, f.ts.URL, signIn(t, f.ts, "reviewer")}
	if code := f.author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat", "publish": true}, &f.pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	drainAll(t, f.srv)
	f.base = fmt.Sprintf("/api/prs/%d", f.pr.ID)
	f.author.do("GET", f.base, nil, &f.pr)
	if code := f.rev.do("GET", f.base, nil, nil); code != 200 || f.pr.GitHubNumber != 1 {
		t.Fatalf("fixture PR not readable/published: %d %+v", code, f.pr)
	}
	return f
}

// restart replaces the server process: same database and fake GitHub, empty memory.
// Jobs the old process left running are resumed, as at start-up.
func (f *syncFixture) restart() {
	f.t.Helper()
	f.ts.Close()
	f.ts, f.srv = newAuthServer(f.t, f.tmp, f.fake)
	f.author.base, f.rev.base = f.ts.URL, f.ts.URL
	if _, err := f.srv.recoverJobs(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// due makes jobs waiting out a backoff runnable now (time passing).
func (f *syncFixture) due() {
	f.srv.DB.Exec(`UPDATE sync_jobs SET run_after=0 WHERE state='queued'`)
	f.srv.DB.Exec(`UPDATE inbound_tasks SET due_at=0`)
}

// attempt runs runnable jobs without requiring them to succeed.
func (f *syncFixture) attempt() {
	f.t.Helper()
	if _, err := f.srv.DrainSync(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *syncFixture) comments(c client) map[int64]Comment {
	f.t.Helper()
	var cs []Comment
	if code := c.do("GET", f.base+"/comments", nil, &cs); code != 200 {
		f.t.Fatalf("list comments: %d", code)
	}
	out := map[int64]Comment{}
	for _, x := range cs {
		out[x.ID] = x
	}
	return out
}

func (f *syncFixture) sync() PRSync {
	f.t.Helper()
	var st PRSync
	if code := f.author.do("GET", f.base+"/sync", nil, &st); code != 200 {
		f.t.Fatalf("sync status: %d", code)
	}
	return st
}

func (f *syncFixture) job(entity string) (id int64, state, phase, reason, msg string) {
	f.srv.DB.QueryRow(`SELECT id, state, phase, block_reason, last_error FROM sync_jobs WHERE entity=? ORDER BY id DESC LIMIT 1`, entity).
		Scan(&id, &state, &phase, &reason, &msg)
	return
}

func issueBodies(fake *ghfake.Fake) []string {
	var out []string
	for _, c := range fake.IssueComments() {
		_, clean := gh.SplitMarker(fmt.Sprint(c["body"]))
		out = append(out, clean)
	}
	return out
}

func noBotWrites(t *testing.T, fake *ghfake.Fake) {
	t.Helper()
	for _, a := range fake.Actors() {
		if strings.HasSuffix(a, " by bot-token") {
			t.Fatalf("a user's change was written to GitHub as the bot: %s", a)
		}
	}
}

// While GitHub is down every review action is accepted and saved; after a restart (still
// down) it is all there, sessions and access keep working, and once GitHub is back the
// background workers copy everything as the original users.
func TestSyncOutageSavesLocallyAndCatchesUpAfterRestart(t *testing.T) {
	f := newSyncFixture(t)
	var d struct {
		Files []struct {
			Path  string
			Hunks []struct{ ID string }
		}
	}
	f.rev.do("GET", f.base+"/diff", nil, &d)
	f.fake.SetDown(true)

	var note, p1, p2 Comment
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{"body": "general note"}, &note); code != 201 || note.Sync == nil || note.Sync.State != "queued" {
		t.Fatalf("comment during outage: %d %+v", code, note.Sync)
	}
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "pending one", "filePath": "a.go", "line": 3, "side": "RIGHT", "pending": true}, &p1)
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "outside diff", "filePath": "a.go", "line": 5000, "side": "RIGHT", "pending": true}, &p2)
	var rv Review
	if code := f.rev.do("POST", f.base+"/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "please rename"}, &rv); code != 201 || rv.Sync == nil || rv.Sync.State != "queued" || rv.CommitSHA != f.head {
		t.Fatalf("review during outage: %d %+v", code, rv)
	}
	if code := f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", note.ID), map[string]any{"body": "general note (edited)"}, nil); code != 204 {
		t.Fatalf("edit during outage: %d", code)
	}
	if code := f.author.do("PATCH", f.base, map[string]any{"title": "Feat, renamed"}, nil); code != 200 {
		t.Fatalf("rename during outage: %d", code)
	}
	if code := f.author.do("PATCH", f.base+"/meta", map[string]any{"addReviewers": []string{"carol"}, "labels": []string{"bug"}}, nil); code != 200 {
		t.Fatalf("meta during outage: %d", code)
	}
	var hunks []string
	for _, file := range d.Files {
		for _, h := range file.Hunks {
			hunks = append(hunks, h.ID)
		}
	}
	if code := f.rev.do("PUT", f.base+"/viewed", map[string]any{"hunks": hunks, "viewed": true}, nil); code != 204 {
		t.Fatalf("viewed during outage: %d", code)
	}
	f.attempt()
	st := f.sync()
	if st.Queued == 0 || st.Blocked != 0 || !strings.Contains(st.LastError, "GitHub unavailable") || !st.GitHubDown {
		t.Fatalf("outage should leave work queued for retry, not blocked: %+v", st)
	}
	if f.fake.Reviews() != 0 || len(f.fake.IssueComments()) != 0 {
		t.Fatal("nothing should have reached GitHub")
	}

	f.restart()
	cs := f.comments(f.rev)
	if cs[note.ID].Body != "general note (edited)" || cs[p1.ID].Pending || cs[p1.ID].ReviewID != rv.ID || cs[p1.ID].Sync.State != "queued" {
		t.Fatalf("local review state lost across restart: %+v %+v", cs[note.ID], cs[p1.ID])
	}
	if others := f.comments(f.author); len(others) != 3 {
		t.Fatalf("submitted comments should be visible to others: %d", len(others))
	}
	var pr PR
	if code := f.author.do("GET", f.base, nil, &pr); code != 200 || pr.Title != "Feat, renamed" || !containsFold(pr.Meta.Reviewers, "carol") {
		t.Fatalf("PR edits lost or unreadable during outage: %d %+v", code, pr)
	}
	var stv Status
	f.author.do("GET", f.base+"/status", nil, &stv)
	if stv.Changes != 1 || stv.SyncPending == 0 || stv.CanMerge {
		t.Fatalf("status should count the local verdict and pending sync, and not offer merging blind: %+v", stv)
	}

	// GitHub is back; the real workers catch up.
	f.fake.SetDown(false)
	f.due()
	ctx, cancel := context.WithCancel(context.Background())
	f.srv.StartSync(ctx, 2)
	t.Cleanup(func() { cancel(); f.srv.WaitSync() })
	deadline := time.Now().Add(15 * time.Second)
	for st := f.sync(); st.Queued+st.Syncing > 0; st = f.sync() {
		if time.Now().After(deadline) {
			t.Fatalf("workers didn't catch up: %+v", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	f.srv.WaitSync()
	drainAll(t, f.srv)

	if f.fake.Reviews() != 1 || !contains(f.fake.Actors(), "POST /repos/o/r/pulls/1/reviews by reviewer") {
		t.Fatalf("review not submitted once as the reviewer: %d %v", f.fake.Reviews(), f.fake.Actors())
	}
	rcs := f.fake.ReviewComments()
	if len(rcs) != 1 {
		t.Fatalf("expected the placeable comment batched in the review: %+v", rcs)
	}
	if _, body := gh.SplitMarker(fmt.Sprint(rcs[0]["body"])); body != "pending one" || rcs[0]["commit_id"] != f.head {
		t.Fatalf("batched comment wrong: %+v", rcs[0])
	}
	bodies := issueBodies(f.fake)
	unplaced := fmt.Sprintf("**`a.go` line 5000** at `%s` ([view in Unbottle](%s/prs/%d#comment-%d))\n\noutside diff", f.head[:7], strings.TrimRight(f.srv.PublicURL, "/"), f.pr.ID, p2.ID)
	slices.Sort(bodies)
	if want := []string{unplaced, "general note (edited)"}; !slices.Equal(bodies, want) {
		t.Fatalf("conversation comments on GitHub, in any order: %q, want %q", bodies, want)
	}
	if gp := f.fake.PR(1); gp["title"] != "Feat, renamed" || len(gp["requested_reviewers"].([]any)) != 1 || len(gp["labels"].([]any)) != 1 {
		t.Fatalf("PR changes not on GitHub: %+v", gp)
	}
	if !f.fake.Viewed(1, "reviewer", "a.go") {
		t.Fatal("viewed state not on GitHub")
	}
	noBotWrites(t, f.fake)
	for id, c := range f.comments(f.rev) {
		if c.Sync == nil || c.Sync.State != "synced" || c.GitHubID == 0 {
			t.Fatalf("comment %d not synced: %+v", id, c)
		}
	}
	var rvs []Review
	f.rev.do("GET", f.base+"/reviews", nil, &rvs)
	if len(rvs) != 1 || rvs[0].Sync.State != "synced" || rvs[0].GitHubURL == "" {
		t.Fatalf("review not synced: %+v", rvs)
	}
}

// A create whose answer was lost (GitHub applied it, then the connection failed) is found
// by its marker on the next attempt, even across a restart, instead of being posted twice.
func TestSyncAmbiguousOutcomesNeverDuplicate(t *testing.T) {
	f := newSyncFixture(t)

	f.fake.FailAfter("POST /repos/o/r/issues/1/comments", 502, 1)
	var c Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "only once"}, &c)
	f.attempt()
	if _, state, phase, _, _ := f.job(fmt.Sprintf("comment:%d", c.ID)); state != "queued" || phase != "sent" {
		t.Fatalf("ambiguous create should be retried with reconciliation: %s/%s", state, phase)
	}
	f.restart()
	f.due()
	drainAll(t, f.srv)
	if n := f.fake.Called("POST /repos/o/r/issues/1/comments"); n != 1 || len(f.fake.IssueComments()) != 1 {
		t.Fatalf("comment posted %d times, %d on GitHub", n, len(f.fake.IssueComments()))
	}
	if got := f.comments(f.rev)[c.ID]; got.GitHubID != int64(f.fake.IssueComments()[0]["id"].(int64)) || got.Sync.State != "synced" {
		t.Fatalf("ambiguous comment not mapped: %+v", got)
	}

	// A crash after GitHub accepted a review (job still running) is resumed and reconciled.
	var pc Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "batched", "filePath": "a.go", "line": 3, "side": "RIGHT", "pending": true}, &pc)
	f.fake.FailAfter("POST /repos/o/r/pulls/1/reviews", 504, 1)
	var rv Review
	f.rev.do("POST", f.base+"/reviews", map[string]any{"event": "COMMENT", "body": "one review"}, &rv)
	f.attempt()
	f.srv.DB.Exec(`UPDATE sync_jobs SET state='running', lease_until=0 WHERE entity=?`, fmt.Sprintf("review:%d", rv.ID))
	f.restart()
	drainAll(t, f.srv)
	if f.fake.Reviews() != 1 || f.fake.Called("POST /repos/o/r/pulls/1/reviews") != 1 || len(f.fake.ReviewComments()) != 1 {
		t.Fatalf("review duplicated: reviews=%d posts=%d comments=%d", f.fake.Reviews(), f.fake.Called("POST /repos/o/r/pulls/1/reviews"), len(f.fake.ReviewComments()))
	}
	if got := f.comments(f.rev)[pc.ID]; got.GitHubID == 0 || got.Sync.State != "synced" || got.ReviewID != rv.ID {
		t.Fatalf("batched comment not mapped back: %+v", got)
	}

	// An inbound pull that sees the GitHub copy first adopts it rather than importing a duplicate.
	f.fake.FailAfter("POST /repos/o/r/issues/1/comments", 502, 1)
	var a Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "adopt me"}, &a)
	f.attempt()
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatalf("pull: %d", code)
	}
	var n int
	for _, x := range f.comments(f.author) {
		if strings.Contains(x.Body, "adopt me") {
			n++
			if x.ID != a.ID || x.GitHubID == 0 || strings.Contains(x.Body, "unbottle:ref") {
				t.Fatalf("adopted comment wrong: %+v", x)
			}
		}
	}
	if n != 1 {
		t.Fatalf("pull imported a duplicate: %d copies", n)
	}
	f.due()
	drainAll(t, f.srv)
	if got := f.fake.Called("POST /repos/o/r/issues/1/comments"); got != 2 {
		t.Fatalf("adopted comment posted again: %d posts", got)
	}

	// A database restored from a backup taken before a job ran: GitHub already has the copy
	// a later process delivered, so the inherited job adopts it instead of posting again.
	var restored Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "restored"}, &restored)
	var key string
	f.srv.DB.QueryRow(`SELECT sync_key FROM comments WHERE id=?`, restored.ID).Scan(&key)
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]string{"body": gh.WithMarker("restored", key)})
	req := httptest.NewRequest("POST", "/api/v3/repos/o/r/issues/1/comments", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok-reviewer")
	f.fake.ServeHTTP(rec, req)
	f.srv.DB.Exec(`UPDATE sync_jobs SET created_at='2000-01-01T00:00:00Z' WHERE entity=?`, fmt.Sprintf("comment:%d", restored.ID))
	f.restart()
	drainAll(t, f.srv)
	copies := 0
	for _, b := range issueBodies(f.fake) {
		if b == "restored" {
			copies++
		}
	}
	if got := f.comments(f.rev)[restored.ID]; copies != 1 || got.GitHubID == 0 {
		t.Fatalf("restored job duplicated or unmapped: %d copies, %+v", copies, got)
	}

	// Publishing: GitHub opened the PR but the answer was lost.
	f.fake.FailAfter("POST /repos/o/r/pulls$", 502, 1)
	var p2 PR
	if code := f.author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Second", "baseRef": "main", "headRef": "feat2", "publish": true}, &p2); code != 201 {
		t.Fatalf("create second PR: %d", code)
	}
	f.attempt()
	f.due()
	drainAll(t, f.srv)
	f.author.do("GET", fmt.Sprintf("/api/prs/%d", p2.ID), nil, &p2)
	posts := 0
	for _, c := range f.fake.Calls() {
		if c == "POST /repos/o/r/pulls" {
			posts++
		}
	}
	if posts != 2 || f.fake.PR(3) != nil || p2.GitHubNumber != 2 { // the fixture's PR, then this one once
		t.Fatalf("publish duplicated or unmapped: posts=%d number=%d", posts, p2.GitHubNumber)
	}
	var prs []PR
	f.author.do("GET", "/api/prs?state=all", nil, &prs)
	if len(prs) != 2 {
		t.Fatalf("expected 2 PRs in Unbottle, got %d", len(prs))
	}
}

// Jobs on one object run in order (create, edits, reply, resolution); a failing object
// doesn't hold back others; work queued behind a failure keeps its order.
func TestSyncOrderingAndIsolation(t *testing.T) {
	f := newSyncFixture(t)
	f.fake.SetDown(true)
	var c, reply Comment
	f.author.do("POST", f.base+"/comments", map[string]any{"body": "first", "filePath": "a.go", "line": 3, "side": "RIGHT"}, &c)
	f.attempt() // the create was attempted, so later edits follow it instead of replacing it
	f.author.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"body": "second"}, nil)
	f.author.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"body": "third"}, nil)
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "reply", "parentId": c.ID}, &reply)
	f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"resolved": true}, nil)
	f.attempt()
	f.fake.SetDown(false)
	f.due()
	drainAll(t, f.srv)

	got := f.comments(f.author)[c.ID]
	var writes []string
	for _, a := range f.fake.Actors() {
		switch {
		case strings.HasPrefix(a, "POST /repos/o/r/pulls/1/comments"), strings.HasPrefix(a, "PATCH /repos/o/r/pulls/comments/"):
			writes = append(writes, a)
		}
	}
	want := []string{
		"POST /repos/o/r/pulls/1/comments by author",
		fmt.Sprintf("PATCH /repos/o/r/pulls/comments/%d by author", got.GitHubID),
		fmt.Sprintf("PATCH /repos/o/r/pulls/comments/%d by author", got.GitHubID),
		"POST /repos/o/r/pulls/1/comments by reviewer",
	}
	if fmt.Sprint(writes) != fmt.Sprint(want) {
		t.Fatalf("GitHub writes out of order:\n got %q\nwant %q", writes, want)
	}
	edits := f.fake.Edits()
	if len(edits) != 2 || !containsUnmarked(edits[:1], fmt.Sprintf("edit %d: second", got.GitHubID)) || !containsUnmarked(edits[1:], fmt.Sprintf("edit %d: third", got.GitHubID)) {
		t.Fatalf("edits: %q", edits)
	}
	rcs := f.fake.ReviewComments()
	if fmt.Sprint(rcs[len(rcs)-1]["in_reply_to_id"]) != fmt.Sprint(got.GitHubID) || !f.fake.Resolved(fmt.Sprintf("T_%d", got.GitHubID)) {
		t.Fatalf("reply not threaded or thread not resolved: %+v", rcs[len(rcs)-1])
	}

	// One comment failing transiently doesn't hold back another; its edit waits behind it.
	f.fake.Fail("POST /repos/o/r/issues/1/comments", 500, 1)
	var a, b Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "A"}, &a)
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "B"}, &b)
	f.attempt()
	cs := f.comments(f.rev)
	if cs[a.ID].Sync.State != "queued" || cs[a.ID].Sync.NextAttempt == "" || !strings.Contains(cs[a.ID].Sync.Error, "500") || cs[b.ID].Sync.State != "synced" {
		t.Fatalf("A should wait for a retry while B syncs: %+v / %+v", cs[a.ID].Sync, cs[b.ID].Sync)
	}
	f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", a.ID), map[string]any{"body": "A2"}, nil)
	f.due()
	drainAll(t, f.srv)
	if bodies := issueBodies(f.fake); fmt.Sprint(bodies) != "[B A2]" {
		t.Fatalf("issue comments on GitHub: %q", bodies)
	}

	// Rate limits are honoured: the job waits at least as long as GitHub asked.
	f.fake.RateLimit("POST /repos/o/r/issues/1/comments", 1, 120)
	var rl Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "slow down"}, &rl)
	f.attempt()
	var runAfter int64
	f.srv.DB.QueryRow(`SELECT run_after FROM sync_jobs WHERE entity=?`, fmt.Sprintf("comment:%d", rl.ID)).Scan(&runAfter)
	if wait := time.Until(time.UnixMilli(runAfter)); wait < 110*time.Second {
		t.Fatalf("Retry-After not honoured: next attempt in %s", wait)
	}
}

// Definitive refusals block a job visibly until someone fixes and retries it (or discards
// it); only the actor or a writer can; refused credentials wait for the user to sign in
// again and are never replaced by the bot.
func TestSyncBlockedJobsRetryDiscardAndAuth(t *testing.T) {
	f := newSyncFixture(t)
	reader := client{t, f.ts.URL, signIn(t, f.ts, "reader")}
	reader.do("GET", f.base, nil, nil)

	f.fake.Fail("POST /repos/o/r/issues/1/comments", 422, 1)
	var c Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "rejected once"}, &c)
	f.attempt()
	got := f.comments(f.rev)[c.ID]
	if got.Sync.State != "blocked" || got.Sync.Reason != "rejected" || !strings.Contains(got.Sync.Error, "422") {
		t.Fatalf("422 should block: %+v", got.Sync)
	}
	if st := f.sync(); st.Blocked != 1 {
		t.Fatalf("PR summary should count the blocked job: %+v", st)
	}
	posts := f.fake.Called("POST /repos/o/r/issues/1/comments")
	f.due()
	f.attempt()
	if f.fake.Called("POST /repos/o/r/issues/1/comments") != posts {
		t.Fatal("a blocked job was retried automatically")
	}
	if code := reader.do("POST", fmt.Sprintf("/api/sync/jobs/%d/retry", got.Sync.Job), nil, nil); code != 403 {
		t.Fatalf("someone else's job retried by a reader: %d", code)
	}
	if code := f.rev.do("POST", fmt.Sprintf("/api/sync/jobs/%d/retry", got.Sync.Job), nil, nil); code != 204 {
		t.Fatalf("retry own job: %d", code)
	}
	drainAll(t, f.srv)
	if got := f.comments(f.rev)[c.ID]; got.Sync.State != "synced" {
		t.Fatalf("retried job not synced: %+v", got.Sync)
	}

	// Discarding keeps the comment in Unbottle only; a writer may discard others' jobs.
	f.fake.Fail("POST /repos/o/r/issues/1/comments", 403, 1)
	var d Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "keep me local"}, &d)
	f.attempt()
	got = f.comments(f.rev)[d.ID]
	if got.Sync.State != "blocked" || got.Sync.Reason != "denied" {
		t.Fatalf("403 should block as denied: %+v", got.Sync)
	}
	if code := f.author.do("POST", fmt.Sprintf("/api/sync/jobs/%d/discard", got.Sync.Job), nil, nil); code != 204 {
		t.Fatalf("writer discard: %d", code)
	}
	drainAll(t, f.srv)
	if got := f.comments(f.rev)[d.ID]; got.Body != "keep me local" || got.Sync.State != "local" {
		t.Fatalf("discarded comment should stay in Unbottle only: %+v", got)
	}
	for _, b := range issueBodies(f.fake) {
		if b == "keep me local" {
			t.Fatal("discarded comment reached GitHub")
		}
	}

	// GitHub refuses the reviewer's token: blocked until they sign in again.
	f.fake.Fail("POST /repos/o/r/issues/1/comments", 401, 1)
	var e Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "after sign-in"}, &e)
	f.attempt()
	if got := f.comments(f.rev)[e.ID]; got.Sync.State != "blocked" || got.Sync.Reason != "auth" {
		t.Fatalf("401 should block on credentials: %+v", got.Sync)
	}
	signIn(t, f.ts, "reviewer")
	drainAll(t, f.srv)
	if got := f.comments(f.rev)[e.ID]; got.Sync.State != "synced" {
		t.Fatalf("job not resumed after signing in again: %+v", got.Sync)
	}
	noBotWrites(t, f.fake)
}

// Pulls from GitHub keep local changes that haven't synced yet, never resurrect local
// deletions, and infer deletions only from complete listings.
func TestSyncInboundKeepsUnsyncedLocalIntent(t *testing.T) {
	f := newSyncFixture(t)
	var keep, gone, thread, x Comment
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "original"}, &keep)
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "doomed"}, &gone)
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "thread", "filePath": "a.go", "line": 3, "side": "RIGHT"}, &thread)
	f.rev.do("POST", f.base+"/comments", map[string]any{"body": "deleted on GitHub later"}, &x)
	drainAll(t, f.srv)
	cs := f.comments(f.rev)

	f.fake.SetDown(true)
	f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", keep.ID), map[string]any{"body": "local edit"}, nil)
	f.rev.do("DELETE", fmt.Sprintf("/api/comments/%d", gone.ID), nil, nil)
	f.author.do("PATCH", fmt.Sprintf("/api/comments/%d", thread.ID), map[string]any{"resolved": true}, nil)
	f.author.do("PATCH", f.base, map[string]any{"title": "Local title"}, nil)
	f.author.do("PATCH", f.base+"/meta", map[string]any{"addReviewers": []string{"carol"}}, nil)
	f.attempt()
	f.fake.SetDown(false)
	// Meanwhile on github.com:
	f.fake.EditCommentAs(cs[keep.ID].GitHubID, "edited on GitHub")

	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatalf("pull: %d", code)
	}
	cs = f.comments(f.rev)
	if cs[keep.ID].Body != "local edit" || !cs[gone.ID].Deleted || !cs[thread.ID].Resolved {
		t.Fatalf("pull overwrote unsynced local changes: %+v | %+v | %+v", cs[keep.ID], cs[gone.ID], cs[thread.ID])
	}
	var pr PR
	f.author.do("GET", f.base, nil, &pr)
	if pr.Title != "Local title" || !containsFold(pr.Meta.Reviewers, "carol") {
		t.Fatalf("pull overwrote unsynced PR changes: %q %+v", pr.Title, pr.Meta)
	}

	// A partial read (one listing failed) deletes nothing and is reported.
	f.fake.DeleteCommentAs(cs[x.ID].GitHubID)
	f.fake.Fail("GET /repos/o/r/issues/1/comments", 500, 1)
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 502 {
		t.Fatalf("failed pull should report 502, got %d", code)
	}
	if got := f.comments(f.rev)[x.ID]; got.Deleted {
		t.Fatal("partial read deleted a comment")
	}
	if st := f.sync(); st.PullError == "" {
		t.Fatalf("pull failure not recorded: %+v", st)
	}

	// Local intent reaches GitHub; afterwards GitHub and Unbottle agree.
	f.due()
	drainAll(t, f.srv)
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatalf("pull: %d", code)
	}
	cs = f.comments(f.rev)
	if cs[keep.ID].Body != "local edit" || !cs[gone.ID].Deleted || !cs[thread.ID].Resolved || !cs[x.ID].Deleted {
		t.Fatalf("after sync: %+v | %+v | %+v | %+v", cs[keep.ID], cs[gone.ID], cs[thread.ID], cs[x.ID])
	}
	if !containsUnmarked(f.fake.Edits(), fmt.Sprintf("edit %d: local edit", cs[keep.ID].GitHubID)) || !f.fake.Resolved(fmt.Sprintf("T_%d", cs[thread.ID].GitHubID)) {
		t.Fatalf("local intent not on GitHub: %q", f.fake.Edits())
	}
	if gp := f.fake.PR(1); gp["title"] != "Local title" {
		t.Fatalf("title not on GitHub: %v", gp["title"])
	}
	for _, b := range issueBodies(f.fake) {
		if b == "doomed" {
			t.Fatal("locally deleted comment still on GitHub")
		}
	}
	if st := f.sync(); st.PullError != "" || st.PulledAt == "" {
		t.Fatalf("freshness not recorded: %+v", st)
	}
}

// Access verified while GitHub was up keeps working through an outage and a restart, within
// the grace bound. Unverified users get nothing; a definitive answer clears stored access.
func TestAccessDuringOutage(t *testing.T) {
	f := newSyncFixture(t)
	carol := client{t, f.ts.URL, signIn(t, f.ts, "carol")} // never opened the repo
	f.fake.SetDown(true)

	if code := f.rev.do("GET", f.base, nil, nil); code != 200 {
		t.Fatalf("verified reviewer during outage: %d", code)
	}
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{"body": "saved during outage"}, nil); code != 201 {
		t.Fatalf("comment during outage: %d", code)
	}
	if code := carol.do("GET", f.base, nil, nil); code != 503 {
		t.Fatalf("unverified user during outage should get 503, got %d", code)
	}
	var prs []PR
	if code := carol.do("GET", "/api/prs?state=all", nil, &prs); code != 503 || len(prs) != 0 {
		t.Fatalf("unverified user listing PRs during outage: %d %d", code, len(prs))
	}

	f.restart()
	carol.base = f.ts.URL
	if code := f.rev.do("GET", f.base+"/comments", nil, nil); code != 200 {
		t.Fatalf("verified reviewer after restart during outage: %d", code)
	}
	var ov map[string]any
	f.rev.do("GET", "/api/sync", nil, &ov)
	if ov["accessVerifiedAt"] == nil || ov["githubDown"] != true {
		t.Fatalf("degraded access not reported: %v", ov)
	}

	// An expired GitHub token that can't be refreshed (GitHub down) keeps the session.
	f.srv.DB.Exec(`UPDATE users SET token_expires_at='2000-01-01T00:00:00Z' WHERE login='author'`)
	f.srv.Auth.InvalidateUser(userID(t, f.srv, "author"))
	if code := f.author.do("POST", f.base+"/comments", map[string]any{"body": "still signed in"}, nil); code != 201 {
		t.Fatalf("expired token during outage ended the session: %d", code)
	}
	f.author.do("GET", "/api/sync", nil, &ov)
	if ov["githubSessionStale"] != true {
		t.Fatalf("stale GitHub session not reported: %v", ov)
	}

	// Beyond the grace bound, stored access no longer counts.
	f.srv.DB.Exec(`UPDATE repo_grants SET verified_at=? WHERE user_id=(SELECT id FROM users WHERE login='reviewer')`, time.Now().Add(-DefaultAccessGrace-time.Hour).UnixMilli())
	if code := f.rev.do("GET", f.base, nil, nil); code != 503 {
		t.Fatalf("access older than the grace should not be used: %d", code)
	}

	// GitHub answers again and says the reviewer lost access: stored access is cleared.
	f.fake.SetDown(false)
	f.fake.SetPermission("o/r", "reviewer", "")
	f.restart()
	if code := f.rev.do("GET", f.base, nil, nil); code != 404 {
		t.Fatalf("revoked reviewer: %d", code)
	}
	var n int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM repo_access WHERE user_id=(SELECT id FROM users WHERE login='reviewer')`).Scan(&n)
	if n != 0 {
		t.Fatal("definitive revocation left stored access")
	}
}

// Webhook deliveries are recorded durably and survive an outage and a restart.
func TestWebhookIsDurable(t *testing.T) {
	f := newSyncFixture(t)
	f.srv.WebhookSecret = "whsecret"
	// Someone comments on github.com.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/v3/repos/o/r/issues/1/comments", strings.NewReader(`{"body":"from GitHub"}`))
	req.Header.Set("Authorization", "Bearer tok-carol")
	f.fake.ServeHTTP(rec, req)

	f.fake.SetDown(true)
	payload, _ := json.Marshal(map[string]any{"action": "created", "repository": map[string]any{"id": ghfake.RepoID("o/r"), "name": "r", "owner": map[string]any{"login": "o"}},
		"issue": map[string]any{"number": 1, "pull_request": map[string]any{}}})
	send := func(base string) int {
		mac := hmac.New(sha256.New, []byte("whsecret"))
		mac.Write(payload)
		r, _ := http.NewRequest("POST", base+"/webhooks/github", bytes.NewReader(payload))
		r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		r.Header.Set("X-GitHub-Event", "issue_comment")
		r.Header.Set("X-GitHub-Delivery", "d1")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := send(f.ts.URL); code != 202 {
		t.Fatalf("webhook: %d", code)
	}
	f.srv.ReconcileOnce(context.Background())
	var attempts int
	var lastErr string
	f.srv.DB.QueryRow(`SELECT attempts, last_error FROM inbound_tasks WHERE key='pr:1:1'`).Scan(&attempts, &lastErr)
	if attempts != 1 || lastErr == "" {
		t.Fatalf("failed inbound task should be kept for retry: %d %q", attempts, lastErr)
	}

	f.restart()
	f.srv.WebhookSecret = "whsecret"
	f.fake.SetDown(false)
	f.due()
	f.srv.ReconcileOnce(context.Background())
	var found bool
	for _, c := range f.comments(f.author) {
		found = found || (c.Body == "from GitHub" && c.Author == "carol")
	}
	var left int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM inbound_tasks`).Scan(&left)
	if !found || left != 0 {
		t.Fatalf("webhook work not done after restart: found=%v left=%d", found, left)
	}
	if code := send(f.ts.URL); code != 200 {
		t.Fatalf("redelivery should be deduplicated: %d", code)
	}
}
