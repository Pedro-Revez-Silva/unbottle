package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// A database from before tenancy: everything moves to the quarantined legacy tenant, child
// rows survive the table rebuilds, ownership is bound by login only where unambiguous, and
// GitHub IDs become unique per PR.
func TestTenancyMigrationQuarantinesLegacyData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:9] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 9`,
		`INSERT INTO repos(id, name, source, github_owner, github_repo) VALUES(1, 'web', 'https://github.com/o/web.git', 'o', 'web'), (2, 'scratch', '/srv/scratch', '', '')`,
		`INSERT INTO users(id, github_id, login) VALUES(1, 101, 'alice'), (2, 102, 'Bob'), (3, 103, 'bob')`,
		`INSERT INTO sessions(id_hash, user_id, csrf, expires_at) VALUES('h1', 1, 'c', '2999-01-01T00:00:00Z')`,
		`INSERT INTO api_tokens(user_id, name, hash, prefix) VALUES(1, 'cli', 'th', 'unbottle_x')`,
		`INSERT INTO repo_access(user_id, repo, perm, verified_at) VALUES(1, 'o/web', 3, 1)`,
		`INSERT INTO prs(id, repo_id, title, author, base_ref, head_ref, github_number) VALUES(1, 1, 'Legacy', 'alice', 'main', 'feat', 7)`,
		`INSERT INTO comments(id, pr_id, author, body, pending, github_id) VALUES(1, 1, 'alice', 'mine', 1, 0), (2, 1, 'bob', 'ambiguous login', 0, 555)`,
		`INSERT INTO sync_jobs(kind, pr_id, entity, actor) VALUES('comment.create', 1, 'comment:1', 'alice')`,
		`INSERT INTO media(pr_id, kind) VALUES(1, 'image')`,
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
	one := func(q string, args ...any) any {
		var v any
		if err := m.QueryRow(q, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return v
	}
	if one(`SELECT COUNT(*) FROM repos WHERE tenant_id=1`) != int64(2) || one(`SELECT authority FROM repos WHERE id=2`) != "local" || one(`SELECT mirror FROM repos WHERE id=1`) != "web" {
		t.Fatal("legacy repositories not quarantined as they were")
	}
	if one(`SELECT COUNT(*) FROM prs`) != int64(1) || one(`SELECT COUNT(*) FROM comments`) != int64(2) || one(`SELECT COUNT(*) FROM media`) != int64(1) || one(`SELECT COUNT(*) FROM sessions`) != int64(1) {
		t.Fatal("rebuilding tables lost child rows")
	}
	if one(`SELECT author_id FROM comments WHERE id=1`) != int64(1) || one(`SELECT author_id FROM prs WHERE id=1`) != int64(1) {
		t.Fatal("unambiguous login not bound")
	}
	if one(`SELECT author_id FROM comments WHERE id=2`) != int64(0) {
		t.Fatal("ambiguous login (Bob/bob) bound to an account")
	}
	if one(`SELECT actor_id FROM sync_jobs`) != int64(1) || one(`SELECT actor_github_id FROM sync_jobs`) != int64(101) || one(`SELECT tenant_id FROM sync_jobs`) != int64(1) {
		t.Fatal("sync job not bound to its actor and tenant")
	}
	if one(`SELECT tenant_id FROM sessions`) != int64(2) || one(`SELECT tenant_id FROM api_tokens`) != int64(2) || one(`SELECT expires_at FROM api_tokens`) == "" {
		t.Fatal("existing sessions and tokens not bound to the compatibility tenant with an expiry")
	}
	if one(`SELECT COUNT(*) FROM sqlite_master WHERE name='repo_access'`) != int64(0) {
		t.Fatal("unbound repository access cache kept")
	}
	// The same GitHub comment ID can exist on another PR (another tenant's import).
	if _, err := m.Exec(`INSERT INTO repos(id, tenant_id, name, source) VALUES(9, 3, 'web', '/x')`); err != nil {
		t.Fatalf("same repository name in another tenant: %v", err)
	}
	if _, err := m.Exec(`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(9, 9, 'other', 'main', 'feat')`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(`INSERT INTO comments(pr_id, body, github_id) VALUES(9, 'x', 555)`); err != nil {
		t.Fatalf("GitHub ID unique across PRs: %v", err)
	}
	if _, err := m.Exec(`INSERT INTO comments(pr_id, body, github_id) VALUES(1, 'dup', 555)`); err == nil {
		t.Fatal("duplicate GitHub ID within a PR accepted")
	}
	// The audit log is append-only for the application.
	if _, err := m.Exec(`INSERT INTO audit_log(actor_kind, action) VALUES('system', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(`UPDATE audit_log SET action='y'`); err == nil {
		t.Fatal("audit log updated")
	}
	if _, err := m.Exec(`DELETE FROM audit_log`); err == nil {
		t.Fatal("audit log deleted")
	}
	// Migration 11: legacy repositories keep their own (unique) mirror and have no recorded
	// GitHub identity; two repositories can't share a mirror; authorship keeps the numeric
	// GitHub ID of bound authors.
	if one(`SELECT github_repo_id FROM repos WHERE id=1`) != int64(0) || one(`SELECT author_github_id FROM comments WHERE id=1`) != int64(101) {
		t.Fatal("migration 11 bindings")
	}
	if _, err := m.Exec(`UPDATE repos SET mirror='web' WHERE id=9`); err == nil {
		t.Fatal("two repositories share a mirror")
	}
	if one(`SELECT version FROM tenant_members WHERE user_id=1`) != int64(0) {
		t.Fatal("membership versions")
	}
	var fk int
	m.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	if fk != 1 {
		t.Fatal("foreign keys left disabled after migrating")
	}
}
