package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type busyAnswer struct {
	code       int
	body       map[string]any
	retryAfter string
}

func (c client) answerOf(method, path string, in any) busyAnswer {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return busyAnswer{code: -1, body: map[string]any{"error": err.Error()}}
	}
	defer resp.Body.Close()
	out := busyAnswer{code: resp.StatusCode, body: map[string]any{}, retryAfter: resp.Header.Get("Retry-After")}
	json.NewDecoder(resp.Body).Decode(&out.body)
	return out
}

func holdWriteLock(t *testing.T, d *sql.DB) func() {
	t.Helper()
	var seq int
	var name, file string
	if err := d.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=busy_timeout(10000)", file))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			conn.ExecContext(context.Background(), `ROLLBACK`)
			conn.Close()
			other.Close()
		})
	}
	t.Cleanup(release)
	return release
}

type busyProbe struct {
	name   string
	method string
	path   string
	body   map[string]any
}

func runWhileLocked(t *testing.T, d *sql.DB, c client, probes []busyProbe) map[string]busyAnswer {
	t.Helper()
	release := holdWriteLock(t, d)
	got := map[string]busyAnswer{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range probes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := c.answerOf(p.method, p.path, p.body)
			mu.Lock()
			got[p.name] = a
			mu.Unlock()
		}()
	}
	wg.Wait()
	release()
	return got
}

func TestBusyDatabaseAnswersCreateSaveAndSyncRetryablyAndARetryAppliesOnce(t *testing.T) {
	f := newChangeFixture(t)
	toSave := f.create(f.dan, "Save")
	syncing := f.create(f.dan, "Sync")
	toSync := f.mustSave(f.dan, syncing.ID, syncing.Head, put("sync.txt", "s\n"))
	f.pushMain("moved.txt", "m\n")
	probes := []busyProbe{
		{"create", "POST", f.base, map[string]any{"title": "New"}},
		{"save", "POST", f.base + "/" + toSave.ID + "/saves", map[string]any{"expectedHead": toSave.Head, "idempotencyKey": "busy-save", "operations": []any{put("a.txt", "a\n")}}},
		{"sync", "POST", f.base + "/" + toSync.ID + "/sync", map[string]any{"expectedHead": toSync.Head, "idempotencyKey": "busy-sync"}},
	}
	for name, a := range runWhileLocked(t, f.e.srv.DB, f.dan, probes) {
		if a.code != 503 || a.body["reason"] != "busy" || a.retryAfter != "1" || a.body["retryAfter"] != float64(1) {
			t.Errorf("%s while the database is busy: %d retry-after=%q %v, want 503 busy with Retry-After 1", name, a.code, a.retryAfter, a.body)
		}
	}
	count := func(q string, args ...any) int {
		var n int
		f.e.srv.DB.QueryRow(q, args...).Scan(&n)
		return n
	}
	if count(`SELECT COUNT(*) FROM change_idempotency WHERE key IN ('busy-save','busy-sync')`) != 0 || count(`SELECT COUNT(*) FROM changes WHERE title='New'`) != 0 ||
		f.get(f.dan, toSave.ID).Head != toSave.Head || f.get(f.dan, toSync.ID).Head != toSync.Head {
		t.Fatal("a busy answer committed part of a create, save or sync")
	}
	want := map[string]int{"create": 201, "save": 201, "sync": 201}
	for _, p := range probes {
		if a := f.dan.answerOf(p.method, p.path, p.body); a.code != want[p.name] {
			t.Errorf("%s sent again: %d %v, want %d", p.name, a.code, a.body, want[p.name])
		}
	}
	for _, p := range probes[1:] {
		if again := f.dan.answerOf(p.method, p.path, p.body); again.code != 201 || again.body["replayed"] != true {
			t.Fatalf("the same %s a third time replays: %d %v", p.name, again.code, again.body)
		}
	}
	if f.get(f.dan, toSave.ID).Saves != 1 || f.get(f.dan, toSync.ID).Saves != 2 || count(`SELECT COUNT(*) FROM changes WHERE title='New'`) != 1 {
		t.Fatal("a create, save or sync sent again after a busy answer did not apply exactly once")
	}
}

func TestBusyDatabaseAnswersCreateSaveAndSyncRetryablyOverMCP(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Over MCP")
	saved := f.mustSave(f.dan, f.create(f.dan, "Synced over MCP").ID, f.tip(), put("s.txt", "s\n"))
	f.pushMain("moved.txt", "m\n")
	cs := mustSession(t, f.e.ts.URL, f.dan.token)
	calls := map[string]map[string]any{
		"create_change": {"repo": "notes", "title": "Created over MCP"},
		"save_change":   {"repo": "notes", "change": ch.ID, "expectedHead": ch.Head, "idempotencyKey": "busy-mcp-save", "operations": []any{put("m.txt", "m\n")}},
		"sync_change":   {"repo": "notes", "change": saved.ID, "expectedHead": saved.Head, "idempotencyKey": "busy-mcp-sync"},
	}
	release := holdWriteLock(t, f.e.srv.DB)
	got := map[string]*mcp.CallToolResult{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, args := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil {
				res = &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
			}
			mu.Lock()
			got[name] = res
			mu.Unlock()
		}()
	}
	wg.Wait()
	release()
	for name, res := range got {
		var body map[string]any
		json.Unmarshal([]byte(resultText(res)), &body)
		if !res.IsError || body["reason"] != "busy" || body["status"] != float64(503) || body["retryAfter"] != float64(1) {
			t.Errorf("%s while the database is busy: %s", name, resultText(res))
		}
	}
	created := func() int {
		var n int
		f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM changes WHERE title='Created over MCP'`).Scan(&n)
		return n
	}
	if n := created(); n != 0 || f.get(f.dan, ch.ID).Saves != 0 || f.get(f.dan, saved.ID).Saves != 1 {
		t.Fatalf("a busy answer over MCP stored part of a write: %d created", n)
	}
	for name, args := range calls {
		if res := callTool(t, cs, name, args); res.IsError {
			t.Errorf("%s called again: %s", name, resultText(res))
		}
	}
	if n := created(); n != 1 || f.get(f.dan, ch.ID).Saves != 1 || f.get(f.dan, saved.ID).Saves != 2 {
		t.Fatalf("a create, save or sync over MCP did not apply exactly once: %d created", n)
	}
}

func holdExclusiveLock(t *testing.T, d *sql.DB) (func(), error) {
	t.Helper()
	var seq int
	var name, file string
	if err := d.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		return nil, err
	}
	other, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=busy_timeout(10000)&_pragma=locking_mode(EXCLUSIVE)", file))
	if err != nil {
		return nil, err
	}
	conn, err := other.Conn(context.Background())
	if err != nil {
		other.Close()
		return nil, err
	}
	if _, err := conn.ExecContext(context.Background(), `BEGIN EXCLUSIVE`); err != nil {
		conn.Close()
		other.Close()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			conn.ExecContext(context.Background(), `ROLLBACK`)
			conn.Close()
			other.Close()
		})
	}, nil
}

func TestACreateThatCommittedIsNeverAnsweredBusy(t *testing.T) {
	f := newChangeFixture(t)
	count := func() int {
		var n int
		f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM changes WHERE title='Created once'`).Scan(&n)
		return n
	}
	f.e.srv.DB.SetMaxIdleConns(0)
	t.Cleanup(func() { f.e.srv.DB.SetMaxIdleConns(2) })
	var release func()
	var held error
	f.hook(func(_ context.Context, stage string) error {
		if stage == "create-committed" && release == nil {
			release, held = holdExclusiveLock(t, f.e.srv.DB)
		}
		return nil
	})
	a := f.dan.answerOf("POST", f.base, map[string]any{"title": "Created once"})
	if release != nil {
		release()
	}
	if held != nil {
		t.Fatalf("taking the exclusive lock after the commit: %v", held)
	}
	if release == nil {
		t.Fatal("the create never reached its commit")
	}
	if a.code != 500 || a.body["reason"] != nil || a.retryAfter != "" {
		t.Fatalf("a create whose answer could not be read after it committed answered %d %v (Retry-After %q); it must answer as main does, never busy", a.code, a.body, a.retryAfter)
	}
	if n := count(); n != 1 {
		t.Fatalf("%d changes created, want exactly one", n)
	}
}

func TestACreateNeedsNoSecondConnectionWhileItHoldsTheWriteLock(t *testing.T) {
	f := newChangeFixture(t)
	ctx := context.Background()
	stats := f.e.srv.DB.Stats()
	if stats.MaxOpenConnections != 8 {
		t.Fatalf("the pool allows %d connections; this test takes all but one of 8", stats.MaxOpenConnections)
	}
	for i := 0; i < stats.MaxOpenConnections-1; i++ {
		conn, err := f.e.srv.DB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
	}
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var created changeT
	code, body, err := reqJSON(deadline, f.dan, "POST", f.base, map[string]any{"title": "On the last connection"}, &created)
	if err != nil || code != 201 {
		t.Fatalf("a create with one free connection: %d %s %v, want 201", code, body, err)
	}
	var n int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM changes WHERE title='On the last connection'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d changes created, want exactly one", n)
	}
}
