package api

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestChangeLandsCoalescePRRefresh(t *testing.T) {
	f := newChangeFixture(t)
	const prs, lands = 12, 10
	var ids []int64
	for i := 0; i < prs; i++ {
		branch := fmt.Sprintf("feat%d", i)
		mustGit(t, f.h.clone, "", "checkout", "-q", "-b", branch, "main")
		f.h.commit(t, fmt.Sprintf("feature%d.txt", i), "f\n", branch)
		mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", branch)
		mustGit(t, f.h.clone, "", "checkout", "-q", "main")
		var pr PR
		base := "main"
		if i%2 == 1 {
			base = "refs/heads/main"
		}
		if code := f.carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": branch, "headRef": branch, "baseRef": base}, &pr); code != 201 {
			t.Fatalf("PR %s: %d", branch, code)
		}
		ids = append(ids, pr.ID)
	}
	release := make(chan struct{})
	hits := make(chan struct{}, 100)
	f.hook(func(_ context.Context, stage string) error {
		if stage == "branch-refresh" {
			hits <- struct{}{}
			<-release
		}
		return nil
	})
	eng := f.e.srv.changes.Load()
	for i := 0; i < lands; i++ {
		ch := f.create(f.dan, fmt.Sprintf("land %d", i))
		ch = f.mustSave(f.dan, ch.ID, ch.Head, put(fmt.Sprintf("landed%d.txt", i), "x\n"))
		if code, body := f.land(f.dan, ch.ID, ch.Head); code != 200 {
			t.Fatalf("land %d while the refresh is held: %d %v", i, code, body)
		}
	}
	close(release)
	deadline := time.Now().Add(20 * time.Second)
	for {
		eng.rmu.Lock()
		idle := len(eng.refreshing) == 0
		eng.rmu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the coalesced refresh never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runs := eng.refreshRuns.Load(); runs != 2 || len(hits) != 2 {
		t.Fatalf("%d lands ran %d refreshes (%d hook hits), want 2", lands, runs, len(hits))
	}
	tip := f.tip()
	for _, id := range ids {
		var base, mb string
		f.e.srv.DB.QueryRow(`SELECT base_sha, merge_base FROM prs WHERE id=?`, id).Scan(&base, &mb)
		if base != tip || mb == "" || mb == tip {
			t.Fatalf("PR %d after the lands: base %s merge base %s, tip %s", id, base, mb, tip)
		}
	}
}
