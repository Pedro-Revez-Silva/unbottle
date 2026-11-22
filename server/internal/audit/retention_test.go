package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

const (
	tenantA = 10
	tenantB = 11
	oldAt   = "2020-01-02T03:04:05.000Z"
	marker  = "CONTENT-MARKER-should-not-leak"
)

var ctx = context.Background()

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := DatabaseID(ctx, d); err != nil {
		t.Fatal(err)
	}
	return d
}

// add inserts an entry; at "" means now.
func add(t *testing.T, d *sql.DB, tenant int64, at, action, detail string) int64 {
	t.Helper()
	q, args := `INSERT INTO audit_log(tenant_id, actor_id, actor_kind, action, target, detail) VALUES(?,?,?,?,?,?)`, []any{tenant, 7, KindUser, action, "user:7", detail}
	if at != "" {
		q, args = `INSERT INTO audit_log(at, tenant_id, actor_id, actor_kind, action, target, detail) VALUES(?,?,?,?,?,?,?)`, append([]any{at}, args...)
	}
	res, err := d.Exec(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func ids(t *testing.T, d *sql.DB, where string, args ...any) []int64 {
	t.Helper()
	rows, err := d.Query(`SELECT id FROM audit_log WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		out = append(out, id)
	}
	return out
}

func export(t *testing.T, d *sql.DB, o ExportOptions) ([]byte, Archive) {
	t.Helper()
	if o.Source == "" {
		o.Source = SourceOperator
	}
	var buf bytes.Buffer
	res, err := Export(ctx, d, &buf, o)
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), res
}

func entries(t *testing.T, b []byte) []Item {
	t.Helper()
	var out []Item
	if _, err := ReadArchive(bytes.NewReader(b), nil, func(it Item, _ []byte) error { out = append(out, it); return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

func idsOf(items []Item) []int64 {
	out := []int64{}
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

func writeArchive(t *testing.T, d *sql.DB, o ExportOptions) (string, Archive) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	var res Archive
	if err := WriteArchiveFile(path, func(w io.Writer) error {
		var err error
		if o.Source == "" {
			o.Source = SourceOperator
		}
		res, err = Export(ctx, d, w, o)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return path, res
}

// writePrivate writes b as an archive file (0600) the way an operator restoring one would.
func writePrivate(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "edited.jsonl")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// reseal recomputes the trailer checksum over edited lines: a forger who knows the format.
func reseal(t *testing.T, b []byte) []byte {
	t.Helper()
	lines := bytes.SplitAfter(b, []byte("\n"))
	lines = lines[:len(lines)-1] // empty after the final newline
	body := bytes.Join(lines[:len(lines)-1], nil)
	var tr Trailer
	json.Unmarshal(lines[len(lines)-1], &tr)
	sum := sha256.Sum256(body)
	tr.SHA256 = hex.EncodeToString(sum[:])
	var buf bytes.Buffer
	line, _ := encodeLine(&buf, tr)
	return append(body, line...)
}

func TestExportScopeBoundsAndDeterminism(t *testing.T) {
	d := openDB(t)
	base := count(t, d, `SELECT COUNT(*) FROM audit_log`) // migrations record their own entries
	var a, b []int64
	for i := 0; i < 5; i++ {
		a = append(a, add(t, d, tenantA, oldAt, "a.event", `{"n":`+fmt.Sprint(i)+`}`))
		b = append(b, add(t, d, tenantB, oldAt, "b.event", `{"secret":"`+marker+`"}`))
	}
	sys := add(t, d, 0, "", "system.event", `{}`)

	raw, res := export(t, d, ExportOptions{Scope: Scope{TenantID: tenantA, Tenant: "acme"}})
	if got := idsOf(entries(t, raw)); fmt.Sprint(got) != fmt.Sprint(a) {
		t.Fatalf("tenant export = %v, want %v", got, a)
	}
	if bytes.Contains(raw, []byte(marker)) || bytes.Contains(raw, []byte("b.event")) {
		t.Fatal("tenant export contains another tenant's entries")
	}
	// The bound is the tenant's own newest entry, not the database's.
	if res.ThroughID != a[4] || res.Trailer.Rows != 5 || !res.Trailer.Complete {
		t.Fatalf("result %+v", res)
	}
	// Deterministic: same parameters, same bytes; later entries don't change it.
	add(t, d, tenantA, "", "a.later", `{}`)
	again, _ := export(t, d, ExportOptions{Scope: Scope{TenantID: tenantA, Tenant: "acme"}, ThroughID: res.ThroughID})
	if !bytes.Equal(raw, again) {
		t.Fatal("re-export with the same bounds differs")
	}
	// All tenants includes system-wide entries; bounds are exclusive/inclusive.
	all, _ := export(t, d, ExportOptions{Scope: Scope{All: true}, ThroughID: sys})
	if got := entries(t, all); len(got) != base+11 || got[len(got)-1].ID != sys {
		t.Fatalf("all export: %v", idsOf(got))
	}
	part, _ := export(t, d, ExportOptions{Scope: Scope{All: true}, AfterID: a[1], ThroughID: b[3]})
	if got := idsOf(entries(t, part)); got[0] != b[1] || got[len(got)-1] != b[3] {
		t.Fatalf("bounded export: %v", got)
	}
	// Time filters.
	since, _ := ParseTime("2021-01-01")
	recent, _ := export(t, d, ExportOptions{Scope: Scope{All: true}, Since: since})
	for _, it := range entries(t, recent) {
		if it.At < "2021" {
			t.Fatalf("since filter let %v through", it)
		}
	}
	old, _ := export(t, d, ExportOptions{Scope: Scope{All: true}, Until: since})
	if n := len(entries(t, old)); n != 10 { // entries written by migrations are recent
		t.Fatalf("until filter: %d entries", n)
	}
	// A limit pages deterministically: continuing from nextAfter with the same bound gives
	// exactly the rest.
	var got []int64
	after := int64(0)
	var through int64
	for pages := 0; ; pages++ {
		p, r := export(t, d, ExportOptions{Scope: Scope{All: true}, AfterID: after, ThroughID: through, Limit: 4, Source: SourceAPI})
		got = append(got, idsOf(entries(t, p))...)
		through = r.ThroughID
		if r.Trailer.Complete {
			break
		}
		if pages > 10 || r.Trailer.NextAfter != r.Trailer.LastID {
			t.Fatalf("paging: %+v", r.Trailer)
		}
		after = r.Trailer.NextAfter
	}
	if want := ids(t, d, `id <= ?`, through); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("paged = %v, want %v", got, want)
	}
}

// Entries written while an export runs are outside its fixed bound.
func TestExportExcludesConcurrentEntries(t *testing.T) {
	d := openDB(t)
	tx, _ := d.Begin()
	for i := 0; i < 2500; i++ {
		tx.Exec(`INSERT INTO audit_log(tenant_id, actor_kind, action) VALUES(?, 'user', 'x')`, tenantA)
	}
	tx.Commit()
	var late []int64
	raw, res := export(t, d, ExportOptions{Scope: Scope{TenantID: tenantA}, Flush: func() {
		late = append(late, add(t, d, tenantA, oldAt, "during.export", `{}`))
	}})
	if res.Trailer.Rows != 2500 || len(late) < 2 {
		t.Fatalf("rows %d, late %d", res.Trailer.Rows, len(late))
	}
	if bytes.Contains(raw, []byte("during.export")) {
		t.Fatal("entry added during the export was included")
	}
}

type heapProbe struct {
	n, bytes int64
	maxHeap  uint64
}

func (h *heapProbe) Write(b []byte) (int, error) {
	h.n++
	h.bytes += int64(len(b))
	if h.n%200 == 0 || len(b) > 1<<20 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		h.maxHeap = max(h.maxHeap, m.HeapAlloc)
	}
	return len(b), nil
}

// Export memory doesn't grow with the size of the audit log.
func TestExportBoundedMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("writes ~120 MB of audit data")
	}
	d := openDB(t)
	detail := `{"pad":"` + strings.Repeat("x", 2000) + `"}`
	tx, _ := d.Begin()
	st, _ := tx.Prepare(`INSERT INTO audit_log(tenant_id, actor_kind, action, detail) VALUES(?, 'user', 'x', ?)`)
	for i := 0; i < 60_000; i++ {
		if _, err := st.Exec(tenantA, detail); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	tx.Commit()
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	p := &heapProbe{}
	res, err := Export(ctx, d, p, ExportOptions{Scope: Scope{TenantID: tenantA}, Source: SourceOperator})
	if err != nil || res.Trailer.Rows != 60_000 {
		t.Fatal(res.Trailer, err)
	}
	if p.bytes < 120<<20 || p.n < 1000 {
		t.Fatalf("%d bytes in %d writes: not streamed", p.bytes, p.n)
	}
	grown := int64(p.maxHeap) - int64(base.HeapAlloc)
	if grown > 24<<20 {
		t.Fatalf("live heap grew by %d MB while exporting %d MB", grown>>20, p.bytes>>20)
	}
	t.Logf("exported %d MB in %d writes; live heap grew by at most %d KB", p.bytes>>20, p.n, grown>>10)
}

func TestArchiveIntegrity(t *testing.T) {
	d := openDB(t)
	for i := 0; i < 4; i++ {
		add(t, d, tenantA, oldAt, "a.event", `{"n":1}`)
	}
	raw, _ := export(t, d, ExportOptions{Scope: Scope{TenantID: tenantA}})
	if _, err := ReadArchive(bytes.NewReader(raw), nil, nil); err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	edit := func(f func([][]byte) [][]byte) []byte {
		cp := make([][]byte, len(lines))
		for i := range lines {
			cp[i] = append([]byte(nil), lines[i]...)
		}
		return bytes.Join(f(cp), nil)
	}
	cases := map[string][]byte{
		"empty":          {},
		"truncated mid":  raw[:len(raw)/2],
		"truncated line": raw[:len(raw)-3],
		"no trailer":     edit(func(l [][]byte) [][]byte { return l[:len(l)-2] }),
		"edited entry": edit(func(l [][]byte) [][]byte {
			l[2] = bytes.Replace(l[2], []byte("a.event"), []byte("b.event"), 1)
			return l
		}),
		"dropped entry": edit(func(l [][]byte) [][]byte { return append(l[:2], l[3:]...) }),
		"reordered":     edit(func(l [][]byte) [][]byte { l[1], l[2] = l[2], l[1]; return l }),
		"after trailer": append(append([]byte(nil), raw...), lines[1]...),
		"edited header": edit(func(l [][]byte) [][]byte {
			l[0] = bytes.Replace(l[0], []byte(`"tenantId":10`), []byte(`"tenantId":11`), 1)
			return l
		}),
		"unknown field": edit(func(l [][]byte) [][]byte {
			l[1] = bytes.Replace(l[1], []byte(`{"type":"entry",`), []byte(`{"type":"entry","x":1,`), 1)
			return l
		}),
		"resealed reorder": reseal(t, edit(func(l [][]byte) [][]byte { l[1], l[2] = l[2], l[1]; return l })),
		"resealed scope": reseal(t, edit(func(l [][]byte) [][]byte {
			l[2] = bytes.Replace(l[2], []byte(`"tenantId":10`), []byte(`"tenantId":11`), 1)
			return l
		})),
	}
	for name, b := range cases {
		if _, err := ReadArchive(bytes.NewReader(b), nil, nil); !errors.Is(err, ErrArchive) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	// A resealed content edit passes the standalone check; prune catches it against the
	// database (TestPruneRefusals).
	if _, err := ReadArchive(bytes.NewReader(reseal(t, cases["edited entry"])), nil, nil); err != nil {
		t.Fatalf("resealed edit should be well-formed: %v", err)
	}
}

func TestArchiveFileSafety(t *testing.T) {
	d := openDB(t)
	add(t, d, tenantA, oldAt, "a.event", `{}`)
	dir := t.TempDir()
	os.Chmod(dir, 0o700)
	exp := func(w io.Writer) error {
		_, err := Export(ctx, d, w, ExportOptions{Scope: Scope{All: true}, Source: SourceOperator})
		return err
	}

	path := filepath.Join(dir, "a.jsonl")
	if err := WriteArchiveFile(path, exp); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if _, err := VerifyFile(path); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if err := WriteArchiveFile(path, exp); !errors.Is(err, ErrExists) {
		t.Fatalf("overwrote an archive: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("existing archive changed")
	}
	// A symlink at the destination, even dangling, is never followed.
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link.jsonl")
	os.Symlink(target, link)
	if err := WriteArchiveFile(link, exp); !errors.Is(err, ErrExists) {
		t.Fatalf("wrote through a symlink: %v", err)
	}
	if _, err := os.Lstat(target); err == nil {
		t.Fatal("symlink target created")
	}
	// A failed export leaves nothing behind.
	failed := filepath.Join(dir, "failed.jsonl")
	if err := WriteArchiveFile(failed, func(w io.Writer) error { w.Write([]byte("partial")); return errors.New("boom") }); err == nil {
		t.Fatal("error swallowed")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 2 { // a.jsonl, link.jsonl
		t.Fatalf("left behind: %v", left)
	}
	// Directories others can write (without the sticky bit) are refused.
	open := t.TempDir()
	os.Chmod(open, 0o777)
	if err := WriteArchiveFile(filepath.Join(open, "x.jsonl"), exp); err == nil {
		t.Fatal("wrote into a world-writable directory")
	}
	// Opening for prune: no symlinks, no files others can read or write.
	os.Symlink(path, filepath.Join(dir, "alias.jsonl"))
	if _, err := OpenArchive(filepath.Join(dir, "alias.jsonl")); !errors.Is(err, ErrArchive) {
		t.Fatalf("opened a symlink: %v", err)
	}
	loose := filepath.Join(dir, "loose.jsonl")
	os.WriteFile(loose, before, 0o644)
	os.Chmod(loose, 0o644)
	if _, err := OpenArchive(loose); !errors.Is(err, ErrArchive) {
		t.Fatalf("opened a world-readable archive: %v", err)
	}
}

func triggerSQL(t *testing.T, d *sql.DB) string {
	t.Helper()
	rows, _ := d.Query(`SELECT name, sql FROM sqlite_master WHERE type='trigger' AND tbl_name IN ('audit_log','audit_prunes','audit_database') ORDER BY name`)
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var n, s string
		rows.Scan(&n, &s)
		b.WriteString(n + ":" + s + "\n")
	}
	return b.String()
}

func assertAppendOnly(t *testing.T, d *sql.DB, want string) {
	t.Helper()
	if got := triggerSQL(t, d); got != want || !strings.Contains(got, "audit_log_no_delete") || !strings.Contains(got, "audit_log_no_update") {
		t.Fatalf("guards changed:\n%s\nwant:\n%s", got, want)
	}
	if _, err := d.Exec(`DELETE FROM audit_log`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("DELETE allowed: %v", err)
	}
	if _, err := d.Exec(`UPDATE audit_log SET action='x'`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("UPDATE allowed: %v", err)
	}
	if count(t, d, `SELECT COUNT(*) FROM audit_prunes`) > 0 {
		if _, err := d.Exec(`DELETE FROM audit_prunes`); err == nil {
			t.Fatal("prune ledger deletable")
		}
	}
	if _, err := d.Exec(`UPDATE audit_database SET database_id='x'`); err == nil {
		t.Fatal("database identity changeable")
	}
}

func count(t *testing.T, d *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func cutoff() time.Time { return time.Now().Add(-MinRetentionDays * 24 * time.Hour) }

func TestPruneRemovesOnlyArchivedOldEntries(t *testing.T) {
	d := openDB(t)
	guards := triggerSQL(t, d)
	base := count(t, d, `SELECT COUNT(*) FROM audit_log`)
	var oldA, oldB []int64
	for i := 0; i < 3; i++ {
		oldA = append(oldA, add(t, d, tenantA, oldAt, "a.old", `{"note":"`+marker+`"}`))
		oldB = append(oldB, add(t, d, tenantB, oldAt, "b.old", `{}`))
	}
	recent := add(t, d, tenantA, "", "a.recent", `{}`)
	path, arch := writeArchive(t, d, ExportOptions{Scope: Scope{All: true}})
	// Entries the archive doesn't hold: written after the export, even with old times.
	late := add(t, d, tenantA, oldAt, "a.late", `{}`)
	lateB := add(t, d, tenantB, oldAt, "b.late", `{}`)

	// Dry run: verified, reported, nothing changed.
	res, err := Prune(ctx, d, PruneOptions{Archive: path, Scope: Scope{All: true}, Cutoff: cutoff()})
	if err != nil || res.Applied || res.Eligible != 6 || res.Kept != int64(base)+1 {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if n := count(t, d, `SELECT COUNT(*) FROM audit_log`); n != base+9 {
		t.Fatalf("dry run deleted: %d left", n)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var mu sync.Mutex
	var concurrent []int64
	written := make(chan error, 1)
	wg.Add(1)
	go func() { // entries written while the prune runs wait for it and survive
		defer wg.Done()
		for !stop.Load() {
			res, err := d.Exec(`INSERT INTO audit_log(at, tenant_id, actor_kind, action) VALUES(?, ?, 'user', 'during.prune')`, oldAt, tenantA)
			select {
			case written <- err:
			default:
			}
			if err != nil {
				t.Error(err)
				return
			}
			id, _ := res.LastInsertId()
			mu.Lock()
			concurrent = append(concurrent, id)
			mu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	if err := <-written; err != nil {
		t.Fatalf("the concurrent writer's first insert: %v", err)
	}
	res, err = Prune(ctx, d, PruneOptions{Archive: path, Scope: Scope{All: true}, Cutoff: cutoff(), Apply: true})
	stop.Store(true)
	wg.Wait()
	if err != nil || !res.Applied || res.Eligible != 6 || res.FirstID != oldA[0] || res.LastID != oldB[2] || res.FileSHA256 != arch.FileSHA256 {
		t.Fatalf("prune: %+v %v", res, err)
	}
	for _, id := range append(oldA, oldB...) {
		if count(t, d, `SELECT COUNT(*) FROM audit_log WHERE id=?`, id) != 0 {
			t.Fatalf("archived old entry %d kept", id)
		}
	}
	mu.Lock()
	survivors := append([]int64{recent, late, lateB}, concurrent...)
	mu.Unlock()
	if len(survivors) < 4 {
		t.Fatal("no concurrent writes happened")
	}
	for _, id := range survivors {
		if count(t, d, `SELECT COUNT(*) FROM audit_log WHERE id=?`, id) != 1 {
			t.Fatalf("entry %d not in the archive was removed", id)
		}
	}
	assertAppendOnly(t, d, guards)

	// Recorded: the ledger, an all-tenant entry and one per tenant, without content.
	if n := count(t, d, `SELECT COUNT(*) FROM audit_prunes WHERE archive_sha256=? AND all_tenants=1 AND rows=6 AND audit_id=?`, arch.FileSHA256, res.AuditID); n != 1 {
		t.Fatalf("ledger rows %d", n)
	}
	rows, _ := d.Query(`SELECT tenant_id, target, detail FROM audit_log WHERE action='audit.pruned' ORDER BY id`)
	var seen []string
	for rows.Next() {
		var tid int64
		var target, detail string
		rows.Scan(&tid, &target, &detail)
		if strings.Contains(detail, marker) || strings.Contains(detail, path) || target != arch.ArchiveID {
			t.Fatalf("prune record leaks: %s %s", target, detail)
		}
		seen = append(seen, fmt.Sprint(tid))
	}
	rows.Close()
	if strings.Join(seen, ",") != "0,10,11" {
		t.Fatalf("prune records for tenants %v", seen)
	}
	// IDs keep growing: nothing removed is ever reused.
	if next := add(t, d, tenantA, "", "after", `{}`); next <= res.AuditID || next <= oldB[2] {
		t.Fatalf("ID %d reused", next)
	}

	// Idempotent: the same archive again removes nothing and records nothing.
	before := count(t, d, `SELECT COUNT(*) FROM audit_log`)
	again, err := Prune(ctx, d, PruneOptions{Archive: path, Scope: Scope{All: true}, Cutoff: cutoff(), Apply: true})
	if err != nil || again.Applied || again.Eligible != 0 || again.AlreadyPruned != 6 || again.Kept != int64(base)+1 {
		t.Fatalf("second prune: %+v %v", again, err)
	}
	if count(t, d, `SELECT COUNT(*) FROM audit_log`) != before || count(t, d, `SELECT COUNT(*) FROM audit_prunes`) != 1 {
		t.Fatal("second prune changed something")
	}
	// A later all-tenant archive (covering what remains) prunes the late entries.
	path2, _ := writeArchive(t, d, ExportOptions{Scope: Scope{All: true}, AfterID: arch.ThroughID})
	if r, err := Prune(ctx, d, PruneOptions{Archive: path2, Scope: Scope{All: true}, Cutoff: cutoff(), Apply: true}); err != nil || r.Eligible == 0 {
		t.Fatalf("incremental prune: %+v %v", r, err)
	}
	if count(t, d, `SELECT COUNT(*) FROM audit_log WHERE id IN (?, ?)`, late, lateB) != 0 || count(t, d, `SELECT COUNT(*) FROM audit_log WHERE id=?`, recent) != 1 {
		t.Fatal("incremental prune removed the wrong entries")
	}
	assertAppendOnly(t, d, guards)
}

func TestPruneTenantScope(t *testing.T) {
	d := openDB(t)
	a := add(t, d, tenantA, oldAt, "a.old", `{}`)
	b := add(t, d, tenantB, oldAt, "b.old", `{}`)
	path, _ := writeArchive(t, d, ExportOptions{Scope: Scope{TenantID: tenantA, Tenant: "acme"}})
	res, err := Prune(ctx, d, PruneOptions{Archive: path, Scope: Scope{TenantID: tenantA}, Cutoff: cutoff(), Apply: true})
	if err != nil || res.Eligible != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if count(t, d, `SELECT COUNT(*) FROM audit_log WHERE id=?`, a) != 0 || count(t, d, `SELECT COUNT(*) FROM audit_log WHERE id=?`, b) != 1 {
		t.Fatal("tenant prune touched another tenant")
	}
	if count(t, d, `SELECT COUNT(*) FROM audit_log WHERE action='audit.pruned' AND tenant_id=?`, tenantA) != 1 {
		t.Fatal("tenant prune not recorded in the tenant's trail")
	}
}

func TestPruneRefusals(t *testing.T) {
	d := openDB(t)
	guards := triggerSQL(t, d)
	for i := 0; i < 3; i++ {
		add(t, d, tenantA, oldAt, "a.old", `{"note":"`+marker+`"}`)
		add(t, d, tenantB, oldAt, "b.old", `{}`)
	}
	pathA, _ := writeArchive(t, d, ExportOptions{Scope: Scope{TenantID: tenantA}})
	pathAll, _ := writeArchive(t, d, ExportOptions{Scope: Scope{All: true}})
	rawAll, _ := os.ReadFile(pathAll)
	var apiRaw bytes.Buffer
	Export(ctx, d, &apiRaw, ExportOptions{Scope: Scope{TenantID: tenantA}, Source: SourceAPI})

	// The same entries in another database (e.g. a copy rebuilt by hand).
	other := openDB(t)
	for i := 0; i < 3; i++ {
		add(t, other, tenantA, oldAt, "a.old", `{"note":"`+marker+`"}`)
		add(t, other, tenantB, oldAt, "b.old", `{}`)
	}
	otherPath, _ := writeArchive(t, other, ExportOptions{Scope: Scope{All: true}})

	lines := bytes.SplitAfter(rawAll, []byte("\n"))
	edited := append([][]byte(nil), lines...)
	for i := range edited {
		if bytes.Contains(edited[i], []byte(`"a.old"`)) {
			edited[i] = bytes.Replace(edited[i], []byte(`"a.old"`), []byte(`"a.new"`), 1)
			break
		}
	}

	total := count(t, d, `SELECT COUNT(*) FROM audit_log`)
	cases := []struct {
		name  string
		path  string
		scope Scope
	}{
		{"wrong tenant", pathA, Scope{TenantID: tenantB}},
		{"tenant archive for all", pathA, Scope{All: true}},
		{"all archive for a tenant", pathAll, Scope{TenantID: tenantA}},
		{"wrong database", otherPath, Scope{All: true}},
		{"api download", writePrivate(t, apiRaw.Bytes()), Scope{TenantID: tenantA}},
		{"truncated", writePrivate(t, rawAll[:len(rawAll)-10]), Scope{All: true}},
		{"no trailer", writePrivate(t, bytes.Join(lines[:len(lines)-2], nil)), Scope{All: true}},
		{"resealed edit", writePrivate(t, reseal(t, bytes.Join(edited, nil))), Scope{All: true}},
	}
	for _, c := range cases {
		res, err := Prune(ctx, d, PruneOptions{Archive: c.path, Scope: c.scope, Cutoff: cutoff(), Apply: true})
		if !errors.Is(err, ErrArchive) || res.Applied {
			t.Errorf("%s: %+v %v", c.name, res, err)
		}
		if n := count(t, d, `SELECT COUNT(*) FROM audit_log WHERE action NOT LIKE 'audit.%'`); n != total {
			t.Fatalf("%s deleted entries: %d left of %d", c.name, n, total)
		}
	}
	// Each refusal is audited, without the archive's path or contents.
	rows, _ := d.Query(`SELECT detail FROM audit_log WHERE action='audit.prune_refused'`)
	n := 0
	for rows.Next() {
		var detail string
		rows.Scan(&detail)
		n++
		for _, c := range cases {
			if strings.Contains(detail, marker) || strings.Contains(detail, c.path) {
				t.Fatalf("refusal record leaks: %s", detail)
			}
		}
	}
	rows.Close()
	if n != len(cases) {
		t.Fatalf("%d refusals recorded, want %d", n, len(cases))
	}
	if count(t, d, `SELECT COUNT(*) FROM audit_prunes`) != 0 {
		t.Fatal("refused prunes recorded in the ledger")
	}
	assertAppendOnly(t, d, guards)

	// A world-readable archive or a symlink to one is refused before anything is read.
	loose := filepath.Join(t.TempDir(), "loose.jsonl")
	os.WriteFile(loose, rawAll, 0o644)
	os.Chmod(loose, 0o644)
	if _, err := Prune(ctx, d, PruneOptions{Archive: loose, Scope: Scope{All: true}, Cutoff: cutoff(), Apply: true}); !errors.Is(err, ErrArchive) {
		t.Fatalf("loose archive: %v", err)
	}
	// Cutoff must be explicit and in the past.
	if _, err := Prune(ctx, d, PruneOptions{Archive: pathAll, Scope: Scope{All: true}, Apply: true}); err == nil {
		t.Fatal("prune without a cutoff")
	}
	if _, err := Prune(ctx, d, PruneOptions{Archive: pathAll, Scope: Scope{All: true}, Cutoff: time.Now().Add(time.Hour), Apply: true}); err == nil {
		t.Fatal("prune with a future cutoff")
	}
}

// An archive row missing from the database without a recorded prune is refused.
func TestPruneRefusesUnexplainedGaps(t *testing.T) {
	d := openDB(t)
	add(t, d, tenantA, oldAt, "a.old", `{}`)
	path, _ := writeArchive(t, d, ExportOptions{Scope: Scope{TenantID: tenantA}})
	// Remove the row behind the application's back (as someone with file access could).
	tx, _ := d.Begin()
	tx.Exec(`DROP TRIGGER audit_log_no_delete`)
	tx.Exec(`DELETE FROM audit_log WHERE tenant_id=?`, tenantA)
	tx.Exec(`CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END`)
	tx.Commit()
	if _, err := Prune(ctx, d, PruneOptions{Archive: path, Scope: Scope{TenantID: tenantA}, Cutoff: cutoff(), Apply: true}); !errors.Is(err, ErrArchive) {
		t.Fatalf("gap accepted: %v", err)
	}
}

// A failure after the delete guard is lifted rolls everything back.
func TestPruneFailureRollsBack(t *testing.T) {
	d := openDB(t)
	guards := triggerSQL(t, d)
	for i := 0; i < 3; i++ {
		add(t, d, tenantA, oldAt, "a.old", `{}`)
	}
	path, _ := writeArchive(t, d, ExportOptions{Scope: Scope{All: true}})
	total := count(t, d, `SELECT COUNT(*) FROM audit_log`)
	testHookAfterDrop = func() error { return errors.New("disk on fire") }
	defer func() { testHookAfterDrop = nil }()
	if _, err := Prune(ctx, d, PruneOptions{Archive: path, Scope: Scope{All: true}, Cutoff: cutoff(), Apply: true}); err == nil {
		t.Fatal("hook error swallowed")
	}
	if count(t, d, `SELECT COUNT(*) FROM audit_log`) != total || count(t, d, `SELECT COUNT(*) FROM audit_prunes`) != 0 {
		t.Fatal("failed prune changed the database")
	}
	assertAppendOnly(t, d, guards)
	testHookAfterDrop = nil
	if res, err := Prune(ctx, d, PruneOptions{Archive: path, Scope: Scope{All: true}, Cutoff: cutoff(), Apply: true}); err != nil || res.Eligible != 3 {
		t.Fatalf("retry after failure: %+v %v", res, err)
	}
	assertAppendOnly(t, d, guards)
}
