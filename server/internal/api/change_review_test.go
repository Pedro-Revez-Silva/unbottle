package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

type reviewReqT struct {
	Change   changeT     `json:"change"`
	PR       int64       `json:"pr"`
	Revision *RevisionID `json:"revision"`
	Created  bool        `json:"created"`
	Updated  bool        `json:"updated"`
}

func (f *changeFixture) requestReview(c client, id, head string) (int, reviewReqT, map[string]any) {
	f.e.t.Helper()
	code, raw := c.send("POST", f.base+"/"+id+"/review", map[string]any{"expectedHead": head})
	var out reviewReqT
	var body map[string]any
	json.Unmarshal([]byte(raw), &out)
	json.Unmarshal([]byte(raw), &body)
	return code, out, body
}

func (f *changeFixture) mustReview(c client, id, head string, want int) reviewReqT {
	f.e.t.Helper()
	code, out, body := f.requestReview(c, id, head)
	if code != want || out.PR == 0 || out.Revision == nil {
		f.e.t.Fatalf("request review of %s: %d %v, want %d", id, code, body, want)
	}
	return out
}

func (f *changeFixture) reviewRef(id string) string {
	f.e.t.Helper()
	out, err := exec.Command("git", "-C", f.mainDir(), "for-each-ref", "--format=%(objectname)", "refs/unbottle/review/"+id).CombinedOutput()
	if err != nil {
		f.e.t.Fatalf("for-each-ref: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *changeFixture) pr(c client, id int64) PR {
	f.e.t.Helper()
	var p PR
	if code := c.do("GET", fmt.Sprintf("/api/prs/%d", id), nil, &p); code != 200 {
		f.e.t.Fatalf("PR %d: %d", id, code)
	}
	return p
}

func (f *changeFixture) prDiff(c client, id int64, query string) diffT {
	f.e.t.Helper()
	var d diffT
	if code := c.do("GET", fmt.Sprintf("/api/prs/%d/diff?lines=1%s", id, query), nil, &d); code != 200 {
		f.e.t.Fatalf("PR %d diff: %d", id, code)
	}
	return d
}

func (f *changeFixture) prState(id int64) (string, string) {
	f.e.t.Helper()
	var state, merged string
	f.e.srv.DB.QueryRow(`SELECT state, merged_sha FROM prs WHERE id=?`, id).Scan(&state, &merged)
	return state, merged
}

func (f *changeFixture) protectMain(rule map[string]any) {
	f.e.t.Helper()
	rule["pattern"] = "main"
	if code, body := f.carol.raw("POST", "/api/repos/notes/protections", rule); code != 201 {
		f.e.t.Fatalf("protect main: %d %v", code, body)
	}
}

func diffPaths(d diffT) []string {
	var out []string
	for _, f := range d.Files {
		out = append(out, f.Path)
	}
	return out
}

func inMain(f *changeFixture, oid string) bool {
	return exec.Command("git", "-C", f.mainDir(), "cat-file", "-e", oid).Run() == nil
}

func TestChangeReviewShowsExactRevisions(t *testing.T) {
	f := newChangeFixture(t)
	empty := f.create(f.dan, "Empty")
	if code, _, body := f.requestReview(f.dan, empty.ID, empty.Head); code != 409 || body["reason"] != "nothing_to_review" {
		t.Fatalf("review of a change without saves: %d %v", code, body)
	}
	ch := f.create(f.dan, "Notes")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\ntwo\n"))
	if code, _, body := f.requestReview(f.erin, ch.ID, ch.Head); code != 403 {
		t.Fatalf("a reader asked for review: %d %v", code, body)
	}
	if code, _, body := f.requestReview(f.carol, ch.ID, ch.Head); code != 403 || body["reason"] != "not_owner" {
		t.Fatalf("someone other than the owner asked for review: %d %v", code, body)
	}
	if code, _, body := f.requestReview(f.dan, ch.ID, ch.Base); code != 409 || body["reason"] != "stale_head" {
		t.Fatalf("review of a head that isn't the change's: %d %v", code, body)
	}
	first := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	r1 := first.Revision.ID
	if !first.Created || first.Change.Review == nil || first.Change.Review.PR != first.PR || first.Change.Review.Moved {
		t.Fatalf("first request: %+v %+v", first, first.Change.Review)
	}
	main := f.mainDir()
	if gitIn(t, main, "rev-parse", r1+"^{tree}") != gitIn(t, f.storeDir(), "rev-parse", ch.Head+"^{tree}") || gitIn(t, main, "rev-parse", r1+"^@") != ch.Base {
		t.Fatal("the review commit isn't the change's tree on its base")
	}
	if f.reviewRef(ch.ID) != r1 {
		t.Fatalf("review ref %q, want %s", f.reviewRef(ch.ID), r1)
	}
	if inMain(f, ch.Head) {
		t.Fatal("the change's save commit reached the repository's store")
	}
	gitIn(t, main, "fsck", "--strict", "--no-dangling")
	p := f.pr(f.erin, first.PR)
	if p.HeadSHA != r1 || p.MergeBase != ch.Base || p.BaseRef != "main" || len(p.Revisions) != 1 || p.Change == nil || p.Change.ID != ch.ID || p.Change.Moved {
		t.Fatalf("PR: %+v %+v", p, p.Change)
	}
	var changeDiff diffT
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/diff?lines=1", nil, &changeDiff); code != 200 {
		t.Fatalf("change diff: %d", code)
	}
	shown := f.prDiff(f.erin, first.PR, "")
	if fmt.Sprint(shown.Files) != fmt.Sprint(changeDiff.Files) || len(shown.Files) != 1 {
		t.Fatalf("PR diff %+v, change diff %+v", shown.Files, changeDiff.Files)
	}
	if code := f.erin.do("POST", fmt.Sprintf("/api/prs/%d/reviews", first.PR), map[string]any{"event": "COMMENT", "body": "read it", "headSha": r1}, nil); code != 201 {
		t.Fatalf("erin's review: %d", code)
	}

	later := f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "three\n"))
	if got := f.prDiff(f.erin, first.PR, ""); fmt.Sprint(got) != fmt.Sprint(shown) {
		t.Fatalf("a save changed the review: %+v", got)
	}
	if v := f.get(f.dan, ch.ID).Review; v == nil || !v.Moved || v.NewerSaves != 1 || v.Revision.ID != r1 {
		t.Fatalf("change after a save: %+v", v)
	}
	if p := f.pr(f.erin, first.PR); p.HeadSHA != r1 || !p.Change.Moved || p.Change.NewerSaves != 1 {
		t.Fatalf("PR after a save: %s %+v", p.HeadSHA, p.Change)
	}
	second := f.mustReview(f.dan, ch.ID, later.Head, 200)
	r2 := second.Revision.ID
	if second.Created || !second.Updated || second.PR != first.PR || r2 == r1 || f.reviewRef(ch.ID) != r2 {
		t.Fatalf("update: %+v", second)
	}
	p = f.pr(f.erin, first.PR)
	if p.HeadSHA != r2 || len(p.Revisions) != 2 || p.LastReviewed != r1 || p.Change.Moved {
		t.Fatalf("PR after the update: head %s revisions %d last reviewed %s %+v", p.HeadSHA, len(p.Revisions), p.LastReviewed, p.Change)
	}
	if since := f.prDiff(f.erin, first.PR, "&since="+p.LastReviewed); fmt.Sprint(diffPaths(since)) != "[b.txt]" {
		t.Fatalf("changes since erin's review: %v", diffPaths(since))
	}
	again := f.mustReview(f.dan, ch.ID, later.Head, 200)
	if again.Created || again.Updated || again.Revision.ID != r2 || len(f.pr(f.erin, first.PR).Revisions) != 2 {
		t.Fatalf("asking again without a save: %+v", again)
	}
	if n := audited(t, f.e.srv, "change.review_requested"); n != 2 {
		t.Fatalf("%d review requests audited, want 2", n)
	}
}

func TestChangeReviewToolset(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Toolset")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\ntwo\nthree\n"), put("b.txt", "four\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	prPath := fmt.Sprintf("/api/prs/%d", rr.PR)
	var thread Comment
	if code := f.carol.do("POST", prPath+"/comments", map[string]any{"body": "why two?", "filePath": "a.txt", "line": 2, "side": "RIGHT"}, &thread); code != 201 || thread.ID == 0 {
		t.Fatalf("line comment: %d %+v", code, thread)
	}
	if code := f.dan.do("POST", prPath+"/comments", map[string]any{"body": "it counts", "parentId": thread.ID}, nil); code != 201 {
		t.Fatalf("reply: %d", code)
	}
	if code := f.carol.do("PATCH", fmt.Sprintf("/api/comments/%d", thread.ID), map[string]any{"resolved": true}, nil); code != 200 && code != 204 {
		t.Fatalf("resolve: %d", code)
	}
	if code := f.carol.do("POST", prPath+"/comments", map[string]any{"body": "nit", "filePath": "b.txt", "line": 1, "side": "RIGHT", "pending": true}, nil); code != 201 {
		t.Fatalf("pending comment: %d", code)
	}
	if code, body := f.carol.raw("POST", prPath+"/reviews", map[string]any{"event": "APPROVE"}); code != 400 || body["reason"] != "head_required" {
		t.Fatalf("a verdict without the revision it is for: %d %v", code, body)
	}
	if code, body := f.carol.raw("POST", prPath+"/reviews", map[string]any{"event": "APPROVE", "headSha": ch.Base}); code != 409 || body["reason"] != "head_changed" {
		t.Fatalf("a verdict for a revision the PR doesn't show: %d %v", code, body)
	}
	if code := f.carol.do("POST", prPath+"/reviews", map[string]any{"event": "APPROVE", "headSha": rr.Revision.ID}, nil); code != 201 {
		t.Fatalf("approve: %d", code)
	}
	var state, at string
	f.e.srv.DB.QueryRow(`SELECT state, commit_sha FROM pr_reviews WHERE pr_id=? ORDER BY id DESC LIMIT 1`, rr.PR).Scan(&state, &at)
	var pending int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM comments WHERE pr_id=? AND pending=1`, rr.PR).Scan(&pending)
	if state != "APPROVED" || at != rr.Revision.ID || pending != 0 {
		t.Fatalf("verdict %s at %s (head %s), %d pending", state, at, rr.Revision.ID, pending)
	}
	var auto walkthroughResp
	if code := f.erin.do("GET", prPath+"/walkthrough", nil, &auto); code != 200 || len(auto.Sections) == 0 || len(auto.Sections[0].Hunks) == 0 {
		t.Fatalf("walkthrough: %d %+v", code, auto)
	}
	var hunks []string
	for _, sec := range auto.Sections {
		for _, h := range sec.Hunks {
			hunks = append(hunks, h.HunkID)
		}
	}
	var proposed proposalResult
	if code := f.erin.do("POST", prPath+"/walkthrough/proposals", map[string]any{"sections": []map[string]any{{"title": "All of it", "hunks": hunks}}}, &proposed); code != 201 {
		t.Fatalf("proposal: %d", code)
	}
	var accepted walkthroughResp
	if code := f.dan.do("POST", fmt.Sprintf("%s/walkthrough/proposals/%d/accept", prPath, proposed.Proposal.ID), nil, &accepted); code != 200 || accepted.Mode != "authored" || accepted.Sections[0].Title != "All of it" {
		t.Fatalf("accept: %d %+v", code, accepted)
	}
	if code := uploadImage(t, f.dan, rr.PR, "shot.png", pngBytes, "image/png"); code != 201 {
		t.Fatalf("media: %d", code)
	}

	cs, err := mcpSession(t, f.e.ts.URL, f.erin.token)
	if err != nil {
		t.Fatal(err)
	}
	if res := callTool(t, cs, "get_pr_context", map[string]any{"pr": rr.PR}); res.IsError || !strings.Contains(resultText(res), "# Toolset") {
		t.Fatalf("get_pr_context: %s", resultText(res))
	}
	res := callTool(t, cs, "add_comment", map[string]any{"pr": rr.PR, "body": "agent note", "file": "a.txt", "line": 3})
	var agent Comment
	json.Unmarshal([]byte(resultText(res)), &agent)
	if res.IsError || agent.ID == 0 || agent.FilePath != "a.txt" {
		t.Fatalf("add_comment: %s", resultText(res))
	}
	if res := callTool(t, cs, "add_comment", map[string]any{"pr": rr.PR, "body": "agreed", "reply_to": thread.ID}); res.IsError {
		t.Fatalf("reply through MCP: %s", resultText(res))
	}
	if res := callTool(t, cs, "add_comment", map[string]any{"pr": rr.PR, "body": "pending from the agent", "file": "b.txt", "line": 1, "pending": true}); res.IsError {
		t.Fatalf("pending through MCP: %s", resultText(res))
	}
	if res := callTool(t, cs, "submit_review", map[string]any{"pr": rr.PR, "event": "COMMENT", "body": "agent review"}); !res.IsError || !strings.Contains(resultText(res), "the revision you reviewed") {
		t.Fatalf("submit_review without the revision: %s", resultText(res))
	}
	if res := callTool(t, cs, "submit_review", map[string]any{"pr": rr.PR, "event": "COMMENT", "body": "agent review", "head": rr.Revision.ID}); res.IsError {
		t.Fatalf("submit_review: %s", resultText(res))
	}
	if res := callTool(t, cs, "list_comments", map[string]any{"pr": rr.PR}); res.IsError || !strings.Contains(resultText(res), "pending from the agent") || !strings.Contains(resultText(res), "agreed") {
		t.Fatalf("list_comments: %s", resultText(res))
	}
	if res := callTool(t, cs, "propose_walkthrough", map[string]any{"pr": rr.PR, "rationale": "agent order", "sections": []map[string]any{{"title": "Agent", "hunks": hunks}}}); res.IsError {
		t.Fatalf("propose_walkthrough: %s", resultText(res))
	}
	if res := callTool(t, cs, "get_status", map[string]any{"pr": rr.PR}); res.IsError || !strings.Contains(resultText(res), `"land"`) {
		t.Fatalf("get_status: %s", resultText(res))
	}
	dan, err := mcpSession(t, f.e.ts.URL, f.dan.token)
	if err != nil {
		t.Fatal(err)
	}
	if res := callTool(t, dan, "add_diagram", map[string]any{"pr": rr.PR, "steps": []map[string]any{{"title": "flow", "source": "graph TD; A-->B"}}}); res.IsError {
		t.Fatalf("add_diagram: %s", resultText(res))
	}
	saved := f.mustSave(f.dan, ch.ID, ch.Head, put("c.txt", "five\n"))
	res = callTool(t, dan, "request_change_review", map[string]any{"repo": "notes", "change": ch.ID, "expectedHead": saved.Head})
	var updated reviewReqT
	json.Unmarshal([]byte(resultText(res)), &updated)
	if res.IsError || updated.PR != rr.PR || !updated.Updated || updated.Revision.ID == rr.Revision.ID {
		t.Fatalf("request_change_review: %s", resultText(res))
	}
}

func TestReviewedChangeLandsUnderProtection(t *testing.T) {
	f := newChangeFixture(t)
	f.protectMain(map[string]any{"requiredApprovals": 1})
	ch := f.create(f.dan, "Guarded")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 409 || body["reason"] != "protected_branch" || !strings.Contains(fmt.Sprint(body["error"]), "request a review") {
		t.Fatalf("land without a review: %d %v", code, body)
	}
	if st := f.get(f.dan, ch.ID).Status; st == nil || fmt.Sprint(st.Blockers) != "[protected_branch]" {
		t.Fatalf("status without a review: %+v", st)
	}
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	tip := f.tip()
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 409 || body["reason"] != "review_not_ready" || !strings.Contains(fmt.Sprint(body["blockers"]), "approval") {
		t.Fatalf("land without an approval: %d %v", code, body)
	}
	if st := f.get(f.dan, ch.ID).Status; fmt.Sprint(st.Blockers) != "[review_not_ready]" || st.Landable {
		t.Fatalf("status with an unapproved review: %+v", st)
	}
	if code := f.dan.do("POST", fmt.Sprintf("/api/prs/%d/reviews", rr.PR), map[string]any{"event": "APPROVE", "headSha": rr.Revision.ID}, nil); code != 400 {
		t.Fatalf("the change's owner approved its review: %d", code)
	}
	if code := f.carol.do("POST", fmt.Sprintf("/api/prs/%d/reviews", rr.PR), map[string]any{"event": "APPROVE", "headSha": rr.Revision.ID}, nil); code != 201 {
		t.Fatalf("approve: %d", code)
	}
	saved := f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\nmore\n"))
	if code, body := f.land(f.dan, saved.ID, saved.Head); code != 409 || body["reason"] != "review_outdated" || body["newerSaves"] != float64(1) {
		t.Fatalf("land after a save: %d %v", code, body)
	}
	if st := f.get(f.dan, ch.ID).Status; fmt.Sprint(st.Blockers) != "[review_outdated]" {
		t.Fatalf("status after a save: %+v", st)
	}
	var status Status
	f.carol.do("GET", fmt.Sprintf("/api/prs/%d/status", rr.PR), nil, &status)
	if status.CanMerge || !strings.Contains(fmt.Sprint(status.Blockers), "newer save") {
		t.Fatalf("PR status after a save: %+v", status.Blockers)
	}
	updated := f.mustReview(f.dan, ch.ID, saved.Head, 200)
	if code, body := f.land(f.dan, saved.ID, saved.Head); code != 409 || body["reason"] != "review_not_ready" {
		t.Fatalf("an approval at the older revision counted: %d %v", code, body)
	}
	if code := f.carol.do("POST", fmt.Sprintf("/api/prs/%d/reviews", rr.PR), map[string]any{"event": "APPROVE", "headSha": updated.Revision.ID}, nil); code != 201 {
		t.Fatalf("approve the update: %d", code)
	}
	f.carol.do("GET", fmt.Sprintf("/api/prs/%d/status", rr.PR), nil, &status)
	if !status.CanMerge || status.Native == nil || fmt.Sprint(status.Native.Methods) != "[land]" {
		t.Fatalf("PR status when ready: %+v %+v", status.Blockers, status.Native)
	}
	if f.tip() != tip {
		t.Fatal("a refused land moved the branch")
	}
	code, body := f.land(f.dan, saved.ID, saved.Head)
	if code != 200 {
		t.Fatalf("land: %d %v", code, body)
	}
	landed := body["commit"].(string)
	if state, merged := f.prState(rr.PR); state != "merged" || merged != landed {
		t.Fatalf("PR after the land: %s %s, want merged %s", state, merged, landed)
	}
	if f.reviewRef(ch.ID) != "" {
		t.Fatal("the review ref outlived the land")
	}
	if gitIn(t, f.mainDir(), "rev-parse", landed+"^{tree}") != gitIn(t, f.mainDir(), "rev-parse", updated.Revision.ID+"^{tree}") || gitIn(t, f.mainDir(), "rev-parse", landed+"^") != tip {
		t.Fatal("the landed commit isn't the reviewed tree on the tip")
	}
	if v := f.get(f.erin, ch.ID).Review; v == nil || v.State != "merged" {
		t.Fatalf("the change's review after landing: %+v", v)
	}
}

func TestReviewPageMergeLandsThroughTheQueue(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "From the review page")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	merge := func(c client, pr int64, in map[string]any) (int, map[string]any) {
		return c.raw("POST", fmt.Sprintf("/api/prs/%d/merge", pr), in)
	}
	if code, body := merge(f.erin, rr.PR, map[string]any{}); code != 403 && code != 404 {
		t.Fatalf("a reader merged: %d %v", code, body)
	}
	if code, body := merge(f.carol, rr.PR, map[string]any{"method": "merge", "expectedHeadSha": rr.Revision.ID}); code != 409 || body["reason"] != "change_review" {
		t.Fatalf("merge method on a change's review: %d %v", code, body)
	}
	if code, body := merge(f.carol, rr.PR, map[string]any{"expectedHeadSha": ch.Base}); code != 409 || body["reason"] != "head_changed" {
		t.Fatalf("merge of a revision the caller didn't see: %d %v", code, body)
	}
	tip := f.tip()
	code, body := merge(f.carol, rr.PR, map[string]any{"method": "land", "expectedHeadSha": rr.Revision.ID})
	if code != 200 {
		t.Fatalf("merge: %d %v", code, body)
	}
	sha := body["sha"].(string)
	if f.tip() != sha || gitIn(t, f.mainDir(), "rev-parse", sha+"^") != tip || f.get(f.dan, ch.ID).State != "landed" {
		t.Fatalf("the merge didn't land the change as one commit: tip %s, sha %s", f.tip(), sha)
	}
	if state, merged := f.prState(rr.PR); state != "merged" || merged != sha || f.reviewRef(ch.ID) != "" {
		t.Fatalf("PR after the merge: %s %s ref %q", state, merged, f.reviewRef(ch.ID))
	}
	if code, body := merge(f.carol, rr.PR, map[string]any{"expectedHeadSha": rr.Revision.ID}); code != 200 || body["sha"] != sha || body["replayed"] != true {
		t.Fatalf("the same pinned merge of the merged review again: %d %v", code, body)
	}
	if code, body := merge(f.carol, rr.PR, map[string]any{}); code != 409 || body["reason"] != "review_changed" {
		t.Fatalf("an unpinned merge of the merged review: %d %v", code, body)
	}

	clash := f.create(f.dan, "Clash")
	clash = f.mustSave(f.dan, clash.ID, clash.Head, put("a.txt", "mine\n"))
	cr := f.mustReview(f.dan, clash.ID, clash.Head, 201)
	f.pushMain("a.txt", "theirs\n")
	if code, body := merge(f.carol, cr.PR, map[string]any{"expectedHeadSha": cr.Revision.ID}); code != 409 || body["reason"] != "conflict" {
		t.Fatalf("merge of a conflicting change: %d %v", code, body)
	}
	if state, _ := f.prState(cr.PR); state != "open" || f.get(f.dan, clash.ID).State != "open" || f.reviewRef(clash.ID) != cr.Revision.ID {
		t.Fatal("a conflicting merge closed the review or the change")
	}

	same := f.create(f.dan, "Already there")
	same = f.mustSave(f.dan, same.ID, same.Head, put("c.txt", "same\n"))
	sr := f.mustReview(f.dan, same.ID, same.Head, 201)
	f.pushMain("c.txt", "same\n")
	if code, body := merge(f.carol, sr.PR, map[string]any{"expectedHeadSha": sr.Revision.ID}); code != 409 || body["reason"] != "nothing_to_land" {
		t.Fatalf("merge of a change the branch already has: %d %v", code, body)
	}
}

func TestChangeReviewRefusesWhatDoesNotApply(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Limits")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	prPath := fmt.Sprintf("/api/prs/%d", rr.PR)
	for _, c := range []struct{ method, path string }{
		{"POST", "/apply-suggestions"}, {"POST", "/update-branch"}, {"PUT", "/auto-merge"}, {"POST", "/publish"}, {"GET", "/stack"},
	} {
		code, body := f.carol.raw(c.method, prPath+c.path, map[string]any{"enabled": true, "items": []any{}})
		if code != 409 || body["reason"] != "change_review" || !strings.Contains(fmt.Sprint(body["error"]), ch.ID) {
			t.Errorf("%s %s: %d %v", c.method, c.path, code, body)
		}
	}
	if code, body := f.dan.raw("POST", "/api/prs", map[string]any{"repo": "notes", "title": "sneak", "headRef": "refs/unbottle/review/" + ch.ID}); code != 400 {
		t.Fatalf("a PR on a review ref: %d %v", code, body)
	}
	if code := f.carol.do("PATCH", prPath, map[string]any{"state": "closed"}, nil); code != 200 {
		t.Fatalf("close: %d", code)
	}
	if code, body := f.carol.raw("PATCH", prPath, map[string]any{"state": "open"}); code != 409 || body["reason"] != "change_review" {
		t.Fatalf("reopen from the PR page: %d %v", code, body)
	}

	mustGit(t, f.h.clone, f.carol.token, "pull", "-q", "--rebase", "origin", "main")
	mustGit(t, f.h.clone, "", "checkout", "-q", "-b", "feature")
	f.h.commit(t, "f.txt", "f\n", "feature")
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", "feature")
	var below PR
	if code := f.carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feature", "headRef": "feature", "baseRef": "main"}, &below); code != 201 {
		t.Fatalf("feature PR: %d", code)
	}
	var onFeature changeT
	if code := f.dan.do("POST", f.base, map[string]any{"title": "On feature", "target": "feature"}, &onFeature); code != 201 {
		t.Fatalf("change on feature: %d", code)
	}
	onFeature = f.mustSave(f.dan, onFeature.ID, onFeature.Head, put("g.txt", "g\n"))
	f.mustReview(f.dan, onFeature.ID, onFeature.Head, 201)
	var stack Stack
	if code := f.carol.do("GET", fmt.Sprintf("/api/prs/%d/stack", below.ID), nil, &stack); code != 200 || len(stack.Layers) != 0 {
		t.Fatalf("a change's review joined a stack: %d %+v", code, stack)
	}
}

func TestChangeReviewEnds(t *testing.T) {
	f := newChangeFixture(t)
	gone := f.create(f.dan, "Abandoned")
	gone = f.mustSave(f.dan, gone.ID, gone.Head, put("a.txt", "one\n"))
	gr := f.mustReview(f.dan, gone.ID, gone.Head, 201)
	if code := f.dan.do("POST", f.base+"/"+gone.ID+"/abandon", nil, nil); code != 200 {
		t.Fatalf("abandon: %d", code)
	}
	if state, _ := f.prState(gr.PR); state != "closed" || f.reviewRef(gone.ID) != "" {
		t.Fatalf("abandoning left the review %s with ref %q", state, f.reviewRef(gone.ID))
	}

	kept := f.create(f.dan, "Kept")
	kept = f.mustSave(f.dan, kept.ID, kept.Head, put("b.txt", "two\n"))
	kr := f.mustReview(f.dan, kept.ID, kept.Head, 201)
	if code := f.carol.do("PATCH", fmt.Sprintf("/api/prs/%d", kr.PR), map[string]any{"state": "closed"}, nil); code != 200 {
		t.Fatalf("close the review: %d", code)
	}
	after := f.get(f.dan, kept.ID)
	if state, _ := f.prState(kr.PR); state != "closed" || f.reviewRef(kept.ID) != "" || after.State != "open" || after.Review == nil || after.Review.State != "closed" {
		t.Fatalf("closing the review: PR %s, ref %q, change %+v %+v", state, f.reviewRef(kept.ID), after, after.Review)
	}
	again := f.mustReview(f.dan, kept.ID, kept.Head, 200)
	if again.PR != kr.PR || again.Revision.ID == kr.Revision.ID || f.reviewRef(kept.ID) != again.Revision.ID || len(f.pr(f.erin, kr.PR).Revisions) != 2 {
		t.Fatalf("asking again: %+v ref %q", again, f.reviewRef(kept.ID))
	}
	if state, _ := f.prState(kr.PR); state != "open" {
		t.Fatalf("asking again left the review %s", state)
	}
}

func TestReviewCopyFailureMovesNothing(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Many objects")
	var ops []map[string]any
	for i := 0; i < 30; i++ {
		ops = append(ops, put(fmt.Sprintf("dir%d/sub/file%d.txt", i%5, i), fmt.Sprintf("content %d\n", i)))
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, ops...)
	failAt := func(n int) {
		copies := 0
		f.hook(func(_ context.Context, stage string) error {
			if stage == "copy-object" {
				if copies++; copies == n {
					return errInjected
				}
			}
			return nil
		})
	}
	failAt(12)
	if code, _, body := f.requestReview(f.dan, ch.ID, ch.Head); code != 500 {
		t.Fatalf("review with a failed copy: %d %v", code, body)
	}
	f.e.srv.changeHook.Store(nil)
	var prs int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM prs WHERE change_id=?`, ch.ID).Scan(&prs)
	if prs != 0 || f.reviewRef(ch.ID) != "" {
		t.Fatalf("a failed copy made %d PRs and ref %q", prs, f.reviewRef(ch.ID))
	}
	gitIn(t, f.mainDir(), "fsck", "--strict", "--no-dangling")
	first := f.mustReview(f.dan, ch.ID, ch.Head, 201)

	var more []map[string]any
	for i := 30; i < 60; i++ {
		more = append(more, put(fmt.Sprintf("dir%d/new/file%d.txt", i%5, i), fmt.Sprintf("content %d\n", i)))
	}
	saved := f.mustSave(f.dan, ch.ID, ch.Head, more...)
	failAt(9)
	if code, _, body := f.requestReview(f.dan, ch.ID, saved.Head); code != 500 {
		t.Fatalf("update with a failed copy: %d %v", code, body)
	}
	f.e.srv.changeHook.Store(nil)
	if p := f.pr(f.erin, first.PR); p.HeadSHA != first.Revision.ID || len(p.Revisions) != 1 || f.reviewRef(ch.ID) != first.Revision.ID {
		t.Fatalf("a failed update moved the PR to %s or the ref to %q", p.HeadSHA, f.reviewRef(ch.ID))
	}
	gitIn(t, f.mainDir(), "fsck", "--strict", "--no-dangling")
	if next := f.mustReview(f.dan, ch.ID, saved.Head, 200); f.reviewRef(ch.ID) != next.Revision.ID {
		t.Fatal("the update after the failure didn't move the ref")
	}
	gitIn(t, f.mainDir(), "fsck", "--strict", "--no-dangling")
}

func TestChangeReviewRacesStayConsistent(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Racing")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "0\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	var wg sync.WaitGroup
	heads := make(chan string, 64)
	wg.Add(2)
	go func() {
		defer wg.Done()
		head := ch.Head
		for i := 1; i <= 15; i++ {
			code, body := f.save(f.dan, ch.ID, head, put("a.txt", fmt.Sprintf("%d\n", i)))
			if code != 201 {
				t.Errorf("save %d: %d %v", i, code, body)
				return
			}
			head = body["change"].(map[string]any)["head"].(string)
			heads <- head
		}
		close(heads)
	}()
	go func() {
		defer wg.Done()
		for head := range heads {
			code, _, body := f.requestReview(f.dan, ch.ID, head)
			if code != 200 && !(code == 409 && body["reason"] == "stale_head") {
				t.Errorf("review update racing a save: %d %v", code, body)
			}
		}
	}()
	wg.Wait()
	var prHead, changeHead string
	f.e.srv.DB.QueryRow(`SELECT head_sha, change_head FROM prs WHERE id=?`, rr.PR).Scan(&prHead, &changeHead)
	if f.reviewRef(ch.ID) != prHead || gitIn(t, f.mainDir(), "rev-parse", prHead+"^{tree}") != gitIn(t, f.storeDir(), "rev-parse", changeHead+"^{tree}") {
		t.Fatalf("review %s and its ref %s disagree with the captured change head %s", prHead, f.reviewRef(ch.ID), changeHead)
	}

	cur := f.get(f.dan, ch.ID)
	f.mustReview(f.dan, ch.ID, cur.Head, 200)
	tip := f.tip()
	results := make(chan [2]any, 3)
	var lands sync.WaitGroup
	for i := 0; i < 2; i++ {
		lands.Add(1)
		go func() {
			defer lands.Done()
			code, body := f.land(f.carol, ch.ID, cur.Head)
			results <- [2]any{code, body}
		}()
	}
	lands.Add(1)
	go func() {
		defer lands.Done()
		code, _, body := f.requestReview(f.dan, ch.ID, cur.Head)
		results <- [2]any{code, body}
	}()
	lands.Wait()
	close(results)
	for r := range results {
		if code := r[0].(int); code != 200 && code != 409 {
			t.Errorf("a land or review racing a land: %d %v", code, r[1])
		}
	}
	if gitIn(t, f.mainDir(), "rev-parse", f.tip()+"^") != tip || f.get(f.dan, ch.ID).State != "landed" {
		t.Fatal("two lands of one reviewed change didn't land it exactly once")
	}
	if state, merged := f.prState(rr.PR); state != "merged" || merged != f.tip() || f.reviewRef(ch.ID) != "" {
		t.Fatalf("PR after racing lands: %s %s ref %q", state, merged, f.reviewRef(ch.ID))
	}
	var audits int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action='change.landed'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("%d lands audited", audits)
	}
}

func TestChangeReviewIsInvisibleBeyondFullReaders(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Private work")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("secret.txt", "classified\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	r := rr.Revision.ID
	public, err := db.OpenReadOnly(filepath.Join(f.e.tmp, "unbottle.db"), PublicDBConnections)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { public.Close() })
	f.e.srv.RepoVisibility, f.e.srv.PublicRepos, f.e.srv.PublicDB = true, true, public
	if code, body := f.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "public", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes public: %d %v", code, body)
	}
	missingPR, missingCommit := fmt.Sprint(rr.PR+1000), strings.Repeat("ab", 20)
	for _, c := range []client{f.frank, f.bob} {
		for _, p := range []string{"", "/diff", "/status", "/walkthrough", "/comments", "/stack", "/media"} {
			sameAsMissing(t, c, "GET", "/api/prs/%s"+p, nil, fmt.Sprint(rr.PR), missingPR)
		}
		sameAsMissing(t, c, "POST", "/api/prs/%s/merge", map[string]any{}, fmt.Sprint(rr.PR), missingPR)
		sameAsMissing(t, c, "POST", f.base+"/%s/review", map[string]any{"expectedHead": ch.Head}, ch.ID, "ch_nope")
		sameAsMissing(t, c, "GET", f.base+"/%s", nil, ch.ID, "ch_nope")
		hc, hb := c.send("GET", "/api/repos/notes/resolve?revision="+r, nil)
		mc, mb := c.send("GET", "/api/repos/notes/resolve?revision="+missingCommit, nil)
		if hc != 404 || hc != mc || strings.ReplaceAll(hb, r, "<sha>") != strings.ReplaceAll(mb, missingCommit, "<sha>") {
			t.Errorf("resolving the review commit: %d %s vs %d %s", hc, hb, mc, mb)
		}
		var prs []PR
		c.do("GET", "/api/prs?repo=notes", nil, &prs)
		for _, p := range prs {
			if p.ID == rr.PR {
				t.Errorf("a reader without a grant listed the review: %+v", p)
			}
		}
	}
	repoID := fmt.Sprint(f.h.detail.ID)
	hidden := fetchAnswer(t, plainClient, "GET", f.e.ts.URL+"/api/public/repos/"+repoID+"/resolve?revision="+r, nil, nil)
	missing := fetchAnswer(t, plainClient, "GET", f.e.ts.URL+"/api/public/repos/"+repoID+"/resolve?revision="+missingCommit, nil, nil)
	if hidden.code != 404 || answerDiff(hidden, missing, r, "<sha>", missingCommit, "<sha>") != "" {
		t.Fatalf("the public namespace resolved the review commit: %d %s", hidden.code, hidden.body)
	}
	gitAddress := func(token string) string {
		if token == "" {
			return f.e.ts.URL + "/public/git/" + repoID + ".git"
		}
		return f.h.url
	}
	for _, token := range []string{"", f.frank.token, f.erin.token, f.carol.token} {
		if out := mustGit(t, t.TempDir(), token, "ls-remote", gitAddress(token)); strings.Contains(out, "refs/unbottle") || strings.Contains(out, r) || !strings.Contains(out, "refs/heads/main") {
			t.Errorf("an advertisement shows the review: %q", out)
		}
	}
	push := fetchAnswer(t, plainClient, "GET", f.h.url+"/info/refs?service=git-receive-pack", nil, withToken(f.carol.token))
	if push.code != 200 || strings.Contains(push.body, "refs/unbottle") || strings.Contains(push.body, r) {
		t.Fatalf("the push advertisement shows the review: %d %q", push.code, push.body)
	}
	for _, token := range []string{"", f.frank.token} {
		work := t.TempDir()
		mustGit(t, work, token, "clone", "-q", gitAddress(token), "c")
		got, gerr := gitAuth(t, work+"/c", token, "fetch", "-q", "origin", r)
		want, werr := gitAuth(t, work+"/c", token, "fetch", "-q", "origin", missingCommit)
		if gerr == nil || werr == nil || strings.ReplaceAll(got, r, "<sha>") != strings.ReplaceAll(want, missingCommit, "<sha>") {
			t.Errorf("fetching the review commit by ID: %v %q vs %v %q", gerr, got, werr, want)
		}
		if _, err := gitAuth(t, work+"/c", "", "cat-file", "-e", r); err == nil {
			t.Error("a clone without a grant holds the review commit")
		}
	}
	published := storeOf(t, f.e, "notes")
	for _, ref := range storeRefs(t, published) {
		if strings.Contains(ref, "refs/unbottle") || strings.Contains(ref, r) {
			t.Fatalf("the published store holds the review: %v", storeRefs(t, published))
		}
	}
	if _, err := gitAuth(t, published, "", "cat-file", "-e", r); err == nil {
		t.Fatal("the published store holds the review commit")
	}
}

func TestReviewCoversOnlyItsCapturedBase(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Adds a file")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	original := gitIn(t, f.mainDir(), "show", "refs/heads/main:README.md")
	f.pushMain("README.md", "edited on main\n")
	code, body := f.sync(f.dan, ch.ID, ch.Head)
	if code != 200 && code != 201 {
		t.Fatalf("sync: %d %v", code, body)
	}
	synced := f.get(f.dan, ch.ID)
	reverted := f.mustSave(f.dan, ch.ID, synced.Head, put("README.md", original+"\n"))
	if gitIn(t, f.storeDir(), "rev-parse", reverted.Head+"^{tree}") != gitIn(t, f.mainDir(), "rev-parse", rr.Revision.ID+"^{tree}") {
		t.Fatal("the fixture didn't reproduce the reviewed tree after the sync and revert")
	}
	if code, body := f.land(f.dan, ch.ID, reverted.Head); code != 409 || body["reason"] != "review_outdated" {
		t.Fatalf("land of a synced change whose tree equals the reviewed one: %d %v", code, body)
	}
	if st := f.get(f.dan, ch.ID).Status; !strings.Contains(fmt.Sprint(st.Blockers), "review_outdated") {
		t.Fatalf("status: %+v", st)
	}
}

func TestReviewMergeHoldsToTheRevisionSeen(t *testing.T) {
	f := newChangeFixture(t)
	ahead := f.create(f.dan, "Ahead in the queue")
	ahead = f.mustSave(f.dan, ahead.ID, ahead.Head, put("first.txt", "first\n"))
	ch := f.create(f.dan, "Held")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.hook(func(ctx context.Context, stage string) error {
		if stage == "land-copied" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		return nil
	})
	go f.land(f.dan, ahead.ID, ahead.Head)
	<-entered
	merged := make(chan [2]any, 1)
	go func() {
		code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", rr.PR), map[string]any{"expectedHeadSha": rr.Revision.ID})
		merged <- [2]any{code, body}
	}()
	for queued, deadline := false, time.Now().Add(10*time.Second); !queued; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("the merge never joined the queue")
		}
		f.e.srv.changes.Load().qmu.Lock()
		for _, q := range f.e.srv.changes.Load().queues {
			queued = queued || len(q.jobs) > 0
		}
		f.e.srv.changes.Load().qmu.Unlock()
	}
	if code := f.carol.do("PATCH", fmt.Sprintf("/api/prs/%d", rr.PR), map[string]any{"state": "closed"}, nil); code != 200 {
		t.Fatalf("close while the merge waits: %d", code)
	}
	close(release)
	res := <-merged
	if res[0].(int) != 409 || res[1].(map[string]any)["reason"] != "review_changed" {
		t.Fatalf("a merge whose review closed while it was queued: %v", res)
	}
	f.e.srv.changeHook.Store(nil)
	if f.get(f.dan, ch.ID).State != "open" || f.get(f.dan, ahead.ID).State != "landed" {
		t.Fatal("a merge of a review closed while queued landed the change")
	}
	if code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", rr.PR), map[string]any{}); code != 409 || body["reason"] != "review_changed" {
		t.Fatalf("a merge of a closed review: %d %v", code, body)
	}
	for _, ref := range []string{"refs/unbottle/review/" + ch.ID, "unbottle/review/" + ch.ID, "refs/unbottle/review/" + ch.ID + "^0", "refs/unbottle/pr/" + fmt.Sprint(rr.PR) + "/" + rr.Revision.ID} {
		for _, side := range []string{"headRef", "baseRef"} {
			in := map[string]any{"repo": "notes", "title": "internal", "headRef": "main", "baseRef": "main"}
			in[side] = ref
			if code, body := f.dan.raw("POST", "/api/prs", in); code != 400 || !strings.Contains(fmt.Sprint(body["error"]), "internal") {
				t.Fatalf("a PR with %s %s: %d %v", side, ref, code, body)
			}
		}
	}
}

func TestReviewRecordIsAllOrNothing(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Atomic")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	first := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	saved := f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "two\n"))
	f.hook(func(ctx context.Context, stage string) error {
		if stage == "review-record" {
			return errInjected
		}
		return nil
	})
	if code, _, body := f.requestReview(f.dan, ch.ID, saved.Head); code != 500 {
		t.Fatalf("update with a failed record: %d %v", code, body)
	}
	f.e.srv.changeHook.Store(nil)
	var head, changeHead string
	var revisions int
	f.e.srv.DB.QueryRow(`SELECT head_sha, change_head FROM prs WHERE id=?`, first.PR).Scan(&head, &changeHead)
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM revisions WHERE pr_id=?`, first.PR).Scan(&revisions)
	if head != first.Revision.ID || changeHead != ch.Head || revisions != 1 || f.reviewRef(ch.ID) != first.Revision.ID {
		t.Fatalf("a failed update left head %s, change head %s, %d revisions, ref %q", head, changeHead, revisions, f.reviewRef(ch.ID))
	}
	if v := f.get(f.dan, ch.ID).Review; !v.Moved || v.NewerSaves != 1 {
		t.Fatalf("the change after a failed update: %+v", v)
	}
	next := f.mustReview(f.dan, ch.ID, saved.Head, 200)
	if !next.Updated || f.reviewRef(ch.ID) != next.Revision.ID || f.pr(f.erin, first.PR).HeadSHA != next.Revision.ID {
		t.Fatalf("the retry: %+v", next)
	}

	same := f.create(f.dan, "Same head twice")
	same = f.mustSave(f.dan, same.ID, same.Head, put("c.txt", "three\n"))
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, _ := f.requestReview(f.dan, same.ID, same.Head)
			codes <- code
		}()
	}
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for c := range codes {
		got[c]++
	}
	var pr int64
	f.e.srv.DB.QueryRow(`SELECT id FROM prs WHERE change_id=?`, same.ID).Scan(&pr)
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM revisions WHERE pr_id=?`, pr).Scan(&revisions)
	if got[201] != 1 || got[200] != 1 || revisions != 1 {
		t.Fatalf("two requests for one head: %v, %d revisions", got, revisions)
	}
}

func TestChangeReviewKeepsItsTargetAndBase(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Fixed target")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	mustGit(t, f.h.clone, f.carol.token, "pull", "-q", "--rebase", "origin", "main")
	mustGit(t, f.h.clone, "", "checkout", "-q", "-b", "other")
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", "other")
	mustGit(t, f.h.clone, "", "checkout", "-q", "main")
	if code, body := f.carol.raw("PATCH", fmt.Sprintf("/api/prs/%d/meta", rr.PR), map[string]any{"baseRef": "other"}); code != 409 || body["reason"] != "change_review" {
		t.Fatalf("retargeting a change's review: %d %v", code, body)
	}
	moved := f.pushMain("z.txt", "later\n")
	if code := f.carol.do("POST", fmt.Sprintf("/api/prs/%d/refresh", rr.PR), nil, nil); code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	p := f.pr(f.erin, rr.PR)
	if p.HeadSHA != rr.Revision.ID || p.MergeBase != ch.Base || p.BaseSHA != moved || p.BaseRef != "main" || len(p.Revisions) != 1 {
		t.Fatalf("after the target moved: head %s base %s merge base %s revisions %d", p.HeadSHA, p.BaseSHA, p.MergeBase, len(p.Revisions))
	}
	if code := f.carol.do("PATCH", fmt.Sprintf("/api/prs/%d", rr.PR), map[string]any{"state": "closed"}, nil); code != 200 {
		t.Fatalf("close: %d", code)
	}
	saved := f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "two\n"))
	if v := f.get(f.dan, ch.ID).Review; v.State != "closed" || !v.Moved || v.NewerSaves != 1 {
		t.Fatalf("a closed review of a saved change: %+v", v)
	}
	if p := f.pr(f.erin, rr.PR); p.Change == nil || !p.Change.Moved {
		t.Fatalf("the closed PR's change: %+v", p.Change)
	}
	again := f.mustReview(f.dan, ch.ID, saved.Head, 200)
	code, body := f.land(f.dan, ch.ID, saved.Head)
	if code != 200 {
		t.Fatalf("land: %d %v", code, body)
	}
	if code := f.carol.do("PATCH", fmt.Sprintf("/api/prs/%d", rr.PR), map[string]any{"title": "renamed"}, nil); code != 200 {
		t.Fatalf("rename: %d", code)
	}
	if state, merged := f.prState(rr.PR); state != "merged" || merged != body["commit"] || again.PR != rr.PR {
		t.Fatalf("a title edit after the land left %s %s", state, merged)
	}
}

func TestStartupSettlesReviewRefs(t *testing.T) {
	f := newChangeFixture(t)
	open := f.create(f.dan, "Open")
	open = f.mustSave(f.dan, open.ID, open.Head, put("a.txt", "one\n"))
	or := f.mustReview(f.dan, open.ID, open.Head, 201)
	shut := f.create(f.dan, "Shut")
	shut = f.mustSave(f.dan, shut.ID, shut.Head, put("b.txt", "two\n"))
	sr := f.mustReview(f.dan, shut.ID, shut.Head, 201)
	f.e.srv.DB.Exec(`UPDATE prs SET state='closed' WHERE id=?`, sr.PR)
	gitIn(t, f.mainDir(), "update-ref", "refs/unbottle/review/"+open.ID, open.Base)
	gitIn(t, f.mainDir(), "update-ref", "refs/unbottle/review/ch_stray", open.Base)
	f.e.srv.settleReviewRefs(context.Background())
	if f.reviewRef(open.ID) != or.Revision.ID || f.reviewRef(shut.ID) != "" || f.reviewRef("ch_stray") != "" {
		t.Fatalf("after settling: open %q shut %q stray %q", f.reviewRef(open.ID), f.reviewRef(shut.ID), f.reviewRef("ch_stray"))
	}
	gitIn(t, f.mainDir(), "update-ref", "-d", "refs/unbottle/review/"+open.ID)
	f.e.srv.DisableChanges()
	f.enable()
	if f.reviewRef(open.ID) != or.Revision.ID {
		t.Fatalf("starting changes didn't restore a missing open review ref: %q", f.reviewRef(open.ID))
	}
}

func TestRecoveredReviewLandPublishesOnce(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Recovered")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	events, stop := readEvents(t, f.erin)
	defer stop()
	failed := false
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-commit" && !failed {
			failed = true
			return errInjected
		}
		return nil
	})
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 || !failed {
		t.Fatalf("a land recovered after its commit failed: %d %v", code, body)
	}
	if state, _ := f.prState(rr.PR); state != "merged" || f.reviewRef(ch.ID) != "" {
		t.Fatalf("the recovered land left the review %s with ref %q", state, f.reviewRef(ch.ID))
	}
	want := fmt.Sprintf(`{"type":"pr","pr":%d}`, rr.PR)
	seen := 0
	for deadline := time.After(time.Second); ; {
		select {
		case ev := <-events:
			if strings.Contains(ev, want) {
				seen++
			}
			continue
		case <-deadline:
		}
		break
	}
	if seen != 1 {
		t.Fatalf("%d PR events for one recovered land", seen)
	}
}

func TestChangeListShowsTheReviewBlocker(t *testing.T) {
	f := newChangeFixture(t)
	f.protectMain(map[string]any{"requiredApprovals": 1})
	reviewed := f.create(f.dan, "Reviewed")
	reviewed = f.mustSave(f.dan, reviewed.ID, reviewed.Head, put("a.txt", "one\n"))
	f.mustReview(f.dan, reviewed.ID, reviewed.Head, 201)
	plain := f.create(f.dan, "Not reviewed")
	plain = f.mustSave(f.dan, plain.ID, plain.Head, put("b.txt", "two\n"))
	var idx indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=main", nil, &idx); code != 200 {
		t.Fatalf("index: %d", code)
	}
	blockers := map[string]string{}
	for _, row := range idx.Changes {
		blockers[row.ID] = fmt.Sprint(row.Status.Blockers)
	}
	if blockers[reviewed.ID] != "[review_not_ready]" || blockers[plain.ID] != "[protected_branch]" {
		t.Fatalf("list blockers: reviewed %s, not reviewed %s", blockers[reviewed.ID], blockers[plain.ID])
	}
}

func uploadRepoImage(t *testing.T, c client, query string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(map[string][]string)
	h["Content-Disposition"] = []string{`form-data; name="file"; filename="shot.png"`}
	h["Content-Type"] = []string{"image/png"}
	pw, _ := mw.CreatePart(h)
	pw.Write(pngBytes)
	mw.Close()
	req, _ := http.NewRequest("POST", c.base+"/api/repos/notes/media?"+query, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestMediaByBranchOrCommitSkipsAChangeReview(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Media")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	rr := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	for _, query := range []string{
		"branch=" + reviewRef(ch.ID) + "&commit=" + rr.Revision.ID,
		"branch=main&commit=" + rr.Revision.ID,
	} {
		if code, body := uploadRepoImage(t, f.dan, query); code != 404 {
			t.Errorf("upload by %s: %d %s", query, code, body)
		}
	}
	var attached int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM media WHERE pr_id=?`, rr.PR).Scan(&attached)
	if attached != 0 {
		t.Fatalf("%d media attached to the change's review", attached)
	}
	if code := uploadImage(t, f.dan, rr.PR, "shot.png", pngBytes, "image/png"); code != 201 {
		t.Fatalf("an upload addressed to the review's PR: %d", code)
	}
}
