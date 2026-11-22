package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestChangesMigrationKeepsExistingDataAndCascades(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v17.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:17] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 17`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, mirror) VALUES(1, 10, 'notes', '', 'store/x')`,
		`INSERT INTO repos(id, tenant_id, name, source, mirror) VALUES(2, 10, 'other', '', 'store/y')`,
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
	var v, repos int
	m.QueryRow(`PRAGMA user_version`).Scan(&v)
	m.QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&repos)
	if v != 18 || repos != 2 {
		t.Fatalf("version %d, repos %d", v, repos)
	}
	for _, q := range []string{
		`INSERT INTO change_stores(repo_id, path, created_at) VALUES(1, 'change-stores/a.git', 't')`,
		`INSERT INTO changes(id, tenant_id, repo_id, target, owner_id, title, base, head, created_at, updated_at) VALUES('ch_a', 10, 1, 'main', 1, 'x', 'b', 'h', 't', 't'), ('ch_b', 10, 2, 'main', 1, 'y', 'b', 'h', 't', 't')`,
		`INSERT INTO change_paths(change_id, repo_id, target, path) VALUES('ch_a', 1, 'main', 'a.txt'), ('ch_b', 2, 'main', 'a.txt')`,
		`INSERT INTO change_idempotency(repo_id, user_id, key, request_hash, status, response, created_at) VALUES(1, 1, 'k', 'h', 201, '{}', 't')`,
		`INSERT INTO change_refreshes(repo_id, target) VALUES(1, 'main'), (2, 'main')`,
	} {
		if _, err := m.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var state, landing string
	var landingBy int
	m.QueryRow(`SELECT state, landing, landing_by FROM changes WHERE id='ch_a'`).Scan(&state, &landing, &landingBy)
	if state != "open" || landing != "" || landingBy != 0 {
		t.Fatalf("defaults: state %q landing %q by %d", state, landing, landingBy)
	}
	if _, err := m.Exec(`INSERT INTO changes(id, tenant_id, repo_id, target, owner_id, title, base, head, created_at, updated_at) VALUES('ch_c', 99, 1, 'main', 1, 'x', 'b', 'h', 't', 't')`); err == nil {
		t.Fatal("a change of an unknown tenant was accepted")
	}
	if _, err := m.Exec(`DELETE FROM repos WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	var left int
	m.QueryRow(`SELECT (SELECT COUNT(*) FROM changes) + (SELECT COUNT(*) FROM change_paths) + (SELECT COUNT(*) FROM change_stores) + (SELECT COUNT(*) FROM change_idempotency) + (SELECT COUNT(*) FROM change_refreshes)`).Scan(&left)
	if left != 3 {
		t.Fatalf("deleting a repository left %d rows of its changes (want only the other repository's 3)", left)
	}
}
