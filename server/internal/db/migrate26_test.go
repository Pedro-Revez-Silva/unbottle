package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestSectionIDsAreNeverHandedOutAgainAfterTheUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v25.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:25] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 25`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, authority, mirror) VALUES(1, 10, 'notes', '', 'local', 'store/x')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(5, 1, 'Walkthrough', 'main', 'feature')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(6, 1, 'Another', 'main', 'other')`,
		`INSERT INTO sections(id, pr_id, position, title, body) VALUES(40, 5, 0, 'Schema', 'Read first')`,
		`INSERT INTO sections(id, pr_id, position, title, body) VALUES(41, 5, 1, 'Handlers', '')`,
		`INSERT INTO section_hunks(pr_id, hunk_id, section_id, position, file_path) VALUES(5, 'h1', 40, 0, 'a.sql')`,
		`INSERT INTO section_hunks(pr_id, hunk_id, section_id, position, file_path) VALUES(5, 'h2', 41, 0, 'b.go')`,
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
	type kept struct {
		id, pr, position  int64
		title, body, hunk string
	}
	var got []kept
	rows, err := m.Query(`SELECT s.id, s.pr_id, s.position, s.title, s.body, sh.hunk_id FROM sections s JOIN section_hunks sh ON sh.section_id=s.id ORDER BY s.id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k kept
		if err := rows.Scan(&k.id, &k.pr, &k.position, &k.title, &k.body, &k.hunk); err != nil {
			t.Fatal(err)
		}
		got = append(got, k)
	}
	rows.Close()
	want := []kept{{40, 5, 0, "Schema", "Read first", "h1"}, {41, 5, 1, "Handlers", "", "h2"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("sections after the upgrade: %v, want %v", got, want)
	}
	if _, err := m.Exec(`DELETE FROM sections WHERE id=41`); err != nil {
		t.Fatal(err)
	}
	var orphans int
	m.QueryRow(`SELECT COUNT(*) FROM section_hunks WHERE section_id=41`).Scan(&orphans)
	if orphans != 0 {
		t.Fatal("deleting a section left its hunk assignments behind")
	}
	res, err := m.Exec(`INSERT INTO sections(pr_id, position, title) VALUES(6, 0, 'Recreated')`)
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := res.LastInsertId(); id != 42 {
		t.Fatalf("a new section got id %d after section 41 was deleted, want 42: a deleted section's id must not be handed out again", id)
	}
	if _, err := m.Exec(`DELETE FROM prs WHERE id=5`); err != nil {
		t.Fatal(err)
	}
	var left int
	m.QueryRow(`SELECT COUNT(*) FROM sections WHERE pr_id=5`).Scan(&left)
	if left != 0 {
		t.Fatal("deleting a PR left its sections behind")
	}
}
