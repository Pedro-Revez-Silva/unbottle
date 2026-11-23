package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const finishedDraft = "# the draft the editor finished while it was being read\n"

type readInterference struct {
	mu   sync.Mutex
	done bool
	err  error
}

func onFirstRead(t *testing.T, stage, path string, interfere func() error) *readInterference {
	t.Helper()
	ri := &readInterference{}
	hook := func(s, p string) {
		if s != stage || p != path {
			return
		}
		ri.mu.Lock()
		defer ri.mu.Unlock()
		if !ri.done {
			ri.done = true
			ri.err = interfere()
		}
	}
	chReadHook.Store(&hook)
	t.Cleanup(func() { chReadHook.Store(nil) })
	return ri
}

func (ri *readInterference) check(t *testing.T) {
	t.Helper()
	ri.mu.Lock()
	defer ri.mu.Unlock()
	if !ri.done || ri.err != nil {
		t.Fatalf("the interference before the read finished: ran %v, %v", ri.done, ri.err)
	}
}

func (e *ctEnv) commandsInProcess() *safeBuffer {
	e.t.Helper()
	oldBase, oldJSON, oldOut := base, chJSON, chOut
	e.t.Cleanup(func() { base, chJSON, chOut = oldBase, oldJSON, oldOut })
	base = e.server
	e.t.Setenv("UNBOTTLE_TOKEN", "unbottle_synthetic_runtime_token")
	out := &safeBuffer{}
	chJSON, chOut = true, out
	return out
}

type inProcessWatch struct {
	out    *safeBuffer
	cancel context.CancelFunc
	exited chan error
	once   sync.Once
	err    error
}

func startWatch(t *testing.T, out *safeBuffer, dir string) *inProcessWatch {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := &inProcessWatch{out: out, cancel: cancel, exited: make(chan error, 1)}
	go func() {
		w.exited <- chWatchCmd(ctx, []string{dir, "-interval", "100ms", "-settle", "200ms", "-poll", "1s"})
	}()
	t.Cleanup(func() { w.stop() })
	return w
}

func (w *inProcessWatch) stop() error {
	w.once.Do(func() {
		w.cancel()
		w.err = <-w.exited
	})
	return w.err
}

func (w *inProcessWatch) events() []map[string]any {
	var evs []map[string]any
	for _, line := range strings.Split(w.out.String(), "\n") {
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) == nil {
			evs = append(evs, ev)
		}
	}
	return evs
}

func (w *inProcessWatch) waitForSave(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		for _, ev := range w.events() {
			if ev["event"] == "saved" {
				return
			}
		}
		select {
		case err := <-w.exited:
			w.once.Do(func() { w.err = err })
			t.Fatalf("watch exited before it saved: %v\n%s", err, w.out.String())
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("watch never saved:\n%s", w.out.String())
		}
	}
}

func (w *inProcessWatch) stopAndCount(t *testing.T) (retried []map[string]any, saved []map[string]any) {
	t.Helper()
	if err := w.stop(); err != nil {
		t.Fatalf("watch stopped with %v", err)
	}
	for _, ev := range w.events() {
		switch ev["event"] {
		case "error":
			if ev["retrying"] != true {
				t.Fatalf("watch reported an error it does not retry: %v", ev)
			}
			retried = append(retried, ev)
		case "saved":
			saved = append(saved, ev)
		}
	}
	return retried, saved
}

func (e *ctEnv) checkedOutWithDraft(title string) (string, string) {
	e.t.Helper()
	id := e.create(title)
	dir := filepath.Join(e.scratch, "edited")
	e.must("checkout", e.repo, id, dir)
	writeTestFile(e.t, filepath.Join(dir, "README.md"), "# first draft\n")
	return id, dir
}

func TestChangeSaveRefusesAFileThatChangedWhileItWasReadAndSendsNothing(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id, dir := e.checkedOutWithDraft("Edited while saved")
	readme := filepath.Join(dir, "README.md")
	ri := onFirstRead(t, "read", "README.md", func() error { return os.WriteFile(readme, []byte(finishedDraft), 0o644) })
	e.commandsInProcess()
	before := e.change(id)
	if err := chSaveCmd(context.Background(), []string{dir}); reasonOf(err) != "file_busy" || err.Error() != "README.md changed while being read; try again" {
		t.Fatalf("a save of a file that changed while it was read: %v, want file_busy", err)
	}
	ri.check(t)
	if after := e.change(id); after.Head != before.Head || after.Saves != before.Saves {
		t.Fatalf("the refused save reached the change: head %s -> %s, saves %d -> %d", before.Head, after.Head, before.Saves, after.Saves)
	}
}

func TestChangeWatchReadsAFileThatChangedWhileItWasReadAgainFromItsFirstRound(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id, dir := e.checkedOutWithDraft("Edited while watched")
	readme := filepath.Join(dir, "README.md")
	ri := onFirstRead(t, "read", "README.md", func() error { return os.WriteFile(readme, []byte(finishedDraft), 0o644) })
	w := startWatch(t, e.commandsInProcess(), dir)
	w.waitForSave(t)
	retried, saved := w.stopAndCount(t)
	ri.check(t)
	if len(retried) != 1 || retried[0]["reason"] != "file_busy" || len(saved) != 1 {
		t.Fatalf("%d retried errors and %d saves, want one busy file and one save:\n%s", len(retried), len(saved), w.out.String())
	}
	if got := e.must("cat", e.repo, id, "README.md"); got != finishedDraft {
		t.Fatalf("the change holds %q, want the finished file %q", got, finishedDraft)
	}
}

func TestChangeWatchKeepsGoingWhenAFileIsMovedAwayWhileItIsRead(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id, dir := e.checkedOutWithDraft("Moved while watched")
	readme := filepath.Join(dir, "README.md")
	ri := onFirstRead(t, "read", "README.md", func() error { return os.Rename(readme, filepath.Join(dir, "README.old.md")) })
	w := startWatch(t, e.commandsInProcess(), dir)
	w.waitForSave(t)
	retried, saved := w.stopAndCount(t)
	ri.check(t)
	if len(retried) != 1 || !strings.Contains(fmt.Sprint(retried[0]["error"]), "README.md") || len(saved) != 1 {
		t.Fatalf("%d retried errors and %d saves, want one vanished file and one save:\n%s", len(retried), len(saved), w.out.String())
	}
	if got := e.must("cat", e.repo, id, "README.old.md"); got != "# first draft\n" {
		t.Fatalf("the moved file on the server: %q", got)
	}
	if tree := e.serverTree(id, "head"); strings.Contains(tree, " README.md\n") || strings.HasSuffix(tree, " README.md") {
		t.Fatalf("the change still has the file that was moved away:\n%s", tree)
	}
}

func TestChangeWatchStartsWhenAnotherCommandReplacesItsStateWhileItIsRead(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id, dir := e.checkedOutWithDraft("State replaced while watch starts")
	state := filepath.Join(dir, chMetaDir, chStateFile)
	ri := onFirstRead(t, "open", chStateFile, func() error {
		b, err := os.ReadFile(state)
		if err != nil {
			return err
		}
		next := state + ".next"
		if err := os.WriteFile(next, b, 0o600); err != nil {
			return err
		}
		return os.Rename(next, state)
	})
	w := startWatch(t, e.commandsInProcess(), dir)
	w.waitForSave(t)
	retried, saved := w.stopAndCount(t)
	ri.check(t)
	if len(retried) != 1 || retried[0]["reason"] != "file_busy" || !strings.Contains(fmt.Sprint(retried[0]["error"]), chStateFile) || len(saved) != 1 {
		t.Fatalf("%d retried errors and %d saves, want one replaced state file and one save:\n%s", len(retried), len(saved), w.out.String())
	}
	if got := e.must("cat", e.repo, id, "README.md"); got != "# first draft\n" {
		t.Fatalf("the change holds %q after watch started", got)
	}
}

func (w *inProcessWatch) waitForExit(t *testing.T) error {
	t.Helper()
	select {
	case err := <-w.exited:
		w.once.Do(func() { w.err = err })
		return err
	case <-time.After(60 * time.Second):
		t.Fatalf("watch kept going:\n%s", w.out.String())
		return nil
	}
}

func TestChangeWatchKeepsGoingWhenAFolderBecomesAFileWhileAFileInItIsRead(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id, dir := e.checkedOutWithDraft("Folder replaced while watched")
	folder := filepath.Join(dir, "notes")
	writeTestFile(t, filepath.Join(folder, "draft.md"), "a draft\n")
	ri := onFirstRead(t, "read", "notes/draft.md", func() error {
		if err := os.Rename(folder, filepath.Join(e.scratch, "notes-moved")); err != nil {
			return err
		}
		return os.WriteFile(folder, []byte("replacement\n"), 0o644)
	})
	w := startWatch(t, e.commandsInProcess(), dir)
	w.waitForSave(t)
	retried, saved := w.stopAndCount(t)
	ri.check(t)
	if len(retried) != 1 || !strings.Contains(fmt.Sprint(retried[0]["error"]), "not a directory") || len(saved) != 1 {
		t.Fatalf("%d retried errors and %d saves, want one vanished path and one save:\n%s", len(retried), len(saved), w.out.String())
	}
	if got := e.must("cat", e.repo, id, "notes"); got != "replacement\n" {
		t.Fatalf("the file that took the folder's place, on the server: %q", got)
	}
}

func TestChangeWatchStopsWhenItsStateFileGoesMissingAfterItOpened(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	_, dir := e.checkedOutWithDraft("State lost while watch starts")
	state := filepath.Join(dir, chMetaDir, chStateFile)
	var mu sync.Mutex
	opens := 0
	var moveErr error
	hook := func(stage, p string) {
		if stage != "open" || p != chStateFile {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		opens++
		if opens == 2 {
			moveErr = os.Rename(state, state+".moved")
		}
	}
	chReadHook.Store(&hook)
	t.Cleanup(func() { chReadHook.Store(nil) })
	w := startWatch(t, e.commandsInProcess(), dir)
	err := w.waitForExit(t)
	mu.Lock()
	defer mu.Unlock()
	if opens != 2 || moveErr != nil {
		t.Fatalf("the state file was not moved away on watch's second read: %d reads, %v", opens, moveErr)
	}
	if reasonOf(err) != "not_a_change_dir" || strings.Contains(w.out.String(), `"retrying":true`) {
		t.Fatalf("watch on a directory whose state went missing: %v, want not_a_change_dir with no retry:\n%s", err, w.out.String())
	}
}
