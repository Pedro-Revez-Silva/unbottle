package changes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

var ErrObjectFormat = errors.New("only SHA-1 repositories are supported")

const (
	maxTreeBytes   = 64 << 20
	maxCopyObject  = 256 << 20
	maxCachedTrees = 200_000
	catPoolSize    = 12
	mergePoolSize  = 6
)

type Store struct {
	Main string
	Dir  string

	cat      *pool
	mainCat  *pool
	merge    *pool
	refs     *pool
	trees    treeCache
	verdicts verdictCache
	hook     atomic.Pointer[func(stage string) error]
}

type treeCache struct {
	mu      sync.Mutex
	entries int
	trees   map[string][]Entry
	commits map[string]string
}

func (c *treeCache) tree(oid string) ([]Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	es, ok := c.trees[oid]
	return es, ok
}

func (c *treeCache) addTree(oid string, es []Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.trees == nil || c.entries+len(es) > maxCachedTrees {
		c.trees, c.commits, c.entries = map[string][]Entry{}, map[string]string{}, 0
	}
	c.trees[oid] = es
	c.entries += len(es) + 1
}

func (c *treeCache) commitTree(oid string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.commits[oid]
	return t, ok
}

func (c *treeCache) addCommit(oid, tree string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.commits == nil || c.entries+1 > maxCachedTrees {
		c.trees, c.commits, c.entries = map[string][]Entry{}, map[string]string{}, 0
	}
	c.commits[oid] = tree
	c.entries++
}

func run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := (&gitx.Mirror{Dir: dir}).SafeCmd(ctx, nil, args...)
	var stderr stderrTail
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, stderr.String())
	}
	return strings.TrimSpace(string(out)), nil
}

func Create(ctx context.Context, main, dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if _, err := run(ctx, filepath.Dir(dir), "init", "--bare", "-q", dir); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"gc.auto", "0"}, {"core.logAllRefUpdates", "false"}, {"receive.denyCurrentBranch", "refuse"}} {
		if _, err := run(ctx, dir, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	rel, err := filepath.Rel(filepath.Join(dir, "objects"), filepath.Join(main, "objects"))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(filepath.ToSlash(rel)+"\n"), 0o644)
}

func Open(ctx context.Context, main, dir string) (*Store, error) {
	if _, err := os.Stat(filepath.Join(dir, "objects", "info", "alternates")); err != nil {
		return nil, fmt.Errorf("changes store %s: %w", dir, err)
	}
	format, err := run(ctx, main, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, err
	}
	if format != "sha1" {
		return nil, ErrObjectFormat
	}
	return &Store{
		Main:    main,
		Dir:     dir,
		cat:     newPool(dir, catPoolSize, "cat-file", "--batch-command"),
		mainCat: newPool(main, catPoolSize, "cat-file", "--batch-command"),
		merge:   newPool(dir, mergePoolSize, "merge-tree", "--write-tree", "--no-messages", "--name-only", "--stdin"),
		refs:    newPool(main, 1, "update-ref", "--stdin"),
	}, nil
}

func (s *Store) SetHook(h func(stage string) error) {
	if h == nil {
		s.hook.Store(nil)
		return
	}
	s.hook.Store(&h)
}

func (s *Store) stage(name string) error {
	if h := s.hook.Load(); h != nil {
		return (*h)(name)
	}
	return nil
}

func (s *Store) Reap() {
	for _, p := range []*pool{s.cat, s.mainCat, s.merge, s.refs} {
		p.reap(idleLifetime)
	}
}

func (s *Store) Close() {
	for _, p := range []*pool{s.cat, s.mainCat, s.merge, s.refs} {
		p.reap(0)
	}
}

func (s *Store) Tip(ctx context.Context, branch string) (string, error) {
	var info objectInfo
	err := s.mainCat.with(ctx, func(pr *proc) error {
		var err error
		info, err = batchInfo(pr, "refs/heads/"+branch)
		return err
	})
	if err != nil {
		return "", err
	}
	if info.Type != "commit" {
		return "", fmt.Errorf("refs/heads/%s points to a %s", branch, info.Type)
	}
	return info.OID, nil
}

func (s *Store) MainHas(ctx context.Context, oid string) (bool, error) {
	err := s.mainCat.with(ctx, func(pr *proc) error {
		_, err := batchInfo(pr, oid)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) Info(ctx context.Context, oid string) (objectInfo, error) {
	var info objectInfo
	err := s.cat.with(ctx, func(pr *proc) error {
		var err error
		info, err = batchInfo(pr, oid)
		return err
	})
	return info, err
}

func (s *Store) ReadObject(ctx context.Context, oid string, max int64) (string, []byte, error) {
	var info objectInfo
	var data []byte
	err := s.cat.with(ctx, func(pr *proc) error {
		var err error
		info, data, err = batchContents(pr, oid, max)
		return err
	})
	return info.Type, data, err
}

func (s *Store) ReadTree(ctx context.Context, oid string) ([]Entry, error) {
	if es, ok := s.trees.tree(oid); ok {
		return append([]Entry(nil), es...), nil
	}
	typ, data, err := s.ReadObject(ctx, oid, maxTreeBytes)
	if err != nil {
		return nil, err
	}
	if typ != "tree" {
		return nil, fmt.Errorf("%w: %s is a %s, not a tree", ErrCorrupt, oid, typ)
	}
	es, err := ParseTree(data)
	if err != nil {
		return nil, err
	}
	s.trees.addTree(oid, es)
	return append([]Entry(nil), es...), nil
}

func (s *Store) TreeOf(ctx context.Context, commit string) (string, error) {
	if t, ok := s.trees.commitTree(commit); ok {
		return t, nil
	}
	typ, data, err := s.ReadObject(ctx, commit, maxTreeBytes)
	if err != nil {
		return "", err
	}
	if typ != "commit" {
		return "", fmt.Errorf("%w: %s is a %s, not a commit", ErrCorrupt, commit, typ)
	}
	tree, err := commitTreeOf(data)
	if err != nil {
		return "", err
	}
	s.trees.addCommit(commit, tree)
	return tree, nil
}

func (s *Store) Lookup(ctx context.Context, tree, path string) (Entry, error) {
	if path == "" {
		return Entry{Mode: ModeTree, OID: tree}, nil
	}
	cur := Entry{Mode: ModeTree, OID: tree}
	for _, seg := range strings.Split(path, "/") {
		if !cur.IsTree() {
			return Entry{}, ErrNotFound
		}
		es, err := s.ReadTree(ctx, cur.OID)
		if err != nil {
			return Entry{}, err
		}
		found := false
		for _, e := range es {
			if e.Name == seg {
				cur, found = e, true
				break
			}
		}
		if !found {
			return Entry{}, ErrNotFound
		}
	}
	return cur, nil
}

func (s *Store) Write(typ string, data []byte) (string, error) {
	return writeLoose(filepath.Join(s.Dir, "objects"), typ, data)
}

func (s *Store) Merge(ctx context.Context, base, ours, theirs string, maxConflicts int) (mergeResult, error) {
	var res mergeResult
	err := s.merge.with(ctx, func(pr *proc) error {
		var err error
		res, err = mergeOnce(pr, base, ours, theirs, maxConflicts)
		return err
	})
	return res, err
}

func (s *Store) CopyToMain(ctx context.Context, commit, tipTree string) ([]string, error) {
	tree, err := s.TreeOf(ctx, commit)
	if err != nil {
		return nil, err
	}
	mainObjects := filepath.Join(s.Main, "objects")
	seen := map[string]bool{}
	var copied []string
	var visit func(oid, typ, have string) error
	visit = func(oid, typ, have string) error {
		if oid == have || seen[oid] {
			return nil
		}
		seen[oid] = true
		present, err := s.MainHas(ctx, oid)
		if err != nil || present {
			return err
		}
		if typ == "tree" {
			entries, err := s.ReadTree(ctx, oid)
			if err != nil {
				return err
			}
			had := map[string]string{}
			if have != "" {
				prev, err := s.ReadTree(ctx, have)
				if err != nil {
					return err
				}
				for _, e := range prev {
					had[e.Name] = e.OID
				}
			}
			for _, e := range entries {
				if e.IsGitlink() {
					continue
				}
				if err := visit(e.OID, e.objectType(), had[e.Name]); err != nil {
					return err
				}
			}
		}
		gotType, data, err := s.ReadObject(ctx, oid, maxCopyObject)
		if err != nil {
			return err
		}
		if gotType != typ {
			return fmt.Errorf("%w: %s is a %s, expected a %s", ErrCorrupt, oid, gotType, typ)
		}
		if err := s.stage("copy-object"); err != nil {
			return err
		}
		written, err := writeLoose(mainObjects, typ, data)
		if err != nil {
			return err
		}
		if written != oid {
			return fmt.Errorf("%w: %s hashed to %s", ErrCorrupt, oid, written)
		}
		copied = append(copied, oid)
		return nil
	}
	if err := visit(tree, "tree", tipTree); err != nil {
		return copied, err
	}
	if err := visit(commit, "commit", ""); err != nil {
		return copied, err
	}
	for _, oid := range append([]string{tree, commit}, copied...) {
		present, err := s.MainHas(ctx, oid)
		if err != nil {
			return copied, err
		}
		if !present {
			return copied, fmt.Errorf("%w: %s did not reach the repository", ErrCorrupt, oid)
		}
	}
	return copied, nil
}

func (s *Store) MoveBranch(ctx context.Context, branch, newOID, oldOID string) error {
	ref := "refs/heads/" + branch
	err := s.refs.once(ctx, func(pr *proc) error { return casOnce(pr, ref, newOID, oldOID) })
	if err == nil {
		return nil
	}
	cur, terr := s.Tip(context.WithoutCancel(ctx), branch)
	switch {
	case terr == nil && cur == newOID:
		return nil
	case terr == nil && cur != oldOID, errors.Is(terr, ErrNotFound):
		return fmt.Errorf("%w: %v", ErrStale, err)
	}
	return err
}

func (s *Store) FirstParent(ctx context.Context, commit string) (string, error) {
	typ, data, err := s.ReadObject(ctx, commit, maxTreeBytes)
	if err != nil {
		return "", err
	}
	if typ != "commit" {
		return "", fmt.Errorf("%w: %s is a %s, not a commit", ErrCorrupt, commit, typ)
	}
	header, _, _ := strings.Cut(string(data), "\n\n")
	for _, line := range strings.Split(header, "\n") {
		if p, ok := strings.CutPrefix(line, "parent "); ok && IsOID(p) {
			return p, nil
		}
	}
	return "", nil
}
