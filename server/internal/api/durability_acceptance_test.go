package api

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Review work may begin in Unbottle before its author opens the external copy.
// Publication must copy the existing review history, not just loose comments.
func TestPublicationCopiesExistingReviewHistory(t *testing.T) {
	f := newSyncFixture(t)
	var p PR
	if code := f.author.do("POST", "/api/prs", map[string]any{
		"repo": "r", "title": "Review locally first", "baseRef": "main", "headRef": "feat2", "publish": false,
	}, &p); code != 201 {
		t.Fatalf("create local PR: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	var c Comment
	if code := f.rev.do("POST", base+"/comments", map[string]any{
		"body": "Review snapshot", "filePath": "b.go", "line": 1, "pending": true,
	}, &c); code != 201 {
		t.Fatalf("draft: %d", code)
	}
	var rv Review
	if code := f.rev.do("POST", base+"/reviews", map[string]any{
		"event": "REQUEST_CHANGES", "body": "Please change the package name.",
	}, &rv); code != 201 {
		t.Fatalf("local review: %d", code)
	}
	if code := f.rev.do("PATCH", fmt.Sprintf("/api/comments/%d", c.ID), map[string]any{"resolved": true}, nil); code != 204 {
		t.Fatalf("local resolution: %d", code)
	}
	var manifest struct {
		Files []struct {
			Path  string
			Hunks []struct{ ID string }
		}
	}
	if code := f.rev.do("GET", base+"/diff", nil, &manifest); code != 200 {
		t.Fatalf("diff: %d", code)
	}
	var hunks []string
	for _, file := range manifest.Files {
		for _, h := range file.Hunks {
			hunks = append(hunks, h.ID)
		}
	}
	if len(hunks) == 0 {
		t.Fatal("fixture has no reviewable hunks")
	}
	if code := f.rev.do("PUT", base+"/viewed", map[string]any{"hunks": hunks, "viewed": true}, nil); code != 204 {
		t.Fatalf("viewed: %d", code)
	}
	if f.fake.Reviews() != 0 || len(f.fake.ReviewComments()) != 0 {
		t.Fatal("unpublished PR leaked its local discussion")
	}
	if code := f.author.do("POST", base+"/publish", map[string]any{}, &p); code != 200 {
		t.Fatalf("publish: %d", code)
	}
	drainAll(t, f.srv)
	f.author.do("GET", base, nil, &p)
	var reviews []Review
	f.rev.do("GET", base+"/reviews", nil, &reviews)
	if len(reviews) != 1 || reviews[0].GitHubURL == "" || f.fake.Reviews() != 1 {
		t.Errorf("pre-publication verdict was not mirrored: local=%+v remote count=%d", reviews, f.fake.Reviews())
	}
	var comments []Comment
	f.rev.do("GET", base+"/comments", nil, &comments)
	if len(comments) != 1 || comments[0].ReviewID != rv.ID || comments[0].GitHubID == 0 {
		t.Fatalf("published discussion lost its local review identity: %+v", comments)
	}
	if !f.fake.Resolved(fmt.Sprintf("T_%d", comments[0].GitHubID)) {
		t.Error("pre-publication thread resolution was not mirrored")
	}
	if !f.fake.Viewed(p.GitHubNumber, "reviewer", "b.go") {
		t.Error("pre-publication viewed state was not mirrored")
	}
	noBotWrites(t, f.fake)
}

// A review may be locally placeable but rejected by GitHub's smaller diff.
// The verdict and comments still need an external copy with their original actor.
func TestReviewCopiesAfterRejectedBatchPlacement(t *testing.T) {
	f := newSyncFixture(t)
	var c Comment
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{
		"body": "Please rename this", "filePath": "a.go", "line": 3, "pending": true,
	}, &c); code != 201 {
		t.Fatalf("draft: %d", code)
	}
	f.fake.RejectReviewPlacement("POST /repos/o/r/pulls/1/reviews$", 1)
	var rv Review
	if code := f.rev.do("POST", f.base+"/reviews", map[string]any{
		"event": "REQUEST_CHANGES", "body": "Names should describe the values.",
	}, &rv); code != 201 {
		t.Fatalf("save local review: %d", code)
	}
	f.attempt()
	f.due()
	f.attempt()
	if f.fake.Reviews() != 1 {
		t.Errorf("rejected inline placement prevented the verdict's external copy: %d reviews", f.fake.Reviews())
	}
	if len(f.fake.IssueComments()) != 1 {
		t.Errorf("rejected inline comment has no anchored fallback: %+v", f.fake.IssueComments())
	}
	if got := f.comments(f.rev)[c.ID]; got.Body != "Please rename this" || got.GitHubID == 0 {
		t.Errorf("original local discussion is not mapped: %+v", got)
	}
	noBotWrites(t, f.fake)
}

func TestPeriodicReconciliationDiscoversMissedPRWebhook(t *testing.T) {
	f := newSyncFixture(t)
	head := run(t, f.src, "git", "rev-parse", "feat2")
	remoteNumber := f.fake.AddPR("feat2", "main", head, "author")
	run(t, f.src, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", remoteNumber), head)
	f.srv.PullInterval = time.Nanosecond
	f.srv.ReconcileOnce(context.Background())
	f.srv.ReconcileOnce(context.Background())
	var id int64
	if err := f.srv.DB.QueryRow(`SELECT id FROM prs WHERE github_number=?`, remoteNumber).Scan(&id); err != nil {
		t.Fatalf("PR created while its webhook was missed was not discovered by periodic reconciliation: %v", err)
	}
	var p PR
	if code := f.rev.do("GET", fmt.Sprintf("/api/prs/%d", id), nil, &p); code != 200 || p.GitHubNumber != remoteNumber || p.HeadSHA != head {
		t.Fatalf("discovered PR is not reviewable: HTTP %d %+v", code, p)
	}
}
