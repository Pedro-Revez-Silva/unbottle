package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

type publicFixture struct {
	e                    *wenv
	carol, dan, outsider client
	outsiderBrowser      *browser
	pub, ws, priv        *hosted
	main, secret         string
	missingCommit        string
}

func newPublicFixture(t *testing.T) *publicFixture {
	t.Helper()
	e := newWorkOSEnv(t)
	e.srv.RepoVisibility, e.srv.PublicRepos = true, true
	e.wo.SetName("user_carol", "Carolina", "Quintero")
	e.wo.SetName("user_dan", "Daniela", "Ferreira")
	e.wo.SetName("user_out", "Octavia", "Baptiste")
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	ob, outsider := e.person("user_out", orgBeta, "")
	e.srv.DB.Exec(`UPDATE tenants SET name='Acme Holdings Workspace' WHERE slug='acme'`)
	e.srv.DB.Exec(`UPDATE tenants SET name='Beta Ventures Workspace' WHERE slug='beta'`)
	f := &publicFixture{e: e, carol: carol, dan: dan, outsider: outsider, outsiderBrowser: ob, missingCommit: strings.Repeat("ab", 20)}
	public, err := db.OpenReadOnly(filepath.Join(e.tmp, "unbottle.db"), PublicDBConnections)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { public.Close() })
	e.srv.PublicDB = public
	f.pub = newHosted(t, e, carol, "pub")
	f.main = mustGit(t, f.pub.clone, "", "rev-parse", "HEAD")
	mustGit(t, f.pub.clone, "", "checkout", "-q", "-b", "secret")
	f.secret = f.pub.commit(t, "secret.txt", "classified\n", "secret work")
	mustGit(t, f.pub.clone, "", "tag", "v-secret")
	mustGit(t, f.pub.clone, carol.token, "push", "-q", "origin", "secret", "v-secret")
	mustGit(t, f.pub.clone, "", "checkout", "-q", "main")
	f.ws = newHosted(t, e, carol, "ws")
	f.priv = newHosted(t, e, carol, "priv")
	f.setVisibility(t, "pub", "public")
	f.setVisibility(t, "ws", "workspace")
	return f
}

func (f *publicFixture) setVisibility(t *testing.T, repo, visibility string) {
	t.Helper()
	if code, body := f.carol.raw("PUT", "/api/repos/"+repo+"/access/visibility", map[string]string{"visibility": visibility, "confirm": repo}); code != 204 {
		t.Fatalf("make %s %s: %d %v", repo, visibility, code, body)
	}
}

func (f *publicFixture) configure(t *testing.T, change func(*Server)) {
	t.Helper()
	change(f.e.srv)
	resp, err := http.Get(f.e.ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func publicOn(on bool) func(*Server) { return func(s *Server) { s.PublicRepos = on } }

func visibilityOn(on bool) func(*Server) { return func(s *Server) { s.RepoVisibility = on } }

func (f *publicFixture) id(h *hosted) string { return strconv.FormatInt(h.detail.ID, 10) }

func (f *publicFixture) publicPath(h *hosted, route string) string {
	return "/api/public/repos/" + f.id(h) + route
}

const absentID = "987654"

func (f *publicFixture) gitURL(id string) string { return f.e.ts.URL + "/git/" + id + ".git" }

func (f *publicFixture) publicGitURL(id string) string {
	return f.e.ts.URL + "/public/git/" + id + ".git"
}

type answer struct {
	code   int
	header http.Header
	body   string
}

var plainClient = &http.Client{CheckRedirect: noRedirect, Timeout: 30 * time.Second}

func fetchAnswer(t *testing.T, c *http.Client, method, u string, body []byte, prepare func(*http.Request)) answer {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		t.Fatal(err)
	}
	if prepare != nil {
		prepare(req)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	defer resp.Body.Close()
	a := answer{code: resp.StatusCode, header: resp.Header}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return a
	}
	b, _ := io.ReadAll(resp.Body)
	a.body = string(b)
	return a
}

func (f *publicFixture) anon(path string) answer {
	return fetchAnswer(f.e.t, plainClient, "GET", f.e.ts.URL+path, nil, nil)
}

func withToken(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

var comparedHeaders = []string{"Content-Type", "Content-Disposition", "Content-Security-Policy", "Cache-Control", "X-Content-Type-Options",
	"Referrer-Policy", "WWW-Authenticate", "Retry-After", "Allow", "Vary", "Access-Control-Allow-Origin"}

func cookieNames(h http.Header) string {
	var names []string
	for _, c := range h.Values("Set-Cookie") {
		name, _, _ := strings.Cut(c, "=")
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func answerDiff(a, b answer, replace ...string) string {
	r := strings.NewReplacer(replace...)
	if a.code != b.code {
		return fmt.Sprintf("status %d vs %d", a.code, b.code)
	}
	for _, h := range comparedHeaders {
		if r.Replace(a.header.Get(h)) != r.Replace(b.header.Get(h)) {
			return fmt.Sprintf("%s %q vs %q", h, a.header.Get(h), b.header.Get(h))
		}
	}
	if cookieNames(a.header) != cookieNames(b.header) {
		return fmt.Sprintf("cookies %q vs %q", cookieNames(a.header), cookieNames(b.header))
	}
	if a.code >= 300 && a.code < 400 {
		la, _, _ := strings.Cut(a.header.Get("Location"), "?")
		lb, _, _ := strings.Cut(b.header.Get("Location"), "?")
		if la != lb {
			return fmt.Sprintf("Location %q vs %q", la, lb)
		}
		return ""
	}
	if r.Replace(a.body) != r.Replace(b.body) {
		return fmt.Sprintf("body %q vs %q", a.body, b.body)
	}
	return ""
}

type probe struct {
	method, path     string
	body             []byte
	contentType      string
	readOnly         bool
	content          bool
	contentWithToken bool
}

var wildcard = regexp.MustCompile(`\{([a-z]+)(\.\.\.)?\}`)

func (f *publicFixture) probes(patterns []string) []probe {
	repos := []*hosted{f.pub, f.ws, f.priv}
	var out []probe
	add := func(method, path string) {
		p := probe{method: method, path: path, readOnly: method == "GET" || method == "HEAD"}
		if !p.readOnly {
			p.body, p.contentType = []byte("{}"), "application/json"
		}
		if strings.HasSuffix(path, "/blob") || strings.HasSuffix(path, "/raw") {
			p.path += "?path=README.md"
		}
		p.content = p.readOnly && strings.HasPrefix(path, "/api/public/repos/"+f.id(f.pub)) &&
			(path == "/api/public/repos/"+f.id(f.pub) || strings.HasPrefix(path, "/api/public/repos/"+f.id(f.pub)+"/"))
		out = append(out, p)
	}
	for _, pattern := range patterns {
		method, path, found := strings.Cut(pattern, " ")
		methods := []string{method}
		if !found {
			methods, path = []string{"GET", "POST"}, pattern
		}
		switch {
		case path == "/git/" || path == "/public/git/":
			for _, id := range []string{f.id(f.pub), f.id(f.ws), f.id(f.priv), absentID} {
				base := path + id + ".git"
				public := id == f.id(f.pub) && path == "/public/git/"
				withToken := id == f.id(f.pub) && path == "/git/"
				out = append(out,
					probe{method: "GET", path: base + "/info/refs?service=git-upload-pack", readOnly: true, content: public, contentWithToken: withToken},
					probe{method: "GET", path: base + "/info/refs?service=git-receive-pack", readOnly: true},
					probe{method: "POST", path: base + "/git-upload-pack", body: wantRequest(f.main), contentType: "application/x-git-upload-pack-request", readOnly: true, content: public, contentWithToken: withToken},
					probe{method: "POST", path: base + "/git-receive-pack", body: []byte("0000"), contentType: "application/x-git-receive-pack-request"},
					probe{method: "GET", path: base + "/HEAD", readOnly: true},
					probe{method: "GET", path: base + "/objects/info/packs", readOnly: true})
			}
			continue
		case strings.HasSuffix(path, "/") && path != "/":
			path += "nope"
		}
		var paths []string
		switch {
		case strings.Contains(path, "{repo}"):
			for _, h := range repos {
				paths = append(paths, strings.ReplaceAll(path, "{repo}", h.detail.Name))
			}
			paths = append(paths, strings.ReplaceAll(path, "{repo}", "nope"))
		case strings.HasPrefix(path, "/api/public/repos/{id}"):
			for _, h := range repos {
				paths = append(paths, strings.Replace(path, "{id}", f.id(h), 1))
			}
			paths = append(paths, strings.Replace(path, "{id}", absentID, 1))
		default:
			paths = []string{path}
		}
		for _, p := range paths {
			p = wildcard.ReplaceAllStringFunc(p, func(w string) string {
				if strings.HasPrefix(w, "{branch") {
					return "main"
				}
				return "1"
			})
			for _, m := range methods {
				add(m, p)
			}
		}
	}
	return out
}

type sweepCaller struct {
	name     string
	client   *http.Client
	prepare  func(*http.Request)
	sends    func(probe) bool
	hasToken bool
}

func (f *publicFixture) sweepCallers() []sweepCaller {
	return []sweepCaller{
		{name: "anonymous", client: plainClient, sends: func(probe) bool { return true }},
		{name: "another workspace's token", client: plainClient, prepare: withToken(f.outsider.token), sends: func(p probe) bool { return p.readOnly }, hasToken: true},
		{name: "another workspace's session", client: f.outsiderBrowser.c, sends: func(p probe) bool { return !strings.HasPrefix(p.path, "/auth/") }},
	}
}

func (f *publicFixture) send(t *testing.T, c sweepCaller, p probe, path string) answer {
	t.Helper()
	return fetchAnswer(t, c.client, p.method, f.e.ts.URL+path, p.body, func(r *http.Request) {
		if p.contentType != "" {
			r.Header.Set("Content-Type", p.contentType)
		}
		if c.prepare != nil {
			c.prepare(r)
		}
	})
}

func servedWithoutSignIn(path string) bool {
	return path == "/healthz" || path == "/readyz" || path == "/auth/logout"
}

func TestPublicSurfaceSweepsEveryRoute(t *testing.T) {
	f := newPublicFixture(t)
	patterns := append([]string(nil), f.e.srv.routePatterns...)
	for _, want := range []string{"GET /api/public/repos/{id}", "GET /api/public/repos/{id}/raw", "/git/", "/public/git/", "GET /api/repos/{repo}/tree", "/mcp", "GET /api/events"} {
		found := false
		for _, p := range patterns {
			found = found || p == want
		}
		if !found {
			t.Fatalf("the router's patterns lack %q: %v", want, patterns)
		}
	}
	probes := f.probes(patterns)
	served := map[string]int{}
	for _, c := range f.sweepCallers() {
		for _, p := range probes {
			if !c.sends(p) {
				continue
			}
			f.configure(t, publicOn(true))
			on := f.send(t, c, p, p.path)
			f.configure(t, publicOn(false))
			off := f.send(t, c, p, p.path)
			f.configure(t, publicOn(true))
			label := c.name + " " + p.method + " " + p.path
			if !p.content && !(p.contentWithToken && c.hasToken) {
				if d := answerDiff(on, off); d != "" {
					t.Errorf("%s changes with public repositories on: %s", label, d)
				}
				if c.name == "anonymous" && on.code < 300 && !servedWithoutSignIn(p.path) {
					t.Errorf("%s answers %d without credentials: %.200s", label, on.code, on.body)
				}
				continue
			}
			if on.code != 200 || on.body == "" {
				t.Errorf("%s: no published content: %d %q", label, on.code, on.body)
			}
			absent := f.send(t, c, p, strings.Replace(p.path, "/"+f.id(f.pub), "/"+absentID, 1))
			if d := answerDiff(off, absent); d != "" {
				t.Errorf("%s with public repositories off differs from an absent repository: %s", label, d)
			}
			served[c.name]++
		}
	}
	for _, c := range f.sweepCallers() {
		want := 9
		if c.hasToken {
			want = 11
		}
		if served[c.name] != want {
			t.Errorf("%s: %d routes answered with published content, want %d: the 7 public reads, the public Git address's 2 upload-pack routes and, with a token, the ordinary address's 2", c.name, served[c.name], want)
		}
	}
}

var publicReads = []string{"", "/refs", "/resolve?revision=main", "/tree", "/blob?path=README.md", "/raw?path=README.md", "/history"}

func TestPublicNamespaceAnswersHiddenAsAbsent(t *testing.T) {
	f := newPublicFixture(t)
	for _, route := range publicReads {
		absent := f.anon("/api/public/repos/" + absentID + route)
		if absent.code != 404 {
			t.Fatalf("absent %q: %d %s", route, absent.code, absent.body)
		}
		for _, id := range []string{f.id(f.ws), f.id(f.priv), "0", "-1", "abc", "0" + f.id(f.pub), "+" + f.id(f.pub)} {
			if d := answerDiff(f.anon("/api/public/repos/"+id+route), absent); d != "" {
				t.Errorf("repository %s%s: %s", id, route, d)
			}
		}
		for _, off := range []*bool{&f.e.srv.PublicRepos, &f.e.srv.RepoVisibility} {
			*off = false
			got := f.anon(f.publicPath(f.pub, route))
			*off = true
			if d := answerDiff(got, absent); d != "" {
				t.Errorf("public repository %s with a setting off: %s", route, d)
			}
		}
		if got := f.anon(f.publicPath(f.pub, route)); got.code != 200 {
			t.Fatalf("public %q: %d %s", route, got.code, got.body)
		}
	}
	pairs := []struct{ route, hidden, missing string }{
		{"/resolve?revision=%s", "secret", "nosuch"},
		{"/resolve?revision=%s", "refs/heads/secret", "refs/heads/nosuch"},
		{"/resolve?revision=%s", "v-secret", "v-nosuch"},
		{"/resolve?revision=%s", "refs/tags/v-secret", "refs/tags/v-nosuch"},
		{"/resolve?revision=%s", f.secret, f.missingCommit},
		{"/tree?revision=%s", "secret", "nosuch"},
		{"/tree?revision=%s", f.secret, f.missingCommit},
		{"/blob?path=README.md&revision=%s", "secret", "nosuch"},
		{"/blob?path=secret.txt&revision=%s", f.secret, f.missingCommit},
		{"/raw?path=secret.txt&revision=%s", f.secret, f.missingCommit},
		{"/raw?path=README.md&revision=%s", "v-secret", "v-nosuch"},
		{"/history?revision=%s", "secret", "nosuch"},
		{"/history?revision=%s", f.secret, f.missingCommit},
		{"/blob?path=%s", "secret.txt", "nosuch.txt"},
		{"/raw?path=%s", "secret.txt", "nosuch.txt"},
		{"/tree?path=%s", "secret.txt", "nosuch.txt"},
		{"/history?path=%s", "secret.txt", "nosuch.txt"},
		{"/blob?revision=main&path=%s", "secret.txt", "nosuch.txt"},
	}
	for _, p := range pairs {
		hidden := f.anon(f.publicPath(f.pub, fmt.Sprintf(p.route, p.hidden)))
		missing := f.anon(f.publicPath(f.pub, fmt.Sprintf(p.route, p.missing)))
		if hidden.code == 200 && strings.Contains(hidden.body, "classified") {
			t.Errorf("%s with %s served the unpublished content", p.route, p.hidden)
		}
		if d := answerDiff(hidden, missing, p.hidden, "<x>", p.missing, "<x>"); d != "" {
			t.Errorf("%s: %s and %s differ: %s", p.route, p.hidden, p.missing, d)
		}
	}
}

func TestPublicNamespaceIsReadOnly(t *testing.T) {
	f := newPublicFixture(t)
	for _, route := range append(publicReads, "/branches", "/published-branches", "/access/visibility") {
		for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
			var answers []answer
			for _, id := range []string{f.id(f.pub), f.id(f.priv), absentID} {
				answers = append(answers, fetchAnswer(t, plainClient, method, f.e.ts.URL+"/api/public/repos/"+id+route, []byte("{}"), withToken(f.carol.token)))
			}
			if answers[0].code != 405 || answers[0].header.Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s: %d %v", method, route, answers[0].code, answers[0].header)
			}
			for _, a := range answers[1:] {
				if d := answerDiff(answers[0], a); d != "" {
					t.Errorf("%s %s differs by repository: %s", method, route, d)
				}
			}
		}
	}
	head := fetchAnswer(t, plainClient, "HEAD", f.e.ts.URL+f.publicPath(f.pub, "/raw?path=README.md"), nil, nil)
	if head.code != 200 || head.body != "" || head.header.Get("Content-Length") != strconv.Itoa(len("# pub\n")) {
		t.Fatalf("HEAD raw: %d %q %v", head.code, head.body, head.header)
	}
	if code := f.carol.do("GET", "/api/repos/pub/refs", nil, nil); code != 200 {
		t.Fatalf("members' routes: %d", code)
	}
	if got := refOf(t, f.e, "pub", "secret"); got != f.secret {
		t.Fatalf("secret moved to %s", got)
	}
}

func TestPublicRepositoryOverGitWithoutCredentials(t *testing.T) {
	f := newPublicFixture(t)
	work := t.TempDir()
	public, absentURL := f.publicGitURL(f.id(f.pub)), f.publicGitURL(absentID)
	published := f.main + "\tHEAD\n" + f.main + "\trefs/heads/main"
	if out := mustGit(t, work, "", "ls-remote", public); out != published {
		t.Fatalf("anonymous ls-remote: %q", out)
	}
	mustGit(t, work, "", "clone", "-q", public, "anon")
	d := filepath.Join(work, "anon")
	if refs := mustGit(t, d, "", "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main\nrefs/remotes/origin/HEAD\nrefs/remotes/origin/main" {
		t.Fatalf("cloned refs: %q", refs)
	}
	if got := mustGit(t, d, "", "rev-parse", "HEAD"); got != f.main {
		t.Fatalf("cloned main at %s, published at %s", got, f.main)
	}
	if _, err := gitAuth(t, d, "", "cat-file", "-e", f.secret); err == nil {
		t.Fatal("the anonymous clone holds the unpublished commit")
	}
	hidden, herr := gitAuth(t, d, "", "fetch", "-q", "origin", f.secret)
	missing, merr := gitAuth(t, d, "", "fetch", "-q", "origin", f.missingCommit)
	if herr == nil || merr == nil || strings.ReplaceAll(hidden, f.secret, "<sha>") != strings.ReplaceAll(missing, f.missingCommit, "<sha>") {
		t.Fatalf("anonymous fetch by ID: %v %q vs %v %q", herr, hidden, merr, missing)
	}
	if out := mustGit(t, t.TempDir(), f.carol.token, "ls-remote", public); out != published {
		t.Errorf("the owner's token at the public address: %q", out)
	}

	mustGit(t, d, "", "checkout", "-q", "-b", "mine")
	writeFile(t, d, "x.txt", "x\n")
	mustGit(t, d, "", "add", "-A")
	mustGit(t, d, "", "commit", "-qm", "anonymous")
	pushed, perr := gitAuth(t, d, "", "push", public, "HEAD:refs/heads/main")
	if perr == nil || !strings.Contains(pushed, "serves clone and fetch only") {
		t.Fatalf("anonymous push to the public address: %v %q", perr, pushed)
	}
	for _, u := range []string{absentURL, f.publicGitURL(f.id(f.priv)), f.publicGitURL(f.id(f.ws))} {
		if out, err := gitAuth(t, d, "", "push", u, "HEAD:refs/heads/main"); err == nil || strings.ReplaceAll(out, u, "<u>") != strings.ReplaceAll(pushed, public, "<u>") {
			t.Errorf("push to %s: %v %q", u, err, out)
		}
	}
	if out, err := gitAuth(t, d, f.carol.token, "push", public, "HEAD:refs/heads/main"); err == nil || out != pushed {
		t.Errorf("the owner's push to the public address: %v %q", err, out)
	}
	if got := refOf(t, f.e, "pub", "main"); got != f.main {
		t.Fatalf("main moved to %s", got)
	}
	pushProbes := []struct{ method, path string }{{"GET", "/info/refs?service=git-receive-pack"}, {"POST", "/git-receive-pack"}}
	for _, owner := range []bool{false, true} {
		for _, p := range pushProbes {
			var body []byte
			if p.method == "POST" {
				body = []byte("0000")
			}
			prepare := func(r *http.Request) {
				r.Header.Set("Content-Type", "application/x-git-receive-pack-request")
				if owner {
					withToken(f.carol.token)(r)
				}
			}
			want := fetchAnswer(t, plainClient, p.method, public+p.path, body, prepare)
			if want.code != 403 || want.header.Get("WWW-Authenticate") != "" || !strings.Contains(want.body, "serves clone and fetch only") {
				t.Fatalf("%s %s at the public address: %d %v %q", p.method, p.path, want.code, want.header, want.body)
			}
			for _, id := range []string{f.id(f.ws), f.id(f.priv), absentID, "0", "abc"} {
				if d := answerDiff(fetchAnswer(t, plainClient, p.method, f.publicGitURL(id)+p.path, body, prepare), want); d != "" {
					t.Errorf("%s %s at the public address of %s: %s", p.method, p.path, id, d)
				}
			}
			f.configure(t, publicOn(false))
			if d := answerDiff(fetchAnswer(t, plainClient, p.method, public+p.path, body, prepare), want); d != "" {
				t.Errorf("%s %s at the public address with public repositories off: %s", p.method, p.path, d)
			}
			f.configure(t, publicOn(true))
		}
	}

	notPublic := func(label, u string) {
		t.Helper()
		out, err := gitAuth(t, t.TempDir(), "", "ls-remote", u)
		want, werr := gitAuth(t, t.TempDir(), "", "ls-remote", absentURL)
		if err == nil || werr == nil || strings.ReplaceAll(out, u, "<u>") != strings.ReplaceAll(want, absentURL, "<u>") {
			t.Errorf("%s: %v %q vs %q", label, err, out, want)
		}
		for _, path := range []string{"/info/refs?service=git-upload-pack", "/git-upload-pack"} {
			method, body := "GET", []byte(nil)
			if path == "/git-upload-pack" {
				method, body = "POST", wantRequest(f.main)
			}
			for _, token := range []string{"", f.carol.token} {
				prepare := func(r *http.Request) {
					r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
					if token != "" {
						withToken(token)(r)
					}
				}
				got := fetchAnswer(t, plainClient, method, u+path, body, prepare)
				absent := fetchAnswer(t, plainClient, method, absentURL+path, body, func(r *http.Request) {
					r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
				})
				if got.code != 404 || got.body != "repository not found\n" || answerDiff(got, absent) != "" {
					t.Errorf("%s %s: %d %q vs %d %q", label, path, got.code, got.body, absent.code, absent.body)
				}
			}
		}
	}
	notPublic("workspace-visible", f.publicGitURL(f.id(f.ws)))
	notPublic("private", f.publicGitURL(f.id(f.priv)))
	f.configure(t, publicOn(false))
	notPublic("public with public repositories off", public)
	f.configure(t, publicOn(true))
	f.configure(t, visibilityOn(false))
	notPublic("public with repository visibility off", public)
	f.configure(t, visibilityOn(true))
}

func TestOrdinaryGitAddressChallengesEveryRequestWithoutCredentials(t *testing.T) {
	f := newPublicFixture(t)
	probes := []struct {
		method, path, contentType string
		body                      []byte
	}{
		{"GET", "/info/refs?service=git-upload-pack", "", nil},
		{"GET", "/info/refs?service=git-receive-pack", "", nil},
		{"POST", "/git-upload-pack", "application/x-git-upload-pack-request", wantRequest(f.main)},
		{"POST", "/git-receive-pack", "application/x-git-receive-pack-request", []byte("0000")},
	}
	for _, p := range probes {
		prepare := func(r *http.Request) {
			if p.contentType != "" {
				r.Header.Set("Content-Type", p.contentType)
			}
		}
		want := fetchAnswer(t, plainClient, p.method, f.gitURL(absentID)+p.path, p.body, prepare)
		if want.code != 401 || want.header.Get("WWW-Authenticate") != `Basic realm="Unbottle", charset="UTF-8"` ||
			want.body != "authentication required: use an Unbottle API token as the password\n" {
			t.Fatalf("%s %s without credentials: %d %v %q", p.method, p.path, want.code, want.header, want.body)
		}
		for _, id := range []string{f.id(f.pub), f.id(f.ws), f.id(f.priv)} {
			for _, c := range []*http.Client{plainClient, f.outsiderBrowser.c} {
				if d := answerDiff(fetchAnswer(t, c, p.method, f.gitURL(id)+p.path, p.body, prepare), want); d != "" {
					t.Errorf("%s %s of repository %s without credentials: %s", p.method, p.path, id, d)
				}
			}
		}
	}
	out, err := gitAuth(t, t.TempDir(), "", "ls-remote", f.pub.url)
	if err == nil || !strings.Contains(out, "could not read Username") {
		t.Fatalf("an anonymous ls-remote of the ordinary address: %v %q", err, out)
	}
}

func TestOrdinaryGitAddressWithCredentialsIsUnchanged(t *testing.T) {
	f := newPublicFixture(t)
	_, reader := f.e.person("user_rita", orgAcme, "")
	_, writer := f.e.person("user_will", orgAcme, "")
	for wid, p := range map[string]string{"user_rita": "read", "user_will": "write"} {
		if code := f.carol.do("PUT", fmt.Sprintf("/api/repos/pub/access/grants/%d", f.e.uid(wid)), map[string]string{"permission": p}, nil); code != 204 {
			t.Fatalf("grant %s %s: %d", wid, p, code)
		}
	}
	full := f.main + "\tHEAD\n" + f.main + "\trefs/heads/main\n" + f.secret + "\trefs/heads/secret\n" + f.secret + "\trefs/tags/v-secret"
	published := f.main + "\tHEAD\n" + f.main + "\trefs/heads/main"
	for _, c := range []struct {
		label, token, want string
	}{
		{"a reader", reader.token, full},
		{"a writer", writer.token, full},
		{"a member without a grant", f.dan.token, published},
		{"another workspace's token", f.outsider.token, published},
	} {
		if out := mustGit(t, t.TempDir(), c.token, "ls-remote", f.pub.url); out != c.want {
			t.Errorf("%s's ls-remote of the ordinary address: %q, want %q", c.label, out, c.want)
		}
	}

	work := t.TempDir()
	mustGit(t, work, writer.token, "clone", "-q", f.pub.url, "w")
	d := filepath.Join(work, "w")
	mustGit(t, d, "", "checkout", "-q", "-b", "feature")
	writeFile(t, d, "feature.txt", "feature\n")
	mustGit(t, d, "", "add", "-A")
	mustGit(t, d, "", "commit", "-qm", "feature")
	tip := mustGit(t, d, "", "rev-parse", "HEAD")
	for _, c := range []struct {
		label, token, refusal string
	}{
		{"a reader", reader.token, "you need write access to push to pub"},
		{"a member without a grant", f.dan.token, "you need write access to push to pub"},
		{"another workspace's token", f.outsider.token, "repository not found"},
	} {
		if out, err := gitAuth(t, d, c.token, "push", f.pub.url, "HEAD:refs/heads/feature"); err == nil || !strings.Contains(out, c.refusal) {
			t.Errorf("%s's push: %v %q, want %q", c.label, err, out, c.refusal)
		}
	}
	mustGit(t, d, writer.token, "push", "-q", f.pub.url, "HEAD:refs/heads/feature")
	if got := refOf(t, f.e, "pub", "feature"); got != tip {
		t.Fatalf("the writer's push left feature at %q, want %s", got, tip)
	}

	for _, p := range []string{"/info/refs?service=git-upload-pack", "/info/refs?service=git-receive-pack"} {
		want := fetchAnswer(t, plainClient, "GET", f.gitURL(absentID)+p, nil, withToken("ubt_not_a_token"))
		if want.code != 401 || want.header.Get("WWW-Authenticate") == "" || want.body != "invalid, expired or revoked token\n" {
			t.Fatalf("an invalid token at %s: %d %v %q", p, want.code, want.header, want.body)
		}
		for _, id := range []string{f.id(f.pub), f.id(f.priv)} {
			if d := answerDiff(fetchAnswer(t, plainClient, "GET", f.gitURL(id)+p, nil, withToken("ubt_not_a_token")), want); d != "" {
				t.Errorf("an invalid token for repository %s at %s: %s", id, p, d)
			}
		}
	}
}

func (f *publicFixture) assertAbsent(t *testing.T, label string) {
	t.Helper()
	for _, route := range publicReads {
		if d := answerDiff(f.anon(f.publicPath(f.pub, route)), f.anon("/api/public/repos/"+absentID+route)); d != "" {
			t.Errorf("%s: %s answers unlike an absent repository: %s", label, route, d)
		}
	}
	public, absentURL := f.publicGitURL(f.id(f.pub)), f.publicGitURL(absentID)
	out, err := gitAuth(t, t.TempDir(), "", "ls-remote", public)
	want, _ := gitAuth(t, t.TempDir(), "", "ls-remote", absentURL)
	if err == nil || !strings.Contains(out, "not found") || strings.ReplaceAll(out, public, "<u>") != strings.ReplaceAll(want, absentURL, "<u>") {
		t.Errorf("%s: anonymous ls-remote %v %q", label, err, out)
	}
}

func (f *publicFixture) assertPublic(t *testing.T, label string) {
	t.Helper()
	if got := f.anon(f.publicPath(f.pub, "/blob?path=README.md")); got.code != 200 || !strings.Contains(got.body, "# pub") {
		t.Fatalf("%s: %d %s", label, got.code, got.body)
	}
}

func TestEveryWayOutOfPublicIsImmediate(t *testing.T) {
	f := newPublicFixture(t)
	e := f.e
	mustGit(t, f.pub.clone, "", "checkout", "-q", "-b", "release")
	release := f.pub.commit(t, "release.txt", "shipped\n", "release")
	mustGit(t, f.pub.clone, f.carol.token, "push", "-q", "origin", "release")
	if code, body := f.carol.raw("POST", "/api/repos/pub/published-branches", map[string]any{"name": "release", "expectedRevision": release}); code != 201 {
		t.Fatalf("publish release: %d %v", code, body)
	}
	if got := f.anon(f.publicPath(f.pub, "/blob?revision=release&path=release.txt")); got.code != 200 {
		t.Fatalf("published release: %d %s", got.code, got.body)
	}
	if code := f.carol.do("DELETE", "/api/repos/pub/published-branches/release", nil, nil); code != 204 {
		t.Fatalf("withdraw release: %d", code)
	}
	withdrawn := f.anon(f.publicPath(f.pub, "/blob?revision=release&path=release.txt"))
	if d := answerDiff(withdrawn, f.anon(f.publicPath(f.pub, "/blob?revision=nosuch&path=release.txt")), "release", "<b>", "nosuch", "<b>"); d != "" {
		t.Errorf("a withdrawn branch: %s", d)
	}
	if out := mustGit(t, t.TempDir(), "", "ls-remote", f.publicGitURL(f.id(f.pub))); strings.Contains(out, "release") || !strings.Contains(out, "refs/heads/main") {
		t.Errorf("ls-remote after withdrawing: %q", out)
	}

	f.setVisibility(t, "pub", "workspace")
	f.assertAbsent(t, "workspace")
	if code := f.dan.do("GET", "/api/repos/pub/blob?path=README.md", nil, nil); code != 200 {
		t.Fatalf("workspace members lost the published view: %d", code)
	}
	f.setVisibility(t, "pub", "public")
	f.assertPublic(t, "public again")
	f.setVisibility(t, "pub", "private")
	f.assertAbsent(t, "private")
	f.setVisibility(t, "pub", "public")
	f.assertPublic(t, "public from private")

	f.configure(t, publicOn(false))
	f.assertAbsent(t, "public repositories off")
	f.configure(t, publicOn(true))
	f.assertPublic(t, "public repositories on again")
	f.configure(t, visibilityOn(false))
	f.assertAbsent(t, "repository visibility off")
	f.configure(t, visibilityOn(true))
	f.assertPublic(t, "repository visibility on again")

	tx, err := e.srv.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	tx.Exec(`UPDATE repos SET visibility='private', published_store='' WHERE id=?`, f.pub.detail.ID)
	tx.Exec(`DELETE FROM published_branches WHERE repo_id=?`, f.pub.detail.ID)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.assertAbsent(t, "adopt-repo's reset")
}

func TestPublicVisibilitySwitch(t *testing.T) {
	f := newPublicFixture(t)
	e := f.e
	before := audited(t, e.srv, "repo.visibility_changed")
	var access map[string]any
	f.carol.do("GET", "/api/repos/ws/access", nil, &access)
	if access["publicAvailable"] != true || access["visibility"] != "workspace" {
		t.Fatalf("access: %v", access)
	}
	if code, body := f.carol.raw("PUT", "/api/repos/ws/access/visibility", map[string]string{"visibility": "public", "confirm": "nope"}); code != 400 {
		t.Fatalf("confirmation: %d %v", code, body)
	}
	if code, body := f.dan.raw("PUT", "/api/repos/ws/access/visibility", map[string]string{"visibility": "public", "confirm": "ws"}); code == 204 {
		t.Fatalf("a member without a grant made ws public: %v", body)
	}
	e.gh.SetPermission("o/app", "alice", "admin")
	_, alice := e.person("user_alice", orgAcme, "alice")
	if code, body := alice.raw("PUT", "/api/repos/app/access/visibility", map[string]string{"visibility": "public", "confirm": "app"}); code != 409 {
		t.Fatalf("a GitHub mirror made public: %d %v", code, body)
	}

	f.configure(t, publicOn(false))
	if code, body := f.carol.raw("PUT", "/api/repos/ws/access/visibility", map[string]string{"visibility": "public", "confirm": "ws"}); code != 400 || body["reason"] != "public_repos_disabled" {
		t.Fatalf("public while off: %d %v", code, body)
	}
	f.carol.do("GET", "/api/repos/ws/access", nil, &access)
	if access["publicAvailable"] != false {
		t.Fatalf("access while off: %v", access)
	}
	var members []map[string]any
	if code := f.dan.do("GET", "/api/repos", nil, &members); code != 200 {
		t.Fatalf("list: %d", code)
	}
	if code := f.dan.do("GET", "/api/repos/pub/blob?path=README.md", nil, nil); code != 200 {
		t.Fatalf("a public repository with public repositories off isn't workspace-readable: %d", code)
	}
	f.setVisibility(t, "pub", "workspace")
	f.configure(t, publicOn(true))

	f.setVisibility(t, "ws", "public")
	if code, body := f.carol.raw("PUT", "/api/repos/ws/access/visibility", map[string]string{"visibility": "public", "confirm": "ws"}); code != 409 {
		t.Fatalf("switching twice: %d %v", code, body)
	}
	if got := f.anon(f.publicPath(f.ws, "/blob?path=README.md")); got.code != 200 || !strings.Contains(got.body, "# ws") {
		t.Fatalf("ws made public: %d %s", got.code, got.body)
	}
	f.setVisibility(t, "priv", "public")
	var refs struct {
		Branches []map[string]any `json:"branches"`
	}
	if got := f.anon(f.publicPath(f.priv, "/refs")); got.code != 200 || !strings.Contains(got.body, `"name":"main"`) || strings.Count(got.body, `"name":`) != 1 {
		t.Fatalf("private made public publishes only its default branch: %d %s %v", got.code, got.body, refs)
	}
	if n := audited(t, e.srv, "repo.visibility_changed") - before; n != 3 {
		t.Fatalf("%d visibility changes audited, want 3", n)
	}
	var detail string
	e.srv.DB.QueryRow(`SELECT detail FROM audit_log WHERE action='repo.visibility_changed' ORDER BY id DESC LIMIT 1`).Scan(&detail)
	if !strings.Contains(detail, `"to":"public"`) || !strings.Contains(detail, `"from":"private"`) {
		t.Fatalf("audit detail: %s", detail)
	}
	if code := f.carol.do("POST", "/api/repos/priv/published-branches", map[string]any{"name": "main", "expectedRevision": mustGit(t, f.priv.clone, "", "rev-parse", "HEAD")}, nil); code != 200 {
		t.Fatalf("publishing in a public repository: %d", code)
	}
}

func TestPublicAnswersAreTheSameForEveryCaller(t *testing.T) {
	f := newPublicFixture(t)
	routes := append([]string{}, publicReads...)
	routes = append(routes, "/resolve?revision=secret", "/tree?revision="+f.secret, "/blob?path=nosuch", "/history?limit=1", "/nope")
	callers := []struct {
		name    string
		client  *http.Client
		prepare func(*http.Request)
	}{
		{"another workspace's token", plainClient, withToken(f.outsider.token)},
		{"another workspace's session", f.outsiderBrowser.c, nil},
		{"a member without a grant", plainClient, withToken(f.dan.token)},
		{"the repository's administrator", plainClient, withToken(f.carol.token)},
		{"an invalid token", plainClient, withToken("ubt_not_a_token")},
	}
	for _, h := range []*hosted{f.pub, f.ws, f.priv} {
		for _, route := range routes {
			path := f.publicPath(h, route)
			want := f.anon(path)
			for _, c := range callers {
				got := fetchAnswer(t, c.client, "GET", f.e.ts.URL+path, nil, c.prepare)
				if d := answerDiff(got, want); d != "" {
					t.Errorf("%s on %s: %s", c.name, path, d)
				}
			}
		}
	}
}

func holdPublicGit(t *testing.T, f *publicFixture) func() {
	t.Helper()
	var writers []*io.PipeWriter
	done := make(chan struct{}, publicGitConcurrency)
	for range publicGitConcurrency {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		req, _ := http.NewRequest("POST", f.publicGitURL(f.id(f.pub))+"/git-upload-pack", pr)
		req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
		go func() {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			done <- struct{}{}
		}()
	}
	release := sync.OnceFunc(func() {
		for _, w := range writers {
			w.CloseWithError(io.ErrUnexpectedEOF)
		}
		for range publicGitConcurrency {
			<-done
		}
	})
	t.Cleanup(release)
	deadline := time.Now().Add(20 * time.Second)
	for len(f.e.srv.publicGitSlots) < publicGitConcurrency {
		if time.Now().After(deadline) {
			t.Fatalf("public Git requests hold %d of %d slots", len(f.e.srv.publicGitSlots), publicGitConcurrency)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return release
}

func holdPublicReads(t *testing.T, f *publicFixture) func() []int {
	t.Helper()
	gate := make(chan struct{})
	entered := make(chan struct{}, publicReadConcurrency)
	hook := func(_ context.Context, stage string) {
		if stage != "read" {
			return
		}
		entered <- struct{}{}
		<-gate
	}
	f.e.srv.publicHook.Store(&hook)
	codes := make(chan int, publicReadConcurrency)
	for range publicReadConcurrency {
		go func() {
			resp, err := http.Get(f.e.ts.URL + f.publicPath(f.pub, "/tree"))
			if err != nil {
				codes <- 0
				return
			}
			resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	timeout := time.After(20 * time.Second)
	for range publicReadConcurrency {
		select {
		case <-entered:
		case <-timeout:
			t.Fatal("anonymous reads did not reach their slots")
		}
	}
	return func() []int {
		f.e.srv.publicHook.Store(nil)
		close(gate)
		var out []int
		for range publicReadConcurrency {
			out = append(out, <-codes)
		}
		return out
	}
}

func (f *publicFixture) membersAreServedPromptly(t *testing.T, label string) {
	t.Helper()
	if out := mustGit(t, t.TempDir(), f.dan.token, "ls-remote", f.pub.url); !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("%s: member ls-remote %q", label, out)
	}
	mustGit(t, t.TempDir(), f.carol.token, "clone", "-q", f.priv.url, "c")
	if code := f.carol.do("GET", "/api/repos/pub/tree", nil, nil); code != 200 {
		t.Fatalf("%s: member tree %d", label, code)
	}
	if code := f.dan.do("GET", "/api/repos/pub/blob?path=README.md", nil, nil); code != 200 {
		t.Fatalf("%s: member blob %d", label, code)
	}
}

func TestPublicTrafficCannotStarveMembers(t *testing.T) {
	f := newPublicFixture(t)
	defer publicLookupBudget.set(publicLookupBudget.set(time.Hour))
	release := holdPublicGit(t, f)
	if n := len(f.e.srv.gitSlots); n != 0 {
		t.Fatalf("anonymous Git requests took %d member slots", n)
	}
	looked := make(chan time.Time, 1)
	afterLookup := func(_ context.Context, stage string) {
		if stage == "repository" {
			looked <- time.Now()
		}
	}
	f.e.srv.publicHook.Store(&afterLookup)
	busy := fetchAnswer(t, plainClient, "GET", f.publicGitURL(f.id(f.pub))+"/info/refs?service=git-upload-pack", nil, nil)
	answered := time.Now()
	f.e.srv.publicHook.Store(nil)
	var admitted time.Time
	select {
	case admitted = <-looked:
	default:
		t.Fatalf("anonymous Git over the cap never finished its lookup: %d %q", busy.code, busy.body)
	}
	took := answered.Sub(admitted)
	if busy.code != 503 || busy.header.Get("Retry-After") != publicGitRetryAfter || took > 10*time.Second {
		t.Fatalf("anonymous Git over the cap: %d %v %q after %s", busy.code, busy.header, busy.body, took)
	}
	if got := f.anon(f.publicPath(f.pub, "/tree")); got.code != 200 {
		t.Fatalf("anonymous REST while anonymous Git is full: %d", got.code)
	}
	f.membersAreServedPromptly(t, "anonymous Git at its cap")
	release()

	finish := holdPublicReads(t, f)
	over := f.anon(f.publicPath(f.pub, "/tree"))
	if over.code != 503 || over.header.Get("Retry-After") != publicReadRetryAfter || !strings.Contains(over.body, `"reason":"busy"`) {
		t.Fatalf("anonymous REST over the cap: %d %v %s", over.code, over.header, over.body)
	}
	if out := mustGit(t, t.TempDir(), "", "ls-remote", f.publicGitURL(f.id(f.pub))); !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("anonymous Git while anonymous REST is full: %q", out)
	}
	f.membersAreServedPromptly(t, "anonymous REST at its cap")
	for _, code := range finish() {
		if code != 200 {
			t.Fatalf("a held anonymous read answered %d", code)
		}
	}
	if got := f.anon(f.publicPath(f.pub, "/tree")); got.code != 200 {
		t.Fatalf("after the held reads: %d", got.code)
	}
}

func TestPublicResponsesCarryNothingAboutCallerOrWorkspace(t *testing.T) {
	f := newPublicFixture(t)
	e := f.e
	var forbidden []string
	addRows := func(q string) {
		rows, err := e.srv.DB.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			rows.Scan(&v)
			if len(v) >= 4 {
				forbidden = append(forbidden, v)
			}
		}
	}
	for _, q := range []string{
		`SELECT COALESCE(name,'') FROM users`, `SELECT COALESCE(email,'') FROM users`, `SELECT COALESCE(login,'') FROM users`,
		`SELECT COALESCE(workos_user_id,'') FROM users`, `SELECT slug FROM tenants`, `SELECT name FROM tenants`,
		`SELECT COALESCE(workos_org_id,'') FROM tenants`, `SELECT mirror FROM repos`, `SELECT published_store FROM repos`,
	} {
		addRows(q)
	}
	forbidden = append(forbidden, e.srv.MirrorRoot, e.tmp, "mirrors/", "published/", "publishedBy", "publishedAt", "Carolina", "Quintero",
		"Octavia", "example.test", f.carol.token, f.outsider.token, "secret work", "classified")
	if len(forbidden) < 20 {
		t.Fatalf("too few forbidden values: %v", forbidden)
	}
	callers := []struct {
		name    string
		client  *http.Client
		prepare func(*http.Request)
	}{
		{"anonymous", plainClient, nil},
		{"another workspace's token", plainClient, withToken(f.outsider.token)},
		{"another workspace's session", f.outsiderBrowser.c, nil},
		{"the administrator", plainClient, withToken(f.carol.token)},
	}
	var paths []string
	for _, route := range append(publicReads, "/resolve?revision=secret", "/tree?revision="+f.main, "/blob?path=src/app.go", "/raw?path=src&inline=1",
		"/history?limit=1", "/blob?revision=secret&path=secret.txt", "/branches", "/nope") {
		paths = append(paths, f.publicPath(f.pub, route), f.publicPath(f.priv, route))
	}
	paths = append(paths, "/api/public/nope")
	check := func(label string, a answer) {
		t.Helper()
		if a.header.Get("Cache-Control") != "no-store" || a.header.Get("X-Content-Type-Options") != "nosniff" || len(a.header.Values("Set-Cookie")) > 0 {
			t.Errorf("%s: headers %v", label, a.header)
		}
		for name, values := range a.header {
			for _, v := range values {
				for _, bad := range forbidden {
					if strings.Contains(strings.ToLower(v), strings.ToLower(bad)) {
						t.Errorf("%s: header %s carries %q: %q", label, name, bad, v)
					}
				}
			}
		}
		for _, bad := range forbidden {
			if strings.Contains(strings.ToLower(a.body), strings.ToLower(bad)) {
				t.Errorf("%s: body carries %q: %s", label, bad, a.body)
			}
		}
	}
	for _, c := range callers {
		for _, p := range paths {
			check(c.name+" "+p, fetchAnswer(t, c.client, "GET", e.ts.URL+p, nil, c.prepare))
		}
		check(c.name+" POST", fetchAnswer(t, c.client, "POST", e.ts.URL+f.publicPath(f.pub, ""), []byte("{}"), c.prepare))
	}
	for _, c := range callers {
		adv := fetchAnswer(t, c.client, "GET", f.publicGitURL(f.id(f.pub))+"/info/refs?service=git-upload-pack", nil, c.prepare)
		if adv.code != 200 {
			t.Fatalf("%s advertisement: %d", c.name, adv.code)
		}
		check(c.name+" Git advertisement", adv)
		pack := fetchAnswer(t, c.client, "POST", f.publicGitURL(f.id(f.pub))+"/git-upload-pack", wantRequest(f.main), func(r *http.Request) {
			r.Header.Set("Content-Type", "application/x-git-upload-pack-request")
			if c.prepare != nil {
				c.prepare(r)
			}
		})
		if pack.code != 200 || pack.header.Get("Cache-Control") != "no-store" || len(pack.header.Values("Set-Cookie")) > 0 {
			t.Fatalf("%s pack: %d %v", c.name, pack.code, pack.header)
		}
	}
	work := t.TempDir()
	mustGit(t, work, "", "clone", "-q", f.publicGitURL(f.id(f.pub)), "anon")
	people := mustGit(t, filepath.Join(work, "anon"), "", "log", "--format=%an %ae %cn %ce")
	for _, bad := range forbidden {
		if strings.Contains(strings.ToLower(people), strings.ToLower(bad)) {
			t.Errorf("the anonymous clone's history names %q: %s", bad, people)
		}
	}
}

func (f *publicFixture) onceAt(stage string, fn func()) {
	var once sync.Once
	hook := func(_ context.Context, s string) {
		if s == stage {
			once.Do(fn)
		}
	}
	f.e.srv.publicHook.Store(&hook)
}

func TestPublicReadServesTheSnapshotItWasAuthorizedFor(t *testing.T) {
	f := newPublicFixture(t)
	t.Cleanup(func() { f.e.srv.publicHook.Store(nil) })
	narrow := func() {
		f.setVisibility(t, "pub", "workspace")
		if code, body := f.carol.raw("POST", "/api/repos/pub/published-branches", map[string]any{"name": "secret", "expectedRevision": f.secret}); code != 201 {
			t.Errorf("publish secret to the workspace: %d %v", code, body)
		}
	}
	f.onceAt("repository", narrow)
	got := f.anon(f.publicPath(f.pub, "/refs"))
	if strings.Contains(got.body, "secret") || (got.code != 200 && got.code != 503) {
		t.Fatalf("a public read that raced a narrowing: %d %s", got.code, got.body)
	}
	if got := f.anon(f.publicPath(f.pub, "/refs")); got.code != 404 {
		t.Fatalf("after narrowing: %d %s", got.code, got.body)
	}

	f.e.srv.publicHook.Store(nil)
	f.setVisibility(t, "pub", "public")
	if code := f.carol.do("DELETE", "/api/repos/pub/published-branches/secret", nil, nil); code != 204 {
		t.Fatalf("withdraw secret: %d", code)
	}
	f.onceAt("repository", narrow)
	adv := fetchAnswer(t, plainClient, "GET", f.publicGitURL(f.id(f.pub))+"/info/refs?service=git-upload-pack", nil, nil)
	if strings.Contains(adv.body, "secret") || (adv.code != 200 && adv.code != 503) {
		t.Fatalf("a public Git read that raced a narrowing: %d %q", adv.code, adv.body)
	}
}

func (f *publicFixture) holdPublicDB(t *testing.T) func() {
	t.Helper()
	var held []*sql.Conn
	release := func() {
		for _, c := range held {
			c.Close()
		}
		held = nil
	}
	t.Cleanup(release)
	for range PublicDBConnections {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, err := f.e.srv.PublicDB.Conn(ctx)
		cancel()
		if err != nil {
			t.Fatalf("hold a public connection: %v", err)
		}
		held = append(held, c)
	}
	return release
}

func TestPublicGitLooksNothingUpUnlessItCanServe(t *testing.T) {
	f := newPublicFixture(t)
	t.Cleanup(func() { f.e.srv.publicHook.Store(nil) })
	var lookups atomic.Int32
	hook := func(_ context.Context, stage string) {
		if stage == "repository" {
			lookups.Add(1)
		}
	}
	f.e.srv.publicHook.Store(&hook)
	public, absentPublic := f.publicGitURL(f.id(f.pub)), f.publicGitURL(absentID)
	advert := func(u string, prepare func(*http.Request)) answer {
		return fetchAnswer(t, plainClient, "GET", u+"/info/refs?service=git-upload-pack", nil, prepare)
	}
	for _, u := range []string{f.pub.url, f.gitURL(absentID)} {
		if got := advert(u, nil); got.code != 401 || lookups.Load() != 0 {
			t.Fatalf("the ordinary address without credentials: %d, %d lookups", got.code, lookups.Load())
		}
	}
	f.configure(t, publicOn(false))
	off := advert(public, nil)
	if off.code != 404 || lookups.Load() != 0 {
		t.Fatalf("the public address with public repositories off: %d, %d lookups", off.code, lookups.Load())
	}
	f.configure(t, publicOn(true))
	if absent := advert(absentPublic, nil); answerDiff(absent, off) != "" || lookups.Load() != 1 {
		t.Fatalf("an absent repository at the public address: %d %q, %d lookups", absent.code, absent.body, lookups.Load())
	}
	if otherAbsent := advert(f.gitURL(absentID), withToken(f.outsider.token)); otherAbsent.code != 404 {
		t.Fatalf("an absent repository with another workspace's token: %d", otherAbsent.code)
	}

	release := f.holdPublicDB(t)
	busy := advert(public, nil)
	if busy.code != 503 || busy.header.Get("Retry-After") != publicGitRetryAfter {
		t.Fatalf("the public address while public lookups can't get a connection: %d %v %q", busy.code, busy.header, busy.body)
	}
	if d := answerDiff(advert(absentPublic, nil), busy); d != "" {
		t.Fatalf("the public address: an absent repository answers unlike a public one while busy: %s", d)
	}
	if d := answerDiff(advert(f.pub.url, withToken(f.outsider.token)), busy); d != "" {
		t.Fatalf("another workspace's token while public lookups can't get a connection: %s", d)
	}
	if d := answerDiff(advert(f.gitURL(absentID), withToken(f.outsider.token)), busy); d != "" {
		t.Fatalf("another workspace's token: an absent repository answers unlike a public one while busy: %s", d)
	}
	if got := advert(f.pub.url, nil); got.code != 401 {
		t.Fatalf("the ordinary address without credentials while public lookups can't get a connection: %d %q", got.code, got.body)
	}
	rest := f.anon(f.publicPath(f.pub, "/tree"))
	if rest.code != 503 || rest.header.Get("Retry-After") != publicReadRetryAfter || !strings.Contains(rest.body, `"reason":"busy"`) {
		t.Fatalf("a public read while public lookups can't get a connection: %d %v %s", rest.code, rest.header, rest.body)
	}
	f.membersAreServedPromptly(t, "public lookups without a connection")
	release()
	defer publicLookupBudget.set(publicLookupBudget.set(time.Hour))
	if out := mustGit(t, t.TempDir(), "", "ls-remote", public); !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("after the connections return: %q", out)
	}
}

func TestStalledPublicGitBodyReleasesItsSlotAtTheDeadline(t *testing.T) {
	f := newPublicFixture(t)
	defer func(d time.Duration) { gitRequestTimeout = d }(gitRequestTimeout)
	gitRequestTimeout = time.Second
	for _, gz := range []bool{false, true} {
		pr, pw := io.Pipe()
		req, _ := http.NewRequest("POST", f.publicGitURL(f.id(f.pub))+"/git-upload-pack", pr)
		req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
		if gz {
			req.Header.Set("Content-Encoding", "gzip")
		}
		done := make(chan struct{})
		go func() {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			close(done)
		}()
		deadline := time.Now().Add(10 * time.Second)
		for len(f.e.srv.publicGitSlots) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if len(f.e.srv.publicGitSlots) == 0 {
			pw.Close()
			t.Fatalf("gzip %v: the stalled request never took a public Git slot", gz)
		}
		for len(f.e.srv.publicGitSlots) > 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		held := len(f.e.srv.publicGitSlots)
		pw.Close()
		<-done
		if held != 0 {
			t.Fatalf("gzip %v: a stalled body still holds %d public Git slots after the deadline", gz, held)
		}
	}
}

func TestPublishedCommitsCarryTheNamesTheirAuthorsRecorded(t *testing.T) {
	f := newPublicFixture(t)
	writeFile(t, f.pub.clone, "notes.md", "by carol\n")
	mustGit(t, f.pub.clone, "", "add", "-A")
	mustGit(t, f.pub.clone, "", "commit", "-qm", "notes", "--author=Carolina Quintero <carol@example.test>")
	sha := mustGit(t, f.pub.clone, "", "rev-parse", "HEAD")
	mustGit(t, f.pub.clone, f.carol.token, "push", "-q", "origin", "main")
	if code, body := f.carol.raw("POST", "/api/repos/pub/published-branches", map[string]any{"name": "main", "expectedRevision": sha}); code != 200 {
		t.Fatalf("publish main: %d %v", code, body)
	}
	got := f.anon(f.publicPath(f.pub, "/history?limit=1"))
	if got.code != 200 || !strings.Contains(got.body, `"authorName":"Carolina Quintero"`) {
		t.Fatalf("public history: %d %s", got.code, got.body)
	}
	for _, bad := range []string{"carol@example.test", "publishedBy", "user_carol", "Acme Holdings"} {
		if strings.Contains(got.body, bad) {
			t.Errorf("public history carries %q beyond the commit's recorded names: %s", bad, got.body)
		}
	}
	work := t.TempDir()
	mustGit(t, work, "", "clone", "-q", f.publicGitURL(f.id(f.pub)), "anon")
	if author := mustGit(t, filepath.Join(work, "anon"), "", "log", "-1", "--format=%an <%ae>"); author != "Carolina Quintero <carol@example.test>" {
		t.Fatalf("the cloned commit's recorded author: %q", author)
	}

	mustGit(t, f.pub.clone, "", "checkout", "-q", "-b", "feat")
	head := f.pub.commit(t, "feat.txt", "feature\n", "feature")
	mustGit(t, f.pub.clone, f.carol.token, "push", "-q", "origin", "feat")
	var pr PR
	if code := f.carol.do("POST", "/api/prs", map[string]any{"repo": "pub", "title": "Feature", "headRef": "feat", "baseRef": "main"}, &pr); code != 201 {
		t.Fatalf("PR: %d", code)
	}
	if code, body := f.carol.raw("POST", fmt.Sprintf("/api/prs/%d/merge", pr.ID), map[string]any{"method": "merge", "expectedHeadSha": head}); code != 200 {
		t.Fatalf("merge: %d %v", code, body)
	}
	merged := refOf(t, f.e, "pub", "main")
	if code, body := f.carol.raw("POST", "/api/repos/pub/published-branches", map[string]any{"name": "main", "expectedRevision": merged}); code != 200 {
		t.Fatalf("publish the merge: %d %v", code, body)
	}
	if got := f.anon(f.publicPath(f.pub, "/history?limit=1")); !strings.Contains(got.body, `"sha":"`+merged+`"`) || !strings.Contains(got.body, `"authorName":"Carolina Quintero"`) {
		t.Fatalf("public history of a merge Unbottle wrote: %s", got.body)
	}
	mustGit(t, filepath.Join(work, "anon"), "", "pull", "-q", "--ff-only")
	want := fmt.Sprintf("Carolina Quintero <user-%d@users.noreply.unbottle>", f.e.uid("user_carol"))
	if author := mustGit(t, filepath.Join(work, "anon"), "", "log", "-1", "--format=%an <%ae>"); author != want {
		t.Fatalf("a merge Unbottle wrote carries %q, want %q", author, want)
	}
}

func TestPublicLookupsLeaveMembersTheDatabase(t *testing.T) {
	f := newPublicFixture(t)
	if got := f.e.srv.PublicDB.Stats().MaxOpenConnections; got != PublicDBConnections {
		t.Fatalf("the public handle allows %d connections, want %d", got, PublicDBConnections)
	}
	release := f.holdPublicDB(t)
	type result struct {
		kind string
		code int
	}
	results := make(chan result, 24)
	for i := range 24 {
		kind, u, prepare := "rest", f.e.ts.URL+f.publicPath(f.pub, "/tree"), func(*http.Request) {}
		switch i % 3 {
		case 1:
			kind, u = "public git", f.publicGitURL(f.id(f.pub))+"/info/refs?service=git-upload-pack"
		case 2:
			kind, u, prepare = "other workspace git", f.pub.url+"/info/refs?service=git-upload-pack", withToken(f.outsider.token)
		}
		go func() {
			req, _ := http.NewRequest("GET", u, nil)
			prepare(req)
			resp, err := plainClient.Do(req)
			if err != nil {
				results <- result{kind, 0}
				return
			}
			resp.Body.Close()
			results <- result{kind, resp.StatusCode}
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	member, err := f.e.srv.DB.Conn(ctx)
	if err != nil {
		t.Fatalf("a members' connection while the public handle is exhausted: %v", err)
	}
	var repos int
	err = member.QueryRowContext(ctx, `SELECT COUNT(*) FROM repos`).Scan(&repos)
	member.Close()
	if err != nil || repos == 0 {
		t.Fatalf("a members' query while the public handle is exhausted: %d %v", repos, err)
	}
	if code := f.carol.do("GET", "/api/repos/pub/tree", nil, nil); code != 200 {
		t.Fatalf("a member's read while the public handle is exhausted: %d", code)
	}
	if out := mustGit(t, t.TempDir(), f.dan.token, "ls-remote", f.pub.url); !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("a member's ls-remote while the public handle is exhausted: %q", out)
	}
	want := map[string]int{"rest": 503, "public git": 503, "other workspace git": 503}
	timeout := time.After(20 * time.Second)
	for range 24 {
		select {
		case r := <-results:
			if r.code != want[r.kind] {
				t.Errorf("%s while the public handle's connections are held: %d, want %d", r.kind, r.code, want[r.kind])
			}
		case <-timeout:
			t.Fatal("public requests did not answer while the public handle's connections were held")
		}
	}
	release()
	if got := f.anon(f.publicPath(f.pub, "/tree")); got.code != 200 {
		t.Fatalf("after the connections return: %d", got.code)
	}
}

func TestPublicLookupHasItsOwnShortBudget(t *testing.T) {
	f := newPublicFixture(t)
	if got := publicLookupBudget.get(); got != 500*time.Millisecond {
		t.Fatalf("the public lookup budget is %s, want 500ms", got)
	}
	const budget = 20 * time.Second
	defer publicLookupBudget.set(publicLookupBudget.set(budget))
	var mu sync.Mutex
	var left []time.Duration
	unbounded := 0
	hook := func(ctx context.Context, stage string) {
		if stage != "lookup" {
			return
		}
		deadline, ok := ctx.Deadline()
		mu.Lock()
		defer mu.Unlock()
		if !ok {
			unbounded++
			return
		}
		left = append(left, time.Until(deadline))
	}
	f.e.srv.publicHook.Store(&hook)
	t.Cleanup(func() { f.e.srv.publicHook.Store(nil) })
	for _, a := range []answer{
		f.anon(f.publicPath(f.pub, "/tree")),
		fetchAnswer(t, plainClient, "GET", f.publicGitURL(f.id(f.pub))+"/info/refs?service=git-upload-pack", nil, nil),
		fetchAnswer(t, plainClient, "GET", f.pub.url+"/info/refs?service=git-upload-pack", nil, withToken(f.outsider.token)),
	} {
		if a.code != 200 {
			t.Fatalf("a public read: %d %s", a.code, a.body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if unbounded != 0 || len(left) != 3 {
		t.Fatalf("%d lookups without a deadline, %d with one; want 0 and 3", unbounded, len(left))
	}
	for _, d := range left {
		if d > budget || d < budget/2 {
			t.Errorf("a public lookup had %s left when it started, want the lookup budget, %s", d, budget)
		}
	}
}

func TestMembersOwnRepositoriesNeverTakeThePublicPath(t *testing.T) {
	f := newPublicFixture(t)
	t.Cleanup(func() { f.e.srv.publicHook.Store(nil) })
	var lookups atomic.Int32
	hook := func(_ context.Context, stage string) {
		if stage == "repository" {
			lookups.Add(1)
		}
	}
	f.e.srv.publicHook.Store(&hook)
	linked := fmt.Sprintf("%s/git/%d.git", f.e.ts.URL, f.e.acme.ID)
	asks := []struct {
		label, url string
	}{{"a GitHub-linked repository", linked}, {"a private hosted repository", f.priv.url}, {"the public repository", f.pub.url}}
	var before []answer
	for _, a := range asks {
		before = append(before, fetchAnswer(t, plainClient, "GET", a.url+"/info/refs?service=git-upload-pack", nil, withToken(f.carol.token)))
	}
	if before[0].code != 404 || before[0].body != "repository not found\n" || before[1].code != 200 || before[2].code != 200 {
		t.Fatalf("a member's own repositories: %d %q, %d, %d", before[0].code, before[0].body, before[1].code, before[2].code)
	}
	f.holdPublicDB(t)
	for i, a := range asks {
		got := fetchAnswer(t, plainClient, "GET", a.url+"/info/refs?service=git-upload-pack", nil, withToken(f.carol.token))
		if d := answerDiff(got, before[i]); d != "" {
			t.Errorf("%s while public lookups can't get a connection: %s", a.label, d)
		}
	}
	if n := lookups.Load(); n != 0 {
		t.Fatalf("a member's requests for their own repositories made %d public lookups", n)
	}
}

func TestDevModeGitIsTheLocalDeveloper(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	a, _ := auth.New(database, strings.Repeat("d", 40))
	a.Mode = auth.ModeDev
	if err := a.EnsureDevUser(context.Background(), "local"); err != nil {
		t.Fatal(err)
	}
	public, err := db.OpenReadOnly(filepath.Join(tmp, "unbottle.db"), PublicDBConnections)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { public.Close() })
	srv := &Server{DB: database, MirrorRoot: filepath.Join(tmp, "m"), Cache: diff.NewCache(1e6), Auth: a, Events: NewHub(), RepoVisibility: true, PublicRepos: true, PublicDB: public}
	ts := httptest.NewServer(srv.Routes())
	t.Cleanup(ts.Close)
	srv.PublicURL = ts.URL
	e := &wenv{t: t, ts: ts, srv: srv}
	dev := client{t, ts.URL, ""}
	h := newHosted(t, e, dev, "notes")
	main := mustGit(t, h.clone, "", "rev-parse", "HEAD")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "secret")
	secret := h.commit(t, "secret.txt", "classified\n", "secret work")
	mustGit(t, h.clone, "", "push", "-q", "origin", "secret")
	if code, body := dev.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "public", "confirm": "notes"}); code != 204 {
		t.Fatalf("make notes public: %d %v", code, body)
	}
	refs := fetchAnswer(t, plainClient, "GET", ts.URL+"/api/public/repos/"+strconv.FormatInt(h.detail.ID, 10)+"/refs", nil, nil)
	if refs.code != 200 || !strings.Contains(refs.body, main) || strings.Contains(refs.body, "secret") {
		t.Fatalf("public refs in development mode: %d %s", refs.code, refs.body)
	}
	if out := mustGit(t, t.TempDir(), "", "ls-remote", h.url); !strings.Contains(out, secret+"\trefs/heads/secret") {
		t.Fatalf("development-mode Git is the local developer's full view: %q", out)
	}
	publicURL := ts.URL + "/public/git/" + strconv.FormatInt(h.detail.ID, 10) + ".git"
	if out := mustGit(t, t.TempDir(), "", "ls-remote", publicURL); out != main+"\tHEAD\n"+main+"\trefs/heads/main" {
		t.Fatalf("the public Git address in development mode: %q", out)
	}
}

func gitChallenged(t *testing.T, dir, token string, args ...string) (string, bool) {
	t.Helper()
	helper := filepath.Join(t.TempDir(), "credential-helper")
	asked := helper + ".asked"
	script := "#!/bin/sh\n[ \"$1\" = get ] || exit 0\ncat >/dev/null\ntouch '" + asked + "'\necho username=unbottle\necho password=" + token + "\n"
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0="+helper)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v with a credential helper: %v\n%s", args, err, out)
	}
	_, statErr := os.Stat(asked)
	return strings.TrimSpace(string(out)), statErr == nil
}

func TestMembersPlainCloneOfAPublicRepositoryIsTheirFullView(t *testing.T) {
	f := newPublicFixture(t)
	work := t.TempDir()
	if _, asked := gitChallenged(t, work, f.carol.token, "clone", "-q", f.pub.url, "member"); !asked {
		t.Error("the member's plain clone was never asked for credentials")
	}
	d := filepath.Join(work, "member")
	if refs := mustGit(t, d, "", "for-each-ref", "--format=%(refname)", "refs/remotes", "refs/tags"); refs != "refs/remotes/origin/HEAD\nrefs/remotes/origin/main\nrefs/remotes/origin/secret\nrefs/tags/v-secret" {
		t.Fatalf("the member's plain clone of a public repository: %q", refs)
	}
	if got := mustGit(t, d, "", "rev-parse", "refs/remotes/origin/secret"); got != f.secret {
		t.Fatalf("the member's clone has secret at %s, want %s", got, f.secret)
	}
	mustGit(t, f.pub.clone, "", "checkout", "-q", "secret")
	later := f.pub.commit(t, "later.txt", "later\n", "later secret work")
	mustGit(t, f.pub.clone, f.carol.token, "push", "-q", "origin", "secret")
	if _, asked := gitChallenged(t, d, f.carol.token, "fetch", "-q", "origin"); !asked {
		t.Error("the member's plain fetch was never asked for credentials")
	}
	if got := mustGit(t, d, "", "rev-parse", "refs/remotes/origin/secret"); got != later {
		t.Fatalf("the member's plain fetch has secret at %s, want %s", got, later)
	}
}

func TestEachAudienceIsShownItsOwnGitAddress(t *testing.T) {
	f := newPublicFixture(t)
	ordinary, public := f.gitURL(f.id(f.pub)), f.publicGitURL(f.id(f.pub))
	type shown struct {
		Clone map[string]any `json:"clone"`
	}
	clone := func(label string, code int, s shown) map[string]any {
		t.Helper()
		if code != 200 {
			t.Fatalf("%s: %d", label, code)
		}
		return s.Clone
	}
	var detail shown
	got := f.anon(f.publicPath(f.pub, ""))
	if err := json.Unmarshal([]byte(got.body), &detail); err != nil || got.code != 200 {
		t.Fatalf("the public detail: %d %v %s", got.code, err, got.body)
	}
	if want := map[string]any{"http": public, "enabled": true}; !reflect.DeepEqual(detail.Clone, want) {
		t.Errorf("the public detail's clone: %v, want %v", detail.Clone, want)
	}
	var owner, member shown
	if c := clone("the owner's detail", f.carol.do("GET", "/api/repos/pub", nil, &owner), owner); !reflect.DeepEqual(c, map[string]any{"http": ordinary, "enabled": true, "publicHttp": public}) {
		t.Errorf("the owner's detail of a public repository: %v", c)
	}
	if c := clone("the published view's detail", f.dan.do("GET", "/api/repos/pub", nil, &member), member); !reflect.DeepEqual(c, map[string]any{"http": ordinary, "enabled": true}) {
		t.Errorf("a member's published view of a public repository: %v", c)
	}
	var list []shown
	if code := f.dan.do("GET", "/api/repos", nil, &list); code != 200 {
		t.Fatalf("list: %d", code)
	}
	for _, item := range list {
		if u, _ := item.Clone["http"].(string); strings.Contains(u, "/public/") || item.Clone["publicHttp"] != nil {
			t.Errorf("a members' list item shows the public address: %v", item.Clone)
		}
	}
	for _, name := range []string{"ws", "priv"} {
		var d shown
		if c := clone(name, f.carol.do("GET", "/api/repos/"+name, nil, &d), d); c["publicHttp"] != nil {
			t.Errorf("%s shows a public Git address: %v", name, c)
		}
	}
	f.configure(t, publicOn(false))
	var off shown
	if c := clone("public repositories off", f.carol.do("GET", "/api/repos/pub", nil, &off), off); c["publicHttp"] != nil {
		t.Errorf("a public repository with public repositories off shows a public Git address: %v", c)
	}
}

func TestPublicGitUnavailableAnswerNamesNoRepository(t *testing.T) {
	f := newPublicFixture(t)
	other := newHosted(t, f.e, f.carol, "a-quite-different-name")
	f.setVisibility(t, "a-quite-different-name", "public")
	advertise := func(u string, prepare func(*http.Request)) answer {
		return fetchAnswer(t, plainClient, "GET", u+"/info/refs?service=git-upload-pack", nil, prepare)
	}
	for _, h := range []*hosted{f.pub, other} {
		if a := advertise(f.publicGitURL(f.id(h)), nil); a.code != 200 {
			t.Fatalf("public read of %s before its store went away: %d %q", h.detail.Name, a.code, a.body)
		}
		if err := os.RemoveAll(storeOf(t, f.e, h.detail.Name)); err != nil {
			t.Fatal(err)
		}
	}
	first := advertise(f.publicGitURL(f.id(f.pub)), nil)
	second := advertise(f.publicGitURL(f.id(other)), nil)
	const neutral = "published_view_unavailable: the published copy can't be served right now; try again later\n"
	for _, a := range []answer{first, second} {
		if a.code != 503 || a.body != neutral {
			t.Fatalf("public read while the published copy can't be served: %d %q", a.code, a.body)
		}
	}
	fallback := advertise(f.gitURL(f.id(other)), withToken(f.outsider.token))
	if fallback.code != 503 || !strings.Contains(fallback.body, "a-quite-different-name") {
		t.Fatalf("another workspace's token on the ordinary address, as on main: %d %q", fallback.code, fallback.body)
	}
}
