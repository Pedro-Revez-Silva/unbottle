package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestChangeReviewMigrationLeavesPullRequestsUnlinked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v19.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:19] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 19`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(1, 1, 'Feature', 'main', 'feat'), (2, 1, 'Other', 'main', 'other')`,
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
	var linked int
	m.QueryRow(`SELECT COUNT(*) FROM prs WHERE change_id IS NOT NULL OR change_head<>'' OR change_saves<>0`).Scan(&linked)
	if linked != 0 {
		t.Fatalf("%d existing pull requests linked to a change", linked)
	}
	if _, err := m.Exec(`UPDATE prs SET change_id='ch_1' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(`UPDATE prs SET change_id='ch_1' WHERE id=2`); err == nil {
		t.Fatal("two pull requests review the same change")
	}
	var v int
	m.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != len(migrations) {
		t.Fatalf("user_version %d", v)
	}
}
