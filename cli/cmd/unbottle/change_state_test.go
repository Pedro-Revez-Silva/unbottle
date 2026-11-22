package main

import (
	"context"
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

func TestChangeCommandsReadStateAfterTakingTheLock(t *testing.T) {
	d := scanFixture(t, map[string]string{"f": "x\n"})
	d.St.Head = "old"
	if err := d.saveState(); err != nil {
		t.Fatal(err)
	}
	if err := d.lock(); err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{}, 1)
	hook := func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	chLockHeld.Store(&hook)
	t.Cleanup(func() { chLockHeld.Store(nil) })
	defer func(d time.Duration) { chLockWait = d }(chLockWait)
	chLockWait = time.Hour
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
	select {
	case <-waiting:
	case <-time.After(time.Minute):
		t.Fatal("the second command never waited for the lock")
	}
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
