package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "unbottle.db")
	d, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO repos(tenant_id, name, source) VALUES(3, 'r', '/src')`); err != nil {
		t.Fatal(err)
	}
	// Uncheckpointed WAL content must be in the snapshot, and the source stays open.
	if _, err := d.Exec(`INSERT INTO prs(repo_id, title, base_ref, head_ref) VALUES(1, 'in the WAL', 'main', 'feat')`); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "backup.db")
	if err := Backup(ctx, src, dst); err != nil {
		t.Fatal(err)
	}
	if err := Check(ctx, dst); err != nil {
		t.Fatal(err)
	}
	b, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var title string
	var version, want int
	if err := b.QueryRow(`SELECT title FROM prs`).Scan(&title); err != nil || title != "in the WAL" {
		t.Fatalf("restored PR %q, %v", title, err)
	}
	b.QueryRow(`PRAGMA user_version`).Scan(&version)
	d.QueryRow(`PRAGMA user_version`).Scan(&want)
	if version != want || version != len(migrations) {
		t.Fatalf("user_version %d, want %d", version, want)
	}

	if err := Backup(ctx, src, dst); err == nil {
		t.Fatal("backup over an existing file should fail")
	}
	if err := Backup(ctx, filepath.Join(dir, "missing.db"), filepath.Join(dir, "x.db")); err == nil {
		t.Fatal("backup of a missing database should fail")
	}
}
