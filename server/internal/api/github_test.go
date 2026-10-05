package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/lens/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/lens/server/internal/db"
	"github.com/Pedro-Revez-Silva/lens/server/internal/diff"
	"github.com/Pedro-Revez-Silva/lens/server/internal/gh"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type client struct {
	t    *testing.T
	base string
	user string
}

func (c client) do(method, path string, in any, out any) int {
	c.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	req.Header.Set("X-Lens-User", c.user)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			c.t.Fatalf("%s %s: decode %q: %v", method, path, b, err)
		}
	}
	if resp.StatusCode >= 300 && out != nil {
		c.t.Logf("%s %s -> %d %s", method, path, resp.StatusCode, b)
	}
	return resp.StatusCode
}

func TestGitHubReviewFlow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\n\nfunc A() {}\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")
	head := run(t, src, "git", "rev-parse", "HEAD")

	fake := ghfake.New(head)
	ghs := httptest.NewServer(fake)
	defer ghs.Close()
	ghc, err := gh.New(context.Background(), "test-token", ghs.URL+"/api/v3")
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(filepath.Join(tmp, "lens.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	srv := &Server{DB: database, MirrorRoot: filepath.Join(tmp, "mirrors"), Cache: diff.NewCache(1e6), GH: ghc, PublicURL: "https://lens.test", Events: NewHub()}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()
	author := client{t, ts.URL, "author"}
	rev := client{t, ts.URL, "reviewer"}

	// Register a local repo and link it to the fake GitHub repo.
	var repo Repo
	if code := author.do("POST", "/api/repos", map[string]string{"source": src}, &repo); code != 201 {
		t.Fatalf("add repo: %d", code)
	}
	database.Exec(`UPDATE repos SET github_owner='o', github_repo='r'`)

	var pr PR
	if code := author.do("POST", "/api/prs", map[string]any{"repo": repo.Name, "title": "Feat", "baseRef": "main", "headRef": "feat", "publish": true}, &pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	if pr.GitHubNumber != 1 || !strings.Contains(fake.PR(1)["body"].(string), gh.MarkerStart) {
		t.Fatalf("PR not published with managed block: %+v", pr)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)

	// Pending comments are private to their author until the review is submitted.
	var c1, c2 Comment
	rev.do("POST", base+"/comments", map[string]any{"body": "why a global?", "filePath": "a.go", "line": 3, "side": "RIGHT", "pending": true}, &c1)
	rev.do("POST", base+"/comments", map[string]any{"body": "line outside GitHub's diff", "filePath": "a.go", "line": 5000, "side": "RIGHT", "pending": true}, &c2)
	var seen []Comment
	author.do("GET", base+"/comments", nil, &seen)
	if len(seen) != 0 {
		t.Fatalf("author can see reviewer's pending comments: %+v", seen)
	}
	if fake.Called("POST /repos/o/r/pulls/1/comments") != 0 {
		t.Fatal("pending comment was posted to GitHub early")
	}
	if code := author.do("POST", base+"/reviews", map[string]any{"event": "APPROVE"}, nil); code != 400 {
		t.Fatalf("author approving own PR should fail, got %d", code)
	}

	var rv Review
	if code := rev.do("POST", base+"/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "please justify the global"}, &rv); code != 201 {
		t.Fatalf("submit review: %d", code)
	}
	if rv.GitHubURL == "" || fake.Reviews() != 1 {
		t.Fatalf("review not on GitHub: %+v", rv)
	}
	if n := len(fake.ReviewComments()); n != 1 {
		t.Fatalf("expected 1 batched line comment on GitHub, got %d", n)
	}
	if ic := fake.IssueComments(); len(ic) != 1 || !strings.Contains(ic[0]["body"].(string), "line 5000") {
		t.Fatalf("unplaceable comment should fall back to a linked conversation comment: %+v", ic)
	}
	author.do("GET", base+"/comments", nil, &seen)
	if len(seen) != 2 || seen[0].Pending || seen[0].GitHubID == 0 {
		t.Fatalf("comments not published/mapped after review: %+v", seen)
	}

	// Reply in Lens -> threaded reply on GitHub.
	var reply Comment
	author.do("POST", base+"/comments", map[string]any{"body": "it's a constant really", "parentId": seen[0].ID}, &reply)
	if fake.Called("POST /repos/o/r/pulls/1/comments") != 1 {
		t.Fatalf("reply should use the GitHub reply endpoint")
	}
	rcs := fake.ReviewComments()
	last := rcs[len(rcs)-1]
	if fmt.Sprint(last["in_reply_to_id"]) != fmt.Sprint(seen[0].GitHubID) {
		t.Fatalf("GitHub reply not threaded: %+v", last)
	}

	// Resolving in Lens resolves the GitHub thread, looking its ID up on demand.
	if code := author.do("PATCH", fmt.Sprintf("/api/comments/%d", reply.ID), map[string]any{"resolved": true}, nil); code != 204 {
		t.Fatalf("resolve: %d", code)
	}
	if !fake.Resolved(fmt.Sprintf("T_%d", seen[0].GitHubID)) {
		t.Fatal("thread not resolved on GitHub")
	}
	author.do("GET", base+"/comments", nil, &seen)
	for _, c := range seen {
		if c.FilePath == "a.go" && c.Line == 3 && !c.Resolved {
			t.Fatalf("thread member not resolved: %+v", c)
		}
	}

	// Status: reviewer state, checks with annotations, blockers.
	var st Status
	author.do("GET", base+"/status", nil, &st)
	if st.Changes != 1 || st.Summary.Failed != 1 || st.Summary.Passed != 1 || st.Summary.Pending != 1 {
		t.Fatalf("status wrong: %+v", st)
	}
	var ann bool
	for _, c := range st.Checks {
		ann = ann || len(c.Annotations) == 1 && c.Annotations[0].Path == "a.go"
	}
	if !ann || len(st.Blockers) == 0 || !st.CanMerge {
		t.Fatalf("annotations/blockers/canMerge wrong: %+v", st)
	}

	// Approval supersedes the earlier request for changes.
	rev.do("POST", base+"/reviews", map[string]any{"event": "APPROVE"}, &rv)
	author.do("GET", base+"/status", nil, &st)
	if st.Approvals != 1 || st.Changes != 0 {
		t.Fatalf("approval not reflected: %+v", st.Reviewers)
	}

	// Merge pins the reviewed head; a mismatch is refused by GitHub.
	fake.SetHead("somethingnewer")
	if code := author.do("POST", base+"/merge", map[string]any{"method": "squash"}, nil); code != 409 {
		t.Fatalf("merge of unreviewed head should be refused, got %d", code)
	}
	fake.SetHead(head)
	var merged map[string]string
	if code := author.do("POST", base+"/merge", map[string]any{"method": "squash"}, &merged); code != 200 || merged["sha"] != "mergedsha" {
		t.Fatalf("merge failed: %d %v", code, merged)
	}
	author.do("GET", base, nil, &pr)
	if pr.State != "merged" {
		t.Fatalf("state after merge = %s", pr.State)
	}
}
