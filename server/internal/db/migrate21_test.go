package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestChecksMigrationAddsReportsThatFollowTheirRepository(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v20.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:20] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 20`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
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
	var version int
	m.QueryRow(`PRAGMA user_version`).Scan(&version)
	if version != len(migrations) || version != 21 {
		t.Fatalf("user_version %d, want 21", version)
	}
	sha := "0123456789abcdef0123456789abcdef01234567"
	if _, err := m.Exec(`INSERT INTO check_reports(repo_id, commit_sha, name, status) VALUES(1, ?, 'tests', 'running')`, sha); err != nil {
		t.Fatal(err)
	}
	var annotations, created string
	m.QueryRow(`SELECT annotations, created_at FROM check_reports`).Scan(&annotations, &created)
	if annotations != "[]" || created == "" {
		t.Fatalf("defaults: %q %q", annotations, created)
	}
	if _, err := m.Exec(`INSERT INTO check_reports(repo_id, commit_sha, name, status) VALUES(1, ?, 'tests', 'green')`, sha); err == nil {
		t.Fatal("an unknown status was stored")
	}
	if _, err := m.Exec(`INSERT INTO check_reports(repo_id, commit_sha, name, status) VALUES(99, ?, 'tests', 'passed')`, sha); err == nil {
		t.Fatal("a report for a missing repository was stored")
	}
	if _, err := m.Exec(`DELETE FROM repos WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	var n int
	m.QueryRow(`SELECT COUNT(*) FROM check_reports`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d reports outlived their repository", n)
	}
}
