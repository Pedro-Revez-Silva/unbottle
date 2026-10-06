package walkthrough

import (
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

func parse(t *testing.T, files ...string) *diff.Diff {
	var b strings.Builder
	for _, f := range files {
		b.WriteString("diff --git a/" + f + " b/" + f + "\n--- a/" + f + "\n+++ b/" + f + "\n@@ -1 +1 @@\n-a " + f + "\n+b " + f + "\n")
	}
	d, err := diff.Parse(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestAutoOrder(t *testing.T) {
	d := parse(t, "web/src/App.tsx", "server/api/handler_test.go", "db/migrations/001.sql", "internal/service/core.go", "go.sum", "server/api/handler.go", "README.md")
	var got []string
	for _, s := range Auto(d) {
		got = append(got, s.Key)
	}
	want := "auto:schema auto:core auto:api auto:ui auto:tests auto:docs auto:generated"
	if strings.Join(got, " ") != want {
		t.Fatalf("order = %v\nwant    %s", got, want)
	}
}

func TestCoverageRule(t *testing.T) {
	d := parse(t, "a.go", "b.go", "c.go")
	ha := d.Files[0].Hunks[0].ID
	w := Build(d, []Authored{{ID: 1, Title: "Start here", HunkIDs: []string{ha, "deadbeef"}}})
	if w.Mode != "authored" || w.Orphaned != 1 {
		t.Fatalf("mode/orphaned: %s %d", w.Mode, w.Orphaned)
	}
	if len(w.Sections) != 2 || w.Sections[1].Key != "auto:unassigned" || len(w.Sections[1].Hunks) != 2 {
		t.Fatalf("unassigned hunks not surfaced: %+v", w.Sections)
	}
	total := 0
	for _, s := range w.Sections {
		total += len(s.Hunks)
	}
	if total != 3 {
		t.Fatalf("every hunk must appear exactly once, got %d", total)
	}
}

func TestRewrittenHunkStaysInSection(t *testing.T) {
	d := parse(t, "a.go", "b.go")
	w := Build(d, []Authored{{ID: 1, Title: "A", HunkIDs: []string{"old-a-hunk"}, Files: []string{"a.go"}}})
	if w.Orphaned != 1 || w.Remapped != 1 {
		t.Fatalf("orphaned=%d remapped=%d", w.Orphaned, w.Remapped)
	}
	if len(w.Sections[0].Hunks) != 1 || w.Sections[0].Hunks[0].File != "a.go" {
		t.Fatalf("rewritten hunk did not follow its section: %+v", w.Sections[0])
	}
}
