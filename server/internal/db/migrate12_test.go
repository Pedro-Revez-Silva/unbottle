package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// Viewed and last-reviewed state moves from GitHub logins to local user IDs only where the
// login names exactly one active, GitHub-verified account that belongs to the repository's
// tenant (or is a pre-WorkOS account); the shared empty key, ambiguous, unknown, foreign
// and older-than-the-link rows are dropped rather than given to someone.
func TestReviewStateMigrationMapsOnlyUnambiguousAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v11.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:11] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 11`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a'), (11, 'beta', 'workos', 'org_b')`,
		// 1 alice: acme member, linked. 2/3 Bob and bob: ambiguous. 4 carol: beta member only.
		// 5 dave: unlinked. 6 dev: the dev account. 7 erin: re-linked after the review.
		// 8 frank: pre-WorkOS (compat) account. 9 gone: deleted.
		`INSERT INTO users(id, github_id, login, status, github_linked_at) VALUES
		   (1, 101, 'alice', 'active', '2026-01-01T00:00:00Z'), (2, 102, 'Bob', 'active', ''), (3, 103, 'bob', 'active', ''),
		   (4, 104, 'carol', 'active', ''), (5, NULL, 'dave', 'active', ''), (6, NULL, 'dev', 'active', ''),
		   (7, 107, 'erin', 'active', '2026-06-01T00:00:00Z'), (8, 108, 'frank', 'active', '2020-01-01T00:00:00Z'), (9, 109, 'gone', 'deleted', '')`,
		`INSERT INTO kv(key, value) VALUES('dev_user_id', '6')`,
		`INSERT INTO tenant_members(tenant_id, user_id) VALUES(10, 1), (10, 2), (10, 3), (11, 4), (10, 5), (3, 6), (10, 7), (2, 8), (10, 9)`,
		`INSERT INTO repos(id, tenant_id, name, source, mirror) VALUES(1, 10, 'app', '/x', 'm1'), (2, 3, 'dev', '/y', 'm2')`,
		`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(1, 1, 'T', 'main', 'feat'), (2, 2, 'D', 'main', 'feat')`,
		`INSERT INTO viewed(pr_id, user, hunk_id) VALUES (1, 'ALICE', 'h1'), (1, 'bob', 'h2'), (1, '', 'h3'), (1, 'carol', 'h4'),
		   (1, 'dave', 'h5'), (1, 'nobody', 'h6'), (2, 'dev', 'h7'), (1, 'frank', 'h8'), (1, 'gone', 'h9'), (1, 'dev', 'h10')`,
		`INSERT INTO reviews(pr_id, user, head_sha, at) VALUES (1, 'alice', 'a1', '2026-02-01T00:00:00Z'), (1, 'erin', 'e1', '2026-05-01T00:00:00Z'),
		   (1, '', 'x1', '2026-02-01T00:00:00Z'), (2, 'dev', 'd1', '2026-02-01T00:00:00Z'), (1, 'frank', 'f1', '2026-02-01T00:00:00Z')`,
		`INSERT INTO sync_jobs(id, kind, pr_id, entity, actor, actor_id, state) VALUES(1, 'viewed.set', 1, 'viewed:1:alice', 'alice', 1, 'queued')`,
		`INSERT INTO sync_job_keys(job_id, key) VALUES(1, 'viewed:1:alice')`,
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
	set := func(q string) map[string]bool {
		rows, err := m.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var a, b string
			rows.Scan(&a, &b)
			out[a+"="+b] = true
		}
		return out
	}
	viewed := set(`SELECT hunk_id, user_id FROM viewed`)
	want := map[string]bool{"h1=1": true, "h7=6": true, "h8=8": true}
	if fmt.Sprint(viewed) != fmt.Sprint(want) {
		t.Fatalf("viewed after migration: %v, want %v", viewed, want)
	}
	reviewed := set(`SELECT head_sha, user_id FROM reviews`)
	want = map[string]bool{"a1=1": true, "d1=6": true, "f1=8": true}
	if fmt.Sprint(reviewed) != fmt.Sprint(want) {
		t.Fatalf("last reviewed after migration: %v, want %v", reviewed, want)
	}
	var entity, key, detail string
	m.QueryRow(`SELECT entity FROM sync_jobs WHERE id=1`).Scan(&entity)
	m.QueryRow(`SELECT key FROM sync_job_keys WHERE job_id=1`).Scan(&key)
	if entity != "viewed:1:u1" || key != entity {
		t.Fatalf("queued viewed job not re-keyed by user: %q %q", entity, key)
	}
	m.QueryRow(`SELECT detail FROM audit_log WHERE action='review_state.migrated'`).Scan(&detail)
	if detail != `{"viewedKept":3,"viewedDropped":7,"reviewedKept":3,"reviewedDropped":2}` {
		t.Fatalf("migration counts not audited: %s", detail)
	}
	var transport string
	var dest int64
	m.QueryRow(`SELECT transport FROM repos WHERE id=1`).Scan(&transport)
	m.QueryRow(`SELECT dest_github_repo_id FROM sync_jobs WHERE id=1`).Scan(&dest)
	if transport != "user" || dest != 0 {
		t.Fatalf("defaults: transport %q dest %d", transport, dest)
	}
	// Deleting an account removes its state; it can't be inherited by a later account.
	if _, err := m.Exec(`DELETE FROM users WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	var n int
	m.QueryRow(`SELECT COUNT(*) FROM viewed WHERE user_id=1`).Scan(&n)
	if n != 0 {
		t.Fatal("viewed state outlived its account")
	}
}
