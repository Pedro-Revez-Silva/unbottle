package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type textAnswer struct {
	code int
	body map[string]any
	err  error
}

func patchText(c client, path string, in map[string]any) textAnswer {
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest("PATCH", c.base+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return textAnswer{err: err}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return textAnswer{code: resp.StatusCode, err: fmt.Errorf("decode %q: %w", raw, err)}
	}
	return textAnswer{code: resp.StatusCode, body: out}
}

type textOfPR struct {
	ID           int64  `json:"id"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	TextRevision int64  `json:"textRevision"`
}

func (f *syncFixture) text() (string, string, int64) {
	f.t.Helper()
	var p textOfPR
	if code := f.author.do("GET", f.base, nil, &p); code != 200 {
		f.t.Fatalf("read PR: %d", code)
	}
	return p.Title, p.Body, p.TextRevision
}

func TestPRTextRevisionRisesOnEveryTextWriteOnly(t *testing.T) {
	f := newSyncFixture(t)
	if title, _, rev := f.text(); title != "Feat" || rev != 1 {
		t.Fatalf("a new PR starts at revision 1: %q at %d", title, rev)
	}
	steps := []struct {
		in   map[string]any
		want int64
	}{
		{map[string]any{"body": "Why it exists"}, 2},
		{map[string]any{"title": "Feat, renamed"}, 3},
		{map[string]any{"title": "Feat, renamed", "body": "Why it exists"}, 3},
		{map[string]any{"state": "closed"}, 3},
		{map[string]any{"state": "open"}, 3},
	}
	for _, s := range steps {
		if a := patchText(f.author, f.base, s.in); a.err != nil || a.code != 200 || int64(a.body["textRevision"].(float64)) != s.want {
			t.Fatalf("PATCH %v: %d %v %v, want revision %d", s.in, a.code, a.body["textRevision"], a.err, s.want)
		}
	}
}

func TestPRTextRevisionRefusesAStaleExpectedRevision(t *testing.T) {
	f := newSyncFixture(t)
	if a := patchText(f.author, f.base, map[string]any{"body": "Based on revision 1", "expectedTextRevision": 1}); a.code != 200 || a.body["textRevision"].(float64) != 2 {
		t.Fatalf("current expected revision: %d %v %v", a.code, a.body, a.err)
	}
	stale := patchText(f.rev, f.base, map[string]any{"title": "Stale title", "body": "Also based on revision 1", "expectedTextRevision": 1})
	if stale.code != http.StatusConflict || stale.body["reason"] != "text_changed" || stale.body["textRevision"].(float64) != 2 {
		t.Fatalf("stale expected revision: %d %v %v", stale.code, stale.body, stale.err)
	}
	if title, body, rev := f.text(); title != "Feat" || body != "Based on revision 1" || rev != 2 {
		t.Fatalf("a refused write changed the PR: %q %q at %d", title, body, rev)
	}
	staleState := patchText(f.author, f.base, map[string]any{"state": "closed", "expectedTextRevision": 1})
	if staleState.code != http.StatusConflict {
		t.Fatalf("a stale expected revision refuses the whole request: %d %v", staleState.code, staleState.body)
	}
	var p PR
	f.author.do("GET", f.base, nil, &p)
	if p.State != "open" {
		t.Fatalf("refused request changed the state to %q", p.State)
	}
	if a := patchText(f.author, f.base, map[string]any{"body": "Without a revision, as before"}); a.code != 200 || a.body["textRevision"].(float64) != 3 {
		t.Fatalf("no expected revision: %d %v %v", a.code, a.body, a.err)
	}
}

func TestPRTextRevisionLetsExactlyOneOfConcurrentEditsWin(t *testing.T) {
	f := newSyncFixture(t)
	const editors = 8
	answers := make([]textAnswer, editors)
	var wg sync.WaitGroup
	for i := range editors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = patchText(f.author, f.base, map[string]any{"body": fmt.Sprintf("Edit %d", i), "expectedTextRevision": 1})
		}()
	}
	wg.Wait()
	winner := -1
	for i, a := range answers {
		switch {
		case a.err != nil:
			t.Fatalf("edit %d: %v", i, a.err)
		case a.code == 200 && winner >= 0:
			t.Fatalf("edits %d and %d both won", winner, i)
		case a.code == 200:
			winner = i
		case a.code != http.StatusConflict || a.body["textRevision"].(float64) != 2:
			t.Fatalf("edit %d: %d %v", i, a.code, a.body)
		}
	}
	if winner < 0 {
		t.Fatal("no edit won")
	}
	if _, body, rev := f.text(); body != fmt.Sprintf("Edit %d", winner) || rev != 2 {
		t.Fatalf("after the race: %q at %d, winner %d", body, rev, winner)
	}
}

func TestPRTextRevisionRisesWhenGitHubRenamesThePR(t *testing.T) {
	f := newSyncFixture(t)
	importPRs := func() {
		t.Helper()
		if code := f.author.do("POST", "/api/repos/r/import", nil, nil); code != 200 {
			t.Fatalf("import: %d", code)
		}
	}
	importPRs()
	if title, _, rev := f.text(); title != "Feat" || rev != 1 {
		t.Fatalf("an unchanged GitHub title must not raise the revision: %q at %d", title, rev)
	}
	f.fake.SetTitle(f.pr.GitHubNumber, "Renamed on GitHub")
	importPRs()
	if title, _, rev := f.text(); title != "Renamed on GitHub" || rev != 2 {
		t.Fatalf("GitHub rename: %q at %d", title, rev)
	}
	stale := patchText(f.author, f.base, map[string]any{"title": "Local rename", "expectedTextRevision": 1})
	if stale.code != http.StatusConflict {
		t.Fatalf("an edit based on the title before GitHub's rename: %d %v", stale.code, stale.body)
	}

	n := f.fake.AddPR("feat2", "main", f.head, "someone")
	run(t, f.src, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", n), f.head)
	importPRs()
	var id int64
	var rev int64
	if err := f.srv.DB.QueryRow(`SELECT id, text_revision FROM prs WHERE github_number=?`, n).Scan(&id, &rev); err != nil || rev != 1 {
		t.Fatalf("a PR imported from GitHub starts at revision 1: %d %v", rev, err)
	}
}

func TestPRUpdateWithoutARevisionKeepsTheFieldsItDoesNotName(t *testing.T) {
	f := newSyncFixture(t)
	for _, c := range []struct {
		name string
		in   map[string]any
		want func(title, body string, rev int64) bool
	}{
		{"title only", map[string]any{"title": "Renamed while a body was saved"}, func(title, body string, rev int64) bool {
			return title == "Renamed while a body was saved" && body == "Saved by the other request" && rev == 3
		}},
		{"state only", map[string]any{"state": "closed"}, func(title, body string, rev int64) bool {
			return title == "Renamed while a body was saved" && body == "Saved again by the other request" && rev == 4
		}},
	} {
		otherBody := map[string]string{"title only": "Saved by the other request", "state only": "Saved again by the other request"}[c.name]
		held, err := f.srv.DB.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		answer := make(chan textAnswer, 1)
		go func() { answer <- patchText(f.author, f.base, c.in) }()
		time.Sleep(300 * time.Millisecond)
		if _, err := held.Exec(`UPDATE prs SET body=? WHERE id=?`, otherBody, f.pr.ID); err != nil {
			t.Fatal(err)
		}
		if err := held.Commit(); err != nil {
			t.Fatal(err)
		}
		if a := <-answer; a.err != nil || a.code != 200 {
			t.Fatalf("%s: %d %v %v", c.name, a.code, a.body, a.err)
		}
		if title, body, rev := f.text(); !c.want(title, body, rev) {
			t.Fatalf("%s erased what it did not name: %q %q at %d", c.name, title, body, rev)
		}
	}
}

func TestPRUpdateWritesOnlyTheColumnsItNames(t *testing.T) {
	f := newSyncFixture(t)
	if _, err := f.srv.DB.Exec(`CREATE TABLE written(col TEXT);
		CREATE TRIGGER wrote_title AFTER UPDATE OF title ON prs BEGIN INSERT INTO written VALUES('title'); END;
		CREATE TRIGGER wrote_body AFTER UPDATE OF body ON prs BEGIN INSERT INTO written VALUES('body'); END;
		CREATE TRIGGER wrote_state AFTER UPDATE OF state ON prs BEGIN INSERT INTO written VALUES('state'); END;`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		in   map[string]any
		want string
	}{
		{map[string]any{"title": "Only the title"}, "[title]"},
		{map[string]any{"body": "Only the body"}, "[body]"},
		{map[string]any{"state": "closed"}, "[state]"},
		{map[string]any{"title": "Both", "body": "Both texts", "expectedTextRevision": 3}, "[body title]"},
	} {
		if _, err := f.srv.DB.Exec(`DELETE FROM written`); err != nil {
			t.Fatal(err)
		}
		if a := patchText(f.author, f.base, c.in); a.err != nil || a.code != 200 {
			t.Fatalf("%v: %d %v %v", c.in, a.code, a.body, a.err)
		}
		rows, err := f.srv.DB.Query(`SELECT col FROM written ORDER BY col`)
		if err != nil {
			t.Fatal(err)
		}
		var cols []string
		for rows.Next() {
			var col string
			rows.Scan(&col)
			cols = append(cols, col)
		}
		rows.Close()
		if fmt.Sprint(cols) != c.want {
			t.Fatalf("%v wrote %v, want %s", c.in, cols, c.want)
		}
	}
}

func TestPRListsAndInboxCarryTheTextRevision(t *testing.T) {
	f := newSyncFixture(t)
	if a := patchText(f.author, f.base, map[string]any{"body": "Edited once"}); a.code != 200 {
		t.Fatalf("edit: %d %v", a.code, a.body)
	}
	var list []textOfPR
	if code := f.author.do("GET", "/api/prs?repo=r", nil, &list); code != 200 || len(list) != 1 || list[0].ID != f.pr.ID || list[0].TextRevision != 2 {
		t.Fatalf("PR list: %d %+v", code, list)
	}
	var in struct {
		ReviewRequested []textOfPR `json:"reviewRequested"`
		Mine            []textOfPR `json:"mine"`
		UpdatedSince    []textOfPR `json:"updatedSinceReview"`
		Assigned        []textOfPR `json:"assigned"`
		Recent          []textOfPR `json:"recent"`
	}
	if code := f.author.do("GET", "/api/inbox", nil, &in); code != 200 {
		t.Fatalf("inbox: %d", code)
	}
	var revisions []int64
	for _, group := range [][]textOfPR{in.ReviewRequested, in.Mine, in.UpdatedSince, in.Assigned, in.Recent} {
		for _, it := range group {
			if it.ID == f.pr.ID {
				revisions = append(revisions, it.TextRevision)
			}
		}
	}
	if len(revisions) == 0 {
		t.Fatal("the PR is missing from the author's inbox")
	}
	for _, rev := range revisions {
		if rev != 2 {
			t.Fatalf("inbox revisions for the PR: %v", revisions)
		}
	}
}

func textOfPRAt(t *testing.T, c client, id int64) textOfPR {
	t.Helper()
	var p textOfPR
	if code := c.do("GET", fmt.Sprintf("/api/prs/%d", id), nil, &p); code != 200 {
		t.Fatalf("PR %d: %d", id, code)
	}
	return p
}

func TestPRTextRevisionCountsAChangeReviewRewritingItsText(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Reviewed change")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "one\n"))
	first := f.mustReview(f.dan, ch.ID, ch.Head, 201)
	if p := textOfPRAt(t, f.dan, first.PR); p.Title != "Reviewed change" || p.TextRevision != 1 {
		t.Fatalf("a new review PR: %q at revision %d", p.Title, p.TextRevision)
	}
	if a := patchText(f.dan, fmt.Sprintf("/api/prs/%d", first.PR), map[string]any{"title": "Retitled on the review page", "expectedTextRevision": 1}); a.code != 200 || a.body["committedTextRevision"].(float64) != 2 {
		t.Fatalf("retitle the review: %d %v %v", a.code, a.body, a.err)
	}
	if code := f.dan.do("PATCH", fmt.Sprintf("/api/prs/%d", first.PR), map[string]any{"state": "closed"}, nil); code != 200 {
		t.Fatalf("close the review: %d", code)
	}
	again := f.mustReview(f.dan, ch.ID, ch.Head, 200)
	if p := textOfPRAt(t, f.dan, again.PR); again.PR != first.PR || p.Title != "Reviewed change" || p.TextRevision != 3 {
		t.Fatalf("asking again rewrote the text: PR %d %q at revision %d", again.PR, p.Title, p.TextRevision)
	}
	stale := patchText(f.dan, fmt.Sprintf("/api/prs/%d", first.PR), map[string]any{"title": "Based on the retitled text", "expectedTextRevision": 2})
	if stale.code != http.StatusConflict || stale.body["textRevision"].(float64) != 3 {
		t.Fatalf("an edit from before the review was asked again: %d %v", stale.code, stale.body)
	}
}

type bodyHeldOnFirstRead struct {
	io.Reader
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *bodyHeldOnFirstRead) Read(p []byte) (int, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return g.Reader.Read(p)
}

func TestPRTitleEditMirrorsToGitHubWhenAnotherWritersSameEditWasDiscarded(t *testing.T) {
	f := newSyncFixture(t)
	title := "Both writers want this title"
	reader := &bodyHeldOnFirstRead{
		Reader:  strings.NewReader(fmt.Sprintf(`{"title":%q}`, title)),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(reader.release) }) }
	defer release()
	target := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, f.base, reader)
	req.Header.Set("Authorization", "Bearer "+f.author.token)
	done := make(chan struct{})
	routes := f.srv.Routes()
	go func() {
		defer close(done)
		routes.ServeHTTP(target, req)
	}()
	select {
	case <-reader.entered:
	case <-done:
		t.Fatalf("first PATCH ended before decoding: %d %s", target.Code, target.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("first PATCH did not reach the decoder")
	}

	f.fake.Fail("PATCH /repos/o/r/pulls/1", 403, 1)
	if status := f.rev.do(http.MethodPatch, f.base, map[string]any{"title": title}, nil); status != http.StatusOK {
		t.Fatalf("second PATCH status %d", status)
	}
	f.attempt()
	jobID, jobState, _, _, _ := f.job(fmt.Sprintf("pr:%d", f.pr.ID))
	if jobState != "blocked" {
		t.Fatalf("second PATCH sync job is %q", jobState)
	}
	if status := f.rev.do(http.MethodPost, fmt.Sprintf("/api/sync/jobs/%d/discard", jobID), nil, nil); status != http.StatusNoContent {
		t.Fatalf("discard status %d", status)
	}
	if got := f.fake.PR(1)["title"]; got != "Feat" {
		t.Fatalf("second PATCH changed the GitHub title to %q", got)
	}

	release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("first PATCH did not finish")
	}
	if target.Code != http.StatusOK || !strings.Contains(target.Body.String(), title) {
		t.Fatalf("first PATCH returned %d %s", target.Code, target.Body)
	}
	if err := f.srv.DB.QueryRow(`SELECT state FROM sync_jobs WHERE id=?`, jobID).Scan(&jobState); err != nil || jobState != "cancelled" {
		t.Fatalf("second PATCH's job was not discarded: %s %v", jobState, err)
	}
	drainAll(t, f.srv)
	var jobCount int
	if err := f.srv.DB.QueryRow(`SELECT COUNT(*) FROM sync_jobs WHERE kind='pr.text' AND id>?`, jobID).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	remote := f.fake.PR(1)["title"]
	if status := f.author.do(http.MethodPost, f.base+"/sync-comments", nil, nil); status != http.StatusOK {
		t.Fatalf("GitHub pull status %d", status)
	}
	var local struct{ Title string }
	if status := f.author.do(http.MethodGet, f.base, nil, &local); status != http.StatusOK {
		t.Fatalf("GET status %d", status)
	}
	t.Logf("new text jobs: %d, GitHub title: %q, Unbottle title after pull: %q", jobCount, remote, local.Title)
	if jobCount != 1 || remote != title || local.Title != title {
		t.Fatal("the first request's acknowledged title was not mirrored and did not survive the pull")
	}
}

func TestPRTextEditMirrorsOnlyTheFieldsItChangedFromWhatItLoaded(t *testing.T) {
	f := newSyncFixture(t)
	const title = "Shared desired title"
	const bodyFromB = "B's newer description"
	reader := &bodyHeldOnFirstRead{
		Reader:  strings.NewReader(fmt.Sprintf(`{"title":%q,"body":%q}`, title, f.pr.Body)),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(reader.release) }) }
	defer release()

	target := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, f.base, reader)
	req.Header.Set("Authorization", "Bearer "+f.author.token)
	routes := f.srv.Routes()
	done := make(chan struct{})
	go func() {
		defer close(done)
		routes.ServeHTTP(target, req)
	}()

	select {
	case <-reader.entered:
	case <-done:
		t.Fatalf("writer A returned before reading its body: %d %s", target.Code, target.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("writer A did not reach the decoder")
	}
	if status := f.rev.do(http.MethodPatch, f.base, map[string]any{"title": title, "body": bodyFromB}, nil); status != http.StatusOK {
		t.Fatalf("writer B returned %d", status)
	}
	drainAll(t, f.srv)
	jobID, _, _, _, _ := f.job(fmt.Sprintf("pr:%d", f.pr.ID))
	bBody := fmt.Sprint(f.fake.PR(1)["body"])
	if !strings.Contains(bBody, bodyFromB) {
		t.Fatalf("writer B's description did not reach GitHub: %q", bBody)
	}

	release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("writer A did not finish")
	}
	if target.Code != http.StatusOK {
		t.Fatalf("writer A returned %d %s", target.Code, target.Body)
	}
	var payload string
	if err := f.srv.DB.QueryRow("SELECT payload FROM sync_jobs WHERE kind='pr.text' AND id>?", jobID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	drainAll(t, f.srv)
	githubRetainedB := strings.Contains(fmt.Sprint(f.fake.PR(1)["body"]), bodyFromB)
	t.Logf("A's payload: %s. Github retained B's description: %t", payload, githubRetainedB)
	if payload != fmt.Sprintf(`{"title":%q}`, title) || !githubRetainedB {
		t.Fatal("writer A changed the GitHub body that main preserves")
	}
}
