package changes

import (
	"context"
	"strconv"
	"strings"
	"sync"
)

const (
	maxVerdictPaths  = 5000
	maxCachedVerdict = 100_000
	maxCachedSides   = 200_000
)

type Verdict struct {
	Clean         bool
	Conflicts     []string
	Truncated     bool
	NothingToLand bool
}

type side struct {
	paths     map[string]bool
	adds      bool
	deletes   bool
	truncated bool
	opaque    bool
}

type verdictCache struct {
	mu       sync.Mutex
	verdicts map[string]Verdict
	sides    map[string]*side
	entries  int
}

func (c *verdictCache) verdict(key string) (Verdict, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.verdicts[key]
	return v, ok
}

func (c *verdictCache) addVerdict(key string, v Verdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.verdicts == nil || len(c.verdicts) >= maxCachedVerdict {
		c.verdicts = map[string]Verdict{}
	}
	c.verdicts[key] = v
}

func (c *verdictCache) side(key string) (*side, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.sides[key]
	return s, ok
}

func (c *verdictCache) addSide(key string, s *side) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sides == nil || c.entries+len(s.paths)+1 > maxCachedSides {
		c.sides, c.entries = map[string]*side{}, 0
	}
	c.sides[key] = s
	c.entries += len(s.paths) + 1
}

func (s *Store) Verdict(ctx context.Context, base, tip, head string, maxConflicts int) (Verdict, error) {
	key := base + tip + head + strconv.Itoa(maxConflicts)
	if v, ok := s.verdicts.verdict(key); ok {
		return v.copy(), nil
	}
	v, err := s.verdict(ctx, base, tip, head, maxConflicts)
	if err != nil {
		return Verdict{}, err
	}
	s.verdicts.addVerdict(key, v)
	return v.copy(), nil
}

func (v Verdict) copy() Verdict {
	v.Conflicts = append([]string{}, v.Conflicts...)
	return v
}

func (s *Store) verdict(ctx context.Context, base, tip, head string, maxConflicts int) (Verdict, error) {
	baseTree, err := s.TreeOf(ctx, base)
	if err != nil {
		return Verdict{}, err
	}
	tipTree, err := s.TreeOf(ctx, tip)
	if err != nil {
		return Verdict{}, err
	}
	headTree, err := s.TreeOf(ctx, head)
	if err != nil {
		return Verdict{}, err
	}
	switch {
	case tipTree == baseTree:
		return Verdict{Clean: true, NothingToLand: headTree == tipTree}, nil
	case headTree == baseTree:
		return Verdict{Clean: true, NothingToLand: true}, nil
	}
	ours, err := s.sideOf(ctx, baseTree, tipTree)
	if err != nil {
		return Verdict{}, err
	}
	theirs, err := s.sideOf(ctx, baseTree, headTree)
	if err != nil {
		return Verdict{}, err
	}
	if independent(ours, theirs) {
		return Verdict{Clean: true}, nil
	}
	res, err := s.Merge(ctx, base, tip, head, maxConflicts)
	if err != nil {
		return Verdict{}, err
	}
	return Verdict{Clean: res.Clean, Conflicts: res.Conflicts, Truncated: res.Truncated, NothingToLand: res.Clean && res.Tree == tipTree}, nil
}

func (s *Store) sideOf(ctx context.Context, from, to string) (*side, error) {
	key := from + to
	if sd, ok := s.verdicts.side(key); ok {
		return sd, nil
	}
	sd := &side{paths: map[string]bool{}}
	if err := s.walkSide(ctx, sd, from, to, ""); err != nil {
		return nil, err
	}
	s.verdicts.addSide(key, sd)
	return sd, nil
}

func (s *Store) walkSide(ctx context.Context, sd *side, a, b, prefix string) error {
	if a == b || sd.truncated {
		return nil
	}
	left, err := s.treeEntries(ctx, a)
	if err != nil {
		return err
	}
	right, err := s.treeEntries(ctx, b)
	if err != nil {
		return err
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
		if inL && inR && l.OID == r.OID && l.Mode == r.Mode {
			continue
		}
		p := join(prefix, name)
		before := len(sd.paths)
		lTree, rTree := inL && l.IsTree(), inR && r.IsTree()
		if lTree || rTree {
			if err := s.walkSide(ctx, sd, treeOID(l, lTree), treeOID(r, rTree), p); err != nil {
				return err
			}
		}
		lFile, rFile := inL && !lTree, inR && !rTree
		if lFile || rFile {
			sd.paths[p] = true
			sd.adds = sd.adds || !lFile
			sd.deletes = sd.deletes || !rFile
		}
		if len(sd.paths) == before && !sd.truncated {
			sd.opaque = true
		}
		if len(sd.paths) > maxVerdictPaths {
			sd.truncated = true
			return nil
		}
	}
	return nil
}

func (s *Store) treeEntries(ctx context.Context, oid string) (map[string]Entry, error) {
	out := map[string]Entry{}
	if oid == "" {
		return out, nil
	}
	es, err := s.ReadTree(ctx, oid)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		out[e.Name] = e
	}
	return out, nil
}

func treeOID(e Entry, isTree bool) string {
	if isTree {
		return e.OID
	}
	return ""
}

func independent(ours, theirs *side) bool {
	if ours.truncated || theirs.truncated || ours.opaque || theirs.opaque {
		return false
	}
	if (ours.deletes && theirs.adds) || (theirs.deletes && ours.adds) {
		return false
	}
	return disjoint(ours.paths, theirs.paths) && disjoint(theirs.paths, ours.paths)
}

func disjoint(a, b map[string]bool) bool {
	for p := range a {
		if b[p] {
			return false
		}
		for i := strings.LastIndexByte(p, '/'); i > 0; i = strings.LastIndexByte(p[:i], '/') {
			if b[p[:i]] {
				return false
			}
		}
	}
	return true
}
