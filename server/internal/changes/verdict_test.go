package changes

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type fileSet map[string]string

const executable = "\x00exec\x00"

func newTestStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	main := filepath.Join(dir, "main.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", main).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	store := filepath.Join(dir, "changes.git")
	if err := Create(ctx, main, store); err != nil {
		t.Fatal(err)
	}
	st, err := Open(ctx, main, store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

func writeTree(t *testing.T, st *Store, files fileSet, prefix string) string {
	t.Helper()
	children := map[string]bool{}
	var entries []Entry
	for p, content := range files {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		name, _, nested := strings.Cut(rest, "/")
		if nested {
			children[name] = true
			continue
		}
		if name == "" {
			continue
		}
		mode := ModeFile
		if body, ok := strings.CutPrefix(content, executable); ok {
			mode, content = ModeExecutable, body
		}
		oid, err := st.Write("blob", []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, Entry{Mode: mode, Name: name, OID: oid})
	}
	for name := range children {
		entries = append(entries, Entry{Mode: ModeTree, Name: name, OID: writeTree(t, st, files, prefix+name+"/")})
	}
	SortEntries(entries)
	data, err := EncodeTree(entries)
	if err != nil {
		t.Fatal(err)
	}
	oid, err := st.Write("tree", data)
	if err != nil {
		t.Fatal(err)
	}
	return oid
}

func writeCommit(t *testing.T, st *Store, files fileSet, msg string) string {
	t.Helper()
	tree := writeTree(t, st, files, "")
	body := fmt.Sprintf("tree %s\nauthor a <a@example.invalid> 0 +0000\ncommitter a <a@example.invalid> 0 +0000\n\n%s\n", tree, msg)
	oid, err := st.Write("commit", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return oid
}

func (f fileSet) clone() fileSet {
	out := fileSet{}
	for k, v := range f {
		out[k] = v
	}
	return out
}

func (f fileSet) fits(p string) bool {
	for q := range f {
		if strings.HasPrefix(q, p+"/") || strings.HasPrefix(p, q+"/") {
			return false
		}
	}
	return true
}

func (f fileSet) sorted() []string {
	out := make([]string, 0, len(f))
	for p := range f {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

var universe = []string{"a.txt", "b.txt", "d/x.txt", "d/y.txt", "d/z.txt", "e/f/g.txt", "e/h.txt", "k", "k/l.txt", "m/n.txt", "m/o.txt"}

func mutate(r *rand.Rand, f fileSet, shared []string) fileSet {
	out := f.clone()
	for range r.IntN(4) {
		paths := out.sorted()
		switch op := r.IntN(8); {
		case op == 0 && len(paths) > 0:
			p := paths[r.IntN(len(paths))]
			out[p] = shared[r.IntN(len(shared))]
		case op == 1 && len(paths) > 0:
			delete(out, paths[r.IntN(len(paths))])
		case op == 2:
			p := universe[r.IntN(len(universe))]
			if _, ok := out[p]; !ok && out.fits(p) {
				out[p] = shared[r.IntN(len(shared))]
			}
		case op == 3 && len(paths) > 0:
			from := paths[r.IntN(len(paths))]
			to := universe[r.IntN(len(universe))]
			content := out[from]
			delete(out, from)
			if _, ok := out[to]; !ok && out.fits(to) {
				out[to] = content
			} else {
				out[from] = content
			}
		case op == 4:
			for _, p := range paths {
				if rest, ok := strings.CutPrefix(p, "d/"); ok && out.fits("q/"+rest) {
					out["q/"+rest] = out[p]
					delete(out, p)
				}
			}
		case op == 5 && len(paths) > 0:
			p := paths[r.IntN(len(paths))]
			out[p] = out[p] + "line\n"
		case op == 7 && len(paths) > 0:
			p := paths[r.IntN(len(paths))]
			if body, ok := strings.CutPrefix(out[p], executable); ok {
				out[p] = body
			} else {
				out[p] = executable + out[p]
			}
		case op == 6:
			p := path.Join("d", fmt.Sprintf("new%d.txt", r.IntN(3)))
			if _, ok := out[p]; !ok && out.fits(p) {
				out[p] = shared[r.IntN(len(shared))]
			}
		}
	}
	return out
}

func checkVerdict(t *testing.T, st *Store, name string, base, ours, theirs fileSet) bool {
	t.Helper()
	ctx := context.Background()
	b := writeCommit(t, st, base, "base "+name)
	o := writeCommit(t, st, ours, "ours "+name)
	h := writeCommit(t, st, theirs, "theirs "+name)
	got, err := st.Verdict(ctx, b, o, h, 500)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.Merge(ctx, b, o, h, 500)
	if err != nil {
		t.Fatal(err)
	}
	baseTree, _ := st.TreeOf(ctx, b)
	tipTree, _ := st.TreeOf(ctx, o)
	headTree, _ := st.TreeOf(ctx, h)
	want := Verdict{Clean: res.Clean, NothingToLand: res.Clean && res.Tree == tipTree}
	if got.Clean != want.Clean || got.NothingToLand != want.NothingToLand {
		t.Fatalf("%s: verdict %+v, merge %+v\nbase %v\nours %v\ntheirs %v", name, got, want, base, ours, theirs)
	}
	if !got.Clean && strings.Join(got.Conflicts, ",") != strings.Join(res.Conflicts, ",") {
		t.Fatalf("%s: conflicts %v, merge %v", name, got.Conflicts, res.Conflicts)
	}
	oursSide, _ := st.sideOf(ctx, baseTree, tipTree)
	theirsSide, _ := st.sideOf(ctx, baseTree, headTree)
	return tipTree != baseTree && headTree != baseTree && independent(oursSide, theirsSide)
}

func TestVerdictKnownCases(t *testing.T) {
	st := newTestStore(t)
	base := fileSet{"a.txt": "one\n", "d/x.txt": "x\n", "d/y.txt": "y\n"}
	with := func(f fileSet, kv ...string) fileSet {
		out := f.clone()
		for i := 0; i < len(kv); i += 2 {
			if kv[i+1] == "" {
				delete(out, kv[i])
			} else {
				out[kv[i]] = kv[i+1]
			}
		}
		return out
	}
	cases := []struct {
		name         string
		ours, theirs fileSet
		fast         bool
	}{
		{"separate files", with(base, "a.txt", "two\n"), with(base, "d/x.txt", "x2\n"), true},
		{"same file", with(base, "a.txt", "two\n"), with(base, "a.txt", "three\n"), false},
		{"identical edit", with(base, "a.txt", "two\n"), with(base, "a.txt", "two\n"), false},
		{"tip added a file where the change adds a directory", with(base, "k", "k\n"), with(base, "k/l.txt", "l\n"), false},
		{"change added a file where the tip adds a directory", with(base, "k/l.txt", "l\n"), with(base, "k", "k\n"), false},
		{"tip renamed a directory the change adds to", with(base, "d/x.txt", "", "d/y.txt", "", "q/x.txt", "x\n", "q/y.txt", "y\n"), with(base, "d/new.txt", "n\n"), false},
		{"change renamed a directory the tip adds to", with(base, "d/new.txt", "n\n"), with(base, "d/x.txt", "", "d/y.txt", "", "q/x.txt", "x\n", "q/y.txt", "y\n"), false},
		{"tip deleted, change edited elsewhere", with(base, "a.txt", ""), with(base, "d/x.txt", "x2\n"), true},
		{"nothing changed by the change", with(base, "a.txt", "two\n"), base, false},
		{"nothing changed on the tip", base, with(base, "a.txt", "two\n"), false},
	}
	empty := fileSet{"stable": "s\n", "d/": ""}
	emptyCases := []struct {
		name         string
		ours, theirs fileSet
		fast         bool
	}{
		{"the change only drops an empty directory the tip also dropped", fileSet{"stable": "s\n", "tip-only": "t\n"}, fileSet{"stable": "s\n"}, false},
		{"the change fills an empty directory the tip dropped", fileSet{"stable": "s\n"}, fileSet{"stable": "s\n", "d/": "", "d/x": "x\n"}, false},
		{"the tip turns an empty directory into a file", fileSet{"stable": "s\n", "d": "file\n"}, fileSet{"stable": "s2\n", "d/": ""}, true},
	}
	for _, c := range emptyCases {
		if fast := checkVerdict(t, st, c.name, empty, c.ours, c.theirs); fast != c.fast {
			t.Errorf("%s: answered without a merge = %v, want %v", c.name, fast, c.fast)
		}
	}
	for _, c := range cases {
		if fast := checkVerdict(t, st, c.name, base, c.ours, c.theirs); fast != c.fast {
			t.Errorf("%s: answered without a merge = %v, want %v", c.name, fast, c.fast)
		}
	}
	shapes := with(base, "doc", "doc\n")
	shapeCases := []struct {
		name         string
		ours, theirs fileSet
		fast         bool
	}{
		{"the tip replaces a file with a directory, the change edits elsewhere", with(shapes, "a.txt", "", "a.txt/inner", "i\n"), with(shapes, "d/x.txt", "x2\n"), true},
		{"the change replaces a directory with a file, the tip edits elsewhere", with(shapes, "a.txt", "two\n"), with(shapes, "d/x.txt", "", "d/y.txt", "", "d", "file\n"), true},
		{"the tip replaces a file the change edits with a directory", with(shapes, "a.txt", "", "a.txt/inner", "i\n"), with(shapes, "a.txt", "two\n"), false},
		{"the change replaces a directory the tip edits with a file", with(shapes, "d/x.txt", "x2\n"), with(shapes, "d/x.txt", "", "d/y.txt", "", "d", "file\n"), false},
		{"a path that is a string prefix of another, not a directory of it", with(shapes, "doc", "doc2\n"), with(shapes, "docs/z", "z\n"), true},
		{"a mode-only change on the tip, an edit elsewhere", with(shapes, "a.txt", executable+"one\n"), with(shapes, "d/x.txt", "x2\n"), true},
		{"a mode-only change and a content change to one file", with(shapes, "a.txt", executable+"one\n"), with(shapes, "a.txt", "two\n"), false},
		{"a mode-only change by the change alone", shapes, with(shapes, "doc", executable+"doc\n"), false},
		{"deletions of different files", with(shapes, "a.txt", ""), with(shapes, "d/x.txt", ""), true},
		{"both delete the same file", with(shapes, "a.txt", ""), with(shapes, "a.txt", ""), false},
		{"the change renames a file the tip leaves alone", with(shapes, "d/x.txt", "x2\n"), with(shapes, "a.txt", "", "b.txt", "one\n"), true},
		{"the change renames a file the tip edits", with(shapes, "a.txt", "one\ntwo\n"), with(shapes, "a.txt", "", "b.txt", "one\n"), false},
		{"the tip renames a file the change edits", with(shapes, "a.txt", "", "b.txt", "one\n"), with(shapes, "a.txt", "one\ntwo\n"), false},
	}
	for _, c := range shapeCases {
		if fast := checkVerdict(t, st, c.name, shapes, c.ours, c.theirs); fast != c.fast {
			t.Errorf("%s: answered without a merge = %v, want %v", c.name, fast, c.fast)
		}
	}
}

func TestVerdictMatchesMerge(t *testing.T) {
	st := newTestStore(t)
	r := rand.New(rand.NewPCG(7, 11))
	shared := []string{"one\n", "two\n", "one\ntwo\nthree\n", "zero\none\ntwo\nthree\n", "one\ntwo\nthree\nfour\n"}
	fast, merged := 0, 0
	for i := range 1500 {
		base := fileSet{}
		for _, p := range universe {
			if r.IntN(2) == 0 && base.fits(p) {
				base[p] = shared[r.IntN(len(shared))]
			}
		}
		if checkVerdict(t, st, fmt.Sprintf("case %d", i), base, mutate(r, base, shared), mutate(r, base, shared)) {
			fast++
		} else {
			merged++
		}
	}
	if fast < 100 || merged < 100 {
		t.Fatalf("the cases must exercise both paths: %d answered without a merge, %d merged", fast, merged)
	}
}

func TestVerdictCachesAndCopies(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	b := writeCommit(t, st, fileSet{"a.txt": "one\n"}, "base")
	o := writeCommit(t, st, fileSet{"a.txt": "two\n"}, "ours")
	h := writeCommit(t, st, fileSet{"a.txt": "three\n"}, "theirs")
	first, err := st.Verdict(ctx, b, o, h, 500)
	if err != nil {
		t.Fatal(err)
	}
	if first.Clean || strings.Join(first.Conflicts, ",") != "a.txt" {
		t.Fatalf("want a conflict on a.txt, got %+v", first)
	}
	first.Conflicts[0] = "changed by the caller"
	second, err := st.Verdict(ctx, b, o, h, 500)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(second.Conflicts, ",") != "a.txt" {
		t.Fatalf("a cached verdict must not share its conflicts with callers: %+v", second)
	}
}
