package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

type applyFixture struct {
	t *testing.T
	d *chDir
}

func newApplyFixture(t *testing.T, files map[string]string) *applyFixture {
	t.Helper()
	t.Cleanup(func() { chApplyHook = nil })
	d := scanFixture(t, files)
	if err := d.saveState(); err != nil {
		t.Fatal(err)
	}
	return &applyFixture{t: t, d: d}
}

func (f *applyFixture) stage(contents ...string) {
	f.t.Helper()
	for _, c := range contents {
		if err := replaceFile(f.d.objects, blobOID([]byte(c)), []byte(c), 0o600, false); err != nil {
			f.t.Fatal(err)
		}
	}
}

func want(content string) *chEntry {
	return &chEntry{Type: "blob", Mode: "100644", OID: blobOID([]byte(content))}
}

func (f *applyFixture) expect(p string) *chLocal {
	rec := f.d.St.Present[p]
	return &rec
}

func (f *applyFixture) read(p string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.d.Dir, p))
	if err != nil {
		f.t.Fatalf("%s: %v", p, err)
	}
	return string(b)
}

func (f *applyFixture) write(p, content string) {
	full := filepath.Join(f.d.Dir, p)
	os.MkdirAll(filepath.Dir(full), 0o755)
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *applyFixture) absent(p string) bool {
	_, err := os.Lstat(filepath.Join(f.d.Dir, p))
	return errors.Is(err, os.ErrNotExist)
}

func (f *applyFixture) kept() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	for _, k := range f.d.keptEntries() {
		b, err := os.ReadFile(filepath.Join(f.d.Dir, chMetaDir, chKeptDir, k.Name))
		if err != nil {
			f.t.Fatal(err)
		}
		out[k.Path+" "+k.Reason] = string(b)
	}
	return out
}

func (f *applyFixture) leftovers() []string {
	var out []string
	filepath.WalkDir(f.d.Dir, func(p string, de os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(f.d.Dir, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, chMetaDir+"/"+chKeptDir) {
			return nil
		}
		if strings.HasPrefix(rel, chMetaDir+"/"+chWork+"/") || strings.HasPrefix(rel, chMetaDir+"/"+chObjects+"/") || rel == chMetaDir+"/"+chApplyJournal {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func (f *applyFixture) plan() *chApply {
	f.stage("a, new\n", "fresh\n", "e is a file now\n")
	tree := map[string]chEntry{"a.txt": *want("a, new\n"), "c/d.txt": *want("fresh\n"), "e": *want("e is a file now\n"), "keep.txt": f.d.St.Tree["keep.txt"]}
	return &chApply{Kind: "test", Head: "h2", Base: "b2", At: "head", Revision: "h2", Tree: tree, Staged: true, Steps: []chStep{
		{Path: "a.txt", Want: want("a, new\n"), Expect: f.expect("a.txt")},
		{Path: "b.txt", Expect: f.expect("b.txt")},
		{Path: "c/d.txt", Want: want("fresh\n")},
		{Path: "e/x.txt", Expect: f.expect("e/x.txt")},
		{Path: "e", Want: want("e is a file now\n")},
	}}
}

var applySeed = map[string]string{"a.txt": "a, old\n", "b.txt": "b\n", "e/x.txt": "x\n", "keep.txt": "keep\n"}

func (f *applyFixture) checkFinal() {
	f.t.Helper()
	if f.read("a.txt") != "a, new\n" || !f.absent("b.txt") || f.read("c/d.txt") != "fresh\n" || f.read("e") != "e is a file now\n" || f.read("keep.txt") != "keep\n" {
		f.t.Fatal("the directory doesn't hold what the update should leave")
	}
	if left := f.leftovers(); len(left) != 0 {
		f.t.Fatalf("leftovers after the update: %v", left)
	}
	if f.d.St.Head != "h2" || len(f.d.St.Present) != 4 || f.d.St.Present["e"].OID != want("e is a file now\n").OID {
		f.t.Fatalf("state after the update: head %s present %v", f.d.St.Head, sortedKeys(f.d.St.Present))
	}
}

func TestApplyFinishesAfterAnInterruptionAtEveryStep(t *testing.T) {
	probe := newApplyFixture(t, applySeed)
	var points []string
	chApplyHook = func(stage string, i int) error {
		points = append(points, fmt.Sprintf("%s/%d", stage, i))
		return nil
	}
	if _, err := probe.d.runApply(context.Background(), nil, probe.plan()); err != nil {
		t.Fatal(err)
	}
	probe.checkFinal()
	if len(points) < 15 {
		t.Fatalf("too few interruption points: %v", points)
	}
	for _, point := range points {
		f := newApplyFixture(t, applySeed)
		chApplyHook = func(stage string, i int) error {
			if fmt.Sprintf("%s/%d", stage, i) == point {
				return errors.New("interrupted")
			}
			return nil
		}
		if _, err := f.d.runApply(context.Background(), nil, f.plan()); err == nil {
			t.Fatalf("%s: the interruption didn't stop the update", point)
		}
		chApplyHook = nil
		if err := f.d.reload(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.d.resumeApply(context.Background(), nil); err != nil {
			t.Fatalf("%s: replay: %v", point, err)
		}
		f.checkFinal()
		if k := f.kept(); len(k) != 0 {
			t.Fatalf("%s: nobody wrote anything, yet the replay kept %v", point, k)
		}
	}
}

func TestApplyKeepsWhatIsWrittenWhileItRuns(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	chApplyHook = func(stage string, i int) error {
		switch {
		case stage == "staged":
			f.write("a.txt", "edited after staging\n")
		case stage == "place" && i == 2:
			f.write("c/d.txt", "appeared before placing\n")
		case stage == "emptied" && i == 1:
			f.write("b.txt", "appeared after removing\n")
		}
		return nil
	}
	res, err := f.d.runApply(context.Background(), nil, f.plan())
	if err != nil {
		t.Fatal(err)
	}
	f.checkFinal()
	kept := f.kept()
	if kept["a.txt edited"] != "edited after staging\n" || kept["c/d.txt appeared"] != "appeared before placing\n" || kept["b.txt appeared"] != "appeared after removing\n" || len(kept) != 3 || len(res.Kept) != 3 {
		t.Fatalf("kept: %v", kept)
	}
}

func TestApplyNeverFollowsALinkInThePath(t *testing.T) {
	for _, when := range []string{"first run", "replay"} {
		f := newApplyFixture(t, applySeed)
		outside := filepath.Join(f.d.Dir, "elsewhere")
		os.MkdirAll(outside, 0o755)
		os.WriteFile(filepath.Join(outside, "x.txt"), []byte("x\n"), 0o644)
		swap := func() {
			os.RemoveAll(filepath.Join(f.d.Dir, "e"))
			os.MkdirAll(filepath.Join(f.d.Dir, "c"), 0o755)
			os.RemoveAll(filepath.Join(f.d.Dir, "c"))
			os.Symlink("elsewhere", filepath.Join(f.d.Dir, "c"))
		}
		a := f.plan()
		a.Steps = a.Steps[:3]
		if when == "first run" {
			swap()
		} else {
			chApplyHook = func(stage string, i int) error {
				if stage == "staged" {
					return errors.New("interrupted")
				}
				return nil
			}
			f.d.runApply(context.Background(), nil, a)
			chApplyHook = nil
			swap()
			f.d.reload()
			var err error
			if a, err = readJournal(f.d); err != nil {
				t.Fatal(err)
			}
		}
		res, err := f.d.runApply(context.Background(), nil, a)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if _, err := os.Lstat(filepath.Join(outside, "d.txt")); err == nil {
			t.Fatalf("%s: the update wrote through a link", when)
		}
		if len(res.Blocked) != 1 || res.Blocked[0].Path != "c/d.txt" || f.d.St.Skipped["c/d.txt"] != "blocked" {
			t.Fatalf("%s: blocked %+v skipped %v", when, res.Blocked, f.d.St.Skipped)
		}
		if f.read("elsewhere/x.txt") != "x\n" {
			t.Fatalf("%s: a file behind the link changed", when)
		}
	}
}

func readJournal(d *chDir) (*chApply, error) {
	var a chApply
	return &a, d.readMeta(chApplyJournal, &a)
}

func TestApplyHandlesLongNames(t *testing.T) {
	long := strings.Repeat("n", 255)
	f := newApplyFixture(t, map[string]string{long: "old\n", "dir/" + long: "gone\n"})
	f.stage("new\n")
	tree := map[string]chEntry{long: *want("new\n")}
	_, err := f.d.runApply(context.Background(), nil, &chApply{Kind: "test", Head: "h", Base: "b", Tree: tree, Staged: true, Steps: []chStep{
		{Path: long, Want: want("new\n"), Expect: f.expect(long)},
		{Path: "dir/" + long, Expect: f.expect("dir/" + long)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if f.read(long) != "new\n" || !f.absent("dir/"+long) || !f.absent("dir") {
		t.Fatal("a 255-byte name wasn't replaced and removed")
	}
}

func TestApplyNeverFollowsALinkSwappedInAfterTheCheck(t *testing.T) {
	f := newApplyFixture(t, map[string]string{"dst": "unrelated\n", "parent/dst": "old\n"})
	f.stage("new\n")
	a := &chApply{Kind: "test", Head: "h", Base: "b", Staged: true, Tree: map[string]chEntry{"dst": f.d.St.Tree["dst"], "parent/dst": *want("new\n")},
		Steps: []chStep{{Path: "parent/dst", Want: want("new\n"), Expect: f.expect("parent/dst")}}}
	chApplyHook = func(stage string, i int) error {
		if stage == "aside" {
			os.Rename(filepath.Join(f.d.Dir, "parent"), filepath.Join(f.d.Dir, "parent-moved"))
			os.Symlink(".", filepath.Join(f.d.Dir, "parent"))
		}
		return nil
	}
	if _, err := f.d.runApply(context.Background(), nil, a); err != nil {
		t.Fatal(err)
	}
	if f.read("dst") != "unrelated\n" || f.read("parent-moved/dst") != "new\n" {
		t.Fatalf("a link swapped in after the check was followed: dst=%q", f.read("dst"))
	}
	if k := f.kept(); len(k) != 0 {
		t.Fatalf("kept: %v", k)
	}
}

func TestApplyRecordsAnInPlaceEditAfterTheLinkAsAnEdit(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	chApplyHook = func(stage string, i int) error {
		if stage == "linked" && i == 2 {
			return errors.New("interrupted")
		}
		return nil
	}
	f.d.runApply(context.Background(), nil, f.plan())
	chApplyHook = nil
	full := filepath.Join(f.d.Dir, "c/d.txt")
	info, _ := os.Stat(full)
	fh, err := os.OpenFile(full, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString("edited in place, longer\n")
	fh.Close()
	os.Chtimes(full, info.ModTime().Add(-10*time.Second), info.ModTime().Add(-10*time.Second))
	f.d.reload()
	if _, err := f.d.resumeApply(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	s, err := f.d.scan(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(s.Modified, ",") != "c/d.txt" {
		t.Fatalf("an in-place edit after the link must show as an edit: modified %v", s.Modified)
	}
}

func TestApplyChecksTheStagedCopyBeforeTouchingTheDirectory(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	a := f.plan()
	os.WriteFile(filepath.Join(f.d.Dir, chMetaDir, chObjects, want("a, new\n").OID), []byte("damaged"), 0o600)
	if _, err := f.d.runApply(context.Background(), nil, a); reasonOf(err) != "corrupt_staging" {
		t.Fatalf("a damaged staged copy: %v", err)
	}
	if f.read("a.txt") != "a, old\n" {
		t.Fatal("the original was moved before the staged copy was checked")
	}
}

func TestApplyNeverWritesTheMetadataFolder(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	f.stage("markers\n")
	before, _ := os.ReadFile(filepath.Join(f.d.Dir, chMetaDir, chStateFile))
	res, err := f.d.runApply(context.Background(), nil, &chApply{Kind: "test", Head: f.d.St.Head, Base: f.d.St.Base, Staged: true, Tree: f.d.St.Tree,
		Steps: []chStep{{Path: chMetaDir + "/" + chStateFile, Want: want("markers\n")}}})
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(f.d.Dir, chMetaDir, chStateFile))
	if len(res.Blocked) != 1 || strings.Contains(string(after), "markers") || len(before) == 0 {
		t.Fatalf("a step under the metadata folder: blocked %+v", res.Blocked)
	}
	if k := f.kept(); len(k) != 0 {
		t.Fatalf("kept: %v", k)
	}
}

func TestApplyReplayLeavesAFileRecreatedAfterAFinishedRemoval(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	chApplyHook = func(stage string, i int) error {
		if stage == "applied" {
			return errors.New("interrupted")
		}
		return nil
	}
	f.d.runApply(context.Background(), nil, f.plan())
	chApplyHook = nil
	f.write("b.txt", "b\n")
	f.d.reload()
	if _, err := f.d.resumeApply(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if f.read("b.txt") != "b\n" {
		t.Fatal("the replay removed a file recreated after its removal had finished")
	}
}

func TestTakeAcceptsPathsWithEquals(t *testing.T) {
	c := &chConflict{Paths: []chConflictPath{{Path: "argument=value.txt"}}}
	got, err := parseTakes(c, []string{"argument=value.txt=target"})
	if err != nil || got["argument=value.txt"] != "target" {
		t.Fatalf("%v %v", got, err)
	}
}

func TestApplyKeepsWorkingInTheDirectoryItOpenedWhenItsPathIsSwapped(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	dir := f.d.Dir
	victim := filepath.Join(filepath.Dir(dir), "victim")
	os.MkdirAll(victim, 0o755)
	os.WriteFile(filepath.Join(victim, "a.txt"), []byte("precious\n"), 0o644)
	os.WriteFile(filepath.Join(victim, "b.txt"), []byte("b\n"), 0o644)
	chApplyHook = func(stage string, i int) error {
		if stage == "staged" {
			os.Rename(dir, dir+"-moved")
			os.Symlink(victim, dir)
		}
		return nil
	}
	if _, err := f.d.runApply(context.Background(), nil, f.plan()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a.txt": "precious\n", "b.txt": "b\n"} {
		if b, err := os.ReadFile(filepath.Join(victim, name)); err != nil || string(b) != want {
			t.Fatalf("the directory the path now names was touched: %s %q %v", name, b, err)
		}
	}
	if des, _ := os.ReadDir(victim); len(des) != 2 {
		t.Fatalf("something was added where the path now points: %v", des)
	}
	if b, _ := os.ReadFile(filepath.Join(dir+"-moved", "a.txt")); string(b) != "a, new\n" {
		t.Fatalf("the directory opened at the start wasn't updated: %q", b)
	}
}

func TestApplyNeverFollowsALinkPlantedAtTheWorkArea(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	outside := filepath.Join(filepath.Dir(f.d.Dir), "outside")
	os.MkdirAll(outside, 0o755)
	work := filepath.Join(f.d.Dir, chMetaDir, chWork)
	chApplyHook = func(stage string, i int) error {
		if stage == "staged" {
			os.Rename(work, work+"-old")
			os.Symlink(outside, work)
		}
		return nil
	}
	if _, err := f.d.runApply(context.Background(), nil, f.plan()); err != nil {
		t.Fatal(err)
	}
	if des, _ := os.ReadDir(outside); len(des) != 0 {
		t.Fatalf("files went through a link planted at the work area: %v", des)
	}
	if f.read("a.txt") != "a, new\n" || !f.absent("b.txt") {
		t.Fatal("the update didn't finish through the handle it opened")
	}
	f.d.Close()
	if _, err := openDir(f.d.Dir); reasonOf(err) != "metadata_unsafe" {
		t.Fatalf("a work area that is a link must be refused on the next open: %v", err)
	}
}

func TestApplyReplayReportsACopyKeptBeforeTheInterruption(t *testing.T) {
	f := newApplyFixture(t, applySeed)
	chApplyHook = func(stage string, i int) error {
		switch {
		case stage == "staged":
			f.write("a.txt", "my edit\n")
		case stage == "place" && i == 0:
			return errors.New("interrupted")
		}
		return nil
	}
	f.d.runApply(context.Background(), nil, f.plan())
	chApplyHook = nil
	f.d.reload()
	res, err := f.d.resumeApply(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Kept) != 1 || res.Kept[0].Path != "a.txt" || res.Kept[0].Reason != "edited" {
		t.Fatalf("the replay must report the copy kept before the interruption: %+v", res.Kept)
	}
	f.checkFinal()
}
