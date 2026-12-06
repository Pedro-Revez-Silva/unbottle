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

func TestObjectsNamesEachSpecInOrder(t *testing.T) {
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
	git("init", "-q", "-b", "main")
	os.MkdirAll(filepath.Join(src, "dir"), 0o755)
	os.WriteFile(filepath.Join(src, "dir", "two words.go"), []byte("package a\n"), 0o644)
	git("add", "-A")
	git("commit", "-qm", "first")
	head := git("rev-parse", "HEAD")
	blob := git("rev-parse", "HEAD:dir/two words.go")
	tree := git("rev-parse", "HEAD:dir")

	ctx := context.Background()
	m, err := Open(t.TempDir(), "m", src)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Fetch(ctx, nil); err != nil {
		t.Fatal(err)
	}
	absent := strings.Repeat("e", 40)
	got, err := m.Objects(ctx, []string{head, head + ":dir/two words.go", head + ":dir", head + ":gone.go", absent, absent + ":dir/two words.go"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Object{{head, "commit"}, {blob, "blob"}, {tree, "tree"}, {}, {}, {}}
	if !slices.Equal(got, want) {
		t.Fatalf("objects = %+v, want %+v", got, want)
	}
	if got, err := m.Objects(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no specs: %+v %v", got, err)
	}
	if _, err := m.Objects(ctx, []string{head + ":a\nb"}); err == nil {
		t.Fatal("a spec spanning two lines was sent to git")
	}
}
