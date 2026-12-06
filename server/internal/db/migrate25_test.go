package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestMediaPlacementMigrationKeepsMediaAndFollowsItsDeletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v24.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:24] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 24`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(5, 1, 'Before the upgrade', 'main', 'feature')`,
		`INSERT INTO media(id, pr_id, kind, title) VALUES(7, 5, 'compare', 'Header')`,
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
	var placed int
	m.QueryRow(`SELECT COUNT(*) FROM media_placements`).Scan(&placed)
	if placed != 0 {
		t.Fatalf("the upgrade placed %d media; existing media stays only in the media library", placed)
	}
	if _, err := m.Exec(`INSERT INTO media_placements(media_id, place, position) VALUES(7, 'overview', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(`INSERT INTO media_placements(media_id, place, position) VALUES(99, 'overview', 2)`); err == nil {
		t.Fatal("placed media that does not exist")
	}
	if _, err := m.Exec(`DELETE FROM media WHERE id=7`); err != nil {
		t.Fatal(err)
	}
	m.QueryRow(`SELECT COUNT(*) FROM media_placements`).Scan(&placed)
	if placed != 0 {
		t.Fatal("removing a media item left its placement behind")
	}
}
