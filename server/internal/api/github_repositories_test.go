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
	for i := range 101 {
		names = append(names, fmt.Sprintf("o/repo-%03d", i))
	}
	e.gh.SetRepositoryCatalog(names...)
	var out struct {
		Repositories []struct{ FullName string } `json:"repositories"`
		NextPage     int                         `json:"nextPage"`
	}
	if code := b.do("GET", "/api/github/repos?page=1", nil, &out); code != 200 || len(out.Repositories) != 100 || out.NextPage != 2 {
		t.Fatalf("first page: %d len=%d next=%d", code, len(out.Repositories), out.NextPage)
	}
	if code := b.do("GET", "/api/github/repos?page=2", nil, &out); code != 200 || len(out.Repositories) != 1 || out.NextPage != 0 || out.Repositories[0].FullName != "o/repo-100" {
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

func TestGitHubRepositorySearchAcrossPagesAndCallerIsolation(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("alice", orgAcme, "member")
	e.member("bob", orgAcme, "member")
	e.member("carol", orgAcme, "member")
	names := make([]string, 0, 125)
	for i := range 120 {
		names = append(names, fmt.Sprintf("a/repo-%03d", i))
	}
	names = append(names,
		"z-owner/bookshelf",
		"z-owner/my-shelfarr-fork",
		"z-owner/shelfarr",
		"z-owner/bob-secret-shelfarr",
	)
	e.gh.SetRepositoryCatalog(names...)
	e.gh.SetPermission("z-owner/bob-secret-shelfarr", "alice", "")
	e.gh.SetPermission("z-owner/shelfarr", "bob", "")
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
			FullName   string `json:"fullName"`
			Registered bool   `json:"registered"`
		} `json:"repositories"`
		NextPage int `json:"nextPage"`
	}
	var page1 result
	if code := alice.do("GET", "/api/github/repos?page=1", nil, &page1); code != 200 || len(page1.Repositories) != 100 || page1.NextPage != 2 {
		t.Fatalf("page 1: %d len=%d next=%d", code, len(page1.Repositories), page1.NextPage)
	}
	for _, r := range page1.Repositories {
		if r.FullName == "z-owner/shelfarr" {
			t.Fatalf("expected z-owner/shelfarr to live past page 1")
		}
	}

	var exact result
	if code := alice.do("GET", "/api/github/repos?q=SHELFARR", nil, &exact); code != 200 {
		t.Fatalf("search SHELFARR: %d", code)
	}
	if len(exact.Repositories) != 2 || exact.Repositories[0].FullName != "z-owner/shelfarr" || exact.Repositories[1].FullName != "z-owner/my-shelfarr-fork" || exact.NextPage != 0 {
		t.Fatalf("unexpected search order or isolation: %+v", exact)
	}

	var ownerRepo result
	if code := alice.do("GET", "/api/github/repos?q="+url.QueryEscape("Z-Owner/Shelf"), nil, &ownerRepo); code != 200 {
		t.Fatalf("search owner/repo: %d", code)
	}
	if len(ownerRepo.Repositories) != 1 || ownerRepo.Repositories[0].FullName != "z-owner/shelfarr" {
		t.Fatalf("unexpected owner/repo search: %+v", ownerRepo)
	}

	var partial result
	if code := alice.do("GET", "/api/github/repos?q=shelf", nil, &partial); code != 200 {
		t.Fatalf("search partial: %d", code)
	}
	if len(partial.Repositories) != 3 || partial.Repositories[0].FullName != "z-owner/shelfarr" {
		t.Fatalf("unexpected partial search: %+v", partial)
	}

	var bobRes result
	if code := bob.do("GET", "/api/github/repos?q=shelfarr", nil, &bobRes); code != 200 {
		t.Fatalf("bob search: %d", code)
	}
	if len(bobRes.Repositories) != 2 {
		t.Fatalf("bob caller isolation failed: %+v", bobRes)
	}
	for _, r := range bobRes.Repositories {
		if r.FullName == "z-owner/shelfarr" {
			t.Fatalf("leaked alice repo to bob: %+v", bobRes)
		}
	}

	var empty result
	if code := alice.do("GET", "/api/github/repos?q=does-not-exist", nil, &empty); code != 200 || len(empty.Repositories) != 0 || empty.NextPage != 0 {
		t.Fatalf("empty search: %d %+v", code, empty)
	}

	if code := unlinked.do("GET", "/api/github/repos?q=shelfarr", nil, nil); code != 409 {
		t.Fatalf("unlinked search: %d", code)
	}
	for _, bad := range []string{"q=a&q=b", "q=" + strings.Repeat("x", 201)} {
		if code := alice.do("GET", "/api/github/repos?"+bad, nil, nil); code != 400 {
			t.Errorf("invalid search query %s: %d", bad, code)
		}
	}
}
