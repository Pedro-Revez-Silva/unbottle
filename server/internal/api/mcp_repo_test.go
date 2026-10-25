package api

import (
	"strings"
	"testing"
)

// Agents read hosted repositories through MCP with the same access rules as REST.
func TestMCPRepoReadTools(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	_, out := e.person("user_out", orgBeta, "")
	h := newHosted(t, e, carol, "notes")
	head := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	cs, err := mcpSession(t, e.ts.URL, carol.token)
	if err != nil {
		t.Fatal(err)
	}
	res := callTool(t, cs, "get_repo", map[string]any{"repo": "notes"})
	if res.IsError || !strings.Contains(resultText(res), head) {
		t.Fatalf("get_repo: %s", resultText(res))
	}
	res = callTool(t, cs, "list_repo_tree", map[string]any{"repo": "notes", "path": "src", "revision": head})
	if res.IsError || !strings.Contains(resultText(res), "app.go") {
		t.Fatalf("list_repo_tree: %s", resultText(res))
	}
	res = callTool(t, cs, "read_repo_file", map[string]any{"repo": "notes", "path": "src/app.go"})
	if res.IsError || !strings.Contains(resultText(res), "func App") {
		t.Fatalf("read_repo_file: %s", resultText(res))
	}
	res = callTool(t, cs, "read_repo_file", map[string]any{"repo": "notes", "path": "../x"})
	if !res.IsError {
		t.Fatalf("hostile path: %s", resultText(res))
	}
	res = callTool(t, cs, "repo_history", map[string]any{"repo": "notes", "limit": 1})
	if res.IsError || !strings.Contains(resultText(res), "initial") {
		t.Fatalf("repo_history: %s", resultText(res))
	}
	for _, c := range []client{dan, out} {
		cs, err := mcpSession(t, e.ts.URL, c.token)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"get_repo", "list_repo_refs", "list_repo_tree", "read_repo_file", "repo_history"} {
			res := callTool(t, cs, tool, map[string]any{"repo": "notes", "path": "README.md"})
			if !res.IsError || strings.Contains(resultText(res), head) {
				t.Fatalf("%s for a non-reader: %s", tool, resultText(res))
			}
		}
	}
}
