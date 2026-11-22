package api

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

type previewCommitT struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

type previewT struct {
	Name     string `json:"name"`
	Revision struct {
		ID string `json:"id"`
	} `json:"revision"`
	Publication  map[string]any `json:"publication"`
	Level        string         `json:"level"`
	Audience     string         `json:"audience"`
	Conflicts    *string        `json:"conflictsWith"`
	WholeHistory int            `json:"wholeHistory"`
	Readable     struct {
		Total   int              `json:"total"`
		Commits []previewCommitT `json:"commits"`
		Oldest  *previewCommitT  `json:"oldest"`
	} `json:"becomesReadable"`
}

func (w *workspaceRepo) preview(t *testing.T, branch string) previewT {
	t.Helper()
	var out previewT
	if code := w.carol.do("GET", "/api/repos/notes/published-branches/preview?name="+url.QueryEscape(branch), nil, &out); code != 200 {
		t.Fatalf("preview %s: %d", branch, code)
	}
	return out
}

func (w *workspaceRepo) publishSeen(p previewT) (int, map[string]any) {
	return w.carol.raw("POST", "/api/repos/notes/published-branches",
		map[string]any{"name": p.Name, "expectedRevision": p.Revision.ID})
}

func subjects(cs []previewCommitT) []string {
	out := []string{}
	for _, c := range cs {
		out = append(out, c.Subject)
	}
	return out
}

func TestPublishPreviewListsExactlyWhatBecomesReadable(t *testing.T) {
	_, w := newWorkspaceRepo(t)

	p := w.preview(t, "secret")
	if p.Revision.ID != w.secret || p.Publication != nil || p.Conflicts != nil || p.WholeHistory != 2 || p.Readable.Total != 1 ||
		fmt.Sprint(subjects(p.Readable.Commits)) != "[secret work]" || p.Readable.Oldest != nil || p.Level != "workspace" || p.Audience != "workspace" {
		t.Fatalf("a first publication one commit beyond main: %+v", p)
	}
	if m := w.preview(t, "main"); m.Readable.Total != 0 || len(m.Readable.Commits) != 0 || m.Publication == nil || m.WholeHistory != 1 {
		t.Fatalf("main is already published at its tip: %+v", m)
	}

	mustGit(t, w.clone, "", "checkout", "-q", "-b", "long", w.main)
	var made []string
	for i := 1; i <= 12; i++ {
		made = append(made, w.commit(t, "long.txt", fmt.Sprintf("%d\n", i), fmt.Sprintf("long %02d", i)))
	}
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "long")
	l := w.preview(t, "long")
	if l.Readable.Total != 12 || len(l.Readable.Commits) != 10 || l.Readable.Commits[0].SHA != made[11] || l.Readable.Commits[9].SHA != made[2] ||
		l.Readable.Oldest == nil || l.Readable.Oldest.SHA != made[0] || l.WholeHistory != 13 {
		t.Fatalf("twelve new commits: the newest ten and the oldest: %+v", l)
	}

	if code, body := w.publishSeen(p); code != 201 {
		t.Fatalf("publish secret as previewed: %d %v", code, body)
	}
	if again := w.preview(t, "long"); again.Readable.Total != 12 {
		t.Fatalf("an unrelated publication changes the set but not long's new commits: %+v", again)
	}
}

func TestThePreviewIsInformationAndOnlyTheNamedCommitIsHeld(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	mustGit(t, w.clone, "", "checkout", "-q", "-b", "a", w.secret)
	x := w.commit(t, "a.txt", "x\n", "x")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "a")
	if code, _ := w.publish("a", x); code != 201 {
		t.Fatal("publish a")
	}
	mustGit(t, w.clone, "", "checkout", "-q", "-b", "b", x)
	y := w.commit(t, "b.txt", "y\n", "y")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "b")

	seen := w.preview(t, "b")
	if seen.Readable.Total != 1 || seen.Readable.Commits[0].SHA != y {
		t.Fatalf("b beyond the published a: %+v", seen)
	}
	if code := w.carol.do("DELETE", "/api/repos/notes/published-branches/a", nil, nil); code != 204 {
		t.Fatalf("withdraw a: %d", code)
	}
	if now := w.preview(t, "b"); now.Readable.Total != 3 {
		t.Fatalf("asked again, the preview counts x and secret work too: %+v", now)
	}
	if code, body := w.publishSeen(seen); code != 201 || body["revision"].(map[string]any)["id"] != y {
		t.Fatalf("the preview reserves nothing: a change to another publication doesn't stop publishing b at the named commit: %d %v", code, body)
	}

	mustGit(t, w.clone, "", "checkout", "-q", "-b", "c", w.main)
	c := w.commit(t, "c.txt", "c\n", "c")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "c")
	named := w.preview(t, "c")
	w.commit(t, "c.txt", "c2\n", "c2")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "c")
	before := repoState(t, e)
	if code, body := w.publishSeen(named); code != 409 || body["reason"] != "stale_ref" {
		t.Fatalf("the branch moved after the preview named %s: %d %v", c, code, body)
	}
	if after := repoState(t, e); after != before {
		t.Fatalf("nothing changed:\n%s\n%s", before, after)
	}
}

func TestPublishPreviewCountsCommitsStillReadableAfterThePublishedTipWasPruned(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	full, _ := e.srv.mirror(mustRepo(t, e, "notes"))
	mustGit(t, w.clone, "", "checkout", "-q", "-b", "feature", w.main)
	shared := w.commit(t, "f.txt", "shared\n", "Ancestor shared with readers")
	old := w.commit(t, "f.txt", "old\n", "Old tip")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "feature")
	if code, _ := w.publish("feature", old); code != 201 {
		t.Fatal("publish feature")
	}
	mustGit(t, w.clone, "", "reset", "-q", "--hard", shared)
	w.commit(t, "f.txt", "new\n", "New tip only")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "-f", "origin", "feature")
	run(t, full.Dir, "git", "reflog", "expire", "--expire=now", "--all")
	run(t, full.Dir, "git", "-c", "gc.auto=1", "gc", "-q", "--prune=now")
	if _, err := gitAuth(t, full.Dir, "", "cat-file", "-e", old); err == nil {
		t.Fatal("the fixture did not prune the published tip")
	}
	p := w.preview(t, "feature")
	if fmt.Sprint(subjects(p.Readable.Commits)) != "[New tip only]" || p.Readable.Total != 1 {
		t.Fatalf("only the new tip becomes readable; its parent is still published through the old tip: %+v", p)
	}
	if code, body := w.publishSeen(p); code != 200 {
		t.Fatalf("publish the new tip: %d %v", code, body)
	}
}

func TestPublishPreviewKeepsSubjectsWithSeparators(t *testing.T) {
	_, w := newWorkspaceRepo(t)
	mustGit(t, w.clone, "", "checkout", "-q", "-b", "odd", w.main)
	subject := "split\x1fhere\x1fand here"
	writeFile(t, w.clone, "odd.txt", "odd\n")
	mustGit(t, w.clone, "", "add", "-A")
	mustGit(t, w.clone, "", "commit", "-qm", subject)
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "odd")
	p := w.preview(t, "odd")
	if p.Readable.Total != 1 || len(p.Readable.Commits) != 1 || p.Readable.Commits[0].Subject != subject {
		t.Fatalf("a subject with unit separators: %+v", p)
	}
	var h struct {
		Commits []previewCommitT `json:"commits"`
	}
	if code := w.carol.do("GET", "/api/repos/notes/history?revision=odd", nil, &h); code != 200 || len(h.Commits) != 2 || h.Commits[0].Subject != subject {
		t.Fatalf("history lists it too: %d %+v", code, h)
	}
}

func TestPublishPreviewRefusals(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	path := "/api/repos/notes/published-branches/preview?name="
	if code, body := w.carol.raw("GET", path+"nosuch", nil); code != 404 || body["reason"] != "revision_not_found" {
		t.Errorf("a missing branch: %d %v", code, body)
	}
	if code, body := w.carol.raw("GET", path+url.QueryEscape("bad..name"), nil); code != 400 || body["reason"] != "invalid_input" {
		t.Errorf("an invalid name: %d %v", code, body)
	}
	pubCode, pubBody := w.dan.raw("POST", "/api/repos/notes/published-branches", map[string]any{"name": "secret", "expectedRevision": w.secret})
	if code, body := w.dan.raw("GET", path+"secret", nil); code != pubCode || body["reason"] != pubBody["reason"] {
		t.Errorf("a member without a grant gets the publish refusal: %d %v, publish %d %v", code, body, pubCode, pubBody)
	}
	if code, _ := w.outsider.raw("GET", path+"secret", nil); code != 404 {
		t.Errorf("another workspace: %d", code)
	}

	mustGit(t, w.clone, "", "checkout", "-q", "-b", "release", w.main)
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "release")
	if code, _ := w.publish("release", w.main); code != 201 {
		t.Fatal("publish release")
	}
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", ":release")
	mustGit(t, w.clone, "", "checkout", "-q", "main")
	mustGit(t, w.clone, "", "branch", "-q", "-D", "release")
	mustGit(t, w.clone, "", "checkout", "-q", "-b", "release/v2", w.main)
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "release/v2")
	if p := w.preview(t, "release/v2"); p.Conflicts == nil || *p.Conflicts != "release" {
		t.Errorf("the preview names the publication that blocks the name: %+v", p)
	}

	e.srv.RepoVisibility = false
	if code, body := w.carol.raw("GET", path+"secret", nil); code != 404 || body["reason"] != "repo_visibility_disabled" {
		t.Errorf("feature off: %d %v", code, body)
	}
	e.srv.RepoVisibility = true
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes private: %d %v", code, body)
	}
	if code, body := w.carol.raw("GET", path+"secret", nil); code != 409 || body["reason"] != "not_workspace_visible" {
		t.Errorf("a private repository: %d %v", code, body)
	}
}

func TestFullViewsSayWhichVisibilityIsInEffect(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	levels := func() (string, string, string) {
		t.Helper()
		var list []map[string]any
		var detail map[string]any
		if code := w.carol.do("GET", "/api/repos", nil, &list); code != 200 {
			t.Fatalf("list: %d", code)
		}
		if code := w.carol.do("GET", "/api/repos/notes", nil, &detail); code != 200 {
			t.Fatalf("detail: %d", code)
		}
		for _, r := range list {
			if r["name"] == "notes" {
				return fmt.Sprint(r["visibility"]), fmt.Sprint(r["visibilityInEffect"]), fmt.Sprint(detail["visibilityInEffect"])
			}
		}
		t.Fatal("notes is not listed")
		return "", "", ""
	}
	if stored, listed, detailed := levels(); stored != "workspace" || listed != "workspace" || detailed != "workspace" {
		t.Errorf("feature on: %s %s %s", stored, listed, detailed)
	}
	e.srv.RepoVisibility = false
	if stored, listed, detailed := levels(); stored != "workspace" || listed != "private" || detailed != "private" {
		t.Errorf("feature off: the stored level stays, the level in effect is private: %s %s %s", stored, listed, detailed)
	}
	e.srv.RepoVisibility = true
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes private: %d %v", code, body)
	}
	if stored, listed, detailed := levels(); stored != "private" || listed != "private" || detailed != "private" {
		t.Errorf("private: %s %s %s", stored, listed, detailed)
	}
}

func withPublicRepos(t *testing.T, e *wenv) {
	t.Helper()
	public, err := db.OpenReadOnly(filepath.Join(e.tmp, "unbottle.db"), PublicDBConnections)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { public.Close() })
	e.srv.PublicRepos, e.srv.PublicDB = true, public
}

func repoState(t *testing.T, e *wenv) string {
	t.Helper()
	var visibility, store string
	if err := e.srv.DB.QueryRow(`SELECT visibility, published_store FROM repos WHERE name='notes'`).Scan(&visibility, &store); err != nil {
		t.Fatal(err)
	}
	rows, err := e.srv.DB.Query(`SELECT b.name, b.tip FROM published_branches b JOIN repos r ON r.id=b.repo_id WHERE r.name='notes' ORDER BY b.name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{visibility, store}
	for rows.Next() {
		var name, tip string
		rows.Scan(&name, &tip)
		out = append(out, name+"@"+tip)
	}
	return strings.Join(out, " ")
}

type switchPreviewT struct {
	Level            string `json:"level"`
	Audience         string `json:"audience"`
	Target           string `json:"target"`
	FirstPublication *struct {
		Branch   string `json:"branch"`
		Revision struct {
			ID string `json:"id"`
		} `json:"revision"`
	} `json:"firstPublication"`
	Published []string `json:"published"`
}

func TestTheSwitchPublishesOnlyTheBranchAndCommitItNamed(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, w *workspaceRepo)
	}{
		{"the default branch moved", func(t *testing.T, w *workspaceRepo) {
			mustGit(t, w.clone, "", "checkout", "-q", "main")
			w.commit(t, "later.txt", "later\n", "later")
			mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "main")
		}},
		{"another default branch at the same commit", func(t *testing.T, w *workspaceRepo) {
			mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", w.main+":refs/heads/alias")
			if code, body := w.carol.raw("PATCH", "/api/repos/notes", map[string]any{"defaultBranch": "alias"}); code != 200 {
				t.Fatalf("default branch alias: %d %v", code, body)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, w := newWorkspaceRepo(t)
			withPublicRepos(t, e)
			if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 204 {
				t.Fatalf("make notes private: %d %v", code, body)
			}
			var p switchPreviewT
			if code := w.carol.do("GET", "/api/repos/notes/access/visibility/preview?to=public", nil, &p); code != 200 {
				t.Fatalf("preview: %d", code)
			}
			if p.Level != "private" || p.Audience != "private" || p.Target != "public" || p.FirstPublication == nil ||
				p.FirstPublication.Branch != "main" || p.FirstPublication.Revision.ID != w.main || len(p.Published) != 0 {
				t.Fatalf("the preview names main at its tip: %+v", p)
			}
			named := map[string]any{"visibility": "public", "confirm": "notes", "expectedBranch": "main", "expectedRevision": w.main}
			c.change(t, w)
			before := repoState(t, e)
			code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", named)
			if code != 409 || body["reason"] != "first_publication_changed" {
				t.Fatalf("%s: %d %v", c.name, code, body)
			}
			if after := repoState(t, e); after != before {
				t.Fatalf("nothing changed:\n%s\n%s", before, after)
			}
			var again switchPreviewT
			w.carol.do("GET", "/api/repos/notes/access/visibility/preview?to=public", nil, &again)
			named["expectedBranch"], named["expectedRevision"] = again.FirstPublication.Branch, again.FirstPublication.Revision.ID
			if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", named); code != 204 {
				t.Fatalf("switching with what the new preview names: %d %v", code, body)
			}
			if got := repoState(t, e); !strings.Contains(got, again.FirstPublication.Branch+"@"+again.FirstPublication.Revision.ID) || strings.Count(got, "@") != 1 {
				t.Fatalf("exactly the named branch at the named commit is published: %s", got)
			}
		})
	}
}

func TestTheSwitchOfAnEmptyRepositoryIsRefusedOnceSomethingWouldBePublished(t *testing.T) {
	_, w := newWorkspaceRepo(t)
	carol := w.carol
	if code := carol.do("POST", "/api/repos/native", map[string]any{"name": "blank"}, nil); code != 201 {
		t.Fatal("create blank")
	}
	var p switchPreviewT
	if code := carol.do("GET", "/api/repos/blank/access/visibility/preview?to=workspace", nil, &p); code != 200 || p.FirstPublication != nil {
		t.Fatalf("an empty repository publishes nothing when opened: %d %+v", code, p)
	}
	var detail struct {
		Clone struct {
			HTTP string `json:"http"`
		} `json:"clone"`
	}
	carol.do("GET", "/api/repos/blank", nil, &detail)
	mustGit(t, w.clone, carol.token, "push", "-q", detail.Clone.HTTP, "main:refs/heads/main")
	open := map[string]any{"visibility": "workspace", "confirm": "blank", "expectedBranch": "", "expectedRevision": ""}
	if code, body := carol.raw("PUT", "/api/repos/blank/access/visibility", open); code != 409 || body["reason"] != "first_publication_changed" || body["revision"] != w.main {
		t.Fatalf("a confirmation that named nothing: %d %v", code, body)
	}
	var detailAfter map[string]any
	carol.do("GET", "/api/repos/blank", nil, &detailAfter)
	if detailAfter["visibility"] != "private" {
		t.Fatalf("still private: %v", detailAfter["visibility"])
	}
}

func TestASwitchThatCantReadWhatItWouldPublishPublishesNothing(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes private: %d %v", code, body)
	}
	full, _ := e.srv.mirror(mustRepo(t, e, "notes"))
	head := filepath.Join(full.Dir, "HEAD")
	if err := os.Chmod(head, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(head, 0o644) })
	before := repoState(t, e)
	named := map[string]any{"visibility": "workspace", "confirm": "notes", "expectedBranch": "", "expectedRevision": ""}
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", named); code < 500 {
		t.Fatalf("a Git failure isn't read as nothing to publish: %d %v", code, body)
	}
	if after := repoState(t, e); after != before {
		t.Fatalf("nothing changed:\n%s\n%s", before, after)
	}
	if code, _ := w.carol.raw("GET", "/api/repos/notes/access/visibility/preview?to=workspace", nil); code < 500 {
		t.Fatalf("the preview doesn't report a Git failure as nothing to publish: %d", code)
	}
}

func TestANamedSwitchIsRefusedWhenTheLevelItStartedFromChanged(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	withPublicRepos(t, e)
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes private: %d %v", code, body)
	}
	var p switchPreviewT
	if code := w.carol.do("GET", "/api/repos/notes/access/visibility/preview?to=public", nil, &p); code != 200 || p.FirstPublication == nil || p.FirstPublication.Revision.ID != w.main {
		t.Fatalf("the preview names main at its tip: %d %+v", code, p)
	}
	mustGit(t, w.clone, "", "checkout", "-q", "main")
	later := w.commit(t, "later.txt", "later\n", "later")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "main")
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "workspace", "confirm": "notes"}); code != 204 {
		t.Fatalf("another administrator opens it to the workspace: %d %v", code, body)
	}
	before := repoState(t, e)
	if !strings.Contains(before, "main@"+later) {
		t.Fatalf("the workspace switch published main at the later commit: %s", before)
	}
	named := map[string]any{"visibility": "public", "confirm": "notes", "expectedBranch": "main", "expectedRevision": w.main}
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", named); code != 409 || body["reason"] != "first_publication_changed" {
		t.Fatalf("a public switch that named main at %s can't make %s public: %d %v", w.main[:7], later[:7], code, body)
	}
	if after := repoState(t, e); after != before {
		t.Fatalf("nothing changed:\n%s\n%s", before, after)
	}
	nothing := map[string]any{"visibility": "public", "confirm": "notes", "expectedBranch": "", "expectedRevision": ""}
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", nothing); code != 204 {
		t.Fatalf("a public switch from the workspace naming nothing new: %d %v", code, body)
	}
}

func TestANamedSwitchFromSomeoneWhoLostTheGrantWhileWaitingSaysNothingAboutTheRepository(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes private: %d %v", code, body)
	}
	dan := e.uid("user_dan")
	grant := fmt.Sprintf("/api/repos/notes/access/grants/%d", dan)
	for _, c := range []struct {
		name     string
		grant    string
		code     int
		response string
	}{
		{"grant revoked", "", 404, "repo not found"},
		{"demoted to write", "write", 403, "only administrators of notes can change its access settings"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if code := w.carol.do("PUT", grant, map[string]string{"permission": "admin"}, nil); code != 204 {
				t.Fatalf("make dan an administrator: %d", code)
			}
			repo := mustRepo(t, e, "notes")
			waiters := e.refLockWaiters(t, repo.ID)
			unlock := e.holdRefLock(t, repo.ID)
			done := make(chan string, 1)
			go func() {
				code, body := w.dan.send("PUT", "/api/repos/notes/access/visibility",
					map[string]any{"visibility": "workspace", "confirm": "notes", "expectedBranch": "", "expectedRevision": ""})
				done <- fmt.Sprintf("%d %s", code, body)
			}()
			await(t, waiters, 1, "named switch waiting for the repository's lock")
			if c.grant == "" {
				if code := w.carol.do("DELETE", grant, nil, nil); code != 204 {
					t.Fatalf("revoke dan: %d", code)
				}
			} else if code := w.carol.do("PUT", grant, map[string]string{"permission": c.grant}, nil); code != 204 {
				t.Fatalf("demote dan: %d", code)
			}
			before := repoState(t, e)
			unlock()
			got := <-done
			if !strings.HasPrefix(got, fmt.Sprint(c.code)+" ") || !strings.Contains(got, c.response) {
				t.Fatalf("the answer a non-administrator gets: %s", got)
			}
			for _, leak := range []string{"main", w.main, w.main[:7], "first_publication_changed", "private"} {
				if strings.Contains(got, leak) {
					t.Fatalf("the answer mentions %q: %s", leak, got)
				}
			}
			if after := repoState(t, e); after != before {
				t.Fatalf("nothing changed:\n%s\n%s", before, after)
			}
		})
	}
}
