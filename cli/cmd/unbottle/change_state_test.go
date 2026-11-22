package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestChangeTokenIsOnlySentToTheConfiguredServer(t *testing.T) {
	old := base
	t.Cleanup(func() { base = old })
	base = "http://127.0.0.1:7420"
	t.Setenv("UNBOTTLE_TOKEN", "unbottle_env_token")
	if got := newAPI("http://127.0.0.1:7420/").token; got != "unbottle_env_token" {
		t.Fatalf("the configured server gets the environment token: %q", got)
	}
	if got := newAPI("https://elsewhere.example").token; got != "" {
		t.Fatalf("a directory naming another server got the environment token: %q", got)
	}
}

func TestChangeUpdateResumesAfterADirectoryBecameAFile(t *testing.T) {
	d := scanFixture(t, map[string]string{"a/item": "old\n"})
	rec := d.St.Present["a/item"]
	want := chEntry{Type: "blob", Mode: "100644", OID: blobOID([]byte("now a file\n"))}
	u := &chUpdate{Head: "h2", Base: "b2", Revision: "h2", Tree: map[string]chEntry{"a": want},
		Ops: []chUpdateOp{{Path: "a/item", Expect: &rec}, {Path: "a", Want: &want}}}
	if err := d.writeMeta(chUpdateJournal, u); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(d.Dir, "a"))
	os.WriteFile(filepath.Join(d.Dir, "a"), []byte("now a file\n"), 0o644)
	resumed, err := d.resumeUpdate(context.Background(), nil)
	if err != nil || !resumed {
		t.Fatalf("resume after the file was written: %v %v", resumed, err)
	}
	if _, ok := d.St.Present["a/item"]; ok || d.St.Present["a"].OID != want.OID || d.St.Head != "h2" || d.hasMeta(chUpdateJournal) {
		t.Fatalf("state after the resume: %+v", d.St)
	}
}

func TestChangeCommandsReadStateAfterTakingTheLock(t *testing.T) {
	d := scanFixture(t, map[string]string{"f": "x\n"})
	d.St.Head = "old"
	if err := d.saveState(); err != nil {
		t.Fatal(err)
	}
	if err := d.lock(); err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 1)
	go func() {
		err := dirCommand(context.Background(), d.Dir, func(d2 *chDir, _ *chAPI) error {
			seen <- d2.St.Head
			return nil
		})
		if err != nil {
			seen <- "error: " + err.Error()
		}
	}()
	time.Sleep(200 * time.Millisecond)
	d.St.Head = "new"
	if err := d.saveState(); err != nil {
		t.Fatal(err)
	}
	d.unlock()
	if got := <-seen; got != "new" {
		t.Fatalf("a command that waited for the lock saw head %q", got)
	}
}

func TestChangeWatchRefusesAZeroInterval(t *testing.T) {
	if err := chWatchCmd(context.Background(), []string{t.TempDir(), "-interval", "0s"}); reasonOf(err) != "usage" {
		t.Fatalf("zero interval: %v", err)
	}
}

func TestChangeUpdateRestoresAFileLeftAsideByAnInterruptedRemoval(t *testing.T) {
	d := scanFixture(t, map[string]string{"gone.txt": "old\n", "kept.txt": "keep\n"})
	rec := d.St.Present["gone.txt"]
	u := &chUpdate{Head: "h2", Base: "b2", Revision: "h2", Tree: map[string]chEntry{"kept.txt": d.St.Tree["kept.txt"]},
		Ops: []chUpdateOp{{Path: "gone.txt", Expect: &rec}}}
	if err := d.writeMeta(chUpdateJournal, u); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(d.Dir, "gone.txt"), filepath.Join(d.Dir, heldName("gone.txt"))); err != nil {
		t.Fatal(err)
	}
	if _, err := d.resumeUpdate(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(d.Dir, heldName("gone.txt"))); err == nil {
		t.Fatal("the file set aside was left behind")
	}
	if _, ok := d.St.Present["gone.txt"]; ok || d.St.Head != "h2" {
		t.Fatalf("state: %+v", d.St)
	}

	d2 := scanFixture(t, map[string]string{"edited.txt": "old\n"})
	rec2 := d2.St.Present["edited.txt"]
	os.WriteFile(filepath.Join(d2.Dir, "edited.txt"), []byte("new\n"), 0o644)
	os.Chtimes(filepath.Join(d2.Dir, "edited.txt"), time.Unix(0, rec2.MTime), time.Unix(0, rec2.MTime))
	if err := d2.takeAway("edited.txt", rec2); reasonOf(err) != "dirty" {
		t.Fatalf("taking away an edited file: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(d2.Dir, "edited.txt")); string(b) != "new\n" {
		t.Fatal("the edited file was lost")
	}
}
