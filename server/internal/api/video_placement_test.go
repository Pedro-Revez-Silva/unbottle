package api

import (
	"fmt"
	"reflect"
	"sort"
	"testing"
)

func (f *placementFixture) video(title, status string) int64 {
	f.t.Helper()
	var id int64
	err := f.srv.DB.QueryRow(`INSERT INTO media(pr_id, kind, title, object_key, content_type, size, duration, status, head_sha) VALUES(?, 'video', ?, ?, 'video/mp4', 2048, 42, ?, ?) RETURNING id`,
		f.pr.ID, title, "prs/1/"+title+".mp4", status, f.c2).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func chapter(start float64, title string, link ...any) map[string]any {
	c := map[string]any{"startSec": start, "title": title}
	if len(link) > 0 {
		c["filePath"] = link[0]
	}
	if len(link) > 1 {
		c["line"] = link[1]
	}
	return c
}

func TestOverviewPlacementOfVideos(t *testing.T) {
	f := newPlacementFixture(t)
	tour := f.video("Tour", "ready")
	processing := f.video("Still processing", "processing")
	failed := f.video("Failed", "failed")
	flow := f.diagram(f.writer, "Request flow", step("Entry", "a.go", 3))
	if code := f.writer.do("PUT", fmt.Sprintf("/api/media/%d/chapters", tour), []map[string]any{chapter(0, "Start", "a.go", 3), chapter(12, "New file", "bé.go")}, nil); code != 200 {
		t.Fatalf("set chapters: %d", code)
	}

	if code := place(f.reader, tour, nil); code != 403 {
		t.Fatalf("a reader placed a video: %d", code)
	}
	if code := place(f.outsider, tour, nil); code != 404 {
		t.Fatalf("an outsider placed a video: %d", code)
	}
	for _, id := range []int64{processing, failed} {
		if code := place(f.writer, id, nil); code != 422 {
			t.Fatalf("a video that isn't ready was placed: %d", code)
		}
	}
	if m := f.listed(f.reader); m[tour].Placement != nil || m[processing].Placement != nil || m[failed].Placement != nil {
		t.Fatalf("a refused placement was stored: %+v", m)
	}

	var placed placement
	if code := place(f.writer, flow.ID, &placed); code != 200 || placed != (placement{"overview", 1}) {
		t.Fatalf("place the diagram: %d %+v", code, placed)
	}
	if code := place(f.writer, tour, &placed); code != 200 || placed != (placement{"overview", 2}) {
		t.Fatalf("place the video beside the diagram: %d %+v", code, placed)
	}
	if code := place(f.writer, tour, &placed); code != 200 || placed != (placement{"overview", 2}) {
		t.Fatalf("placing the video again moved it: %d %+v", code, placed)
	}

	seen := f.listed(f.reader)
	if p := seen[tour].Placement; p == nil || *p != (placement{"overview", 2}) || seen[flow.ID].Placement == nil || seen[tour].Stale {
		t.Fatalf("a reader's view of the placed video: %+v %+v", seen[tour], seen[flow.ID])
	}
	raw := f.rawListed(f.reader)
	unplaced, video := raw[processing], raw[tour]
	if _, ok := video["placement"]; !ok {
		t.Fatalf("the placed video has no placement: %v", video)
	}
	for _, k := range []string{"placement", "chapters", "url", "id", "title", "status"} {
		delete(video, k)
		delete(unplaced, k)
	}
	if !reflect.DeepEqual(keys(video), keys(unplaced)) {
		t.Fatalf("a placed video gained more than its placement: %v against %v", keys(video), keys(unplaced))
	}

	if code := f.writer.do("PUT", fmt.Sprintf("/api/media/%d/chapters", tour), []map[string]any{chapter(0, "Only", "bé.go")}, nil); code != 200 {
		t.Fatalf("edit the placed video's chapters: %d", code)
	}
	if p := f.listed(f.reader)[tour].Placement; p == nil || *p != (placement{"overview", 2}) {
		t.Fatalf("editing a placed video's chapters moved or dropped its placement: %+v", p)
	}

	f.push("bé.go", "package a\n\nvar moved = 1\n")
	after := f.listed(f.reader)[tour]
	if !after.Stale || !reflect.DeepEqual(after.StaleFiles, []string{"bé.go"}) || after.Placement == nil {
		t.Fatalf("the placed video was not marked stale for the chapter file that changed: %+v", after)
	}
	if got, want := f.checkedHead(f.reader), run(t, f.src, "git", "rev-parse", "HEAD"); got != want {
		t.Fatalf("the media list was checked at %q, want the new head %q", got, want)
	}

	if code := f.reader.do("DELETE", fmt.Sprintf("/api/media/%d/placement", tour), nil, nil); code != 403 {
		t.Fatalf("a reader removed the video: %d", code)
	}
	if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d/placement", tour), nil, nil); code != 204 {
		t.Fatalf("remove the video: %d", code)
	}
	gone := f.listed(f.reader)
	if gone[tour].Placement != nil || gone[flow.ID].Placement == nil {
		t.Fatalf("after removing the video: %+v %+v", gone[tour], gone[flow.ID])
	}
	if code := place(f.writer, tour, &placed); code != 200 || placed != (placement{"overview", 2}) {
		t.Fatalf("placing it back: %d %+v", code, placed)
	}
	if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d", tour), nil, nil); code != 204 {
		t.Fatalf("delete the video: %d", code)
	}
	var rows int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM media_placements WHERE media_id=?`, tour).Scan(&rows)
	if rows != 0 {
		t.Fatal("deleting a video left its placement")
	}
}

func keys(m map[string]any) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
