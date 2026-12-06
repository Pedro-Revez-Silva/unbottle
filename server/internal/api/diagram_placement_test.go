package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func (f *placementFixture) diagram(c client, title string, steps ...map[string]any) Media {
	f.t.Helper()
	var m Media
	if code := c.do("POST", f.base+"/diagrams", map[string]any{"title": title, "steps": steps}, &m); code != 201 {
		f.t.Fatalf("create diagram: %d", code)
	}
	return m
}

func (f *placementFixture) push(file, content string) {
	f.t.Helper()
	os.WriteFile(filepath.Join(f.src, file), []byte(content), 0o644)
	run(f.t, f.src, "git", "add", "-A")
	run(f.t, f.src, "git", "commit", "-qm", "change "+file)
	head := run(f.t, f.src, "git", "rev-parse", "HEAD")
	f.fake.SetHead(head)
	if code := f.writer.do("POST", f.base+"/refresh", nil, nil); code != 200 {
		f.t.Fatalf("refresh: %d", code)
	}
	var p PR
	f.writer.do("GET", f.base, nil, &p)
	if p.HeadSHA != head {
		f.t.Fatalf("the PR did not move to %s: %s", head, p.HeadSHA)
	}
}

func step(title string, link ...any) map[string]any {
	s := map[string]any{"title": title, "source": "graph LR; A-->B"}
	if len(link) > 0 {
		s["filePath"] = link[0]
	}
	if len(link) > 1 {
		s["line"] = link[1]
	}
	return s
}

func place(c client, mid int64, out any) int {
	return c.do("PUT", fmt.Sprintf("/api/media/%d/placement", mid), map[string]any{"place": "overview"}, out)
}

func (f *placementFixture) rawListed(c client) map[int64]map[string]any {
	f.t.Helper()
	var ms []map[string]any
	if code := c.do("GET", f.base+"/media", nil, &ms); code != 200 {
		f.t.Fatalf("list media: %d", code)
	}
	out := map[int64]map[string]any{}
	for _, m := range ms {
		out[int64(m["id"].(float64))] = m
	}
	return out
}

func TestOverviewPlacementOfDiagrams(t *testing.T) {
	f := newPlacementFixture(t)
	flow := f.diagram(f.writer, "Request flow", step("Entry", "a.go", 3), step("New file", "bé.go", 1))
	idle := f.diagram(f.writer, "Not placed", step("Entry", "a.go", 3))
	shot := f.comparison(f.writer, f.c2, "Header")

	if code := place(f.reader, flow.ID, nil); code != 403 {
		t.Fatalf("a reader placed a diagram: %d", code)
	}
	if code := place(f.outsider, flow.ID, nil); code != 404 {
		t.Fatalf("an outsider placed a diagram: %d", code)
	}
	var report int64
	f.srv.DB.QueryRow(`INSERT INTO media(pr_id, kind, title, status) VALUES(?, 'html', 'Report', 'ready') RETURNING id`, f.pr.ID).Scan(&report)
	if code := place(f.writer, report, nil); code != 422 {
		t.Fatalf("an HTML report was placed: %d", code)
	}
	if m := f.listed(f.reader); m[flow.ID].Placement != nil || m[report].Placement != nil {
		t.Fatalf("a refused placement was stored: %+v %+v", m[flow.ID], m[report])
	}

	var placed placement
	if code := place(f.writer, shot.ID, &placed); code != 200 || placed != (placement{"overview", 1}) {
		t.Fatalf("place the comparison: %d %+v", code, placed)
	}
	if code := place(f.writer, flow.ID, &placed); code != 200 || placed != (placement{"overview", 2}) {
		t.Fatalf("place the diagram beside the comparison: %d %+v", code, placed)
	}
	if code := place(f.writer, flow.ID, &placed); code != 200 || placed != (placement{"overview", 2}) {
		t.Fatalf("placing the diagram again moved it: %d %+v", code, placed)
	}

	seen := f.listed(f.reader)
	if p := seen[flow.ID].Placement; p == nil || *p != (placement{"overview", 2}) || seen[shot.ID].Placement == nil || seen[idle.ID].Placement != nil {
		t.Fatalf("a reader's view of the mixed placements: %+v %+v %+v", seen[flow.ID], seen[shot.ID], seen[idle.ID])
	}
	if seen[flow.ID].Stale {
		t.Fatalf("a diagram on the head it was drawn on is stale: %+v", seen[flow.ID])
	}
	before := f.rawListed(f.reader)[idle.ID]
	delete(before, "placement")
	listedFlow := f.rawListed(f.reader)[flow.ID]
	if _, ok := listedFlow["placement"]; !ok || len(listedFlow) != len(before)+1 {
		t.Fatalf("a placed diagram gained more than its placement: %v against %v", listedFlow, before)
	}

	if code := f.writer.do("PATCH", fmt.Sprintf("/api/media/%d", flow.ID), map[string]any{"steps": []map[string]any{step("Only", "bé.go", 1)}}, nil); code != 200 {
		t.Fatalf("edit the placed diagram: %d", code)
	}
	if p := f.listed(f.reader)[flow.ID].Placement; p == nil || *p != (placement{"overview", 2}) {
		t.Fatalf("editing a placed diagram moved or dropped its placement: %+v", p)
	}

	f.push("bé.go", "package a\n\nvar moved = 1\n")
	after := f.listed(f.reader)[flow.ID]
	if !after.Stale || !reflect.DeepEqual(after.StaleFiles, []string{"bé.go"}) || after.Placement == nil {
		t.Fatalf("the placed diagram was not marked stale for the step file that changed: %+v", after)
	}
	if got, want := f.checkedHead(f.reader), run(t, f.src, "git", "rev-parse", "HEAD"); got != want {
		t.Fatalf("the media list was checked at %q, want the new head %q", got, want)
	}

	if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d/placement", flow.ID), nil, nil); code != 204 {
		t.Fatalf("remove the diagram: %d", code)
	}
	gone := f.listed(f.reader)
	if gone[flow.ID].Placement != nil || gone[shot.ID].Placement == nil {
		t.Fatalf("after removing the diagram: %+v %+v", gone[flow.ID], gone[shot.ID])
	}
	if code := place(f.writer, flow.ID, &placed); code != 200 || placed != (placement{"overview", 2}) {
		t.Fatalf("placing it back: %d %+v", code, placed)
	}
	if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d", flow.ID), nil, nil); code != 204 {
		t.Fatalf("delete the diagram: %d", code)
	}
	var rows int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM media_placements WHERE media_id=?`, flow.ID).Scan(&rows)
	if rows != 0 {
		t.Fatal("deleting a diagram left its placement")
	}
}

func (f *placementFixture) otherPR() PR {
	f.t.Helper()
	run(f.t, f.src, "git", "checkout", "-qb", "other", f.c0)
	os.WriteFile(filepath.Join(f.src, "c.go"), []byte("package a\n"), 0o644)
	run(f.t, f.src, "git", "add", "-A")
	run(f.t, f.src, "git", "commit", "-qm", "other")
	var other PR
	if code := f.writer.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Other", "baseRef": "main", "headRef": "other"}, &other); code != 201 {
		f.t.Fatalf("create the second PR: %d", code)
	}
	return other
}

func TestOverviewPlacementOfAnotherPRsDiagramStaysThere(t *testing.T) {
	f := newPlacementFixture(t)
	other := f.otherPR()
	var foreign Media
	if code := f.writer.do("POST", fmt.Sprintf("/api/prs/%d/diagrams", other.ID), map[string]any{"title": "Other flow", "steps": []map[string]any{step("Entry", "c.go", 1)}}, &foreign); code != 201 {
		t.Fatalf("create the other PR's diagram: %d", code)
	}
	if code := place(f.writer, foreign.ID, nil); code != 200 {
		t.Fatalf("place the other PR's diagram: %d", code)
	}
	if _, listed := f.listed(f.reader)[foreign.ID]; listed {
		t.Fatal("another PR's diagram is listed in this PR's media")
	}
	var theirs []placedMedia
	f.reader.do("GET", fmt.Sprintf("/api/prs/%d/media", other.ID), nil, &theirs)
	if len(theirs) != 1 || theirs[0].ID != foreign.ID || theirs[0].Placement == nil {
		t.Fatalf("the other PR's diagram is not placed in its own Overview: %+v", theirs)
	}
}

func TestOverviewPlacementOfADiagramReplacedMidRequestByAnotherPRsDiagram(t *testing.T) {
	f := newPlacementFixture(t)
	other := f.otherPR()
	gone := f.diagram(f.writer, "Deleted while the request was in flight", step("Entry", "a.go", 3))
	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/media/%d/placement", gone.ID), nil)
	req.Header.Set("Authorization", "Bearer "+f.writer.token)
	req.Header.Set("Content-Type", "application/json")
	req.Body = &pausedBody{r: strings.NewReader(`{"place":"overview"}`), before: func() {
		if _, err := f.srv.DB.Exec(`DELETE FROM media WHERE id=?`, gone.ID); err != nil {
			t.Error(err)
		}
		if _, err := f.srv.DB.Exec(`INSERT INTO media(id, pr_id, kind, title, diagram) VALUES(?, ?, 'diagram', 'Second PR', '{"steps":[{"title":"x","source":"graph LR; A-->B"}]}')`, gone.ID, other.ID); err != nil {
			t.Error(err)
		}
	}}
	rec := httptest.NewRecorder()
	f.ts.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Second PR") {
		t.Fatalf("placing a diagram that moved to another PR mid-request: %d %s", rec.Code, rec.Body.String())
	}
	var placed int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM media_placements WHERE media_id=?`, gone.ID).Scan(&placed)
	if placed != 0 {
		t.Fatal("the other PR's diagram was placed in its Overview")
	}
}
