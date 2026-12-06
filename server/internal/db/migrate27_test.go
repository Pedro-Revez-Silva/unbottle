package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestSectionPlacementMigrationKeepsOverviewPlacementsAndOutlivesTheSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v26.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:26] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 26`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(5, 1, 'Before the upgrade', 'main', 'feature')`,
		`INSERT INTO sections(id, pr_id, position, title) VALUES(40, 5, 0, 'Schema')`,
		`INSERT INTO media(id, pr_id, kind, title) VALUES(7, 5, 'compare', 'Header')`,
		`INSERT INTO media(id, pr_id, kind, title) VALUES(8, 5, 'compare', 'Footer')`,
		`INSERT INTO media_placements(media_id, place, position) VALUES(7, 'overview', 1)`,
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
	var place string
	var position int
	if err := m.QueryRow(`SELECT place, position FROM media_placements WHERE media_id=7`).Scan(&place, &position); err != nil || place != "overview" || position != 1 {
		t.Fatalf("the Overview placement after the upgrade: %q %d %v", place, position, err)
	}
	if _, err := m.Exec(`INSERT INTO media_section_placements(media_id, section_id, position) VALUES(8, 99, 1)`); err == nil {
		t.Fatal("placed media in a section that does not exist")
	}
	if _, err := m.Exec(`INSERT INTO media_section_placements(media_id, section_id, position) VALUES(8, 40, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(`INSERT INTO media_placements(media_id, place, position) VALUES(8, 'overview', 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(`DELETE FROM media_placements WHERE media_id IN (SELECT id FROM media WHERE id=? AND pr_id=?)`, 8, 5); err != nil {
		t.Fatal(err)
	}
	var section sql.NullInt64
	if err := m.QueryRow(`SELECT section_id FROM media_section_placements WHERE media_id=8`).Scan(&section); err != nil || section.Int64 != 40 {
		t.Fatalf("the previous release's Overview removal touched the section placement: %+v %v", section, err)
	}
	if _, err := m.Exec(`DELETE FROM sections WHERE id=40`); err != nil {
		t.Fatal(err)
	}
	if err := m.QueryRow(`SELECT section_id, position FROM media_section_placements WHERE media_id=8`).Scan(&section, &position); err != nil || section.Valid || position != 1 {
		t.Fatalf("a placement whose section was removed: %+v %d %v; it should stay, naming no section", section, position, err)
	}
	if _, err := m.Exec(`DELETE FROM media WHERE id=8`); err != nil {
		t.Fatal(err)
	}
	var left int
	m.QueryRow(`SELECT COUNT(*) FROM media_section_placements`).Scan(&left)
	if left != 0 {
		t.Fatal("deleting the media left its section placement behind")
	}
}
