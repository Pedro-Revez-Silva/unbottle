package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestRequiredChecksMigrationGivesEveryExistingRuleNone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v23.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:23] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 23`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO branch_protections(tenant_id, repo_id, pattern, required_approvals) VALUES(10, 1, 'main', 1)`,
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
	if version != len(migrations) {
		t.Fatalf("user_version %d, want %d", version, len(migrations))
	}
	var existing string
	var approvals int
	if err := m.QueryRow(`SELECT required_checks, required_approvals FROM branch_protections WHERE pattern='main'`).Scan(&existing, &approvals); err != nil {
		t.Fatal(err)
	}
	if existing != "[]" || approvals != 1 {
		t.Fatalf("an existing rule after the migration: required_checks %q, approvals %d; want [] and 1", existing, approvals)
	}
	if _, err := m.Exec(`INSERT INTO branch_protections(tenant_id, repo_id, pattern) VALUES(10, 1, 'release/*')`); err != nil {
		t.Fatal(err)
	}
	var added string
	m.QueryRow(`SELECT required_checks FROM branch_protections WHERE pattern='release/*'`).Scan(&added)
	if added != "[]" {
		t.Fatalf("a new rule's default: %q", added)
	}
}
