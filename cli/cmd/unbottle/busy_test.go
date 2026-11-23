package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func newBufferedProxy(upstream *url.URL) *httputil.ReverseProxy {
	rp := httputil.NewSingleHostReverseProxy(upstream)
	direct := rp.Director
	rp.Director = func(r *http.Request) {
		direct(r)
		if r.Body != nil {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	return rp
}

func (e *ctEnv) busyFront(busy func(r *http.Request) bool) string {
	e.t.Helper()
	upstream, _ := url.Parse(e.server)
	rp := newBufferedProxy(upstream)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if busy(r) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"the database was too busy to take this write","reason":"busy","retryAfter":0.05}`))
			return
		}
		rp.ServeHTTP(w, r)
	}))
	e.t.Cleanup(srv.Close)
	return srv.URL
}

func isSave(r *http.Request) bool {
	return r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/saves")
}

func TestChangeCLISendsABusySaveAgainAndItAppliesOnce(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	var turned atomic.Int64
	front := e.busyFront(func(r *http.Request) bool { return isSave(r) && turned.Add(1) <= 2 })
	id := e.create("Busy save")
	dir := filepath.Join(e.scratch, "busy")
	e.mustAt(front, "checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "docs/busy.md"), "busy\n")
	e.mustAt(front, "save", dir)
	if turned.Load() != 3 {
		t.Fatalf("%d save requests, want two busy answers and one that went through", turned.Load())
	}
	if ch := e.change(id); ch.Saves != 1 {
		t.Fatalf("the save applied %d times", ch.Saves)
	}
}

func TestChangeCLIReportsAServerThatStaysBusyAsRetryable(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	var busy atomic.Bool
	front := e.busyFront(func(r *http.Request) bool { return isSave(r) && busy.Load() })
	id := e.create("Stays busy")
	dir := filepath.Join(e.scratch, "stays")
	e.mustAt(front, "checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "docs/later.md"), "later\n")
	busy.Store(true)
	out, err := e.runAt(front, "save", dir, "-json")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exit status %d", chExitBusy)) {
		t.Fatalf("a save the server keeps answering busy: %v, want exit %d\n%s", err, chExitBusy, out)
	}
	var m map[string]any
	json.NewDecoder(strings.NewReader(out)).Decode(&m)
	if m["reason"] != "busy" || m["retryable"] != true || m["status"] != float64(503) {
		t.Fatalf("the busy answer in JSON: %v\n%s", m, out)
	}
	if e.change(id).Saves != 0 {
		t.Fatal("a busy save was applied")
	}
	busy.Store(false)
	e.mustAt(front, "status", dir)
	if e.change(id).Saves != 1 {
		t.Fatal("the next command did not send the waiting save, once")
	}
}

func TestWatchStartupTreatsServerFailuresAndDirectoryChurnAsTemporaryAndNothingElse(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&chAPIError{Status: 503, Reason: "busy"}, true},
		{&chAPIError{Status: 500}, true},
		{&chNetErr{errors.New("connection refused")}, true},
		{chFail("file_busy", map[string]any{"path": "README.md"}, "README.md changed while being read; try again"), true},
		{chFail("file_busy", map[string]any{"path": "state.json"}, "state.json was replaced while being read; try again"), true},
		{&fs.PathError{Op: "statat", Path: "README.md", Err: fs.ErrNotExist}, true},
		{&fs.PathError{Op: "statat", Path: "notes/draft.md", Err: syscall.ENOTDIR}, true},
		{&chAPIError{Status: 409, Reason: "stale_head"}, false},
		{chFail("head_moved", nil, "the change moved on the server; one writer per change"), false},
		{chFail("not_a_change_dir", nil, "/work has no .unbottle-change/ folder"), false},
		{chFail("metadata_unsafe", nil, "state.json is incomplete or from another version"), false},
		{errors.New("unexpected EOF reading the journal"), false},
	} {
		if got := startupTemporary(c.err); got != c.want {
			t.Errorf("startupTemporary(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestChangeCLIWatchKeepsGoingThroughABusyServerAndSavesWithTheSameKey(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	var busy atomic.Bool
	var mu sync.Mutex
	var keys []string
	upstream, _ := url.Parse(e.server)
	rp := newBufferedProxy(upstream)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSave(r) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var sent struct {
				Key string `json:"idempotencyKey"`
			}
			json.Unmarshal(body, &sent)
			mu.Lock()
			keys = append(keys, sent.Key)
			mu.Unlock()
			if busy.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte(`{"error":"the database was too busy to take this write","reason":"busy","retryAfter":0.05}`))
				return
			}
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)

	sent := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(keys)
	}
	id := e.create("Watched while busy")
	dir := filepath.Join(e.scratch, "watched")
	e.mustAt(front.URL, "checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "docs/watched.md"), "watched\n")
	busy.Store(true)
	if res, err := e.runAt(front.URL, "save", dir, "-json"); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exit status %d", chExitBusy)) {
		t.Fatalf("a save the server answers busy: %v\n%s", err, res)
	}
	journaled := sent()
	var out safeBuffer
	watch := e.cmd(front.URL, "watch", dir, "-interval", "200ms", "-settle", "200ms", "-poll", "1s", "-json")
	watch.Stdout, watch.Stderr = &out, &out
	if err := watch.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- watch.Wait() }()
	t.Cleanup(func() { watch.Process.Kill() })
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for !ok() {
			select {
			case err := <-exited:
				t.Fatalf("watch exited while waiting for %s: %v\n%s", what, err, out.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s\n%s", what, out.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitFor("watch to send the journaled save again after its first round's attempts ran out", func() bool { return sent() > journaled+chBusyAttempts })
	var transient bool
	for _, line := range strings.Split(out.String(), "\n") {
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev["event"] == "saved" {
			t.Fatalf("watch reported a save while the server answered busy:\n%s", out.String())
		}
		if ev["event"] == "error" && ev["reason"] == "busy" && ev["retrying"] == true {
			transient = true
		}
	}
	if !transient {
		t.Fatalf("watch did not report the busy answer as temporary:\n%s", out.String())
	}
	if e.change(id).Saves != 0 {
		t.Fatal("a busy save was applied")
	}
	busy.Store(false)
	waitFor("the save to go through once the server recovers", func() bool { return e.change(id).Saves == 1 })
	waitFor("watch to report the save", func() bool { return strings.Contains(out.String(), `"event":"saved"`) })
	mu.Lock()
	first := keys[0]
	for i, k := range keys {
		if k == "" || k != first {
			mu.Unlock()
			t.Fatalf("save request %d carried key %q, want every request to carry %q", i, k, first)
		}
	}
	mu.Unlock()
	watch.Process.Signal(os.Interrupt)
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("watch didn't stop")
	}
	if e.change(id).Saves != 1 {
		t.Fatalf("the change has %d saves, want exactly one", e.change(id).Saves)
	}
}

func (e *ctEnv) frontAnswering(answer func(r *http.Request, body []byte) (string, bool)) string {
	e.t.Helper()
	upstream, _ := url.Parse(e.server)
	rp := httputil.NewSingleHostReverseProxy(upstream)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if reply, ok := answer(r, body); ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(reply))
			return
		}
		rp.ServeHTTP(w, r)
	}))
	e.t.Cleanup(srv.Close)
	return srv.URL
}

func TestChangeCLISyncAfterABusyExitReportsTheReplayAndIgnoresItsTake(t *testing.T) {
	for _, c := range []struct {
		name          string
		first, second []string
	}{
		{"the identical command", []string{"-take", "src/app.go=target"}, []string{"-take", "src/app.go=target"}},
		{"reversed choices for one path", []string{"-take", "src/app.go=change", "-take", "src/app.go=target"}, []string{"-take", "src/app.go=target", "-take", "src/app.go=change"}},
		{"another spelling of the path", []string{"-take", "src/app.go=target"}, []string{"-take", "./src/app.go=target"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCtEnv(t, ctSeed)
			var busy atomic.Bool
			var mu sync.Mutex
			var keys []string
			front := e.frontAnswering(func(r *http.Request, body []byte) (string, bool) {
				if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/sync") {
					return "", false
				}
				var sent struct {
					Key string `json:"idempotencyKey"`
				}
				json.Unmarshal(body, &sent)
				mu.Lock()
				keys = append(keys, sent.Key)
				mu.Unlock()
				return `{"error":"the database was too busy to take this write","reason":"busy","retryAfter":0.05}`, busy.Load()
			})
			id := e.create("Resolved through a busy server")
			dir := filepath.Join(e.scratch, "resolving")
			e.mustAt(front, "checkout", e.repo, id, dir)
			writeTestFile(t, filepath.Join(dir, "src/app.go"), "package app\n\nfunc App() int { return 7 }\n")
			e.mustAt(front, "save", dir)
			e.landViaREST("Target edits the app", restPut("src/app.go", "package app\n\nfunc App() int { return 9 }\n"))
			e.mustAt(front, "sync", dir)
			before := e.change(id)
			mu.Lock()
			keys = nil
			mu.Unlock()

			busy.Store(true)
			out, err := e.runAt(front, append(append([]string{"sync", dir}, c.first...), "-json")...)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exit status %d", chExitBusy)) || !strings.Contains(out, "unbottle change status") {
				t.Fatalf("a resolved sync the server keeps answering busy: %v\n%s", err, out)
			}
			if e.change(id).Head != before.Head {
				t.Fatal("a busy sync was applied")
			}
			busy.Store(false)
			out, err = e.runAt(front, append(append([]string{"sync", dir}, c.second...), "-json")...)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exit status %d", chExitReplayed)) {
				t.Fatalf("the next sync must report the replay with exit %d: %v\n%s", chExitReplayed, err, out)
			}
			var m map[string]any
			json.NewDecoder(strings.NewReader(out)).Decode(&m)
			if m["reason"] != "replayed_instead" || m["replayed"] != true || m["takeIgnored"] != true || m["synced"] != nil {
				t.Fatalf("the replay report: %v\n%s", m, out)
			}
			after := e.change(id)
			if after.Saves != before.Saves+1 || e.read(filepath.Join(dir, "src/app.go")) != "package app\n\nfunc App() int { return 9 }\n" {
				t.Fatalf("the journaled sync should be applied once and its choice kept: saves %d -> %d, file %q", before.Saves, after.Saves, e.read(filepath.Join(dir, "src/app.go")))
			}
			if replayed, _ := m["replayedSync"].(map[string]any); replayed == nil || replayed["head"] != after.Head {
				t.Fatalf("the replay report should name the new head %s: %v", after.Head, m)
			}
			mu.Lock()
			defer mu.Unlock()
			for i, k := range keys {
				if k == "" || k != keys[0] {
					t.Fatalf("sync request %d carried key %q, want every request to carry %q", i, k, keys[0])
				}
			}
		})
	}
}

func TestChangeCLISendsABusyAnswerWithoutARetryHintOnceAsOnMain(t *testing.T) {
	e := newCtEnv(t, ctSeed)
	var lands atomic.Int64
	front := e.frontAnswering(func(r *http.Request, _ []byte) (string, bool) {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/land") {
			lands.Add(1)
			return `{"error":"too many lands are waiting for this branch; try again shortly","reason":"busy"}`, true
		}
		return "", false
	})
	id := e.create("Queue full")
	dir := filepath.Join(e.scratch, "queue-full")
	e.mustAt(front, "checkout", e.repo, id, dir)
	writeTestFile(t, filepath.Join(dir, "docs/queued.md"), "queued\n")
	e.mustAt(front, "save", dir)
	out, err := e.runAt(front, "land", dir, "-json")
	if err == nil || strings.Contains(err.Error(), fmt.Sprintf("exit status %d", chExitBusy)) || strings.Contains(out, `"retryable":true`) {
		t.Fatalf("the land queue's own busy answer: %v\n%s", err, out)
	}
	if n := lands.Load(); n != 1 {
		t.Fatalf("%d land requests, want one as on main", n)
	}
}
