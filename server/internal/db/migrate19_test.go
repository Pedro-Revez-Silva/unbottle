package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestVisibilityMigrationKeepsRepositoriesPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v18.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:18] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 18`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO repos(id, tenant_id, name, source, github_owner, github_repo, mirror) VALUES(2, 10, 'app', 'https://github.com/o/app.git', 'o', 'app', 'store/y')`,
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
	rows, err := m.Query(`SELECT id, visibility, published_store FROM repos ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var id int
		var v, store string
		rows.Scan(&id, &v, &store)
		got = append(got, fmt.Sprintf("%d:%s:%q", id, v, store))
	}
	rows.Close()
	if fmt.Sprint(got) != `[1:private:"" 2:private:""]` {
		t.Fatalf("migrated repositories: %v", got)
	}
	var n int
	if err := m.QueryRow(`SELECT COUNT(*) FROM published_branches`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("published branches: %d %v", n, err)
	}
	if _, err := m.Exec(`INSERT INTO published_branches(repo_id, name, tip, published_by) VALUES(1, 'main', 'abc', 7)`); err != nil {
		t.Fatal(err)
	}
	var at string
	m.QueryRow(`SELECT published_at FROM published_branches WHERE repo_id=1 AND name='main'`).Scan(&at)
	if at == "" {
		t.Fatal("publication time not recorded")
	}
	if _, err := m.Exec(`INSERT INTO published_branches(repo_id, name, tip) VALUES(1, 'main', 'def')`); err == nil {
		t.Fatal("a branch published twice")
	}
	if _, err := m.Exec(`INSERT INTO published_branches(repo_id, name) VALUES(1, 'other')`); err == nil {
		t.Fatal("a publication without its commit")
	}
	if _, err := m.Exec(`INSERT INTO published_branches(repo_id, name, tip) VALUES(99, 'main', 'abc')`); err == nil {
		t.Fatal("a publication for a missing repository")
	}
	m.Exec(`UPDATE repos SET published_store='store/p' WHERE id=1`)
	if _, err := m.Exec(`UPDATE repos SET published_store='store/p' WHERE id=2`); err == nil {
		t.Fatal("two repositories share a published store")
	}
	if _, err := m.Exec(`UPDATE repos SET visibility='public' WHERE id=2`); err != nil {
		t.Fatalf("a later visibility value refused by the schema: %v", err)
	}
	m.Exec(`DELETE FROM repos WHERE id=1`)
	m.QueryRow(`SELECT COUNT(*) FROM published_branches`).Scan(&n)
	if n != 0 {
		t.Fatal("deleting a repository kept its publications")
	}
	var v int
	m.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != len(migrations) {
		t.Fatalf("user_version %d", v)
	}
}
