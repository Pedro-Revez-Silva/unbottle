package diff

import (
	"fmt"
	"strings"
	"testing"
)

const sample = `diff --git a/a.go b/a.go
index 1111111..2222222 100644
--- a/a.go
+++ b/a.go
@@ -1,3 +1,4 @@ package a
 package a
-func A() {}
+func A() int { return 1 }
+func B() {}
 // end
diff --git a/old name.txt b/new name.txt
similarity 90%
rename from old name.txt
rename to new name.txt
index 3333333..4444444 100644
--- a/old name.txt
+++ b/new name.txt
@@ -1 +1 @@
-hello
+hello world
\ No newline at end of file
diff --git a/gone.txt b/gone.txt
deleted file mode 100644
index 5555555..0000000
--- a/gone.txt
+++ /dev/null
@@ -1,2 +0,0 @@
-x
-y
diff --git a/img.png b/img.png
new file mode 100644
index 0000000..6666666
Binary files /dev/null and b/img.png differ
diff --git a/package-lock.json b/package-lock.json
index 7777777..8888888 100644
--- a/package-lock.json
+++ b/package-lock.json
@@ -1 +1 @@
-{}
+{"a":1}
`

func TestParse(t *testing.T) {
	d, err := Parse(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 5 {
		t.Fatalf("files = %d, want 5", len(d.Files))
	}
	a := d.Files[0]
	if a.Path != "a.go" || a.Status != "modified" || a.Adds != 2 || a.Dels != 1 || len(a.Hunks) != 1 {
		t.Errorf("a.go parsed wrong: %+v", a)
	}
	h := a.Hunks[0]
	if h.Header != "package a" || h.Count != 5 {
		t.Errorf("hunk header/count: %q %d", h.Header, h.Count)
	}
	if l := h.Lines[2]; l.Kind != "+" || l.New != 2 || l.Old != 0 {
		t.Errorf("line numbering: %+v", l)
	}
	if l := h.Lines[4]; l.Kind != " " || l.Old != 3 || l.New != 4 {
		t.Errorf("context numbering: %+v", l)
	}
	r := d.Files[1]
	if r.Status != "renamed" || r.Path != "new name.txt" || r.OldPath != "old name.txt" {
		t.Errorf("rename: %+v", r)
	}
	if !r.Hunks[0].Lines[1].NoEOL {
		t.Errorf("no-EOL marker not attached")
	}
	if g := d.Files[2]; g.Status != "deleted" || g.Path != "gone.txt" || g.Dels != 2 {
		t.Errorf("delete: %+v", g)
	}
	if b := d.Files[3]; !b.Binary || b.Status != "added" || b.Path != "img.png" {
		t.Errorf("binary: %+v", b)
	}
	if !d.Files[4].Generated {
		t.Errorf("lockfile should be generated")
	}
	if d.Hunk(h.ID) != h {
		t.Errorf("hunk index lookup failed")
	}
}

func TestHunkIDStableAcrossShift(t *testing.T) {
	mk := func(start int) string {
		return fmt.Sprintf("diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -%d,2 +%d,2 @@\n ctx\n-old\n+new\n", start, start)
	}
	a, _ := Parse(strings.NewReader(mk(10)))
	b, _ := Parse(strings.NewReader(mk(50)))
	if a.Files[0].Hunks[0].ID != b.Files[0].Hunks[0].ID {
		t.Fatal("hunk ID changed when only line numbers moved")
	}
}

func TestDuplicateHunksGetUniqueIDs(t *testing.T) {
	in := "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1,1 +1,1 @@\n-a\n+b\n@@ -9,1 +9,1 @@\n-a\n+b\n"
	d, _ := Parse(strings.NewReader(in))
	if d.Files[0].Hunks[0].ID == d.Files[0].Hunks[1].ID {
		t.Fatal("identical hunks share an ID")
	}
}

func BenchmarkParseLarge(b *testing.B) {
	var sb strings.Builder
	for f := 0; f < 1000; f++ {
		fmt.Fprintf(&sb, "diff --git a/f%d.go b/f%d.go\n--- a/f%d.go\n+++ b/f%d.go\n@@ -1,50 +1,50 @@\n", f, f, f, f)
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&sb, "-old line %d in file %d\n+new line %d in file %d\n", i, f, i, f)
		}
	}
	in := sb.String()
	b.SetBytes(int64(len(in)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d, err := Parse(strings.NewReader(in))
		if err != nil || len(d.Files) != 1000 {
			b.Fatal(err)
		}
	}
}
