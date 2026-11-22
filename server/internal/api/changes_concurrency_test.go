package api

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type agentOutcome struct {
	file   string
	code   int
	reason string
	err    error
}

var busyAnswers atomic.Int64

func reqUntilNotBusy(ctx context.Context, c client, method, path string, in any, out any) (int, []byte, error) {
	for {
		code, body, err := reqJSON(ctx, c, method, path, in, out)
		if err != nil || code != 503 || !strings.Contains(string(body), `"reason":"busy"`) || !strings.Contains(string(body), `"retryAfter"`) {
			return code, body, err
		}
		busyAnswers.Add(1)
		select {
		case <-ctx.Done():
			return code, body, ctx.Err()
		case <-time.After(time.Duration(busyRetryAfterSeconds) * time.Second):
		}
	}
}

func agentSaveLand(ctx context.Context, f *changeFixture, c client, ch changeT, file, content string) agentOutcome {
	out := agentOutcome{file: file}
	var saved changeWriteT
	code, body, err := reqUntilNotBusy(ctx, c, "POST", f.base+"/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head, "idempotencyKey": nextKey(),
		"operations": []map[string]any{put(file, content)}}, &saved)
	if err != nil || code != 201 {
		out.code, out.err = code, fmt.Errorf("save: %d %s %v", code, body, err)
		return out
	}
	var landed map[string]any
	code, body, err = reqUntilNotBusy(ctx, c, "POST", f.base+"/"+ch.ID+"/land", map[string]any{"expectedHead": saved.Change.Head}, &landed)
	out.code, out.err = code, err
	if code != 200 {
		out.reason = string(body)
	}
	return out
}

func (f *changeFixture) linearHistory(t *testing.T, from string) []string {
	t.Helper()
	main := f.mainDir()
	if merges := gitIn(t, main, "rev-list", "--merges", from+"..main"); merges != "" {
		t.Fatalf("history has merges:\n%s", merges)
	}
	lines := strings.Split(gitIn(t, main, "rev-list", "--parents", from+"..main"), "\n")
	commits := make([]string, 0, len(lines))
	for i, line := range lines {
		f := strings.Fields(line)
		want := from
		if i+1 < len(lines) {
			want = strings.Fields(lines[i+1])[0]
		}
		if len(f) != 2 || f[1] != want {
			t.Fatalf("commit %s has parents %v, want only %s", f[0], f[1:], want)
		}
		commits = append(commits, f[0])
	}
	return commits
}

func TestChangeConcurrentAgents(t *testing.T) {
	f := newChangeFixture(t)
	ctx := context.Background()
	start := f.tip()
	const agents = 300
	writers := []client{f.dan, f.carol}
	busyFor := func(d time.Duration) {
		release := holdWriteLock(t, f.e.srv.DB)
		time.AfterFunc(d, release)
	}
	pastTimeout := 12 * time.Second
	files := make([]string, agents)
	saved := make([]changeT, agents)
	inParallel := func(each func(i int) error) {
		t.Helper()
		errs := make([]error, agents)
		var wg sync.WaitGroup
		for i := 0; i < agents; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs[i] = each(i)
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("agent %d: %v", i, err)
			}
		}
	}

	if !t.Run("creates saves and syncs that meet a busy database answer busy and apply once when sent again", func(t *testing.T) {
		busyAnswers.Store(0)
		busyFor(pastTimeout)
		inParallel(func(i int) error {
			c := writers[i%2]
			files[i] = fmt.Sprintf("agents/a%03d/out.txt", i)
			var ch changeT
			if code, body, err := reqUntilNotBusy(ctx, c, "POST", f.base, map[string]any{"title": fmt.Sprintf("agent %d", i)}, &ch); err != nil || code != 201 {
				return fmt.Errorf("create: %d %s %v", code, body, err)
			}
			var out changeWriteT
			if code, body, err := reqUntilNotBusy(ctx, c, "POST", f.base+"/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head, "idempotencyKey": nextKey(),
				"operations": []map[string]any{put(files[i], fmt.Sprintf("agent %d\n", i))}}, &out); err != nil || code != 201 {
				return fmt.Errorf("save: %d %s %v", code, body, err)
			}
			if code, body, err := reqUntilNotBusy(ctx, c, "POST", f.base+"/"+ch.ID+"/sync", map[string]any{"expectedHead": out.Change.Head, "idempotencyKey": nextKey()}, nil); err != nil || code >= 300 {
				return fmt.Errorf("sync: %d %s %v", code, body, err)
			}
			saved[i] = out.Change
			return nil
		})
		if busyAnswers.Load() == 0 {
			t.Fatal("the database was never too busy, so creates, saves and syncs did not meet a busy answer")
		}
		for i := range saved {
			if got := f.get(writers[i%2], saved[i].ID); got.Saves != 1 || got.Head != saved[i].Head {
				t.Fatalf("agent %d: %d saves at %s, want exactly its one save", i, got.Saves, got.Head)
			}
		}
		t.Logf("%d busy answers to creates, saves and syncs, each sent again until it went through", busyAnswers.Load())
	}) {
		return
	}

	t.Run("lands of every saved change then land each one once, without a busy database", func(t *testing.T) {
		inParallel(func(i int) error {
			code, body, err := reqJSON(ctx, writers[i%2], "POST", f.base+"/"+saved[i].ID+"/land", map[string]any{"expectedHead": saved[i].Head}, nil)
			if err != nil || code != 200 {
				return fmt.Errorf("land: %d %s %v", code, body, err)
			}
			return nil
		})
		if commits := f.linearHistory(t, start); len(commits) != agents {
			t.Fatalf("%d commits landed, want %d", len(commits), agents)
		}
		want := append([]string(nil), files...)
		sort.Strings(want)
		got := strings.Split(gitIn(t, f.mainDir(), "ls-tree", "-r", "--name-only", "main", "agents"), "\n")
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("final tree has %d agent files, want %d", len(got), len(want))
		}
		for _, p := range []string{"README.md", "src/app.go"} {
			if gitIn(t, f.mainDir(), "rev-parse", "main:"+p) != gitIn(t, f.mainDir(), "rev-parse", start+":"+p) {
				t.Fatalf("%s changed", p)
			}
		}
		gitIn(t, f.mainDir(), "fsck", "--strict", "--no-dangling")
	})
}

func TestChangeConcurrentSameFile(t *testing.T) {
	f := newChangeFixture(t)
	ctx := context.Background()
	const n = 24
	start := f.tip()
	changes := make([]changeT, n)
	for i := range changes {
		if changes[i] = f.create(f.dan, fmt.Sprintf("readme %d", i)); changes[i].Base != start {
			t.Fatalf("change %d is based on %s, not %s", i, changes[i].Base, start)
		}
	}
	results := make([]agentOutcome, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = agentSaveLand(ctx, f, f.dan, changes[i], "README.md", fmt.Sprintf("# notes, version %d\n", i))
		}(i)
	}
	wg.Wait()
	landed, conflicts := 0, 0
	for _, r := range results {
		switch {
		case r.err != nil:
			t.Fatalf("%v", r.err)
		case r.code == 200:
			landed++
		case r.code == 409 && strings.Contains(r.reason, `"reason":"conflict"`) && strings.Contains(r.reason, "README.md"):
			conflicts++
		default:
			t.Fatalf("unexpected answer %d %s", r.code, r.reason)
		}
	}
	if landed != 1 || conflicts != n-1 {
		t.Fatalf("landed %d, conflicts %d", landed, conflicts)
	}
	if open := changeCount(t, f.e, `SELECT COUNT(*) FROM changes WHERE state='open' AND landing=''`); open != n-1 {
		t.Fatalf("%d conflicting changes left open, want %d", open, n-1)
	}
}

type heldLand struct{ held, release chan struct{} }

func TestChangeLandsRaceGitPush(t *testing.T) {
	f := newChangeFixture(t)
	ctx := context.Background()
	start := f.tip()
	var next atomic.Pointer[heldLand]
	f.hook(func(_ context.Context, stage string) error {
		if stage == "land-copied" {
			if h := next.Swap(nil); h != nil {
				close(h.held)
				<-h.release
			}
		}
		return nil
	})
	work := t.TempDir()
	mustGit(t, work, f.carol.token, "clone", "-q", f.h.url, "p")
	dir := filepath.Join(work, "p")
	const rounds = 8
	for i := 0; i < rounds; i++ {
		racing := f.create(f.dan, fmt.Sprintf("racing %d", i))
		racing = f.mustSave(f.dan, racing.ID, racing.Head, put(fmt.Sprintf("landed/r%02d.txt", i), "r\n"))
		h := &heldLand{held: make(chan struct{}), release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(h.release) })
		done := make(chan struct{})
		t.Cleanup(func() {
			release()
			<-done
		})
		next.Store(h)
		type answer struct {
			body map[string]any
			err  error
		}
		landed := make(chan answer, 1)
		go func() {
			defer close(done)
			var body map[string]any
			code, raw, err := reqJSON(ctx, f.dan, "POST", f.base+"/"+racing.ID+"/land", map[string]any{"expectedHead": racing.Head}, &body)
			if err == nil && code != 200 {
				err = fmt.Errorf("land: %d %s", code, raw)
			}
			landed <- answer{body, err}
		}()
		select {
		case <-h.held:
		case a := <-landed:
			t.Fatalf("round %d: the land answered before it was held: %v %v", i, a.body, a.err)
		}
		mustGit(t, dir, f.carol.token, "fetch", "-q", "origin", "main")
		mustGit(t, dir, "", "checkout", "-q", "-B", "work", "FETCH_HEAD")
		writeFile(t, dir, fmt.Sprintf("pushed/p%02d.txt", i), "p\n")
		mustGit(t, dir, "", "add", "-A")
		mustGit(t, dir, "", "commit", "-qm", fmt.Sprintf("push %d", i))
		mustGit(t, dir, f.carol.token, "push", "-q", "origin", "HEAD:main")
		pushed := mustGit(t, dir, "", "rev-parse", "HEAD")
		release()
		a := <-landed
		if a.err != nil {
			t.Fatalf("round %d: %v", i, a.err)
		}
		commit := a.body["commit"].(string)
		if p := gitIn(t, f.mainDir(), "rev-parse", commit+"^@"); p != pushed {
			t.Fatalf("round %d: the land that raced the push has parents %q, want only the push %s", i, p, pushed)
		}
		if tip := f.tip(); tip != commit {
			t.Fatalf("round %d: main is at %s, want the land %s", i, tip, commit)
		}
	}
	if commits := f.linearHistory(t, start); len(commits) != 2*rounds {
		t.Fatalf("%d commits on main, want %d", len(commits), 2*rounds)
	}
	var want []string
	for i := 0; i < rounds; i++ {
		want = append(want, fmt.Sprintf("landed/r%02d.txt", i), fmt.Sprintf("pushed/p%02d.txt", i))
	}
	got := strings.Split(gitIn(t, f.mainDir(), "ls-tree", "-r", "--name-only", "main", "--", "landed/", "pushed/"), "\n")
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("final tree has %q, want %q", got, want)
	}
	gitIn(t, f.mainDir(), "fsck", "--strict", "--no-dangling")
}
