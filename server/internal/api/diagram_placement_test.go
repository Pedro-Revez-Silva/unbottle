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

type pinnedMedia struct {
	ID          int64      `json:"id"`
	Kind        string     `json:"kind"`
	Stale       bool       `json:"stale"`
	StaleFiles  []string   `json:"staleFiles"`
	Placement   *placement `json:"placement"`
	PinnedSteps *[]int     `json:"pinnedSteps"`
}

func (f *placementFixture) diagram(c client, title string, steps ...map[string]any) Media {
	f.t.Helper()
	var m Media
	if code := c.do("POST", f.base+"/diagrams", map[string]any{"title": title, "steps": steps}, &m); code != 201 {
		f.t.Fatalf("create diagram: %d", code)
	}
	return m
}

func (f *placementFixture) pinned(c client) map[int64]pinnedMedia {
	f.t.Helper()
	var ms []pinnedMedia
	if code := c.do("GET", f.base+"/media", nil, &ms); code != 200 {
		f.t.Fatalf("list media: %d", code)
	}
	out := map[int64]pinnedMedia{}
	for _, m := range ms {
		out[m.ID] = m
	}
	return out
}

func (f *placementFixture) push(file, content string) string {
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
	return head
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

func pinnedSteps(t *testing.T, m pinnedMedia, want []int) {
	t.Helper()
	if want == nil {
		if m.PinnedSteps != nil {
			t.Fatalf("media %d reported pinned steps %v, want none reported", m.ID, *m.PinnedSteps)
		}
		return
	}
	if m.PinnedSteps == nil || !reflect.DeepEqual(*m.PinnedSteps, want) {
		t.Fatalf("media %d pinned steps %v, want %v", m.ID, m.PinnedSteps, want)
	}
}

func TestOverviewPlacementOfDiagrams(t *testing.T) {
	f := newPlacementFixture(t)
	flow := f.diagram(f.writer, "Request flow",
		step("Entry", "a.go", 3),
		step("New file", "bé.go", 1),
		step("Section only"),
		step("Whole file", "a.go"),
		step("Gone", "missing.go", 1),
		step("Relative", "./a.go", 3),
	)
	idle := f.diagram(f.writer, "Not placed", step("Entry", "a.go", 3))
	shot := f.comparison(f.writer, f.c2, "Header")

	if code := place(f.reader, flow.ID, nil); code != 403 {
		t.Fatalf("a reader placed a diagram: %d", code)
	}
	if code := place(f.outsider, flow.ID, nil); code != 404 {
		t.Fatalf("an outsider placed a diagram: %d", code)
	}
	var video Media
	f.srv.DB.QueryRow(`INSERT INTO media(pr_id, kind, title, status) VALUES(?, 'video', 'Walkthrough', 'ready') RETURNING id`, f.pr.ID).Scan(&video.ID)
	if code := place(f.writer, video.ID, nil); code != 422 {
		t.Fatalf("a video was placed: %d", code)
	}
	if m := f.pinned(f.reader); m[flow.ID].Placement != nil || m[flow.ID].PinnedSteps != nil {
		t.Fatalf("a refused placement was stored: %+v", m[flow.ID])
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

	seen := f.pinned(f.reader)
	if p := seen[flow.ID].Placement; p == nil || *p != (placement{"overview", 2}) || seen[shot.ID].Placement == nil {
		t.Fatalf("a reader's view of the mixed placements: %+v %+v", seen[flow.ID], seen[shot.ID])
	}
	pinnedSteps(t, seen[flow.ID], []int{0, 1})
	pinnedSteps(t, seen[idle.ID], nil)
	pinnedSteps(t, seen[shot.ID], nil)
	if seen[flow.ID].Stale {
		t.Fatalf("a diagram on the head it was drawn on is stale: %+v", seen[flow.ID])
	}

	added := f.push("added.go", "package a\n\nfunc Added() {}\n")
	if code := f.writer.do("PATCH", fmt.Sprintf("/api/media/%d", flow.ID), map[string]any{"steps": []map[string]any{
		step("Entry", "a.go", 3),
		step("New file", "bé.go", 1),
		step("Added later", "added.go", 3),
	}}, nil); code != 200 {
		t.Fatalf("edit the placed diagram: %d", code)
	}
	pinnedSteps(t, f.pinned(f.reader)[flow.ID], []int{0, 1, 2})

	f.push("bé.go", "package a\n\nvar moved = 1\n")
	after := f.pinned(f.reader)[flow.ID]
	pinnedSteps(t, after, []int{0, 2})
	if !after.Stale || !reflect.DeepEqual(after.StaleFiles, []string{"added.go", "bé.go"}) {
		t.Fatalf("the diagram was not marked stale for the step file that changed: %+v", after)
	}
	if got := f.checkedHead(f.reader); got == "" || got == added {
		t.Fatalf("the media list was not checked against the newest head: %q", got)
	}

	f.srv.DB.Exec(`INSERT INTO revisions(pr_id, head_sha, base_sha) VALUES(?, ?, ?)`, f.pr.ID, strings.Repeat("e", 40), f.c0)
	pinnedSteps(t, f.pinned(f.reader)[flow.ID], nil)
	f.srv.DB.Exec(`DELETE FROM revisions WHERE head_sha=?`, strings.Repeat("e", 40))
	pinnedSteps(t, f.pinned(f.reader)[flow.ID], []int{0, 2})

	if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d/placement", flow.ID), nil, nil); code != 204 {
		t.Fatalf("remove the diagram: %d", code)
	}
	gone := f.pinned(f.reader)
	if gone[flow.ID].Placement != nil || gone[shot.ID].Placement == nil {
		t.Fatalf("after removing the diagram: %+v %+v", gone[flow.ID], gone[shot.ID])
	}
	pinnedSteps(t, gone[flow.ID], nil)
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

func TestDiagramLinksArePinnedOnlyAcrossEveryRecordedHead(t *testing.T) {
	f := newPlacementFixture(t)
	flow := f.diagram(f.writer, "Flow", step("Entry", "a.go", 3))
	place(f.writer, flow.ID, nil)
	pinnedSteps(t, f.pinned(f.reader)[flow.ID], []int{0})

	f.push("a.go", "package a\n\nvar x = 2\n")
	f.push("a.go", "package a\n\nvar x = 1\n")
	pinnedSteps(t, f.pinned(f.reader)[flow.ID], []int{})

	f.srv.DB.Exec(`INSERT INTO revisions(pr_id, head_sha, base_sha) VALUES(?, 'not-a-sha', ?)`, f.pr.ID, f.c0)
	pinnedSteps(t, f.pinned(f.reader)[flow.ID], nil)
}

func TestOverviewPlacementOfAnotherPRsDiagramStaysThere(t *testing.T) {
	f := newPlacementFixture(t)
	run(t, f.src, "git", "checkout", "-qb", "other", f.c0)
	os.WriteFile(filepath.Join(f.src, "c.go"), []byte("package a\n"), 0o644)
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "other")
	var other PR
	if code := f.writer.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Other", "baseRef": "main", "headRef": "other"}, &other); code != 201 {
		t.Fatalf("create the second PR: %d", code)
	}
	var foreign Media
	if code := f.writer.do("POST", fmt.Sprintf("/api/prs/%d/diagrams", other.ID), map[string]any{"title": "Other flow", "steps": []map[string]any{step("Entry", "c.go", 1)}}, &foreign); code != 201 {
		t.Fatalf("create the other PR's diagram: %d", code)
	}
	if code := place(f.writer, foreign.ID, nil); code != 200 {
		t.Fatalf("place the other PR's diagram: %d", code)
	}
	if _, listed := f.pinned(f.reader)[foreign.ID]; listed {
		t.Fatal("another PR's diagram is listed in this PR's media")
	}
	var theirs []pinnedMedia
	f.reader.do("GET", fmt.Sprintf("/api/prs/%d/media", other.ID), nil, &theirs)
	if len(theirs) != 1 || theirs[0].ID != foreign.ID || theirs[0].Placement == nil {
		t.Fatalf("the other PR's diagram is not placed in its own Overview: %+v", theirs)
	}
	pinnedSteps(t, theirs[0], []int{0})
}

func TestOverviewPlacementOfADiagramReplacedMidRequestByAnotherPRsDiagram(t *testing.T) {
	f := newPlacementFixture(t)
	run(t, f.src, "git", "checkout", "-qb", "other", f.c0)
	os.WriteFile(filepath.Join(f.src, "c.go"), []byte("package a\n"), 0o644)
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "other")
	var other PR
	if code := f.writer.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Other", "baseRef": "main", "headRef": "other"}, &other); code != 201 {
		t.Fatalf("create the second PR: %d", code)
	}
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
