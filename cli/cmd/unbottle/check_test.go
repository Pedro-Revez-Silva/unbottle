package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckCLIReportsFromAChangeDirectoryAndLists(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Checked")
	dir := filepath.Join(e.scratch, "checked")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 2 }\n")
	e.must("save", dir)
	head := e.change(id).Head

	c := e.cmd(e.server)
	c.Args = []string{e.cli, "check", "report", "-name", "tests", "-status", "running", "-agent", "Opus 5.5", "-json"}
	c.Dir = dir
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	if err := c.Run(); err != nil {
		t.Fatalf("report from inside the directory: %v\n%s", err, out.String())
	}
	var running map[string]any
	json.Unmarshal(out.Bytes(), &running)
	if running["commit"] != head || running["status"] != "running" || running["agent"] != "Opus 5.5" {
		t.Fatalf("the commit defaults to the directory's head: %v", running)
	}

	anns := filepath.Join(e.scratch, "anns.json")
	os.WriteFile(anns, []byte(`[{"path":"src/app.go","startLine":3,"level":"failure","title":"TestApp","message":"want 1"}]`), 0o644)
	e.runCheck("report", "-dir", dir, "-name", "tests", "-status", "failed", "-summary", "1 failing", "-annotations", anns)
	raw := e.runCheck("list", "-dir", dir, "-json")
	var perHead struct {
		Head  string `json:"head"`
		Heads []struct {
			Commit  string `json:"commit"`
			Current bool   `json:"current"`
			Checks  []struct {
				Name, Status string
				Annotations  []map[string]any
			} `json:"checks"`
		} `json:"heads"`
	}
	json.Unmarshal([]byte(raw), &perHead)
	if perHead.Head != head || len(perHead.Heads) != 1 || len(perHead.Heads[0].Checks) != 1 || perHead.Heads[0].Checks[0].Status != "failed" ||
		len(perHead.Heads[0].Checks[0].Annotations) != 1 {
		t.Fatalf("check list in a change directory: %s", raw)
	}
	sub := e.cmd(e.server)
	sub.Args = []string{e.cli, "check", "report", "-repo", e.repo, "-name", "lint", "-status", "failed", "-annotations", anns, "-json"}
	sub.Dir = filepath.Join(dir, "src")
	out.Reset()
	sub.Stdout, sub.Stderr = &out, &out
	if err := sub.Run(); err != nil {
		t.Fatalf("report from a subdirectory with the matching -repo: %v\n%s", err, out.String())
	}
	var lint map[string]any
	json.Unmarshal(out.Bytes(), &lint)
	first, _ := lint["annotations"].([]any)
	if lint["commit"] != head || len(first) != 1 || first[0].(map[string]any)["side"] != "right" || lint["finishedAt"] == "" || lint["annotationCount"] == nil {
		t.Fatalf("a subdirectory finds its change directory, and -json keeps every field the server answers: %s", out.String())
	}

	other := filepath.Join(e.scratch, "other")
	e.must("checkout", e.repo, id, other)
	writeTestFile(t, filepath.Join(other, "src/more.go"), "package app\n")
	e.must("save", other)
	moved := e.change(id).Head
	behind := e.cmd(e.server)
	behind.Args = []string{e.cli, "check", "list"}
	behind.Dir = dir
	out.Reset()
	behind.Stdout, behind.Stderr = &out, &out
	if err := behind.Run(); err != nil || !strings.Contains(out.String(), "this directory reflects "+short(head)+"; the change is now at "+short(moved)+"\n") {
		t.Fatalf("check list in a directory behind its change says which head it reflects: %v\n%s", err, out.String())
	}

	human := e.runCheck("list", "-repo", e.repo, "-commit", head)
	if !strings.Contains(human, "failed") || !strings.Contains(human, "tests") || !strings.Contains(human, "1 failing") {
		t.Fatalf("check list by commit:\n%s", human)
	}
	bad := e.cmd(e.server)
	bad.Args = []string{e.cli, "check", "report", "-repo", e.repo, "-commit", head, "-name", "bad name", "-status", "passed", "-json"}
	out.Reset()
	bad.Stdout, bad.Stderr = &out, &out
	if err := bad.Run(); err == nil || !strings.Contains(out.String(), `"reason":"invalid_input"`) {
		t.Fatalf("an invalid report: %v\n%s", err, out.String())
	}
	mismatch := e.cmd(e.server)
	mismatch.Args = []string{e.cli, "check", "report", "-dir", dir, "-repo", "beacon", "-name", "tests", "-status", "passed", "-json"}
	out.Reset()
	mismatch.Stdout, mismatch.Stderr = &out, &out
	if err := mismatch.Run(); err == nil || !strings.Contains(out.String(), `"reason":"usage"`) || !strings.Contains(out.String(), "beacon") {
		t.Fatalf("-repo naming another repository than -dir's must be refused, not reported to the directory's: %v\n%s", err, out.String())
	}
}

func (e *ctEnv) runCheck(args ...string) string {
	e.t.Helper()
	c := e.cmd(e.server)
	c.Args = append([]string{e.cli, "check"}, args...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		e.t.Fatalf("unbottle check %s: %v\n%s%s", strings.Join(args, " "), err, out.String(), errb.String())
	}
	return out.String()
}
