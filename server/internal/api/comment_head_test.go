package api

import (
	"context"
	"fmt"
	"testing"
)

func TestLineCommentStaysOnTheHeadItWasWrittenOn(t *testing.T) {
	f := newChangeFixture(t)
	id := f.openPR("feat")
	first := prStatus(t, f.erin, id).HeadSHA
	snapshot, repo, err := f.e.srv.loadPR(context.Background(), id)
	if err != nil || snapshot.HeadSHA != first {
		t.Fatalf("load PR: %v %s", err, snapshot.HeadSHA)
	}
	mustGit(t, f.h.clone, "", "checkout", "-q", "feat")
	second := f.h.commit(t, "feat.txt", "f\nmore\n", "second revision")
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", "feat")
	mustGit(t, f.h.clone, "", "checkout", "-q", "main")
	if head := prStatus(t, f.erin, id).HeadSHA; head != second {
		t.Fatalf("the PR didn't move to the pushed head: %s", head)
	}
	path := fmt.Sprintf("/api/prs/%d/comments", id)
	late := commentIn{Body: "Read before the push, written after", FilePath: "feat.txt", Line: 1, Side: "RIGHT", ExpectedHeadSHA: first}
	if _, err := f.e.srv.addComment(context.Background(), snapshot, repo, late); !hasReason(err, "head_changed") {
		t.Fatalf("a comment whose request read the PR before it moved must be refused when it is stored: %v", err)
	}
	stale := map[string]any{"body": "On the old line", "filePath": "feat.txt", "line": 1, "side": "RIGHT", "expectedHeadSha": first}
	if code, body := f.carol.raw("POST", path, stale); code != 409 || body["reason"] != "head_changed" || body["actual"] != second {
		t.Fatalf("a line comment written on an earlier head: %d %v", code, body)
	}
	var comments []Comment
	f.carol.do("GET", path, nil, &comments)
	for _, c := range comments {
		if c.Body == "On the old line" {
			t.Fatalf("a refused comment was saved: %+v", c)
		}
	}
	var saved Comment
	current := map[string]any{"body": "On the current line", "filePath": "feat.txt", "line": 2, "side": "RIGHT", "expectedHeadSha": second}
	if code := f.carol.do("POST", path, current, &saved); code != 201 || saved.CommitSHA != second || saved.Line != 2 {
		t.Fatalf("a line comment on the current head: %d %+v", code, saved)
	}
	var unbound Comment
	if code := f.carol.do("POST", path, map[string]any{"body": "No head named", "filePath": "feat.txt", "line": 1, "side": "RIGHT"}, &unbound); code != 201 || unbound.CommitSHA != second {
		t.Fatalf("a line comment that names no head keeps working: %d %+v", code, unbound)
	}
	var reply Comment
	if code := f.carol.do("POST", path, map[string]any{"body": "A reply", "parentId": saved.ID, "expectedHeadSha": first}, &reply); code != 201 {
		t.Fatalf("a reply joins its thread whatever head the page shows: %d", code)
	}
}
