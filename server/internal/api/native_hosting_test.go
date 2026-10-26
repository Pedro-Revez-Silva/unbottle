package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// raw does a request and returns the status and decoded JSON body (errors included).
func (c client) raw(method, path string, in any) (int, map[string]any) {
	c.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

// hosted is a native repository with a working clone on main, owned by carol.
type hosted struct {
	e      *wenv
	carol  client
	url    string
	work   string
	clone  string
	detail repoDetail
}

func newHosted(t *testing.T, e *wenv, carol client, name string) *hosted {
	t.Helper()
	d, u := e.nativeRepo(carol, name)
	h := &hosted{e: e, carol: carol, url: u, work: t.TempDir(), detail: d}
	mustGit(t, h.work, carol.token, "clone", "-q", u, "c")
	h.clone = filepath.Join(h.work, "c")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "main")
	writeFile(t, h.clone, "README.md", "# "+name+"\n")
	writeFile(t, h.clone, "src/app.go", "package app\n\nfunc App() int { return 1 }\n")
	mustGit(t, h.clone, "", "add", "-A")
	mustGit(t, h.clone, "", "commit", "-qm", "initial")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "main")
	return h
}

func (h *hosted) commit(t *testing.T, file, content, msg string) string {
	t.Helper()
	writeFile(t, h.clone, file, content)
	mustGit(t, h.clone, "", "add", "-A")
	mustGit(t, h.clone, "", "commit", "-qm", msg)
	return mustGit(t, h.clone, "", "rev-parse", "HEAD")
}

// A WorkOS member without GitHub hosts a repository in Unbottle end to end: create, push
// over Git HTTP, protect main, open a PR, get it reviewed by another member, see the
// protection refuse direct pushes, stale approvals and unresolved threads, merge at the
// exact reviewed head, and clone the landed code.
func TestNativeHostingEndToEnd(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "write"}, nil)

	var rule protection
	if code := carol.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "main", "requiredApprovals": 1, "requireResolvedThreads": true}, &rule); code != 201 ||
		!rule.RequirePullRequest || !rule.BlockOnChangesRequested || rule.AllowForcePush || rule.AllowDeletion {
		t.Fatalf("create protection: %d %+v", code, rule)
	}
	if code := dan.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "dev"}, nil); code != 403 {
		t.Fatalf("writer created a protection rule: %d", code)
	}
	if audited(t, e.srv, "repo.protection_created") != 1 {
		t.Fatal("protection change not audited")
	}

	// Direct, forced and deleting pushes to main are refused, by Git's own client output.
	base := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	h.commit(t, "direct.txt", "x\n", "direct")
	if out, err := gitAuth(t, h.clone, carol.token, "push", "origin", "main"); err == nil || !strings.Contains(out, "pull request") {
		t.Fatalf("direct push to protected main: %v %s", err, out)
	}
	mustGit(t, h.clone, "", "reset", "-q", "--hard", base)
	writeFile(t, h.clone, "rewrite.txt", "y\n")
	mustGit(t, h.clone, "", "add", "-A")
	mustGit(t, h.clone, "", "commit", "-q", "--amend", "-m", "rewritten")
	if out, err := gitAuth(t, h.clone, carol.token, "push", "--force", "origin", "main"); err == nil {
		t.Fatalf("force push to protected main: %s", out)
	}
	if out, err := gitAuth(t, h.clone, carol.token, "push", "origin", ":main"); err == nil {
		t.Fatalf("deleted protected main: %s", out)
	}
	mustGit(t, h.clone, "", "reset", "-q", "--hard", base)
	if got := refOf(t, e, "notes", "main"); got != base {
		t.Fatalf("main moved to %s", got)
	}

	// A feature branch and a PR.
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feat")
	h1 := h.commit(t, "src/app.go", "package app\n\nfunc App() int { return 2 }\n", "feature")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feature", "headRef": "feat", "baseRef": "main"}, &pr); code != 201 || pr.HeadSHA != h1 {
		t.Fatalf("PR: %d %+v", code, pr)
	}
	prPath := fmt.Sprintf("/api/prs/%d", pr.ID)
	var st Status
	carol.do("GET", prPath+"/status", nil, &st)
	if st.Native == nil || st.CanMerge || st.Native.RequiredApprovals != 1 || st.Native.ApprovalsAtHead != 0 || !st.Native.FastForward {
		t.Fatalf("status before review: %+v %+v", st, st.Native)
	}
	for _, b := range st.Blockers {
		if strings.Contains(b, "GitHub") {
			t.Fatalf("native PR reports a GitHub blocker: %v", st.Blockers)
		}
	}
	if code, body := carol.raw("POST", prPath+"/merge", map[string]any{"method": "merge", "expectedHeadSha": h1}); code != 409 || body["reason"] != "merge_blocked" {
		t.Fatalf("merge without approval: %d %v", code, body)
	}
	if code := carol.do("POST", prPath+"/reviews", map[string]any{"event": "APPROVE"}, nil); code != 400 {
		t.Fatalf("self-approval: %d", code)
	}

	// Dan reviews: a line thread and an approval at h1.
	var thread Comment
	if code := dan.do("POST", prPath+"/comments", map[string]any{"body": "why 2?", "filePath": "src/app.go", "line": 3, "side": "RIGHT"}, &thread); code != 201 {
		t.Fatalf("thread: %d", code)
	}
	if code := dan.do("POST", prPath+"/reviews", map[string]any{"event": "APPROVE"}, nil); code != 201 {
		t.Fatalf("approve: %d", code)
	}
	if code, body := carol.raw("POST", prPath+"/merge", map[string]any{"expectedHeadSha": h1}); code != 409 || body["reason"] != "merge_blocked" || !strings.Contains(fmt.Sprint(body["blockers"]), "unresolved") {
		t.Fatalf("merge with an unresolved thread: %d %v", code, body)
	}
	if code := carol.do("PATCH", fmt.Sprintf("/api/comments/%d", thread.ID), map[string]any{"resolved": true}, nil); code != 200 && code != 204 {
		t.Fatalf("resolve: %d", code)
	}

	// A new push makes the approval stale: approvals count only at the exact head.
	h2 := h.commit(t, "src/more.go", "package app\n", "more")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	if code, body := carol.raw("POST", prPath+"/merge", map[string]any{"expectedHeadSha": h1}); code != 409 || body["reason"] != "head_changed" || body["actual"] != h2 {
		t.Fatalf("merge of the old head: %d %v", code, body)
	}
	if code, body := carol.raw("POST", prPath+"/merge", map[string]any{"expectedHeadSha": h2}); code != 409 || body["reason"] != "merge_blocked" {
		t.Fatalf("merge with a stale approval: %d %v", code, body)
	}
	// Changes requested block; a later approval from the same reviewer clears them.
	dan.do("POST", prPath+"/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "rename"}, nil)
	carol.do("GET", prPath+"/status", nil, &st)
	if st.CanMerge || st.Native.ChangesRequested != 1 {
		t.Fatalf("status with changes requested: %+v", st.Native)
	}
	dan.do("POST", prPath+"/reviews", map[string]any{"event": "APPROVE"}, nil)
	carol.do("GET", prPath+"/status", nil, &st)
	if !st.CanMerge || st.Native.ApprovalsAtHead != 1 || st.Native.HeadSHA != h2 || st.Native.BaseSHA != base {
		t.Fatalf("status when ready: %+v %+v", st, st.Native)
	}
	// A reader would see canMerge false.
	if code, body := carol.raw("POST", prPath+"/merge", map[string]any{"method": "rebase", "expectedHeadSha": h2}); code != 400 || body["reason"] != "method_unsupported" {
		t.Fatalf("rebase: %d %v", code, body)
	}
	if code, body := carol.raw("POST", prPath+"/merge", map[string]any{"expectedHeadSha": h2, "expectedBaseSha": h1}); code != 409 || body["reason"] != "base_changed" {
		t.Fatalf("merge with a wrong base: %d %v", code, body)
	}
	var merged struct {
		SHA             string `json:"sha"`
		PreviousBaseSHA string `json:"previousBaseSha"`
		PR              PR     `json:"pr"`
	}
	if code := carol.do("POST", prPath+"/merge", map[string]any{"method": "merge", "expectedHeadSha": h2, "expectedBaseSha": base}, &merged); code != 200 ||
		merged.PR.State != "merged" || merged.PreviousBaseSHA != base {
		t.Fatalf("merge: %d %+v", code, merged)
	}
	if got := refOf(t, e, "notes", "main"); got != merged.SHA {
		t.Fatalf("main at %s, merge %s", got, merged.SHA)
	}
	if code, body := carol.raw("POST", prPath+"/merge", map[string]any{"expectedHeadSha": h2}); code != 409 || body["reason"] != "not_open" {
		t.Fatalf("second merge: %d %v", code, body)
	}
	if audited(t, e.srv, "pr.merged") != 1 {
		t.Fatal("merge not audited")
	}

	// Comments, reviews and history survive; a fresh clone by Dan has the landed code.
	var reviews []Review
	dan.do("GET", prPath+"/reviews", nil, &reviews)
	if len(reviews) != 3 {
		t.Fatalf("reviews after merge: %d", len(reviews))
	}
	mustGit(t, h.work, dan.token, "clone", "-q", h.url, "dan")
	dd := filepath.Join(h.work, "dan")
	if b, err := os.ReadFile(filepath.Join(dd, "src", "more.go")); err != nil || string(b) != "package app\n" {
		t.Fatalf("landed code missing in a fresh clone: %v", err)
	}
	if parents := mustGit(t, dd, "", "log", "-1", "--format=%P"); parents != base+" "+h2 {
		t.Fatalf("merge commit parents %q", parents)
	}
	// The merging user's WorkOS email is never published in Git history: author and
	// committer use the stable no-reply address, keeping the display name.
	var email string
	e.srv.DB.QueryRow(`SELECT email FROM users WHERE id=?`, e.uid("user_carol")).Scan(&email)
	if email == "" {
		t.Fatal("test needs a WorkOS email on the merging account")
	}
	want := fmt.Sprintf("user-%d@users.noreply.unbottle", e.uid("user_carol"))
	if who := mustGit(t, dd, "", "log", "-1", "--format=%ae|%ce|%an"); who != want+"|"+want+"|"+strings.Split(who, "|")[2] || strings.Contains(who, email) || strings.Split(who, "|")[2] == "" {
		t.Fatalf("merge identity %q (account email %q)", who, email)
	}
}

func refOf(t *testing.T, e *wenv, repo, branch string) string {
	t.Helper()
	r, err := e.srv.loadRepo(context.Background(), "name=?", repo)
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.srv.mirror(r)
	if err != nil {
		t.Fatal(err)
	}
	v, err := m.RefValue(context.Background(), "refs/heads/"+branch)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Squash and fast-forward merges; conflicts leave every ref unchanged; two merges racing
// for the same base: exactly one wins.
func TestNativeMergeMethodsConflictsAndRaces(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	base := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	open := func(branch, file, content string) (PR, string) {
		mustGit(t, h.clone, carol.token, "fetch", "-q", "origin")
		mustGit(t, h.clone, "", "checkout", "-q", "-B", branch, base)
		sha := h.commit(t, file, content, branch)
		mustGit(t, h.clone, carol.token, "push", "-q", "-f", "origin", branch)
		var pr PR
		if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": branch, "headRef": branch}, &pr); code != 201 {
			t.Fatalf("PR %s: %d", branch, code)
		}
		return pr, sha
	}
	ff, ffHead := open("ff", "ff.txt", "ff\n")
	var out map[string]any
	if code := carol.do("POST", fmt.Sprintf("/api/prs/%d/merge", ff.ID), map[string]any{"method": "fast-forward", "expectedHeadSha": ffHead}, &out); code != 200 || out["sha"] != ffHead {
		t.Fatalf("fast-forward: %d %v", code, out)
	}
	base = ffHead
	sq, sqHead := open("sq", "sq.txt", "sq\n")
	// main moved meanwhile? no: fast-forward only when base is an ancestor.
	if code := carol.do("POST", fmt.Sprintf("/api/prs/%d/merge", sq.ID), map[string]any{"method": "squash", "expectedHeadSha": sqHead, "title": "Squashed"}, &out); code != 200 {
		t.Fatalf("squash: %d", code)
	}
	main := refOf(t, e, "notes", "main")
	m, _ := e.srv.mirror(mustRepo(t, e, "notes"))
	if !m.SafeIsAncestor(context.Background(), base, main) || m.SafeIsAncestor(context.Background(), sqHead, main) {
		t.Fatal("squash didn't create a single new commit on main")
	}
	// Conflicts.
	base = main
	mustGit(t, h.clone, carol.token, "fetch", "-q", "origin")
	mustGit(t, h.clone, "", "checkout", "-q", "-B", "main", main)
	c1, c1Head := open("c1", "README.md", "one\n")
	c2, c2Head := open("c2", "README.md", "two\n")
	if code := carol.do("POST", fmt.Sprintf("/api/prs/%d/merge", c1.ID), map[string]any{"method": "merge", "expectedHeadSha": c1Head}, nil); code != 200 {
		t.Fatalf("merge c1: %d", code)
	}
	afterC1 := refOf(t, e, "notes", "main")
	var st Status
	carol.do("GET", fmt.Sprintf("/api/prs/%d/status", c2.ID), nil, &st)
	if st.CanMerge || !st.Native.Conflicts || len(st.Native.Methods) != 0 {
		t.Fatalf("conflicting status: %+v", st.Native)
	}
	if code, body := carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", c2.ID), map[string]any{"method": "merge", "expectedHeadSha": c2Head}); code != 409 || body["reason"] != "merge_conflict" {
		t.Fatalf("conflicting merge: %d %v", code, body)
	}
	if refOf(t, e, "notes", "main") != afterC1 || refOf(t, e, "notes", "c2") != c2Head {
		t.Fatal("a refused merge changed refs")
	}

	// Race: two PRs merged at once against the same expected base.
	base = afterC1
	r1, r1Head := open("r1", "r1.txt", "1\n")
	r2, r2Head := open("r2", "r2.txt", "2\n")
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, x := range []struct {
		id   int64
		head string
	}{{r1.ID, r1Head}, {r2.ID, r2Head}} {
		wg.Add(1)
		go func(i int, id int64, head string) {
			defer wg.Done()
			codes[i], _ = carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", id), map[string]any{"method": "merge", "expectedHeadSha": head, "expectedBaseSha": base})
		}(i, x.id, x.head)
	}
	wg.Wait()
	if !(codes[0] == 200 && codes[1] == 409 || codes[0] == 409 && codes[1] == 200) {
		t.Fatalf("racing merges: %v", codes)
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM native_merges WHERE state='pending'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d merge intents left pending", n)
	}
}

func mustRepo(t *testing.T, e *wenv, name string) Repo {
	t.Helper()
	r, err := e.srv.loadRepo(context.Background(), "name=?", name)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A merge interrupted after moving the base branch (crash before the PR was marked
// merged) is completed by recovery; one whose ref update never happened is abandoned.
func TestNativeMergeRecovery(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	base := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feat")
	head := h.commit(t, "f.txt", "f\n", "f")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	var pr PR
	carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "F", "headRef": "feat"}, &pr)
	repo := mustRepo(t, e, "notes")
	m, _ := e.srv.mirror(repo)
	// Simulate the crash: intent recorded, main fast-forwarded, PR still open.
	res, _ := e.srv.DB.Exec(`INSERT INTO native_merges(tenant_id, repo_id, pr_id, method, base_ref, old_base, head_sha, new_sha) VALUES(?,?,?,?,?,?,?,?)`,
		repo.TenantID, repo.ID, pr.ID, "fast-forward", "refs/heads/main", base, head, head)
	landedIntent, _ := res.LastInsertId()
	if err := e.srv.claimIntent(context.Background(), landedIntent); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateRefs(context.Background(), []gitx.RefUpdate{{Ref: "refs/heads/main", Old: base, New: head}}); err != nil {
		t.Fatal(err)
	}
	// And an intent whose ref update never happened.
	e.srv.DB.Exec(`INSERT INTO native_merges(tenant_id, repo_id, pr_id, method, base_ref, old_base, head_sha, new_sha) VALUES(?,?,?,?,?,?,?,?)`,
		repo.TenantID, repo.ID, pr.ID, "merge", "refs/heads/main", base, head, strings.Repeat("ab", 20))
	// While serving, recovery completes the landed merge but leaves the other intent
	// pending (it might belong to a merge still running); startup recovery abandons it.
	e.srv.recoverNativeMerges(auth.System(context.Background(), "test"), 0)
	var pending int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM native_merges WHERE state='pending'`).Scan(&pending)
	if pending != 1 {
		t.Fatalf("live recovery left %d pending intents, want 1", pending)
	}
	e.srv.recoverNativeMergesAtStartup(auth.System(context.Background(), "test"))
	var state string
	e.srv.DB.QueryRow(`SELECT state FROM prs WHERE id=?`, pr.ID).Scan(&state)
	if state != "merged" {
		t.Fatalf("PR after recovery: %s", state)
	}
	var done, abandoned int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FILTER (WHERE state='done'), COUNT(*) FILTER (WHERE state='abandoned') FROM native_merges`).Scan(&done, &abandoned)
	if done != 1 || abandoned != 1 {
		t.Fatalf("intents: done %d abandoned %d", done, abandoned)
	}
}

// Refs: only branches and tags are advertised or writable; review pins and unreferenced
// objects can't be fetched by ID; tags need admin to move; the default branch can't be
// deleted; branch deletes need the exact expected revision.
func TestNativeRefNamespaceAndBranchAPI(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "write"}, nil)
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "secret")
	pinned := h.commit(t, "s.txt", "pinned\n", "pinned")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "secret")
	var pr PR
	carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "S", "headRef": "secret"}, &pr)
	if code := carol.do("DELETE", "/api/repos/notes/branches/secret", nil, nil); code != 400 {
		t.Fatalf("delete without expectedRevision: %d", code)
	}
	if code, body := carol.raw("DELETE", "/api/repos/notes/branches/secret?expectedRevision="+strings.Repeat("0", 39)+"1", nil); code != 409 || body["reason"] != "stale_ref" {
		t.Fatalf("delete with a stale revision: %d %v", code, body)
	}
	if code := carol.do("DELETE", "/api/repos/notes/branches/secret?expectedRevision="+pinned, nil, nil); code != 204 {
		t.Fatalf("delete branch: %d", code)
	}
	// The review pin keeps the commit in the repository, outside heads and tags.
	repo := mustRepo(t, e, "notes")
	m, _ := e.srv.mirror(repo)
	if refs, _ := m.Refs(context.Background(), "refs/unbottle/", 0); len(refs) == 0 {
		t.Fatal("expected a review pin")
	}
	ls := mustGit(t, h.work, dan.token, "ls-remote", h.url)
	for _, l := range strings.Split(ls, "\n") {
		f := strings.Fields(l)
		if len(f) == 2 && f[1] != "HEAD" && !strings.HasPrefix(f[1], "refs/heads/") && !strings.HasPrefix(f[1], "refs/tags/") {
			t.Fatalf("advertised %s", f[1])
		}
	}
	mustGit(t, h.work, dan.token, "clone", "-q", h.url, "dan")
	dd := filepath.Join(h.work, "dan")
	if out, err := gitAuth(t, dd, dan.token, "fetch", "origin", pinned); err == nil {
		t.Fatalf("fetched an unadvertised commit by ID: %s", out)
	}
	gitAuth(t, dd, dan.token, "fetch", "origin", "refs/unbottle/*:refs/remotes/x/*")
	if got := mustGit(t, dd, "", "for-each-ref", "refs/remotes/x/"); got != "" {
		t.Fatalf("fetched review pins: %s", got)
	}
	if _, err := gitAuth(t, dd, "", "cat-file", "-e", pinned); err == nil {
		t.Fatal("the pinned commit reached a clone")
	}
	// Writes outside branches and tags are refused per ref.
	for _, ref := range []string{"refs/unbottle/pr/1/x", "refs/pull/1/head", "refs/notes/commits", "refs/replace/" + pinned} {
		if out, err := gitAuth(t, dd, dan.token, "push", "origin", "HEAD:"+ref); err == nil || !strings.Contains(out, "only branches") {
			t.Fatalf("push to %s: %v %s", ref, err, out)
		}
	}
	// Tags: writers create; moving or deleting needs admin.
	mustGit(t, dd, "", "tag", "v1")
	mustGit(t, dd, dan.token, "push", "-q", "origin", "v1")
	h2 := mustGit(t, dd, "", "commit", "-q", "--allow-empty", "-m", "later")
	_ = h2
	mustGit(t, dd, "", "tag", "-f", "v1")
	if out, err := gitAuth(t, dd, dan.token, "push", "-f", "origin", "v1"); err == nil || !strings.Contains(out, "admin") {
		t.Fatalf("writer moved a tag: %v %s", err, out)
	}
	mustGit(t, dd, carol.token, "push", "-q", "-f", "origin", "v1")
	// The default branch can't be deleted, by push or API.
	if out, err := gitAuth(t, dd, carol.token, "push", "origin", ":main"); err == nil || !strings.Contains(out, "default branch") {
		t.Fatalf("deleted the default branch by push: %v %s", err, out)
	}
	main := refOf(t, e, "notes", "main")
	if code, body := carol.raw("DELETE", "/api/repos/notes/branches/main?expectedRevision="+main, nil); code != 409 || body["reason"] != "default_branch" {
		t.Fatalf("deleted the default branch by API: %d %v", code, body)
	}
	// Branch creation: from a revision, once; concurrent creates: one wins.
	codes := make([]int, 4)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = carol.raw("POST", "/api/repos/notes/branches", map[string]any{"name": "dev/x", "revision": "main"})
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, c := range codes {
		if c == 201 {
			wins++
		} else if c != 409 {
			t.Fatalf("concurrent create: %v", codes)
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent creates: %v", codes)
	}
	for _, bad := range []string{"../x", "-x", "a..b", "x.lock", "HEAD", "a b", "a~1", "refs/heads/x", ""} {
		if code := carol.do("POST", "/api/repos/notes/branches", map[string]any{"name": bad, "revision": "main"}, nil); code != 400 {
			t.Fatalf("branch name %q: %d", bad, code)
		}
	}
	// Default branch can change to an existing branch only.
	if code := carol.do("PATCH", "/api/repos/notes", map[string]any{"defaultBranch": "nope"}, nil); code != 404 {
		t.Fatalf("default to a missing branch: %d", code)
	}
	var d repoDetail
	if code := carol.do("PATCH", "/api/repos/notes", map[string]any{"defaultBranch": "dev/x", "description": "Team notes"}, &d); code != 200 || d.DefaultBranch != "dev/x" || d.Description != "Team notes" {
		t.Fatalf("patch repo: %+v", d)
	}
	if code := dan.do("PATCH", "/api/repos/notes", map[string]any{"description": "mine"}, nil); code != 403 {
		t.Fatalf("writer changed settings: %d", code)
	}
	if out := mustGit(t, h.work, dan.token, "ls-remote", "--symref", h.url, "HEAD"); !strings.Contains(out, "refs/heads/dev/x") {
		t.Fatalf("HEAD after default change: %s", out)
	}
}

// Bundles go through the same gate: protected branches, non-fast-forward without force,
// and stale expectations are refused atomically.
func TestBundleImportHonoursProtection(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	upload := func(query, file string) (int, map[string]any) {
		f, _ := os.Open(file)
		defer f.Close()
		req, _ := http.NewRequest("POST", e.ts.URL+"/api/repos/notes/bundle"+query, f)
		req.Header.Set("Authorization", "Bearer "+carol.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	base := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	carol.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "main"}, nil)
	h.commit(t, "b.txt", "b\n", "bundle main")
	mustGit(t, h.clone, "", "branch", "-f", "side")
	b1 := filepath.Join(h.work, "b1.bundle")
	mustGit(t, h.clone, "", "bundle", "create", "-q", b1, "main", "side")
	if code, body := upload("", b1); code != 409 || body["reason"] != "protected_branch" {
		t.Fatalf("bundle updating protected main: %d %v", code, body)
	}
	if refOf(t, e, "notes", "main") != base || refOf(t, e, "notes", "side") != gitx.NullOID {
		t.Fatal("refused bundle changed refs (not atomic)")
	}
	b2 := filepath.Join(h.work, "b2.bundle")
	mustGit(t, h.clone, "", "bundle", "create", "-q", b2, "side")
	if code, _ := upload("", b2); code != 200 {
		t.Fatalf("bundle creating side: %d", code)
	}
	// Rewriting side needs force=1; expect pins its old value.
	sideOld := refOf(t, e, "notes", "side")
	mustGit(t, h.clone, "", "checkout", "-q", "-B", "side", base)
	h.commit(t, "c.txt", "c\n", "rewrite")
	b3 := filepath.Join(h.work, "b3.bundle")
	mustGit(t, h.clone, "", "bundle", "create", "-q", b3, "side")
	if code, body := upload("", b3); code != 409 || body["reason"] != "non_fast_forward" {
		t.Fatalf("non-fast-forward bundle: %d %v", code, body)
	}
	if code, body := upload("?force=1&expect=side:"+base, b3); code != 409 || body["reason"] != "stale_ref" {
		t.Fatalf("stale expect: %d %v", code, body)
	}
	if code, _ := upload("?force=1&expect=side:"+sideOld, b3); code != 200 {
		t.Fatalf("forced bundle: %d", code)
	}
	carol.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "si*", "requirePullRequest": false}, nil)
	mustGit(t, h.clone, "", "checkout", "-q", "-B", "side", base)
	h.commit(t, "d.txt", "d\n", "rewrite again")
	b4 := filepath.Join(h.work, "b4.bundle")
	mustGit(t, h.clone, "", "bundle", "create", "-q", b4, "side")
	if code, body := upload("?force=1", b4); code != 409 || body["reason"] != "protected_branch" {
		t.Fatalf("force on a protected glob: %d %v", code, body)
	}
}

// Browsing: pinned revisions, hostile revisions and paths, symlinks, binary content,
// pagination, raw headers, and GitHub mirrors (readable, never writable here).
func TestRepositoryBrowsing(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, outsider := e.person("user_out", orgBeta, "")
	h := newHosted(t, e, carol, "notes")
	first := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	os.Symlink("src", filepath.Join(h.clone, "link"))
	os.Symlink("/etc/passwd", filepath.Join(h.clone, "abs"))
	writeFile(t, h.clone, "img.png", "\x89PNG\r\n\x1a\nxxxx")
	writeFile(t, h.clone, "evil.svg", "<svg onload=alert(1)>")
	writeFile(t, h.clone, "bin.dat", "a\x00b")
	second := h.commit(t, "src/app.go", "package app\n\nfunc App() int { return 3 }\n", "second")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "main")

	var tree struct {
		Revision RevisionID     `json:"revision"`
		Ref      *string        `json:"ref"`
		Entries  []treeEntryOut `json:"entries"`
	}
	if code := carol.do("GET", "/api/repos/notes/tree", nil, &tree); code != 200 || tree.Revision.ID != second || tree.Ref == nil || *tree.Ref != "refs/heads/main" || tree.Entries[0].Type != "tree" {
		t.Fatalf("root tree: %d %+v", code, tree)
	}
	types := map[string]string{}
	for _, x := range tree.Entries {
		types[x.Name] = x.Type
	}
	if types["link"] != "symlink" || types["src"] != "tree" || types["img.png"] != "blob" {
		t.Fatalf("entry types: %v", types)
	}
	var blob map[string]any
	if code := carol.do("GET", "/api/repos/notes/blob?revision="+first+"&path=src/app.go", nil, &blob); code != 200 || blob["kind"] != "text" || !strings.Contains(blob["text"].(string), "return 1") {
		t.Fatalf("pinned blob: %d %v", code, blob)
	}
	blob = nil
	carol.do("GET", "/api/repos/notes/blob?path=link", nil, &blob)
	if blob["kind"] != "symlink" || blob["target"] != "src" {
		t.Fatalf("symlink blob: %v", blob)
	}
	blob = nil
	carol.do("GET", "/api/repos/notes/blob?path=bin.dat", nil, &blob)
	if blob["kind"] != "binary" || blob["text"] != nil {
		t.Fatalf("binary blob: %v", blob)
	}
	for _, c := range []struct{ q, reason string }{
		{"revision=main~1", "invalid_revision"}, {"revision=main%5E", "invalid_revision"}, {"revision=HEAD", "invalid_revision"},
		{"revision=" + url.QueryEscape("--output=/tmp/x"), "invalid_revision"}, {"revision=refs/pull/1/head", "invalid_revision"},
		{"revision=refs/unbottle/pr/1/" + first, "invalid_revision"}, {"revision=" + first[:12], "revision_not_found"},
		{"revision=" + strings.Repeat("0", 40), "revision_not_found"}, {"revision=main@%7B0%7D", "invalid_revision"},
		{"revision=main:README.md", "invalid_revision"}, {"revision=" + first + "..main", "invalid_revision"},
		{"path=../etc/passwd", "invalid_path"}, {"path=/etc/passwd", "invalid_path"}, {"path=a//b", "invalid_path"},
		{"path=src/./app.go", "invalid_path"}, {"path=" + url.QueryEscape(":(glob)*"), "path_not_found"},
		{"path=link/app.go", "path_not_found"}, {"path=abs/x", "path_not_found"}, {"path=" + url.QueryEscape("--help"), "path_not_found"},
		{"path=src%00x", "invalid_path"},
	} {
		code, body := carol.raw("GET", "/api/repos/notes/blob?"+c.q, nil)
		if body["reason"] != c.reason || code < 400 || code == 500 {
			t.Fatalf("%s: %d %v (want %s)", c.q, code, body, c.reason)
		}
	}
	// An object that exists in the store but isn't reachable from a ref isn't a revision.
	repo := mustRepo(t, e, "notes")
	m, _ := e.srv.mirror(repo)
	dangling := strings.TrimSpace(run(t, m.Dir, "git", "commit-tree", "-m", "dangling", strings.TrimSpace(run(t, m.Dir, "git", "rev-parse", second+"^{tree}"))))
	if code, body := carol.raw("GET", "/api/repos/notes/tree?revision="+dangling, nil); code != 404 || body["reason"] != "revision_not_found" {
		t.Fatalf("dangling commit: %d %v", code, body)
	}
	blobOID := strings.TrimSpace(run(t, m.Dir, "git", "rev-parse", second+":README.md"))
	if code, _ := carol.raw("GET", "/api/repos/notes/tree?revision="+blobOID, nil); code != 404 {
		t.Fatalf("blob as revision: %d", code)
	}
	// Raw: never active content.
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/repos/notes/raw?inline=1&path=evil.svg", nil)
	req.Header.Set("Authorization", "Bearer "+carol.token)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("svg raw headers: %v", resp.Header)
	}
	req, _ = http.NewRequest("GET", e.ts.URL+"/api/repos/notes/raw?inline=1&path=img.png", nil)
	req.Header.Set("Authorization", "Bearer "+carol.token)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("png raw headers: %v", resp.Header)
	}
	// History pages stay on the first page's revision even after a push.
	var page struct {
		Revision   RevisionID      `json:"revision"`
		Commits    []historyCommit `json:"commits"`
		NextCursor *string         `json:"nextCursor"`
	}
	carol.do("GET", "/api/repos/notes/history?limit=1", nil, &page)
	if len(page.Commits) != 1 || page.Commits[0].SHA != second || page.NextCursor == nil {
		t.Fatalf("history page 1: %+v", page)
	}
	h.commit(t, "late.txt", "late\n", "late")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "main")
	cursor := *page.NextCursor
	carol.do("GET", "/api/repos/notes/history?limit=1&cursor="+url.QueryEscape(cursor), nil, &page)
	if len(page.Commits) != 1 || page.Commits[0].SHA != first || page.NextCursor != nil || page.Revision.ID != second {
		t.Fatalf("history page 2: %+v", page)
	}
	carol.do("GET", "/api/repos/notes/history?path=src/app.go", nil, &page)
	if len(page.Commits) != 2 {
		t.Fatalf("path history: %+v", page)
	}
	var refs struct {
		Branches []branchInfo `json:"branches"`
	}
	carol.do("GET", "/api/repos/notes/refs", nil, &refs)
	if len(refs.Branches) != 1 || !refs.Branches[0].Default {
		t.Fatalf("refs: %+v", refs)
	}

	// Another workspace sees none of it.
	for _, p := range []string{"", "/tree", "/blob?path=README.md", "/history", "/refs", "/raw?path=README.md"} {
		if code, body := outsider.raw("GET", "/api/repos/notes"+p, nil); code != 404 || body["reason"] != "repo_not_found" {
			t.Fatalf("outsider %s: %d %v", p, code, body)
		}
	}

	// A GitHub mirror is browsable by a GitHub-permitted member but read-only here.
	_, alice := e.person("user_alice", orgAcme, "alice")
	var d repoDetail
	if code := alice.do("GET", "/api/repos/app", nil, &d); code != 200 || !d.ReadOnly || d.Clone.HTTP != nil || d.GitHubURL == "" {
		t.Fatalf("mirror detail: %d %+v", code, d)
	}
	alice.do("POST", "/api/repos/app/fetch", nil, nil)
	blob = nil
	if code := alice.do("GET", "/api/repos/app/blob?revision=feat&path=a.go", nil, &blob); code != 200 || !strings.Contains(blob["text"].(string), "secret") {
		t.Fatalf("mirror blob: %d %v", code, blob)
	}
	if code, body := alice.raw("POST", "/api/repos/app/branches", map[string]any{"name": "x", "revision": "main"}); code != 409 || body["reason"] != "read_only_mirror" {
		t.Fatalf("branch on a mirror: %d %v", code, body)
	}
	if out, err := gitAuth(t, h.work, alice.token, "ls-remote", fmt.Sprintf("%s/git/%d.git", e.ts.URL, e.acme.ID)); err == nil {
		t.Fatalf("Git HTTP served a GitHub mirror: %s", out)
	}
	var branches []string
	if code := alice.do("GET", "/api/repos/app/branches", nil, &branches); code != 200 || len(branches) == 0 {
		t.Fatalf("legacy branches endpoint: %d %v", code, branches)
	}
}

// Revocation and tenant binding: a token from another workspace, a revoked token, an
// ended membership and a write whose credentials were revoked during the upload all fail
// closed; dumb HTTP and other paths don't exist.
func TestGitHTTPRevocationAndSurface(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	repo := mustRepo(t, e, "notes")
	for _, p := range []string{"/HEAD", "/objects/info/packs", "/info/refs", "/info/refs?service=git-upload-archive", "/config", "/git-upload-archive"} {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/git/%d.git%s", e.ts.URL, repo.ID, p), nil)
		req.SetBasicAuth("x", carol.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
	// Cookies alone don't authenticate Git.
	b, _ := e.person("user_cookie", orgAcme, "")
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/git/%d.git/info/refs?service=git-upload-pack", e.ts.URL, repo.ID), nil)
	resp, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("cookie-only Git request: %d", resp.StatusCode)
	}

	// Revalidation inside the write transaction: credentials revoked after the
	// request was authenticated (a long upload) refuse the ref update.
	id, err := e.srv.Auth.AuthenticateToken(context.Background(), carol.token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithIdentity(context.Background(), id)
	m, _ := e.srv.mirror(repo)
	main := refOf(t, e, "notes", "main")
	var tid int64
	e.srv.DB.QueryRow(`SELECT id FROM api_tokens WHERE hash=?`, id.TokenHash).Scan(&tid)
	e.srv.DB.Exec(`DELETE FROM api_tokens WHERE id=?`, tid)
	_, err = e.srv.applyRefChanges(ctx, repo, m, nil, []gitx.RefUpdate{{Ref: "refs/heads/late", Old: gitx.NullOID, New: main}}, refWrite{Source: "push", Atomic: true})
	if !isHTTP(err, 401) || refOf(t, e, "notes", "late") != gitx.NullOID {
		t.Fatalf("write after token revocation: %v", err)
	}
	if out, err := gitAuth(t, h.clone, carol.token, "fetch", "-q", "origin"); err == nil {
		t.Fatalf("fetch with a revoked token: %s", out)
	}

	// Membership ended: a fresh token stops working for Git too.
	_, carol2 := e.personAs("user_carol", orgAcme, "member", "")
	mustGit(t, h.clone, carol2.token, "fetch", "-q", "origin")
	e.wo.SetMembership("user_carol", orgAcme, "inactive", "member")
	if code := e.webhook(e.wo.LastEvent(), time.Now(), e.wo.WebhookSecret); code != 200 {
		t.Fatalf("webhook: %d", code)
	}
	if out, err := gitAuth(t, h.clone, carol2.token, "fetch", "-q", "origin"); err == nil {
		t.Fatalf("fetch after membership ended: %s", out)
	}
}

// Under requireResolvedThreads, a thread whose root its author deleted (with no remaining
// replies) is no longer a thread and doesn't block; a deleted root that still has replies
// stays a discussion until resolved.
func TestResolvedThreadsIgnoreDeletedThreads(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "write"}, nil)
	carol.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "main", "requiredApprovals": 1, "requireResolvedThreads": true}, nil)
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feat")
	head := h.commit(t, "src/app.go", "package app\n\nfunc App() int { return 2 }\n", "feature")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	var pr PR
	carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "F", "headRef": "feat"}, &pr)
	prPath := fmt.Sprintf("/api/prs/%d", pr.ID)
	var lone, root Comment
	dan.do("POST", prPath+"/comments", map[string]any{"body": "oops", "filePath": "src/app.go", "line": 3, "side": "RIGHT"}, &lone)
	dan.do("POST", prPath+"/comments", map[string]any{"body": "real question", "filePath": "src/app.go", "line": 3, "side": "RIGHT"}, &root)
	carol.do("POST", prPath+"/comments", map[string]any{"body": "answer", "parentId": root.ID}, nil)
	dan.do("POST", prPath+"/reviews", map[string]any{"event": "APPROVE"}, nil)
	status := func() Status {
		var st Status
		carol.do("GET", prPath+"/status", nil, &st)
		return st
	}
	if st := status(); st.Native.UnresolvedThreads != 2 || st.CanMerge {
		t.Fatalf("two open threads: %+v", st.Native)
	}
	if code := dan.do("DELETE", fmt.Sprintf("/api/comments/%d", lone.ID), nil, nil); code != 204 {
		t.Fatalf("delete own thread: %d", code)
	}
	if code := dan.do("DELETE", fmt.Sprintf("/api/comments/%d", root.ID), nil, nil); code != 204 {
		t.Fatalf("delete answered root: %d", code)
	}
	if st := status(); st.Native.UnresolvedThreads != 1 || st.CanMerge || st.Unresolved != 1 {
		t.Fatalf("after deletions: %+v unresolved %d", st.Native, st.Unresolved)
	}
	if code := carol.do("PATCH", fmt.Sprintf("/api/comments/%d", root.ID), map[string]any{"resolved": true}, nil); code != 204 && code != 200 {
		t.Fatalf("resolve the answered thread: %d", code)
	}
	if st := status(); st.Native.UnresolvedThreads != 0 || !st.CanMerge {
		t.Fatalf("after resolving: %+v", st.Native)
	}
	if code := carol.do("POST", prPath+"/merge", map[string]any{"expectedHeadSha": head}, nil); code != 200 {
		t.Fatalf("merge: %d", code)
	}
}
