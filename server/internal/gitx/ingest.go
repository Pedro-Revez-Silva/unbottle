package gitx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Incoming objects (Git pushes and uploaded bundles) are written to a quarantine object
// directory inside the repository, verified there (index-pack --strict, connectivity),
// evaluated by the caller's ref policy, and only then moved into the repository's object
// store, immediately before the ref transaction. Refused pushes leave nothing behind.

// Quarantine is a temporary object directory layered over the repository's objects.
type Quarantine struct {
	m   *Mirror
	Dir string
}

// NewQuarantine creates an empty quarantine. Discard it when done. Quarantines left by an
// interrupted process (older than a day) are removed first.
func (m *Mirror) NewQuarantine() (*Quarantine, error) {
	if old, _ := filepath.Glob(filepath.Join(m.Dir, "objects", "incoming-*")); len(old) > 0 {
		for _, d := range old {
			if st, err := os.Stat(d); err == nil && time.Since(st.ModTime()) > 24*time.Hour {
				os.RemoveAll(d)
			}
		}
	}
	var b [8]byte
	rand.Read(b[:])
	dir := filepath.Join(m.Dir, "objects", "incoming-"+hex.EncodeToString(b[:]))
	if err := os.MkdirAll(filepath.Join(dir, "pack"), 0o700); err != nil {
		return nil, err
	}
	return &Quarantine{m: m, Dir: dir}, nil
}

// env makes git read the repository's objects plus the quarantine and write new objects
// into the quarantine only. GIT_QUARANTINE_PATH makes git refuse ref updates meanwhile.
func (q *Quarantine) env() []string {
	return []string{
		"GIT_OBJECT_DIRECTORY=" + q.Dir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(q.m.Dir, "objects"),
		"GIT_QUARANTINE_PATH=" + q.Dir,
	}
}

// Discard removes the quarantine and everything in it.
func (q *Quarantine) Discard() { os.RemoveAll(q.Dir) }

// IndexPack reads a pack stream into the quarantine. Thin packs are completed from the
// repository's objects; --strict refuses malformed objects (fsck rules, including
// .gitmodules checks) and broken links.
func (q *Quarantine) IndexPack(ctx context.Context, r io.Reader) error {
	_, err := q.m.safe(ctx, q.env(), r, "index-pack", "--stdin", "--fix-thin", "--strict", "--no-rev-index")
	return err
}

// Connected checks that every object reachable from tips is present (in the repository
// or the quarantine), as receive-pack does before accepting a push.
func (q *Quarantine) Connected(ctx context.Context, tips []string) error {
	if len(tips) == 0 {
		return nil
	}
	var in bytes.Buffer
	for _, t := range tips {
		if !IsSHA(t) {
			return fmt.Errorf("invalid object ID %q", t)
		}
		in.WriteString(t + "\n")
	}
	_, err := q.m.safe(ctx, q.env(), &in, "rev-list", "--objects", "--quiet", "--stdin", "--not", "--all")
	if err != nil {
		return fmt.Errorf("the pushed objects are incomplete: %w", err)
	}
	return nil
}

// Type is the type of an object visible through the quarantine ("" when missing).
func (q *Quarantine) Type(ctx context.Context, oid string) string {
	if !IsSHA(oid) {
		return ""
	}
	out, err := q.m.safe(ctx, q.env(), nil, "cat-file", "-t", oid)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// IsAncestor: a is an ancestor of b (both visible through the quarantine).
func (q *Quarantine) IsAncestor(ctx context.Context, a, b string) bool {
	if !IsSHA(a) || !IsSHA(b) {
		return false
	}
	_, err := q.m.safe(ctx, q.env(), nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

func (q *Quarantine) FirstParents(ctx context.Context, tip string, limit int) ([]string, error) {
	return firstParents(ctx, q.m, q.env(), tip, limit)
}

func (m *Mirror) FirstParents(ctx context.Context, tip string, limit int) ([]string, error) {
	return firstParents(ctx, m, nil, tip, limit)
}

func firstParents(ctx context.Context, m *Mirror, env []string, tip string, limit int) ([]string, error) {
	if !IsSHA(tip) || limit < 1 {
		return nil, fmt.Errorf("invalid first-parent history request %q", tip)
	}
	out, err := m.safe(ctx, env, nil, "rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", limit), tip)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// Migrate moves the quarantined packs into the repository's object store. Pack data goes
// first and each index last, so a pack is never visible before it is complete.
func (q *Quarantine) Migrate() error {
	src := filepath.Join(q.Dir, "pack")
	ents, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	dst := filepath.Join(q.m.Dir, "objects", "pack")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "pack-") {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool {
		ii, jj := strings.HasSuffix(names[i], ".idx"), strings.HasSuffix(names[j], ".idx")
		if ii != jj {
			return jj
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dst, n)); err == nil {
			continue // identical pack already present
		}
		if err := os.Rename(filepath.Join(src, n), filepath.Join(dst, n)); err != nil {
			return err
		}
	}
	return nil
}

// RefUpdate changes one ref from Old to New (NullOID: create / delete).
type RefUpdate struct {
	Ref string
	Old string
	New string
}

// ErrStale: a ref no longer had the expected old value; nothing was changed.
var ErrStale = errors.New("ref changed meanwhile")

// UpdateRefs applies updates as one atomic compare-and-swap transaction: all of them, or
// none when any ref no longer has its expected old value. Ref names must already be
// validated (no whitespace or control characters).
func (m *Mirror) UpdateRefs(ctx context.Context, updates []RefUpdate) error {
	var in bytes.Buffer
	for _, u := range updates {
		if strings.ContainsAny(u.Ref, " \t\r\n\x00") || !strings.HasPrefix(u.Ref, "refs/") || !IsSHA(u.Old) || !IsSHA(u.New) {
			return fmt.Errorf("invalid ref update %q", u.Ref)
		}
		switch {
		case u.New == NullOID:
			fmt.Fprintf(&in, "delete %s %s\n", u.Ref, u.Old)
		case u.Old == NullOID:
			fmt.Fprintf(&in, "create %s %s\n", u.Ref, u.New)
		default:
			fmt.Fprintf(&in, "update %s %s %s\n", u.Ref, u.New, u.Old)
		}
	}
	if in.Len() == 0 {
		return nil
	}
	_, err := m.safe(ctx, nil, &in, "update-ref", "--stdin")
	if err != nil {
		var ge *ErrGit
		if errors.As(err, &ge) && (strings.Contains(ge.Stderr, "but expected") || strings.Contains(ge.Stderr, "cannot lock ref") ||
			strings.Contains(ge.Stderr, "reference already exists") || strings.Contains(ge.Stderr, "unable to resolve reference") ||
			strings.Contains(ge.Stderr, "is at")) {
			return fmt.Errorf("%w: %s", ErrStale, ge.Stderr)
		}
		return err
	}
	return nil
}

// Bundle is the header of a git bundle (v2 or v3).
type Bundle struct {
	Prerequisites []string
	Refs          []RefUpdate // New and Ref set; Old unset
}

// ReadBundleHeader parses a bundle header from r, leaving r at the start of the pack.
// Bundles that filter objects or use another object format are refused.
func ReadBundleHeader(r *bufio.Reader) (Bundle, error) {
	var b Bundle
	sig, err := r.ReadString('\n')
	if err != nil || (sig != "# v2 git bundle\n" && sig != "# v3 git bundle\n") {
		return b, fmt.Errorf("not a git bundle")
	}
	for n := 0; ; n++ {
		if n > 100000 {
			return b, fmt.Errorf("bundle header too long")
		}
		l, err := r.ReadString('\n')
		if err != nil {
			return b, fmt.Errorf("truncated bundle header")
		}
		l = strings.TrimSuffix(l, "\n")
		switch {
		case l == "":
			return b, nil
		case strings.HasPrefix(l, "@"):
			if l != "@object-format=sha1" {
				return b, fmt.Errorf("unsupported bundle capability %q", l)
			}
		case strings.HasPrefix(l, "-"):
			oid, _, _ := strings.Cut(l[1:], " ")
			if !IsSHA(oid) {
				return b, fmt.Errorf("malformed bundle prerequisite")
			}
			b.Prerequisites = append(b.Prerequisites, oid)
		default:
			oid, ref, ok := strings.Cut(l, " ")
			if !ok || !IsSHA(oid) {
				return b, fmt.Errorf("malformed bundle reference")
			}
			b.Refs = append(b.Refs, RefUpdate{Ref: ref, New: oid})
		}
	}
}

// HasObject reports whether oid exists in the repository's object store.
func (m *Mirror) HasObject(ctx context.Context, oid string) bool {
	if !IsSHA(oid) {
		return false
	}
	_, err := m.safe(ctx, nil, nil, "cat-file", "-e", oid)
	return err == nil
}

// SafeIsAncestor: a is an ancestor of b in the repository.
func (m *Mirror) SafeIsAncestor(ctx context.Context, a, b string) bool {
	if !IsSHA(a) || !IsSHA(b) {
		return false
	}
	_, err := m.safe(ctx, nil, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// ErrConflict: the merge has conflicts.
var ErrConflict = errors.New("merge conflict")

// MergeTree computes the tree of merging b into a without touching any ref or worktree.
func (m *Mirror) MergeTree(ctx context.Context, a, b string) (string, error) {
	if !IsSHA(a) || !IsSHA(b) {
		return "", ErrNotFound
	}
	out, err := m.safe(ctx, nil, nil, "merge-tree", "--write-tree", "--no-messages", "--name-only", a, b)
	if err != nil {
		var ge *ErrGit
		if errors.As(err, &ge) && ge.ExitCode() == 1 {
			return "", ErrConflict
		}
		return "", err
	}
	tree, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if !IsSHA(tree) {
		return "", fmt.Errorf("git merge-tree: unexpected output")
	}
	return tree, nil
}

// Person is a commit author or committer.
type Person struct {
	Name, Email string
}

// CommitTree writes a commit object with the given tree, parents and message.
func (m *Mirror) CommitTree(ctx context.Context, tree string, parents []string, msg string, who Person) (string, error) {
	args := []string{"commit-tree", "--no-gpg-sign", tree}
	for _, p := range parents {
		if !IsSHA(p) {
			return "", ErrNotFound
		}
		args = append(args, "-p", p)
	}
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r == '<' || r == '>' || r == '\n' || r == '\r' || r == 0 {
				return -1
			}
			return r
		}, s)
	}
	env := []string{"GIT_AUTHOR_NAME=" + clean(who.Name), "GIT_AUTHOR_EMAIL=" + clean(who.Email),
		"GIT_COMMITTER_NAME=" + clean(who.Name), "GIT_COMMITTER_EMAIL=" + clean(who.Email)}
	out, err := m.safe(ctx, env, strings.NewReader(msg), append(args, "-F", "-")...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// CheckRefFormat validates a full ref name with Git's own rules.
func CheckRefFormat(ctx context.Context, ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return false
	}
	cmd := execSafe(ctx, "check-ref-format", ref)
	return cmd.Run() == nil
}
