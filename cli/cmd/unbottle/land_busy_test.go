package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func (e *ctEnv) frontLandingUnrecorded(commit string) string {
	e.t.Helper()
	upstream, _ := url.Parse(e.server)
	rp := newBufferedProxy(upstream)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/land") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `{"commit":%q,"recorded":false,"retryAfter":1}`, commit)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	e.t.Cleanup(srv.Close)
	return srv.URL
}

func TestChangeCLIReportsALandWhoseRecordIsPendingAsLanded(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	commit := strings.Repeat("c", 40)
	front := e.frontLandingUnrecorded(commit)
	id := e.create("Recording")
	dir := filepath.Join(e.scratch, "recording")
	e.mustAt(front, "checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "docs/recording.md"), "recording\n")
	e.mustAt(front, "save", dir)
	out := e.mustAt(front, "land", dir)
	if !strings.Contains(out, "landed "+id+" on main as "+commit[:12]) || !strings.Contains(out, "the server is still recording the land") {
		t.Fatalf("plain land with its record pending:\n%s", out)
	}
	var ans map[string]any
	if err := json.Unmarshal([]byte(e.mustAt(front, "land", dir, "-json")), &ans); err != nil || ans["recorded"] != false || ans["commit"] != commit {
		t.Fatalf("-json land with its record pending: %v %v", err, ans)
	}
}

func TestChangeCLISendsABusyLandAgainAndReportsAServerThatStaysBusy(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	isLand := func(r *http.Request) bool { return r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/land") }
	var turned atomic.Int64
	front := e.busyFront(func(r *http.Request) bool { return isLand(r) && turned.Add(1) <= 2 })
	id := e.create("Busy land")
	dir := filepath.Join(e.scratch, "busy-land")
	e.mustAt(front, "checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "docs/land.md"), "land\n")
	e.mustAt(front, "save", dir)
	if out := e.mustAt(front, "land", dir); !strings.Contains(out, "landed "+id) || turned.Load() != 3 {
		t.Fatalf("a land answered busy twice: %d attempts\n%s", turned.Load(), out)
	}
	if e.change(id).State != "landed" {
		t.Fatal("the land sent again did not land")
	}

	always := e.busyFront(isLand)
	other := e.create("Always busy")
	dir2 := filepath.Join(e.scratch, "always-busy")
	e.mustAt(always, "checkout", e.repo, other, dir2)
	writeTestFile(t, filepath.Join(dir2, "docs/always.md"), "always\n")
	e.mustAt(always, "save", dir2)
	out, err := e.runAt(always, "land", dir2, "-json")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exit status %d", chExitBusy)) || !strings.Contains(out, `"retryable":true`) {
		t.Fatalf("a land the server keeps answering busy: %v\n%s", err, out)
	}
	if e.change(other).State != "open" {
		t.Fatal("a land refused as busy changed the change")
	}
}
