package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// A lab created before the integration head existed starts at integration version 1 =
// its channel's first (empty) revision; its revisions and changes stay channel-based.
func TestLabIntegrationMigrationStartsAtChannelOrigin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v16.db")
	d, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)", path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:16] {
		if _, err := d.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 16`,
		`INSERT INTO tenants(id, slug, kind, workos_org_id) VALUES(10, 'acme', 'workos', 'org_a')`,
		`INSERT INTO repos(id, tenant_id, name, source, mirror) VALUES(1, 10, 'notes', '', 'store/x')`,
		`INSERT INTO lab_labs(id, tenant_id, repo_id, created_by, created_at, channel_version, channel_revision, channel_updated_at) VALUES(5, 10, 1, 1, '2026-10-26T00:00:00.000Z', 2, 'lrev_two', 't')`,
		`INSERT INTO lab_revisions(id, lab_id, kind, manifest, manifest_hash, file_count, total_bytes, created_by, created_at) VALUES
		   ('lrev_one', 5, 'channel', '[]', 'h', 0, 0, 1, 't'), ('lrev_two', 5, 'candidate', '[]', 'h', 0, 0, 1, 't')`,
		`INSERT INTO lab_channel_history(lab_id, version, revision_id, at) VALUES(5, 1, 'lrev_one', 't'), (5, 2, 'lrev_two', 't')`,
		`INSERT INTO lab_changes(id, lab_id, owner_id, title, base_version, base_revision, head, head_saved_at, created_at) VALUES('chg_a', 5, 1, 'x', 1, 'lrev_one', 'lrev_one', 't', 't')`,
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
	var v int
	var rev, hist, revKind, chKind, workflow string
	m.QueryRow(`SELECT integration_version, integration_revision, workflow FROM lab_labs WHERE id=5`).Scan(&v, &rev, &workflow)
	m.QueryRow(`SELECT revision_id FROM lab_integration_history WHERE lab_id=5 AND version=1`).Scan(&hist)
	m.QueryRow(`SELECT base_kind FROM lab_revisions WHERE id='lrev_two'`).Scan(&revKind)
	m.QueryRow(`SELECT base_kind FROM lab_changes WHERE id='chg_a'`).Scan(&chKind)
	if workflow != "checkpoints" || v != 1 || rev != "lrev_one" || hist != "lrev_one" || revKind != "channel" || chKind != "channel" {
		t.Fatalf("migrated: v=%d rev=%q hist=%q revKind=%q chKind=%q", v, rev, hist, revKind, chKind)
	}
}
