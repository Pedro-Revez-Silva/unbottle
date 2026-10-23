package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
)

type bearer struct {
	token string
	rt    http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.rt.RoundTrip(r)
}

func mcpSession(t *testing.T, url, token string) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	tr := &mcp.StreamableClientTransport{
		Endpoint:             url + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer{token, http.DefaultTransport}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}
	cs, err := c.Connect(context.Background(), tr, nil)
	if err == nil {
		t.Cleanup(func() { cs.Close() })
	}
	return cs, err
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func resultText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestMCPAgentFlow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	os.WriteFile(filepath.Join(src, "a_test.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\n\nfunc A() {}\n"), 0o644)
	os.WriteFile(filepath.Join(src, "a_test.go"), []byte("package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { A() }\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")

	fake := ghfake.New(run(t, src, "git", "rev-parse", "HEAD"))
	fake.SetPermission("o/r", "outsider", "")
	fake.SetPermission("o/r", "bot", "pull")
	ts, srv := newAuthServer(t, tmp, fake)
	author := client{t, ts.URL, signIn(t, ts, "author")}
	botTok := signIn(t, ts, "bot")
	bot := client{t, ts.URL, botTok}
	outsiderTok := signIn(t, ts, "outsider")
	if _, err := srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r")); err != nil {
		t.Fatal(err)
	}
	var pr PR
	if code := author.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat"}, &pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	var before walkthroughResp
	author.do("GET", base+"/walkthrough", nil, &before)

	// Unauthenticated MCP is refused like the REST API.
	resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated /mcp = %d", resp.StatusCode)
	}

	// The agent (a read-only collaborator) connects with its Unbottle API token.
	cs, err := mcpSession(t, ts.URL, botTok)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	for _, want := range []string{"list_prs", "get_pr_context", "get_diff_hunks", "list_comments", "add_comment", "submit_review", "get_status", "propose_walkthrough", "add_diagram", "set_chapters", "create_pr", "update_pr_meta", "apply_suggestions"} {
		if !contains(names, want) {
			t.Fatalf("tool %s missing from %v", want, names)
		}
	}

	res := callTool(t, cs, "list_prs", map[string]any{})
	if res.IsError || !strings.Contains(resultText(res), `"title":"Feat"`) {
		t.Fatalf("list_prs: %s", resultText(res))
	}

	res = callTool(t, cs, "get_pr_context", map[string]any{"pr": pr.ID})
	md := resultText(res)
	if res.IsError || !strings.Contains(md, "# Feat") {
		t.Fatalf("get_pr_context: %s", md)
	}
	ids := regexp.MustCompile("(?m)^```diff id=([0-9a-f-]+)$").FindAllStringSubmatch(md, -1)
	if len(ids) != 2 {
		t.Fatalf("expected 2 hunk IDs in context, got %d:\n%s", len(ids), md)
	}
	codeHunk, testHunk := ids[0][1], ids[1][1]

	res = callTool(t, cs, "get_diff_hunks", map[string]any{"pr": pr.ID, "ids": []string{codeHunk}})
	if !strings.Contains(resultText(res), "    .     3 + var x = 1") {
		t.Fatalf("get_diff_hunks lacks line numbers:\n%s", resultText(res))
	}

	res = callTool(t, cs, "add_comment", map[string]any{"pr": pr.ID, "body": "why a global?", "file": "a.go", "line": 3})
	if res.IsError {
		t.Fatalf("add_comment: %s", resultText(res))
	}
	var cm Comment
	json.Unmarshal([]byte(resultText(res)), &cm)
	if cm.Author != "bot" || cm.HunkID != codeHunk {
		t.Fatalf("comment not attributed/anchored: %+v", cm)
	}

	// A read-only agent can't change media or the walkthrough directly.
	res = callTool(t, cs, "add_diagram", map[string]any{"pr": pr.ID, "steps": []map[string]any{{"title": "x", "source": "graph TD; A-->B"}}})
	if !res.IsError {
		t.Fatal("reader added a diagram")
	}

	res = callTool(t, cs, "propose_walkthrough", map[string]any{
		"pr":        pr.ID,
		"rationale": "tests explain intent",
		"sections": []map[string]any{
			{"title": "Tests first", "body": "What should hold.", "hunks": []string{testHunk, "deadbeefdeadbeef"}},
			{"title": "Implementation", "hunks": []string{codeHunk, testHunk}},
		},
	})
	if res.IsError {
		t.Fatalf("propose_walkthrough: %s", resultText(res))
	}
	var pres proposalResult
	json.Unmarshal([]byte(resultText(res)), &pres)
	if len(pres.Dropped) != 2 || pres.Dropped[0] != "deadbeefdeadbeef" || pres.Unassigned != 0 || pres.Proposal.Author != "bot" {
		t.Fatalf("proposal result wrong: %+v", pres)
	}

	// The proposal doesn't touch the walkthrough until the author accepts it.
	var after walkthroughResp
	author.do("GET", base+"/walkthrough", nil, &after)
	if after.Mode != "auto" || fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("proposal changed the walkthrough: %+v", after)
	}
	var props []Proposal
	author.do("GET", base+"/walkthrough/proposals", nil, &props)
	if len(props) != 1 || props[0].Rationale != "tests explain intent" || len(props[0].Sections) != 2 {
		t.Fatalf("proposals = %+v", props)
	}
	pbase := fmt.Sprintf("%s/walkthrough/proposals/%d", base, props[0].ID)

	// Only someone with write access can accept.
	if code := bot.do("POST", pbase+"/accept", nil, nil); code != 403 {
		t.Fatalf("reader accept = %d, want 403", code)
	}
	if code := author.do("POST", pbase+"/accept", nil, &after); code != 200 {
		t.Fatalf("accept = %d", code)
	}
	if after.Mode != "authored" || len(after.Sections) != 2 || after.Sections[0].Title != "Tests first" ||
		after.Sections[0].Hunks[0].HunkID != testHunk || after.Sections[1].Hunks[0].HunkID != codeHunk {
		t.Fatalf("accepted walkthrough wrong: %+v", after)
	}
	author.do("GET", base+"/walkthrough/proposals", nil, &props)
	if len(props) != 0 {
		t.Fatalf("accepted proposal not removed: %+v", props)
	}

	// REST proposals have the same shape; the author can dismiss them.
	var rp proposalResult
	if code := bot.do("POST", base+"/walkthrough/proposals", map[string]any{"sections": []map[string]any{{"title": "All", "hunks": []string{codeHunk}}}}, &rp); code != 201 {
		t.Fatalf("REST propose = %d", code)
	}
	if rp.Unassigned != 1 {
		t.Fatalf("unassigned = %d", rp.Unassigned)
	}
	if code := author.do("DELETE", fmt.Sprintf("%s/walkthrough/proposals/%d", base, rp.Proposal.ID), nil, nil); code != 204 {
		t.Fatalf("dismiss = %d", code)
	}

	// Outsiders get nothing: no PRs listed, and every PR tool reports not found.
	ocs, err := mcpSession(t, ts.URL, outsiderTok)
	if err != nil {
		t.Fatal(err)
	}
	res = callTool(t, ocs, "list_prs", map[string]any{"state": "all"})
	if strings.Contains(resultText(res), "Feat") {
		t.Fatalf("outsider sees PRs: %s", resultText(res))
	}
	for name, args := range map[string]any{
		"get_pr_context":      map[string]any{"pr": pr.ID},
		"list_comments":       map[string]any{"pr": pr.ID},
		"get_diff_hunks":      map[string]any{"pr": pr.ID, "ids": []string{codeHunk}},
		"propose_walkthrough": map[string]any{"pr": pr.ID, "sections": []map[string]any{{"title": "x", "hunks": []string{codeHunk}}}},
		"add_comment":         map[string]any{"pr": pr.ID, "body": "hi"},
	} {
		res := callTool(t, ocs, name, args)
		if !res.IsError || !strings.Contains(resultText(res), "not found") || strings.Contains(resultText(res), "var x") {
			t.Fatalf("outsider %s: %s", name, resultText(res))
		}
	}

	// A bad token can't even connect.
	if _, err := mcpSession(t, ts.URL, "unbottle_bogus"); err == nil {
		t.Fatal("bogus token connected")
	}
}

// Metadata and suggestions through MCP use the same helpers and write-access rules as REST.
func TestMCPMetaAndSuggestions(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "feat")
	run(t, src, "git", "checkout", "-q", "main")

	fake := ghfake.New(run(t, src, "git", "rev-parse", "feat"))
	fake.GitDir = src
	fake.SetPermission("o/r", "bot", "pull")
	ts, srv := newAuthServer(t, tmp, fake)
	srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r"))
	authorTok := signIn(t, ts, "author")
	botTok := signIn(t, ts, "bot")

	acs, err := mcpSession(t, ts.URL, authorTok)
	if err != nil {
		t.Fatal(err)
	}
	res := callTool(t, acs, "create_pr", map[string]any{"repo": "r", "title": "Feat", "base": "main", "head": "feat", "publish": true, "reviewers": []string{"reviewer"}, "labels": []string{"bug"}})
	var pr PR
	json.Unmarshal([]byte(resultText(res)), &pr)
	if res.IsError || pr.GitHubNumber != 0 || len(pr.Meta.Reviewers) != 1 || len(pr.Meta.Labels) != 1 {
		t.Fatalf("create_pr should save the PR and queue publication: %s", resultText(res))
	}
	res = callTool(t, acs, "get_sync_status", map[string]any{"pr": pr.ID})
	if res.IsError || !strings.Contains(resultText(res), `"kind":"pr.publish"`) || !strings.Contains(resultText(res), `"queued":1`) {
		t.Fatalf("get_sync_status before sync: %s", resultText(res))
	}
	drainAll(t, srv)
	res = callTool(t, acs, "get_sync_status", map[string]any{"pr": pr.ID})
	if res.IsError || !strings.Contains(resultText(res), `"queued":0`) || !strings.Contains(resultText(res), `"lastPushedAt":"`) {
		t.Fatalf("get_sync_status after sync: %s", resultText(res))
	}
	if gp := fake.PR(1); gp == nil || len(gp["requested_reviewers"].([]any)) != 1 {
		t.Fatalf("PR not published with its reviewer: %+v", gp)
	}

	bcs, err := mcpSession(t, ts.URL, botTok)
	if err != nil {
		t.Fatal(err)
	}
	if res := callTool(t, bcs, "update_pr_meta", map[string]any{"pr": pr.ID, "labels": []string{"x"}}); !res.IsError || !strings.Contains(resultText(res), "write access") {
		t.Fatalf("reader changed meta: %s", resultText(res))
	}
	res = callTool(t, acs, "update_pr_meta", map[string]any{"pr": pr.ID, "add_reviewers": []string{"carol"}, "remove_reviewers": []string{"reviewer"}, "labels": []string{"needs-video"}, "draft": true})
	if res.IsError || !strings.Contains(resultText(res), `"carol"`) || !strings.Contains(resultText(res), "needs-video") || !strings.Contains(resultText(res), `"draft":true`) {
		t.Fatalf("update_pr_meta: %s", resultText(res))
	}

	drainAll(t, srv)

	// The read-only agent suggests a change; the author applies it through MCP.
	res = callTool(t, bcs, "add_comment", map[string]any{"pr": pr.ID, "body": "```suggestion\nvar answer = 42\n```", "file": "a.go", "line": 3})
	var c Comment
	json.Unmarshal([]byte(resultText(res)), &c)
	if res.IsError || len(c.Suggestions) != 1 {
		t.Fatalf("suggestion comment: %s", resultText(res))
	}
	items := []map[string]any{{"commentId": c.ID, "index": 0}}
	if res := callTool(t, bcs, "apply_suggestions", map[string]any{"pr": pr.ID, "items": items}); !res.IsError {
		t.Fatal("reader applied a suggestion")
	}
	res = callTool(t, acs, "apply_suggestions", map[string]any{"pr": pr.ID, "items": items})
	if res.IsError || !strings.Contains(resultText(res), `"sha"`) {
		t.Fatalf("apply_suggestions: %s", resultText(res))
	}
	if got := run(t, src, "git", "show", "feat:a.go"); got != "package a\n\nvar answer = 42" {
		t.Fatalf("file after apply:\n%s", got)
	}
}
