package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestChangedFilesNamesPathsExactlyAsCommitted(t *testing.T) {
	src := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", src}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	names := []string{"café_test.go", "two words.go", " leading space.go", "plain.go", "untouched.go"}
	git("init", "-q", "-b", "main")
	for _, n := range names {
		os.WriteFile(filepath.Join(src, n), []byte("package a\n"), 0o644)
	}
	git("add", "-A")
	git("commit", "-qm", "first")
	from := git("rev-parse", "HEAD")
	for _, n := range names[:4] {
		os.WriteFile(filepath.Join(src, n), []byte("package a\n\nvar changed = true\n"), 0o644)
	}
	git("commit", "-qam", "second")
	to := git("rev-parse", "HEAD")

	ctx := context.Background()
	m, err := Open(t.TempDir(), "m", src)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Fetch(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, err := m.ChangedFiles(ctx, from, to)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := slices.Clone(names[:4])
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("changed files = %q, want %q", got, want)
	}
}
