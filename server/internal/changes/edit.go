package changes

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	MaxPathBytes    = 4096
	MaxSegmentBytes = 255
)

const KeepMode = ""

type Op struct {
	Delete  bool
	Path    string
	Content []byte
	Mode    string
}

type EditError struct {
	Reason string
	Path   string
	Msg    string
}

func (e *EditError) Error() string { return e.Msg }

func editErr(reason, path, format string, a ...any) error {
	return &EditError{Reason: reason, Path: path, Msg: fmt.Sprintf(format, a...)}
}

func isGitDir(seg string) bool {
	t := strings.ToLower(strings.TrimRight(seg, ". "))
	return t == ".git" || t == "git~1"
}

func CheckPath(p string) error {
	switch {
	case p == "":
		return editErr("invalid_path", p, "a path is empty")
	case len(p) > MaxPathBytes:
		return editErr("invalid_path", p, "%.80s is longer than %d bytes", p, MaxPathBytes)
	case !utf8.ValidString(p):
		return editErr("invalid_path", p, "a path is not valid UTF-8")
	case strings.ContainsRune(p, '\\'):
		return editErr("invalid_path", p, "%s contains a backslash", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return editErr("invalid_path", p, "%q contains a control character", p)
		}
	}
	for _, seg := range strings.Split(p, "/") {
		switch {
		case seg == "" || seg == "." || seg == "..":
			return editErr("invalid_path", p, "%s has an empty, . or .. segment; use a repository-relative path like src/main.go", p)
		case len(seg) > MaxSegmentBytes:
			return editErr("invalid_path", p, "a segment of %.80s is longer than %d bytes", p, MaxSegmentBytes)
		case isGitDir(seg):
			return editErr("invalid_path", p, "%s names a .git directory", p)
		}
	}
	return nil
}

type editNode struct {
	deletes map[string]bool
	puts    map[string]Op
	kids    map[string]*editNode
}

func newEditNode() *editNode {
	return &editNode{deletes: map[string]bool{}, puts: map[string]Op{}, kids: map[string]*editNode{}}
}

func buildEdits(ops []Op) (*editNode, error) {
	root := newEditNode()
	seen := map[string]bool{}
	for _, op := range ops {
		if err := CheckPath(op.Path); err != nil {
			return nil, err
		}
		if seen[op.Path] {
			return nil, editErr("invalid_input", op.Path, "%s appears in more than one operation", op.Path)
		}
		seen[op.Path] = true
		segs := strings.Split(op.Path, "/")
		n := root
		for _, seg := range segs[:len(segs)-1] {
			kid, ok := n.kids[seg]
			if !ok {
				kid = newEditNode()
				n.kids[seg] = kid
			}
			n = kid
		}
		leaf := segs[len(segs)-1]
		if op.Delete {
			n.deletes[leaf] = true
		} else {
			n.puts[leaf] = op
		}
	}
	return root, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type editor struct {
	ctx       context.Context
	store     *Store
	missingOK bool
}

func (s *Store) Apply(ctx context.Context, tree string, ops []Op, missingOK bool) (string, error) {
	root, err := buildEdits(ops)
	if err != nil {
		return "", err
	}
	ed := editor{ctx: ctx, store: s, missingOK: missingOK}
	oid, err := ed.apply(tree, "", root)
	if err != nil {
		return "", err
	}
	if oid == "" {
		return s.Write("tree", nil)
	}
	return oid, nil
}

func join(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "/" + name
}

func (ed editor) apply(tree, prefix string, n *editNode) (string, error) {
	var entries []Entry
	if tree != "" {
		var err error
		if entries, err = ed.store.ReadTree(ed.ctx, tree); err != nil {
			return "", err
		}
	}
	find := func(name string) int {
		for i, e := range entries {
			if e.Name == name {
				return i
			}
		}
		return -1
	}
	remove := func(i int) { entries = append(entries[:i], entries[i+1:]...) }
	for _, name := range sortedKeys(n.deletes) {
		p := join(prefix, name)
		i := find(name)
		switch {
		case i < 0 && ed.missingOK:
		case i < 0:
			return "", editErr("not_found", p, "%s doesn't exist in the expected head", p)
		case entries[i].IsTree():
			return "", editErr("not_a_file", p, "%s is a directory; delete its files instead", p)
		default:
			remove(i)
		}
	}
	for _, name := range sortedKeys(n.kids) {
		p := join(prefix, name)
		i := find(name)
		sub := ""
		if i >= 0 {
			if !entries[i].IsTree() {
				return "", editErr("path_collision", p, "%s is a %s, not a directory; delete it in the same save to replace it", p, entries[i].Kind())
			}
			sub = entries[i].OID
		}
		oid, err := ed.apply(sub, p, n.kids[name])
		if err != nil {
			return "", err
		}
		switch {
		case oid == "" && i >= 0:
			remove(i)
		case oid == "":
		case i >= 0:
			entries[i] = Entry{Mode: ModeTree, Name: name, OID: oid}
		default:
			entries = append(entries, Entry{Mode: ModeTree, Name: name, OID: oid})
		}
	}
	for _, name := range sortedKeys(n.puts) {
		p := join(prefix, name)
		op := n.puts[name]
		i := find(name)
		if i >= 0 && entries[i].IsTree() {
			return "", editErr("path_collision", p, "%s is a directory; delete its files in the same save to replace it", p)
		}
		blob, err := ed.store.Write("blob", op.Content)
		if err != nil {
			return "", err
		}
		e := Entry{Mode: op.Mode, Name: name, OID: blob}
		if e.Mode == KeepMode {
			e.Mode = ModeFile
			if i >= 0 && entries[i].Mode == ModeExecutable {
				e.Mode = ModeExecutable
			}
		}
		if e.Mode != ModeFile && e.Mode != ModeExecutable {
			return "", editErr("unsupported_mode", p, "%s: only regular and executable files can be written", p)
		}
		if i >= 0 {
			entries[i] = e
		} else {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return "", nil
	}
	SortEntries(entries)
	data, err := EncodeTree(entries)
	if err != nil {
		return "", err
	}
	return ed.store.Write("tree", data)
}

type Altered struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	OldMode string `json:"oldMode,omitempty"`
	NewMode string `json:"newMode,omitempty"`
	OldOID  string `json:"oldOid,omitempty"`
	NewOID  string `json:"newOid,omitempty"`
}

func (s *Store) Diff(ctx context.Context, from, to string, limit int) ([]Altered, bool, error) {
	out := []Altered{}
	truncated := false
	var walk func(a, b, prefix string) error
	add := func(x Altered) bool {
		if len(out) >= limit {
			truncated = true
			return false
		}
		out = append(out, x)
		return true
	}
	walk = func(a, b, prefix string) error {
		if a == b || truncated {
			return nil
		}
		var as, bs []Entry
		var err error
		if a != "" {
			if as, err = s.ReadTree(ctx, a); err != nil {
				return err
			}
		}
		if b != "" {
			if bs, err = s.ReadTree(ctx, b); err != nil {
				return err
			}
		}
		left := map[string]Entry{}
		for _, e := range as {
			left[e.Name] = e
		}
		right := map[string]Entry{}
		for _, e := range bs {
			right[e.Name] = e
		}
		names := map[string]bool{}
		for n := range left {
			names[n] = true
		}
		for n := range right {
			names[n] = true
		}
		for _, name := range sortedKeys(names) {
			l, inL := left[name]
			r, inR := right[name]
			p := join(prefix, name)
			lTree, rTree := inL && l.IsTree(), inR && r.IsTree()
			if inL && inR && l.OID == r.OID && l.Mode == r.Mode {
				continue
			}
			sub := func(e Entry, ok, isTree bool) string {
				if ok && isTree {
					return e.OID
				}
				return ""
			}
			if lTree || rTree {
				if err := walk(sub(l, inL, lTree), sub(r, inR, rTree), p); err != nil {
					return err
				}
			}
			switch {
			case inL && !lTree && inR && !rTree:
				add(Altered{Path: p, Status: "modified", OldMode: l.Mode, NewMode: r.Mode, OldOID: l.OID, NewOID: r.OID})
			case inL && !lTree:
				add(Altered{Path: p, Status: "deleted", OldMode: l.Mode, OldOID: l.OID})
			case inR && !rTree:
				add(Altered{Path: p, Status: "added", NewMode: r.Mode, NewOID: r.OID})
			}
			if truncated {
				return nil
			}
		}
		return nil
	}
	err := walk(from, to, "")
	return out, truncated, err
}
