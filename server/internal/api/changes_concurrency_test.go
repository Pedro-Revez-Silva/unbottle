package api

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type agentOutcome struct {
	file   string
	code   int
	reason string
	err    error
}

func agentLand(ctx context.Context, f *changeFixture, c client, title, file, content string) agentOutcome {
	var ch changeT
	code, body, err := reqJSON(ctx, c, "POST", f.base, map[string]any{"title": title}, &ch)
	if err != nil || code != 201 {
		return agentOutcome{file: file, code: code, err: fmt.Errorf("create: %d %s %v", code, body, err)}
	}
	return agentSaveLand(ctx, f, c, ch, file, content)
}

func agentSaveLand(ctx context.Context, f *changeFixture, c client, ch changeT, file, content string) agentOutcome {
	out := agentOutcome{file: file}
	var saved changeWriteT
	code, body, err := reqJSON(ctx, c, "POST", f.base+"/"+ch.ID+"/saves", map[string]any{"expectedHead": ch.Head, "idempotencyKey": nextKey(),
		"operations": []map[string]any{put(file, content)}}, &saved)
	if err != nil || code != 201 {
		out.code, out.err = code, fmt.Errorf("save: %d %s %v", code, body, err)
		return out
	}
	var landed map[string]any
	code, body, err = reqJSON(ctx, c, "POST", f.base+"/"+ch.ID+"/land", map[string]any{"expectedHead": saved.Change.Head}, &landed)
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
	results := make([]agentOutcome, agents)
	var wg sync.WaitGroup
	for i := 0; i < agents; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = agentLand(ctx, f, writers[i%2], fmt.Sprintf("agent %d", i), fmt.Sprintf("agents/a%03d/out.txt", i), fmt.Sprintf("agent %d\n", i))
		}(i)
	}
	wg.Wait()
	var want []string
	for _, r := range results {
		if r.err != nil || r.code != 200 {
			t.Fatalf("agent %s: %d %v %s", r.file, r.code, r.err, r.reason)
		}
		want = append(want, r.file)
	}
	if commits := f.linearHistory(t, start); len(commits) != agents {
		t.Fatalf("%d commits landed, want %d", len(commits), agents)
	}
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
		queued := f.create(f.dan, fmt.Sprintf("queued %d", i))
		queued = f.mustSave(f.dan, queued.ID, queued.Head, put(fmt.Sprintf("landed/q%02d.txt", i), "q\n"))
		h := &heldLand{held: make(chan struct{}), release: make(chan struct{})}
		next.Store(h)
		type answer struct {
			code int
			body map[string]any
			err  error
		}
		land := func(ch changeT, out chan<- answer) {
			var body map[string]any
			code, raw, err := reqJSON(ctx, f.dan, "POST", f.base+"/"+ch.ID+"/land", map[string]any{"expectedHead": ch.Head}, &body)
			if err == nil && code != 200 {
				err = fmt.Errorf("land %s: %d %s", ch.Title, code, raw)
			}
			out <- answer{code, body, err}
		}
		first, second := make(chan answer, 1), make(chan answer, 1)
		go land(racing, first)
		<-h.held
		go land(queued, second)
		mustGit(t, dir, f.carol.token, "fetch", "-q", "origin", "main")
		mustGit(t, dir, "", "checkout", "-q", "-B", "work", "FETCH_HEAD")
		writeFile(t, dir, fmt.Sprintf("pushed/p%02d.txt", i), "p\n")
		mustGit(t, dir, "", "add", "-A")
		mustGit(t, dir, "", "commit", "-qm", fmt.Sprintf("push %d", i))
		mustGit(t, dir, f.carol.token, "push", "-q", "origin", "HEAD:main")
		pushed := mustGit(t, dir, "", "rev-parse", "HEAD")
		close(h.release)
		a, b := <-first, <-second
		if a.err != nil || b.err != nil {
			t.Fatalf("round %d: %v / %v", i, a.err, b.err)
		}
		racingCommit, queuedCommit := a.body["commit"].(string), b.body["commit"].(string)
		if p := gitIn(t, f.mainDir(), "rev-parse", racingCommit+"^@"); p != pushed {
			t.Fatalf("round %d: the land that raced the push has parents %q, want only the push %s", i, p, pushed)
		}
		if p := gitIn(t, f.mainDir(), "rev-parse", queuedCommit+"^@"); p != racingCommit {
			t.Fatalf("round %d: the queued land has parents %q, want only %s", i, p, racingCommit)
		}
		if tip := f.tip(); tip != queuedCommit {
			t.Fatalf("round %d: main is at %s, want %s", i, tip, queuedCommit)
		}
	}
	if commits := f.linearHistory(t, start); len(commits) != 3*rounds {
		t.Fatalf("%d commits on main, want %d", len(commits), 3*rounds)
	}
	files := gitIn(t, f.mainDir(), "ls-tree", "-r", "--name-only", "main")
	if strings.Count(files, "landed/") != 2*rounds || strings.Count(files, "pushed/") != rounds {
		t.Fatalf("final tree:\n%s", files)
	}
	gitIn(t, f.mainDir(), "fsck", "--strict", "--no-dangling")
}
