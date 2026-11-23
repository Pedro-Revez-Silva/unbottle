package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const insertedAbove = "package a\n\nvar w = 0\nvar x = 1\nvar y = 2\n\nfunc A() {}\n"

type submittedJob struct {
	Kind    string
	Entity  string
	Payload string
	Keys    []string
}

func (f *syncFixture) lastJobID() int64 {
	f.t.Helper()
	var id sql.NullInt64
	if err := f.srv.DB.QueryRow(`SELECT MAX(id) FROM sync_jobs`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id.Int64
}

func (f *syncFixture) jobsAfter(id int64) []submittedJob {
	f.t.Helper()
	rows, err := f.srv.DB.Query(`SELECT id, kind, entity, payload FROM sync_jobs WHERE id>? ORDER BY id`, id)
	if err != nil {
		f.t.Fatal(err)
	}
	type row struct {
		id int64
		j  submittedJob
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.j.Kind, &r.j.Entity, &r.j.Payload); err != nil {
			f.t.Fatal(err)
		}
		all = append(all, r)
	}
	rows.Close()
	var out []submittedJob
	for _, r := range all {
		krows, err := f.srv.DB.Query(`SELECT key, subject FROM sync_job_keys WHERE job_id=?`, r.id)
		if err != nil {
			f.t.Fatal(err)
		}
		for krows.Next() {
			var k string
			var subject bool
			krows.Scan(&k, &subject)
			kind := "dep"
			if subject {
				kind = "subj"
			}
			r.j.Keys = append(r.j.Keys, kind+" "+k)
		}
		krows.Close()
		sort.Strings(r.j.Keys)
		out = append(out, r.j)
	}
	return out
}

func (f *syncFixture) pushAndRefresh(content string) string {
	f.t.Helper()
	os.WriteFile(filepath.Join(f.src, "a.go"), []byte(content), 0o644)
	run(f.t, f.src, "git", "commit", "-qam", "insert a line above")
	head := run(f.t, f.src, "git", "rev-parse", "HEAD")
	f.fake.SetHead(head)
	if code := f.author.do("POST", f.base+"/refresh", nil, nil); code != 200 {
		f.t.Fatalf("refresh: %d", code)
	}
	var p PR
	f.author.do("GET", f.base, nil, &p)
	if p.HeadSHA != head {
		f.t.Fatalf("the PR did not move to %s: %s", head, p.HeadSHA)
	}
	return head
}

func (f *syncFixture) pendingComment(c client, line int, body, head string) Comment {
	f.t.Helper()
	var out Comment
	if code := c.do("POST", f.base+"/comments", map[string]any{"body": body, "filePath": "a.go", "line": line, "side": "RIGHT", "pending": true, "expectedHeadSha": head}, &out); code != 201 {
		f.t.Fatalf("pending comment: %d", code)
	}
	return out
}

func (f *syncFixture) submit(c client, event, body, head string) Review {
	f.t.Helper()
	var rv Review
	if code := c.do("POST", f.base+"/reviews", map[string]any{"event": event, "body": body, "headSha": head}, &rv); code != 201 {
		f.t.Fatalf("submit review: %d", code)
	}
	return rv
}

func (f *syncFixture) githubReviewComment(body string) map[string]any {
	f.t.Helper()
	for _, c := range f.fake.ReviewComments() {
		if strings.Contains(fmt.Sprint(c["body"]), body) {
			return c
		}
	}
	f.t.Fatalf("GitHub has no review comment %q: %v", body, f.fake.ReviewComments())
	return nil
}

func TestPendingCommentIsPublishedOnTheRevisionItWasWrittenOn(t *testing.T) {
	f := newSyncFixture(t)
	written := f.head
	draft := f.pendingComment(f.rev, 4, "Why two variables here?", written)
	moved := f.pushAndRefresh(insertedAbove)

	rv := f.submit(f.rev, "APPROVE", "Looks fine apart from the question.", moved)
	if rv.CommitSHA != moved {
		t.Fatalf("the verdict is bound to %s, not the submitted head %s", rv.CommitSHA, moved)
	}
	c := f.comments(f.rev)[draft.ID]
	if c.Pending || c.CommitSHA != written || c.FilePath != "a.go" || c.Line != 4 || c.Side != "RIGHT" {
		t.Fatalf("published comment: pending=%t commit=%s %s:%d %s, want the revision it was written on %s a.go:4 RIGHT", c.Pending, c.CommitSHA, c.FilePath, c.Line, c.Side, written)
	}

	drainAll(t, f.srv)
	gc := f.githubReviewComment("Why two variables here?")
	if gc["commit_id"] != written || gc["path"] != "a.go" || fmt.Sprint(gc["line"]) != "4" || gc["side"] != "RIGHT" {
		t.Fatalf("GitHub's copy: %v, want commit %s a.go line 4 RIGHT", gc, written)
	}
	if got := f.comments(f.rev)[draft.ID]; got.GitHubID == 0 {
		t.Fatal("the comment was not mapped to its GitHub copy")
	}
	reviewed := 0
	for _, r := range f.fake.ReviewComments() {
		if strings.Contains(fmt.Sprint(r["body"]), "Why two variables here?") {
			reviewed++
		}
	}
	if reviewed != 1 || len(issueBodies(f.fake)) != 0 {
		t.Fatalf("the comment reached GitHub %d times as a review comment and %d as a conversation comment", reviewed, len(issueBodies(f.fake)))
	}
}

func TestPendingCommentsWrittenOnTheSubmittedHeadQueueOneReviewAsBefore(t *testing.T) {
	f := newSyncFixture(t)
	head := f.head
	first := f.pendingComment(f.rev, 4, "On the head.", head)
	outside := f.pendingComment(f.rev, 1000, "Outside GitHub's diff.", head)
	before := f.lastJobID()

	rv := f.submit(f.rev, "COMMENT", "Two notes.", head)

	var uid int64
	f.srv.DB.QueryRow(`SELECT author_id FROM comments WHERE id=?`, first.ID).Scan(&uid)
	cs := f.comments(f.rev)
	firstKey := commentSyncKey(t, f.srv.DB, first.ID)
	review := fmt.Sprintf("review:%d", rv.ID)
	want := []submittedJob{
		{Kind: jobReviewSubmit, Entity: review,
			Payload: mustJSON(t, reviewPayload{Event: "COMMENT", Body: "Two notes.", Commit: head, Comments: []reviewComment{{ID: first.ID, Key: firstKey, Path: "a.go", Line: 4, Side: "RIGHT", Body: "On the head."}}}),
			Keys:    sorted("dep reviewer:"+fmt.Sprint(f.pr.ID)+":u"+fmt.Sprint(uid), "subj "+review, fmt.Sprintf("subj comment:%d", first.ID))},
		{Kind: jobCommentCreate, Entity: fmt.Sprintf("comment:%d", outside.ID),
			Payload: mustJSON(t, commentCreatePayload{Mode: "anchored", Body: "Outside GitHub's diff."}),
			Keys:    sorted("dep "+review, fmt.Sprintf("subj comment:%d", outside.ID))},
	}
	got := f.jobsAfter(before)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("queued jobs:\n%v\nwant:\n%v", got, want)
	}
	for _, id := range []int64{first.ID, outside.ID} {
		if c := cs[id]; c.Pending || c.CommitSHA != head {
			t.Fatalf("comment %d: pending=%t commit=%s", id, c.Pending, c.CommitSHA)
		}
	}
}

func TestAReviewMixingTheHeadAndAnEarlierRevisionPublishesEachOnItsOwn(t *testing.T) {
	f := newSyncFixture(t)
	written := f.head
	earlier := f.pendingComment(f.rev, 4, "Written on the first revision.", written)
	moved := f.pushAndRefresh(insertedAbove)
	current := f.pendingComment(f.rev, 3, "Written on the new line.", moved)
	before := f.lastJobID()

	rv := f.submit(f.rev, "COMMENT", "Mixed.", moved)

	review := fmt.Sprintf("review:%d", rv.ID)
	jobs := f.jobsAfter(before)
	if len(jobs) != 2 || jobs[0].Kind != jobReviewSubmit || jobs[1].Kind != jobCommentCreate || jobs[1].Entity != fmt.Sprintf("comment:%d", earlier.ID) {
		t.Fatalf("queued jobs: %v", jobs)
	}
	var pl reviewPayload
	json.Unmarshal([]byte(jobs[0].Payload), &pl)
	if pl.Commit != moved || len(pl.Comments) != 1 || pl.Comments[0].ID != current.ID {
		t.Fatalf("the review carries %+v, want only the comment written on %s", pl, moved)
	}
	if jobs[1].Payload != mustJSON(t, commentCreatePayload{Mode: "line", Body: "Written on the first revision."}) || fmt.Sprint(jobs[1].Keys) != fmt.Sprint(sorted("dep "+review, fmt.Sprintf("subj comment:%d", earlier.ID))) {
		t.Fatalf("the earlier comment's job: %+v", jobs[1])
	}

	cs := f.comments(f.rev)
	if c := cs[earlier.ID]; c.CommitSHA != written || c.Line != 4 || c.Pending || c.ReviewID != rv.ID {
		t.Fatalf("earlier comment: %+v", c)
	}
	if c := cs[current.ID]; c.CommitSHA != moved || c.Line != 3 || c.Pending || c.ReviewID != rv.ID {
		t.Fatalf("current comment: %+v", c)
	}

	drainAll(t, f.srv)
	if gc := f.githubReviewComment("Written on the first revision."); gc["commit_id"] != written || fmt.Sprint(gc["line"]) != "4" || gc["side"] != "RIGHT" || gc["path"] != "a.go" {
		t.Fatalf("GitHub's copy of the earlier comment: %v", gc)
	}
	if gc := f.githubReviewComment("Written on the new line."); gc["commit_id"] != moved || fmt.Sprint(gc["line"]) != "3" {
		t.Fatalf("GitHub's copy of the current comment: %v", gc)
	}
	if f.fake.Reviews() != 1 {
		t.Fatalf("GitHub got %d reviews, want the one submitted", f.fake.Reviews())
	}
}

func TestPendingCommentOnAnUnlinkedPRKeepsItsRevision(t *testing.T) {
	f := newSyncFixture(t)
	if _, err := f.srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, authority) VALUES(2, 'local', ?, 'local')`, f.src); err != nil {
		t.Fatal(err)
	}
	grantLocal(t, f.srv, "local", "author", "reviewer")
	var p PR
	if code := f.author.do("POST", "/api/prs", map[string]any{"repo": "local", "title": "Local", "baseRef": "main", "headRef": "feat"}, &p); code != 201 {
		t.Fatalf("create local PR: %d", code)
	}
	f.base = fmt.Sprintf("/api/prs/%d", p.ID)
	written := f.head
	draft := f.pendingComment(f.rev, 4, "Native question.", written)
	before := f.lastJobID()
	os.WriteFile(filepath.Join(f.src, "a.go"), []byte(insertedAbove), 0o644)
	run(t, f.src, "git", "commit", "-qam", "insert a line above")
	moved := run(t, f.src, "git", "rev-parse", "HEAD")
	if code := f.author.do("POST", f.base+"/refresh", nil, nil); code != 200 {
		t.Fatalf("refresh: %d", code)
	}

	rv := f.submit(f.rev, "COMMENT", "", moved)
	if rv.CommitSHA != moved {
		t.Fatalf("review bound to %s, want %s", rv.CommitSHA, moved)
	}
	if c := f.comments(f.rev)[draft.ID]; c.Pending || c.CommitSHA != written || c.Line != 4 || c.Side != "RIGHT" || c.FilePath != "a.go" {
		t.Fatalf("published comment: %+v", c)
	}
	if jobs := f.jobsAfter(before); len(jobs) != 0 {
		t.Fatalf("an unlinked PR queued GitHub jobs: %v", jobs)
	}
}

func TestAPendingCommentWithNoRecordedRevisionIsPublishedOnTheSubmittedHeadAsBefore(t *testing.T) {
	f := newSyncFixture(t)
	draft := f.pendingComment(f.rev, 4, "Stored before revisions were recorded.", f.head)
	if _, err := f.srv.DB.Exec(`UPDATE comments SET commit_sha='' WHERE id=?`, draft.ID); err != nil {
		t.Fatal(err)
	}
	moved := f.pushAndRefresh(insertedAbove)
	before := f.lastJobID()

	rv := f.submit(f.rev, "COMMENT", "", moved)

	jobs := f.jobsAfter(before)
	var pl reviewPayload
	json.Unmarshal([]byte(jobs[0].Payload), &pl)
	if len(jobs) != 1 || pl.Commit != moved || len(pl.Comments) != 1 || pl.Comments[0].ID != draft.ID {
		t.Fatalf("queued jobs: %v", jobs)
	}
	if c := f.comments(f.rev)[draft.ID]; c.CommitSHA != moved || c.Pending || c.ReviewID != rv.ID {
		t.Fatalf("published comment: %+v", c)
	}
}

func TestAnEarlierRevisionCommentWithoutASyncMarkerReachesGitHubOnceAfterALostAnswer(t *testing.T) {
	f := newSyncFixture(t)
	draft := f.pendingComment(f.rev, 4, "Draft from before sync markers.", f.head)
	if _, err := f.srv.DB.Exec(`UPDATE comments SET sync_key='' WHERE id=?`, draft.ID); err != nil {
		t.Fatal(err)
	}
	moved := f.pushAndRefresh(insertedAbove)
	f.fake.FailAfter("POST /repos/o/r/pulls/1/comments$", 502, 1)
	f.submit(f.rev, "APPROVE", "", moved)
	f.attempt()
	f.restart()
	f.due()
	drainAll(t, f.srv)
	if code := f.author.do("POST", f.base+"/sync-comments", nil, nil); code != 200 {
		t.Fatalf("pull: %d", code)
	}
	remote := 0
	for _, c := range f.fake.ReviewComments() {
		if strings.Contains(fmt.Sprint(c["body"]), "Draft from before sync markers.") {
			remote++
		}
	}
	local := 0
	for _, c := range f.comments(f.author) {
		if c.Body == "Draft from before sync markers." {
			local++
		}
	}
	if remote != 1 || local != 1 {
		t.Fatalf("copies: GitHub %d, Unbottle after a pull %d, want one each", remote, local)
	}
}

func TestDiscardingAnAcceptedButUnconfirmedReviewKeepsAnEarlierRevisionComment(t *testing.T) {
	f := newSyncFixture(t)
	draft := f.pendingComment(f.rev, 4, "Written before the push.", f.head)
	moved := f.pushAndRefresh(insertedAbove)
	f.fake.FailAfter("POST /repos/o/r/pulls/1/reviews$", 502, 1)
	rv := f.submit(f.rev, "APPROVE", "", moved)
	f.attempt()
	jid, state, phase, _, _ := f.job(fmt.Sprintf("review:%d", rv.ID))
	if state != "queued" || phase != "sent" || f.fake.Reviews() != 1 {
		t.Fatalf("review job %s/%s with %d GitHub reviews, want an accepted but unconfirmed review", state, phase, f.fake.Reviews())
	}
	if code := f.rev.do("POST", fmt.Sprintf("/api/sync/jobs/%d/discard", jid), nil, nil); code != 204 {
		t.Fatalf("discard: %d", code)
	}
	f.restart()
	f.due()
	drainAll(t, f.srv)
	gc := f.githubReviewComment("Written before the push.")
	if gc["commit_id"] != f.head || len(f.fake.ReviewComments())+len(f.fake.IssueComments()) != 1 {
		t.Fatalf("GitHub copies: %v %v", f.fake.ReviewComments(), issueBodies(f.fake))
	}
	if c := f.comments(f.author)[draft.ID]; c.GitHubID == 0 {
		t.Fatal("the comment was not mapped to its GitHub copy")
	}
}

func TestAnEarlierRevisionCommentWhoseCommitLeftThePRBecomesALinkedConversationComment(t *testing.T) {
	f := newSyncFixture(t)
	written := f.head
	draft := f.pendingComment(f.rev, 4, "Written on a commit later rewritten away.", written)
	run(t, f.src, "git", "reset", "--hard", "main")
	moved := f.pushAndRefresh(insertedAbove)
	f.fake.RejectCommitOutsidePR("POST /repos/o/r/pulls/1/comments$", -1)
	f.submit(f.rev, "APPROVE", "", moved)
	drainAll(t, f.srv)
	f.fake.ClearFaults()
	bodies := issueBodies(f.fake)
	if f.fake.Reviews() != 1 || len(f.fake.ReviewComments()) != 0 || len(bodies) != 1 || !strings.Contains(bodies[0], "a.go` line 4** at `"+written[:7]+"`") || !strings.Contains(bodies[0], "Written on a commit later rewritten away.") {
		t.Fatalf("GitHub: %d reviews, review comments %v, conversation %v", f.fake.Reviews(), f.fake.ReviewComments(), bodies)
	}
	if c := f.comments(f.author)[draft.ID]; c.GitHubID == 0 || c.CommitSHA != written {
		t.Fatalf("published comment: %+v", c)
	}
}

func commentSyncKey(t *testing.T, db *sql.DB, id int64) string {
	t.Helper()
	var k string
	if err := db.QueryRow(`SELECT sync_key FROM comments WHERE id=?`, id).Scan(&k); err != nil {
		t.Fatal(err)
	}
	return k
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sorted(xs ...string) []string {
	sort.Strings(xs)
	return xs
}
