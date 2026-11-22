package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func scanFixture(t *testing.T, files map[string]string) *chDir {
	t.Helper()
	d, err := createDir(filepath.Join(t.TempDir(), "w"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	d.St = &chState{Version: chVersion, Server: "http://x", Repo: "r", Change: "ch_x", Tree: map[string]chEntry{}, Present: map[string]chLocal{}, Skipped: map[string]string{}}
	old := time.Now().Add(-time.Hour)
	for p, content := range files {
		full := filepath.Join(d.Dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(content), 0o644)
		os.Chtimes(full, old, old)
		rec, _, err := d.record(p)
		if err != nil {
			t.Fatal(err)
		}
		d.St.Present[p] = rec
		d.St.Tree[p] = chEntry{Type: "blob", Mode: rec.Mode, OID: rec.OID}
	}
	return d
}

func scanOrDie(t *testing.T, d *chDir, full bool) *chScan {
	t.Helper()
	s, err := d.scan(full, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestChangeDetectionTrustsSizeAndTimeAndSaysWhatThatMisses(t *testing.T) {
	d := scanFixture(t, map[string]string{"grow.txt": "abc\n", "same.txt": "abc\n", "restored.txt": "abc\n", "mode.sh": "echo\n", "keep.txt": "keep\n"})
	if s := scanOrDie(t, d, false); s.dirty() || len(s.refresh) != 0 {
		t.Fatalf("an untouched directory: %+v refresh %d", s, len(s.refresh))
	}
	put := func(p, content string) time.Time {
		full := filepath.Join(d.Dir, p)
		info, _ := os.Stat(full)
		os.WriteFile(full, []byte(content), 0o644)
		return info.ModTime()
	}
	put("grow.txt", "abcdef\n")
	put("same.txt", "xyz\n")
	os.Chtimes(filepath.Join(d.Dir, "same.txt"), time.Now(), time.Now())
	was := put("restored.txt", "xyz\n")
	os.Chtimes(filepath.Join(d.Dir, "restored.txt"), was, was)
	os.Chmod(filepath.Join(d.Dir, "mode.sh"), 0o755)

	s := scanOrDie(t, d, false)
	if got := s.Modified; len(got) != 3 || got[0] != "grow.txt" || got[1] != "mode.sh" || got[2] != "same.txt" {
		t.Fatalf("size, time and mode changes: %v", got)
	}
	full := scanOrDie(t, d, true)
	if got := full.Modified; len(got) != 4 || got[2] != "restored.txt" {
		t.Fatalf("-full must also find the edit that kept its size and time: %v", got)
	}

	rd := scanFixture(t, map[string]string{"r.txt": "abc\n"})
	rec := rd.St.Present["r.txt"]
	rec.Recorded = rec.MTime + int64(time.Second)
	rd.St.Present["r.txt"] = rec
	was = put2(t, rd.Dir, "r.txt", "xyz\n")
	os.Chtimes(filepath.Join(rd.Dir, "r.txt"), was, was)
	if s := scanOrDie(t, rd, false); len(s.Modified) != 1 {
		t.Fatalf("a file recorded within %v of its modification is always hashed: %+v", chRacyWindow, s)
	}
	put2(t, rd.Dir, "r.txt", "abc\n")
	os.Chtimes(filepath.Join(rd.Dir, "r.txt"), was, was)
	s = scanOrDie(t, rd, false)
	if s.dirty() || len(s.refresh) != 1 {
		t.Fatalf("an unchanged racy file is refreshed, not reported: %+v", s)
	}
	rd.refresh(s)
	if racy(rd.St.Present["r.txt"]) {
		t.Fatal("a refreshed record recorded long after its modification is no longer racy")
	}
}

func put2(t *testing.T, dir, p, content string) time.Time {
	full := filepath.Join(dir, p)
	info, err := os.Stat(full)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(full, []byte(content), 0o644)
	return info.ModTime()
}

func TestScanReadsTheDirectoryItOpenedWhenItsPathIsSwapped(t *testing.T) {
	d := scanFixture(t, map[string]string{"keep": "stay\n", "notes/a.md": "a\n"})
	empty := filepath.Join(filepath.Dir(d.Dir), "empty")
	os.MkdirAll(empty, 0o755)
	os.Rename(d.Dir, d.Dir+"-moved")
	os.Symlink(empty, d.Dir)
	s := scanOrDie(t, d, true)
	if s.dirty() || len(s.Deleted) != 0 {
		t.Fatalf("a scan after the path was swapped must read the directory it opened: %+v", s)
	}
}
