// Command unbottle-fakeworkos serves the WorkOS protocol fixture for local demos and UI
// tests, with a stand-in for the AuthKit hosted sign-in page (pick a user). Point Unbottle at
// it with UNBOTTLE_WORKOS_BASE_URL. It never talks to WorkOS and accepts any API key.
//
//	unbottle-fakeworkos -addr 127.0.0.1:7422 -client client_demo \
//	  -member user_alice=alice@acme.test:org_acme01:admin -member user_nina=nina@other.test:org_other01:member
package main

import (
	"flag"
	"html/template"
	"log"
	"net/http"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth/workosfake"
)

type members []string

func (m *members) String() string     { return strings.Join(*m, ",") }
func (m *members) Set(v string) error { *m = append(*m, v); return nil }

var pick = template.Must(template.New("p").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Fake AuthKit sign-in</title>
<style>body{font:16px system-ui,sans-serif;max-width:28rem;margin:4rem auto}button{display:block;width:100%;margin:.4rem 0;padding:.6rem;font:inherit}</style></head>
<body><h1>Fake AuthKit</h1><p>Test fixture standing in for the WorkOS hosted sign-in page. Choose who signs in.</p>
<form method="post" action="/_fake/authorize"><input type="hidden" name="url" value="{{.URL}}">
{{range .Users}}<button name="user" value="{{.ID}}">{{.Email}}</button>{{end}}</form></body></html>`))

func main() {
	addr := flag.String("addr", "127.0.0.1:7422", "listen address")
	client := flag.String("client", "client_demo", "AuthKit client ID")
	var ms members
	flag.Var(&ms, "member", "user_id=email:org_id:role[:First Last] (repeatable; org may be empty)")
	flag.Parse()
	f := workosfake.New(*client)
	type user struct{ ID, Email string }
	var users []user
	for _, m := range ms {
		id, rest, _ := strings.Cut(m, "=")
		parts := strings.SplitN(rest, ":", 4)
		for len(parts) < 4 {
			parts = append(parts, "")
		}
		f.AddUser(id, parts[0])
		if first, last, ok := strings.Cut(parts[3], " "); ok {
			f.SetName(id, first, last)
		}
		if parts[1] != "" {
			f.SetMembership(id, parts[1], "active", parts[2])
		}
		if len(users) == 0 || users[len(users)-1].ID != id {
			users = append(users, user{id, parts[0]})
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/", f)
	mux.HandleFunc("GET /user_management/authorize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		pick.Execute(w, map[string]any{"URL": r.URL.String(), "Users": users})
	})
	mux.HandleFunc("POST /_fake/authorize", func(w http.ResponseWriter, r *http.Request) {
		cb, err := f.Authorize("http://"+r.Host+r.PostFormValue("url"), r.PostFormValue("user"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, cb, http.StatusFound)
	})
	// Changes a membership, e.g. ?user=user_alice&org=org_acme01&status=inactive (or deleted).
	mux.HandleFunc("POST /_fake/membership", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("status") == "deleted" {
			f.DeleteMembership(q.Get("user"), q.Get("org"))
			return
		}
		f.SetMembership(q.Get("user"), q.Get("org"), q.Get("status"), q.Get("role"))
	})
	mux.HandleFunc("POST /_fake/down", func(w http.ResponseWriter, r *http.Request) {
		f.SetDown(r.URL.Query().Get("on") == "true")
	})
	log.Printf("fake WorkOS on http://%s (client %s)", *addr, *client)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
