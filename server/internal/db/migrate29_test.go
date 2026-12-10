package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestPRDiffStatsMigrationLeavesExistingPRsWithoutStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v28.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:28] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 28`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref, head_sha) VALUES(5, 1, 'Before the upgrade', 'main', 'feature', 'abc')`,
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
	var version, files, adds, dels int
	if err := m.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("user_version %d, want %d (%v)", version, len(migrations), err)
	}
	var title, head, sha string
	if err := m.QueryRow(`SELECT title, head_sha, stats_files, stats_adds, stats_dels, stats_sha FROM prs WHERE id=5`).Scan(&title, &head, &files, &adds, &dels, &sha); err != nil {
		t.Fatal(err)
	}
	if title != "Before the upgrade" || head != "abc" || files != 0 || adds != 0 || dels != 0 || sha != "" {
		t.Fatalf("after the upgrade: %q %q %d +%d -%d %q", title, head, files, adds, dels, sha)
	}
}
