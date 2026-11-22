package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func (m *Mirror) CopyClosure(ctx context.Context, dst *Mirror, tips []string) error {
	var revs bytes.Buffer
	for _, t := range tips {
		if !IsSHA(t) {
			return fmt.Errorf("invalid object ID %q", t)
		}
		revs.WriteString(t + "\n")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	pack := m.SafeCmd(ctx, nil, "pack-objects", "--revs", "--stdout", "--quiet", "--delta-base-offset")
	index := dst.SafeCmd(ctx, nil, "index-pack", "--stdin", "--strict", "--no-rev-index")
	var packErr, indexErr bytes.Buffer
	pack.Stdin, pack.Stdout, pack.Stderr = &revs, w, &packErr
	index.Stdin, index.Stderr = r, &indexErr
	if err := index.Start(); err != nil {
		r.Close()
		w.Close()
		return err
	}
	r.Close()
	startErr := pack.Start()
	w.Close()
	packWait := startErr
	if startErr == nil {
		packWait = pack.Wait()
	}
	indexWait := index.Wait()
	if packWait != nil {
		return &ErrGit{Args: []string{"pack-objects"}, Stderr: strings.TrimSpace(packErr.String()), Err: packWait}
	}
	if indexWait != nil {
		return &ErrGit{Args: []string{"index-pack"}, Stderr: strings.TrimSpace(indexErr.String()), Err: indexWait}
	}
	return nil
}

type MissingCommitsError struct {
	Refs []string
}

func (e *MissingCommitsError) Error() string {
	return "the repository no longer has the published commits of " + strings.Join(e.Refs, ", ")
}

func BuildSnapshot(ctx context.Context, full *Mirror, root, name string, refs map[string]string, head string) (*Mirror, error) {
	dir := filepath.Join(root, name+".git")
	if _, err := os.Stat(dir); err == nil {
		return nil, fmt.Errorf("snapshot %s already exists", name)
	}
	snap, err := Open(root, name, "")
	if err != nil {
		return nil, err
	}
	built := false
	defer func() {
		if !built {
			os.RemoveAll(dir)
		}
	}()
	tips := make([]string, 0, len(refs))
	updates := make([]RefUpdate, 0, len(refs))
	missing := &MissingCommitsError{}
	for _, ref := range sortedRefs(refs) {
		present, err := full.CommitPresent(ctx, refs[ref])
		if err != nil {
			return nil, err
		}
		if !present {
			missing.Refs = append(missing.Refs, ref)
		}
		tips = append(tips, refs[ref])
		updates = append(updates, RefUpdate{Ref: ref, Old: NullOID, New: refs[ref]})
	}
	if len(missing.Refs) > 0 {
		return nil, missing
	}
	if len(tips) > 0 {
		if err := full.CopyClosure(ctx, snap, tips); err != nil {
			return nil, err
		}
	}
	if err := snap.UpdateRefs(ctx, updates); err != nil {
		return nil, err
	}
	if err := snap.SetHEAD(ctx, head); err != nil {
		return nil, err
	}
	if err := snap.MatchesSnapshot(ctx, refs); err != nil {
		return nil, err
	}
	if got := snap.HEADTarget(ctx); got != head {
		return nil, fmt.Errorf("%w: HEAD names %q, not %q", ErrSnapshotMismatch, got, head)
	}
	built = true
	return snap, nil
}

var ErrSnapshotMismatch = errors.New("the snapshot does not match its publications")

const EmptySnapshotHEAD = "refs/heads/main"

func (m *Mirror) MatchesSnapshot(ctx context.Context, refs map[string]string) error {
	mismatch := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrSnapshotMismatch, fmt.Sprintf(format, args...))
	}
	if _, err := os.Stat(filepath.Join(m.Dir, "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
		return mismatch("it borrows objects from another store")
	}
	out, err := m.safe(ctx, nil, nil, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)")
	if err != nil {
		return mismatch("%v", err)
	}
	found := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\x00")
		if len(f) != 3 || f[2] != "" {
			return mismatch("unexpected ref %q", strings.ReplaceAll(line, "\x00", " "))
		}
		found[f[0]] = f[1]
	}
	if len(found) != len(refs) {
		return mismatch("%d refs, %d publications", len(found), len(refs))
	}
	for ref, sha := range refs {
		if found[ref] != sha {
			return mismatch("%s is at %q, published at %s", ref, found[ref], sha)
		}
	}
	if head := m.HEADTarget(ctx); refs[head] == "" && (len(refs) > 0 || head != EmptySnapshotHEAD) {
		return mismatch("HEAD names %q, which is not published", head)
	}
	if _, err := m.safe(ctx, nil, nil, "fsck", "--connectivity-only", "--no-dangling", "--no-progress"); err != nil {
		return mismatch("%v", err)
	}
	return nil
}

func (m *Mirror) CommitPresent(ctx context.Context, sha string) (bool, error) {
	if !IsSHA(sha) {
		return false, fmt.Errorf("invalid object ID %q", sha)
	}
	cmd := m.SafeCmd(ctx, nil, "cat-file", "--batch-check")
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(sha+"\n"), &stdout, &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		return false, &ErrGit{Args: []string{"cat-file"}, Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	out := stdout.Bytes()
	switch f := strings.Fields(string(out)); {
	case len(f) == 2 && f[0] == sha && f[1] == "missing":
		return false, nil
	case len(f) == 3 && f[0] == sha:
		return f[1] == "commit", nil
	}
	return false, fmt.Errorf("git cat-file: unexpected answer %q", strings.TrimSpace(string(out)))
}

func sortedRefs(refs map[string]string) []string {
	out := make([]string, 0, len(refs))
	for ref := range refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

func OpenExisting(root, name string) (*Mirror, error) {
	dir := filepath.Join(root, name+".git")
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		return nil, err
	}
	return &Mirror{Dir: dir}, nil
}
