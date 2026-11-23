package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func readingForAWrite() bool {
	pc := make([]uintptr, 32)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ").buildSave") || strings.HasSuffix(f.Function, ").resolveSync") {
			return true
		}
		if !more {
			return false
		}
	}
}

func rewriteDuringPayloadRead(t *testing.T, path, rel, content string) *readInterference {
	t.Helper()
	ri := &readInterference{}
	hook := func(stage, p string) {
		if stage != "first chunk" || p != rel || !readingForAWrite() {
			return
		}
		ri.mu.Lock()
		defer ri.mu.Unlock()
		if !ri.done {
			ri.done = true
			ri.err = os.WriteFile(path, []byte(content), 0o644)
		}
	}
	chReadHook.Store(&hook)
	t.Cleanup(func() { chReadHook.Store(nil) })
	return ri
}

func TestChangeSaveRefusesAFileRewrittenDuringItsReadAndSendsNothing(t *testing.T) {
	for _, c := range []struct {
		name, after string
	}{
		{"same size", strings.Repeat("b", 65536)},
		{"larger", strings.Repeat("b", 65537)},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCtEnv(t, ctSeed)
			id := e.create("Rewritten while saved")
			dir := filepath.Join(e.scratch, "torn")
			e.must("checkout", e.repo, id, dir)
			big := filepath.Join(dir, "docs/big.txt")
			writeTestFile(t, big, strings.Repeat("a", 65536))
			ri := rewriteDuringPayloadRead(t, big, "docs/big.txt", c.after)
			e.commandsInProcess()
			before := e.change(id)
			if err := chSaveCmd(context.Background(), []string{dir}); reasonOf(err) != "file_busy" || err.Error() != "docs/big.txt changed while being read; try again" {
				t.Fatalf("a save of a file rewritten while it was read: %v, want file_busy", err)
			}
			ri.check(t)
			if after := e.change(id); after.Head != before.Head || after.Saves != before.Saves {
				t.Fatalf("the refused save reached the change: head %s -> %s, saves %d -> %d", before.Head, after.Head, before.Saves, after.Saves)
			}
		})
	}
}

func TestChangeSaveRefusesAFileReplacedBetweenItsTwoReads(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Replaced while saved")
	dir := filepath.Join(e.scratch, "replaced")
	e.must("checkout", e.repo, id, dir)
	doc := filepath.Join(dir, "docs/same.txt")
	writeTestFile(t, doc, "the same bytes either way\n")
	ri := onFirstRead(t, "between reads", "docs/same.txt", func() error {
		if err := os.WriteFile(doc+".next", []byte("the same bytes either way\n"), 0o644); err != nil {
			return err
		}
		return os.Rename(doc+".next", doc)
	})
	e.commandsInProcess()
	before := e.change(id)
	if err := chSaveCmd(context.Background(), []string{dir}); reasonOf(err) != "file_busy" {
		t.Fatalf("a save of a file replaced between its reads: %v, want file_busy", err)
	}
	ri.check(t)
	if after := e.change(id); after.Head != before.Head || after.Saves != before.Saves {
		t.Fatalf("the refused save reached the change: head %s -> %s, saves %d -> %d", before.Head, after.Head, before.Saves, after.Saves)
	}
}

func TestChangeSaveSendsAFileWrittenJustBefore(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Written and saved at once")
	dir := filepath.Join(e.scratch, "at-once")
	e.must("checkout", e.repo, id, dir)
	e.commandsInProcess()
	content := strings.Repeat("written a moment ago\n", 4000)
	writeTestFile(t, filepath.Join(dir, "docs/fresh.txt"), content)
	if err := chSaveCmd(context.Background(), []string{dir}); err != nil {
		t.Fatalf("a save right after the write: %v", err)
	}
	if got := e.must("cat", e.repo, id, "docs/fresh.txt"); got != content {
		t.Fatalf("the change holds %d bytes, want the %d written", len(got), len(content))
	}
}

func TestChangeSyncRefusesAResolutionRewrittenDuringItsReadAndSendsNothing(t *testing.T) {
	e, id, dir := conflictFixture(t, nil)
	e.must("sync", dir)
	app := filepath.Join(dir, "src/app.go")
	writeTestFile(t, app, strings.Repeat("a", 4096))
	ri := rewriteDuringPayloadRead(t, app, "src/app.go", strings.Repeat("b", 4096))
	e.commandsInProcess()
	before := e.change(id)
	if err := chSyncCmd(context.Background(), []string{dir}); reasonOf(err) != "file_busy" || err.Error() != "src/app.go changed while being read; try again" {
		t.Fatalf("a sync of a resolution rewritten while it was read: %v, want file_busy", err)
	}
	ri.check(t)
	if after := e.change(id); after.Head != before.Head || after.Saves != before.Saves {
		t.Fatalf("the refused sync reached the change: head %s -> %s, saves %d -> %d", before.Head, after.Head, before.Saves, after.Saves)
	}
}

func TestChangeWatchSavesAFileRewrittenDuringItsReadOnceItIsWhole(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id := e.create("Rewritten while watched")
	dir := filepath.Join(e.scratch, "torn-watch")
	e.must("checkout", e.repo, id, dir)
	big := filepath.Join(dir, "docs/big.txt")
	writeTestFile(t, big, strings.Repeat("a", 65536))
	final := strings.Repeat("b", 65536)
	ri := rewriteDuringPayloadRead(t, big, "docs/big.txt", final)
	w := startWatch(t, e.commandsInProcess(), dir)
	w.waitForSave(t)
	retried, saved := w.stopAndCount(t)
	ri.check(t)
	if len(retried) != 1 || retried[0]["reason"] != "file_busy" || len(saved) != 1 {
		t.Fatalf("%d retried errors and %d saves, want one busy file and one save:\n%s", len(retried), len(saved), w.out.String())
	}
	if got := e.must("cat", e.repo, id, "docs/big.txt"); got != final {
		t.Fatalf("the change holds a version of the file that was never whole on disk (%d bytes, %d of them b)", len(got), strings.Count(got, "b"))
	}
}
