package storage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDir(t *testing.T) {
	root := t.TempDir()
	d, err := NewDir(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := d.Put(ctx, "prs/1/a.txt", strings.NewReader("hello"), -1, "text/plain"); err != nil {
		t.Fatal(err)
	}
	obj, info, err := d.Open(ctx, "prs/1/a.txt")
	if err != nil || info.Size != 5 {
		t.Fatalf("open: %v %+v", err, info)
	}
	obj.Seek(1, io.SeekStart)
	b, _ := io.ReadAll(obj)
	obj.Close()
	if string(b) != "ello" {
		t.Fatalf("seek/read = %q", b)
	}
	out := filepath.Join(root, "copy")
	if err := d.GetFile(ctx, "prs/1/a.txt", out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, []byte("hello")) {
		t.Fatalf("GetFile = %q", got)
	}

	// Keys can't escape the directory.
	if err := d.Put(ctx, "../../escape", strings.NewReader("x"), -1, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); err == nil {
		t.Fatal("key escaped the storage directory")
	}
	if _, err := d.Stat(ctx, "escape"); err != nil {
		t.Fatalf("rooted key not stored inside: %v", err)
	}
	if _, err := d.Stat(ctx, "missing"); err == nil {
		t.Fatal("missing object found")
	}
}
