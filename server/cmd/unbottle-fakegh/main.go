// Command unbottle-fakegh serves an in-memory fake of GitHub's API for local demos and UI tests.
// Point Unbottle at it with UNBOTTLE_GITHUB_API_URL=http://127.0.0.1:7421/api/v3 and either
// GITHUB_TOKEN=fake (dev mode) or UNBOTTLE_GITHUB_WEB_URL=http://127.0.0.1:7421 with any
// client ID/secret (sign-in; the consent screen auto-approves, ?login=<user> picks who).
package main

import (
	"flag"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:7421", "listen address")
	head := flag.String("head", "", "head SHA the fake reports for PRs (merge succeeds only for this SHA)")
	ann := flag.String("annotate", "", "path:line for the failing lint annotation")
	gitDir := flag.String("git-dir", "", "repository backing the git data API (applied suggestions commit here)")
	repo := flag.String("repo", "fixture/project", "repository listed for connection onboarding")
	flag.Parse()
	f := ghfake.New(*head)
	f.GitDir = *gitDir
	if *repo != "" {
		f.SetRepositoryCatalog(*repo)
	}
	if p, l, ok := strings.Cut(*ann, ":"); ok {
		n, _ := strconv.Atoi(l)
		f.SetAnnotation(p, n)
	}
	mux := http.NewServeMux()
	mux.Handle("/", f)
	mux.HandleFunc("POST /_fake/head", func(w http.ResponseWriter, r *http.Request) {
		f.SetHead(r.URL.Query().Get("sha"))
	})
	mux.HandleFunc("POST /_fake/login", func(w http.ResponseWriter, r *http.Request) {
		f.SetDefaultLogin(r.URL.Query().Get("as"))
	})
	// Sets a user's permission on a repository (admin, push, triage, pull or empty for none).
	mux.HandleFunc("POST /_fake/permission", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.SetPermission(q.Get("repo"), q.Get("login"), q.Get("perm"))
	})
	// Simulates a GitHub outage: every API and OAuth request answers 503 until turned off.
	mux.HandleFunc("POST /_fake/down", func(w http.ResponseWriter, r *http.Request) {
		f.SetDown(r.URL.Query().Get("on") == "true")
	})
	log.Printf("fake GitHub on http://%s/api/v3", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
