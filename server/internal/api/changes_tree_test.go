package api

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type treeOracle struct {
	t     *testing.T
	repo  string
	index string
	files map[string]string
}

func newTreeOracle(t *testing.T, repo, commit string) *treeOracle {
	o := &treeOracle{t: t, repo: repo, index: filepath.Join(t.TempDir(), "index"), files: map[string]string{}}
	o.git(nil, "read-tree", commit)
	for _, line := range strings.Split(o.git(nil, "ls-files", "-s"), "\n") {
		if line == "" {
			continue
		}
		meta, path, _ := strings.Cut(line, "\t")
		o.files[path] = strings.Fields(meta)[0]
	}
	return o
}

func (o *treeOracle) git(stdin []byte, args ...string) string {
	o.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", o.repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+o.index, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if stdin != nil {
		cmd.Stdin = strings.NewReader(string(stdin))
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		o.t.Fatalf("oracle git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (o *treeOracle) apply(ops []map[string]any) string {
	o.t.Helper()
	for _, op := range ops {
		if op["op"] == "delete" {
			o.git(nil, "update-index", "--force-remove", "--", op["path"].(string))
			delete(o.files, op["path"].(string))
		}
	}
	for _, op := range ops {
		if op["op"] != "put" {
			continue
		}
		p := op["path"].(string)
		mode := "100644"
		switch op["mode"] {
		case "executable":
			mode = "100755"
		case nil, "":
			if o.files[p] == "100755" {
				mode = "100755"
			}
		}
		oid := o.git([]byte(op["content"].(string)), "hash-object", "-w", "--stdin")
		o.git(nil, "update-index", "--add", "--replace", "--cacheinfo", mode+","+oid+","+p)
		o.files[p] = mode
		for other := range o.files {
			if strings.HasPrefix(p, other+"/") || strings.HasPrefix(other, p+"/") {
				delete(o.files, other)
			}
		}
	}
	return o.git(nil, "write-tree")
}

func (o *treeOracle) dirs() map[string][]string {
	out := map[string][]string{}
	for p := range o.files {
		for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
			out[d] = append(out[d], p)
		}
	}
	return out
}

func (o *treeOracle) sortedFiles() []string {
	var out []string
	for p, mode := range o.files {
		if mode == "100644" || mode == "100755" || mode == "120000" || mode == "160000" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func randomBatch(r *rand.Rand, o *treeOracle, step int) []map[string]any {
	files := o.sortedFiles()
	dirs := o.dirs()
	var dirNames []string
	for d := range dirs {
		dirNames = append(dirNames, d)
	}
	sort.Strings(dirNames)
	content := func() string { return fmt.Sprintf("step %d %d\n", step, r.Intn(1_000_000)) }
	newName := func() string {
		segs := []string{"a", "b", "c", "d"}[:1+r.Intn(3)]
		name := ""
		for i := range segs {
			if name != "" {
				name += "/"
			}
			name += fmt.Sprintf("%s%d", segs[i], r.Intn(4))
		}
		return name + []string{"", "", ".md", "-x", "0"}[r.Intn(5)]
	}
	switch k := r.Intn(8); {
	case k == 0 && len(files) > 0:
		p := files[r.Intn(len(files))]
		return []map[string]any{del(p), put(p+"/inner.txt", content())}
	case k == 1 && len(dirNames) > 0:
		d := dirNames[r.Intn(len(dirNames))]
		var ops []map[string]any
		for _, p := range dirs[d] {
			ops = append(ops, del(p))
		}
		return append(ops, put(d, content()))
	case k == 2 && len(files) > 0:
		p := files[r.Intn(len(files))]
		mode := "executable"
		if o.files[p] == "100755" {
			mode = "file"
		}
		return []map[string]any{putMode(p, content(), mode)}
	case k == 3 && len(files) > 0:
		return []map[string]any{del(files[r.Intn(len(files))])}
	}
	var ops []map[string]any
	used := map[string]bool{}
	for n := 1 + r.Intn(4); len(ops) < n; {
		var p string
		if len(files) > 0 && r.Intn(2) == 0 {
			p = files[r.Intn(len(files))]
		} else {
			p = newName()
		}
		if used[p] || !fitsTree(o, p, used) {
			if len(used) > 20 {
				break
			}
			used[p] = true
			continue
		}
		used[p] = true
		ops = append(ops, put(p, content()))
	}
	return ops
}

func fitsTree(o *treeOracle, p string, used map[string]bool) bool {
	for other := range o.files {
		if strings.HasPrefix(p, other+"/") || strings.HasPrefix(other, p+"/") {
			return false
		}
	}
	for other := range used {
		if strings.HasPrefix(p, other+"/") || strings.HasPrefix(other, p+"/") {
			return false
		}
	}
	return true
}

func TestChangeTreesMatchGit(t *testing.T) {
	f := newChangeFixture(t)
	c := f.h.clone
	if err := os.Symlink("../README.md", filepath.Join(c, "src", "readme-link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, c, "tools/build.sh", "#!/bin/sh\necho build\n")
	os.Chmod(filepath.Join(c, "tools", "build.sh"), 0o755)
	mustGit(t, c, "", "add", "-A")
	mustGit(t, c, "", "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("ab", 20)+",vendor/lib")
	mustGit(t, c, "", "commit", "-qm", "symlink, executable and submodule")
	mustGit(t, c, f.carol.token, "push", "-q", "origin", "main")

	for seed := int64(1); seed <= 3; seed++ {
		ch := f.create(f.dan, fmt.Sprintf("random edits %d", seed))
		oracle := newTreeOracle(t, c, ch.Head)
		store := f.storeDir()
		fixed := [][]map[string]any{
			{put("src.go", "x\n"), put("src-old/x.txt", "y\n"), put("src0", "z\n")},
			{putMode("src/app.go", "package app\n", "executable")},
			{putMode("src/app.go", "package app\n\nfunc App() {}\n", "")},
			{put("deep/one/two/only.txt", "x\n")},
			{del("deep/one/two/only.txt")},
			{del("README.md"), put("README.md/inside.md", "now a directory\n")},
			{del("README.md/inside.md"), put("README.md", "a file again\n")},
		}
		r := rand.New(rand.NewSource(seed))
		head := ch.Head
		for step := 0; step < 60; step++ {
			var ops []map[string]any
			if step < len(fixed) {
				ops = fixed[step]
			} else if ops = randomBatch(r, oracle, step); len(ops) == 0 {
				continue
			}
			want := oracle.apply(ops)
			next := f.mustSave(f.dan, ch.ID, head, ops...)
			got := gitIn(t, store, "rev-parse", next.Head+"^{tree}")
			if got != want {
				t.Fatalf("seed %d step %d ops %v: tree %s, git says %s\nours:\n%s\ngit:\n%s", seed, step, ops, got, want,
					gitIn(t, store, "ls-tree", "-r", got), gitIn(t, c, "ls-tree", "-r", want))
			}
			if p := gitIn(t, store, "rev-parse", next.Head+"^"); p != head {
				t.Fatalf("seed %d step %d: parent %s, want %s", seed, step, p, head)
			}
			head = next.Head
		}
		gitIn(t, store, "fsck", "--connectivity-only", "--no-dangling", head)
	}
}
