package gitx

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type trace2Event struct {
	Event string   `json:"event"`
	Argv  []string `json:"argv"`
}

func trace2Events(t *testing.T, file string) []trace2Event {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var evs []trace2Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var ev trace2Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			evs = append(evs, ev)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return evs
}

func runsIn(argv []string, dir string) bool {
	i := slices.Index(argv, "-C")
	return i >= 0 && i+1 < len(argv) && argv[i+1] == dir
}

func hasSetting(argv []string, setting string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-c" && argv[i+1] == setting {
			return true
		}
	}
	return false
}

func TestMirrorGitCommandsStartNoBackgroundMaintenance(t *testing.T) {
	src := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "-q", "--allow-empty", "-m", "first"}, {"commit", "-q", "--allow-empty", "-m", "second"}} {
		cmd := exec.Command("git", append([]string{"-C", src, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	events := filepath.Join(t.TempDir(), "trace2.jsonl")
	t.Setenv("GIT_TRACE2_EVENT", events)
	ctx := context.Background()
	m, err := Open(t.TempDir(), "m", src)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Fetch(ctx, nil); err != nil {
		t.Fatal(err)
	}
	head, err := m.ResolveRef(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := m.SafeCmd(ctx, []string{"GIT_TRACE2_EVENT=" + events}, "cat-file", "-t", head).CombinedOutput(); err != nil {
		t.Fatalf("cat-file through the hardened wrapper: %v\n%s", err, out)
	}
	var commands []string
	for _, ev := range trace2Events(t, events) {
		switch {
		case ev.Event == "start" && runsIn(ev.Argv, m.Dir):
			commands = append(commands, strings.Join(ev.Argv, " "))
			if !hasSetting(ev.Argv, "maintenance.auto=false") || !hasSetting(ev.Argv, "gc.auto=0") {
				t.Errorf("a mirror command runs with background maintenance allowed: %q", ev.Argv)
			}
		case ev.Event == "child_start" && (slices.Contains(ev.Argv, "maintenance") || slices.Contains(ev.Argv, "gc")):
			t.Errorf("a mirror command started background upkeep: %q", ev.Argv)
		}
	}
	for _, want := range []string{" init ", " remote ", " config ", " fetch ", " rev-parse ", " cat-file "} {
		if !slices.ContainsFunc(commands, func(c string) bool { return strings.Contains(c, want) }) {
			t.Errorf("no mirror command with %q was traced; traced: %q", strings.TrimSpace(want), commands)
		}
	}
}
