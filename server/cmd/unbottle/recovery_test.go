package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

func recoveryFixture(t *testing.T) *sql.DB {
	t.Helper()
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	_, err = d.Exec(`
INSERT INTO tenants(id,slug,kind,workos_org_id) VALUES(4,'company','workos','org_fixture');
INSERT INTO users(id,workos_user_id,github_id,login) VALUES(1,'user_fixture',42,'fixture'),(2,'user_removed',NULL,'');
INSERT INTO tenant_members(tenant_id,user_id,status,verified_at,version) VALUES
 (4,1,'active',1234567,9),(4,2,'removed',1234567,7),(2,1,'active',333,1);
INSERT INTO sessions(id_hash,user_id,tenant_id,csrf,expires_at,validated_at) VALUES
 ('workos-session',1,4,'fixture','2100-01-01T00:00:00Z',1234567),
 ('compat-session',1,2,'fixture','2100-01-01T00:00:00Z',333);
INSERT INTO repos(id,tenant_id,name,source,authority,mirror) VALUES
 (1,4,'github-repo','fixture','github','store/recovery-gh'),
 (2,4,'native-repo','fixture','local','store/recovery-native');
INSERT INTO repo_grants(tenant_id,user_id,repo_id,perm,source,github_id,verified_at) VALUES
 (4,1,1,4,'github',42,1234567),(4,1,2,4,'local',0,1234567);
`)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRecoveryPreparationRequiresConfirmation(t *testing.T) {
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	if err := prepareRecovery(context.Background(), nil); err == nil {
		t.Fatal("unconfirmed preparation succeeded")
	}
	if _, err := os.Stat(filepath.Join(data, "unbottle.db")); !os.IsNotExist(err) {
		t.Fatalf("unconfirmed command touched the data directory: %v", err)
	}
}

func TestRecoveryPreparationKeepsNativePolicyAndRevocations(t *testing.T) {
	d := recoveryFixture(t)
	if err := prepareRecovery(context.Background(), []string{"--confirm-restored-copy"}); err != nil {
		t.Fatal(err)
	}
	var verified, version, validated int64
	if err := d.QueryRow(`SELECT verified_at,version FROM tenant_members WHERE tenant_id=4 AND user_id=1`).Scan(&verified, &version); err != nil || verified != 0 || version != 10 {
		t.Fatalf("membership can reuse restored freshness: verified=%d version=%d err=%v", verified, version, err)
	}
	if err := d.QueryRow(`SELECT validated_at FROM sessions WHERE id_hash='workos-session'`).Scan(&validated); err != nil || validated != 0 {
		t.Fatalf("session can reuse restored freshness: validated=%d err=%v", validated, err)
	}
	var status string
	if err := d.QueryRow(`SELECT status FROM tenant_members WHERE tenant_id=4 AND user_id=2`).Scan(&status); err != nil || status != "removed" {
		t.Fatalf("restored revocation changed: %q %v", status, err)
	}
	for source, want := range map[string]int{"github": 0, "local": 1} {
		var n int
		if err := d.QueryRow(`SELECT COUNT(*) FROM repo_grants WHERE source=?`, source).Scan(&n); err != nil || n != want {
			t.Fatalf("%s grants=%d want=%d err=%v", source, n, want, err)
		}
	}
	if err := d.QueryRow(`SELECT validated_at FROM sessions WHERE id_hash='compat-session'`).Scan(&validated); err != nil || validated != 333 {
		t.Fatalf("unrelated session changed: %d %v", validated, err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE actor_kind='operator' AND action='recovery.prepared'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("preparation unaudited: %d %v", n, err)
	}
}

func TestRecoveryPreparationRollsBackIfUnaudited(t *testing.T) {
	d := recoveryFixture(t)
	if _, err := d.Exec(`CREATE TRIGGER refuse_recovery_audit BEFORE INSERT ON audit_log WHEN NEW.action='recovery.prepared' BEGIN SELECT RAISE(ABORT,'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := prepareRecovery(context.Background(), []string{"--confirm-restored-copy"}); err == nil {
		t.Fatal("unaudited preparation succeeded")
	}
	var verified, validated int64
	if err := d.QueryRow(`SELECT verified_at FROM tenant_members WHERE tenant_id=4 AND user_id=1`).Scan(&verified); err != nil || verified != 1234567 {
		t.Fatalf("failed operation changed membership: %d %v", verified, err)
	}
	if err := d.QueryRow(`SELECT validated_at FROM sessions WHERE id_hash='workos-session'`).Scan(&validated); err != nil || validated != 1234567 {
		t.Fatalf("failed operation changed session: %d %v", validated, err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM repo_grants WHERE source='github'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("failed operation removed grants: %d %v", n, err)
	}
}
