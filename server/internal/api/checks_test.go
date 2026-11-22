package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

type checkT struct {
	ID              int64             `json:"id"`
	Commit          string            `json:"commit"`
	Name            string            `json:"name"`
	Status          string            `json:"status"`
	Summary         string            `json:"summary"`
	Details         string            `json:"details"`
	StartedAt       string            `json:"startedAt"`
	FinishedAt      string            `json:"finishedAt"`
	Agent           string            `json:"agent"`
	Reporter        checkReporter     `json:"reporter"`
	Annotations     []checkAnnotation `json:"annotations"`
	AnnotationCount int               `json:"annotationCount"`
}

func (f *changeFixture) report(c client, body map[string]any) (int, map[string]any) {
	f.e.t.Helper()
	return c.raw("POST", "/api/repos/notes/checks", body)
}

func (f *changeFixture) mustReport(c client, body map[string]any) checkT {
	f.e.t.Helper()
	var out checkT
	if code := c.do("POST", "/api/repos/notes/checks", body, &out); code != 201 {
		_, raw := c.raw("POST", "/api/repos/notes/checks", body)
		f.e.t.Fatalf("report %v: %d %v", body["name"], code, raw)
	}
	return out
}

func checkBody(commit, name, status string) map[string]any {
	return map[string]any{"commit": commit, "name": name, "status": status}
}

func TestCheckReportReplaceHistoryAndLimits(t *testing.T) {
	f := newChangeFixture(t)
	head := f.tip()
	run := checkBody(head, "tests", "running")
	run["agent"] = "Opus 5.5"
	started := f.mustReport(f.dan, run)
	if started.Status != "running" || started.StartedAt == "" || started.FinishedAt != "" || started.Agent != "Opus 5.5" || started.Reporter.ID != f.e.uid("user_dan") {
		t.Fatalf("running report: %+v", started)
	}
	done := checkBody(head, "tests", "failed")
	done["summary"] = "2 failing"
	done["details"] = "## Failures\n- a\n- b\n"
	done["annotations"] = []map[string]any{
		{"path": "src/app.go", "startLine": 3, "level": "failure", "title": "TestApp", "message": "want 2, got 1"},
		{"path": "README.md", "startLine": 1, "endLine": 2, "side": "left", "level": "warning", "message": "old heading"},
	}
	failed := f.mustReport(f.dan, done)
	if failed.FinishedAt == "" || len(failed.Annotations) != 2 || failed.Annotations[0].EndLine != 3 || failed.Annotations[0].Side != "right" || failed.Annotations[1].Side != "left" {
		t.Fatalf("finished report: %+v", failed)
	}
	f.mustReport(f.carol, checkBody(head, "gate", "passed"))

	var list struct {
		Commit    string   `json:"commit"`
		Checks    []checkT `json:"checks"`
		Truncated bool     `json:"truncated"`
	}
	if code := f.erin.do("GET", "/api/repos/notes/checks?commit="+head, nil, &list); code != 200 || len(list.Checks) != 2 || list.Checks[0].Name != "gate" ||
		list.Checks[1].Status != "failed" || list.Checks[1].ID != failed.ID {
		t.Fatalf("list: %d %+v", code, list)
	}
	var hist struct {
		Current checkT   `json:"current"`
		History []checkT `json:"history"`
	}
	if code := f.erin.do("GET", "/api/repos/notes/checks/history?commit="+head+"&name=tests", nil, &hist); code != 200 || hist.Current.ID != failed.ID ||
		len(hist.History) != 2 || hist.History[1].ID != started.ID {
		t.Fatalf("history: %d %+v", code, hist)
	}
	if code, body := f.erin.raw("GET", "/api/repos/notes/checks/history?commit="+head+"&name=nope", nil); code != 404 || body["reason"] != "check_not_found" {
		t.Fatalf("unknown check: %d %v", code, body)
	}
	for i := 0; i < checkKeep+5; i++ {
		f.mustReport(f.dan, checkBody(head, "flaky", "passed"))
	}
	f.erin.do("GET", "/api/repos/notes/checks/history?commit="+head+"&name=flaky", nil, &hist)
	if len(hist.History) != checkKeep {
		t.Fatalf("%d reports kept, want %d", len(hist.History), checkKeep)
	}

	long := func(n int) string { return strings.Repeat("x", n) }
	ann := func(k string, v any) map[string]any {
		a := map[string]any{"path": "src/app.go", "startLine": 1, "level": "notice", "message": "m"}
		a[k] = v
		return map[string]any{"commit": head, "name": "lim", "status": "failed", "annotations": []any{a}}
	}
	with := func(k string, v any) map[string]any {
		b := checkBody(head, "lim", "passed")
		b[k] = v
		return b
	}
	many := make([]any, checkMaxAnnotations+1)
	for i := range many {
		many[i] = map[string]any{"path": "a", "startLine": 1, "level": "notice", "message": "m"}
	}
	for label, c := range map[string]struct {
		body   map[string]any
		code   int
		reason string
	}{
		"short commit":         {checkBody(head[:12], "lim", "passed"), 400, "invalid_input"},
		"unknown commit":       {checkBody(strings.Repeat("ab", 20), "lim", "passed"), 404, "commit_not_found"},
		"empty name":           {checkBody(head, "", "passed"), 400, "invalid_input"},
		"long name":            {checkBody(head, long(checkMaxName+1), "passed"), 400, "invalid_input"},
		"name with a space":    {checkBody(head, "my check", "passed"), 400, "invalid_input"},
		"bad status":           {checkBody(head, "lim", "green"), 400, "invalid_input"},
		"two-line summary":     {with("summary", "a\nb"), 400, "invalid_input"},
		"long summary":         {with("summary", long(checkMaxSummary+1)), 400, "invalid_input"},
		"long details":         {with("details", long(checkMaxDetails+1)), 400, "invalid_input"},
		"file url":             {with("url", "file:///etc/passwd"), 400, "invalid_input"},
		"long url":             {with("url", "https://x/"+long(checkMaxURL)), 400, "invalid_input"},
		"long agent":           {with("agent", long(checkMaxAgent+1)), 400, "invalid_input"},
		"bad time":             {with("startedAt", "yesterday"), 400, "invalid_input"},
		"running and finished": {map[string]any{"commit": head, "name": "lim", "status": "running", "finishedAt": "2026-11-22T10:00:00Z"}, 400, "invalid_input"},
		"too many annotations": {map[string]any{"commit": head, "name": "lim", "status": "failed", "annotations": many}, 400, "invalid_input"},
		"escaping path":        {ann("path", "../x"), 400, "invalid_input"},
		"line zero":            {ann("startLine", 0), 400, "invalid_input"},
		"end before start":     {ann("endLine", -1), 400, "invalid_input"},
		"bad side":             {ann("side", "middle"), 400, "invalid_input"},
		"bad level":            {ann("level", "error"), 400, "invalid_input"},
		"long title":           {ann("title", long(checkMaxTitle+1)), 400, "invalid_input"},
		"empty message":        {ann("message", ""), 400, "invalid_input"},
		"long message":         {ann("message", long(checkMaxMessage+1)), 400, "invalid_input"},
		"oversized body":       {with("details", long(checkMaxBody)), 413, "too_large"},
		"unknown field":        {with("color", "red"), 400, "invalid_input"},
	} {
		if code, body := f.report(f.dan, c.body); code != c.code || body["reason"] != c.reason {
			t.Errorf("%s: %d %v, want %d %s", label, code, body, c.code, c.reason)
		}
	}
	backwards := ann("startLine", 5)
	backwards["annotations"].([]any)[0].(map[string]any)["endLine"] = 2
	if code, body := f.report(f.dan, backwards); code != 400 || body["reason"] != "invalid_input" {
		t.Errorf("end before start: %d %v", code, body)
	}
	if code, body := f.erin.raw("GET", "/api/repos/notes/checks/history?commit="+head+"&name="+long(checkMaxName+1), nil); code != 400 || body["reason"] != "invalid_input" {
		t.Errorf("history of an invalid name: %d %v", code, body)
	}
	findings := func(name string, n int) map[string]any {
		anns := make([]any, n)
		for i := range anns {
			anns[i] = map[string]any{"path": "src/app.go", "startLine": i + 1, "level": "notice", "message": "m"}
		}
		return map[string]any{"commit": head, "name": name, "status": "failed", "annotations": anns}
	}
	room := checkMaxCommitAnns - len(failed.Annotations)
	for i := 0; room > 0; i++ {
		n := min(room, checkMaxAnnotations)
		f.mustReport(f.dan, findings(fmt.Sprintf("cap-%d", i), n))
		room -= n
	}
	if code, body := f.report(f.dan, findings("cap-over", 1)); code != 409 || body["reason"] != "too_many_annotations" {
		t.Fatalf("annotations per commit: %d %v", code, body)
	}
	f.mustReport(f.dan, findings("cap-0", checkMaxAnnotations))
	for i := 0; i < checkMaxNames; i++ {
		f.e.srv.DB.Exec(`INSERT INTO check_reports(repo_id, commit_sha, name, status) SELECT id, ?, ?, 'passed' FROM repos WHERE name='notes'`, head, fmt.Sprintf("bulk-%03d", i))
	}
	if code, body := f.report(f.dan, checkBody(head, "one-too-many", "passed")); code != 409 || body["reason"] != "too_many_checks" {
		t.Fatalf("names per commit: %d %v", code, body)
	}
	f.mustReport(f.dan, checkBody(head, "tests", "passed"))
	f.erin.do("GET", "/api/repos/notes/checks?commit="+head, nil, &list)
	if len(list.Checks) != checkMaxNames || !list.Truncated {
		t.Fatalf("reading is bounded: %d truncated=%v", len(list.Checks), list.Truncated)
	}
}

func prStatus(t *testing.T, c client, id int64) Status {
	t.Helper()
	var st Status
	if code := c.do("GET", fmt.Sprintf("/api/prs/%d/status", id), nil, &st); code != 200 {
		t.Fatalf("status: %d", code)
	}
	return st
}

func hostedCheck(st Status, name string) *gh.Check {
	for i := range st.Checks {
		if st.Checks[i].Name == name && st.Checks[i].Source == "unbottle" {
			return &st.Checks[i]
		}
	}
	return nil
}

func TestChecksOnTheReviewPageFollowTheRevisionShown(t *testing.T) {
	f := newChangeFixture(t)
	id := f.openPR("feat")
	st := prStatus(t, f.erin, id)
	first := st.HeadSHA
	if len(st.Checks) != 0 || st.Summary.Total != 0 {
		t.Fatalf("a new PR has checks: %+v", st.Checks)
	}
	f.mustReport(f.dan, checkBody(f.tip(), "elsewhere", "failed"))
	body := checkBody(first, "tests", "failed")
	body["details"] = "## Long log"
	body["agent"] = "Opus 5.5"
	body["annotations"] = []map[string]any{
		{"path": "feat.txt", "startLine": 1, "level": "failure", "title": "added line", "message": "this line fails"},
		{"path": "feat.txt", "startLine": 1, "endLine": 2, "level": "warning", "message": "a range"},
		{"path": "README.md", "startLine": 1, "side": "left", "level": "notice", "message": "on the old side"},
		{"path": "not/in/diff.go", "startLine": 9, "level": "notice", "message": "outside the diff"},
	}
	f.mustReport(f.dan, body)
	f.mustReport(f.dan, checkBody(first, "gate", "running"))
	st = prStatus(t, f.erin, id)
	tests := hostedCheck(st, "tests")
	if tests == nil || tests.Conclusion != "failure" || tests.Status != "completed" || tests.RevisionsAgo != 0 || tests.CommitSHA != first || tests.Agent != "Opus 5.5" ||
		tests.Reporter == "" || len(tests.Annotations) != 4 || tests.Annotations[1].EndLine != 2 || tests.Annotations[2].Side != "left" || tests.Annotations[3].Path != "not/in/diff.go" {
		t.Fatalf("hosted check on the review page: %+v", tests)
	}
	if hostedCheck(st, "elsewhere") != nil {
		t.Fatal("a check on another commit shows on the review page")
	}
	if g := hostedCheck(st, "gate"); g == nil || g.Status != "in_progress" {
		t.Fatalf("running check: %+v", g)
	}
	if st.Summary.Total != 2 || st.Summary.Failed != 1 || st.Summary.Pending != 1 {
		t.Fatalf("summary: %+v", st.Summary)
	}
	for _, b := range st.Blockers {
		if strings.Contains(b, "failing check") {
			t.Fatalf("a hosted check gated the merge: %v", st.Blockers)
		}
	}

	mustGit(t, f.h.clone, "", "checkout", "-q", "feat")
	second := f.h.commit(t, "feat.txt", "f\nmore\n", "second revision")
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", "feat")
	mustGit(t, f.h.clone, "", "checkout", "-q", "main")
	st = prStatus(t, f.erin, id)
	if st.HeadSHA != second {
		t.Fatalf("the PR didn't move to the pushed head: %s", st.HeadSHA)
	}
	tests = hostedCheck(st, "tests")
	if tests == nil || tests.RevisionsAgo != 1 || tests.CommitSHA != first || len(tests.Annotations) != 0 || tests.AnnotationCount != 4 {
		t.Fatalf("an earlier revision's result must be marked earlier, without inline annotations: %+v", tests)
	}
	if st.Summary.Total != 0 {
		t.Fatalf("earlier results counted as current: %+v", st.Summary)
	}
	if code, _, text := f.erin.get(fmt.Sprintf("/api/prs/%d/agent-context?format=markdown", id)); code != 200 || strings.Contains(text, "FAILED tests") ||
		!strings.Contains(text, "earlier revision "+short(first)+" (1 revision(s) ago), not this one: failed tests") {
		t.Fatalf("agent context must say the failure was on an earlier revision: %d\n%s", code, text)
	}
	f.mustReport(f.dan, checkBody(second, "tests", "passed"))
	st = prStatus(t, f.erin, id)
	if tests = hostedCheck(st, "tests"); tests == nil || tests.RevisionsAgo != 0 || tests.Conclusion != "success" || st.Summary.Passed != 1 {
		t.Fatalf("the new revision's result: %+v %+v", tests, st.Summary)
	}

	var per struct {
		HeadSHA   string `json:"headSha"`
		Revisions []struct {
			Commit  string   `json:"commit"`
			Current bool     `json:"current"`
			Ago     int      `json:"ago"`
			Checks  []checkT `json:"checks"`
		} `json:"revisions"`
	}
	if code := f.erin.do("GET", fmt.Sprintf("/api/prs/%d/checks", id), nil, &per); code != 200 || len(per.Revisions) != 2 || !per.Revisions[0].Current ||
		per.Revisions[0].Commit != second || per.Revisions[1].Ago != 1 || per.Revisions[1].Commit != first || len(per.Revisions[1].Checks) != 2 {
		t.Fatalf("checks per revision: %d %+v", code, per)
	}
	light := false
	for _, c := range per.Revisions[1].Checks {
		light = light || c.Name == "tests" && len(c.Annotations) == 0 && c.Details == "" && c.AnnotationCount == 4
	}
	if !light {
		t.Fatalf("an earlier revision's reports come without annotations or details, with their count: %+v", per.Revisions[1].Checks)
	}
	var byCommit struct {
		Checks []checkT `json:"checks"`
	}
	if code := f.erin.do("GET", "/api/repos/notes/checks?commit="+first, nil, &byCommit); code != 200 {
		t.Fatalf("checks by commit: %d", code)
	}
	whole := false
	for _, c := range byCommit.Checks {
		whole = whole || c.Name == "tests" && len(c.Annotations) == 4 && c.Details == "## Long log"
	}
	if !whole {
		t.Fatalf("reading by commit gives the whole report: %+v", byCommit.Checks)
	}
}

func TestChangeChecksFollowTheHead(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Checked")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	f.mustReport(f.dan, checkBody(ch.Head, "tests", "failed"))
	type heads struct {
		Head  string `json:"head"`
		Heads []struct {
			Commit  string   `json:"commit"`
			Current bool     `json:"current"`
			Ago     int      `json:"ago"`
			Checks  []checkT `json:"checks"`
		} `json:"heads"`
	}
	var got heads
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/checks", nil, &got); code != 200 || len(got.Heads) != 1 || !got.Heads[0].Current || len(got.Heads[0].Checks) != 1 {
		t.Fatalf("checks for the current head: %d %+v", code, got)
	}
	first := ch.Head
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "b\n"))
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("c.txt", "c\n"))
	f.erin.do("GET", f.base+"/"+ch.ID+"/checks", nil, &got)
	if got.Head != ch.Head || len(got.Heads) != 2 || got.Heads[0].Commit != ch.Head || len(got.Heads[0].Checks) != 0 ||
		got.Heads[1].Commit != first || got.Heads[1].Ago != 2 || got.Heads[1].Checks[0].Name != "tests" {
		t.Fatalf("after saves the result is for an earlier head: %+v", got)
	}
}

func TestCheckChangeHeadsStopAtTheChangesOwnBase(t *testing.T) {
	f := newChangeFixture(t)
	before := f.pushMain("before.txt", "1\n")
	created := f.pushMain("created.txt", "2\n")
	f.mustReport(f.dan, checkBody(before, "old", "failed"))
	f.mustReport(f.dan, checkBody(created, "at-create", "passed"))
	ch := f.create(f.dan, "Synced")
	saved := f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	f.mustReport(f.dan, checkBody(saved.Head, "tests", "failed"))
	f.pushMain("later.txt", "3\n")
	if code, body := f.sync(f.dan, ch.ID, saved.Head); code != 201 {
		t.Fatalf("sync: %d %v", code, body)
	}
	synced := f.get(f.dan, ch.ID)
	var got struct {
		Head  string `json:"head"`
		Heads []struct {
			Commit string   `json:"commit"`
			Ago    int      `json:"ago"`
			Checks []checkT `json:"checks"`
		} `json:"heads"`
		View []gh.Check `json:"view"`
	}
	if code := f.erin.do("GET", f.base+"/"+ch.ID+"/checks", nil, &got); code != 200 {
		t.Fatalf("change checks: %d", code)
	}
	var seen []string
	for _, h := range got.Heads {
		seen = append(seen, fmt.Sprintf("%.7s@%d", h.Commit, h.Ago))
	}
	want := []string{fmt.Sprintf("%.7s@0", synced.Head), fmt.Sprintf("%.7s@1", saved.Head), fmt.Sprintf("%.7s@2", created)}
	if strings.Join(seen, " ") != strings.Join(want, " ") {
		t.Fatalf("heads after a sync: %v, want %v (the target's history is not the change's)", seen, want)
	}
	for _, c := range got.View {
		if c.Name == "old" {
			t.Fatalf("a check on a commit before the change was created shows as one of its heads: %+v", c)
		}
	}
}

func TestCheckAuthorizationMatrix(t *testing.T) {
	f := newChangeFixture(t)
	_, gina := f.e.person("user_gina", orgAcme, "")
	f.grant("user_gina", "write")
	head := f.tip()
	id := f.openPR("matrix")
	ch := f.create(f.dan, "Matrix")
	f.mustReport(f.dan, checkBody(head, "tests", "passed"))
	roles := []changeRole{{"no grant", f.frank}, {"read-only", f.erin}, {"writer", gina}, {"administrator", f.carol}, {"other workspace", f.bob}}
	routes := []struct {
		method, path string
		body         any
		want         [5]int
	}{
		{"POST", "/api/repos/notes/checks", checkBody(head, "matrix", "passed"), [5]int{404, 403, 201, 201, 404}},
		{"GET", "/api/repos/notes/checks?commit=" + head, nil, [5]int{404, 200, 200, 200, 404}},
		{"GET", "/api/repos/notes/checks/history?commit=" + head + "&name=tests", nil, [5]int{404, 200, 200, 200, 404}},
		{"GET", fmt.Sprintf("/api/prs/%d/checks", id), nil, [5]int{404, 200, 200, 200, 404}},
		{"GET", f.base + "/" + ch.ID + "/checks", nil, [5]int{404, 200, 200, 200, 404}},
	}
	for _, rt := range routes {
		for i, role := range roles {
			if code, body := role.c.raw(rt.method, rt.path, rt.body); code != rt.want[i] {
				t.Errorf("%s %s as %s: %d %v, want %d", rt.method, rt.path, role.name, code, body, rt.want[i])
			}
		}
	}
	const ok, nf, rw = "", "not found", "write access"
	tools := []struct {
		name string
		args map[string]any
		want [5]string
	}{
		{"report_check", map[string]any{"repo": "notes", "commit": head, "name": "mcp", "status": "passed"}, [5]string{nf, rw, ok, ok, nf}},
		{"list_checks", map[string]any{"repo": "notes", "commit": head}, [5]string{nf, ok, ok, ok, nf}},
		{"get_check", map[string]any{"repo": "notes", "commit": head, "name": "tests"}, [5]string{nf, ok, ok, ok, nf}},
		{"list_pr_checks", map[string]any{"pr": id}, [5]string{nf, ok, ok, ok, nf}},
		{"list_change_checks", map[string]any{"repo": "notes", "change": ch.ID}, [5]string{nf, ok, ok, ok, nf}},
	}
	for _, role := range roles {
		cs, err := mcpSession(t, f.e.ts.URL, role.c.token)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools {
			want := tool.want[0]
			for i, r := range roles {
				if r.name == role.name {
					want = tool.want[i]
				}
			}
			res := callTool(t, cs, tool.name, tool.args)
			text := resultText(res)
			switch {
			case want == ok && res.IsError:
				t.Errorf("%s as %s: %s", tool.name, role.name, text)
			case want != ok && (!res.IsError || !strings.Contains(text, want)):
				t.Errorf("%s as %s: error=%v %s, want %q", tool.name, role.name, res.IsError, text, want)
			}
		}
	}
	res0 := callTool(t, mustSession(t, f.e.ts.URL, gina.token), "report_check", map[string]any{"repo": "notes", "commit": head, "name": "mcp/findings", "status": "failed",
		"annotations": []map[string]any{{"path": "src/app.go", "startLine": 2, "level": "warning", "message": "only the required fields"}}})
	if res0.IsError || !strings.Contains(resultText(res0), `"side":"right"`) || !strings.Contains(resultText(res0), `"endLine":2`) {
		t.Fatalf("report_check with only the required annotation fields: %s", resultText(res0))
	}
	var mcpList map[string]any
	res := callTool(t, mustSession(t, f.e.ts.URL, f.erin.token), "list_checks", map[string]any{"repo": "notes", "commit": head})
	json.Unmarshal([]byte(resultText(res)), &mcpList)
	if checks, _ := mcpList["checks"].([]any); len(checks) < 3 {
		t.Fatalf("list_checks over MCP: %s", resultText(res))
	}
}

func mustSession(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	cs, err := mcpSession(t, url, token)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestPublishedViewSeesNoChecks(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	if code := w.carol.do("POST", "/api/repos/notes/checks", checkBody(w.main, "tests", "passed"), nil); code != 201 {
		t.Fatalf("report: %d", code)
	}
	for _, rt := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/repos/%s/checks", checkBody(w.main, "tests", "passed")},
		{"GET", "/api/repos/%s/checks?commit=" + w.main, nil},
		{"GET", "/api/repos/%s/checks/history?commit=" + w.main + "&name=tests", nil},
	} {
		sameAsMissing(t, w.dan, rt.method, rt.path, rt.body, "notes", "no-such-repo")
	}
	for _, tool := range []struct {
		name string
		args map[string]any
	}{
		{"list_checks", map[string]any{"repo": "notes", "commit": w.main}},
		{"get_check", map[string]any{"repo": "notes", "commit": w.main, "name": "tests"}},
		{"report_check", map[string]any{"repo": "notes", "commit": w.main, "name": "x", "status": "passed"}},
	} {
		r := mcpTool(t, e, w.dan, tool.name, tool.args)
		if r["isError"] != true || !strings.Contains(mcpText(r), "repo not found") {
			t.Errorf("%s for a published-view member: %v", tool.name, r)
		}
	}
	anon := client{t, e.ts.URL, ""}
	if code, _ := anon.send("GET", "/api/repos/notes/checks?commit="+w.main, nil); code < 300 {
		t.Fatalf("an anonymous caller read checks: %d", code)
	}
}

func TestCheckStoredOnlyUnderTheAuthorityItWasAdmittedUnder(t *testing.T) {
	f := newChangeFixture(t)
	db := f.e.srv.DB
	repo, err := scanRepo(db.QueryRow(`SELECT ` + repoCols + ` FROM repos WHERE name='notes'`))
	if err != nil {
		t.Fatal(err)
	}
	admitted := repo
	admitted.Authority = "github"
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := f.e.srv.stillCheckWriter(context.Background(), tx, admitted); err == nil || !hasReason(err, "access_changed") {
		t.Fatalf("a report admitted under another authority than the repository now has: %v", err)
	}
}

func TestCheckOnAChangeUnderReview(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Reviewed")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "a\n"))
	first := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	revision := f.pr(f.erin, first.PR).HeadSHA
	if revision == "" || revision == ch.Head || first.Revision == nil || first.Revision.ID != revision {
		t.Fatalf("the review shows its own captured revision: %s %+v (change head %s)", revision, first.Revision, ch.Head)
	}
	f.mustReport(f.dan, checkBody(revision, "review/tests", "failed"))
	f.mustReport(f.dan, checkBody(ch.Head, "change/tests", "passed"))

	st := prStatus(t, f.erin, first.PR)
	if c := hostedCheck(st, "review/tests"); c == nil || c.RevisionsAgo != 0 || c.CommitSHA != revision {
		t.Fatalf("a check on the captured revision shows on the review page for that revision: %+v", st.Checks)
	}
	if hostedCheck(st, "change/tests") != nil {
		t.Fatalf("a check on the change's own head is not a check on the review's revision: %+v", st.Checks)
	}
	var onChange struct {
		Head string     `json:"head"`
		View []gh.Check `json:"view"`
	}
	f.erin.do("GET", f.base+"/"+ch.ID+"/checks", nil, &onChange)
	if len(onChange.View) != 1 || onChange.View[0].Name != "change/tests" || onChange.View[0].RevisionsAgo != 0 {
		t.Fatalf("the change page shows the checks on the change's heads: %+v", onChange)
	}

	later := f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "b\n"))
	second := f.mustReview(f.dan, ch.ID, later.Head, 200)
	next := f.pr(f.erin, second.PR).HeadSHA
	if second.PR != first.PR || next == revision {
		t.Fatalf("updating the review captures a new revision on the same PR: %+v %s", second, next)
	}
	st = prStatus(t, f.erin, first.PR)
	if c := hostedCheck(st, "review/tests"); c == nil || c.RevisionsAgo != 1 || c.CommitSHA != revision || st.Summary.Total != 0 {
		t.Fatalf("after the review moves, the result is for an earlier revision: %+v %+v", c, st.Summary)
	}
	f.erin.do("GET", f.base+"/"+ch.ID+"/checks", nil, &onChange)
	if onChange.Head != later.Head || len(onChange.View) != 1 || onChange.View[0].RevisionsAgo != 1 {
		t.Fatalf("after a save, the change's result is for an earlier head: %+v", onChange)
	}
}
