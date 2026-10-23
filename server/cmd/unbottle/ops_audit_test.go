package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

// The operator audit commands: export to a private, never-overwritten, verified archive;
// prune only with retention configured, only from such an archive, dry run by default.
func TestAuditExportAndPruneCommands(t *testing.T) {
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	t.Setenv("UNBOTTLE_AUDIT_RETENTION_DAYS", "")
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	sqlExec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	sqlExec(`INSERT INTO tenants(id, slug, kind) VALUES(10, 'acme', 'workos'), (11, 'beta', 'workos')`)
	for i := 0; i < 3; i++ {
		sqlExec(`INSERT INTO audit_log(at, tenant_id, actor_kind, action, detail) VALUES('2020-01-01T00:00:00.000Z', 10, 'user', 'acme.old', '{}')`)
		sqlExec(`INSERT INTO audit_log(at, tenant_id, actor_kind, action, detail) VALUES('2020-01-01T00:00:00.000Z', 11, 'user', 'beta.old', '{}')`)
	}
	sqlExec(`INSERT INTO audit_log(tenant_id, actor_kind, action) VALUES(10, 'user', 'acme.recent')`)
	ctx := context.Background()
	count := func(q string, args ...any) int {
		var n int
		d.QueryRow(q, args...).Scan(&n)
		return n
	}

	dir := t.TempDir()
	os.Chmod(dir, 0o700)
	out := filepath.Join(dir, "acme.jsonl")
	for _, bad := range [][]string{
		{"export", "--out", out},                              // no scope
		{"export", "--out", out, "--tenant", "acme", "--all"}, // two scopes
		{"export", "--tenant", "acme"},                        // no file
		{"export", "--out", out, "--tenant", "nope"},
		{"export", "--out", out, "--tenant", "acme", "--since", "yesterday"},
	} {
		if err := printAudit(ctx, bad); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
	if _, err := os.Lstat(out); err == nil {
		t.Fatal("rejected export left a file")
	}
	if err := printAudit(ctx, []string{"export", "--out", out, "--tenant", "acme"}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(out); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("archive: %v %v", st, err)
	}
	raw, _ := os.ReadFile(out)
	if strings.Contains(string(raw), "beta.old") || !strings.Contains(string(raw), "acme.old") {
		t.Fatal("tenant export has the wrong entries")
	}
	if err := printAudit(ctx, []string{"export", "--out", out, "--tenant", "acme"}); err == nil {
		t.Fatal("export overwrote an archive")
	}
	if after, _ := os.ReadFile(out); string(after) != string(raw) {
		t.Fatal("archive changed")
	}
	var target, detail string
	d.QueryRow(`SELECT target, detail FROM audit_log WHERE action='audit.exported' AND actor_kind='operator' AND tenant_id=10`).Scan(&target, &detail)
	if !strings.HasPrefix(target, "aud_") || strings.Contains(detail, dir) || !strings.Contains(detail, `"rows":4`) {
		t.Fatalf("export not audited properly: %q %s", target, detail)
	}
	if err := printAudit(ctx, []string{"verify", "--archive", out}); err != nil {
		t.Fatal(err)
	}

	// Retention is off by default; it has a floor; it must match the archive's scope.
	prune := []string{"prune", "--archive", out, "--tenant", "acme"}
	if err := printAudit(ctx, prune); err == nil || !strings.Contains(err.Error(), "kept forever") {
		t.Fatalf("prune with retention disabled: %v", err)
	}
	if err := printAudit(ctx, append(prune, "--retention-days", "7")); err == nil {
		t.Fatal("retention below the minimum accepted")
	}
	t.Setenv("UNBOTTLE_AUDIT_RETENTION_DAYS", "90")
	if err := printAudit(ctx, []string{"prune", "--archive", out, "--tenant", "beta", "--apply"}); err == nil {
		t.Fatal("prune with another tenant's scope accepted")
	}
	total := count(`SELECT COUNT(*) FROM audit_log WHERE action NOT LIKE 'audit.%'`)
	if err := printAudit(ctx, prune); err != nil { // dry run
		t.Fatal(err)
	}
	if count(`SELECT COUNT(*) FROM audit_log WHERE action NOT LIKE 'audit.%'`) != total {
		t.Fatal("dry run removed entries")
	}
	if err := printAudit(ctx, append(prune, "--apply")); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT COUNT(*) FROM audit_log WHERE action='acme.old'`) != 0 || count(`SELECT COUNT(*) FROM audit_log WHERE action='beta.old'`) != 3 ||
		count(`SELECT COUNT(*) FROM audit_log WHERE action='acme.recent'`) != 1 {
		t.Fatal("prune removed the wrong entries")
	}
	if count(`SELECT COUNT(*) FROM audit_prunes WHERE tenant_id=10 AND rows=3`) != 1 {
		t.Fatal("prune not in the ledger")
	}
	if err := printAudit(ctx, append(prune, "--apply")); err != nil { // idempotent
		t.Fatal(err)
	}
	if count(`SELECT COUNT(*) FROM audit_prunes`) != 1 {
		t.Fatal("repeated prune recorded again")
	}
	if _, err := d.Exec(`DELETE FROM audit_log`); err == nil {
		t.Fatal("audit log no longer append-only")
	}
	// The listing still works.
	if err := printAudit(ctx, []string{"--tenant", "acme", "--limit", "5"}); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.VerifyFile(out); err != nil {
		t.Fatal("archive damaged by prune:", err)
	}
}
