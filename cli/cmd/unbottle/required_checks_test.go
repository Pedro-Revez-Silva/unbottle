package main

import (
	"path/filepath"
	"strings"
	"testing"
)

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
	for _, want := range []string{"not landable (checks_required)", "required check tests: not reported on this commit", "required check lint: failed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status before the checks passed lacks %q:\n%s", want, out)
		}
	}
	refused := e.fails("checks_required", "land", dir)
	if !strings.Contains(refused["error"].(string), "tests has not been reported; lint failed") {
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
