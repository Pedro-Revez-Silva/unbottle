package diff

import (
	"fmt"
	"strings"
	"testing"
)

// hunk renders one hunk body; every line already carries its ' ', '+' or '-' prefix.
func hunk(oldStart, newStart int, lines ...string) string {
	o, n := 0, 0
	for _, l := range lines {
		switch l[0] {
		case '-':
			o++
		case '+':
			n++
		default:
			o++
			n++
		}
	}
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@\n%s\n", oldStart, o, newStart, n, strings.Join(lines, "\n"))
}

func file(path string, hunks ...string) string {
	return fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n%s", path, path, path, path, strings.Join(hunks, ""))
}

func prefix(p string, lines ...string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = p + l
	}
	return out
}

var block = []string{
	"func Sum(xs []int) int {",
	"	total := 0",
	"	for _, x := range xs {",
	"		total += x",
	"	}",
	"	return total",
	"}",
}

func parseMoves(t *testing.T, in string) *Diff {
	t.Helper()
	d, err := Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func movedLines(h *Hunk, kind string) (n int, id int32) {
	for _, l := range h.Lines {
		if l.Kind == kind && l.Move != 0 {
			n++
			id = l.Move
		}
	}
	return
}

func TestMoveAcrossFiles(t *testing.T) {
	in := file("a.go", hunk(10, 10, append(append([]string{" ctx"}, prefix("-", block...)...), " end")...)) +
		file("b.go", hunk(1, 1, append([]string{" package b", "+"}, prefix("+", block...)...)...))
	d := parseMoves(t, in)
	if len(d.Moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(d.Moves))
	}
	m := d.Moves[0]
	if !m.Exact || m.Reindent || m.From.Path != "a.go" || m.To.Path != "b.go" || m.From.Start != 11 || m.From.End != 17 || m.To.Start != 3 || m.To.End != 9 {
		t.Fatalf("move = %+v", m)
	}
	a, b := d.Files[0].Hunks[0], d.Files[1].Hunks[0]
	if n, id := movedLines(a, "-"); n != 7 || id != int32(m.ID) {
		t.Errorf("deleted lines marked = %d (id %d)", n, id)
	}
	if n, _ := movedLines(b, "+"); n != 7 {
		t.Errorf("added lines marked = %d", n)
	}
	if b.Lines[1].Move != 0 {
		t.Error("blank line before the block should not be part of the move")
	}
	if len(a.Moves) != 1 || a.Moves[0].Dir != "to" || a.Moves[0].Path != "b.go" || a.Moves[0].Line != 3 || a.Moves[0].Hunk != b.ID {
		t.Errorf("source ref = %+v", a.Moves)
	}
	if len(b.Moves) != 1 || b.Moves[0].Dir != "from" || b.Moves[0].Path != "a.go" || b.Moves[0].Line != 11 || b.Moves[0].Start != 3 || b.Moves[0].End != 9 {
		t.Errorf("destination ref = %+v", b.Moves)
	}
}

func TestMoveWithinFile(t *testing.T) {
	in := file("a.go",
		hunk(5, 5, append(append([]string{" a"}, prefix("-", block...)...), " b")...),
		hunk(40, 33, append(append([]string{" c"}, prefix("+", block...)...), " d")...),
	)
	d := parseMoves(t, in)
	if len(d.Moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(d.Moves))
	}
	m := d.Moves[0]
	if m.From.Path != "a.go" || m.To.Path != "a.go" || m.From.Hunk == m.To.Hunk || m.To.Start != 34 || !m.Exact {
		t.Fatalf("move = %+v", m)
	}
}

func TestModifiedMove(t *testing.T) {
	moved := append([]string{}, block...)
	moved[3] = "		total += x * 2"
	in := file("a.go", hunk(1, 1, prefix("-", block...)...)) +
		file("b.go", hunk(1, 1, prefix("+", moved...)...))
	d := parseMoves(t, in)
	if len(d.Moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(d.Moves))
	}
	m := d.Moves[0]
	if m.Exact || m.Matched != 6 || m.To.Start != 1 || m.To.End != 7 || m.From.End != 7 {
		t.Fatalf("move = %+v", m)
	}
	if n, _ := movedLines(d.Files[1].Hunks[0], "+"); n != 6 || d.Files[1].Hunks[0].Lines[3].Move != 0 {
		t.Errorf("only matching lines should be marked, got %d", n)
	}

	// An inserted line is bridged as well.
	inserted := append(append(append([]string{}, block[:4]...), "		log(x)"), block[4:]...)
	d = parseMoves(t, file("a.go", hunk(1, 1, prefix("-", block...)...))+file("b.go", hunk(1, 1, prefix("+", inserted...)...)))
	if len(d.Moves) != 1 || d.Moves[0].Exact || d.Moves[0].Matched != 7 || d.Moves[0].To.End != 8 {
		t.Fatalf("move with insertion = %+v", d.Moves)
	}

	// Below ~80% similarity it's a rewrite, not a move.
	rewritten := append([]string{}, block...)
	rewritten[1], rewritten[3], rewritten[5] = "	acc := 0", "		acc += x", "	return acc"
	d = parseMoves(t, file("a.go", hunk(1, 1, prefix("-", block...)...))+file("b.go", hunk(1, 1, prefix("+", rewritten...)...)))
	if len(d.Moves) != 0 {
		t.Fatalf("rewrite detected as move: %+v", d.Moves[0])
	}
}

func TestShortRunsNotMoves(t *testing.T) {
	two := []string{"x := compute(a, b)", "y := compute(b, a)"}
	in := file("a.go", hunk(1, 1, prefix("-", two...)...)) + file("b.go", hunk(1, 1, prefix("+", two...)...))
	if d := parseMoves(t, in); len(d.Moves) != 0 {
		t.Fatalf("2-line run flagged as move: %+v", d.Moves[0])
	}
	// Three lines of punctuation aren't a meaningful move either.
	braces := []string{"}", ")", "}"}
	in = file("a.go", hunk(1, 1, prefix("-", braces...)...)) + file("b.go", hunk(1, 1, prefix("+", braces...)...))
	if d := parseMoves(t, in); len(d.Moves) != 0 {
		t.Fatalf("braces flagged as move")
	}
}

func TestReindentIsMove(t *testing.T) {
	indented := make([]string, len(block))
	for i, l := range block {
		indented[i] = "\t" + l + "  "
	}
	in := file("a.go", hunk(1, 1, append(prefix("-", block...), append([]string{"+if ok {"}, append(prefix("+", indented...), "+}")...)...)...))
	d := parseMoves(t, in)
	if len(d.Moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(d.Moves))
	}
	if m := d.Moves[0]; !m.Exact || !m.Reindent || m.To.Start != 2 || m.To.End != 8 {
		t.Fatalf("move = %+v", m)
	}
}

func TestLongestMoveWins(t *testing.T) {
	// The first three lines of the block also appear elsewhere; the full block must
	// still match as one move and the extra copy must stay unmatched.
	in := file("a.go", hunk(1, 1, prefix("-", block...)...)) +
		file("b.go", hunk(1, 1, prefix("+", block[:3]...)...)) +
		file("c.go", hunk(1, 1, prefix("+", block...)...))
	d := parseMoves(t, in)
	if len(d.Moves) != 1 || d.Moves[0].To.Path != "c.go" || d.Moves[0].Matched != 7 {
		t.Fatalf("moves = %+v", d.Moves)
	}
	if n, _ := movedLines(d.Files[1].Hunks[0], "+"); n != 0 {
		t.Errorf("shorter copy claimed %d lines", n)
	}
}

func TestGeneratedFilesIgnoredForMoves(t *testing.T) {
	in := file("a.go", hunk(1, 1, prefix("-", block...)...)) + file("vendor/x/a.go", hunk(1, 1, prefix("+", block...)...))
	if d := parseMoves(t, in); len(d.Moves) != 0 {
		t.Fatal("move into a generated file detected")
	}
}

func BenchmarkParseMoves(b *testing.B) {
	// Half the files move their body to another file; the rest are ordinary edits.
	var sb strings.Builder
	for f := 0; f < 1000; f++ {
		fmt.Fprintf(&sb, "diff --git a/f%d.go b/f%d.go\n--- a/f%d.go\n+++ b/f%d.go\n@@ -1,50 +1,50 @@\n", f, f, f, f)
		src := f
		if f%2 == 1 {
			src = f - 1
		}
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&sb, "-old line %d in file %d\n+old line %d in file %d\n", i, f, i, src)
		}
	}
	in := sb.String()
	b.SetBytes(int64(len(in)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Parse(strings.NewReader(in)); err != nil {
			b.Fatal(err)
		}
	}
}

func TestStrayLinesDontMergeMoves(t *testing.T) {
	// Sum moves unchanged; Max is rewritten in place (only its signature survives) and the
	// old body reappears as Max2. Closing braces shared by all three must not glue the
	// blocks together into one loose "edited" move.
	max := []string{"func Max(xs []int) int {", "	m := xs[0]", "	for _, x := range xs {", "		if x > m {", "			m = x", "		}", "	}", "	return m", "}"}
	edited := []string{"func Max(xs []int) int {", "	best := xs[0]", "	for _, x := range xs {", "		if x > best {", "			best = x", "		}", "	}", "	return best", "}"}
	max2 := append([]string{"func Max2(xs []int) int {"}, max[1:]...)
	var del, add []string
	del = append(append(append(del, block...), ""), max...)
	add = append(append(append(append(append(add, block...), ""), edited...), ""), max2...)
	in := file("a.go", hunk(5, 5, prefix("-", del...)...)) + file("b.go", hunk(3, 3, prefix("+", add...)...))
	d := parseMoves(t, in)
	if len(d.Moves) != 2 {
		t.Fatalf("moves = %d, want 2", len(d.Moves))
	}
	if m := d.Moves[0]; !m.Exact || m.From.Start != 5 || m.From.End != 13 || m.To.Start != 3 || m.To.End != 11 {
		t.Errorf("Sum move = %+v", m)
	}
	if m := d.Moves[1]; !m.Exact || m.From.Start != 14 || m.From.End != 21 || m.To.Start != 22 || m.To.End != 29 {
		t.Errorf("Max move = %+v", m)
	}
}
