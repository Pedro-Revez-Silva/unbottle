package api

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/walkthrough"
)

type sectionPlacement struct {
	SectionID int64 `json:"sectionId"`
	Position  int   `json:"position"`
}

type sectionPlacedMedia struct {
	ID               int64             `json:"id"`
	Placement        *placement        `json:"placement"`
	SectionPlacement *sectionPlacement `json:"sectionPlacement"`
}

type sectionSpec struct {
	ID    int64    `json:"id,omitempty"`
	Title string   `json:"title"`
	Body  string   `json:"body,omitempty"`
	Hunks []string `json:"hunks"`
}

func (f *placementFixture) hunkIDs() []string {
	f.t.Helper()
	var w walkthrough.Walkthrough
	if code := f.writer.do("GET", f.base+"/walkthrough", nil, &w); code != 200 {
		f.t.Fatalf("walkthrough: %d", code)
	}
	var ids []string
	for _, s := range w.Sections {
		for _, h := range s.Hunks {
			ids = append(ids, h.HunkID)
		}
	}
	if len(ids) < 2 {
		f.t.Fatalf("the fixture needs two hunks, has %v", ids)
	}
	return ids
}

func (f *placementFixture) writeWalkthrough(base string, sections ...sectionSpec) []walkthrough.Section {
	f.t.Helper()
	if sections == nil {
		sections = []sectionSpec{}
	}
	var w walkthrough.Walkthrough
	if code := f.writer.do("PUT", base+"/walkthrough", map[string]any{"sections": sections}, &w); code != 200 {
		f.t.Fatalf("write walkthrough: %d", code)
	}
	var authored []walkthrough.Section
	for _, s := range w.Sections {
		if !s.Auto {
			authored = append(authored, s)
		}
	}
	return authored
}

func (f *placementFixture) placements(c client) map[int64]sectionPlacedMedia {
	f.t.Helper()
	var ms []sectionPlacedMedia
	if code := c.do("GET", f.base+"/media", nil, &ms); code != 200 {
		f.t.Fatalf("list media: %d", code)
	}
	out := map[int64]sectionPlacedMedia{}
	for _, m := range ms {
		out[m.ID] = m
	}
	return out
}

func unplaceFrom(c client, mid, sectionID int64) int {
	return c.do("DELETE", fmt.Sprintf("/api/media/%d/section-placement?sectionId=%d", mid, sectionID), nil, nil)
}

func placeIn(c client, mid, sectionID int64, out any) int {
	return c.do("PUT", fmt.Sprintf("/api/media/%d/section-placement", mid), map[string]any{"sectionId": sectionID}, out)
}

func TestSectionPlacementOfComparisons(t *testing.T) {
	f := newPlacementFixture(t)
	hunks := f.hunkIDs()
	secs := f.writeWalkthrough(f.base, sectionSpec{Title: "Schema", Body: "Why the column", Hunks: hunks[:1]}, sectionSpec{Title: "Handlers", Hunks: hunks[1:]})
	schema, handlers := secs[0].ID, secs[1].ID
	header := f.comparison(f.writer, f.c2, "Header")
	footer := f.comparison(f.writer, f.c2, "Footer")

	if code := placeIn(f.reader, header.ID, schema, nil); code != 403 {
		t.Fatalf("a reader placed evidence in a section: %d", code)
	}
	if code := placeIn(f.outsider, header.ID, schema, nil); code != 404 {
		t.Fatalf("an outsider placed evidence in a section: %d", code)
	}
	if code := placeIn(f.writer, header.ID, 0, nil); code != 400 {
		t.Fatalf("a section placement without a section: %d", code)
	}
	if code := f.writer.do("PUT", fmt.Sprintf("/api/media/%d/placement", header.ID), map[string]any{"place": "section", "sectionId": schema}, nil); code != 400 {
		t.Fatalf("the Overview placement route took a section placement: %d", code)
	}
	tour := f.video("Tour", "ready")
	if code := placeIn(f.writer, tour, schema, nil); code != 422 {
		t.Fatalf("a video placed in a section: %d", code)
	}

	run(t, f.src, "git", "checkout", "-qb", "other", f.c0)
	os.WriteFile(filepath.Join(f.src, "c.go"), []byte("package a\n\nvar c = 3\n"), 0o644)
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "other")
	var other PR
	if code := f.writer.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Other", "baseRef": "main", "headRef": "other"}, &other); code != 201 {
		t.Fatalf("create the second PR: %d", code)
	}
	otherBase := fmt.Sprintf("/api/prs/%d", other.ID)
	var otherWalk walkthrough.Walkthrough
	f.writer.do("GET", otherBase+"/walkthrough", nil, &otherWalk)
	foreign := f.writeWalkthrough(otherBase, sectionSpec{Title: "Elsewhere", Hunks: []string{otherWalk.Sections[0].Hunks[0].HunkID}})[0].ID
	if code := placeIn(f.writer, header.ID, foreign, nil); code != 409 {
		t.Fatalf("placement in another PR's section: %d", code)
	}
	if p := f.placements(f.reader); p[header.ID].SectionPlacement != nil || p[tour].SectionPlacement != nil {
		t.Fatalf("refused placements were stored: %+v %+v", p[header.ID], p[tour])
	}

	var placed sectionPlacement
	if code := placeIn(f.writer, header.ID, schema, &placed); code != 200 || placed != (sectionPlacement{schema, 1}) {
		t.Fatalf("place in a section: %d %+v", code, placed)
	}
	placed = sectionPlacement{}
	if code := placeIn(f.writer, footer.ID, schema, &placed); code != 200 || placed != (sectionPlacement{schema, 2}) {
		t.Fatalf("place a second one in the same section: %d %+v", code, placed)
	}
	placed = sectionPlacement{}
	if code := placeIn(f.writer, header.ID, schema, &placed); code != 200 || placed != (sectionPlacement{schema, 1}) {
		t.Fatalf("placing again moved it: %d %+v", code, placed)
	}
	if code := placeIn(f.writer, header.ID, handlers, nil); code != 409 {
		t.Fatalf("placing in a second section: %d", code)
	}
	var overview placement
	if code := f.writer.do("PUT", fmt.Sprintf("/api/media/%d/placement", header.ID), map[string]any{"place": "overview"}, &overview); code != 200 || overview != (placement{"overview", 1}) {
		t.Fatalf("placing in the Overview as well: %d %+v", code, overview)
	}
	if p := f.placements(f.reader)[header.ID]; p.Placement == nil || *p.Placement != (placement{"overview", 1}) || p.SectionPlacement == nil || *p.SectionPlacement != (sectionPlacement{schema, 1}) {
		t.Fatalf("a reader's view of both placements: %+v %+v", p.Placement, p.SectionPlacement)
	}

	if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d/placement", header.ID), nil, nil); code != 204 {
		t.Fatalf("an Overview removal: %d", code)
	}
	if p := f.placements(f.reader)[header.ID]; p.Placement != nil || p.SectionPlacement == nil || p.SectionPlacement.SectionID != schema {
		t.Fatalf("a removal from the Overview, as existing clients send it, touched the section placement: %+v %+v", p.Placement, p.SectionPlacement)
	}
	for _, bad := range []string{"", "?sectionId=-1", "?sectionId=x"} {
		if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d/section-placement%s", header.ID, bad), nil, nil); code != 400 {
			t.Fatalf("a removal with %s: %d", bad, code)
		}
	}
	if code := unplaceFrom(f.reader, header.ID, schema); code != 403 {
		t.Fatalf("a reader removed section evidence: %d", code)
	}

	f.writeWalkthrough(f.base, sectionSpec{ID: handlers, Title: "Handlers", Hunks: hunks[:1]}, sectionSpec{ID: schema, Title: "Schema, renamed", Body: "Rewritten", Hunks: hunks[1:]})
	if p := f.placements(f.reader)[header.ID].SectionPlacement; p == nil || *p != (sectionPlacement{schema, 1}) {
		t.Fatalf("editing and reordering the sections moved the comparison out of its section: %+v", p)
	}

	recreated := f.writeWalkthrough(f.base, sectionSpec{ID: handlers, Title: "Handlers", Hunks: hunks[:1]}, sectionSpec{Title: "Schema, renamed", Body: "Rewritten", Hunks: hunks[1:]})
	if recreated[1].ID == schema {
		t.Fatalf("a recreated section reused the removed section's id %d", schema)
	}
	after := f.placements(f.reader)
	if p := after[header.ID].SectionPlacement; p == nil || *p != (sectionPlacement{0, 1}) {
		t.Fatalf("a comparison whose section was removed: %+v, want a section placement with no section", p)
	}
	if p := after[footer.ID].SectionPlacement; p == nil || p.SectionID != 0 {
		t.Fatalf("the second comparison of the removed section: %+v", p)
	}
	if code := placeIn(f.writer, header.ID, schema, nil); code != 409 {
		t.Fatalf("placement in the removed section: %d", code)
	}
	fresh := recreated[1].ID
	placed = sectionPlacement{}
	if code := placeIn(f.writer, header.ID, fresh, &placed); code != 200 || placed != (sectionPlacement{fresh, 1}) {
		t.Fatalf("placing it again after its section was removed: %d %+v", code, placed)
	}
	if code := unplaceFrom(f.writer, header.ID, schema); code != 409 {
		t.Fatalf("a removal from the section another writer saw before the comparison was placed again: %d", code)
	}
	if code := unplaceFrom(f.writer, header.ID, 0); code != 409 {
		t.Fatalf("clearing the removed-section state after another writer placed it again: %d", code)
	}
	if p := f.placements(f.reader)[header.ID].SectionPlacement; p == nil || *p != (sectionPlacement{fresh, 1}) {
		t.Fatalf("stale removals took the comparison out of the section it was placed in again: %+v", p)
	}

	var proposal proposalResult
	if code := f.writer.do("POST", f.base+"/walkthrough/proposals", map[string]any{"sections": []sectionSpec{{Title: "Everything", Hunks: hunks}}}, &proposal); code != 201 {
		t.Fatalf("propose: %d", code)
	}
	if code := f.writer.do("POST", fmt.Sprintf("%s/walkthrough/proposals/%d/accept", f.base, proposal.Proposal.ID), nil, nil); code != 200 {
		t.Fatalf("accept: %d", code)
	}
	if p := f.placements(f.reader)[header.ID].SectionPlacement; p == nil || *p != (sectionPlacement{0, 1}) {
		t.Fatalf("after an accepted proposal replaced the sections: %+v", p)
	}

	var current walkthrough.Walkthrough
	f.writer.do("GET", f.base+"/walkthrough", nil, &current)
	if code := placeIn(f.writer, header.ID, current.Sections[0].ID, nil); code != 200 {
		t.Fatalf("placing it in the accepted walkthrough: %d", code)
	}
	f.writeWalkthrough(f.base)
	if p := f.placements(f.reader)[header.ID].SectionPlacement; p == nil || *p != (sectionPlacement{0, 1}) {
		t.Fatalf("after returning to the automatic walkthrough: %+v", p)
	}

	if code := unplaceFrom(f.writer, header.ID, 0); code != 204 {
		t.Fatalf("clearing a placement whose section was removed: %d", code)
	}
	if code := unplaceFrom(f.writer, header.ID, 0); code != 204 {
		t.Fatalf("clearing it again: %d", code)
	}
	if p := f.placements(f.reader)[header.ID].SectionPlacement; p != nil {
		t.Fatalf("cleared placement still listed: %+v", p)
	}
	if p := f.placements(f.reader)[footer.ID].SectionPlacement; p == nil {
		t.Fatal("clearing one comparison's section placement cleared another's")
	}
}

type sectionPlacedDiagram struct {
	ID               int64             `json:"id"`
	Stale            bool              `json:"stale"`
	StaleFiles       []string          `json:"staleFiles"`
	Placement        *placement        `json:"placement"`
	SectionPlacement *sectionPlacement `json:"sectionPlacement"`
}

func (f *placementFixture) sectionDiagrams(c client) map[int64]sectionPlacedDiagram {
	f.t.Helper()
	var ms []sectionPlacedDiagram
	if code := c.do("GET", f.base+"/media", nil, &ms); code != 200 {
		f.t.Fatalf("list media: %d", code)
	}
	out := map[int64]sectionPlacedDiagram{}
	for _, m := range ms {
		out[m.ID] = m
	}
	return out
}

func TestSectionPlacementOfDiagrams(t *testing.T) {
	f := newPlacementFixture(t)
	hunks := f.hunkIDs()
	secs := f.writeWalkthrough(f.base, sectionSpec{Title: "Schema", Hunks: hunks[:1]}, sectionSpec{Title: "Handlers", Hunks: hunks[1:]})
	schema, handlers := secs[0].ID, secs[1].ID
	flow := f.diagram(f.writer, "Request flow", step("Entry", "a.go"), step("New file", "bé.go", 1))
	idle := f.diagram(f.writer, "Not placed", step("Entry", "a.go"))
	shot := f.comparison(f.writer, f.c2, "Header")

	if code := placeIn(f.reader, flow.ID, schema, nil); code != 403 {
		t.Fatalf("a reader placed a diagram in a section: %d", code)
	}
	if code := placeIn(f.outsider, flow.ID, schema, nil); code != 404 {
		t.Fatalf("an outsider placed a diagram in a section: %d", code)
	}
	var report int64
	f.srv.DB.QueryRow(`INSERT INTO media(pr_id, kind, title, status) VALUES(?, 'html', 'Report', 'ready') RETURNING id`, f.pr.ID).Scan(&report)
	if code := placeIn(f.writer, report, schema, nil); code != 422 {
		t.Fatalf("an HTML report was placed in a section: %d", code)
	}
	if m := f.sectionDiagrams(f.reader); m[flow.ID].SectionPlacement != nil || m[report].SectionPlacement != nil {
		t.Fatalf("a refused placement was stored: %+v %+v", m[flow.ID], m[report])
	}

	var placed sectionPlacement
	if code := placeIn(f.writer, shot.ID, schema, &placed); code != 200 || placed != (sectionPlacement{schema, 1}) {
		t.Fatalf("place the comparison: %d %+v", code, placed)
	}
	if code := placeIn(f.writer, flow.ID, schema, &placed); code != 200 || placed != (sectionPlacement{schema, 2}) {
		t.Fatalf("place the diagram beside the comparison: %d %+v", code, placed)
	}
	if code := placeIn(f.writer, flow.ID, schema, &placed); code != 200 || placed != (sectionPlacement{schema, 2}) {
		t.Fatalf("placing the diagram again moved it: %d %+v", code, placed)
	}
	if code := placeIn(f.writer, flow.ID, handlers, nil); code != 409 {
		t.Fatalf("placing the diagram in a second section: %d", code)
	}
	if code := place(f.writer, flow.ID, nil); code != 200 {
		t.Fatalf("placing the diagram in the Overview as well: %d", code)
	}
	seen := f.sectionDiagrams(f.reader)
	if p := seen[flow.ID]; p.SectionPlacement == nil || *p.SectionPlacement != (sectionPlacement{schema, 2}) || p.Placement == nil || seen[idle.ID].SectionPlacement != nil || p.Stale {
		t.Fatalf("a reader's view of the placed diagram: %+v, idle %+v", p, seen[idle.ID])
	}
	before := f.rawListed(f.reader)[idle.ID]
	listedFlow := f.rawListed(f.reader)[flow.ID]
	_, inOverview := listedFlow["placement"]
	_, inSection := listedFlow["sectionPlacement"]
	if !inOverview || !inSection || len(listedFlow) != len(before)+2 {
		t.Fatalf("a placed diagram gained more than its placements: %v against %v", listedFlow, before)
	}

	if code := f.writer.do("PATCH", fmt.Sprintf("/api/media/%d", flow.ID), map[string]any{"steps": []map[string]any{step("Only", "bé.go")}}, nil); code != 200 {
		t.Fatalf("edit the placed diagram: %d", code)
	}
	f.writeWalkthrough(f.base, sectionSpec{ID: handlers, Title: "Handlers", Hunks: hunks[:1]}, sectionSpec{ID: schema, Title: "Schema, renamed", Hunks: hunks[1:]})
	if p := f.sectionDiagrams(f.reader)[flow.ID].SectionPlacement; p == nil || *p != (sectionPlacement{schema, 2}) {
		t.Fatalf("editing the diagram and renaming and reordering its section moved it: %+v", p)
	}

	f.push("bé.go", "package a\n\nvar moved = 1\n")
	after := f.sectionDiagrams(f.reader)[flow.ID]
	if !after.Stale || len(after.StaleFiles) != 1 || after.StaleFiles[0] != "bé.go" || after.SectionPlacement == nil || after.SectionPlacement.SectionID != schema {
		t.Fatalf("the diagram placed in a section was not marked stale for the step file that changed: %+v", after)
	}

	hunks = f.hunkIDs()
	recreated := f.writeWalkthrough(f.base, sectionSpec{ID: handlers, Title: "Handlers", Hunks: hunks[:1]}, sectionSpec{Title: "Schema, renamed", Hunks: hunks[1:]})
	if p := f.sectionDiagrams(f.reader)[flow.ID].SectionPlacement; p == nil || *p != (sectionPlacement{0, 2}) {
		t.Fatalf("a diagram whose section was removed: %+v, want a section placement with no section", p)
	}
	if code := placeIn(f.writer, flow.ID, schema, nil); code != 409 {
		t.Fatalf("placing the diagram in the removed section: %d", code)
	}
	fresh := recreated[1].ID
	if code := placeIn(f.writer, flow.ID, fresh, &placed); code != 200 || placed != (sectionPlacement{fresh, 1}) {
		t.Fatalf("placing the diagram again after its section was removed: %d %+v", code, placed)
	}
	if code := unplaceFrom(f.reader, flow.ID, fresh); code != 403 {
		t.Fatalf("a reader removed a diagram from its section: %d", code)
	}
	if code := unplaceFrom(f.writer, flow.ID, schema); code != 409 {
		t.Fatalf("a removal from the section seen before the diagram was placed again: %d", code)
	}
	if code := unplaceFrom(f.writer, flow.ID, fresh); code != 204 {
		t.Fatalf("remove the diagram from its section: %d", code)
	}
	if p := f.sectionDiagrams(f.reader)[flow.ID]; p.SectionPlacement != nil || p.Placement == nil {
		t.Fatalf("removing the diagram from its section: %+v", p)
	}

	if code := placeIn(f.writer, flow.ID, fresh, nil); code != 200 {
		t.Fatalf("placing it back: %d", code)
	}
	if code := f.writer.do("DELETE", fmt.Sprintf("/api/media/%d", flow.ID), nil, nil); code != 204 {
		t.Fatalf("delete the diagram: %d", code)
	}
	var rows int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM media_section_placements WHERE media_id=?`, flow.ID).Scan(&rows)
	if rows != 0 {
		t.Fatal("deleting a diagram left its section placement")
	}
}
