package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

type statsFixture struct {
	t     *testing.T
	e     *wenv
	carol client
	h     *hosted
	pr    PR
}

func newStatsFixture(t *testing.T) *statsFixture {
	t.Helper()
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	f := &statsFixture{t: t, e: e, carol: carol, h: h}
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feat")
	writeFile(t, h.clone, "pixel.bin", "a\x00b\x00c")
	writeFile(t, h.clone, "src/app.go", "package app\n\nvar one = 1\n\nfunc App() int { return one }\n")
	h.commit(t, "notes.txt", "a\nb\nc\n", "feature")
	f.push("feat")
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feat", "headRef": "feat", "baseRef": "main"}, &f.pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	return f
}

var fixtureStats = storedPRStats{files: 3, adds: 6, dels: 1}

func (f *statsFixture) push(branch string) {
	f.t.Helper()
	mustGit(f.t, f.h.clone, f.carol.token, "push", "-q", "origin", branch)
}

func (f *statsFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.e.srv.DB.Exec(q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *statsFixture) saved() (st storedPRStats, head string) {
	f.t.Helper()
	if err := f.e.srv.DB.QueryRow(`SELECT stats_files, stats_adds, stats_dels, stats_sha, head_sha FROM prs WHERE id=?`, f.pr.ID).
		Scan(&st.files, &st.adds, &st.dels, &st.sha, &head); err != nil {
		f.t.Fatal(err)
	}
	return st, head
}

func (f *statsFixture) wantSaved(want storedPRStats) {
	f.t.Helper()
	got, head := f.saved()
	want.sha = head
	if head == "" || got != want {
		f.t.Fatalf("saved stats %+v, want %+v", got, want)
	}
}

func (f *statsFixture) wantShown(where string, st *PRStats, want storedPRStats) {
	f.t.Helper()
	if st == nil || st.Files != want.files || st.Adds != want.adds || st.Dels != want.dels {
		f.t.Fatalf("%s shows %+v, want %+v", where, st, want)
	}
}

func (f *statsFixture) wantInbox(want storedPRStats) {
	f.t.Helper()
	var in Inbox
	if code := f.carol.do("GET", "/api/inbox", nil, &in); code != 200 || len(in.Mine) != 1 {
		f.t.Fatalf("inbox: %d %+v", code, in)
	}
	f.wantShown("/api/inbox", in.Mine[0].Stats, want)
}

func (f *statsFixture) wantList(want storedPRStats) {
	f.t.Helper()
	var prs []PR
	if code := f.carol.do("GET", "/api/prs?state=open", nil, &prs); code != 200 || len(prs) != 1 {
		f.t.Fatalf("list: %d %+v", code, prs)
	}
	f.wantShown("/api/prs", prs[0].Stats, want)
}

func (f *statsFixture) wantDetail(want storedPRStats) {
	f.t.Helper()
	f.e.srv.Cache = diff.NewCache(1_000_000)
	var p PR
	if code := f.carol.do("GET", fmt.Sprintf("/api/prs/%d", f.pr.ID), nil, &p); code != 200 {
		f.t.Fatalf("detail: %d", code)
	}
	f.wantShown("/api/prs/{id}", p.Stats, want)
}

func TestPRStatsAreSavedAndServedForNewPRs(t *testing.T) {
	f := newStatsFixture(t)
	f.wantSaved(fixtureStats)
	f.wantInbox(fixtureStats)
	f.wantList(fixtureStats)
	f.wantDetail(fixtureStats)
	var manifest struct {
		Adds, Dels int
		Files      []fileMeta
	}
	if code := f.carol.do("GET", fmt.Sprintf("/api/prs/%d/diff", f.pr.ID), nil, &manifest); code != 200 {
		t.Fatalf("diff: %d", code)
	}
	f.wantShown("/api/prs/{id}/diff", &PRStats{Files: len(manifest.Files), Adds: manifest.Adds, Dels: manifest.Dels}, fixtureStats)
}

func TestPRStatsBackfillOnceAfterAnUpgrade(t *testing.T) {
	for name, read := range map[string]func(*statsFixture, storedPRStats){
		"inbox": (*statsFixture).wantInbox,
		"list":  (*statsFixture).wantList,
	} {
		t.Run(name, func(t *testing.T) {
			f := newStatsFixture(t)
			f.exec(`UPDATE prs SET stats_files=0, stats_adds=0, stats_dels=0, stats_sha=''`)
			read(f, fixtureStats)
			f.wantSaved(fixtureStats)
			marked := storedPRStats{files: 41, adds: 42, dels: 43}
			f.exec(`UPDATE prs SET stats_files=41, stats_adds=42, stats_dels=43`)
			f.wantInbox(marked)
			f.wantList(marked)
			f.wantDetail(marked)
			f.wantSaved(marked)
		})
	}
}

func TestPRStatsFullDiffSavesWhatItCounted(t *testing.T) {
	for _, tail := range []string{"diff", "walkthrough"} {
		t.Run(tail, func(t *testing.T) {
			f := newStatsFixture(t)
			f.exec(`UPDATE prs SET stats_files=0, stats_adds=0, stats_dels=0, stats_sha=''`)
			if code := f.carol.do("GET", fmt.Sprintf("/api/prs/%d/%s?from=%s", f.pr.ID, tail, f.pr.HeadSHA), nil, nil); code != 200 {
				t.Fatalf("partial %s: %d", tail, code)
			}
			if st, _ := f.saved(); st != (storedPRStats{}) {
				t.Fatalf("a partial comparison saved %+v as the PR's stats", st)
			}
			if code := f.carol.do("GET", fmt.Sprintf("/api/prs/%d/%s", f.pr.ID, tail), nil, nil); code != 200 {
				t.Fatalf("%s: %d", tail, code)
			}
			f.wantSaved(fixtureStats)
		})
	}
}

func TestPRStatsFollowANewPush(t *testing.T) {
	f := newStatsFixture(t)
	first := f.pr.HeadSHA
	second := f.h.commit(t, "notes.txt", "a\nb\nc\nd\ne\n", "more notes")
	f.push("feat")
	if code := f.carol.do("POST", fmt.Sprintf("/api/prs/%d/refresh", f.pr.ID), nil, nil); code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	want := storedPRStats{files: 3, adds: 8, dels: 1}
	if _, head := f.saved(); head != second {
		t.Fatalf("head %s, want %s", head, second)
	}
	f.wantSaved(want)
	f.wantInbox(want)
	f.wantList(want)

	f.e.srv.savePRStats(context.Background(), f.pr.ID, f.pr.MergeBase, first, 7, 8, 9)
	f.wantSaved(want)
	f.e.srv.savePRStats(context.Background(), f.pr.ID, "stale-merge-base", second, 7, 8, 9)
	f.wantSaved(want)
	f.e.srv.savePRStats(context.Background(), f.pr.ID, f.pr.MergeBase, "", 7, 8, 9)
	f.wantSaved(want)
}

func TestPRStatsRefreshCountsWhatWasMissing(t *testing.T) {
	f := newStatsFixture(t)
	f.exec(`UPDATE prs SET stats_files=0, stats_adds=0, stats_dels=0, stats_sha=''`)
	if code := f.carol.do("POST", fmt.Sprintf("/api/prs/%d/refresh", f.pr.ID), nil, nil); code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	f.wantSaved(fixtureStats)
}

func TestPRStatsFollowAMovedMergeBase(t *testing.T) {
	f := newStatsFixture(t)
	first := f.pr.HeadSHA
	f.h.commit(t, "extra.txt", "x\n", "second commit")
	f.push("feat")
	f.wantSaved(storedPRStats{files: 4, adds: 7, dels: 1})
	mustGit(t, f.h.clone, f.carol.token, "push", "-q", "origin", first+":refs/heads/main")
	want := storedPRStats{files: 1, adds: 1}
	f.wantSaved(want)
	f.wantInbox(want)
}

func TestPRStatsFailuresNeverFailTheRequest(t *testing.T) {
	f := newStatsFixture(t)
	f.exec(`UPDATE prs SET stats_files=0, stats_adds=0, stats_dels=0, stats_sha='', merge_base='0000000000000000000000000000000000000001'`)
	f.wantInbox(storedPRStats{})
	f.wantList(storedPRStats{})
	if st, _ := f.saved(); st.sha != "" {
		t.Fatalf("a failed count was saved: %+v", st)
	}
}

func TestPRStatsBackfillIsCappedPerRequest(t *testing.T) {
	f := newStatsFixture(t)
	for i := range prStatsBackfillLimit + 2 {
		f.exec(`INSERT INTO prs(repo_id, title, author, author_id, base_ref, head_ref, base_sha, head_sha, merge_base)
			SELECT repo_id, ?, author, author_id, base_ref, head_ref, base_sha, head_sha, merge_base FROM prs WHERE id=?`, fmt.Sprintf("Copy %d", i), f.pr.ID)
	}
	f.exec(`UPDATE prs SET stats_files=0, stats_adds=0, stats_dels=0, stats_sha=''`)
	for _, want := range []int{prStatsBackfillLimit, prStatsBackfillLimit + 3} {
		if code := f.carol.do("GET", "/api/inbox", nil, nil); code != 200 {
			t.Fatalf("inbox: %d", code)
		}
		var n int
		if err := f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM prs WHERE stats_sha=head_sha AND stats_files=3 AND stats_adds=6 AND stats_dels=1`).Scan(&n); err != nil || n != want {
			t.Fatalf("%d PRs have stats (%v), want %d", n, err, want)
		}
	}
}
