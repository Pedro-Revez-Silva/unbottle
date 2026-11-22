package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

type workspaceRepo struct {
	*hosted
	dan, outsider client
	main, secret  string
	secretBlob    string
	missingCommit string
}

func storeOf(t *testing.T, e *wenv, repo string) string {
	t.Helper()
	var name string
	if err := e.srv.DB.QueryRow(`SELECT published_store FROM repos WHERE name=?`, repo).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name == "" {
		return ""
	}
	return filepath.Join(e.srv.MirrorRoot, name+".git")
}

func (w *workspaceRepo) store(t *testing.T) string { return storeOf(t, w.e, "notes") }

func newWorkspaceRepo(t *testing.T) (*wenv, *workspaceRepo) {
	t.Helper()
	e := newWorkOSEnv(t)
	e.srv.RepoVisibility = true
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	_, outsider := e.person("user_out", orgBeta, "")
	h := newHosted(t, e, carol, "notes")
	w := &workspaceRepo{hosted: h, dan: dan, outsider: outsider, missingCommit: strings.Repeat("ab", 20)}
	w.main = mustGit(t, h.clone, "", "rev-parse", "HEAD")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "secret")
	w.secret = h.commit(t, "secret.txt", "classified\n", "secret work")
	w.secretBlob = mustGit(t, h.clone, "", "rev-parse", w.secret+":secret.txt")
	mustGit(t, h.clone, "", "tag", "v-secret")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "secret", "v-secret")
	mustGit(t, h.clone, "", "checkout", "-q", "main")
	if code := carol.do("POST", "/api/repos/notes/protections", map[string]any{"pattern": "secret", "requirePullRequest": false, "allowForcePush": true, "allowDeletion": true}, nil); code != 201 {
		t.Fatalf("protect secret: %d", code)
	}
	if code, body := carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "workspace", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes readable by the workspace: %d %v", code, body)
	}
	return e, w
}

func (c client) send(method, path string, in any) (int, string) {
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
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func sameAsMissing(t *testing.T, c client, method, pathFormat string, in any, hidden, missing string) {
	t.Helper()
	hc, hb := c.send(method, fmt.Sprintf(pathFormat, hidden), in)
	mc, mb := c.send(method, fmt.Sprintf(pathFormat, missing), in)
	if hc != 404 || hc != mc || strings.ReplaceAll(hb, hidden, "<name>") != strings.ReplaceAll(mb, missing, "<name>") {
		t.Errorf("%s %s: hidden %q answers %d %s; missing %q answers %d %s", method, pathFormat, hidden, hc, hb, missing, mc, mb)
	}
}

func jsonEqual(t *testing.T, label, got string, want any) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%s: %v: %s", label, err, got)
	}
	b, _ := json.Marshal(want)
	json.Unmarshal(b, &w)
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\n got %s\nwant %s", label, got, b)
	}
}

func mcpTool(t *testing.T, e *wenv, c client, tool string, args map[string]any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	req, _ := http.NewRequest("POST", e.ts.URL+"/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	text := string(raw)
	if i := strings.Index(text, "data: "); i >= 0 {
		text = strings.TrimSpace(strings.SplitN(text[i+len("data: "):], "\n", 2)[0])
	}
	var out struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("MCP %s: %v: %s", tool, err, raw)
	}
	return out.Result
}

func mcpText(r map[string]any) string {
	b, _ := json.Marshal(r["content"])
	return string(b)
}

func publishedDetail(e *wenv, w *workspaceRepo, head string) map[string]any {
	clone := w.url
	return map[string]any{"id": w.detail.ID, "name": "notes", "description": "", "visibility": "workspace", "view": "published",
		"backend": "git", "defaultBranch": "main", "head": map[string]any{"backend": "git", "id": head}, "empty": false,
		"clone": map[string]any{"http": clone, "enabled": true}}
}

func storeRefs(t *testing.T, dir string) []string {
	t.Helper()
	out := strings.TrimSpace(run(t, dir, "git", "for-each-ref", "--format=%(refname) %(objectname)"))
	if out == "" {
		return nil
	}
	refs := strings.Split(out, "\n")
	sort.Strings(refs)
	return refs
}

func TestPublishedViewSurfaceMatrix(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol

	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Secret plan", "baseRef": "main", "headRef": "secret"}, &pr); code != 201 {
		t.Fatalf("PR: %d", code)
	}
	var cm Comment
	carol.do("POST", fmt.Sprintf("/api/prs/%d/comments", pr.ID), map[string]any{"body": "secret discussion"}, &cm)
	if code := uploadImage(t, carol, pr.ID, "shot.png", pngBytes, "image/png"); code != 201 {
		t.Fatalf("upload: %d", code)
	}
	var mid int64
	e.srv.DB.QueryRow(`SELECT id FROM media WHERE pr_id=?`, pr.ID).Scan(&mid)

	code, body := dan.send("GET", "/api/repos", nil)
	if code != 200 {
		t.Fatalf("list: %d %s", code, body)
	}
	jsonEqual(t, "repository list", body, []any{map[string]any{"id": w.detail.ID, "name": "notes", "description": "", "visibility": "workspace", "view": "published",
		"defaultBranch": "main", "clone": map[string]any{"http": w.url, "enabled": true}}})
	code, body = dan.send("GET", "/api/repos/notes", nil)
	if code != 200 {
		t.Fatalf("detail: %d %s", code, body)
	}
	jsonEqual(t, "repository detail", body, publishedDetail(e, w, w.main))

	var full map[string]any
	carol.do("GET", "/api/repos/notes", nil, &full)
	if full["view"] != "full" || full["visibility"] != "workspace" || full["canAdmin"] != true {
		t.Fatalf("full view detail: %+v", full)
	}

	mainDate := run(t, w.store(t), "git", "log", "-1", "--format=%cI", "main")
	code, body = dan.send("GET", "/api/repos/notes/refs", nil)
	jsonEqual(t, "published refs", body, map[string]any{"defaultBranch": "main", "head": map[string]any{"backend": "git", "id": w.main}, "tags": []any{}, "truncated": false,
		"branches": []any{map[string]any{"name": "main", "ref": "refs/heads/main", "revision": map[string]any{"backend": "git", "id": w.main}, "default": true, "published": true, "updatedAt": mainDate}}})
	if code != 200 {
		t.Fatalf("refs: %d", code)
	}
	var fullRefs struct {
		Branches []map[string]any `json:"branches"`
	}
	carol.do("GET", "/api/repos/notes/refs", nil, &fullRefs)
	published := map[string]any{}
	for _, b := range fullRefs.Branches {
		published[b["name"].(string)] = b["published"]
	}
	if !reflect.DeepEqual(published, map[string]any{"main": true, "secret": false}) {
		t.Fatalf("full view branch publication: %v", published)
	}
	if code, body = dan.send("GET", "/api/repos/notes/branches", nil); code != 200 || body != `["main"]`+"\n" {
		t.Fatalf("legacy branches: %d %q", code, body)
	}
	code, body = dan.send("GET", "/api/repos/notes/resolve?revision=main", nil)
	jsonEqual(t, "resolve", body, map[string]any{"revision": map[string]any{"backend": "git", "id": w.main}, "ref": "refs/heads/main", "kind": "branch"})
	code, body = dan.send("GET", "/api/repos/notes/blob?path=README.md", nil)
	if code != 200 || !strings.Contains(body, `"text":"# notes\n"`) {
		t.Fatalf("blob: %d %s", code, body)
	}
	if code, ct, raw := dan.get("/api/repos/notes/raw?path=README.md"); code != 200 || ct != "application/octet-stream" || raw != "# notes\n" {
		t.Fatalf("raw: %d %s %q", code, ct, raw)
	}
	var tree struct {
		Entries []treeEntryOut `json:"entries"`
	}
	if code := dan.do("GET", "/api/repos/notes/tree?revision="+w.main, nil, &tree); code != 200 || len(tree.Entries) != 2 {
		t.Fatalf("tree at a published commit: %d %+v", code, tree)
	}
	var hist struct {
		Commits []historyCommit `json:"commits"`
	}
	if code := dan.do("GET", "/api/repos/notes/history", nil, &hist); code != 200 || len(hist.Commits) != 1 || hist.Commits[0].SHA != w.main {
		t.Fatalf("history: %d %+v", code, hist)
	}

	for _, p := range []string{
		"/api/repos/notes/tree?revision=%s", "/api/repos/notes/blob?path=README.md&revision=%s", "/api/repos/notes/raw?path=README.md&revision=%s",
		"/api/repos/notes/history?revision=%s", "/api/repos/notes/resolve?revision=%s",
	} {
		sameAsMissing(t, dan, "GET", p, nil, "secret", "nosuch")
		sameAsMissing(t, dan, "GET", p, nil, w.secret, w.missingCommit)
	}
	hc, hb := dan.send("GET", "/api/repos/notes/history?cursor="+encodeCursor(w.secret, 0), nil)
	mc, mb := dan.send("GET", "/api/repos/notes/history?cursor="+encodeCursor(w.missingCommit, 0), nil)
	if hc != 404 || hc != mc || strings.ReplaceAll(hb, w.secret, "<x>") != strings.ReplaceAll(mb, w.missingCommit, "<x>") {
		t.Errorf("history cursor at a private commit: %d %s vs %d %s", hc, hb, mc, mb)
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/blob?revision=main&path=%s", nil, "secret.txt", "nosuch.txt")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "v-secret", "nosuch")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "refs/tags/v-secret", "refs/tags/nosuch")

	repoRoutes := []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/repos/%s/access", nil},
		{"GET", "/api/repos/%s/protections", nil},
		{"GET", "/api/repos/%s/lab", nil},
		{"PATCH", "/api/repos/%s", map[string]any{"description": "x"}},
		{"POST", "/api/repos/%s/branches", map[string]any{"name": "x", "revision": "main"}},
		{"DELETE", "/api/repos/%s/branches/secret?expectedRevision=" + w.secret, nil},
		{"POST", "/api/repos/%s/published-branches", map[string]any{"name": "secret", "expectedRevision": w.secret}},
		{"POST", "/api/repos/%s/protections", map[string]any{"pattern": "main"}},
		{"PUT", "/api/repos/%s/protections/1", map[string]any{"pattern": "main"}},
		{"DELETE", "/api/repos/%s/protections/1", nil},
		{"POST", "/api/repos/%s/bundle", nil},
		{"PUT", fmt.Sprintf("/api/repos/%%s/access/grants/%d", e.uid("user_dan")), map[string]any{"permission": "admin"}},
		{"DELETE", fmt.Sprintf("/api/repos/%%s/access/grants/%d", e.uid("user_carol")), nil},
		{"PUT", "/api/repos/%s/access/authority", map[string]any{"authority": "github", "confirm": "notes"}},
		{"PUT", "/api/repos/%s/access/transport", map[string]any{"transport": "bot", "confirm": "notes"}},
		{"PUT", "/api/repos/%s/access/visibility", map[string]any{"visibility": "private", "confirm": "notes"}},
		{"POST", "/api/repos/%s/fetch", nil},
		{"POST", "/api/repos/%s/import", nil},
		{"POST", "/api/repos/%s/media", nil},
	}
	for _, rt := range repoRoutes {
		sameAsMissing(t, dan, rt.method, rt.path, rt.body, "notes", "nope")
	}
	if code, _ := dan.send("POST", "/api/prs", map[string]any{"repo": "notes", "title": "x", "baseRef": "main", "headRef": "secret"}); code != 404 {
		t.Errorf("PR from the published view: %d", code)
	}

	prRoutes := []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/prs/%s", nil}, {"GET", "/api/prs/%s/diff", nil}, {"GET", "/api/prs/%s/hunks", nil},
		{"GET", "/api/prs/%s/context?file=secret.txt", nil}, {"GET", "/api/prs/%s/walkthrough", nil},
		{"GET", "/api/prs/%s/walkthrough/proposals", nil}, {"GET", "/api/prs/%s/comments", nil}, {"GET", "/api/prs/%s/reviews", nil},
		{"GET", "/api/prs/%s/status", nil}, {"GET", "/api/prs/%s/sync", nil}, {"GET", "/api/prs/%s/media", nil},
		{"GET", "/api/prs/%s/media/search?q=x", nil}, {"GET", "/api/prs/%s/candidates", nil}, {"GET", "/api/prs/%s/stack", nil},
		{"GET", "/api/prs/%s/agent-context", nil},
		{"POST", "/api/prs/%s/comments", map[string]any{"body": "x"}}, {"POST", "/api/prs/%s/reviews", map[string]any{"event": "COMMENT", "body": "x"}},
		{"PATCH", "/api/prs/%s", map[string]any{"title": "x"}}, {"POST", "/api/prs/%s/merge", map[string]any{"method": "merge"}},
		{"PUT", "/api/prs/%s/viewed", map[string]any{"hunks": []string{"h"}, "viewed": true}}, {"POST", "/api/prs/%s/reviewed", nil},
		{"POST", "/api/prs/%s/refresh", nil},
	}
	for _, rt := range prRoutes {
		sameAsMissing(t, dan, rt.method, rt.path, rt.body, fmt.Sprint(pr.ID), "987654")
	}
	for _, rt := range []struct {
		method, path string
		body         any
	}{
		{"PATCH", fmt.Sprintf("/api/comments/%d", cm.ID), map[string]any{"body": "x"}},
		{"DELETE", fmt.Sprintf("/api/comments/%d", cm.ID), nil},
		{"GET", fmt.Sprintf("/api/media/%d/transcript", mid), nil},
		{"GET", fmt.Sprintf("/media/%d/file", mid), nil},
		{"DELETE", fmt.Sprintf("/api/media/%d", mid), nil},
	} {
		dc, db := dan.send(rt.method, rt.path, rt.body)
		oc, ob := w.outsider.send(rt.method, rt.path, rt.body)
		if dc != 404 || dc != oc || db != ob {
			t.Errorf("%s %s: member %d %s; another workspace %d %s", rt.method, rt.path, dc, db, oc, ob)
		}
	}

	var prs []PR
	if code := dan.do("GET", "/api/prs?state=all", nil, &prs); code != 200 || len(prs) != 0 {
		t.Errorf("PR list: %d %+v", code, prs)
	}
	if code, body := dan.send("GET", "/api/inbox", nil); code != 200 || strings.Contains(body, "Secret plan") || strings.Contains(body, "secret") {
		t.Errorf("inbox: %d %s", code, body)
	}

	mcpRead := map[string]struct {
		tool, rest string
		args       map[string]any
	}{
		"detail":  {"get_repo", "/api/repos/notes", map[string]any{"repo": "notes"}},
		"refs":    {"list_repo_refs", "/api/repos/notes/refs", map[string]any{"repo": "notes"}},
		"tree":    {"list_repo_tree", "/api/repos/notes/tree", map[string]any{"repo": "notes"}},
		"file":    {"read_repo_file", "/api/repos/notes/blob?path=README.md", map[string]any{"repo": "notes", "path": "README.md"}},
		"history": {"repo_history", "/api/repos/notes/history", map[string]any{"repo": "notes"}},
	}
	for label, c := range mcpRead {
		res := mcpTool(t, e, dan, c.tool, c.args)
		_, rest := dan.send("GET", c.rest, nil)
		var want any
		json.Unmarshal([]byte(rest), &want)
		if res["isError"] == true || !reflect.DeepEqual(res["structuredContent"], want) {
			t.Errorf("MCP %s: %v, REST %s", label, res, rest)
		}
	}
	for _, tool := range []string{"list_repo_tree", "read_repo_file", "repo_history"} {
		for _, rev := range [][2]string{{"secret", "nosuch"}, {w.secret, w.missingCommit}} {
			hidden := mcpTool(t, e, dan, tool, map[string]any{"repo": "notes", "path": "secret.txt", "revision": rev[0]})
			missing := mcpTool(t, e, dan, tool, map[string]any{"repo": "notes", "path": "secret.txt", "revision": rev[1]})
			if hidden["isError"] != true || strings.ReplaceAll(mcpText(hidden), rev[0], "<x>") != strings.ReplaceAll(mcpText(missing), rev[1], "<x>") {
				t.Errorf("MCP %s at %s: %v vs %v", tool, rev[0], hidden, missing)
			}
		}
	}
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"get_pr_context", map[string]any{"pr": pr.ID}}, {"list_comments", map[string]any{"pr": pr.ID}},
		{"add_comment", map[string]any{"pr": pr.ID, "body": "x"}}, {"get_sync_status", map[string]any{"pr": pr.ID}},
	} {
		if res := mcpTool(t, e, dan, call.tool, call.args); res["isError"] != true || strings.Contains(mcpText(res), "secret") {
			t.Errorf("MCP %s: %v", call.tool, res)
		}
	}
	if res := mcpTool(t, e, dan, "list_prs", map[string]any{"state": "all"}); strings.Contains(mcpText(res), "Secret plan") {
		t.Errorf("MCP list_prs: %v", res)
	}
}

func TestPublishedViewOverGit(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan := w.dan
	work := t.TempDir()

	if out := mustGit(t, work, dan.token, "ls-remote", w.url); out != w.main+"\tHEAD\n"+w.main+"\trefs/heads/main" {
		t.Fatalf("ls-remote: %q", out)
	}
	mustGit(t, work, dan.token, "clone", "-q", w.url, "d")
	d := filepath.Join(work, "d")
	if refs := mustGit(t, d, "", "for-each-ref", "--format=%(refname)", "refs/remotes/"); refs != "refs/remotes/origin/HEAD\nrefs/remotes/origin/main" {
		t.Fatalf("cloned refs: %q", refs)
	}
	if _, err := gitAuth(t, d, "", "cat-file", "-e", w.secret); err == nil {
		t.Fatal("the clone contains the private commit")
	}
	hidden, herr := gitAuth(t, d, dan.token, "fetch", "-q", "origin", w.secret)
	missing, merr := gitAuth(t, d, dan.token, "fetch", "-q", "origin", w.missingCommit)
	if herr == nil || merr == nil || strings.ReplaceAll(hidden, w.secret, "<sha>") != strings.ReplaceAll(missing, w.missingCommit, "<sha>") {
		t.Fatalf("fetch by ID: %v %q vs %v %q", herr, hidden, merr, missing)
	}
	mustGit(t, d, "", "checkout", "-q", "-b", "mine")
	writeFile(t, d, "x.txt", "x\n")
	mustGit(t, d, "", "add", "-A")
	mustGit(t, d, "", "commit", "-qm", "dan")
	for _, target := range [][2]string{{"secret", "nosuch"}, {"main", "nosuch"}} {
		hidden, herr := gitAuth(t, d, dan.token, "push", "origin", "HEAD:refs/heads/"+target[0])
		missing, merr := gitAuth(t, d, dan.token, "push", "origin", "HEAD:refs/heads/"+target[1])
		if herr == nil || merr == nil || strings.ReplaceAll(hidden, target[0], "<b>") != strings.ReplaceAll(missing, target[1], "<b>") || !strings.Contains(hidden, "403") {
			t.Fatalf("push to %s: %v %q vs %v %q", target[0], herr, hidden, merr, missing)
		}
	}
	gitPost := func(service string, body string) (int, string) {
		req, _ := http.NewRequest("POST", w.url+"/"+service, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+dan.token)
		req.Header.Set("Content-Type", "application/x-"+service+"-request")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	cmd := func(ref string) string {
		line := fmt.Sprintf("%s %s %s\x00report-status\n", w.secret, w.main, ref)
		return fmt.Sprintf("%04x%s0000", len(line)+4, line)
	}
	hc, hb := gitPost("git-receive-pack", cmd("refs/heads/secret"))
	mc, mb := gitPost("git-receive-pack", cmd("refs/heads/nosuch"))
	if hc != 403 || hc != mc || hb != mb || hb != "you need write access to push to notes\n" {
		t.Fatalf("receive-pack: %d %q vs %d %q", hc, hb, mc, mb)
	}
	req, _ := http.NewRequest("GET", w.url+"/info/refs?service=git-receive-pack", nil)
	req.Header.Set("Authorization", "Bearer "+dan.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	adv, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 || string(adv) != "you need write access to push to notes\n" {
		t.Fatalf("receive-pack advertisement: %d %q", resp.StatusCode, adv)
	}
	if got := refOf(t, e, "notes", "secret"); got != w.secret {
		t.Fatalf("secret moved to %s", got)
	}

	if _, err := gitAuth(t, w.store(t), "", "cat-file", "-e", w.secret); err == nil {
		t.Fatal("the published store holds the private commit")
	}
	if _, err := gitAuth(t, w.store(t), "", "cat-file", "-e", w.secretBlob); err == nil {
		t.Fatal("the published store holds the private file")
	}
	if _, err := os.Stat(filepath.Join(w.store(t), "objects", "info", "alternates")); err == nil {
		t.Fatal("the published store borrows objects from another store")
	}
	if refs := storeRefs(t, w.store(t)); !reflect.DeepEqual(refs, []string{"refs/heads/main " + w.main}) {
		t.Fatalf("published store refs: %v", refs)
	}
	if head := run(t, w.store(t), "git", "symbolic-ref", "HEAD"); head != "refs/heads/main" {
		t.Fatalf("published store HEAD: %s", head)
	}
}

func (w *workspaceRepo) publish(name, sha string) (int, map[string]any) {
	return w.carol.raw("POST", "/api/repos/notes/published-branches", map[string]any{"name": name, "expectedRevision": sha})
}

func (w *workspaceRepo) readsAt(t *testing.T, branch, path, want string) {
	t.Helper()
	var blob map[string]any
	if code := w.dan.do("GET", "/api/repos/notes/blob?revision="+url.QueryEscape(branch)+"&path="+path, nil, &blob); code != 200 || blob["text"] != want {
		t.Fatalf("published %s:%s for dan: %d %v (want %q)", branch, path, code, blob, want)
	}
}

func fullRefs(t *testing.T, c client) (map[string]map[string]any, []any) {
	t.Helper()
	var out struct {
		Branches               []map[string]any `json:"branches"`
		PublishedWithoutBranch []any            `json:"publishedWithoutBranch"`
	}
	if code := c.do("GET", "/api/repos/notes/refs", nil, &out); code != 200 {
		t.Fatalf("full refs: %d", code)
	}
	byName := map[string]map[string]any{}
	for _, b := range out.Branches {
		byName[b["name"].(string)] = b
	}
	return byName, out.PublishedWithoutBranch
}

func publicationOf(sha string, moved bool, by int64, at any) map[string]any {
	return map[string]any{"revision": map[string]any{"backend": "git", "id": sha}, "moved": moved, "publishedBy": float64(by), "publishedAt": at}
}

func unavailable(t *testing.T, c client, path string) {
	t.Helper()
	code, body := c.raw("GET", path, nil)
	if code != 503 || body["reason"] != "published_view_unavailable" {
		t.Fatalf("GET %s while the published copy can't be served: %d %v", path, code, body)
	}
}

func TestPublishingIsAnExplicitSnapshot(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol
	_, reader := e.person("user_rita", orgAcme, "")
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_rita")), map[string]string{"permission": "read"}, nil)
	carolID := e.uid("user_carol")

	if code, body := w.publish("secret", w.main); code != 409 || body["reason"] != "stale_ref" || body["actual"] != w.secret {
		t.Fatalf("publishing an unseen commit: %d %v", code, body)
	}
	if code, _ := reader.raw("POST", "/api/repos/notes/published-branches", map[string]any{"name": "secret", "expectedRevision": w.secret}); code != 403 {
		t.Fatalf("a reader published: %d", code)
	}
	if code, body := w.publish("nosuch", w.secret); code != 404 || body["reason"] != "revision_not_found" {
		t.Fatalf("publishing a missing branch: %d %v", code, body)
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/blob?path=secret.txt&revision=%s", nil, "secret", "nosuch")
	first := w.store(t)
	audits := audited(t, e.srv, "branch.published")
	code, body := w.publish("secret", w.secret)
	if code != 201 || body["name"] != "secret" || body["ref"] != "refs/heads/secret" || body["published"] != true || body["publishedBy"] != float64(carolID) || body["publishedAt"] == "" ||
		!reflect.DeepEqual(body["revision"], map[string]any{"backend": "git", "id": w.secret}) {
		t.Fatalf("publish: %d %v", code, body)
	}
	if audited(t, e.srv, "branch.published") != audits+1 {
		t.Fatal("publishing not audited")
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("the superseded snapshot was kept: %v", err)
	}
	second := w.store(t)
	if refs := storeRefs(t, second); !reflect.DeepEqual(refs, []string{"refs/heads/main " + w.main, "refs/heads/secret " + w.secret}) {
		t.Fatalf("snapshot: %v", refs)
	}
	if code, again := w.publish("secret", w.secret); code != 200 || !reflect.DeepEqual(again, body) || w.store(t) != second {
		t.Fatalf("publishing the same commit again: %d %v", code, again)
	}
	w.readsAt(t, "secret", "secret.txt", "classified\n")

	mustGit(t, w.clone, "", "checkout", "-q", "secret")
	moved := w.commit(t, "secret.txt", "declassified\n", "second")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "secret")
	w.readsAt(t, "secret", "secret.txt", "classified\n")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, moved, w.missingCommit)
	branches, _ := fullRefs(t, carol)
	at := body["publishedAt"]
	if !reflect.DeepEqual(branches["secret"]["publication"], publicationOf(w.secret, true, carolID, at)) || branches["main"]["publication"] == nil || branches["secret"]["published"] != true {
		t.Fatalf("full view after a push: %v", branches["secret"])
	}
	code, body = w.publish("secret", moved)
	if code != 200 || !reflect.DeepEqual(body["revision"], map[string]any{"backend": "git", "id": moved}) {
		t.Fatalf("publishing the branch again: %d %v", code, body)
	}
	w.readsAt(t, "secret", "secret.txt", "declassified\n")

	mustGit(t, w.clone, "", "reset", "-q", "--hard", w.secret)
	rewritten := w.commit(t, "secret.txt", "rewritten\n", "rewritten")
	mustGit(t, w.clone, carol.token, "push", "-q", "-f", "origin", "secret")
	bundled := w.commit(t, "secret.txt", "bundled\n", "bundled")
	bundle := filepath.Join(w.work, "secret.bundle")
	mustGit(t, w.clone, "", "bundle", "create", "-q", bundle, rewritten+"..secret")
	f, _ := os.Open(bundle)
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/repos/notes/bundle?force=1", f)
	req.Header.Set("Authorization", "Bearer "+carol.token)
	resp, err := http.DefaultClient.Do(req)
	f.Close()
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("bundle: %v %v", err, resp)
	}
	resp.Body.Close()
	if refOf(t, e, "notes", "secret") != bundled {
		t.Fatal("the bundle did not move secret")
	}
	w.readsAt(t, "secret", "secret.txt", "declassified\n")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, rewritten, w.missingCommit)

	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "--delete", "secret")
	w.readsAt(t, "secret", "secret.txt", "declassified\n")
	branches, orphans := fullRefs(t, carol)
	if _, listed := branches["secret"]; listed || !reflect.DeepEqual(orphans, []any{map[string]any{"name": "secret", "ref": "refs/heads/secret",
		"publication": publicationOf(moved, true, carolID, body["publishedAt"])}}) {
		t.Fatalf("a publication whose branch is gone: %v %v", branches, orphans)
	}
	if code := carol.do("POST", "/api/repos/notes/branches", map[string]any{"name": "secret", "revision": w.main}, nil); code != 201 {
		t.Fatalf("recreate: %d", code)
	}
	w.readsAt(t, "secret", "secret.txt", "declassified\n")

	if code, _ := reader.raw("DELETE", "/api/repos/notes/published-branches/secret", nil); code != 403 {
		t.Fatalf("a reader withdrew: %d", code)
	}
	withdrawn := audited(t, e.srv, "branch.withdrawn")
	if code, body := carol.raw("DELETE", "/api/repos/notes/published-branches/secret", nil); code != 204 {
		t.Fatalf("withdraw: %d %v", code, body)
	}
	if audited(t, e.srv, "branch.withdrawn") != withdrawn+1 {
		t.Fatal("withdrawal not audited")
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "secret", "nosuch")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, moved, w.missingCommit)
	if refs := storeRefs(t, w.store(t)); !reflect.DeepEqual(refs, []string{"refs/heads/main " + w.main}) {
		t.Fatalf("snapshot after withdrawal: %v", refs)
	}
	if code, body := carol.raw("DELETE", "/api/repos/notes/published-branches/secret", nil); code != 404 || body["reason"] != "not_published" {
		t.Fatalf("withdrawing twice: %d %v", code, body)
	}

	carol.do("POST", "/api/repos/notes/branches", map[string]any{"name": "team/feature", "revision": w.main}, nil)
	if code, _ := w.publish("team/feature", w.main); code != 201 {
		t.Fatalf("publish a name with a slash: %d", code)
	}
	w.readsAt(t, "team/feature", "README.md", "# notes\n")
	if code := carol.do("DELETE", "/api/repos/notes/published-branches/team/feature", nil, nil); code != 204 {
		t.Fatalf("withdraw a name with a slash: %d", code)
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "team/feature", "team/nosuch")
}

func TestRefWritesNeverPublish(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol
	repo := mustRepo(t, e, "notes")
	full, _ := e.srv.mirror(repo)
	if code, _ := w.publish("secret", w.secret); code != 201 {
		t.Fatalf("publish secret: %d", code)
	}
	store := w.store(t)
	rows := func() string {
		var out []string
		r, _ := e.srv.DB.Query(`SELECT name, tip FROM published_branches ORDER BY name`)
		for r.Next() {
			var n, tip string
			r.Scan(&n, &tip)
			out = append(out, n+"@"+tip)
		}
		r.Close()
		return strings.Join(out, ",")
	}
	want := "main@" + w.main + ",secret@" + w.secret
	unchanged := func(label string) {
		t.Helper()
		if rows() != want || w.store(t) != store {
			t.Fatalf("%s changed the publications: %s, store %s", label, rows(), w.store(t))
		}
		if refs := storeRefs(t, store); !reflect.DeepEqual(refs, []string{"refs/heads/main " + w.main, "refs/heads/secret " + w.secret}) {
			t.Fatalf("%s changed the snapshot: %v", label, refs)
		}
		w.readsAt(t, "secret", "secret.txt", "classified\n")
	}

	if code, body := carol.raw("DELETE", "/api/repos/notes/branches/main?expectedRevision="+w.main, nil); code != 409 || body["reason"] != "default_branch" {
		t.Fatalf("deleting the default branch: %d %v", code, body)
	}
	unchanged("a refused deletion")
	id, _ := e.srv.Auth.AuthenticateToken(context.Background(), carol.token)
	out, err := e.srv.applyRefChanges(auth.WithIdentity(context.Background(), id), repo, full, nil, []gitx.RefUpdate{
		{Ref: "refs/heads/later", Old: gitx.NullOID, New: w.secret},
		{Ref: "refs/heads/main", Old: w.main, New: gitx.NullOID},
	}, refWrite{Source: "api", Atomic: true})
	if err != nil || out[0].Reason != "atomic" || out[1].Reason != "default_branch" {
		t.Fatalf("a refused atomic batch: %v %v", out, err)
	}
	out, err = e.srv.applyRefChanges(auth.WithIdentity(context.Background(), id), repo, full, nil, []gitx.RefUpdate{
		{Ref: "refs/heads/secret", Old: w.secret, New: w.main},
		{Ref: "refs/heads/secret", Old: w.secret, New: w.main},
	}, refWrite{Source: "api"})
	if err != nil || out[1].Reason != "invalid_input" {
		t.Fatalf("a duplicate ref: %v %v", out, err)
	}
	mustGit(t, w.clone, carol.token, "fetch", "-q", "origin")
	mustGit(t, w.clone, "", "checkout", "-q", "-B", "secret", refOf(t, e, "notes", "secret"))
	unchanged("refused and duplicate writes")

	next := w.commit(t, "README.md", "# notes\n\nnext\n", "next")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "HEAD:main")
	if refOf(t, e, "notes", "main") != next {
		t.Fatal("the push to main was refused")
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, next, w.missingCommit)
	unchanged("a push to a published branch")

	tip := refOf(t, e, "notes", "secret")
	if code := carol.do("DELETE", "/api/repos/notes/branches/secret?expectedRevision="+tip, nil, nil); code != 204 {
		t.Fatalf("delete secret: %d", code)
	}
	if code := carol.do("POST", "/api/repos/notes/branches", map[string]any{"name": "secret", "revision": w.secret}, nil); code != 201 {
		t.Fatalf("recreate secret at the same commit: %d", code)
	}
	mustGit(t, w.clone, carol.token, "fetch", "-q", "origin")
	mustGit(t, w.clone, "", "checkout", "-q", "-B", "secret", "origin/secret")
	later := w.commit(t, "secret.txt", "new private work\n", "after recreation")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "secret")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, later, w.missingCommit)
	unchanged("deleting and recreating a published branch at the same commit")

	if code := carol.do("PATCH", "/api/repos/notes", map[string]any{"defaultBranch": "secret"}, nil); code != 200 {
		t.Fatalf("change the default branch: %d", code)
	}
	unchanged("a default-branch change")
}

func TestNativeMergeIntoPublishedBase(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol
	merge := func(branch, file string) (PR, string) {
		t.Helper()
		mustGit(t, w.clone, carol.token, "fetch", "-q", "origin")
		mustGit(t, w.clone, "", "checkout", "-q", "-B", branch, "origin/main")
		head := w.commit(t, file, file+"\n", branch)
		mustGit(t, w.clone, carol.token, "push", "-q", "origin", branch)
		var pr PR
		if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Private " + branch, "baseRef": "main", "headRef": branch}, &pr); code != 201 {
			t.Fatalf("PR: %d", code)
		}
		if code, body := carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", pr.ID), map[string]any{"method": "squash", "expectedHeadSha": head}); code != 200 {
			t.Fatalf("untitled squash: %d %v", code, body)
		}
		return pr, head
	}
	history := func() string {
		_, body := dan.send("GET", "/api/repos/notes/history", nil)
		return body
	}
	pr, head := merge("feature", "feature.txt")
	e.srv.RepoVisibility = false
	offPR, _ := merge("while-off", "off.txt")
	e.srv.RepoVisibility = true
	merged := refOf(t, e, "notes", "main")
	if strings.Contains(history(), "Private") {
		t.Fatalf("published history shows a merge nobody published: %s", history())
	}
	w.readsAt(t, "main", "README.md", "# notes\n")
	for _, p := range []string{"feature.txt", "off.txt"} {
		if code, body := dan.raw("GET", "/api/repos/notes/blob?path="+p, nil); code != 404 || body["reason"] != "path_not_found" {
			t.Fatalf("%s before publication: %d %v", p, code, body)
		}
	}
	for _, id := range []int64{pr.ID, offPR.ID} {
		sameAsMissing(t, dan, "GET", "/api/prs/%s", nil, fmt.Sprint(id), "987654")
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "feature", "nosuch")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, head, w.missingCommit)
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, merged, w.missingCommit)

	if code, _ := w.publish("main", merged); code != 200 {
		t.Fatalf("publish main: %d", code)
	}
	w.readsAt(t, "main", "feature.txt", "feature.txt\n")
	if !strings.Contains(history(), fmt.Sprintf("Private feature (PR #%d)", pr.ID)) {
		t.Fatalf("history after publishing main: %s", history())
	}
	sameAsMissing(t, dan, "GET", "/api/prs/%s", nil, fmt.Sprint(pr.ID), "987654")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, head, w.missingCommit)
}

func publishedDirs(t *testing.T, e *wenv) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(e.srv.MirrorRoot, publishedStoresDir))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range entries {
		out = append(out, x.Name())
	}
	return out
}

func publishedBranchNames(t *testing.T, c client) []string {
	t.Helper()
	var refs struct {
		Branches []publishedBranchInfo `json:"branches"`
	}
	if code := c.do("GET", "/api/repos/notes/refs", nil, &refs); code != 200 {
		t.Fatalf("published refs: %d", code)
	}
	names := []string{}
	for _, b := range refs.Branches {
		names = append(names, b.Name)
	}
	return names
}

func TestPublishedStoresAreVerifiedBeforeServing(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol
	ctx := context.Background()
	repo := mustRepo(t, e, "notes")
	freshProcess := func() {
		e.srv.verifiedSnaps.Range(func(k, _ any) bool {
			e.srv.verifiedSnaps.Delete(k)
			return true
		})
	}
	for _, tamper := range []struct {
		label string
		args  []string
	}{
		{"a stray branch", []string{"update-ref", "refs/heads/stray", w.secret}},
		{"a stray tag", []string{"update-ref", "refs/tags/stray", w.main}},
		{"a stray symbolic ref", []string{"symbolic-ref", "refs/heads/stray", "refs/heads/main"}},
		{"HEAD on an unpublished name", []string{"symbolic-ref", "HEAD", "refs/heads/secret"}},
	} {
		store := w.store(t)
		if tamper.args[0] == "update-ref" && tamper.args[2] == w.secret {
			full, _ := e.srv.mirror(repo)
			run(t, full.Dir, "git", "push", "-q", store, w.secret+":refs/heads/stray")
		} else {
			run(t, store, append([]string{"git"}, tamper.args...)...)
		}
		freshProcess()
		if names := publishedBranchNames(t, dan); !reflect.DeepEqual(names, []string{"main"}) || w.store(t) == store {
			t.Fatalf("%s: the first read after a restart served %v from %s", tamper.label, names, w.store(t))
		}
		if refs := storeRefs(t, w.store(t)); !reflect.DeepEqual(refs, []string{"refs/heads/main " + w.main}) {
			t.Fatalf("%s: rebuilt store: %v", tamper.label, refs)
		}
		if _, err := os.Stat(store); !os.IsNotExist(err) {
			t.Fatalf("%s: the tampered store was kept: %v", tamper.label, err)
		}
	}

	store := w.store(t)
	run(t, store, "git", "update-ref", "refs/heads/stray", w.main)
	packs, _ := filepath.Glob(filepath.Join(store, "objects", "pack", "*"))
	for _, p := range packs {
		os.Remove(p)
	}
	freshProcess()
	fullDir := filepath.Join(e.srv.MirrorRoot, repo.Mirror+".git")
	os.Rename(fullDir, fullDir+".aside")
	started, stop := context.WithCancel(ctx)
	e.srv.StartSync(started, 0)
	stop()
	e.srv.WaitSync()
	for _, p := range []string{"/api/repos/notes", "/api/repos/notes/refs", "/api/repos/notes/tree", "/api/repos/notes/blob?path=README.md"} {
		unavailable(t, dan, p)
	}
	if out, err := gitAuth(t, t.TempDir(), dan.token, "ls-remote", w.url); err == nil || !strings.Contains(out, "503") {
		t.Fatalf("Git while the published copy can't be served: %v %q", err, out)
	}
	os.Rename(fullDir+".aside", fullDir)
	if names := publishedBranchNames(t, dan); !reflect.DeepEqual(names, []string{"main"}) || w.store(t) == store {
		t.Fatalf("after the full store returned: %v", names)
	}

	published := filepath.Join(e.srv.MirrorRoot, publishedStoresDir)
	os.MkdirAll(filepath.Join(published, "orphan.git"), 0o755)
	os.WriteFile(filepath.Join(published, "junk"), []byte("x"), 0o644)
	start := func() {
		started, stop := context.WithCancel(ctx)
		e.srv.StartSync(started, 0)
		stop()
		e.srv.WaitSync()
	}
	e.srv.RepoVisibility = false
	start()
	if _, err := os.Stat(filepath.Join(published, "orphan.git")); err != nil {
		t.Fatalf("start with the setting off removed a store: %v", err)
	}
	sameAsMissing(t, dan, "GET", "/api/repos/%s/refs", nil, "notes", "nope")
	changeStore := filepath.Join(e.srv.MirrorRoot, changeStoreDir, "kept.git")
	os.MkdirAll(changeStore, 0o755)
	os.WriteFile(filepath.Join(changeStore, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	e.srv.RepoVisibility = true
	start()
	if _, err := os.Stat(filepath.Join(changeStore, "HEAD")); err != nil {
		t.Fatalf("the start-up sweep touched a change store: %v", err)
	}
	if dirs := publishedDirs(t, e); !reflect.DeepEqual(dirs, []string{filepath.Base(w.store(t))}) {
		t.Fatalf("published stores after start: %v", dirs)
	}

	full, _ := e.srv.mirror(repo)
	next := w.commit(t, "README.md", "# notes\n\nnext\n", "next")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "HEAD:main")
	mustGit(t, w.clone, "", "checkout", "-q", "secret")
	mustGit(t, w.clone, "", "reset", "-q", "--hard", w.main)
	rewritten := w.commit(t, "secret.txt", "rewritten\n", "rewritten")
	mustGit(t, w.clone, carol.token, "push", "-q", "-f", "origin", "secret")
	run(t, full.Dir, "git", "config", "pack.indexVersion", "99")
	current := w.store(t)
	for _, p := range [][2]string{{"main", next}, {"secret", rewritten}} {
		if code, body := w.publish(p[0], p[1]); code != 500 {
			t.Fatalf("publishing %s with a failing build: %d %v", p[0], code, body)
		}
	}
	run(t, full.Dir, "git", "config", "--unset", "pack.indexVersion")
	if w.store(t) != current {
		t.Fatal("a failed build replaced the snapshot")
	}
	if dirs := publishedDirs(t, e); len(dirs) != 1 {
		t.Fatalf("a failed build left a directory: %v", dirs)
	}
	w.readsAt(t, "main", "README.md", "# notes\n")
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "secret", "nosuch")

	reading, err := e.srv.publishedStore(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := w.publish("main", next); code != 200 {
		t.Fatalf("publish main: %d", code)
	}
	if refs, err := reading.Refs(ctx, "refs/heads/", 0); err == nil {
		t.Fatalf("a reader of a superseded store saw refs: %v", refs)
	}
	var b bytes.Buffer
	if _, err := reading.Blob(ctx, strings.TrimSpace(run(t, w.store(t), "git", "rev-parse", next+":README.md")), 1<<20, &b); err == nil || b.Len() != 0 {
		t.Fatalf("a reader of a superseded store read the new store's file: %v %q", err, b.String())
	}
}

func TestPublishedViewEndsWithVisibilityOrSwitch(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol
	before := audited(t, e.srv, "repo.visibility_changed")
	assertHidden := func(label string) {
		t.Helper()
		for _, p := range []string{"", "/refs", "/tree", "/blob?path=README.md", "/raw?path=README.md", "/history", "/branches", "/resolve?revision=main"} {
			sameAsMissing(t, dan, "GET", "/api/repos/%s"+p, nil, "notes", "nope")
		}
		var repos []map[string]any
		if code := dan.do("GET", "/api/repos", nil, &repos); code != 200 || len(repos) != 0 {
			t.Errorf("%s: list %d %v", label, code, repos)
		}
		if out, err := gitAuth(t, t.TempDir(), dan.token, "ls-remote", w.url); err == nil {
			t.Errorf("%s: ls-remote %s", label, out)
		}
	}
	if code, body := carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "nope"}); code != 400 {
		t.Fatalf("confirmation: %d %v", code, body)
	}
	if code := carol.do("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}, nil); code != 204 {
		t.Fatalf("private: %d", code)
	}
	assertHidden("private")
	if _, err := os.Stat(w.store(t)); !os.IsNotExist(err) {
		t.Fatalf("published store kept: %v", err)
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM published_branches`).Scan(&n)
	if n != 0 || audited(t, e.srv, "repo.visibility_changed") != before+1 {
		t.Fatalf("records %d, audits %d", n, audited(t, e.srv, "repo.visibility_changed")-before)
	}
	var access map[string]any
	carol.do("GET", "/api/repos/notes/access", nil, &access)
	if access["visibility"] != "private" || access["visibilityAvailable"] != true {
		t.Fatalf("access: %v", access)
	}

	carol.do("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "workspace", "confirm": "notes"}, nil)
	if code := dan.do("GET", "/api/repos/notes/tree", nil, nil); code != 200 {
		t.Fatalf("workspace again: %d", code)
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "secret", "nosuch")

	e.srv.RepoVisibility = false
	assertHidden("switch off")
	if code, body := carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 404 || body["reason"] != "repo_visibility_disabled" {
		t.Fatalf("visibility while off: %d %v", code, body)
	}
	if code, body := carol.raw("POST", "/api/repos/notes/published-branches", map[string]any{"name": "secret", "expectedRevision": w.secret}); code != 404 || body["reason"] != "repo_visibility_disabled" {
		t.Fatalf("publishing while off: %d %v", code, body)
	}
	carol.do("GET", "/api/repos/notes/access", nil, &access)
	if access["visibility"] != "workspace" || access["visibilityAvailable"] != false {
		t.Fatalf("access while off: %v", access)
	}
}

func TestOtherWorkspaceSeesNoPublishedBranches(t *testing.T) {
	_, w := newWorkspaceRepo(t)
	out := w.outsider
	for _, p := range []string{"", "/refs", "/tree", "/blob?path=README.md", "/raw?path=README.md", "/history", "/branches", "/resolve?revision=main", "/access"} {
		sameAsMissing(t, out, "GET", "/api/repos/%s"+p, nil, "notes", "nope")
	}
	var repos []map[string]any
	out.do("GET", "/api/repos", nil, &repos)
	if len(repos) != 0 {
		t.Fatalf("listed to another workspace: %v", repos)
	}
	missing := strings.Replace(w.url, fmt.Sprintf("/git/%d.git", w.detail.ID), "/git/987654.git", 1)
	hidden, herr := gitAuth(t, t.TempDir(), out.token, "ls-remote", w.url)
	gone, merr := gitAuth(t, t.TempDir(), out.token, "ls-remote", missing)
	if herr == nil || merr == nil || strings.ReplaceAll(hidden, w.url, "<u>") != strings.ReplaceAll(gone, missing, "<u>") {
		t.Fatalf("Git from another workspace: %q vs %q", hidden, gone)
	}
}

func TestPublishedDefaultNamesOnlyPublishedBranches(t *testing.T) {
	e := newWorkOSEnv(t)
	e.srv.RepoVisibility = true
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	_, u := e.nativeRepo(carol, "fresh")
	if code := carol.do("PUT", "/api/repos/fresh/access/visibility", map[string]string{"visibility": "workspace", "confirm": "fresh"}, nil); code != 204 {
		t.Fatalf("workspace: %d", code)
	}
	work := t.TempDir()
	mustGit(t, work, carol.token, "clone", "-q", u, "c")
	c := filepath.Join(work, "c")
	mustGit(t, c, "", "checkout", "-q", "-b", "unpublished")
	writeFile(t, c, "plan.txt", "plan\n")
	mustGit(t, c, "", "add", "-A")
	mustGit(t, c, "", "commit", "-qm", "plan")
	mustGit(t, c, carol.token, "push", "-q", "origin", "unpublished")
	code, body := dan.send("GET", "/api/repos/fresh", nil)
	if code != 200 || strings.Contains(body, "unpublished") {
		t.Fatalf("published detail of an empty published view: %d %s", code, body)
	}
	var d map[string]any
	json.Unmarshal([]byte(body), &d)
	if d["defaultBranch"] != "main" || d["empty"] != true || d["head"] != nil {
		t.Fatalf("published detail: %v", d)
	}
	for _, p := range []string{"/api/repos/fresh", "/api/repos/fresh/refs"} {
		if _, body := dan.send("GET", p, nil); strings.Contains(body, "unpublished") {
			t.Fatalf("%s names the private default: %s", p, body)
		}
	}
	if res := mcpTool(t, e, dan, "list_repo_refs", map[string]any{"repo": "fresh"}); strings.Contains(fmt.Sprint(res), "unpublished") {
		t.Fatalf("MCP names the private default: %v", res)
	}
	if head := run(t, storeOf(t, e, "fresh"), "git", "symbolic-ref", "HEAD"); head != "refs/heads/main" {
		t.Fatalf("published HEAD: %s", head)
	}
	if out, err := gitAuth(t, work, dan.token, "ls-remote", u); err != nil || out != "" {
		t.Fatalf("ls-remote of a repository with nothing published: %v %q", err, out)
	}
	mustGit(t, work, dan.token, "clone", "-q", u, "d")
	if refs := mustGit(t, filepath.Join(work, "d"), "", "for-each-ref"); refs != "" {
		t.Fatalf("clone of a repository with nothing published: %q", refs)
	}
}

func TestVisibilityChangeRechecksTheAdministrator(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	carol := w.carol
	_, ann := e.person("user_ann", orgAcme, "")
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_ann")), map[string]string{"permission": "admin"}, nil)
	ctx := context.Background()
	id, err := e.srv.Auth.AuthenticateToken(ctx, carol.token)
	if err != nil {
		t.Fatal(err)
	}
	ctx = auth.WithIdentity(ctx, id)
	repo := mustRepo(t, e, "notes")
	if code := ann.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_carol")), map[string]string{"permission": "read"}, nil); code != 204 {
		t.Fatalf("demote carol: %d", code)
	}
	if err := e.srv.closeToGrants(ctx, repo); !isHTTP(err, 403) {
		t.Fatalf("a demoted administrator made the repository private: %v", err)
	}
	if got := mustRepo(t, e, "notes"); got.Visibility != "workspace" {
		t.Fatalf("visibility %s", got.Visibility)
	}
	ann.do("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}, nil)
	repo = mustRepo(t, e, "notes")
	if err := e.srv.openToWorkspace(ctx, repo, id, visibilityWorkspace); !isHTTP(err, 403) {
		t.Fatalf("a demoted administrator opened the repository: %v", err)
	}
	if got := mustRepo(t, e, "notes"); got.Visibility != "private" || w.store(t) != "" {
		t.Fatalf("after a refused switch: %+v", got)
	}
	if code := w.dan.do("GET", "/api/repos/notes", nil, nil); code != 404 {
		t.Fatalf("dan after a refused switch: %d", code)
	}

	ann.do("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "workspace", "confirm": "notes"}, nil)
	first := mustRepo(t, e, "notes")
	ann.do("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}, nil)
	ann.do("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "workspace", "confirm": "notes"}, nil)
	second := w.store(t)
	annID, _ := e.srv.Auth.AuthenticateToken(context.Background(), ann.token)
	if err := e.srv.closeToGrants(auth.WithIdentity(context.Background(), annID), first); err != nil {
		t.Fatalf("closing from an earlier snapshot: %v", err)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("the current published store survived the switch to private: %v", err)
	}
	if got := mustRepo(t, e, "notes"); got.Visibility != "private" || w.store(t) != "" {
		t.Fatalf("after closing: %+v", got)
	}
}

func TestPublishedViewIgnoresFullViewCaches(t *testing.T) {
	_, w := newWorkspaceRepo(t)
	if code := w.carol.do("GET", "/api/repos/notes/tree?revision="+w.secret, nil, nil); code != 200 {
		t.Fatalf("full view warm-up: %d", code)
	}
	sameAsMissing(t, w.dan, "GET", "/api/repos/notes/tree?revision=%s", nil, w.secret, w.missingCommit)
	sameAsMissing(t, w.dan, "GET", "/api/repos/notes/history?revision=%s", nil, w.secret, w.missingCommit)

	mustGit(t, w.clone, "", "checkout", "-q", "-b", "shared", w.main)
	shared := w.commit(t, "shared.txt", "shared\n", "shared")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "shared")
	if code, _ := w.publish("shared", shared); code != 201 {
		t.Fatalf("publish shared: %d", code)
	}
	if code := w.dan.do("GET", "/api/repos/notes/tree?revision="+shared, nil, nil); code != 200 {
		t.Fatalf("published read: %d", code)
	}
	if code := w.carol.do("DELETE", "/api/repos/notes/branches/shared?expectedRevision="+shared, nil, nil); code != 204 {
		t.Fatalf("delete shared: %d", code)
	}
	sameAsMissing(t, w.carol, "GET", "/api/repos/notes/tree?revision=%s", nil, shared, w.missingCommit)
}

func TestPublishedViewStreamDuringPrivatePush(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	var pr PR
	if code := w.carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Secret plan", "baseRef": "main", "headRef": "secret"}, &pr); code != 201 {
		t.Fatalf("PR: %d", code)
	}
	got, stop := readEvents(t, w.dan)
	defer stop()
	mustGit(t, w.clone, "", "checkout", "-q", "secret")
	w.commit(t, "secret.txt", "more classified\n", "more")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "secret")
	if code := w.carol.do("POST", fmt.Sprintf("/api/prs/%d/comments", pr.ID), map[string]any{"body": "secret discussion"}, nil); code != 201 {
		t.Fatalf("comment: %d", code)
	}
	heard := e.heardBefore(t, "acme", got)[0]
	if len(heard) == 0 {
		t.Fatal("dan's stream heard no list refresh")
	}
	for _, ev := range heard {
		if ev != `data: {"type":"repos"}` {
			t.Fatalf("dan's stream heard %s", ev)
		}
	}
}

func TestVisibilityNeedsUnbottlePermissions(t *testing.T) {
	e := newWorkOSEnv(t)
	e.srv.RepoVisibility = true
	e.gh.SetPermission("o/app", "alice", "admin")
	_, alice := e.person("user_alice", orgAcme, "alice")
	if code, body := alice.raw("PUT", "/api/repos/app/access/visibility", map[string]string{"visibility": "workspace", "confirm": "app"}); code != 409 {
		t.Fatalf("a GitHub mirror made workspace-readable: %d %v", code, body)
	}
	_, carol := e.person("user_carol", orgAcme, "")
	e.nativeRepo(carol, "empty")
	for _, v := range []string{"public", "", "Workspace"} {
		if code, _ := carol.raw("PUT", "/api/repos/empty/access/visibility", map[string]string{"visibility": v, "confirm": "empty"}); code != 400 {
			t.Fatalf("visibility %q: %d", v, code)
		}
	}
	if code := carol.do("PUT", "/api/repos/empty/access/visibility", map[string]string{"visibility": "workspace", "confirm": "empty"}, nil); code != 204 {
		t.Fatalf("an empty repository: %d", code)
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM published_branches`).Scan(&n)
	if n != 0 {
		t.Fatalf("an empty repository published %d branches", n)
	}
	if code, body := carol.raw("PUT", "/api/repos/empty/access/visibility", map[string]string{"visibility": "workspace", "confirm": "empty"}); code != 409 {
		t.Fatalf("switching twice: %d %v", code, body)
	}
}

func TestPublicationConflictsAndFailures(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol
	repo := mustRepo(t, e, "notes")
	full, _ := e.srv.mirror(repo)

	mustGit(t, w.clone, "", "checkout", "-q", "-b", "release", w.main)
	release := w.commit(t, "release.txt", "release notes\n", "release")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "release")
	if code, _ := w.publish("release", release); code != 201 {
		t.Fatalf("publish release: %d", code)
	}
	carol.do("DELETE", "/api/repos/notes/branches/release?expectedRevision="+release, nil, nil)
	mustGit(t, w.clone, "", "checkout", "-q", "main")
	mustGit(t, w.clone, "", "branch", "-q", "-D", "release")
	carol.do("POST", "/api/repos/notes/branches", map[string]any{"name": "release/v2", "revision": w.main}, nil)
	store := w.store(t)
	if code, body := w.publish("release/v2", w.main); code != 409 || body["reason"] != "publication_conflict" || body["conflictsWith"] != "release" {
		t.Fatalf("publishing a name Git can't hold beside a publication: %d %v", code, body)
	}
	if w.store(t) != store {
		t.Fatal("a refused publication replaced the snapshot")
	}

	run(t, full.Dir, "git", "reflog", "expire", "--expire=now", "--all")
	run(t, full.Dir, "git", "-c", "gc.auto=1", "gc", "-q", "--prune=now")
	if _, err := gitAuth(t, full.Dir, "", "cat-file", "-e", release); err == nil {
		t.Fatal("the fixture did not prune the deleted branch's commit")
	}
	next := w.commit(t, "README.md", "# notes\n\nnext\n", "next")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "HEAD:main")
	store = w.store(t)
	if code, body := w.publish("main", next); code != 409 || body["reason"] != "published_commit_missing" || !reflect.DeepEqual(body["publications"], []any{"release"}) {
		t.Fatalf("publishing after the full store dropped a published commit: %d %v", code, body)
	}
	if w.store(t) != store {
		t.Fatal("a refused build replaced the snapshot")
	}
	w.readsAt(t, "release", "release.txt", "release notes\n")
	w.readsAt(t, "main", "README.md", "# notes\n")
	if code := carol.do("DELETE", "/api/repos/notes/published-branches/release", nil, nil); code != 204 {
		t.Fatalf("withdrawing the publication whose commit is gone: %d", code)
	}
	if code, body := w.publish("main", next); code != 200 {
		t.Fatalf("publishing once nothing is missing: %d %v", code, body)
	}
	w.readsAt(t, "main", "README.md", "# notes\n\nnext\n")
	if packs, _ := filepath.Glob(filepath.Join(w.store(t), "objects", "pack", "*.pack")); len(packs) != 1 {
		t.Fatalf("packs in the snapshot: %v", packs)
	}
	if code, _ := w.publish("release/v2", w.main); code != 201 {
		t.Fatalf("publish release/v2 after withdrawing release: %d", code)
	}

	store = w.store(t)
	for _, action := range []string{"branch.published", "branch.withdrawn", "repo.visibility_changed"} {
		if _, err := e.srv.DB.Exec(`CREATE TRIGGER refuse_audit BEFORE INSERT ON audit_log WHEN NEW.action='` + action + `' BEGIN SELECT RAISE(ABORT, 'audit refused'); END`); err != nil {
			t.Fatal(err)
		}
		var code int
		switch action {
		case "branch.published":
			code, _ = w.publish("secret", w.secret)
		case "branch.withdrawn":
			code, _ = carol.raw("DELETE", "/api/repos/notes/published-branches/release/v2", nil)
		default:
			code, _ = carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"})
		}
		e.srv.DB.Exec(`DROP TRIGGER refuse_audit`)
		if code != 500 || w.store(t) != store || mustRepo(t, e, "notes").Visibility != "workspace" {
			t.Fatalf("%s without its audit entry: %d, store %s", action, code, w.store(t))
		}
		if refs := storeRefs(t, store); !reflect.DeepEqual(refs, []string{"refs/heads/main " + next, "refs/heads/release/v2 " + w.main}) {
			t.Fatalf("%s without its audit entry changed the snapshot: %v", action, refs)
		}
	}
	if dirs := publishedDirs(t, e); len(dirs) != 1 {
		t.Fatalf("refused changes left directories: %v", dirs)
	}
	sameAsMissing(t, dan, "GET", "/api/repos/notes/tree?revision=%s", nil, "secret", "nosuch")
}

func TestPublishRechecksTheWriterUnderTheLock(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	_, rita := e.person("user_rita", orgAcme, "")
	grant := fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_rita"))
	w.carol.do("PUT", grant, map[string]string{"permission": "write"}, nil)
	repo := mustRepo(t, e, "notes")
	for _, attempt := range []func() (int, string){
		func() (int, string) {
			return rita.send("POST", "/api/repos/notes/published-branches", map[string]any{"name": "secret", "expectedRevision": w.main})
		},
		func() (int, string) { return rita.send("DELETE", "/api/repos/notes/published-branches/main", nil) },
	} {
		w.carol.do("PUT", grant, map[string]string{"permission": "write"}, nil)
		waiters := e.refLockWaiters(t, repo.ID)
		unlock := e.holdRefLock(t, repo.ID)
		done := make(chan [2]any, 1)
		go func() {
			code, body := attempt()
			done <- [2]any{code, body}
		}()
		await(t, waiters, 1, "publication waiting for the repository's lock")
		if code := w.carol.do("DELETE", grant, nil, nil); code != 204 {
			unlock()
			t.Fatalf("revoke: %d", code)
		}
		unlock()
		got := <-done
		_, missing := rita.send("GET", "/api/repos/nope", nil)
		if got[0] != 404 || got[1] != missing || strings.Contains(got[1].(string), w.secret) {
			t.Fatalf("a writer revoked while waiting got %v", got)
		}
	}
	w.readsAt(t, "main", "README.md", "# notes\n")
}

func TestVanishedStoreIsRebuiltOrUnavailable(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	dan, carol := w.dan, w.carol
	repo := mustRepo(t, e, "notes")
	w.readsAt(t, "main", "README.md", "# notes\n")
	store := w.store(t)
	os.RemoveAll(store)
	w.readsAt(t, "main", "README.md", "# notes\n")
	if w.store(t) == store {
		t.Fatal("a vanished store was not replaced")
	}

	store = w.store(t)
	os.RemoveAll(store)
	fullDir := filepath.Join(e.srv.MirrorRoot, repo.Mirror+".git")
	os.Rename(fullDir, fullDir+".aside")
	for _, p := range []string{"/api/repos/notes", "/api/repos/notes/refs", "/api/repos/notes/tree", "/api/repos/notes/raw?path=README.md", "/api/repos/notes/history", "/api/repos/notes/branches"} {
		unavailable(t, dan, p)
	}
	if res := mcpTool(t, e, dan, "get_repo", map[string]any{"repo": "notes"}); res["isError"] != true || !strings.Contains(mcpText(res), "published_view_unavailable: the published copy of notes can't be served") {
		t.Fatalf("MCP while the published copy can't be served: %v", res)
	}
	if res := mcpTool(t, e, dan, "read_repo_file", map[string]any{"repo": "notes", "path": "nosuch"}); res["isError"] != true || !strings.Contains(mcpText(res), "published_view_unavailable") {
		t.Fatalf("MCP file read while the published copy can't be served: %v", res)
	}
	if out, err := gitAuth(t, t.TempDir(), dan.token, "ls-remote", w.url); err == nil || !strings.Contains(out, "503") {
		t.Fatalf("Git while the published copy can't be served: %v %q", err, out)
	}
	req, _ := http.NewRequest("GET", w.url+"/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer "+dan.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	gitBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || string(gitBody) != "published_view_unavailable: the published copy of notes can't be served right now; try again later\n" {
		t.Fatalf("Git body while the published copy can't be served: %d %q", resp.StatusCode, gitBody)
	}
	code, body := dan.send("GET", "/api/repos", nil)
	jsonEqual(t, "list while the published copy can't be served", body, []any{map[string]any{"id": w.detail.ID, "name": "notes", "description": "", "visibility": "workspace",
		"view": "published", "defaultBranch": "", "clone": map[string]any{"http": w.url, "enabled": true}}})
	if code != 200 {
		t.Fatalf("list: %d", code)
	}
	os.Rename(fullDir+".aside", fullDir)
	if code := carol.do("GET", "/api/repos/notes/refs", nil, nil); code != 200 {
		t.Fatalf("full view: %d", code)
	}
	w.readsAt(t, "main", "README.md", "# notes\n")
}

func TestPrunedPublishedCommitNeedsADecision(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	carol := w.carol
	repo := mustRepo(t, e, "notes")
	full, _ := e.srv.mirror(repo)
	mustGit(t, w.clone, "", "checkout", "-q", "-b", "topic", w.main)
	old := w.commit(t, "topic.txt", "old\n", "old")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "topic")
	code, body := w.publish("topic", old)
	if code != 201 {
		t.Fatalf("publish topic: %d", code)
	}
	mustGit(t, w.clone, "", "reset", "-q", "--hard", w.main)
	w.commit(t, "topic.txt", "one\n", "one")
	two := w.commit(t, "topic.txt", "two\n", "two")
	mustGit(t, w.clone, carol.token, "push", "-q", "-f", "origin", "topic")
	run(t, full.Dir, "git", "reflog", "expire", "--expire=now", "--all")
	run(t, full.Dir, "git", "-c", "gc.auto=1", "gc", "-q", "--prune=now")
	if _, err := gitAuth(t, full.Dir, "", "cat-file", "-e", old); err == nil {
		t.Fatal("the fixture did not prune the published commit")
	}
	branches, _ := fullRefs(t, carol)
	if got := branches["topic"]["publication"]; !reflect.DeepEqual(got, publicationOf(old, true, e.uid("user_carol"), body["publishedAt"])) {
		t.Fatalf("full view after pruning the published commit: %v", got)
	}
	w.readsAt(t, "topic", "topic.txt", "old\n")

	mustGit(t, w.clone, "", "checkout", "-q", "main")
	next := w.commit(t, "README.md", "# notes\n\nnext\n", "next")
	mustGit(t, w.clone, carol.token, "push", "-q", "origin", "HEAD:main")
	if code, body := w.publish("main", next); code != 409 || body["reason"] != "published_commit_missing" || !reflect.DeepEqual(body["publications"], []any{"topic"}) {
		t.Fatalf("publishing another branch: %d %v", code, body)
	}
	if code, body := w.publish("topic", two); code != 200 {
		t.Fatalf("publishing the affected branch again: %d %v", code, body)
	}
	w.readsAt(t, "topic", "topic.txt", "two\n")
	if code, _ := w.publish("main", next); code != 200 {
		t.Fatalf("publishing main once nothing is missing: %d", code)
	}
	w.readsAt(t, "main", "README.md", "# notes\n\nnext\n")
}

func TestPublishedRecoveryLeavesGitSlotsFree(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	repo := mustRepo(t, e, "notes")
	type answer struct {
		code int
		body string
	}
	advertise := func(c client) answer {
		req, _ := http.NewRequest("GET", w.url+"/info/refs?service=git-upload-pack", nil)
		req.Header.Set("Authorization", "Bearer "+c.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return answer{0, err.Error()}
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return answer{resp.StatusCode, string(b)}
	}
	defer gitSlotTimeout.set(gitSlotTimeout.set(time.Hour))
	lockWaiters := e.refLockWaiters(t, repo.ID)
	os.RemoveAll(w.store(t))
	unlock := e.holdRefLock(t, repo.ID)
	waiting := make(chan answer, gitConcurrency+2)
	for i := 0; i < gitConcurrency+2; i++ {
		go func() { waiting <- advertise(w.dan) }()
	}
	await(t, lockWaiters, gitConcurrency+2, "published reads waiting for the rebuild")
	if held := len(e.srv.gitSlots); held != 0 {
		t.Fatalf("published reads waiting for the rebuild hold %d Git slots", held)
	}
	got := advertise(w.carol)
	unlock()
	if got.code != 200 {
		t.Fatalf("full-view Git while published reads wait for recovery: %d %q", got.code, got.body)
	}
	for i := 0; i < gitConcurrency+2; i++ {
		if a := <-waiting; a.code != 200 {
			t.Fatalf("a published read after recovery: %d %q", a.code, a.body)
		}
	}

	slotWaiters := e.gitSlotWaiters(t)
	for i := 0; i < cap(e.srv.gitSlots); i++ {
		e.srv.gitSlots <- struct{}{}
	}
	queued := make(chan answer, gitConcurrency)
	for i := 0; i < gitConcurrency; i++ {
		go func() { queued <- advertise(w.dan) }()
	}
	await(t, slotWaiters, gitConcurrency, "published reads queued for a Git slot")
	unlock = e.holdRefLock(t, repo.ID)
	os.RemoveAll(w.store(t))
	for i := 0; i < cap(e.srv.gitSlots); i++ {
		<-e.srv.gitSlots
	}
	for i := 0; i < gitConcurrency; i++ {
		if a := <-queued; a.code != 503 || !strings.HasPrefix(a.body, reasonPublishedUnavailable+": ") {
			t.Fatalf("a queued published read whose store went away: %d %q", a.code, a.body)
		}
	}
	if held := len(e.srv.gitSlots); held != 0 {
		t.Fatalf("published reads whose store went away left %d Git slots held", held)
	}
	got = advertise(w.carol)
	unlock()
	if got.code != 200 {
		t.Fatalf("full-view Git after published reads found their store gone: %d %q", got.code, got.body)
	}
}

func uploadPackRequest(t *testing.T, url, token string, gz bool, body func(io.Writer)) (int, string) {
	t.Helper()
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", url+"/git-upload-pack", pr)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	if gz {
		req.Header.Set("Content-Encoding", "gzip")
	}
	type answer struct {
		code int
		body string
	}
	done := make(chan answer, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- answer{0, err.Error()}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- answer{resp.StatusCode, string(b)}
	}()
	body(pw)
	a := <-done
	return a.code, a.body
}

func wantRequest(sha string) []byte {
	line := "want " + sha + "\n"
	return []byte(fmt.Sprintf("%04x%s00000009done\n", len(line)+4, line))
}

func TestGitServiceThatCannotStartIsAnError(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	repo := mustRepo(t, e, "notes")
	gzipped := func(between func()) func(io.Writer) {
		pending := make(chan func(), 1)
		pending <- between
		e.onGitStage(t, func(_ context.Context, stage string) {
			if stage != "body" {
				return
			}
			select {
			case run := <-pending:
				run()
			default:
			}
		})
		return func(pw io.Writer) {
			zw := gzip.NewWriter(pw)
			zw.Write(wantRequest(w.main))
			zw.Close()
			pw.(*io.PipeWriter).Close()
		}
	}
	plain := func(pw io.Writer) {
		pw.Write(wantRequest(w.main))
		pw.(*io.PipeWriter).Close()
	}

	code, body := uploadPackRequest(t, w.url, w.dan.token, true, gzipped(func() {
		old := w.store(t)
		if code, _ := w.publish("secret", w.secret); code != 201 {
			t.Errorf("publish secret: %d", code)
		}
		if _, err := os.Stat(old); !os.IsNotExist(err) {
			t.Errorf("the superseded store was kept: %v", err)
		}
	}))
	if code != 503 || body != "published_view_unavailable: the published copy of notes can't be served right now; try again later\n" {
		t.Fatalf("a published fetch whose store was replaced before it started: %d %q", code, body)
	}
	if code, body := uploadPackRequest(t, w.url, w.dan.token, false, plain); code != 200 || !strings.HasPrefix(body, "0008NAK\n") {
		t.Fatalf("the retry: %d %q", code, body[:min(len(body), 40)])
	}

	fullDir := filepath.Join(e.srv.MirrorRoot, repo.Mirror+".git")
	code, body = uploadPackRequest(t, w.url, w.carol.token, true, gzipped(func() { os.Rename(fullDir, fullDir+".aside") }))
	os.Rename(fullDir+".aside", fullDir)
	if code != 500 || body != "internal error\n" {
		t.Fatalf("a full-view fetch that couldn't start: %d %q", code, body)
	}
	if code, body := uploadPackRequest(t, w.url, w.carol.token, false, plain); code != 200 || !strings.HasPrefix(body, "0008NAK\n") {
		t.Fatalf("the full-view retry: %d %q", code, body[:min(len(body), 40)])
	}
}

func TestOnlyAnAbsentCommitIsMissing(t *testing.T) {
	_, w := newWorkspaceRepo(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = --batch-check ] && { echo injected >&2; exit 128; }; done\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	store := w.store(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, body := w.publish("secret", w.secret)
	t.Setenv("PATH", strings.TrimPrefix(os.Getenv("PATH"), bin+string(os.PathListSeparator)))
	if code != 500 || body["reason"] == "published_commit_missing" {
		t.Fatalf("a failed object check: %d %v", code, body)
	}
	if w.store(t) != store {
		t.Fatal("a failed object check replaced the snapshot")
	}
	if code, _ := w.publish("secret", w.secret); code != 201 {
		t.Fatalf("publishing once the object check works: %d", code)
	}

	e := w.e
	full, _ := e.srv.mirror(mustRepo(t, e, "notes"))
	loose := strings.TrimSpace(run(t, full.Dir, "git", "commit-tree", "-p", w.main, "-m", "loose", w.main+"^{tree}"))
	run(t, full.Dir, "git", "update-ref", "refs/heads/loose", loose)
	if code, _ := w.publish("loose", loose); code != 201 {
		t.Fatalf("publish loose: %d", code)
	}
	run(t, full.Dir, "git", "update-ref", "refs/heads/loose", w.main, loose)
	object := filepath.Join(full.Dir, "objects", loose[:2], loose[2:])
	if err := os.Chmod(object, 0o644); err != nil {
		t.Fatalf("the fixture's commit isn't a loose object: %v", err)
	}
	if err := os.WriteFile(object, []byte("not zlib data"), 0o644); err != nil {
		t.Fatal(err)
	}
	store = w.store(t)
	mustGit(t, w.clone, "", "checkout", "-q", "main")
	next := w.commit(t, "README.md", "# notes\n\nnext\n", "next")
	mustGit(t, w.clone, w.carol.token, "push", "-q", "origin", "HEAD:main")
	if code, body := w.publish("main", next); code != 500 || body["reason"] == "published_commit_missing" {
		t.Fatalf("publishing while a published commit can't be read: %d %v", code, body)
	}
	if w.store(t) != store {
		t.Fatal("a failed object check replaced the snapshot")
	}
	w.readsAt(t, "loose", "README.md", "# notes\n")
}

func TestQueuedGitReadGetsTheCurrentStore(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	defer gitSlotTimeout.set(gitSlotTimeout.set(time.Hour))
	for i := 0; i < cap(e.srv.gitSlots); i++ {
		e.srv.gitSlots <- struct{}{}
	}
	release := func() {
		for len(e.srv.gitSlots) > 0 {
			<-e.srv.gitSlots
		}
	}
	defer release()
	slotWaiters := e.gitSlotWaiters(t)
	done := make(chan string, 1)
	go func() {
		out, err := gitAuth(t, t.TempDir(), w.dan.token, "ls-remote", w.url)
		if err != nil {
			out = "error: " + out
		}
		done <- out
	}()
	await(t, slotWaiters, 1, "Git read queued for a slot")
	old := w.store(t)
	if code, _ := w.publish("secret", w.secret); code != 201 {
		t.Fatalf("publish secret: %d", code)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the superseded store was kept: %v", err)
	}
	<-e.srv.gitSlots
	if out := <-done; out != w.main+"\tHEAD\n"+w.main+"\trefs/heads/main\n"+w.secret+"\trefs/heads/secret" {
		t.Fatalf("a Git read queued across a publication: %q", out)
	}
}

func TestPublishedViewSeesNoChanges(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	if err := e.srv.EnableChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.srv.DisableChanges)
	var ch struct {
		ID   string `json:"id"`
		Head string `json:"head"`
	}
	if code := w.carol.do("POST", "/api/repos/notes/changes", map[string]any{"title": "Secret change"}, &ch); code != 201 || ch.ID == "" {
		t.Fatalf("create a change: %d %+v", code, ch)
	}
	if code := w.carol.do("GET", "/api/repos/notes/changes/"+ch.ID, nil, nil); code != 200 {
		t.Fatalf("the owner reads the change: %d", code)
	}
	dan := w.dan
	for _, rt := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/repos/%s/changes", nil},
		{"GET", "/api/repos/%s/changes?state=all", nil},
		{"POST", "/api/repos/%s/changes", map[string]any{"title": "x"}},
		{"GET", "/api/repos/%s/changes/" + ch.ID, nil},
		{"GET", "/api/repos/%s/changes/" + ch.ID + "/tree", nil},
		{"GET", "/api/repos/%s/changes/" + ch.ID + "/files?path=README.md", nil},
		{"GET", "/api/repos/%s/changes/" + ch.ID + "/changed", nil},
		{"POST", "/api/repos/%s/changes/" + ch.ID + "/saves", map[string]any{"expectedHead": ch.Head, "idempotencyKey": "k", "operations": []any{}}},
		{"POST", "/api/repos/%s/changes/" + ch.ID + "/sync", map[string]any{"expectedHead": ch.Head}},
		{"POST", "/api/repos/%s/changes/" + ch.ID + "/land", map[string]any{"expectedHead": ch.Head}},
		{"POST", "/api/repos/%s/changes/" + ch.ID + "/abandon", map[string]any{"expectedHead": ch.Head}},
	} {
		sameAsMissing(t, dan, rt.method, rt.path, rt.body, "notes", "nope")
	}
	for _, tool := range []struct {
		name string
		args map[string]any
	}{
		{"list_changes", map[string]any{"state": "all"}},
		{"get_change", map[string]any{"change": ch.ID}},
		{"list_change_tree", map[string]any{"change": ch.ID}},
		{"read_change_files", map[string]any{"change": ch.ID, "paths": []string{"README.md"}}},
		{"list_changed_paths", map[string]any{"change": ch.ID}},
		{"create_change", map[string]any{"title": "x"}},
	} {
		on := map[string]any{"repo": "notes"}
		off := map[string]any{"repo": "nope"}
		for k, v := range tool.args {
			on[k], off[k] = v, v
		}
		hidden := mcpTool(t, e, dan, tool.name, on)
		missing := mcpTool(t, e, dan, tool.name, off)
		if hidden["isError"] != true || strings.Contains(mcpText(hidden), "Secret change") || strings.ReplaceAll(mcpText(hidden), "notes", "<r>") != strings.ReplaceAll(mcpText(missing), "nope", "<r>") {
			t.Errorf("MCP %s from the published view: %v vs %v", tool.name, hidden, missing)
		}
	}
	w.readsAt(t, "main", "README.md", "# notes\n")
}

func TestGitDeadlineBeforeTheFirstByteIsAnError(t *testing.T) {
	e, w := newWorkspaceRepo(t)
	defaultContext := gitRequestContext
	defer func() { gitRequestContext = defaultContext }()
	e.onGitStage(t, func(ctx context.Context, stage string) {
		if c, ok := ctx.Value(expiringKey{}).(*expiringContext); ok && stage == "body" {
			c.expire()
		}
	})
	late := func(pw io.Writer) {
		zw := gzip.NewWriter(pw)
		zw.Write(wantRequest(w.main))
		zw.Close()
		pw.(*io.PipeWriter).Close()
	}
	plain := func(pw io.Writer) {
		pw.Write(wantRequest(w.main))
		pw.(*io.PipeWriter).Close()
	}
	for _, c := range []struct {
		view  string
		token string
	}{{"published", w.dan.token}, {"full", w.carol.token}} {
		gitRequestContext = func(parent context.Context) (context.Context, context.CancelFunc) {
			return expiringOnDemand(defaultContext(parent))
		}
		code, body := uploadPackRequest(t, w.url, c.token, true, late)
		if code != 500 || body != "internal error\n" {
			t.Fatalf("%s view, server deadline before the first byte: %d %q", c.view, code, body)
		}
		gitRequestContext = defaultContext
		if code, body := uploadPackRequest(t, w.url, c.token, false, plain); code != 200 || !strings.HasPrefix(body, "0008NAK\n") {
			t.Fatalf("%s view, the retry: %d %q", c.view, code, body[:min(len(body), 40)])
		}
	}
}
