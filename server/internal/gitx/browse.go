package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Read access to repository content. Callers validate ref names and paths first (see the
// api package); these functions additionally never pass user text where Git would read
// it as an option or a revision expression: object IDs and full ref names only, paths
// after "--" with literal pathspecs.

// ErrNotFound: the ref, object or path doesn't exist.
var ErrNotFound = errors.New("not found")

// Peel resolves a full ref name (refs/heads/x, refs/tags/x) to the commit it names.
func (m *Mirror) Peel(ctx context.Context, ref string) (string, error) {
	if !strings.HasPrefix(ref, "refs/") {
		return "", ErrNotFound
	}
	out, err := m.safe(ctx, nil, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", ErrNotFound
	}
	return strings.TrimSpace(string(out)), nil
}

// RefValue is the object a ref points at (NullOID when it doesn't exist).
func (m *Mirror) RefValue(ctx context.Context, ref string) (string, error) {
	out, err := m.safe(ctx, nil, nil, "for-each-ref", "--count=1", "--format=%(refname)%00%(objectname)", ref)
	if err != nil {
		return "", err
	}
	l := strings.TrimSpace(string(out))
	if name, oid, ok := strings.Cut(l, "\x00"); ok && name == ref {
		return oid, nil
	}
	return NullOID, nil
}

// CommitReachable reports whether sha is a commit reachable from some ref of this
// repository: an object that only exists in the store (for example from a refused push)
// is not a revision of the repository.
func (m *Mirror) CommitReachable(ctx context.Context, sha string) bool {
	if !IsSHA(sha) {
		return false
	}
	if _, err := m.safe(ctx, nil, nil, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return false
	}
	out, err := m.safe(ctx, nil, nil, "for-each-ref", "--count=1", "--format=%(refname)", "--contains", sha)
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// Ref is one ref with its target and, for annotated tags, the commit it peels to.
type Ref struct {
	Name   string // full ref name
	Object string // what the ref points at
	Commit string // the commit it names ("" when it doesn't name one)
	Date   string // committer date of Commit (ISO 8601)
}

// Refs lists refs under prefix (e.g. "refs/heads/"), newest commit first, at most limit.
func (m *Mirror) Refs(ctx context.Context, prefix string, limit int) ([]Ref, error) {
	args := []string{"for-each-ref", "--sort=-committerdate", "--sort=-*committerdate",
		"--format=%(refname)%00%(objectname)%00%(objecttype)%00%(*objectname)%00%(*objecttype)%00%(committerdate:iso-strict)%00%(*committerdate:iso-strict)"}
	if limit > 0 {
		args = append(args, "--count="+strconv.Itoa(limit))
	}
	out, err := m.safe(ctx, nil, nil, append(args, prefix)...)
	if err != nil {
		return nil, err
	}
	var refs []Ref
	for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		f := strings.Split(l, "\x00")
		if len(f) != 7 {
			continue
		}
		r := Ref{Name: f[0], Object: f[1]}
		switch {
		case f[2] == "commit":
			r.Commit, r.Date = f[1], f[5]
		case f[4] == "commit":
			r.Commit, r.Date = f[3], f[6]
		}
		refs = append(refs, r)
	}
	return refs, nil
}

// HEADTarget is the branch HEAD names (refs/heads/x), whether or not it exists yet.
func (m *Mirror) HEADTarget(ctx context.Context) string {
	out, err := m.safe(ctx, nil, nil, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (m *Mirror) HEADRef(ctx context.Context) (string, error) {
	out, err := m.safe(ctx, nil, nil, "symbolic-ref", "--quiet", "HEAD")
	var ge *ErrGit
	if errors.As(err, &ge) && ge.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// SetHEAD points HEAD at a branch (a full, validated refs/heads/ name).
func (m *Mirror) SetHEAD(ctx context.Context, ref string) error {
	if !strings.HasPrefix(ref, "refs/heads/") {
		return fmt.Errorf("HEAD must name a branch")
	}
	_, err := m.safe(ctx, nil, nil, "symbolic-ref", "HEAD", ref)
	return err
}

// TreeEntry is one entry of a Git tree.
type TreeEntry struct {
	Mode string
	Type string // blob | tree | commit (submodule)
	OID  string
	Size int64 // -1 for trees and submodules
	Path string
}

func parseTree(out []byte) []TreeEntry {
	var res []TreeEntry
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, path, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		f := strings.Fields(string(meta))
		if len(f) != 4 {
			continue
		}
		size := int64(-1)
		if f[3] != "-" {
			size, _ = strconv.ParseInt(f[3], 10, 64)
		}
		res = append(res, TreeEntry{Mode: f[0], Type: f[1], OID: f[2], Size: size, Path: string(path)})
	}
	return res
}

// Entry finds path (validated, repository-relative, non-empty) in commit's tree. Trees
// are walked by Git, so a symlink is an entry, never a directory to descend into.
func (m *Mirror) Entry(ctx context.Context, commit, path string) (TreeEntry, error) {
	if !IsSHA(commit) {
		return TreeEntry{}, ErrNotFound
	}
	out, err := m.safe(ctx, nil, nil, "ls-tree", "-z", "-l", "--full-tree", commit, "--", path)
	if err != nil {
		return TreeEntry{}, err
	}
	for _, e := range parseTree(out) {
		if e.Path == path {
			return e, nil
		}
	}
	return TreeEntry{}, ErrNotFound
}

// ListTree lists the entries of a tree (a commit's root tree when oid is a commit).
func (m *Mirror) ListTree(ctx context.Context, oid string) ([]TreeEntry, error) {
	if !IsSHA(oid) {
		return nil, ErrNotFound
	}
	out, err := m.safe(ctx, nil, nil, "ls-tree", "-z", "-l", "--full-tree", oid)
	if err != nil {
		return nil, err
	}
	return parseTree(out), nil
}

// Blob copies at most limit bytes of blob oid to w; more reports whether it was longer.
func (m *Mirror) Blob(ctx context.Context, oid string, limit int, w io.Writer) (more bool, err error) {
	if !IsSHA(oid) {
		return false, ErrNotFound
	}
	cmd := m.SafeCmd(ctx, nil, "cat-file", "blob", oid)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return false, err
	}
	n, cerr := io.Copy(w, io.LimitReader(stdout, int64(limit)))
	if cerr == nil && n == int64(limit) {
		var one [1]byte
		if k, _ := stdout.Read(one[:]); k > 0 {
			more = true
		}
	}
	io.Copy(io.Discard, stdout)
	werr := cmd.Wait()
	if cerr != nil {
		return more, cerr
	}
	if werr != nil {
		return more, &ErrGit{Args: []string{"cat-file"}, Stderr: strings.TrimSpace(stderr.String()), Err: werr}
	}
	return more, nil
}

// LogEntry is one commit in a history listing.
type LogEntry struct {
	SHA           string
	Parents       []string
	AuthorName    string
	AuthorDate    string
	CommitterName string
	CommitterDate string
	Subject       string
}

// History lists commits reachable from commit (touching path when it isn't empty),
// skipping skip and returning at most n.
func (m *Mirror) History(ctx context.Context, commit, path string, skip, n int) ([]LogEntry, error) {
	if !IsSHA(commit) {
		return nil, ErrNotFound
	}
	args := []string{"log", "-z", "--no-color", "--no-show-signature", "--no-mailmap",
		logFormat,
		"--skip=" + strconv.Itoa(skip), "-n", strconv.Itoa(n), commit, "--"}
	if path != "" {
		args = append(args, path)
	}
	out, err := m.safe(ctx, nil, nil, args...)
	if err != nil {
		return nil, err
	}
	return parseLog(out)
}

const logFormat = "--format=%H%n%P%n%an%n%aI%n%cn%n%cI%n%s"

func parseLog(out []byte) ([]LogEntry, error) {
	var res []LogEntry
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, 0); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	for sc.Scan() {
		f := strings.SplitN(strings.TrimLeft(sc.Text(), "\n"), "\n", 7)
		if len(f) != 7 {
			continue
		}
		e := LogEntry{SHA: f[0], AuthorName: f[2], AuthorDate: f[3], CommitterName: f[4], CommitterDate: f[5], Subject: f[6]}
		e.Parents = strings.Fields(f[1])
		if e.Parents == nil {
			e.Parents = []string{}
		}
		res = append(res, e)
	}
	return res, sc.Err()
}

type Readable struct {
	Total  int
	Newest []LogEntry
	Oldest *LogEntry
	Whole  int
}

func (m *Mirror) NewlyReadable(ctx context.Context, tip string, readable []string, borrow string, n int) (Readable, error) {
	var r Readable
	if !IsSHA(tip) {
		return r, ErrNotFound
	}
	var stdin bytes.Buffer
	for _, t := range readable {
		if !IsSHA(t) {
			return r, fmt.Errorf("invalid object ID %q", t)
		}
		stdin.WriteString("^" + t + "\n")
	}
	var env []string
	if borrow != "" {
		env = append(env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+borrow)
	}
	args := []string{"rev-list", "--ignore-missing", "--stdin", tip, "--"}
	cmd := m.SafeCmd(ctx, env, args...)
	cmd.Stdin = &stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return r, err
	}
	if err := cmd.Start(); err != nil {
		return r, err
	}
	var shown []string
	last := ""
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		r.Total++
		last = sc.Text()
		if len(shown) < n {
			shown = append(shown, last)
		}
	}
	if err := cmd.Wait(); err != nil {
		return r, &ErrGit{Args: args, Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	if err := sc.Err(); err != nil {
		return r, err
	}
	if r.Total > len(shown) {
		shown = append(shown, last)
	}
	if len(shown) > 0 {
		logArgs := append([]string{"log", "-z", "--no-walk=unsorted", "--no-color", "--no-show-signature", "--no-mailmap", logFormat}, shown...)
		raw, err := m.safe(ctx, nil, nil, append(logArgs, "--")...)
		if err != nil {
			return r, err
		}
		entries, err := parseLog(raw)
		if err != nil {
			return r, err
		}
		if r.Total > n && len(entries) > 0 {
			oldest := entries[len(entries)-1]
			r.Oldest, entries = &oldest, entries[:len(entries)-1]
		}
		r.Newest = entries
	}
	count, err := m.safe(ctx, nil, nil, "rev-list", "--count", tip, "--")
	if err != nil {
		return r, err
	}
	r.Whole, err = strconv.Atoi(strings.TrimSpace(string(count)))
	return r, err
}
