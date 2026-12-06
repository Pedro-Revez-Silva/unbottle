package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

type placement struct {
	Place    string `json:"place"`
	Position int    `json:"position"`
}

type placedMedia struct {
	ID         int64      `json:"id"`
	Stale      bool       `json:"stale"`
	StaleFiles []string   `json:"staleFiles"`
	Placement  *placement `json:"placement"`
}

type placementFixture struct {
	t                        *testing.T
	ts                       *httptest.Server
	srv                      *Server
	fake                     *ghfake.Fake
	src                      string
	writer, reader, outsider client
	pr                       PR
	base                     string
	c0, c1, c2               string
}

var stillBefore = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR0123456789abccrc!\x00\x00\x00\x06IDATbeforecrc!")
var stillAfter = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR0123456789abccrc!\x00\x00\x00\x05IDATaftercrc!")

func newPlacementFixture(t *testing.T) *placementFixture {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	c0 := run(t, src, "git", "rev-parse", "HEAD")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "one")
	c1 := run(t, src, "git", "rev-parse", "HEAD")
	os.WriteFile(filepath.Join(src, "bé.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "two")
	c2 := run(t, src, "git", "rev-parse", "HEAD")

	fake := ghfake.New(c2)
	fake.SetPermission("o/r", "outsider", "")
	fake.SetPermission("o/r", "reader", "pull")
	fake.SetPermission("o/r", "writer", "push")
	ts, srv := newAuthServer(t, tmp, fake)
	st, err := storage.NewDir(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Store = st
	f := &placementFixture{t: t, ts: ts, srv: srv, fake: fake, src: src, c0: c0, c1: c1, c2: c2,
		writer:   client{t, ts.URL, signIn(t, ts, "writer")},
		reader:   client{t, ts.URL, signIn(t, ts, "reader")},
		outsider: client{t, ts.URL, signIn(t, ts, "outsider")},
	}
	if _, err := srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r")); err != nil {
		t.Fatal(err)
	}
	if code := f.writer.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat"}, &f.pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	f.base = fmt.Sprintf("/api/prs/%d", f.pr.ID)
	return f
}

func (f *placementFixture) comparison(c client, commit, title string) Media {
	f.t.Helper()
	img := func(name string, data []byte) part { return part{"file", name, "image/png", data} }
	var shots []Media
	if code := c.upload(f.base+"/media", []part{{field: "commit", data: []byte(commit)}, img("old.png", stillBefore), img("new.png", stillAfter)}, &shots); code != 201 {
		f.t.Fatalf("upload: %d", code)
	}
	var m Media
	if code := c.do("POST", f.base+"/compare", map[string]any{"before": shots[0].ID, "after": shots[1].ID, "title": title}, &m); code != 201 {
		f.t.Fatalf("compare: %d", code)
	}
	return m
}

func (f *placementFixture) checkedHead(c client) string {
	f.t.Helper()
	req, _ := http.NewRequest("GET", f.ts.URL+f.base+"/media", nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		f.t.Fatalf("list media: %d", resp.StatusCode)
	}
	return resp.Header.Get("Unbottle-Checked-Head")
}

func (f *placementFixture) listed(c client) map[int64]placedMedia {
	f.t.Helper()
	var ms []placedMedia
	if code := c.do("GET", f.base+"/media", nil, &ms); code != 200 {
		f.t.Fatalf("list media: %d", code)
	}
	out := map[int64]placedMedia{}
	for _, m := range ms {
		out[m.ID] = m
	}
	return out
}

func TestOverviewPlacementOfComparisons(t *testing.T) {
	f := newPlacementFixture(t)
	srv, writer, reader, outsider, base, c1 := f.srv, f.writer, f.reader, f.outsider, f.base, f.c1
	img := func(name string, data []byte) part { return part{"file", name, "image/png", data} }
	var shots []Media
	if code := reader.upload(base+"/media", []part{{field: "commit", data: []byte(c1)}, img("old.png", stillBefore), img("new.png", stillAfter)}, &shots); code != 201 {
		t.Fatalf("upload: %d", code)
	}
	var older, current Media
	if code := reader.do("POST", base+"/compare", map[string]any{"before": shots[0].ID, "after": shots[1].ID, "title": "Header"}, &older); code != 201 {
		t.Fatalf("compare: %d", code)
	}
	if code := reader.upload(base+"/compare", []part{{"before", "old.png", "image/png", stillBefore}, {"after", "new.png", "image/png", stillAfter}, {field: "title", data: []byte("Footer")}}, &current); code != 201 {
		t.Fatalf("compare from files: %d", code)
	}
	place := func(c client, mid int64, where string, out any) int {
		return c.do("PUT", fmt.Sprintf("/api/media/%d/placement", mid), map[string]any{"place": where}, out)
	}
	unplace := func(c client, mid int64) int {
		return c.do("DELETE", fmt.Sprintf("/api/media/%d/placement", mid), nil, nil)
	}
	listed := f.listed

	if code := place(reader, current.ID, "overview", nil); code != 403 {
		t.Fatalf("a reader placed evidence: %d", code)
	}
	if code := place(outsider, current.ID, "overview", nil); code != 404 {
		t.Fatalf("an outsider placed evidence: %d", code)
	}
	if code := place(writer, current.ID, "section:auto:core", nil); code != 400 {
		t.Fatalf("placement in a section: %d", code)
	}
	if code := place(writer, shots[0].ID, "overview", nil); code != 422 {
		t.Fatalf("placement of a single image: %d", code)
	}
	var moving Media
	if code := reader.upload(base+"/compare", []part{{"before", "loop.gif", "image/gif", []byte("GIF89a\x01\x00\x01\x00")}, {"after", "new.png", "image/png", stillAfter}, {field: "title", data: []byte("Spinner")}}, &moving); code != 201 {
		t.Fatalf("compare with a GIF: %d", code)
	}
	if code := place(writer, moving.ID, "overview", nil); code != 422 {
		t.Fatalf("placement of a comparison that can animate: %d", code)
	}
	if code := place(writer, 9999, "overview", nil); code != 404 {
		t.Fatalf("placement of missing media: %d", code)
	}
	if m := listed(reader); m[current.ID].Placement != nil || m[older.ID].Placement != nil {
		t.Fatalf("refused placements were stored: %+v", m)
	}

	var response map[string]any
	if code := place(writer, current.ID, "overview", &response); code != 200 || len(response) != 2 || response["place"] != "overview" || response["position"] != float64(1) {
		t.Fatalf("place: %d %v", code, response)
	}
	var placed placement
	if code := place(writer, older.ID, "overview", &placed); code != 200 || placed != (placement{"overview", 2}) {
		t.Fatalf("place a second one: %d %+v", code, placed)
	}
	if code := place(writer, current.ID, "overview", &placed); code != 200 || placed != (placement{"overview", 1}) {
		t.Fatalf("placing again moved it: %d %+v", code, placed)
	}

	seen := listed(reader)
	if p := seen[current.ID].Placement; p == nil || *p != (placement{"overview", 1}) {
		t.Fatalf("a reader's view of the placement: %+v", seen[current.ID])
	}
	if seen[shots[0].ID].Placement != nil {
		t.Fatal("an unplaced image reported a placement")
	}
	if code := writer.do("PUT", fmt.Sprintf("/api/media/%d/chapters", older.ID), []map[string]any{{"startSec": 0, "title": "The new file", "filePath": "bé.go", "line": 1}}, nil); code != 200 {
		t.Fatalf("set chapters: %d", code)
	}
	if m := listed(reader)[older.ID]; !m.Stale || len(m.StaleFiles) != 1 || m.StaleFiles[0] != "bé.go" {
		t.Fatalf("placed evidence pointing at a file Git quotes was not marked stale after it changed: %v %q", m.Stale, m.StaleFiles)
	}
	if got := f.checkedHead(reader); got != f.c2 {
		t.Fatalf("the media list says it was checked at %q, want the PR head %q", got, f.c2)
	}
	var attachedAt string
	srv.DB.QueryRow(`SELECT head_sha FROM media WHERE id=?`, older.ID).Scan(&attachedAt)
	srv.DB.Exec(`UPDATE media SET head_sha=? WHERE id=?`, strings.Repeat("0", 40), older.ID)
	if got := f.checkedHead(reader); got != "" {
		t.Fatalf("a media list whose freshness couldn't be checked says it was checked at %q", got)
	}
	srv.DB.Exec(`UPDATE media SET head_sha=? WHERE id=?`, attachedAt, older.ID)
	if code := outsider.do("GET", base+"/media", nil, nil); code != 404 {
		t.Fatalf("an outsider listed placed evidence: %d", code)
	}

	if code := unplace(reader, current.ID); code != 403 {
		t.Fatalf("a reader removed evidence: %d", code)
	}
	if code := unplace(writer, current.ID); code != 204 {
		t.Fatalf("remove: %d", code)
	}
	if code := unplace(writer, current.ID); code != 204 {
		t.Fatalf("remove again: %d", code)
	}
	after := listed(reader)
	if after[current.ID].Placement != nil || after[older.ID].Placement == nil {
		t.Fatalf("after removing one: %+v %+v", after[current.ID].Placement, after[older.ID].Placement)
	}
	if code := place(writer, current.ID, "overview", &placed); code != 200 || placed != (placement{"overview", 3}) {
		t.Fatalf("placing it back: %d %+v", code, placed)
	}

	if code := writer.do("DELETE", fmt.Sprintf("/api/media/%d", older.ID), nil, nil); code != 204 {
		t.Fatalf("delete media: %d", code)
	}
	var rows int
	srv.DB.QueryRow(`SELECT COUNT(*) FROM media_placements WHERE media_id=?`, older.ID).Scan(&rows)
	if rows != 0 {
		t.Fatal("deleting a comparison left its placement")
	}
}

type pausedBody struct {
	once   sync.Once
	before func()
	r      io.Reader
}

func (b *pausedBody) Read(p []byte) (int, error) {
	b.once.Do(b.before)
	return b.r.Read(p)
}

func (b *pausedBody) Close() error { return nil }

func TestOverviewPlacementStaysWithThePRItWasAuthorizedFor(t *testing.T) {
	f := newPlacementFixture(t)
	run(t, f.src, "git", "checkout", "-qb", "other", f.c0)
	os.WriteFile(filepath.Join(f.src, "c.go"), []byte("package a\n"), 0o644)
	run(t, f.src, "git", "add", "-A")
	run(t, f.src, "git", "commit", "-qm", "other")
	var other PR
	if code := f.writer.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Other", "baseRef": "main", "headRef": "other"}, &other); code != 201 {
		t.Fatalf("create the second PR: %d", code)
	}
	gone := f.comparison(f.writer, f.c2, "Deleted while the request was in flight")

	req := httptest.NewRequest("PUT", fmt.Sprintf("/api/media/%d/placement", gone.ID), nil)
	req.Header.Set("Authorization", "Bearer "+f.writer.token)
	req.Header.Set("Content-Type", "application/json")
	req.Body = &pausedBody{r: strings.NewReader(`{"place":"overview"}`), before: func() {
		if _, err := f.srv.DB.Exec(`DELETE FROM media WHERE id=?`, gone.ID); err != nil {
			t.Error(err)
		}
		if _, err := f.srv.DB.Exec(`INSERT INTO media(id, pr_id, kind, title, status) VALUES(?, ?, 'compare', 'Second PR', 'ready')`, gone.ID, other.ID); err != nil {
			t.Error(err)
		}
	}}
	rec := httptest.NewRecorder()
	f.ts.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Second PR") {
		t.Fatalf("placing media that moved to another PR mid-request: %d %s", rec.Code, rec.Body.String())
	}
	var placed int
	f.srv.DB.QueryRow(`SELECT COUNT(*) FROM media_placements WHERE media_id=?`, gone.ID).Scan(&placed)
	if placed != 0 {
		t.Fatal("the other PR's comparison was placed in its Overview")
	}

}

type pausedStore struct {
	storage.Store
	once   sync.Once
	before func()
}

func (s *pausedStore) Open(ctx context.Context, key string) (storage.Object, storage.Info, error) {
	s.once.Do(s.before)
	return s.Store.Open(ctx, key)
}

func TestOverviewPlacementStaysWithTheImagesItChecked(t *testing.T) {
	f := newPlacementFixture(t)
	checked := f.comparison(f.writer, f.c2, "Replaced while its images were checked")
	f.srv.Store = &pausedStore{Store: f.srv.Store, before: func() {
		if _, err := f.srv.DB.Exec(`DELETE FROM media WHERE id=?`, checked.ID); err != nil {
			t.Error(err)
		}
		if _, err := f.srv.DB.Exec(`INSERT INTO media(id, pr_id, kind, title, status, object_key, before_key) VALUES(?, ?, 'compare', 'Spinner', 'ready', 'loop-after.gif', 'loop-before.gif')`, checked.ID, f.pr.ID); err != nil {
			t.Error(err)
		}
	}}
	var placed placement
	if code := f.writer.do("PUT", fmt.Sprintf("/api/media/%d/placement", checked.ID), map[string]string{"place": "overview"}, &placed); code != http.StatusNotFound {
		t.Fatalf("placing a comparison replaced mid-request: %d %+v", code, placed)
	}
	if got := f.listed(f.reader)[checked.ID].Placement; got != nil {
		t.Fatalf("the replacement was placed without its images being checked: %+v", got)
	}
}
