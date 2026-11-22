package changes

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func CheckGit(ctx context.Context, scratch string) error {
	if err := checkGit(ctx, scratch); err != nil {
		return fmt.Errorf("the installed git lacks what changes need (cat-file --batch-command, merge-tree --write-tree --stdin with a merge base, update-ref --stdin transactions; git 2.45 or later): %w", err)
	}
	return nil
}

func checkGit(ctx context.Context, scratch string) error {
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(scratch, "changes-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	main := filepath.Join(dir, "main.git")
	if _, err := run(ctx, dir, "init", "--bare", "-q", main); err != nil {
		return err
	}
	store := filepath.Join(dir, "changes.git")
	if err := Create(ctx, main, store); err != nil {
		return err
	}
	s, err := Open(ctx, main, store)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.probe(ctx)
}

func (s *Store) probe(ctx context.Context) error {
	who := Signature{Name: "Unbottle", Email: "noreply@users.noreply.unbottle", When: time.Unix(0, 0)}
	commit := func(tree string, parents ...string) (string, error) {
		return writeLoose(filepath.Join(s.Main, "objects"), "commit", CommitObject(tree, parents, who, who, "probe"))
	}
	if _, err := writeLoose(filepath.Join(s.Main, "objects"), "tree", nil); err != nil {
		return err
	}
	base, err := commit(EmptyTree)
	if err != nil {
		return err
	}
	if err := s.MoveBranch(ctx, "main", base, "0000000000000000000000000000000000000000"); err != nil {
		return fmt.Errorf("update-ref: %w", err)
	}
	tip, err := s.Tip(ctx, "main")
	if err != nil || tip != base {
		return fmt.Errorf("cat-file: tip %q: %v", tip, err)
	}
	oursTree, err := s.Apply(ctx, EmptyTree, []Op{{Path: "a", Content: []byte("one\n")}}, false)
	if err != nil {
		return err
	}
	theirsTree, err := s.Apply(ctx, EmptyTree, []Op{{Path: "a", Content: []byte("two\n")}}, false)
	if err != nil {
		return err
	}
	ours, err := s.Write("commit", CommitObject(oursTree, []string{base}, who, who, "ours"))
	if err != nil {
		return err
	}
	theirs, err := s.Write("commit", CommitObject(theirsTree, []string{base}, who, who, "theirs"))
	if err != nil {
		return err
	}
	res, err := s.Merge(ctx, base, ours, theirs, 10)
	if err != nil {
		return fmt.Errorf("merge-tree: %w", err)
	}
	if res.Clean || len(res.Conflicts) != 1 || res.Conflicts[0] != "a" {
		return fmt.Errorf("merge-tree: unexpected result %+v", res)
	}
	return nil
}
