package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

func TestMovedCode(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	fn := "func Sum(xs []int) int {\n\ttotal := 0\n\tfor _, x := range xs {\n\t\ttotal += x\n\t}\n\treturn total\n}\n"
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nfunc A() {}\n\n"+fn), 0o644)
	os.WriteFile(filepath.Join(src, "b.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	os.WriteFile(filepath.Join(src, "b.go"), []byte("package a\n\n"+fn), 0o644)
	run(t, src, "git", "commit", "-qam", "move Sum")

	fake := ghfake.New(run(t, src, "git", "rev-parse", "HEAD"))
	ts, srv := newAuthServer(t, tmp, fake)
	c := client{t, ts.URL, signIn(t, ts, "owner")}
	if _, err := srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r")); err != nil {
		t.Fatal(err)
	}
	var pr PR
	if code := c.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Move", "baseRef": "main", "headRef": "feat"}, &pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	base := fmt.Sprintf("/api/prs/%d", pr.ID)

	var man struct {
		Files []fileMeta `json:"files"`
	}
	c.do("GET", base+"/diff", nil, &man)
	refs := map[string]diff.MoveRef{}
	var bHunk string
	for _, f := range man.Files {
		for _, h := range f.Hunks {
			for _, m := range h.Moves {
				refs[f.Path] = m
			}
			if f.Path == "b.go" {
				bHunk = h.ID
			}
		}
	}
	from, to := refs["b.go"], refs["a.go"]
	if to.Dir != "to" || to.Path != "b.go" || to.Line != 3 || !to.Exact || to.Hunk != bHunk {
		t.Fatalf("a.go move ref = %+v", to)
	}
	if from.Dir != "from" || from.Path != "a.go" || from.Line != 5 || from.Start != 3 || from.End != 9 || from.ID != to.ID {
		t.Fatalf("b.go move ref = %+v", from)
	}

	var bodies map[string][]diff.Line
	c.do("GET", base+"/hunks?ids="+bHunk, nil, &bodies)
	moved := 0
	for _, l := range bodies[bHunk] {
		if l.Move == int32(from.ID) {
			moved++
		}
	}
	if moved != 7 {
		t.Fatalf("moved lines in /hunks = %d, want 7", moved)
	}

	req, _ := http.NewRequest("GET", ts.URL+base+"/agent-context?format=markdown", nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	md, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	s := string(md)
	if !strings.Contains(s, "- a.go:5-11 → b.go:3-9 (unchanged)") || !strings.Contains(s, "… 7 lines moved to b.go:3") {
		t.Fatalf("agent context lacks move summary:\n%s", s)
	}
	if strings.Count(s, "total += x") != 1 {
		t.Fatalf("exact move printed twice in agent context:\n%s", s)
	}
}
