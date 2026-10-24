package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestGitHubRepositoryDiscoveryUsesOnlyTheCaller(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("alice", orgAcme, "member")
	e.member("bob", orgAcme, "member")
	e.member("carol", orgAcme, "member")
	e.gh.SetRepositoryCatalog("o/app", "o/svc", "o/alice-private", "o/bob-private", "o/read-only")
	e.gh.SetPermission("o/bob-private", "alice", "")
	e.gh.SetPermission("o/alice-private", "bob", "")
	e.gh.SetPermission("o/read-only", "alice", "pull")
	alice, bob, unlinked := e.newBrowser(), e.newBrowser(), e.newBrowser()
	for user, b := range map[string]*browser{"alice": alice, "bob": bob, "carol": unlinked} {
		if r := b.signIn(user, ""); r.StatusCode != 302 {
			t.Fatalf("sign in %s: %d", user, r.StatusCode)
		}
	}
	if alice.linkGitHub("alice") != 302 || bob.linkGitHub("bob") != 302 {
		t.Fatal("link GitHub")
	}
	type result struct {
		Repositories []struct {
			ID         int64  `json:"id"`
			FullName   string `json:"fullName"`
			Permission string `json:"permission"`
			Registered bool   `json:"registered"`
		} `json:"repositories"`
		NextPage int `json:"nextPage"`
	}
	for user, b := range map[string]*browser{"alice": alice, "bob": bob} {
		var out result
		if code := b.do("GET", "/api/github/repos", nil, &out); code != 200 {
			t.Fatalf("browse %s: %d", user, code)
		}
		seen := map[string]bool{}
		for _, repo := range out.Repositories {
			seen[repo.FullName] = true
			if repo.Registered != (repo.FullName == "o/app") {
				t.Errorf("registration leaked across tenants for %s: %+v", user, repo)
			}
			if repo.FullName == "o/read-only" && user == "alice" && repo.Permission != "read" {
				t.Errorf("read-only permission: %+v", repo)
			}
		}
		other := "bob"
		if user == "bob" {
			other = "alice"
		}
		if seen["o/"+other+"-private"] || !seen["o/"+user+"-private"] || out.NextPage != 0 {
			t.Errorf("caller isolation: %s %+v", user, out)
		}
	}
	if code := unlinked.do("GET", "/api/github/repos", nil, nil); code != 409 {
		t.Fatalf("unlinked user borrowed bot credentials: %d", code)
	}
	resp := e.newBrowser().get(e.ts.URL + "/api/github/repos")
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("anonymous listing: %d %s", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	for _, q := range []string{"page=0", "page=-1", "page=10001", "page=abc", "page=", "page=1&page=2", "url=https://other.invalid"} {
		if code := alice.do("GET", "/api/github/repos?"+q, nil, nil); code != 400 {
			t.Errorf("invalid query %s: %d", q, code)
		}
	}
	var count int
	if err := e.srv.DB.QueryRow(`SELECT count(*) FROM repos`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("discovery must not register repositories: count %d, %v", count, err)
	}
	if code := alice.do("GET", "/api/repos", nil, nil); code != 200 {
		t.Fatalf("verify saved repository access before the outage: %d", code)
	}
	e.gh.SetDown(true)
	if code := alice.do("GET", "/api/github/repos", nil, nil); code != 503 {
		t.Fatalf("outage: %d", code)
	}
	if code := alice.do("GET", "/api/repos", nil, nil); code != 200 {
		t.Fatalf("discovery failure affected saved repositories: %d", code)
	}
}

func TestGitHubRepositoryDiscoveryPagesAndInstallURL(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("alice", orgAcme, "member")
	b := e.newBrowser()
	b.signIn("alice", "")
	if b.linkGitHub("alice") != 302 {
		t.Fatal("link GitHub")
	}
	var names []string
	for i := range 51 {
		names = append(names, fmt.Sprintf("o/repo-%02d", i))
	}
	e.gh.SetRepositoryCatalog(names...)
	var out struct {
		Repositories []struct{ FullName string } `json:"repositories"`
		NextPage     int                         `json:"nextPage"`
	}
	if code := b.do("GET", "/api/github/repos?page=1", nil, &out); code != 200 || len(out.Repositories) != 50 || out.NextPage != 2 {
		t.Fatalf("first page: %d %+v", code, out)
	}
	if code := b.do("GET", "/api/github/repos?page=2", nil, &out); code != 200 || len(out.Repositories) != 1 || out.NextPage != 0 || out.Repositories[0].FullName != "o/repo-50" {
		t.Fatalf("second page: %d %+v", code, out)
	}
	e.srv.GitHubAppSlug = "unbottle-staging"
	var me struct {
		GitHubLink struct {
			InstallURL string `json:"installUrl"`
		} `json:"githubLink"`
	}
	if code := b.do("GET", "/api/me", nil, &me); code != 200 {
		t.Fatal(code)
	}
	u, err := url.Parse(me.GitHubLink.InstallURL)
	if err != nil || u.Path != "/apps/unbottle-staging/installations/new" || !strings.HasPrefix(me.GitHubLink.InstallURL, e.srv.Auth.OAuth.WebURL) {
		t.Fatalf("installation link: %q %v", me.GitHubLink.InstallURL, err)
	}
	e.srv.GitHubAppSlug = "../../bad"
	if e.srv.githubInstallURL() != "" {
		t.Fatal("invalid slug accepted")
	}
}
