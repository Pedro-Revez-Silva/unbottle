package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestTextRevisionMigrationStartsAtOneAndCountsEveryTextWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v22.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:22] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 22`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO prs(id, repo_id, title, body, base_ref, head_ref) VALUES(5, 1, 'Before the upgrade', 'Old text', 'main', 'feature')`,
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
	var title string
	var revision int
	if err := m.QueryRow(`SELECT title, text_revision FROM prs WHERE id=5`).Scan(&title, &revision); err != nil {
		t.Fatal(err)
	}
	if title != "Before the upgrade" || revision != 1 {
		t.Fatalf("migrated PR: %q at revision %d", title, revision)
	}
	olderBinaryUpdate := `UPDATE prs SET title=?, body=?, state=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`
	if _, err := m.Exec(olderBinaryUpdate, "Before the upgrade", "Old text", "closed", 5); err != nil {
		t.Fatal(err)
	}
	if err := m.QueryRow(`SELECT text_revision FROM prs WHERE id=5`).Scan(&revision); err != nil || revision != 1 {
		t.Fatalf("rewriting the same text: revision %d %v", revision, err)
	}
	if _, err := m.Exec(olderBinaryUpdate, "Before the upgrade", "Edited by an older binary after a rollback", "open", 5); err != nil {
		t.Fatal(err)
	}
	if err := m.QueryRow(`SELECT text_revision FROM prs WHERE id=5`).Scan(&revision); err != nil || revision != 2 {
		t.Fatalf("an older binary's text edit: revision %d %v", revision, err)
	}
	if _, err := m.Exec(`INSERT INTO prs(repo_id, title, base_ref, head_ref) VALUES(1, 'Written by code that predates the column', 'main', 'other')`); err != nil {
		t.Fatal(err)
	}
	if err := m.QueryRow(`SELECT text_revision FROM prs WHERE head_ref='other'`).Scan(&revision); err != nil || revision != 1 {
		t.Fatalf("insert without the column: revision %d %v", revision, err)
	}
	var v int
	if err := m.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("user_version %d, want %d (%v)", v, len(migrations), err)
	}
}
