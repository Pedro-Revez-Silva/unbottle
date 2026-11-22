package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadOnlyHandleReadsCommittedRowsAndWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unbottle.db")
	if _, err := OpenReadOnly(path, 2); err == nil {
		t.Fatal("opened a database that doesn't exist yet")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a failed read-only open created the database file: %v", err)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ro, err := OpenReadOnly(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := d.Exec(`INSERT INTO repos(tenant_id, name, source, mirror) VALUES(3, 'notes', '', 'm')`); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := ro.QueryRow(`SELECT name FROM repos WHERE name='notes'`).Scan(&name); err != nil || name != "notes" {
		t.Fatalf("a committed row: %q %v", name, err)
	}
	for _, q := range []string{`INSERT INTO repos(tenant_id, name, source, mirror) VALUES(3, 'other', '', 'n')`, `UPDATE repos SET name='x'`, `PRAGMA journal_mode=DELETE`} {
		if _, err := ro.Exec(q); err == nil {
			t.Errorf("the read-only handle ran %s", q)
		}
	}
	unguarded, err := ro.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unguarded.ExecContext(context.Background(), `PRAGMA query_only=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := unguarded.ExecContext(context.Background(), `INSERT INTO repos(tenant_id, name, source, mirror) VALUES(3, 'other', '', 'n')`); err == nil {
		t.Error("the read-only handle wrote once query_only was off: it isn't opened read-only")
	}
	unguarded.Close()
	var written int
	if err := d.QueryRow(`SELECT COUNT(*) FROM repos WHERE name='other'`).Scan(&written); err != nil || written != 0 {
		t.Fatalf("rows written through the read-only handle: %d %v", written, err)
	}
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE repos SET name='renamed'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ro.QueryRowContext(ctx, `SELECT name FROM repos`).Scan(&name); err != nil || name != "notes" {
		t.Fatalf("a read during an open write: %q %v", name, err)
	}
	tx.Rollback()

	for range 2 {
		hold, cancelHold := context.WithTimeout(context.Background(), 5*time.Second)
		c, err := ro.Conn(hold)
		cancelHold()
		if err != nil {
			t.Fatalf("hold a read-only connection: %v", err)
		}
		defer c.Close()
	}
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = ro.QueryRowContext(ctx, `SELECT name FROM repos`).Scan(&name)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("a third read with both connections held: %v after %s", err, time.Since(start))
	}
	if err := d.QueryRow(`SELECT name FROM repos`).Scan(&name); err != nil {
		t.Fatalf("the read-write handle while the read-only one is full: %v", err)
	}
}
