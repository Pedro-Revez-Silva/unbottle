package continuous

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func entry(p, content string) Entry {
	return Entry{Path: p, Mode: ModeFile, Size: int64(len(content)), SHA256: Digest([]byte(content))}
}

func manifest(t *testing.T, kv ...string) Manifest {
	t.Helper()
	var m Manifest
	for i := 0; i < len(kv); i += 2 {
		m = append(m, entry(kv[i], kv[i+1]))
	}
	n, err := Normalize(m)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCheckPath(t *testing.T) {
	good := []string{"a", "src/a.go", "dir/sub/file.txt", "ünïcode/ok", "a b/c", ".github/workflows/x.yml", ".gitignore", "x.git/y", "unbottle/x"}
	for _, p := range good {
		if err := CheckPath(p); err != nil {
			t.Errorf("%q rejected: %v", p, err)
		}
	}
	bad := []string{"", "/abs", "trail/", "a//b", "./a", "a/./b", "../x", "a/../b", "a\\b", "nul\x00x", "ctl\x01", "del\x7f",
		".git", ".git/config", "a/.GIT/x", ".git./x", ".git /x", "GIT~1/x", ".unbottle/x", ".UNBOTTLE/x", "dot./x", "space /x",
		strings.Repeat("a", MaxSegmentBytes+1), strings.Repeat("a/", MaxPathBytes/2+1) + "a", "\xff\xfe"}
	for _, p := range bad {
		if err := CheckPath(p); !errors.Is(err, ErrPath) {
			t.Errorf("%q accepted (%v)", p, err)
		}
	}
}

func TestNormalizeCollisionsAndLimits(t *testing.T) {
	cases := map[string]Manifest{
		"case":      {entry("README.md", "a"), entry("readme.md", "b")},
		"file/dir":  {entry("a", "x"), entry("a/b", "y")},
		"file/dir2": {entry("lib/x", "x"), entry("lib/x/y/z", "y")},
		"fold dir":  {entry("Docs", "x"), entry("docs/a", "y")},
		"duplicate": {entry("a", "x"), entry("a", "x")},
	}
	for name, m := range cases {
		if _, err := Normalize(m); !errors.Is(err, ErrCollision) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Normalize(Manifest{{Path: "a", Mode: "symlink", SHA256: Digest(nil)}}); !errors.Is(err, ErrMode) {
		t.Errorf("symlink mode: %v", err)
	}
	if _, err := Normalize(Manifest{{Path: "a", Mode: ModeFile, SHA256: "nothex"}}); err == nil {
		t.Error("bad digest accepted")
	}
	big := Manifest{{Path: "big", Mode: ModeFile, Size: MaxFileBytes + 1, SHA256: Digest(nil)}}
	if _, err := Normalize(big); !errors.Is(err, ErrLimit) {
		t.Errorf("big file: %v", err)
	}
	var many Manifest
	for i := 0; i <= MaxFiles; i++ {
		many = append(many, entry("f"+strings.Repeat("x", i%7)+"/"+string(rune('a'+i%26))+itoa(i), "x"))
	}
	if _, err := Normalize(many); !errors.Is(err, ErrLimit) {
		t.Errorf("too many files: %v", err)
	}
	var total Manifest
	for i := 0; i < 17; i++ {
		total = append(total, Entry{Path: "t" + itoa(i), Mode: ModeFile, Size: MaxFileBytes, SHA256: Digest(nil)})
	}
	if _, err := Normalize(total); !errors.Is(err, ErrLimit) {
		t.Errorf("too many bytes: %v", err)
	}
	// Siblings that only share a prefix are fine.
	manifest(t, "a", "1", "a.b/c", "2", "ab/c", "3")
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestManifestHashCoversPathModeAndContent(t *testing.T) {
	base := manifest(t, "a", "1", "b/c", "2")
	h := base.Hash()
	if h != manifest(t, "b/c", "2", "a", "1").Hash() {
		t.Fatal("hash depends on input order")
	}
	renamed := manifest(t, "a2", "1", "b/c", "2")
	edited := manifest(t, "a", "x", "b/c", "2")
	exec := append(Manifest(nil), base...)
	exec[0].Mode = ModeExecutable
	for name, m := range map[string]Manifest{"path": renamed, "content": edited, "mode": exec} {
		if m.Hash() == h {
			t.Errorf("hash ignores %s", name)
		}
	}
	if !strings.HasPrefix(h, "sha256:") || len(h) != 71 {
		t.Fatalf("hash format %q", h)
	}
}

func FuzzCheckPathNeverEscapes(f *testing.F) {
	for _, s := range []string{"a/b", "../x", ".git/x", "a\\b", "/x", "a/./b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		if CheckPath(p) != nil {
			return
		}
		clean := filepath.ToSlash(filepath.Clean(p))
		if clean != p || clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(p) {
			t.Fatalf("accepted %q (cleans to %q)", p, clean)
		}
		for _, s := range strings.Split(p, "/") {
			if isGitDir(s) {
				t.Fatalf("accepted git dir in %q", p)
			}
		}
	})
}

func TestComposeThreeWay(t *testing.T) {
	base := manifest(t, "a", "1", "b", "1", "c", "1")
	mine := manifest(t, "a", "mine", "b", "1", "c", "1")
	// Different paths compose.
	theirs := manifest(t, "a", "1", "b", "theirs", "c", "1", "new", "n")
	c := NewComposer(mine, "")
	if cs := c.Apply(base, theirs, "T"); cs != nil {
		t.Fatalf("conflicts: %v", cs)
	}
	got, _ := c.Result()
	if want := manifest(t, "a", "mine", "b", "theirs", "c", "1", "new", "n"); got.Hash() != want.Hash() {
		t.Fatalf("composed %v", got)
	}
	// Identical edits compose.
	same := manifest(t, "a", "mine", "b", "1", "c", "1")
	c = NewComposer(mine, "")
	if cs := c.Apply(base, same, "T"); cs != nil {
		t.Fatalf("identical edits conflict: %v", cs)
	}
	// Differing edits, delete vs edit, edit vs delete, add/add conflict; nothing applied.
	for name, tc := range map[string]struct {
		target, theirs Manifest
		kind           string
	}{
		"both":          {mine, manifest(t, "a", "other", "b", "1", "c", "1"), "both_modified"},
		"delete_modify": {mine, manifest(t, "b", "1", "c", "1"), "delete_modify"},
		"modify_delete": {manifest(t, "b", "1", "c", "1"), manifest(t, "a", "x", "b", "1", "c", "1"), "modify_delete"},
		"add_add":       {manifest(t, "a", "1", "b", "1", "c", "1", "z", "m"), manifest(t, "a", "1", "b", "1", "c", "1", "z", "t"), "add_add"},
	} {
		c := NewComposer(tc.target, "")
		cs := c.Apply(base, tc.theirs, "T")
		if len(cs) != 1 || cs[0].Kind != tc.kind {
			t.Errorf("%s: %+v", name, cs)
		}
		if got, _ := c.Result(); got.Hash() != tc.target.Hash() {
			t.Errorf("%s: conflicting apply changed the target", name)
		}
	}
	// A composition that isn't a valid snapshot is reported.
	c = NewComposer(manifest(t, "x", "file"), "")
	c.Apply(Manifest{}, manifest(t, "x/y", "nested"), "T")
	if _, err := c.Result(); !errors.Is(err, ErrCollision) {
		t.Fatalf("file/dir composition: %v", err)
	}
}

func TestRules(t *testing.T) {
	files := map[string]string{
		"README.md":       "# hi",
		"api/schema.json": `{"version": 2, "name": "api"}`,
		"web/client.json": `{"apiVersion": 2.0, "x": [1, {"a": "b"}]}`,
		"bad.json":        `{"a":1} trailing`,
		"LICENSE":         "MIT",
	}
	var m Manifest
	for p, c := range files {
		m = append(m, entry(p, c))
	}
	m, _ = Normalize(m)
	read := func(e Entry) ([]byte, error) { return []byte(files[e.Path]), nil }
	rules := []Rule{
		{ID: "readme", Kind: RuleRequiredPath, Path: "README.md"},
		{ID: "missing", Kind: RuleRequiredPath, Path: "CHANGELOG.md"},
		{ID: "schema", Kind: RuleJSONValid, Path: "api/schema.json"},
		{ID: "bad", Kind: RuleJSONValid, Path: "bad.json"},
		{ID: "eq", Kind: RuleJSONPointerEqual, Left: &PointerRef{"api/schema.json", "/version"}, Right: &PointerRef{"web/client.json", "/apiVersion"}},
		{ID: "neq", Kind: RuleJSONPointerEqual, Left: &PointerRef{"api/schema.json", "/name"}, Right: &PointerRef{"web/client.json", "/x/1/a"}},
		{ID: "absent", Kind: RuleJSONPointerEqual, Left: &PointerRef{"api/schema.json", "/nope"}, Right: &PointerRef{"web/client.json", "/apiVersion"}},
		{ID: "lic", Kind: RuleBlobHash, Path: "LICENSE", SHA256: "sha256:" + Digest([]byte("MIT"))},
		{ID: "lic2", Kind: RuleBlobHash, Path: "LICENSE", SHA256: "sha256:" + Digest([]byte("GPL"))},
	}
	if err := CheckRules(rules); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"readme": "passed", "missing": "failed", "schema": "passed", "bad": "failed", "eq": "passed", "neq": "failed", "absent": "failed", "lic": "passed", "lic2": "failed"}
	for _, r := range Evaluate(rules, m, read) {
		if r.Status != want[r.Rule] {
			t.Errorf("%s: %s (%s)", r.Rule, r.Status, r.Message)
		}
	}
	// Unreadable content is an error, never a pass.
	res := Evaluate(rules[:1:1], m, func(Entry) ([]byte, error) { return nil, ErrIntegrity })
	if res[0].Status != "passed" { // required_path needs no content
		t.Fatal(res)
	}
	res = Evaluate(rules[2:3], m, func(Entry) ([]byte, error) { return nil, ErrIntegrity })
	if res[0].Status != "error" {
		t.Fatal(res)
	}
	for _, bad := range [][]Rule{
		nil,
		{{ID: "x", Kind: "shell", Path: "a"}},
		{{ID: "Bad ID", Kind: RuleRequiredPath, Path: "a"}},
		{{ID: "x", Kind: RuleRequiredPath, Path: "../a"}},
		{{ID: "x", Kind: RuleRequiredPath, Path: "a"}, {ID: "x", Kind: RuleRequiredPath, Path: "b"}},
		{{ID: "x", Kind: RuleJSONPointerEqual, Left: &PointerRef{"a", "no-slash"}, Right: &PointerRef{"b", ""}}},
		{{ID: "x", Kind: RuleBlobHash, Path: "a", SHA256: "abc"}},
	} {
		if CheckRules(bad) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if PolicyHash(rules) == PolicyHash(rules[1:]) {
		t.Fatal("policy hash ignores rules")
	}
}

func TestObjectsDurableAndScoped(t *testing.T) {
	root := t.TempDir()
	o, err := OpenObjects(root)
	if err != nil {
		t.Fatal(err)
	}
	var synced []string
	o.synced = func(p string) { synced = append(synced, p) }
	d, err := o.Put(1, 2, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := o.Get(1, 2, d); err != nil || string(b) != "hello" {
		t.Fatalf("get: %q %v", b, err)
	}
	// Scoped: the same digest in another repository or tenant isn't there.
	if _, err := o.Get(1, 3, d); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-repo read: %v", err)
	}
	if _, err := o.Get(9, 2, d); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant read: %v", err)
	}
	if _, err := o.Get(1, 2, "../../etc"); err == nil {
		t.Fatal("path digest accepted")
	}
	// A damaged object is detected on read and on reuse.
	_, file, _ := o.path(1, 2, d)
	os.Chmod(file, 0o600)
	os.WriteFile(file, []byte("HELLO"), 0o600)
	if _, err := o.Get(1, 2, d); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("damaged read: %v", err)
	}
	if _, err := o.Put(1, 2, []byte("hello")); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("damaged reuse: %v", err)
	}
	if len(synced) == 0 {
		t.Fatal("no fsync observed")
	}
}

// An object already in place, e.g. renamed there by a concurrent Put that hasn't reached its
// own fsyncs, is made durable by this Put itself: file, leaf directory and every ancestor up
// to the store root.
func TestObjectsPutEstablishesItsOwnBarriers(t *testing.T) {
	o, err := OpenObjects(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("raced")
	d := Digest(content)
	dir, file, _ := o.path(4, 5, d)
	// Simulate the other writer: directories and file exist, nothing synced.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, content, 0o400); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	o.synced = func(p string) { seen[p] = true }
	if _, err := o.Put(4, 5, content); err != nil {
		t.Fatal(err)
	}
	want := []string{file}
	for p := dir; ; p = filepath.Dir(p) {
		want = append(want, p)
		if p == o.root {
			break
		}
	}
	for _, p := range want {
		if !seen[p] {
			t.Errorf("not synced: %s", p)
		}
	}
	// A brand-new object gets the same barrier chain (plus its temp file before rename).
	seen = map[string]bool{}
	d2, err := o.Put(4, 6, []byte("fresh"))
	if err != nil {
		t.Fatal(err)
	}
	dir2, _, _ := o.path(4, 6, d2)
	for p := dir2; ; p = filepath.Dir(p) {
		if !seen[p] {
			t.Errorf("new object: not synced: %s", p)
		}
		if p == o.root {
			break
		}
	}
}

func TestTarAndGitBundleExport(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	files := map[string]string{"README.md": "# r\n", "bin/run": "#!/bin/sh\necho hi\n", "dir with space/\"q\".txt": "q", "bin/blob": "\x00\x01\x02"}
	var m Manifest
	for p, c := range files {
		e := entry(p, c)
		if p == "bin/run" {
			e.Mode = ModeExecutable
		}
		m = append(m, e)
	}
	m, err := Normalize(m)
	if err != nil {
		t.Fatal(err)
	}
	read := func(e Entry) ([]byte, error) { return []byte(files[e.Path]), nil }
	a1, err := Tar(m, read)
	if err != nil {
		t.Fatal(err)
	}
	a2, _ := Tar(m, read)
	if !bytes.Equal(a1, a2) {
		t.Fatal("tar is not deterministic")
	}
	tr := tar.NewReader(bytes.NewReader(a1))
	n := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		if string(b) != files[h.Name] || (h.Name == "bin/run") != (h.Mode == 0o755) || !h.ModTime.Equal(time.Unix(0, 0)) {
			t.Fatalf("tar entry %s mode %o", h.Name, h.Mode)
		}
		n++
	}
	if n != len(files) {
		t.Fatalf("tar has %d entries", n)
	}

	scratch := t.TempDir()
	meta := BundleMeta{Ref: "refs/heads/lab-release-1", Message: "Release 1", When: time.Unix(1700000000, 0)}
	b1, c1, err := GitBundle(context.Background(), scratch, m, read, meta)
	if err != nil {
		t.Fatal(err)
	}
	_, c2, _ := GitBundle(context.Background(), scratch, m, read, meta)
	if c1 != c2 {
		t.Fatal("export commit is not deterministic")
	}
	if left, _ := os.ReadDir(scratch); len(left) != 0 {
		t.Fatalf("scratch left behind: %v", left)
	}
	// Clone the bundle with plain git and compare content and modes.
	work := t.TempDir()
	bf := filepath.Join(work, "x.bundle")
	os.WriteFile(bf, b1, 0o600)
	clone := filepath.Join(work, "c")
	if out, err := exec.Command("git", "clone", "-q", "-b", "lab-release-1", bf, clone).CombinedOutput(); err != nil {
		t.Fatalf("clone bundle: %v %s", err, out)
	}
	for p, c := range files {
		b, err := os.ReadFile(filepath.Join(clone, filepath.FromSlash(p)))
		if err != nil || string(b) != c {
			t.Fatalf("%s: %q %v", p, b, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(clone, "bin/run")); fi.Mode()&0o100 == 0 {
		t.Fatal("executable bit lost")
	}
	out, _ := exec.Command("git", "-C", clone, "log", "-1", "--format=%H %an <%ae>").Output()
	if got := strings.TrimSpace(string(out)); got != c1+" Unbottle Lab <noreply@unbottle.invalid>" {
		t.Fatalf("commit %q", got)
	}
}

func TestMerge3(t *testing.T) {
	base := manifest(t, "a", "1", "b", "1", "c", "1")
	current := manifest(t, "a", "cur", "b", "1", "c", "1")
	proposed := manifest(t, "a", "prop", "b", "prop", "d", "new")
	files, cs := Merge3(base, current, proposed)
	if len(cs) != 1 {
		t.Fatalf("conflicts %v", cs)
	}
	kinds := map[string]string{}
	for _, c := range cs {
		kinds[c.Path] = c.Kind
	}
	if kinds["a"] != "both_modified" {
		t.Fatalf("kinds %v", kinds)
	}
	// Conflicting paths keep current's version; clean ones merge.
	if files["a"].SHA256 != Digest([]byte("cur")) || files["b"].SHA256 != Digest([]byte("prop")) || files["d"].SHA256 != Digest([]byte("new")) {
		t.Fatalf("merged %v", files)
	}
	// c: proposed deleted it, current kept base's version: a clean deletion.
	if _, ok := files["c"]; ok || kinds["c"] != "" {
		t.Fatalf("clean delete: %v %v", files, kinds)
	}
	// Identical edits coalesce.
	if _, cs := Merge3(base, current, manifest(t, "a", "cur", "b", "1", "c", "1")); len(cs) != 0 {
		t.Fatalf("identical: %v", cs)
	}
}

// Numbers compare by exact decimal value: no float64 rounding, no expansion of huge
// exponents, strings never equal numbers.
func TestFollowupCanonicalNumbersAreExact(t *testing.T) {
	same := [][2]string{
		{"1", "1.0"}, {"1", "1e0"}, {"1", "10e-1"}, {"100", "1e2"}, {"100", "1E+2"}, {"0", "-0"}, {"0", "0.000e5"}, {"-0.0", "0e-7"},
		{"9007199254740993", "9007199254740993.000"}, {"-123456789012345678901234567890", "-1.2345678901234567890123456789e29"},
		{"1e1000000000", "10e999999999"}, {"0.1", "1e-1"}, {"123.456e-1000000000000000000000", "123456e-1000000000000000000003"},
	}
	for _, p := range same {
		if a, b := CanonicalNumber(p[0]), CanonicalNumber(p[1]); a != b {
			t.Errorf("%s and %s differ: %s vs %s", p[0], p[1], a, b)
		}
	}
	diff := [][2]string{
		{"9007199254740992", "9007199254740993"}, {"-9007199254740993", "-9007199254740992"}, {"1", "-1"},
		{"0.30000000000000004", "0.3"}, {"1.0000000000000001", "1"}, {"1e1000000000", "1e1000000001"},
		{"123456789012345678901234567891", "123456789012345678901234567890"}, {"1e21", "100000000000000000000"},
	}
	for _, p := range diff {
		if a, b := CanonicalNumber(p[0]), CanonicalNumber(p[1]); a == b {
			t.Errorf("%s and %s compare equal: %s", p[0], p[1], a)
		}
	}
	if got := CanonicalNumber("1e1000000000"); len(got) > 20 {
		t.Fatalf("huge exponent expanded: %d bytes", len(got))
	}
	decode := func(s string) any {
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	eq := func(a, b string) bool { return bytes.Equal(CanonicalJSON(decode(a)), CanonicalJSON(decode(b))) }
	if !eq(`{"b":[1.0,{"x":-0}],"a":"s"}`, `{"a":"s","b":[1e0,{"x":0}]}`) || eq(`{"v":"1"}`, `{"v":1}`) ||
		eq(`{"v":[9007199254740992]}`, `{"v":[9007199254740993]}`) || eq(`[1,2]`, `[2,1]`) || eq(`null`, `false`) {
		t.Fatal("nested canonical comparison")
	}
	// Syntax validity doesn't depend on float64 range.
	for _, ok := range []string{`1e1000000000`, `{"v":-1e400}`, `[123456789012345678901234567890123456789]`} {
		if !validJSON([]byte(ok)) {
			t.Errorf("%s rejected", ok)
		}
	}
	for _, bad := range []string{`{"a":1} x`, `01`, `1.`, `.5`, `+1`, `NaN`, `{"a":}`, ``} {
		if validJSON([]byte(bad)) {
			t.Errorf("%q accepted", bad)
		}
	}
	// Through the rule engine.
	files := map[string]string{"a.json": `{"v":9007199254740992,"big":1e1000000000}`, "b.json": `{"v":9007199254740993,"big":10e999999999}`}
	var m Manifest
	for p, c := range files {
		m = append(m, entry(p, c))
	}
	m, _ = Normalize(m)
	read := func(e Entry) ([]byte, error) { return []byte(files[e.Path]), nil }
	res := Evaluate([]Rule{
		{ID: "v", Kind: RuleJSONPointerEqual, Left: &PointerRef{"a.json", "/v"}, Right: &PointerRef{"b.json", "/v"}},
		{ID: "big", Kind: RuleJSONPointerEqual, Left: &PointerRef{"a.json", "/big"}, Right: &PointerRef{"b.json", "/big"}},
		{ID: "valid", Kind: RuleJSONValid, Path: "a.json"},
	}, m, read)
	if res[0].Status != "failed" || res[1].Status != "passed" || res[2].Status != "passed" {
		t.Fatalf("rules: %+v", res)
	}
}

func TestFollowupCollisionsListsEveryPath(t *testing.T) {
	files := manifest(t, "src/a.go", "x").Map()
	add := func(p string) { files[p] = entry(p, p) }
	for _, p := range []string{"pkg", "pkg/file.go", "PKG/other.go", "Readme.md", "README.md", "readme.MD", "docs/ok.md"} {
		add(p)
	}
	got := Collisions(files)
	want := []string{"PKG/other.go", "README.md", "Readme.md", "pkg", "pkg/file.go", "readme.MD"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("collisions %v, want %v", got, want)
	}
	if c := Collisions(manifest(t, "a", "1", "a.b/c", "2", "ab/c", "3").Map()); len(c) != 0 {
		t.Fatalf("false collision: %v", c)
	}
}
