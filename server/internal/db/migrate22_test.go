package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestSecretFilesMigrationAddsAnEmptyTableTiedToItsRepository(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v21.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:21] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 21`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x'), (2, 10, 'other', '', 'local', 'store/y')`,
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
	var v, rows int
	m.QueryRow(`PRAGMA user_version`).Scan(&v)
	m.QueryRow(`SELECT COUNT(*) FROM secret_files`).Scan(&rows)
	if v != len(migrations) || rows != 0 {
		t.Fatalf("user_version %d, %d secret files", v, rows)
	}
	insert := `INSERT INTO secret_files(repo_id, tenant_id, path, version, size, deleted, sealed, created_by, created_at) VALUES(?, 10, ?, ?, ?, ?, ?, 7, 1)`
	for _, ok := range [][]any{{1, "a.env", 1, 3, 0, []byte("sealed")}, {1, "a.env", 2, 0, 1, nil}, {2, "a.env", 1, 0, 0, []byte{}}} {
		if _, err := m.Exec(insert, ok...); err != nil {
			t.Fatalf("%v: %v", ok, err)
		}
	}
	for _, bad := range [][]any{{1, "a.env", 1, 3, 0, []byte("again")}, {1, "b.env", 1, 3, 1, []byte("a removal with content")}, {1, "c.env", 1, 0, 0, nil}, {9, "d.env", 1, 0, 0, []byte("x")}} {
		if _, err := m.Exec(insert, bad...); err == nil {
			t.Fatalf("%v was accepted", bad)
		}
	}
	if _, err := m.Exec(`DELETE FROM repos WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	m.QueryRow(`SELECT COUNT(*) FROM secret_files`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("%d secret files left after their repository was deleted", rows)
	}
}
