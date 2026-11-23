package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const finishedDraft = "# the draft the editor finished while it was being read\n"

func (e *ctEnv) readmeRewrittenWhileRead(title string) (string, string, *safeBuffer) {
	e.t.Helper()
	id := e.create(title)
	dir := filepath.Join(e.scratch, "edited")
	e.must("checkout", e.repo, id, dir)
	readme := filepath.Join(dir, "README.md")
	writeTestFile(e.t, readme, "# first draft\n")
	var once sync.Once
	hook := func(p string) {
		if p == "README.md" {
			once.Do(func() { writeTestFile(e.t, readme, finishedDraft) })
		}
	}
	chRecordRead.Store(&hook)
	e.t.Cleanup(func() { chRecordRead.Store(nil) })
	oldBase, oldJSON, oldOut := base, chJSON, chOut
	e.t.Cleanup(func() { base, chJSON, chOut = oldBase, oldJSON, oldOut })
	base = e.server
	e.t.Setenv("UNBOTTLE_TOKEN", "unbottle_synthetic_runtime_token")
	var out safeBuffer
	chJSON, chOut = true, &out
	return id, dir, &out
}

func TestChangeSaveRefusesAFileThatChangedWhileItWasReadAndSendsNothing(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id, dir, _ := e.readmeRewrittenWhileRead("Edited while saved")
	before := e.change(id)
	if err := chSaveCmd(context.Background(), []string{dir}); reasonOf(err) != "file_busy" || err.Error() != "README.md changed while being read; try again" {
		t.Fatalf("a save of a file that changed while it was read: %v, want file_busy", err)
	}
	if after := e.change(id); after.Head != before.Head || after.Saves != before.Saves {
		t.Fatalf("the refused save reached the change: head %s -> %s, saves %d -> %d", before.Head, after.Head, before.Saves, after.Saves)
	}
}

func TestChangeWatchReadsAFileThatChangedWhileItWasReadAgainFromItsFirstRound(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	id, dir, out := e.readmeRewrittenWhileRead("Edited while watched")
	final := finishedDraft
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan error, 1)
	go func() {
		exited <- chWatchCmd(ctx, []string{dir, "-interval", "100ms", "-settle", "200ms", "-poll", "1s"})
	}()
	events := func() []map[string]any {
		var evs []map[string]any
		for _, line := range strings.Split(out.String(), "\n") {
			var ev map[string]any
			if json.Unmarshal([]byte(line), &ev) == nil {
				evs = append(evs, ev)
			}
		}
		return evs
	}
	deadline := time.After(60 * time.Second)
	for saved := false; !saved; {
		select {
		case err := <-exited:
			t.Fatalf("watch exited on a file that changed while it was read: %v\n%s", err, out.String())
		case <-deadline:
			t.Fatalf("watch never saved the finished file:\n%s", out.String())
		case <-time.After(50 * time.Millisecond):
		}
		for _, ev := range events() {
			saved = saved || ev["event"] == "saved"
		}
	}
	cancel()
	if err := <-exited; err != nil {
		t.Fatalf("watch stopped with %v", err)
	}
	var busy, saves int
	for _, ev := range events() {
		switch ev["event"] {
		case "error":
			if ev["reason"] != "file_busy" || ev["retrying"] != true {
				t.Fatalf("watch reported an error other than the busy file: %v", ev)
			}
			busy++
		case "saved":
			saves++
		}
	}
	if busy != 1 || saves != 1 {
		t.Fatalf("%d busy reports and %d saves, want one of each:\n%s", busy, saves, out.String())
	}
	if got := e.must("cat", e.repo, id, "README.md"); got != final {
		t.Fatalf("the change holds %q, want the finished file %q", got, final)
	}
}
