package api

import (
	"fmt"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

func TestGetPRUsesCachedDiffStatsWithoutParsingColdDiff(t *testing.T) {
	f := newSyncFixture(t)
	// Replace the server's diff cache with a fresh empty cache to simulate a cold open.
	f.srv.Cache = diff.NewCache(1_000_000)

	var p PR
	if code := f.author.do("GET", f.base, nil, &p); code != 200 {
		t.Fatalf("GET %s: %d", f.base, code)
	}
	if p.Stats == nil || p.Stats.Files == 0 {
		t.Fatalf("expected saved stats on a cold diff cache, got %+v", p.Stats)
	}
	repo, err := f.srv.loadRepo(t.Context(), "name=?", "r")
	if err != nil {
		t.Fatalf("loadRepo: %v", err)
	}
	if _, ok := f.srv.Cache.Peek(repoCacheKey(repo)+":"+p.MergeBase, p.HeadSHA); ok {
		t.Fatalf("GET /api/prs/{id} populated the diff cache synchronously")
	}

	// Fetching /diff warms the cache; a subsequent GET /api/prs/{id} includes Stats.
	var manifest map[string]any
	if code := f.author.do("GET", fmt.Sprintf("%s/diff", f.base), nil, &manifest); code != 200 {
		t.Fatalf("GET diff: %d", code)
	}
	var warm PR
	if code := f.author.do("GET", f.base, nil, &warm); code != 200 {
		t.Fatalf("GET warm PR: %d", code)
	}
	if warm.Stats == nil || warm.Stats.Files == 0 {
		t.Fatalf("expected cached stats after /diff, got %+v", warm.Stats)
	}
}
