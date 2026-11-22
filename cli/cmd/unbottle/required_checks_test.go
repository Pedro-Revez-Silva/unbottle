package main

import (
	"bytes"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func (e *ctEnv) top(args ...string) string {
	e.t.Helper()
	c := e.cmd(e.server, args...)
	c.Args = append([]string{e.cli}, args...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		e.t.Fatalf("unbottle %s: %v\n%s%s", strings.Join(args, " "), err, out.String(), errb.String())
	}
	return out.String()
}

func TestPRStatusShowsRequiredChecks(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	e.api("POST", "/api/repos/"+e.repo+"/protections", map[string]any{"pattern": "main", "requiredApprovals": 0, "requiredChecks": []string{"tests", "lint"}}, 201, nil)
	e.git(e.clone, "checkout", "-q", "-b", "feat")
	writeTestFile(t, filepath.Join(e.clone, "feat.txt"), "feat\n")
	e.git(e.clone, "add", "-A")
	e.git(e.clone, "commit", "-qm", "feat")
	e.git(e.clone, "push", "-q", "origin", "feat")
	head := e.git(e.clone, "rev-parse", "HEAD")
	var pr struct {
		ID int64 `json:"id"`
	}
	e.api("POST", "/api/prs", map[string]any{"repo": e.repo, "title": "Feat", "headRef": "feat", "baseRef": "main"}, 201, &pr)
	e.api("POST", "/api/repos/"+e.repo+"/checks", map[string]any{"commit": head, "name": "lint", "status": "running"}, 201, nil)
	out := e.top("pr", "status", strconv.FormatInt(pr.ID, 10))
	if !strings.Contains(out, "Required checks:\n  tests: no passing result on this commit\n  lint: running\n") || strings.Contains(out, "Ready to merge.") {
		t.Fatalf("pr status before the checks passed:\n%s", out)
	}
	for _, name := range []string{"tests", "lint"} {
		e.api("POST", "/api/repos/"+e.repo+"/checks", map[string]any{"commit": head, "name": name, "status": "passed"}, 201, nil)
	}
	if out := e.top("pr", "status", strconv.FormatInt(pr.ID, 10)); !strings.Contains(out, "  tests: passed\n  lint: passed\n") || !strings.Contains(out, "Ready to merge.") {
		t.Fatalf("pr status after the checks passed:\n%s", out)
	}
}

func TestChangeCLIShowsRequiredChecksAndLandsOnceTheyPass(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	e.api("POST", "/api/repos/"+e.repo+"/protections", map[string]any{"pattern": "main", "requirePullRequest": false, "requiredChecks": []string{"tests", "lint"}}, 201, nil)
	id := e.create("Checked")
	dir := filepath.Join(e.scratch, "checked")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 3 }\n")
	e.must("save", dir)
	head := e.change(id).Head
	e.api("POST", "/api/repos/"+e.repo+"/checks", map[string]any{"commit": head, "name": "lint", "status": "failed"}, 201, nil)
	out := e.must("status", dir)
	for _, want := range []string{"not landable (checks_required)", "required check tests: no passing result on this commit", "required check lint: failed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status before the checks passed lacks %q:\n%s", want, out)
		}
	}
	refused := e.fails("checks_required", "land", dir)
	if !strings.Contains(refused["error"].(string), "tests has no passing result on this commit; lint failed") {
		t.Fatalf("land before the checks passed: %v", refused)
	}
	for _, name := range []string{"tests", "lint"} {
		e.api("POST", "/api/repos/"+e.repo+"/checks", map[string]any{"commit": head, "name": name, "status": "passed"}, 201, nil)
	}
	out = e.must("status", dir)
	if !strings.Contains(out, "; landable") || !strings.Contains(out, "required check tests: passed") || !strings.Contains(out, "required check lint: passed") {
		t.Fatalf("status after the checks passed:\n%s", out)
	}
	e.must("land", dir)
	if e.change(id).State != "landed" {
		t.Fatal("the change did not land")
	}
}

func TestChangeCLILandNamesEachRequiredCheckWhenTheReviewIsNotReady(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	e.api("POST", "/api/repos/"+e.repo+"/protections", map[string]any{"pattern": "main", "requiredApprovals": 1, "requiredChecks": []string{"tests", "lint"}}, 201, nil)
	id := e.create("Reviewed")
	dir := filepath.Join(e.scratch, "reviewed")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 4 }\n")
	e.must("save", dir)
	head := e.change(id).Head
	e.api("POST", "/api/repos/"+e.repo+"/changes/"+id+"/review", map[string]any{"expectedHead": head}, 201, nil)
	e.api("POST", "/api/repos/"+e.repo+"/checks", map[string]any{"commit": head, "name": "lint", "status": "running"}, 201, nil)
	out, err := e.run("land", dir)
	if err == nil {
		t.Fatalf("a land without approval or checks succeeded:\n%s", out)
	}
	for _, want := range []string{"approval", "unbottle: required check tests: no passing result on this commit\n", "unbottle: required check lint: running\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plain land output lacks %q:\n%s", want, out)
		}
	}
}
