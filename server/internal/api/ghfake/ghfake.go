// Package ghfake is an in-memory stand-in for the parts of GitHub's REST and GraphQL APIs
// Unbottle uses. It backs integration tests and local demos without touching real repositories.
package ghfake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

func New(headSHA string) *Fake {
	return &Fake{prs: map[int]map[string]any{}, resolved: map[string]bool{}, headSHA: headSHA, annPath: "a.go", annLine: 2, defaultLogin: "reviewer"}
}

// SetHead changes the head SHA the fake reports, simulating a push GitHub has seen.
func (f *Fake) SetHead(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range f.prs {
		if head, ok := pr["head"].(map[string]any); ok && pr["state"] == "open" && head["sha"] == f.headSHA {
			head["sha"] = sha
		}
	}
	f.headSHA = sha
}

// AddPR simulates a PR opened on github.com rather than through Unbottle.
func (f *Fake) AddPR(head, base, sha, author string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.prs) + 1
	f.prs[n] = map[string]any{"number": n, "html_url": fmt.Sprintf("https://github.test/o/r/pull/%d", n), "title": "PR " + head, "body": "",
		"state": "open", "user": map[string]any{"login": author}, "base": map[string]any{"ref": base}, "head": map[string]any{"ref": head, "sha": sha}}
	return n
}

func (f *Fake) SetTitle(n int, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs[n]["title"] = title
}

func (f *Fake) PR(n int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prs[n]
}

func (f *Fake) Reviews() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reviews) }
func (f *Fake) ReviewComments() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.rcomments...)
}
func (f *Fake) IssueComments() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.icomments...)
}
func (f *Fake) Resolved(threadID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resolved[threadID]
}

// fakeGitHub records calls and serves the minimum of GitHub's REST and GraphQL APIs that
// Unbottle uses, so the GitHub integration is exercised without touching real repositories.
type Fake struct {
	// repoIDs overrides a path's repository ID (a different repository now at that path);
	// renamed maps an old path to the full name GitHub redirects it to (same ID).
	repoIDs   map[string]int64
	renamed   map[string]string
	mu        sync.Mutex
	calls     []string
	nextID    int64
	prs       map[int]map[string]any
	reviews   []map[string]any
	rcomments []map[string]any
	icomments []map[string]any
	resolved  map[string]bool
	headSHA   string
	annPath   string
	annLine   int
	tokenTTL  int
	actors    []string
	// defaultLogin is who the fake consent screen signs in when no ?login= is given.
	defaultLogin string
	// perms maps "owner/repo" -> login -> permission; unlisted users get write.
	perms map[string]map[string]string
	// catalog supplies discoverable repositories for UI fixtures; permissions still
	// apply separately for each token's user.
	catalog []string
	// GitDir, when set, backs the git data API with a real repository so commits made
	// through the API (e.g. applied suggestions) land where Unbottle fetches from.
	GitDir string
	blobs  map[string]string
	viewed map[string]bool // "pr:login:path"
	trees  map[string][]map[string]any
	edits  []string
	down   bool
	faults []*fault
}

func (f *Fake) SetRepositoryCatalog(names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.catalog = append([]string(nil), names...)
}

// Comment edits seen by the fake, for tests.
func (f *Fake) Edits() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.edits...)
}

// EditCommentAs simulates an edit on github.com.
func (f *Fake) EditCommentAs(id int64, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, list := range [][]map[string]any{f.rcomments, f.icomments} {
		for _, c := range list {
			if fmt.Sprint(c["id"]) == fmt.Sprint(id) {
				c["body"] = body
				c["updated_at"] = "2026-10-05T11:00:00Z"
			}
		}
	}
}

// DeleteCommentAs simulates a deletion on github.com.
func (f *Fake) DeleteCommentAs(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rcomments = dropID(f.rcomments, id)
	f.icomments = dropID(f.icomments, id)
}

func dropID(xs []map[string]any, id int64) []map[string]any {
	out := xs[:0]
	for _, c := range xs {
		if fmt.Sprint(c["id"]) != fmt.Sprint(id) {
			out = append(out, c)
		}
	}
	return out
}

func (f *Fake) git(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", f.GitDir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fake", "GIT_AUTHOR_EMAIL=f@f", "GIT_COMMITTER_NAME=fake", "GIT_COMMITTER_EMAIL=f@f", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// SetPermission sets a user's access to a repo: admin, push, triage, pull or "" (none: 404).
func (f *Fake) SetPermission(repo, login, perm string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.perms == nil {
		f.perms = map[string]map[string]string{}
	}
	if f.perms[repo] == nil {
		f.perms[repo] = map[string]string{}
	}
	f.perms[repo][login] = perm
}

func (f *Fake) SetDefaultLogin(l string) { f.mu.Lock(); f.defaultLogin = l; f.mu.Unlock() }

// Actors lists write calls as "METHOD path by <login-or-token>", to verify attribution.
func (f *Fake) Actors() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.actors...)
}

// SetTokenTTL controls expires_in on issued user tokens (0 = non-expiring).
func (f *Fake) SetTokenTTL(sec int) { f.mu.Lock(); f.tokenTTL = sec; f.mu.Unlock() }

// RepoID is the fake's numeric ID for the repository at "owner/name".
func RepoID(full string) int64 { return 1_000_000 + idFor("repo:"+strings.ToLower(full)) }

// ReplaceRepo makes "owner/name" resolve to a different repository (new ID), as after the
// original was deleted or renamed away and the name reused.
func (f *Fake) ReplaceRepo(full string, id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.repoIDs == nil {
		f.repoIDs = map[string]int64{}
	}
	f.repoIDs[strings.ToLower(full)] = id
}

// RenameRepo makes "owner/name" answer as newFull with the same ID (GitHub's redirect).
func (f *Fake) RenameRepo(full, newFull string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renamed == nil {
		f.renamed = map[string]string{}
	}
	f.renamed[strings.ToLower(full)] = newFull
	if f.repoIDs == nil {
		f.repoIDs = map[string]int64{}
	}
	if _, ok := f.repoIDs[strings.ToLower(newFull)]; !ok {
		f.repoIDs[strings.ToLower(newFull)] = RepoID(full) // the same repository at its new name
	}
}

func idFor(login string) int64 {
	var h int64 = 7
	for _, c := range login {
		h = h*31 + int64(c)
	}
	if h < 0 {
		h = -h
	}
	return h%1_000_000 + 1
}

// SetAnnotation moves the failing lint annotation, so demos can point it at real code.
func (f *Fake) SetAnnotation(path string, line int) {
	f.mu.Lock()
	f.annPath, f.annLine = path, line
	f.mu.Unlock()
}

func (f *Fake) id() int64 { f.nextID++; return f.nextID }

// fault makes matching requests fail. Before: GitHub refuses without applying the request.
// After: GitHub applies it but the answer is lost (an ambiguous outcome, like a timeout).
type fault struct {
	prefix     string // "METHOD /path" prefix
	status     int
	times      int // remaining; <0 = until cleared
	after      bool
	retryAfter int
	response   string
}

// SetDown makes every API and OAuth request answer 503, as during a GitHub outage.
func (f *Fake) SetDown(down bool) { f.mu.Lock(); f.down = down; f.mu.Unlock() }

// Fail refuses the next n requests matching prefix (e.g. "POST /repos/o/r/issues/1/comments";
// a trailing $ matches exactly) with status, without applying them. n<0 fails until ClearFaults.
func (f *Fake) Fail(prefix string, status, n int) {
	f.mu.Lock()
	f.faults = append(f.faults, &fault{prefix: prefix, status: status, times: n})
	f.mu.Unlock()
}

// RejectReviewPlacement refuses a review batch because an inline anchor cannot be
// placed in GitHub's diff, without rejecting the verdict or creating any records.
func (f *Fake) RejectReviewPlacement(prefix string, n int) {
	f.mu.Lock()
	f.faults = append(f.faults, &fault{prefix: prefix, status: 422, times: n,
		response: `{"message":"Validation Failed","errors":[{"resource":"PullRequestReviewComment","field":"line","code":"invalid","message":"Line could not be resolved"}]}`})
	f.mu.Unlock()
}

func (f *Fake) RejectCommitOutsidePR(prefix string, n int) {
	f.mu.Lock()
	f.faults = append(f.faults, &fault{prefix: prefix, status: 422, times: n,
		response: `{"message":"Validation Failed","errors":[{"resource":"PullRequestReviewComment","field":"pull_request_review_thread.end_commit_oid","code":"custom","message":"pull_request_review_thread.end_commit_oid is not part of the pull request"}]}`})
	f.mu.Unlock()
}

// FailAfter applies the next n matching requests but answers status, so the caller can't
// tell whether they took effect.
func (f *Fake) FailAfter(prefix string, status, n int) {
	f.mu.Lock()
	f.faults = append(f.faults, &fault{prefix: prefix, status: status, times: n, after: true})
	f.mu.Unlock()
}

// RateLimit answers the next n matching requests with 429 and a Retry-After.
func (f *Fake) RateLimit(prefix string, n, retryAfter int) {
	f.mu.Lock()
	f.faults = append(f.faults, &fault{prefix: prefix, status: 429, times: n, retryAfter: retryAfter})
	f.mu.Unlock()
}

func (f *Fake) ClearFaults() { f.mu.Lock(); f.faults = nil; f.mu.Unlock() }

// Calls lists every request seen, as "METHOD /path".
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type discard struct{ h http.Header }

func (d *discard) Header() http.Header         { return d.h }
func (d *discard) Write(b []byte) (int, error) { return len(b), nil }
func (d *discard) WriteHeader(int)             {}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/v3"), "/api")
	if strings.HasPrefix(r.URL.Path, "/login/oauth/") {
		path = r.URL.Path
	}
	if f.down && r.URL.Path != "/login/oauth/authorize" {
		f.calls = append(f.calls, "DOWN "+r.Method+" "+path)
		w.WriteHeader(503)
		w.Write([]byte(`{"message":"Service Unavailable"}`))
		return
	}
	key := r.Method + " " + path
	for _, ft := range f.faults {
		match := strings.HasPrefix(key, ft.prefix)
		if exact, ok := strings.CutSuffix(ft.prefix, "$"); ok {
			match = key == exact
		}
		if ft.times == 0 || !match {
			continue
		}
		if ft.times > 0 {
			ft.times--
		}
		if ft.after {
			f.serve(&discard{h: http.Header{}}, r)
		} else {
			f.calls = append(f.calls, "FAIL "+key)
		}
		w.Header().Set("Content-Type", "application/json")
		if ft.retryAfter > 0 {
			w.Header().Set("Retry-After", fmt.Sprint(ft.retryAfter))
		}
		w.WriteHeader(ft.status)
		if ft.response != "" {
			fmt.Fprint(w, ft.response)
			return
		}
		fmt.Fprintf(w, `{"message":"injected failure %d"}`, ft.status)
		return
	}
	f.serve(w, r)
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	var in map[string]any
	json.Unmarshal(body, &in)
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/v3"), "/api")
	if strings.HasPrefix(r.URL.Path, "/login/oauth/") {
		path = r.URL.Path
	}
	f.calls = append(f.calls, r.Method+" "+path)
	if a := r.Header.Get("Authorization"); r.Method != "GET" && a != "" {
		// GraphQL reads are POSTs too; only mutations are writes.
		if q, _ := in["query"].(string); path != "/graphql" || strings.HasPrefix(strings.TrimSpace(q), "mutation") {
			f.actors = append(f.actors, r.Method+" "+path+" by "+strings.TrimPrefix(strings.TrimPrefix(a, "Bearer "), "tok-"))
		}
	}
	w.Header().Set("Content-Type", "application/json")
	// The bearer token identifies the user: "tok-<login>" acts as <login>, anything else
	// is "reviewer". OAuth codes "code-<login>" exchange for "tok-<login>".
	login := "reviewer"
	if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer tok-") {
		login = strings.TrimPrefix(a, "Bearer tok-")
	}
	user := map[string]any{"login": login, "id": idFor(login), "name": strings.ToUpper(login[:1]) + login[1:], "avatar_url": ""}
	send := func(v any) { json.NewEncoder(w).Encode(v) }
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.URL.Path == "/login/oauth/authorize":
		// Stand-in for GitHub's consent screen: ?login=<user> picks who signs in (default "reviewer").
		who := r.URL.Query().Get("login")
		if who == "" {
			who = f.defaultLogin
		}
		cb, _ := url.Parse(r.URL.Query().Get("redirect_uri"))
		q := cb.Query()
		q.Set("code", "code-"+who)
		q.Set("state", r.URL.Query().Get("state"))
		cb.RawQuery = q.Encode()
		w.Header().Del("Content-Type")
		http.Redirect(w, r, cb.String(), http.StatusFound)
	case path == "/login/oauth/access_token":
		vals, _ := url.ParseQuery(string(body))
		code := vals.Get("code")
		if rt := vals.Get("refresh_token"); rt != "" {
			f.calls = append(f.calls, "REFRESH "+rt)
			send(map[string]any{"access_token": strings.Replace(rt, "refresh-", "tok-", 1), "refresh_token": rt, "expires_in": 28800})
			return
		}
		if !strings.HasPrefix(code, "code-") {
			send(map[string]any{"error": "bad_verification_code"})
			return
		}
		u := strings.TrimPrefix(code, "code-")
		send(map[string]any{"access_token": "tok-" + u, "refresh_token": "refresh-" + u, "expires_in": f.tokenTTL})
	case path == "/user":
		send(user)
	case path == "/user/repos" && r.Method == "GET":
		names := append([]string(nil), f.catalog...)
		sort.Strings(names)
		repos := []map[string]any{}
		for _, name := range names {
			p := "push"
			if byUser, exists := f.perms[name]; exists {
				if configured, exists := byUser[login]; exists {
					p = configured
				}
			}
			if p != "" {
				repos = append(repos, map[string]any{"id": RepoID(name), "full_name": name, "private": true, "permissions": map[string]bool{p: true}})
			}
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if perPage < 1 || perPage > 100 {
			perPage = 30
		}
		start := min((page-1)*perPage, len(repos))
		end := min(start+perPage, len(repos))
		if end < len(repos) {
			q := r.URL.Query()
			q.Set("page", strconv.Itoa(page+1))
			w.Header().Set("Link", fmt.Sprintf("<http://%s%s?%s>; rel=\"next\"", r.Host, r.URL.Path, q.Encode()))
		}
		send(repos[start:end])
	case path == "/graphql":
		q, _ := in["query"].(string)
		vars, _ := in["variables"].(map[string]any)
		if strings.Contains(q, "FileAsViewed(input") {
			var n int
			fmt.Sscanf(vars["id"].(string), "PR_%d", &n)
			k := fmt.Sprintf("%d:%s:%s", n, login, vars["p"])
			if f.viewed == nil {
				f.viewed = map[string]bool{}
			}
			f.viewed[k] = !strings.Contains(q, "unmarkFileAsViewed")
			send(map[string]any{"data": map[string]any{}})
			return
		}
		if strings.Contains(q, "viewerViewedState") {
			n := int(vars["n"].(float64))
			var nodes []any
			prefix := fmt.Sprintf("%d:%s:", n, login)
			for k, v := range f.viewed {
				if v && strings.HasPrefix(k, prefix) {
					nodes = append(nodes, map[string]any{"path": strings.TrimPrefix(k, prefix), "viewerViewedState": "VIEWED"})
				}
			}
			send(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"files": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes}}}}})
			return
		}
		if strings.Contains(q, "AutoMerge(input") {
			var n int
			fmt.Sscanf(vars["id"].(string), "PR_%d", &n)
			if strings.Contains(q, "enablePullRequestAutoMerge") {
				if vars["h"] != f.headSHA {
					send(map[string]any{"errors": []any{map[string]any{"message": "Expected head OID does not match"}}})
					return
				}
				f.prs[n]["auto_merge"] = map[string]any{"mergeMethod": vars["m"], "commitHeadline": vars["t"], "enabledBy": map[string]any{"login": login}}
			} else {
				delete(f.prs[n], "auto_merge")
			}
			send(map[string]any{"data": map[string]any{}})
			return
		}
		if strings.Contains(q, "autoMergeRequest{") {
			n := int(vars["n"].(float64))
			am := f.prs[n]["auto_merge"]
			send(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"autoMergeRequest": am}}}})
			return
		}
		if strings.Contains(q, "PullRequestReadyForReview") || strings.Contains(q, "convertPullRequestToDraft") {
			var n int
			fmt.Sscanf(vars["id"].(string), "PR_%d", &n)
			f.prs[n]["draft"] = strings.Contains(q, "convertPullRequestToDraft")
			send(map[string]any{"data": map[string]any{}})
			return
		}
		if strings.Contains(q, "resolveReviewThread") || strings.Contains(q, "unresolveReviewThread") {
			f.resolved[vars["id"].(string)] = !strings.Contains(q, "unresolve")
			send(map[string]any{"data": map[string]any{}})
			return
		}
		var nodes []any
		for _, c := range f.rcomments {
			if c["in_reply_to_id"] == nil {
				tid := fmt.Sprintf("T_%v", c["id"])
				nodes = append(nodes, map[string]any{"id": tid, "isResolved": f.resolved[tid], "isOutdated": false,
					"comments": map[string]any{"nodes": []any{map[string]any{"databaseId": c["id"]}}}})
			}
		}
		send(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes}}}}})
	case r.Method == "POST" && len(parts) == 4 && parts[3] == "pulls":
		n := len(f.prs) + 1
		pr := map[string]any{"number": n, "html_url": fmt.Sprintf("https://github.test/o/r/pull/%d", n), "title": in["title"], "body": in["body"],
			"state": "open", "draft": in["draft"], "user": user, "base": map[string]any{"ref": in["base"]}, "head": map[string]any{"ref": in["head"], "sha": f.headSHA},
			"mergeable": true, "mergeable_state": "clean"}
		f.prs[n] = pr
		w.WriteHeader(201)
		send(pr)
	case r.Method == "GET" && len(parts) == 4 && parts[3] == "pulls":
		out := []any{}
		for n := 1; n <= len(f.prs); n++ {
			if f.prs[n]["state"] == "open" {
				out = append(out, f.prs[n])
			}
		}
		send(out)
	case len(parts) == 5 && parts[3] == "pulls" && (r.Method == "GET" || r.Method == "PATCH"):
		var n int
		fmt.Sscan(parts[4], &n)
		pr, ok := f.prs[n]
		if !ok {
			w.WriteHeader(404)
			send(map[string]any{"message": "Not Found"})
			return
		}
		for k, v := range in {
			if k == "base" {
				ref := v
				if m, ok := v.(map[string]any); ok {
					ref = m["ref"]
				}
				pr["base"] = map[string]any{"ref": ref}
				continue
			}
			pr[k] = v
		}
		pr["node_id"] = fmt.Sprintf("PR_%d", n)
		send(pr)
	case len(parts) == 6 && parts[3] == "pulls" && parts[5] == "requested_reviewers":
		var n int
		fmt.Sscan(parts[4], &n)
		pr := f.prs[n]
		users, _ := pr["requested_reviewers"].([]any)
		teams, _ := pr["requested_teams"].([]any)
		rs, _ := in["reviewers"].([]any)
		ts, _ := in["team_reviewers"].([]any)
		if r.Method == "POST" {
			for _, u := range rs {
				if u == pr["user"].(map[string]any)["login"] {
					w.WriteHeader(422)
					send(map[string]any{"message": "Review cannot be requested from pull request author."})
					return
				}
				users = append(users, map[string]any{"login": u})
			}
			for _, t := range ts {
				teams = append(teams, map[string]any{"slug": t})
			}
		} else {
			users = without(users, "login", rs)
			teams = without(teams, "slug", ts)
		}
		pr["requested_reviewers"], pr["requested_teams"] = users, teams
		send(pr)
	case len(parts) == 6 && parts[3] == "issues" && parts[5] == "assignees":
		var n int
		fmt.Sscan(parts[4], &n)
		pr := f.prs[n]
		as, _ := pr["assignees"].([]any)
		in2, _ := in["assignees"].([]any)
		if r.Method == "POST" {
			for _, u := range in2 {
				as = append(as, map[string]any{"login": u})
			}
		} else {
			as = without(as, "login", in2)
		}
		pr["assignees"] = as
		send(pr)
	case len(parts) == 6 && parts[3] == "issues" && parts[5] == "labels" && r.Method == "PUT":
		var n int
		fmt.Sscan(parts[4], &n)
		var ls []any
		json.Unmarshal(body, &ls)
		out := []any{}
		for _, l := range ls {
			out = append(out, map[string]any{"name": l, "color": "ededed"})
		}
		f.prs[n]["labels"] = out
		send(out)
	case len(parts) == 4 && parts[3] == "assignees":
		send([]any{map[string]any{"login": "author"}, map[string]any{"login": "reviewer"}, map[string]any{"login": "carol"}})
	case len(parts) == 4 && parts[3] == "teams":
		send([]any{map[string]any{"slug": "backend", "name": "Backend"}})
	case len(parts) == 4 && parts[3] == "labels":
		send([]any{map[string]any{"name": "bug", "color": "d73a4a"}, map[string]any{"name": "needs-video", "color": "0e8a16"}})
	case len(parts) == 6 && parts[3] == "pulls" && parts[5] == "merge":
		var n int
		fmt.Sscan(parts[4], &n)
		if in["sha"] != f.headSHA {
			w.WriteHeader(409)
			send(map[string]any{"message": "Head branch was modified"})
			return
		}
		f.prs[n]["state"], f.prs[n]["merged"] = "closed", true
		send(map[string]any{"merged": true, "sha": "mergedsha"})
	case len(parts) == 6 && parts[3] == "pulls" && parts[5] == "reviews" && r.Method == "POST":
		// Like GitHub: a PR's author can only comment on it, never approve it or request
		// changes on it.
		var n int
		fmt.Sscan(parts[4], &n)
		if ev, _ := in["event"].(string); ev != "COMMENT" {
			if pr := f.prs[n]; pr != nil {
				if u, _ := pr["user"].(map[string]any); u != nil && u["login"] == login {
					w.WriteHeader(422)
					send(map[string]any{"message": "Unprocessable Entity", "errors": []any{"Can not approve your own pull request"}})
					return
				}
			}
		}
		id := f.id()
		rv := map[string]any{"id": id, "html_url": fmt.Sprintf("https://github.test/review/%d", id), "state": map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[in["event"].(string)],
			"body": in["body"], "commit_id": in["commit_id"], "user": user, "submitted_at": "2026-10-05T10:00:00Z"}
		f.reviews = append(f.reviews, rv)
		cs, _ := in["comments"].([]any)
		for _, c := range cs {
			c := c.(map[string]any)
			cid := f.id()
			f.rcomments = append(f.rcomments, map[string]any{"id": cid, "html_url": fmt.Sprintf("https://github.test/c/%d", cid), "body": c["body"], "path": c["path"],
				"line": c["line"], "side": c["side"], "commit_id": in["commit_id"], "user": user, "pull_request_review_id": id, "created_at": "2026-10-05T10:00:00Z"})
		}
		send(rv)
	case len(parts) == 6 && parts[3] == "pulls" && parts[5] == "reviews":
		send(f.reviews)
	case len(parts) == 8 && parts[3] == "pulls" && parts[5] == "reviews" && parts[7] == "comments":
		var rid int64
		fmt.Sscan(parts[6], &rid)
		var out []any
		for _, c := range f.rcomments {
			if c["pull_request_review_id"] == rid {
				out = append(out, c)
			}
		}
		send(out)
	case len(parts) == 6 && parts[3] == "pulls" && parts[5] == "comments" && r.Method == "POST":
		cid := f.id()
		c := map[string]any{"id": cid, "html_url": fmt.Sprintf("https://github.test/c/%d", cid), "body": in["body"], "user": user, "created_at": "2026-10-05T10:00:00Z"}
		if v, ok := in["in_reply_to"]; ok {
			c["in_reply_to_id"] = v
		} else {
			// Mimic GitHub: only lines inside its diff are accepted.
			if line, _ := in["line"].(float64); line > 1000 {
				w.WriteHeader(422)
				send(map[string]any{"message": "pull_request_review_thread.line must be part of the diff"})
				return
			}
			for _, k := range []string{"path", "line", "side", "commit_id"} {
				c[k] = in[k]
			}
		}
		f.rcomments = append(f.rcomments, c)
		w.WriteHeader(201)
		send(c)
	case len(parts) == 6 && parts[3] == "pulls" && parts[5] == "comments":
		send(f.rcomments)
	case len(parts) == 6 && parts[3] == "issues" && parts[5] == "comments" && r.Method == "POST":
		cid := f.id()
		c := map[string]any{"id": cid, "html_url": fmt.Sprintf("https://github.test/ic/%d", cid), "body": in["body"], "user": user, "created_at": "2026-10-05T10:00:00Z"}
		f.icomments = append(f.icomments, c)
		w.WriteHeader(201)
		send(c)
	case len(parts) == 6 && parts[3] == "issues" && parts[5] == "comments":
		send(f.icomments)
	case r.Method == "GET" && len(parts) == 3 && parts[0] == "repos":
		perm := "push"
		if m, ok := f.perms[parts[1]+"/"+parts[2]]; ok {
			if p, ok := m[login]; ok {
				perm = p
			}
		}
		if perm == "" {
			w.WriteHeader(404)
			send(map[string]any{"message": "Not Found"})
			return
		}
		ps := map[string]bool{}
		for _, l := range []string{"pull", "triage", "push", "maintain", "admin"} {
			ps[l] = true
			if l == perm {
				break
			}
		}
		full := parts[1] + "/" + parts[2]
		id := RepoID(full)
		if x, ok := f.repoIDs[strings.ToLower(full)]; ok {
			id = x
		}
		if nf, ok := f.renamed[strings.ToLower(full)]; ok {
			full = nf
		}
		name := full[strings.Index(full, "/")+1:]
		send(map[string]any{"id": id, "name": name, "full_name": full, "private": true, "permissions": ps})
	case (r.Method == "PATCH" || r.Method == "DELETE") && len(parts) == 6 && (parts[3] == "pulls" || parts[3] == "issues") && parts[4] == "comments":
		var id int64
		fmt.Sscan(parts[5], &id)
		if r.Method == "DELETE" {
			f.rcomments = dropID(f.rcomments, id)
			f.icomments = dropID(f.icomments, id)
			f.edits = append(f.edits, fmt.Sprintf("delete %d", id))
			w.WriteHeader(204)
			return
		}
		for _, list := range [][]map[string]any{f.rcomments, f.icomments} {
			for _, c := range list {
				if fmt.Sprint(c["id"]) == fmt.Sprint(id) {
					c["body"] = in["body"]
					f.edits = append(f.edits, fmt.Sprintf("edit %d: %v", id, in["body"]))
					send(c)
					return
				}
			}
		}
		w.WriteHeader(404)
		send(map[string]any{"message": "Not Found"})
	case f.GitDir != "" && len(parts) >= 6 && parts[3] == "git" && parts[4] == "ref" && r.Method == "GET":
		ref := strings.Join(parts[5:], "/")
		sha, err := f.git("rev-parse", "refs/"+ref)
		if err != nil {
			w.WriteHeader(404)
			send(map[string]any{"message": "Not Found"})
			return
		}
		send(map[string]any{"ref": "refs/" + ref, "object": map[string]any{"sha": sha, "type": "commit"}})
	case f.GitDir != "" && len(parts) >= 6 && parts[3] == "git" && parts[4] == "refs" && r.Method == "PATCH":
		ref := strings.Join(parts[5:], "/")
		cur, _ := f.git("rev-parse", "refs/"+ref)
		nsha := in["sha"].(string)
		if anc, _ := f.git("merge-base", "--is-ancestor", cur, nsha); anc != "" {
			_ = anc
		}
		if _, err := f.git("merge-base", "--is-ancestor", cur, nsha); err != nil && in["force"] != true {
			w.WriteHeader(422)
			send(map[string]any{"message": "Update is not a fast forward"})
			return
		}
		f.git("update-ref", "refs/"+ref, nsha)
		send(map[string]any{"ref": "refs/" + ref, "object": map[string]any{"sha": nsha}})
	case f.GitDir != "" && len(parts) == 6 && parts[3] == "git" && parts[4] == "commits" && r.Method == "GET":
		tree, err := f.git("rev-parse", parts[5]+"^{tree}")
		if err != nil {
			w.WriteHeader(404)
			send(map[string]any{"message": "Not Found"})
			return
		}
		send(map[string]any{"sha": parts[5], "tree": map[string]any{"sha": tree}})
	case f.GitDir != "" && len(parts) == 5 && parts[3] == "git" && parts[4] == "blobs":
		if f.blobs == nil {
			f.blobs = map[string]string{}
		}
		cmd := exec.Command("git", "-C", f.GitDir, "hash-object", "-w", "--stdin")
		cmd.Stdin = strings.NewReader(in["content"].(string))
		out, _ := cmd.Output()
		sha := strings.TrimSpace(string(out))
		w.WriteHeader(201)
		send(map[string]any{"sha": sha})
	case f.GitDir != "" && len(parts) == 5 && parts[3] == "git" && parts[4] == "trees":
		// Build a tree from base_tree plus replaced entries via a temporary index.
		idx := filepath.Join(os.TempDir(), fmt.Sprintf("ghfake-index-%d", f.id()))
		defer os.Remove(idx)
		run := func(args ...string) (string, error) {
			cmd := exec.Command("git", append([]string{"-C", f.GitDir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+idx)
			out, err := cmd.Output()
			return strings.TrimSpace(string(out)), err
		}
		run("read-tree", in["base_tree"].(string))
		for _, e := range in["tree"].([]any) {
			e := e.(map[string]any)
			run("update-index", "--add", "--cacheinfo", fmt.Sprintf("%v,%v,%v", e["mode"], e["sha"], e["path"]))
		}
		sha, _ := run("write-tree")
		w.WriteHeader(201)
		send(map[string]any{"sha": sha})
	case f.GitDir != "" && len(parts) == 5 && parts[3] == "git" && parts[4] == "commits" && r.Method == "POST":
		tree := in["tree"].(string)
		args := []string{"commit-tree", tree, "-m", in["message"].(string)}
		for _, p := range in["parents"].([]any) {
			args = append(args, "-p", p.(string))
		}
		sha, err := f.git(args...)
		if err != nil {
			w.WriteHeader(422)
			send(map[string]any{"message": err.Error()})
			return
		}
		w.WriteHeader(201)
		send(map[string]any{"sha": sha})
	case len(parts) == 6 && parts[5] == "check-runs":
		send(map[string]any{"total_count": 2, "check_runs": []any{
			map[string]any{"id": 1, "name": "build", "status": "completed", "conclusion": "success", "html_url": "https://ci/1", "output": map[string]any{}},
			map[string]any{"id": 2, "name": "lint", "status": "completed", "conclusion": "failure", "html_url": "https://ci/2", "output": map[string]any{"title": "1 error", "annotations_count": 1}},
		}})
	case len(parts) == 6 && parts[3] == "check-runs" && parts[5] == "annotations":
		send([]any{map[string]any{"path": f.annPath, "start_line": f.annLine, "end_line": f.annLine, "annotation_level": "failure", "title": "vet", "message": "unused variable x"}})
	case len(parts) == 6 && parts[5] == "status":
		send(map[string]any{"state": "success", "statuses": []any{map[string]any{"context": "deploy/preview", "state": "pending", "target_url": "https://preview"}}})
	default:
		w.WriteHeader(404)
		send(map[string]any{"message": "not found: " + r.Method + " " + path})
	}
}

func (f *Fake) Called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func without(xs []any, key string, remove []any) []any {
	out := []any{}
	for _, x := range xs {
		keep := true
		for _, r := range remove {
			if x.(map[string]any)[key] == r {
				keep = false
			}
		}
		if keep {
			out = append(out, x)
		}
	}
	return out
}

// Viewed reports whether login marked path viewed on PR n; SetViewed simulates github.com.
func (f *Fake) Viewed(n int, login, path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.viewed[fmt.Sprintf("%d:%s:%s", n, login, path)]
}

func (f *Fake) SetViewed(n int, login, path string, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.viewed == nil {
		f.viewed = map[string]bool{}
	}
	f.viewed[fmt.Sprintf("%d:%s:%s", n, login, path)] = v
}
