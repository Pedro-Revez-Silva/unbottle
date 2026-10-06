package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

func TestBackupCommand(t *testing.T) {
	data := t.TempDir()
	t.Setenv("UNBOTTLE_DATA_DIR", data)
	d, err := db.Open(filepath.Join(data, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO repos(name, source) VALUES('r', '/src')`); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := backup(ctx, nil); err == nil {
		t.Fatal("backup without a path should fail")
	}
	dst := filepath.Join(t.TempDir(), "snap.db")
	if err := backup(ctx, []string{dst}); err != nil {
		t.Fatal(err)
	}
	if err := db.Check(ctx, dst); err != nil {
		t.Fatal(err)
	}
	b, err := db.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var name string
	if err := b.QueryRow(`SELECT name FROM repos`).Scan(&name); err != nil || name != "r" {
		t.Fatalf("repo %q, %v", name, err)
	}
}
