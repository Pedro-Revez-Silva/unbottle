package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// Merge intents still pending from before claims existed keep their recovery (marked
// 'legacy', so the branch decides); settled ones are untouched.
func TestMergeIntentClaimMigrationKeepsLegacyRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v14.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:14] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 14`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, mirror) VALUES(1, 10, 'notes', '', 'store/x')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(1, 1, 'T', 'main', 'feat')`,
		`INSERT INTO native_merges(id, tenant_id, repo_id, pr_id, method, base_ref, old_base, head_sha, new_sha, state) VALUES
		   (1, 10, 1, 1, 'merge', 'refs/heads/main', 'a', 'b', 'c', 'pending'),
		   (2, 10, 1, 1, 'merge', 'refs/heads/main', 'a', 'b', 'c', 'done'),
		   (3, 10, 1, 1, 'merge', 'refs/heads/main', 'a', 'b', 'c', 'abandoned')`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	d.Close()
	m, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for id, want := range map[int]string{1: "legacy", 2: "", 3: ""} {
		var got string
		if err := m.QueryRow(`SELECT claimed_at FROM native_merges WHERE id=?`, id).Scan(&got); err != nil || got != want {
			t.Fatalf("intent %d claimed_at %q (%v), want %q", id, got, err, want)
		}
	}
}
