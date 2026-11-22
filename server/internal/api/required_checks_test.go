package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func (f *changeFixture) protect(pattern string, rule map[string]any) protection {
	f.e.t.Helper()
	rule["pattern"] = pattern
	var p protection
	if code := f.carol.do("POST", "/api/repos/notes/protections", rule, &p); code != 201 {
		_, body := f.carol.raw("POST", "/api/repos/notes/protections", rule)
		f.e.t.Fatalf("protect %s: %d %v", pattern, code, body)
	}
	return p
}

func checksOf(t *testing.T, v any) []requiredCheck {
	t.Helper()
	b, _ := json.Marshal(v)
	out := []requiredCheck{}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("required checks %s: %v", b, err)
	}
	return out
}

func sameChecks(t *testing.T, what string, got, want []requiredCheck) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: required checks %+v, want %+v", what, got, want)
	}
}

type checkStep struct {
	status string
	want   string
}

var refusedSteps = []checkStep{
	{"", "missing"},
	{"running", "running"},
	{"failed", "failed"},
	{"neutral", "neutral"},
	{"skipped", "skipped"},
	{"passed", "passed"},
	{"failed", "failed"},
}

func expectedChecks(commit string, step checkStep) []requiredCheck {
	tests := requiredCheck{Name: "tests", State: step.want}
	if step.status != "" {
		tests.Commit = commit
	}
	return []requiredCheck{tests, {Name: "lint", State: "missing"}}
}

func TestRequiredChecksRuleIsSetReadBoundedAndAuditedByAdministratorsOnly(t *testing.T) {
	f := newChangeFixture(t)
	rule := f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests", "review/gpt"}})
	if !reflect.DeepEqual(rule.RequiredChecks, []string{"tests", "review/gpt"}) {
		t.Fatalf("created rule: %+v", rule)
	}
	plain := f.protect("release/*", map[string]any{})
	if _, raw := f.carol.send("GET", "/api/repos/notes/protections", nil); len(plain.RequiredChecks) != 0 || strings.Count(raw, "requiredChecks") != 1 {
		t.Fatalf("a rule created without required checks is read as before required checks existed: %+v %s", plain, raw)
	}
	var listed []protection
	if code := f.erin.do("GET", "/api/repos/notes/protections", nil, &listed); code != 200 || len(listed) != 2 || !reflect.DeepEqual(listed[0].RequiredChecks, []string{"tests", "review/gpt"}) {
		t.Fatalf("rules read by a reader: %d %+v", code, listed)
	}
	var detail repoDetail
	if code := f.erin.do("GET", "/api/repos/notes", nil, &detail); code != 200 || !reflect.DeepEqual(detail.Protections[0].RequiredChecks, []string{"tests", "review/gpt"}) {
		t.Fatalf("repository detail: %d %+v", code, detail.Protections)
	}
	path := fmt.Sprintf("/api/repos/notes/protections/%d", rule.ID)
	var kept protection
	if code := f.carol.do("PUT", path, map[string]any{"pattern": "main", "requirePullRequest": false, "requiredApprovals": 1}, &kept); code != 200 ||
		!reflect.DeepEqual(kept.RequiredChecks, []string{"tests", "review/gpt"}) || kept.RequiredApprovals != 1 {
		t.Fatalf("an update that does not name requiredChecks keeps them: %d %+v", code, kept)
	}
	var cleared protection
	if code := f.carol.do("PUT", path, map[string]any{"pattern": "main", "requirePullRequest": false, "requiredChecks": []string{}}, &cleared); code != 200 || len(cleared.RequiredChecks) != 0 {
		t.Fatalf("an empty list clears them: %d %+v", code, cleared)
	}
	var set protection
	if code := f.carol.do("PUT", path, map[string]any{"pattern": "main", "requirePullRequest": false, "requiredChecks": []string{"tests"}}, &set); code != 200 || !reflect.DeepEqual(set.RequiredChecks, []string{"tests"}) {
		t.Fatalf("set again: %d %+v", code, set)
	}
	var detailJSON string
	f.e.srv.DB.QueryRow(`SELECT detail FROM audit_log WHERE action='repo.protection_updated' ORDER BY id DESC LIMIT 1`).Scan(&detailJSON)
	var audited struct {
		From protection `json:"from"`
		To   protection `json:"to"`
	}
	json.Unmarshal([]byte(detailJSON), &audited)
	if len(audited.From.RequiredChecks) != 0 || !reflect.DeepEqual(audited.To.RequiredChecks, []string{"tests"}) {
		t.Fatalf("the audit of the change: %s", detailJSON)
	}
	var created string
	f.e.srv.DB.QueryRow(`SELECT detail FROM audit_log WHERE action='repo.protection_created' ORDER BY id LIMIT 1`).Scan(&created)
	if !strings.Contains(created, `"requiredChecks":["tests","review/gpt"]`) {
		t.Fatalf("the audit of the created rule: %s", created)
	}

	tooMany := make([]string, protectionMaxRequiredChecks+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("check-%d", i)
	}
	twenty := tooMany[:protectionMaxRequiredChecks]
	for _, bad := range []struct {
		checks []string
		field  string
	}{
		{tooMany, "requiredChecks"},
		{[]string{"tests", "-lint"}, "requiredChecks[1]"},
		{[]string{""}, "requiredChecks[0]"},
		{[]string{strings.Repeat("a", checkMaxName+1)}, "requiredChecks[0]"},
		{[]string{"has space"}, "requiredChecks[0]"},
		{[]string{"tests", "tests"}, "requiredChecks[1]"},
	} {
		code, body := f.carol.raw("PUT", path, map[string]any{"pattern": "main", "requirePullRequest": false, "requiredChecks": bad.checks})
		if code != 400 || body["reason"] != "invalid_input" || body["field"] != bad.field {
			t.Errorf("requiredChecks %v: %d %v, want 400 on %s", bad.checks, code, body, bad.field)
		}
	}
	var full protection
	if code := f.carol.do("PUT", path, map[string]any{"pattern": "main", "requirePullRequest": false, "requiredChecks": twenty}, &full); code != 200 || len(full.RequiredChecks) != protectionMaxRequiredChecks {
		t.Fatalf("%d names: %d %+v", protectionMaxRequiredChecks, code, full)
	}
	if code := f.carol.do("PUT", path, map[string]any{"pattern": "main", "requirePullRequest": false, "requiredChecks": []string{strings.Repeat("a", checkMaxName)}}, nil); code != 200 {
		t.Fatalf("a name at the length limit: %d", code)
	}

	_, gina := f.e.person("user_gina", orgAcme, "")
	f.grant("user_gina", "write")
	roles := []changeRole{{"no grant", f.frank}, {"read-only", f.erin}, {"writer", gina}, {"other workspace", f.bob}}
	writes := []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/repos/notes/protections", map[string]any{"pattern": "hotfix", "requiredChecks": []string{"tests"}}},
		{"PUT", path, map[string]any{"pattern": "main", "requiredChecks": []string{"anything"}}},
		{"DELETE", path, nil},
	}
	for _, w := range writes {
		for i, role := range roles {
			want := []int{404, 403, 403, 404}[i]
			if code, body := role.c.raw(w.method, w.path, w.body); code != want {
				t.Errorf("%s %s as %s: %d %v, want %d", w.method, w.path, role.name, code, body, want)
			}
		}
	}
	var after protection
	if code := f.carol.do("GET", "/api/repos/notes/protections", nil, &listed); code != 200 {
		t.Fatalf("list: %d", code)
	}
	for _, p := range listed {
		if p.ID == rule.ID {
			after = p
		}
	}
	if !reflect.DeepEqual(after.RequiredChecks, []string{strings.Repeat("a", checkMaxName)}) || len(listed) != 2 {
		t.Fatalf("a refused write changed the rules: %+v", listed)
	}
}

func (f *changeFixture) workCommit(file string) string {
	f.e.t.Helper()
	mustGit(f.e.t, f.h.clone, f.carol.token, "fetch", "-q", "origin")
	mustGit(f.e.t, f.h.clone, "", "checkout", "-q", "-B", "work", "origin/main")
	sha := f.h.commit(f.e.t, file, file+"\n", "work on "+file)
	mustGit(f.e.t, f.h.clone, f.carol.token, "push", "-q", "-f", "origin", "work")
	return sha
}

func (f *changeFixture) pushSHA(sha, branch string) (string, error) {
	f.e.t.Helper()
	return gitAuth(f.e.t, f.h.clone, f.carol.token, "push", "origin", sha+":refs/heads/"+branch)
}

func TestRequiredChecksGateADirectPush(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests", "lint"}})
	before := f.tip()
	tip := f.workCommit("pushed.txt")
	for _, step := range refusedSteps {
		if step.status != "" {
			f.mustReport(f.dan, checkBody(tip, "tests", step.status))
		}
		out, err := f.pushSHA(tip, "main")
		want := requiredChecksSentence(expectedChecks(tip, step))
		if err == nil || !strings.Contains(out, want) {
			t.Fatalf("push with tests %s: %v\n%s\nwant the refusal to say %q", step.want, err, out, want)
		}
		if f.tip() != before {
			t.Fatalf("a push with tests %s moved main", step.want)
		}
	}
	f.mustReport(f.dan, checkBody(tip, "lint", "passed"))
	f.mustReport(f.dan, checkBody(tip, "tests", "passed"))
	if out, err := f.pushSHA(tip, "main"); err != nil || f.tip() != tip {
		t.Fatalf("push with every required check passed: %v\n%s", err, out)
	}
	next := f.workCommit("next.txt")
	mustGit(t, f.h.clone, "", "checkout", "-q", "-B", "child", next)
	child := f.h.commit(t, "child.txt", "child\n", "child")
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "-f", "origin", "child")
	f.mustReport(f.dan, checkBody(next, "lint", "passed"))
	f.mustReport(f.dan, checkBody(next, "tests", "passed"))
	want := "required checks are not met: tests (no passing result), lint (no passing result)"
	if out, err := f.pushSHA(child, "main"); err == nil || !strings.Contains(out, want) || f.tip() != tip {
		t.Fatalf("a push whose tip's parent passed: %v\n%s\nwant %q", err, out, want)
	}
	if out, err := f.pushSHA(next, "unprotected"); err != nil {
		t.Fatalf("a branch without required checks: %v %s", err, out)
	}
}

func (f *changeFixture) uploadBundle(file string) (int, map[string]any) {
	f.e.t.Helper()
	bundle, err := os.Open(file)
	if err != nil {
		f.e.t.Fatal(err)
	}
	defer bundle.Close()
	req, _ := http.NewRequest("POST", f.e.ts.URL+"/api/repos/notes/bundle", bundle)
	req.Header.Set("Authorization", "Bearer "+f.carol.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestRequiredChecksGateABundleImport(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests", "lint"}})
	before := f.tip()
	tip := f.workCommit("bundled.txt")
	mustGit(t, f.h.clone, "", "branch", "-f", "main", tip)
	file := filepath.Join(f.h.work, "main.bundle")
	mustGit(t, f.h.clone, "", "bundle", "create", "-q", file, "main")
	for _, step := range refusedSteps {
		if step.status != "" {
			f.mustReport(f.dan, checkBody(tip, "tests", step.status))
		}
		code, body := f.uploadBundle(file)
		if code != 409 || body["reason"] != "checks_required" || body["rule"] != "main" {
			t.Fatalf("bundle with tests %s: %d %v", step.want, code, body)
		}
		sameChecks(t, "bundle with tests "+step.want, checksOf(t, body["requiredChecks"]), expectedChecks(tip, step))
		if f.tip() != before {
			t.Fatalf("a refused bundle moved main")
		}
	}
	f.mustReport(f.dan, checkBody(tip, "lint", "passed"))
	f.mustReport(f.dan, checkBody(tip, "tests", "passed"))
	if code, body := f.uploadBundle(file); code != 200 || f.tip() != tip {
		t.Fatalf("bundle with every required check passed: %d %v", code, body)
	}
}

func TestRequiredChecksGateABranchCreatedThroughTheAPI(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("release/*", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests", "lint"}})
	tip := f.workCommit("release.txt")
	for _, step := range refusedSteps {
		if step.status != "" {
			f.mustReport(f.dan, checkBody(tip, "tests", step.status))
		}
		code, body := f.dan.raw("POST", "/api/repos/notes/branches", map[string]any{"name": "release/1", "revision": tip})
		if code != 409 || body["reason"] != "checks_required" || body["rule"] != "release/*" {
			t.Fatalf("branch with tests %s: %d %v", step.want, code, body)
		}
		sameChecks(t, "branch with tests "+step.want, checksOf(t, body["requiredChecks"]), expectedChecks(tip, step))
		if refOf(t, f.e, "notes", "release/1") != "0000000000000000000000000000000000000000" {
			t.Fatal("a refused branch was created")
		}
	}
	f.mustReport(f.dan, checkBody(tip, "lint", "passed"))
	f.mustReport(f.dan, checkBody(tip, "tests", "passed"))
	if code, body := f.dan.raw("POST", "/api/repos/notes/branches", map[string]any{"name": "release/1", "revision": tip}); code != 201 || refOf(t, f.e, "notes", "release/1") != tip {
		t.Fatalf("branch with every required check passed: %d %v", code, body)
	}
	if code, body := f.dan.raw("POST", "/api/repos/notes/branches", map[string]any{"name": "feature", "revision": "main"}); code != 201 {
		t.Fatalf("a branch no rule requires checks on: %d %v", code, body)
	}
}

func (f *changeFixture) pushToPR(branch, file string) string {
	f.e.t.Helper()
	mustGit(f.e.t, f.h.clone, "", "checkout", "-q", branch)
	sha := f.h.commit(f.e.t, file, file+"\n", "more on "+branch)
	mustGit(f.e.t, f.h.clone, f.carol.token, "push", "-q", "origin", branch)
	mustGit(f.e.t, f.h.clone, "", "checkout", "-q", "main")
	eventually(f.e.t, "the PR to follow its branch", func() bool { return f.pr(f.carol, f.prOf(branch)).HeadSHA == sha })
	return sha
}

func (f *changeFixture) prOf(branch string) int64 {
	var id int64
	f.e.srv.DB.QueryRow(`SELECT id FROM prs WHERE head_ref=? OR head_ref=?`, branch, "refs/heads/"+branch).Scan(&id)
	return id
}

func TestRequiredChecksGateEveryNativeMergeMethod(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests", "lint"}})
	for _, method := range []string{"merge", "squash", "fast-forward"} {
		t.Run(method, func(t *testing.T) {
			branch := "via-" + method
			id := f.openPR(branch)
			head := f.pr(f.carol, id).HeadSHA
			before := f.tip()
			attempt := func(step checkStep, commit string, want []requiredCheck) {
				t.Helper()
				var st Status
				if code := f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", id), nil, &st); code != 200 || st.Native == nil || st.Native.CanMerge {
					t.Fatalf("status with tests %s: %d %+v", step.want, code, st)
				}
				sameChecks(t, "status with tests "+step.want, st.Native.RequiredChecks, want)
				message := requiredChecksSentence(want)
				if !strings.Contains(strings.Join(st.Blockers, "\n"), message) {
					t.Fatalf("status blockers %v, want %q", st.Blockers, message)
				}
				code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", id), map[string]any{"method": method, "expectedHeadSha": commit})
				if code != 409 || body["reason"] != "merge_blocked" {
					t.Fatalf("merge with tests %s: %d %v", step.want, code, body)
				}
				sameChecks(t, "merge with tests "+step.want, checksOf(t, body["requiredChecks"]), want)
				if f.tip() != before {
					t.Fatal("a refused merge moved main")
				}
			}
			for _, step := range refusedSteps {
				if step.status != "" {
					f.mustReport(f.dan, checkBody(head, "tests", step.status))
				}
				attempt(step, head, expectedChecks(head, step))
			}
			f.mustReport(f.dan, checkBody(head, "tests", "passed"))
			f.mustReport(f.dan, checkBody(head, "lint", "passed"))
			moved := f.pushToPR(branch, branch+"-more.txt")
			attempt(checkStep{want: "missing after a push"}, moved, []requiredCheck{{Name: "tests", State: "missing"}, {Name: "lint", State: "missing"}})
			f.mustReport(f.dan, checkBody(moved, "tests", "passed"))
			f.mustReport(f.dan, checkBody(moved, "lint", "passed"))
			var st Status
			f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", id), nil, &st)
			sameChecks(t, "status with both passed", st.Native.RequiredChecks, []requiredCheck{{Name: "tests", State: "passed", Commit: moved}, {Name: "lint", State: "passed", Commit: moved}})
			if !st.Native.CanMerge {
				t.Fatalf("status with both passed: %+v", st.Native)
			}
			if code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", id), map[string]any{"method": method, "expectedHeadSha": moved}); code != 200 {
				t.Fatalf("merge with both passed: %d %v", code, body)
			}
			mustGit(t, f.h.clone, f.carol.token, "fetch", "-q", "origin")
			mustGit(t, f.h.clone, "", "checkout", "-q", "-B", "main", "origin/main")
		})
	}
}

func TestRequiredChecksGateALandWithoutAReview(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests", "lint"}})
	ch := f.create(f.dan, "Unreviewed")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	before := f.tip()
	attempt := func(what, commit string, want []requiredCheck) {
		t.Helper()
		got := f.get(f.dan, ch.ID)
		if got.Status == nil || got.Status.Landable || !reflect.DeepEqual(got.Status.Blockers, []string{"checks_required"}) {
			t.Fatalf("status with %s: %+v", what, got.Status)
		}
		sameChecks(t, "status with "+what, got.Status.RequiredChecks, want)
		var idx indexT
		if code := f.erin.do("GET", f.base+"?view=index&target=main", nil, &idx); code != 200 || len(idx.Changes) != 1 ||
			idx.Changes[0].Status.Landable || strings.Join(idx.Changes[0].Status.Blockers, ",") != "checks_required" {
			t.Fatalf("index with %s: %d %+v", what, code, idx)
		}
		sameChecks(t, "index with "+what, idx.Changes[0].Status.RequiredChecks, want)
		code, body := f.land(f.dan, ch.ID, commit)
		if code != 409 || body["reason"] != "checks_required" || body["commit"] != commit || body["rule"] != "main" {
			t.Fatalf("land with %s: %d %v", what, code, body)
		}
		sameChecks(t, "land with "+what, checksOf(t, body["requiredChecks"]), want)
		if f.tip() != before {
			t.Fatal("a refused land moved main")
		}
	}
	for _, step := range refusedSteps {
		if step.status != "" {
			f.mustReport(f.dan, checkBody(ch.Head, "tests", step.status))
		}
		attempt("tests "+step.want, ch.Head, expectedChecks(ch.Head, step))
	}
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "passed"))
	f.mustReport(f.dan, checkBody(ch.Head, "lint", "passed"))
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "b\n"))
	attempt("both passed on the previous head", ch.Head, []requiredCheck{{Name: "tests", State: "missing"}, {Name: "lint", State: "missing"}})
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "passed"))
	f.mustReport(f.dan, checkBody(ch.Head, "lint", "passed"))
	got := f.get(f.dan, ch.ID)
	if !got.Status.Landable || len(got.Status.Blockers) != 0 {
		t.Fatalf("status with both passed: %+v", got.Status)
	}
	sameChecks(t, "status with both passed", got.Status.RequiredChecks, []requiredCheck{{Name: "tests", State: "passed", Commit: ch.Head}, {Name: "lint", State: "passed", Commit: ch.Head}})
	var idx indexT
	if code := f.erin.do("GET", f.base+"?view=index&target=main", nil, &idx); code != 200 || len(idx.Changes) != 1 || !idx.Changes[0].Status.Landable {
		t.Fatalf("index with both passed: %d %+v", code, idx)
	}
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 {
		t.Fatalf("land with both passed: %d %v", code, body)
	}
}

func TestALandWithoutAReviewOnARuleThatAlsoNeedsApprovalsAsksForAReview(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredApprovals": 1, "requiredChecks": []string{"tests"}})
	ch := f.create(f.dan, "Needs a review")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "passed"))
	code, body := f.land(f.dan, ch.ID, ch.Head)
	if code != 409 || body["reason"] != "protected_branch" || !strings.Contains(fmt.Sprint(body["error"]), "request a review of "+ch.ID) {
		t.Fatalf("land without a review on a rule needing approvals: %d %v", code, body)
	}
	if got := f.get(f.dan, ch.ID); got.Status.Landable || !reflect.DeepEqual(got.Status.Blockers, []string{"protected_branch"}) {
		t.Fatalf("status: %+v", got.Status)
	}
}

func TestRequiredChecksOnAReviewedChange(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests"}})
	reviewed := func(title string) (changeT, int64, string) {
		t.Helper()
		ch := f.create(f.dan, title)
		ch = f.mustSave(f.dan, ch.ID, ch.Head, put(title+".txt", title+"\n"))
		r := f.mustReview(f.dan, ch.ID, ch.Head, 201)
		return ch, r.PR, f.pr(f.erin, r.PR).HeadSHA
	}

	onRevision, pr, revision := reviewed("revision")
	code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", pr), map[string]any{"method": "land", "expectedHeadSha": revision})
	if code != 409 || body["reason"] != "checks_required" {
		t.Fatalf("land of a reviewed change with nothing reported: %d %v", code, body)
	}
	sameChecks(t, "nothing reported", checksOf(t, body["requiredChecks"]), []requiredCheck{{Name: "tests", State: "missing"}})
	f.mustReport(f.dan, checkBody(revision, "tests", "passed"))
	var st Status
	f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", pr), nil, &st)
	sameChecks(t, "PR status after a pass on the revision", st.Native.RequiredChecks, []requiredCheck{{Name: "tests", State: "passed", Commit: revision}})
	if got := f.get(f.dan, onRevision.ID); !got.Status.Landable {
		t.Fatalf("change status after a pass on the revision: %+v", got.Status)
	}
	if code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", pr), map[string]any{"method": "land", "expectedHeadSha": revision}); code != 200 {
		t.Fatalf("land after a pass on the captured revision: %d %v", code, body)
	}

	onHead, pr, revision := reviewed("head")
	f.mustReport(f.dan, checkBody(onHead.Head, "tests", "passed"))
	f.mustReport(f.dan, checkBody(revision, "tests", "failed"))
	code, body = f.land(f.dan, onHead.ID, onHead.Head)
	if code != 409 || body["reason"] != "checks_required" {
		t.Fatalf("a failure on the revision reported after a pass on the head: %d %v", code, body)
	}
	sameChecks(t, "newest of the two", checksOf(t, body["requiredChecks"]), []requiredCheck{{Name: "tests", State: "failed", Commit: revision}})
	f.mustReport(f.dan, checkBody(onHead.Head, "tests", "passed"))
	f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", pr), nil, &st)
	sameChecks(t, "PR status after a pass on the change head", st.Native.RequiredChecks, []requiredCheck{{Name: "tests", State: "passed", Commit: onHead.Head}})
	if !st.Native.CanMerge {
		t.Fatalf("PR status after a pass on the change head: %+v", st.Native)
	}
	if code, body := f.land(f.dan, onHead.ID, onHead.Head); code != 200 {
		t.Fatalf("land after a pass on the change head: %d %v", code, body)
	}

	saved, pr, revision := reviewed("saved")
	f.mustReport(f.dan, checkBody(saved.Head, "tests", "passed"))
	f.mustReport(f.dan, checkBody(revision, "tests", "passed"))
	saved = f.mustSave(f.dan, saved.ID, saved.Head, put("more.txt", "more\n"))
	if code, body := f.land(f.dan, saved.ID, saved.Head); code != 409 || body["reason"] != "review_outdated" {
		t.Fatalf("land after a save: %d %v", code, body)
	}
	f.mustReview(f.dan, saved.ID, saved.Head, 200)
	updated := f.pr(f.erin, pr).HeadSHA
	if updated == revision {
		t.Fatal("updating the review captured no new revision")
	}
	code, body = f.land(f.dan, saved.ID, saved.Head)
	if code != 409 || body["reason"] != "checks_required" {
		t.Fatalf("land after the review was updated, before a new report: %d %v", code, body)
	}
	sameChecks(t, "after the update", checksOf(t, body["requiredChecks"]), []requiredCheck{{Name: "tests", State: "missing"}})
	if got := f.get(f.dan, saved.ID); got.Status.Landable || !reflect.DeepEqual(got.Status.Blockers, []string{"checks_required"}) {
		t.Fatalf("change status after the update: %+v", got.Status)
	}
	f.mustReport(f.dan, checkBody(updated, "tests", "passed"))
	if code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", pr), map[string]any{"method": "land", "expectedHeadSha": updated}); code != 200 {
		t.Fatalf("land after a pass on the updated revision: %d %v", code, body)
	}
}

func (f *changeFixture) failOnceAt(stage, commit string) *atomic.Bool {
	f.e.t.Helper()
	fired := &atomic.Bool{}
	f.hook(func(_ context.Context, s string) error {
		if s == stage && fired.CompareAndSwap(false, true) {
			if code, body := f.report(f.dan, checkBody(commit, "tests", "failed")); code != 201 {
				f.e.t.Errorf("the failing report sent during the move: %d %v", code, body)
			}
		}
		return nil
	})
	return fired
}

func TestAFailingReportCommittedBeforeTheBranchMovesRefusesTheMove(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests"}})
	before := f.tip()

	pushed := f.workCommit("raced.txt")
	f.mustReport(f.dan, checkBody(pushed, "tests", "passed"))
	fired := f.failOnceAt("ref-write", pushed)
	if out, err := f.pushSHA(pushed, "main"); err == nil || !fired.Load() || !strings.Contains(out, "tests (failed)") || f.tip() != before {
		t.Fatalf("a push racing a failing report: fired=%v %v\n%s", fired.Load(), err, out)
	}

	ch := f.create(f.dan, "Raced land")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("land.txt", "land\n"))
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "passed"))
	fired = f.failOnceAt("land-copied", ch.Head)
	code, body := f.land(f.dan, ch.ID, ch.Head)
	if code != 409 || body["reason"] != "checks_required" || !fired.Load() || f.tip() != before {
		t.Fatalf("a land racing a failing report: fired=%v %d %v", fired.Load(), code, body)
	}
	sameChecks(t, "the raced land", checksOf(t, body["requiredChecks"]), []requiredCheck{{Name: "tests", State: "failed", Commit: ch.Head}})

	f.e.srv.changeHook.Store(nil)
	var p protection
	for _, r := range f.rules() {
		if r.Pattern == "main" {
			p = r
		}
	}
	f.carol.do("PUT", fmt.Sprintf("/api/repos/notes/protections/%d", p.ID), map[string]any{"pattern": "main", "requiredChecks": []string{"tests"}}, nil)
	id := f.openPR("raced-merge")
	head := f.pr(f.carol, id).HeadSHA
	f.mustReport(f.dan, checkBody(head, "tests", "passed"))
	fired = f.failOnceAt("ref-write", head)
	code, body = f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", id), map[string]any{"method": "merge", "expectedHeadSha": head})
	if code != 409 || body["reason"] != "merge_blocked" || !fired.Load() || f.tip() != before {
		t.Fatalf("a merge racing a failing report: fired=%v %d %v", fired.Load(), code, body)
	}
	sameChecks(t, "the raced merge", checksOf(t, body["requiredChecks"]), []requiredCheck{{Name: "tests", State: "failed", Commit: head}})
	var pending int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM native_merges WHERE state='pending'`).Scan(&pending)
	if pending != 0 {
		t.Fatalf("%d merge intents left pending", pending)
	}
}

func (f *changeFixture) rules() []protection {
	f.e.t.Helper()
	var out []protection
	f.carol.do("GET", "/api/repos/notes/protections", nil, &out)
	return out
}

func TestRequiredChecksReadinessOverMCP(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests"}})
	ch := f.create(f.dan, "Over MCP")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("m.txt", "m\n"))
	cs := mustSession(t, f.e.ts.URL, f.dan.token)
	res := callTool(t, cs, "get_change", map[string]any{"repo": "notes", "change": ch.ID})
	var got changeT
	json.Unmarshal([]byte(resultText(res)), &got)
	if res.IsError || got.Status == nil || got.Status.Landable || !reflect.DeepEqual(got.Status.Blockers, []string{"checks_required"}) {
		t.Fatalf("get_change: %s", resultText(res))
	}
	sameChecks(t, "get_change", got.Status.RequiredChecks, []requiredCheck{{Name: "tests", State: "missing"}})
	res = callTool(t, cs, "land_change", map[string]any{"repo": "notes", "change": ch.ID, "expectedHead": ch.Head})
	var refused map[string]any
	json.Unmarshal([]byte(resultText(res)), &refused)
	if !res.IsError || refused["reason"] != "checks_required" {
		t.Fatalf("land_change: %s", resultText(res))
	}
	sameChecks(t, "land_change", checksOf(t, refused["requiredChecks"]), []requiredCheck{{Name: "tests", State: "missing"}})
	callTool(t, cs, "report_check", map[string]any{"repo": "notes", "commit": ch.Head, "name": "tests", "status": "passed"})
	if res := callTool(t, cs, "land_change", map[string]any{"repo": "notes", "change": ch.ID, "expectedHead": ch.Head}); res.IsError {
		t.Fatalf("land_change after the report: %s", resultText(res))
	}

	id := f.openPR("mcp-status")
	res = callTool(t, cs, "get_status", map[string]any{"pr": id})
	var st Status
	json.Unmarshal([]byte(resultText(res)), &st)
	if res.IsError || st.Native == nil || st.Native.CanMerge {
		t.Fatalf("get_status: %s", resultText(res))
	}
	sameChecks(t, "get_status", st.Native.RequiredChecks, []requiredCheck{{Name: "tests", State: "missing"}})
}

func TestRequiredChecksAreInvisibleToThePublishedView(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	var rules []protection
	w.carol.do("GET", "/api/repos/notes/protections", nil, &rules)
	path := fmt.Sprintf("/api/repos/%%s/protections/%d", rules[0].ID)
	if code, body := w.carol.raw("PUT", fmt.Sprintf(path, "notes"), map[string]any{"pattern": "secret", "requirePullRequest": false, "requiredChecks": []string{"tests"}}); code != 200 {
		t.Fatalf("require a check: %d %v", code, body)
	}
	for _, rt := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/repos/%s/protections", nil},
		{"POST", "/api/repos/%s/protections", map[string]any{"pattern": "main", "requiredChecks": []string{"tests"}}},
		{"PUT", path, map[string]any{"pattern": "secret", "requiredChecks": []string{}}},
	} {
		sameAsMissing(t, w.dan, rt.method, rt.path, rt.body, "notes", "no-such-repo")
	}
	if strings.Contains(fmt.Sprint(mcpTool(t, e, w.dan, "get_repo", map[string]any{"repo": "notes"})), "requiredChecks") {
		t.Fatal("describe_repository showed the rule to a published-view member")
	}
	_, detail := w.dan.send("GET", "/api/repos/notes", nil)
	if strings.Contains(detail, "requiredChecks") || strings.Contains(detail, "protections") {
		t.Fatalf("the published view of the repository shows protection: %s", detail)
	}
	anon := client{t, e.ts.URL, ""}
	if code, _ := anon.send("GET", "/api/repos/notes/protections", nil); code < 300 {
		t.Fatalf("an anonymous caller read the rules: %d", code)
	}
}

func TestRequiredChecksDoNotApplyToGitHubLinkedRepositories(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	code, body := alice.raw("POST", "/api/repos/app/protections", map[string]any{"pattern": "main", "requiredChecks": []string{"tests"}})
	if code == 201 || (code == 409 && body["reason"] != "read_only_mirror") {
		t.Fatalf("a rule on a GitHub-linked repository: %d %v", code, body)
	}
	var rules []protection
	if code := alice.do("GET", "/api/repos/app/protections", nil, &rules); code != 200 || len(rules) != 0 {
		t.Fatalf("rules of a GitHub-linked repository: %d %+v", code, rules)
	}
}

func TestAProtectionEditBySomeoneNoLongerAnAdministratorIsRefusedWhenStored(t *testing.T) {
	f := newChangeFixture(t)
	_, gina := f.e.person("user_gina", orgAcme, "")
	f.grant("user_gina", "admin")
	rule := f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests"}})
	path := fmt.Sprintf("/api/repos/notes/protections/%d", rule.ID)
	for _, w := range []struct {
		method, path string
		body         any
	}{
		{"PUT", path, map[string]any{"pattern": "main", "requirePullRequest": false, "requiredChecks": []string{}}},
		{"POST", "/api/repos/notes/protections", map[string]any{"pattern": "release/*", "requiredChecks": []string{"tests"}}},
		{"DELETE", path, nil},
	} {
		f.grant("user_gina", "admin")
		fired := &atomic.Bool{}
		f.hook(func(_ context.Context, stage string) error {
			if stage == "protection-write" && fired.CompareAndSwap(false, true) {
				f.grant("user_gina", "write")
			}
			return nil
		})
		if code, body := gina.raw(w.method, w.path, w.body); code != 403 || !fired.Load() {
			t.Fatalf("%s %s by an administrator downgraded before it was stored: fired=%v %d %v", w.method, w.path, fired.Load(), code, body)
		}
		f.e.srv.changeHook.Store(nil)
	}
	rules := f.rules()
	if len(rules) != 1 || !reflect.DeepEqual(rules[0].RequiredChecks, []string{"tests"}) {
		t.Fatalf("a refused protection edit changed the rules: %+v", rules)
	}
}

func TestAPushRefusalNamesEveryRequiredCheckInFull(t *testing.T) {
	f := newChangeFixture(t)
	names := make([]string, protectionMaxRequiredChecks)
	for i := range names {
		names[i] = fmt.Sprintf("%02d-%s", i, strings.Repeat("x", checkMaxName-3))
	}
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": names})
	tip := f.workCommit("long.txt")
	out, err := f.pushSHA(tip, "main")
	if err == nil {
		t.Fatal("a push without its required checks was accepted")
	}
	for _, n := range names {
		if !strings.Contains(out, n+" (no passing result)") {
			t.Fatalf("the push refusal lacks %s:\n%s", n[:8], out)
		}
	}
}

func TestPRStatusFollowsAHeadBranchALandMovedBeforeThePRIsRefreshed(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests"}})
	id := f.openPR("feat")
	head := f.pr(f.carol, id).HeadSHA
	f.mustReport(f.dan, checkBody(head, "tests", "passed"))
	var ch changeT
	if code := f.dan.do("POST", f.base, map[string]any{"title": "Onto feat", "target": "feat"}, &ch); code != 201 {
		t.Fatalf("create a change on feat: %d", code)
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("onto-feat.txt", "x\n"))
	release := make(chan struct{})
	held := &atomic.Bool{}
	f.hook(func(_ context.Context, stage string) error {
		if stage == "branch-refresh" && held.CompareAndSwap(false, true) {
			<-release
		}
		return nil
	})
	defer close(release)
	if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 {
		t.Fatalf("land onto feat: %d %v", code, body)
	}
	moved := refOf(t, f.e, "notes", "feat")
	eventually(t, "the refresh to be held", held.Load)
	if f.pr(f.carol, id).HeadSHA != head {
		t.Fatal("the PR was refreshed before the test could read its status")
	}
	var st Status
	if code := f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", id), nil, &st); code != 200 || st.Native == nil || st.Native.CanMerge {
		t.Fatalf("status after feat moved: %d %+v", code, st.Native)
	}
	sameChecks(t, "status after feat moved", st.Native.RequiredChecks, []requiredCheck{{Name: "tests", State: "missing"}})
	if !strings.Contains(strings.Join(st.Native.Blockers, "\n"), "feat moved to "+short7(moved)) {
		t.Fatalf("status blockers after feat moved: %v", st.Native.Blockers)
	}
}

func TestAnOutdatedReviewShowsTheChecksOfTheChangeHead(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests"}})
	ch := f.create(f.dan, "Outdated")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	r := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	revision := f.pr(f.erin, r.PR).HeadSHA
	f.mustReport(f.dan, checkBody(revision, "tests", "passed"))
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "b\n"))
	var st Status
	f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", r.PR), nil, &st)
	want := []requiredCheck{{Name: "tests", State: "missing"}}
	sameChecks(t, "PR status with nothing on the new head", st.Native.RequiredChecks, want)
	sameChecks(t, "change status with nothing on the new head", f.get(f.dan, ch.ID).Status.RequiredChecks, want)
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "failed"))
	f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", r.PR), nil, &st)
	want = []requiredCheck{{Name: "tests", State: "failed", Commit: ch.Head}}
	sameChecks(t, "PR status after a failure on the new head", st.Native.RequiredChecks, want)
	sameChecks(t, "change status after a failure on the new head", f.get(f.dan, ch.ID).Status.RequiredChecks, want)
	if st.Native.CanMerge {
		t.Fatalf("PR status of an outdated review: %+v", st.Native)
	}
}

func TestAReviewNotReadyRefusalAlsoNamesTheRequiredChecks(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredApprovals": 1, "requiredChecks": []string{"tests"}})
	ch := f.create(f.dan, "Needs both")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	f.mustReview(f.dan, ch.ID, ch.Head, 201)
	code, body := f.land(f.dan, ch.ID, ch.Head)
	if code != 409 || body["reason"] != "review_not_ready" {
		t.Fatalf("land of a review without approval or checks: %d %v", code, body)
	}
	sameChecks(t, "review_not_ready", checksOf(t, body["requiredChecks"]), []requiredCheck{{Name: "tests", State: "missing"}})
	if blockers := fmt.Sprint(body["blockers"]); !strings.Contains(blockers, "approval") || !strings.Contains(blockers, "required checks are not met: tests (no passing result)") {
		t.Fatalf("review_not_ready blockers: %s", blockers)
	}
}

func TestAPushWhoseBranchTipPassedAsASecondParentIsRefusedWithoutAPassingResultOnTheTip(t *testing.T) {
	f := newChangeFixture(t)
	fork := f.tip()
	old := f.pushMain("advance.txt", "advance\n")
	f.mustReport(f.dan, checkBody(old, "tests", "passed"))
	f.protect("main", map[string]any{"requirePullRequest": false, "requiredChecks": []string{"tests"}})
	mustGit(t, f.h.clone, "", "checkout", "-q", "-B", "side", fork)
	f.h.commit(t, "side.txt", "side\n", "side")
	mustGit(t, f.h.clone, "", "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-edit", old)
	merged := mustGit(t, f.h.clone, "", "rev-parse", "HEAD")
	if second := mustGit(t, f.h.clone, "", "rev-parse", "HEAD^2"); second != old {
		t.Fatalf("the merge's second parent is %s, want main's tip %s", second, old)
	}
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "-f", "origin", "side")
	want := "required checks are not met: tests (no passing result)"
	if out, err := f.pushSHA(merged, "main"); err == nil || !strings.Contains(out, want) || f.tip() != old {
		t.Fatalf("a push whose old tip passed as its second parent: %v\n%s\nwant %q", err, out, want)
	}
}

func TestAnOutdatedReviewWhoseRevisionPassedAfterAFailureOnTheSameContentHasNoResultOnTheNewHead(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests"}})
	ch := f.create(f.dan, "Failure then pass")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	r := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	revision := f.pr(f.erin, r.PR).HeadSHA
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "failed"))
	f.mustReport(f.dan, checkBody(revision, "tests", "passed"))
	if got := f.get(f.dan, ch.ID); !got.Status.Landable {
		t.Fatalf("the reviewed content with a pass on its revision: %+v", got.Status)
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "b\n"))
	want := []requiredCheck{{Name: "tests", State: "missing"}}
	var st Status
	f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", r.PR), nil, &st)
	sameChecks(t, "PR status after the save", st.Native.RequiredChecks, want)
	sameChecks(t, "change status after the save", f.get(f.dan, ch.ID).Status.RequiredChecks, want)
	if !strings.Contains(strings.Join(st.Native.Blockers, "\n"), "required checks are not met: tests (no passing result)") {
		t.Fatalf("PR status blockers after the save: %v", st.Native.Blockers)
	}
}

func TestWithoutRequiredChecksStatusAndMovesAreAsOnMain(t *testing.T) {
	for _, rule := range []struct {
		name string
		body map[string]any
	}{
		{"no rule", nil},
		{"a rule that requires no checks", map[string]any{"requirePullRequest": false, "requiredApprovals": 0}},
	} {
		t.Run(rule.name, func(t *testing.T) {
			f := newChangeFixture(t)
			if rule.body != nil {
				f.protect("main", rule.body)
			}
			id := f.openPR("feat")
			var ch changeT
			if code := f.dan.do("POST", f.base, map[string]any{"title": "Onto feat", "target": "feat"}, &ch); code != 201 {
				t.Fatalf("create a change on feat: %d", code)
			}
			ch = f.mustSave(f.dan, ch.ID, ch.Head, put("onto-feat.txt", "x\n"))
			release := make(chan struct{})
			held := &atomic.Bool{}
			f.hook(func(_ context.Context, stage string) error {
				if stage == "branch-refresh" && held.CompareAndSwap(false, true) {
					<-release
				}
				return nil
			})
			if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 {
				t.Fatalf("land onto feat: %d %v", code, body)
			}
			eventually(t, "the refresh to be held", held.Load)
			_, raw := f.erin.send("GET", fmt.Sprintf("/api/prs/%d/status", id), nil)
			var st Status
			json.Unmarshal([]byte(raw), &st)
			if st.Native == nil || !st.Native.CanMerge || len(st.Native.Blockers) != 0 || strings.Contains(raw, "requiredChecks") {
				t.Fatalf("PR status while its head branch moved and before its refresh: %s", raw)
			}
			close(release)
			f.e.srv.changeHook.Store(nil)

			c := f.create(f.dan, "Plain")
			c = f.mustSave(f.dan, c.ID, c.Head, put("plain.txt", "p\n"))
			_, rawChange := f.erin.send("GET", f.base+"/"+c.ID, nil)
			_, rawIndex := f.erin.send("GET", f.base+"?view=index&target=main", nil)
			if strings.Contains(rawChange, "requiredChecks") || strings.Contains(rawIndex, "requiredChecks") || !c.Status.Landable || len(c.Status.Blockers) != 0 {
				t.Fatalf("change status without required checks: %s\nindex: %s", rawChange, rawIndex)
			}
			if code, body := f.land(f.dan, c.ID, c.Head); code != 200 {
				t.Fatalf("land without required checks: %d %v", code, body)
			}
			tip := f.workCommit("pushed.txt")
			if out, err := f.pushSHA(tip, "main"); err != nil || f.tip() != tip {
				t.Fatalf("push without required checks: %v %s", err, out)
			}
			fresh := f.pr(f.carol, id).HeadSHA
			if code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", id), map[string]any{"method": "merge", "expectedHeadSha": fresh}); code != 200 || strings.Contains(fmt.Sprint(body), "requiredChecks") {
				t.Fatalf("merge without required checks: %d %v", code, body)
			}
		})
	}
}

func TestARefusalNamesNoCommit(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests"}})
	ch := f.create(f.dan, "Split")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("split.txt", "s\n"))
	r := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	revision := f.pr(f.erin, r.PR).HeadSHA
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "passed"))
	f.mustReport(f.dan, checkBody(revision, "tests", "failed"))
	want := []requiredCheck{{Name: "tests", State: "failed", Commit: revision}}

	code, body := f.land(f.dan, ch.ID, ch.Head)
	if code != 409 || body["reason"] != "checks_required" || body["error"] != "main is protected (main): required checks are not met: tests (failed)" {
		t.Fatalf("land by the change: %d %v", code, body)
	}
	sameChecks(t, "land by the change", checksOf(t, body["requiredChecks"]), want)

	code, body = f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", r.PR), map[string]any{"method": "land", "expectedHeadSha": revision})
	if code != 409 || body["reason"] != "checks_required" || body["error"] != "main is protected (main): required checks are not met: tests (failed)" {
		t.Fatalf("land by the review: %d %v", code, body)
	}
	sameChecks(t, "land by the review", checksOf(t, body["requiredChecks"]), want)

	var st Status
	f.erin.do("GET", fmt.Sprintf("/api/prs/%d/status", r.PR), nil, &st)
	sameChecks(t, "PR status", st.Native.RequiredChecks, want)
	if !reflect.DeepEqual(st.Native.Blockers, []string{"required checks are not met: tests (failed)"}) {
		t.Fatalf("PR status blockers: %v", st.Native.Blockers)
	}
	for _, text := range append([]string{fmt.Sprint(body["error"])}, st.Native.Blockers...) {
		if strings.Contains(text, short7(ch.Head)) || strings.Contains(text, short7(revision)) {
			t.Fatalf("a refusal attributes the report to a commit: %s", text)
		}
	}
}

type interleavedReads struct {
	execer
	afterFirstCheckRead func()
	fired               bool
}

func (q *interleavedReads) fire(query string) {
	if !q.fired && strings.Contains(query, "check_reports") {
		q.fired = true
		q.afterFirstCheckRead()
	}
}

func (q *interleavedReads) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := q.execer.QueryContext(ctx, query, args...)
	q.fire(query)
	return rows, err
}

func (q *interleavedReads) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := q.execer.QueryRowContext(ctx, query, args...)
	q.fire(query)
	return row
}

func TestReadinessNeverCombinesPassesThatNeverOverlapped(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests", "lint"}})
	id := f.openPR("overlap")
	p, repo, err := f.e.srv.loadPR(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	f.mustReport(f.dan, checkBody(p.HeadSHA, "tests", "passed"))
	f.mustReport(f.dan, checkBody(p.HeadSHA, "lint", "failed"))
	m, err := f.e.srv.mirror(repo)
	if err != nil {
		t.Fatal(err)
	}
	base := refOf(t, f.e, "notes", "main")
	q := &interleavedReads{execer: f.e.srv.DB, afterFirstCheckRead: func() {
		f.mustReport(f.dan, checkBody(p.HeadSHA, "tests", "failed"))
		f.mustReport(f.dan, checkBody(p.HeadSHA, "lint", "passed"))
	}}
	st, err := f.e.srv.nativeReadiness(context.Background(), q, p, repo, m, base, p.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !q.fired {
		t.Fatal("the reports were never sent between the reads")
	}
	if st.CanMerge {
		t.Fatalf("readiness combined a pass from before the reports with one from after: %+v", st.RequiredChecks)
	}
	before := []requiredCheck{{Name: "tests", State: "passed", Commit: p.HeadSHA}, {Name: "lint", State: "failed", Commit: p.HeadSHA}}
	after := []requiredCheck{{Name: "tests", State: "failed", Commit: p.HeadSHA}, {Name: "lint", State: "passed", Commit: p.HeadSHA}}
	if !reflect.DeepEqual(st.RequiredChecks, before) && !reflect.DeepEqual(st.RequiredChecks, after) {
		t.Fatalf("readiness is a state that never existed: %+v", st.RequiredChecks)
	}
}

func TestAStatusReadWhileTheReviewMovesNamesNoCommitAndListsTheReportsOwn(t *testing.T) {
	f := newChangeFixture(t)
	f.protect("main", map[string]any{"requiredChecks": []string{"tests"}})
	ch := f.create(f.dan, "In flight")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	r := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	first := f.pr(f.erin, r.PR).HeadSHA
	f.mustReport(f.dan, checkBody(first, "tests", "passed"))
	loaded, repo, err := f.e.srv.loadPR(context.Background(), r.PR)
	if err != nil {
		t.Fatal(err)
	}
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("b.txt", "b\n"))
	f.mustReview(f.dan, ch.ID, ch.Head, 200)
	second := f.pr(f.erin, r.PR).HeadSHA
	if second == first || loaded.HeadSHA != first {
		t.Fatalf("the review did not move under the loaded PR: %s %s %s", first, second, loaded.HeadSHA)
	}
	f.mustReport(f.dan, checkBody(second, "tests", "failed"))
	st, err := f.e.srv.status(context.Background(), loaded, repo)
	if err != nil {
		t.Fatal(err)
	}
	sameChecks(t, "status read with the PR loaded before the review moved", st.Native.RequiredChecks, []requiredCheck{{Name: "tests", State: "failed", Commit: second}})
	blockers := strings.Join(st.Native.Blockers, "\n")
	if !strings.Contains(blockers, "required checks are not met: tests (failed)") || strings.Contains(blockers, short7(first)) || strings.Contains(blockers, short7(second)) {
		t.Fatalf("blockers: %s", blockers)
	}
}
