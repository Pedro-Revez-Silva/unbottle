package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiffNumstat(t *testing.T) {
	src := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", src, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) string {
		t.Helper()
		git("add", "-A")
		git("commit", "-qm", msg)
		return git("rev-parse", "HEAD")
	}
	lines := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"
	git("init", "-q", "-b", "main")
	write("text.txt", lines)
	write("moved.txt", lines+"nine\n")
	write("pixel.bin", "a\x00b")
	start := commit("start")
	write("text.txt", strings.Replace(lines, "two\n", "deux\ndeux et demi\n", 1))
	write("added.txt", "x\ny\n")
	text := commit("text")
	write("pixel.bin", "a\x00c\x00d")
	binary := commit("binary")
	git("mv", "moved.txt", "renamed.txt")
	pure := commit("pure rename")
	git("mv", "renamed.txt", "tab\there and\nnewline.txt")
	write("tab\there and\nnewline.txt", lines+"neuf\n")
	edited := commit("rename and edit")
	git("rm", "-q", "added.txt")
	deleted := commit("delete")

	ctx := context.Background()
	m, err := Open(t.TempDir(), "m", src)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Fetch(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, from, to    string
		files, adds, dels int
	}{
		{"text edits", start, text, 2, 4, 1},
		{"binary file", text, binary, 1, 0, 0},
		{"pure rename", binary, pure, 1, 0, 0},
		{"renamed and edited, with a tab and a newline in its name", pure, edited, 1, 1, 1},
		{"deleted file", edited, deleted, 1, 0, 2},
		{"all of it", start, deleted, 3, 3, 2},
		{"no difference", start, start, 0, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			files, adds, dels, err := m.DiffNumstat(ctx, c.from, c.to)
			if err != nil || files != c.files || adds != c.adds || dels != c.dels {
				t.Fatalf("got %d files +%d -%d (%v), want %d files +%d -%d", files, adds, dels, err, c.files, c.adds, c.dels)
			}
		})
	}
	if _, _, _, err := m.DiffNumstat(ctx, start, strings.Repeat("0", 39)+"1"); err == nil {
		t.Fatal("counted a diff to a commit that does not exist")
	}
}

func TestParseNumstatRejectsWhatItCannotCount(t *testing.T) {
	for _, in := range []string{"1\t2", "x\t2\ta\x00", "1\ty\ta\x00", "1\t2\t\x00old\x00"} {
		if files, adds, dels, err := parseNumstat([]byte(in)); err == nil || files != 0 || adds != 0 || dels != 0 {
			t.Fatalf("%q: %d files +%d -%d, %v", in, files, adds, dels, err)
		}
	}
}
