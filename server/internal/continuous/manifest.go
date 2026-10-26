// Package continuous is the content engine of the experimental Continuous Lab: bounded,
// content-addressed file snapshots (manifests), their canonical hashes, path rules,
// three-way composition, declarative validation rules and export formats. It knows
// nothing about users or HTTP; the api package enforces access and persistence.
package continuous

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Limits of the proof of concept. A revision is a whole manifest held in memory and in one
// database row; these bounds keep that honest.
const (
	MaxFiles        = 1000
	MaxFileBytes    = 1 << 20
	MaxTotalBytes   = 16 << 20
	MaxOperations   = 1000
	MaxPathBytes    = 1024
	MaxSegmentBytes = 255
)

// Modes a lab file can have.
const (
	ModeFile       = "file"
	ModeExecutable = "executable"
)

// GitMode is the Git file mode of a lab mode.
func GitMode(mode string) string {
	if mode == ModeExecutable {
		return "100755"
	}
	return "100644"
}

// Entry is one file of a snapshot. SHA256 is the lower-case hex digest of its bytes.
type Entry struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func (e Entry) same(o Entry) bool {
	return e.Mode == o.Mode && e.SHA256 == o.SHA256 && e.Size == o.Size
}

// Manifest is a snapshot's file list, sorted by path bytes, without duplicates.
type Manifest []Entry

// ErrPath is an invalid or unsupported path; ErrMode an unsupported mode; ErrCollision two
// paths that can't coexist; ErrLimit a size bound.
var (
	ErrPath      = errors.New("invalid path")
	ErrMode      = errors.New("unsupported mode")
	ErrCollision = errors.New("path collision")
	ErrLimit     = errors.New("limit exceeded")
)

// PathError names the offending path(s).
type PathError struct {
	Kind  error
	Paths []string
	Msg   string
}

func (e *PathError) Error() string { return e.Msg }
func (e *PathError) Unwrap() error { return e.Kind }

func pathErr(kind error, msg string, paths ...string) error {
	return &PathError{Kind: kind, Paths: paths, Msg: msg}
}

// CheckPath validates one repository-relative file path (API-CONTRACT "Paths and modes").
func CheckPath(p string) error {
	switch {
	case p == "":
		return pathErr(ErrPath, "path is empty", p)
	case len(p) > MaxPathBytes:
		return pathErr(ErrPath, fmt.Sprintf("path is longer than %d bytes", MaxPathBytes), p)
	case !utf8.ValidString(p):
		return pathErr(ErrPath, "path is not valid UTF-8", p)
	case strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/"):
		return pathErr(ErrPath, "path must be relative, without a leading or trailing /", p)
	case strings.ContainsRune(p, '\\'):
		return pathErr(ErrPath, "path must not contain \\", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return pathErr(ErrPath, "path contains a control character", p)
		}
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		switch {
		case s == "" || s == "." || s == "..":
			return pathErr(ErrPath, "path has an empty, . or .. segment", p)
		case len(s) > MaxSegmentBytes:
			return pathErr(ErrPath, fmt.Sprintf("a path segment is longer than %d bytes", MaxSegmentBytes), p)
		case strings.HasSuffix(s, ".") || strings.HasSuffix(s, " "):
			return pathErr(ErrPath, "a path segment ends in a dot or space", p)
		case isGitDir(s):
			return pathErr(ErrPath, "paths must not contain a .git directory", p)
		case i == 0 && strings.EqualFold(s, ".unbottle"):
			return pathErr(ErrPath, ".unbottle/ is reserved", p)
		}
	}
	return nil
}

// isGitDir: ".git" in any case, with trailing dots or spaces, or its 8.3 short name.
func isGitDir(s string) bool {
	t := strings.ToLower(strings.TrimRight(s, ". "))
	return t == ".git" || t == "git~1"
}

// CheckMode accepts only the two supported file modes.
func CheckMode(m string) error {
	if m != ModeFile && m != ModeExecutable {
		return pathErr(ErrMode, fmt.Sprintf("mode %q is not supported (use file or executable)", m))
	}
	return nil
}

// Normalize sorts m and checks every path, mode, digest, the collision rules and limits.
// It returns a new slice.
func Normalize(m Manifest) (Manifest, error) {
	out := append(Manifest(nil), m...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if len(out) > MaxFiles {
		return nil, pathErr(ErrLimit, fmt.Sprintf("a revision can hold at most %d files", MaxFiles))
	}
	var total int64
	folded := map[string]string{}
	for i, e := range out {
		if err := CheckPath(e.Path); err != nil {
			return nil, err
		}
		if err := CheckMode(e.Mode); err != nil {
			return nil, err
		}
		if !validHex(e.SHA256) || e.Size < 0 {
			return nil, fmt.Errorf("entry %q has an invalid digest", e.Path)
		}
		if e.Size > MaxFileBytes {
			return nil, pathErr(ErrLimit, fmt.Sprintf("%s is larger than %d bytes", e.Path, MaxFileBytes), e.Path)
		}
		total += e.Size
		if i > 0 && out[i-1].Path == e.Path {
			return nil, pathErr(ErrCollision, "duplicate path "+e.Path, e.Path)
		}
		f := strings.ToLower(e.Path)
		if o, ok := folded[f]; ok {
			return nil, pathErr(ErrCollision, fmt.Sprintf("%s and %s differ only in case", o, e.Path), o, e.Path)
		}
		folded[f] = e.Path
	}
	if total > MaxTotalBytes {
		return nil, pathErr(ErrLimit, fmt.Sprintf("a revision can hold at most %d bytes", MaxTotalBytes))
	}
	// A file can't also be a directory: any path that is a proper prefix + "/" of another.
	// Case-folded, so exports to case-insensitive filesystems can't collide either.
	files := make(map[string]string, len(out))
	for _, e := range out {
		files[strings.ToLower(e.Path)] = e.Path
	}
	for _, e := range out {
		p := strings.ToLower(e.Path)
		for i := strings.IndexByte(p, '/'); i >= 0; i = nextSlash(p, i) {
			if f, ok := files[p[:i]]; ok {
				return nil, pathErr(ErrCollision, fmt.Sprintf("%s is a file, so %s can't be inside it", f, e.Path), f, e.Path)
			}
		}
	}
	return out, nil
}

func nextSlash(p string, i int) int {
	j := strings.IndexByte(p[i+1:], '/')
	if j < 0 {
		return -1
	}
	return i + 1 + j
}

func validHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

// Hash is the canonical manifest hash: "sha256:" + SHA-256 of a versioned header and one
// line per entry (mode, blob digest, size, path), sorted by path. m must be normalized.
func (m Manifest) Hash() string {
	h := sha256.New()
	h.Write([]byte("unbottle-lab-manifest-v1\n"))
	for _, e := range m {
		fmt.Fprintf(h, "%s %s %d %s\n", GitMode(e.Mode), e.SHA256, e.Size, e.Path)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// TotalBytes is the sum of file sizes.
func (m Manifest) TotalBytes() int64 {
	var n int64
	for _, e := range m {
		n += e.Size
	}
	return n
}

// Map indexes m by path.
func (m Manifest) Map() map[string]Entry {
	out := make(map[string]Entry, len(m))
	for _, e := range m {
		out[e.Path] = e
	}
	return out
}

// Get finds a path.
func (m Manifest) Get(p string) (Entry, bool) {
	i := sort.Search(len(m), func(i int) bool { return m[i].Path >= p })
	if i < len(m) && m[i].Path == p {
		return m[i], true
	}
	return Entry{}, false
}

func fromMap(files map[string]Entry) Manifest {
	out := make(Manifest, 0, len(files))
	for _, e := range files {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// FileChange is one path that differs between two manifests.
type FileChange struct {
	Path   string `json:"path"`
	Status string `json:"status"` // added, modified, deleted, mode_changed
	Old    *Entry `json:"-"`
	New    *Entry `json:"-"`
}

// Diff lists the paths that differ from a to b, sorted.
func Diff(a, b Manifest) []FileChange {
	am, bm := a.Map(), b.Map()
	var out []FileChange
	for _, e := range a {
		e := e
		n, ok := bm[e.Path]
		switch {
		case !ok:
			out = append(out, FileChange{Path: e.Path, Status: "deleted", Old: &e})
		case !e.same(n):
			st := "modified"
			if e.SHA256 == n.SHA256 {
				st = "mode_changed"
			}
			out = append(out, FileChange{Path: e.Path, Status: st, Old: &e, New: &n})
		}
	}
	for _, e := range b {
		e := e
		if _, ok := am[e.Path]; !ok {
			out = append(out, FileChange{Path: e.Path, Status: "added", New: &e})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Conflict is a path two sides changed incompatibly. Kind: both_modified, modify_delete
// (incoming modification of a path the target deleted), delete_modify (incoming deletion of
// a path the target modified), add_add, or path_collision (the composition is not a valid
// snapshot).
type Conflict struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	// Sources are caller-defined labels of the sides involved (e.g. revision IDs).
	Sources []string `json:"inputs,omitempty"`
}

// Composer applies deltas onto a target, three-way per path.
type Composer struct {
	files  map[string]Entry
	setter map[string]string // path -> label of the delta that last changed it
}

// NewComposer starts from target (copied).
func NewComposer(target Manifest, label string) *Composer {
	c := &Composer{files: target.Map(), setter: map[string]string{}}
	for p := range c.files {
		c.setter[p] = label
	}
	return c
}

// Apply merges the change from base to theirs: a path theirs changed is taken when the
// target still has base's version, kept when the target already equals theirs, and is a
// conflict otherwise. Paths theirs didn't change keep the target's version. Nothing is
// applied when there's a conflict.
func (c *Composer) Apply(base, theirs Manifest, label string) []Conflict {
	var conflicts []Conflict
	type set struct {
		p string
		e *Entry
	}
	var sets []set
	for _, d := range Diff(base, theirs) {
		cur, has := c.files[d.Path]
		var curp *Entry
		if has {
			curp = &cur
		}
		switch {
		case eqp(curp, d.Old):
			sets = append(sets, set{d.Path, d.New})
		case eqp(curp, d.New):
		default:
			kind := "both_modified"
			switch {
			case d.Old == nil:
				kind = "add_add"
			case d.New == nil:
				kind = "delete_modify"
			case curp == nil:
				kind = "modify_delete"
			}
			src := []string{label}
			if prev := c.setter[d.Path]; prev != "" && prev != label {
				src = []string{prev, label}
			}
			conflicts = append(conflicts, Conflict{Path: d.Path, Kind: kind, Sources: src})
		}
	}
	if len(conflicts) > 0 {
		return conflicts
	}
	for _, s := range sets {
		if s.e == nil {
			delete(c.files, s.p)
		} else {
			c.files[s.p] = *s.e
		}
		c.setter[s.p] = label
	}
	return nil
}

func eqp(a, b *Entry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.same(*b)
}

// Result is the composed manifest, normalized. A composition that isn't a valid snapshot
// (case or file/directory collision, limits) returns the error.
func (c *Composer) Result() (Manifest, error) {
	return Normalize(fromMap(c.files))
}

// Merge3 merges proposed (a change from base) onto current, path by path: paths proposed
// didn't change keep current's version, paths current still has at base's version take
// proposed's, identical results coalesce, and every other path is a conflict that keeps
// current's version in the returned files. Conflict kinds are as in Composer.Apply, from
// the proposed side.
func Merge3(base, current, proposed Manifest) (map[string]Entry, []Conflict) {
	files := current.Map()
	var conflicts []Conflict
	for _, d := range Diff(base, proposed) {
		cur, has := files[d.Path]
		var curp *Entry
		if has {
			curp = &cur
		}
		switch {
		case eqp(curp, d.Old):
			if d.New == nil {
				delete(files, d.Path)
			} else {
				files[d.Path] = *d.New
			}
		case eqp(curp, d.New):
		default:
			kind := "both_modified"
			switch {
			case d.Old == nil:
				kind = "add_add"
			case d.New == nil:
				kind = "delete_modify"
			case curp == nil:
				kind = "modify_delete"
			}
			conflicts = append(conflicts, Conflict{Path: d.Path, Kind: kind})
		}
	}
	return files, conflicts
}

// FromMap builds a normalized manifest from a path map.
func FromMap(files map[string]Entry) (Manifest, error) { return Normalize(fromMap(files)) }

// Collisions lists, sorted, every path of files that can't coexist with another: paths
// equal after case folding, and a file whose name (case-folded) is a directory of another
// path, together with every path inside it. Normalize reports only the first; conflict
// resolution needs them all.
func Collisions(files map[string]Entry) []string {
	byFold := map[string][]string{}
	for p := range files {
		f := strings.ToLower(p)
		byFold[f] = append(byFold[f], p)
	}
	hit := map[string]bool{}
	for _, ps := range byFold {
		if len(ps) > 1 {
			for _, p := range ps {
				hit[p] = true
			}
		}
	}
	for p := range files {
		f := strings.ToLower(p)
		for i := strings.IndexByte(f, '/'); i >= 0; i = nextSlash(f, i) {
			if ps, ok := byFold[f[:i]]; ok {
				hit[p] = true
				for _, q := range ps {
					hit[q] = true
				}
			}
		}
	}
	out := make([]string, 0, len(hit))
	for p := range hit {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
