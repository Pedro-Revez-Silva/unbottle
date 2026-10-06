package setup

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const fakePEM = "-----BEGIN RSA PRIVATE KEY-----\nMIIfakekeymaterial\n-----END RSA PRIVATE KEY-----\n"

// fakeGitHub answers the manifest conversion like GitHub (Enterprise) does.
type fakeGitHub struct {
	mu    sync.Mutex
	codes map[string]bool
	calls []string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	code, ok := strings.CutPrefix(r.URL.Path, "/api/v3/app-manifests/")
	code, ok2 := strings.CutSuffix(code, "/conversions")
	if r.Method != "POST" || !ok || !ok2 {
		http.NotFound(w, r)
		return
	}
	if !f.codes[code] {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"Not Found"}`)
		return
	}
	delete(f.codes, code)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{
		"id": 4242, "slug": "unbottle-acme", "name": "Unbottle Acme", "html_url": "https://ghe.example/apps/unbottle-acme",
		"client_id": "Iv1.abc123", "client_secret": "client-secret-value", "webhook_secret": "webhook-secret-value",
		"pem": fakePEM, "owner": map[string]any{"login": "acme"},
	})
}

func TestManifestFlow(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	fake := &fakeGitHub{codes: map[string]bool{"good-code": true}}
	ghs := httptest.NewServer(fake)
	defer ghs.Close()
	h := &Handler{PublicURL: "https://unbottle.example.com/", WebURL: ghs.URL, APIURL: ghs.URL + "/api/v3", Token: "setup-token"}

	do := func(method, target, remote string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req := httptest.NewRequest(method, target, body)
		req.RemoteAddr = remote
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Remote clients need the token; loopback doesn't.
	if rec := do("GET", "/setup", "203.0.113.9:5555", nil, nil); rec.Code != 403 {
		t.Fatalf("remote without token: %d", rec.Code)
	}
	if rec := do("GET", "/setup?token=wrong", "203.0.113.9:5555", nil, nil); rec.Code != 403 {
		t.Fatalf("remote with wrong token: %d", rec.Code)
	}
	if rec := do("GET", "/setup", "127.0.0.1:5555", nil, nil); rec.Code != 200 {
		t.Fatalf("loopback: %d", rec.Code)
	}
	rec := do("GET", "/setup?token=setup-token", "203.0.113.9:5555", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="token" value="setup-token"`) {
		t.Fatalf("remote with token: %d", rec.Code)
	}
	if rec := do("POST", "/setup", "203.0.113.9:5555", url.Values{"org": {"acme"}}, nil); rec.Code != 403 {
		t.Fatalf("POST without token: %d", rec.Code)
	}

	// Starting the flow posts the manifest to the org's "new App" page on the configured host.
	rec = do("POST", "/setup", "203.0.113.9:5555", url.Values{"token": {"setup-token"}, "org": {"acme"}, "name": {"Unbottle Acme"}}, nil)
	if rec.Code != 200 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	action := html.UnescapeString(regexp.MustCompile(`<form method="post" action="([^"]+)"`).FindStringSubmatch(body)[1])
	au, _ := url.Parse(action)
	state := au.Query().Get("state")
	if !strings.HasPrefix(action, ghs.URL+"/organizations/acme/settings/apps/new?state=") || state == "" {
		t.Fatalf("form action %q", action)
	}
	var manifest struct {
		Name        string            `json:"name"`
		URL         string            `json:"url"`
		Hook        map[string]any    `json:"hook_attributes"`
		Redirect    string            `json:"redirect_url"`
		Callbacks   []string          `json:"callback_urls"`
		Public      bool              `json:"public"`
		Permissions map[string]string `json:"default_permissions"`
		Events      []string          `json:"default_events"`
	}
	raw := html.UnescapeString(regexp.MustCompile(`name="manifest" value="([^"]+)"`).FindStringSubmatch(body)[1])
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		t.Fatalf("manifest %q: %v", raw, err)
	}
	if manifest.Name != "Unbottle Acme" || manifest.URL != "https://unbottle.example.com" ||
		manifest.Hook["url"] != "https://unbottle.example.com/webhooks/github" ||
		manifest.Redirect != "https://unbottle.example.com/setup/callback" ||
		len(manifest.Callbacks) != 1 || manifest.Callbacks[0] != "https://unbottle.example.com/auth/callback" || manifest.Public {
		t.Fatalf("manifest %+v", manifest)
	}
	for perm, level := range map[string]string{"pull_requests": "write", "contents": "write", "checks": "read", "statuses": "read", "metadata": "read", "members": "read"} {
		if manifest.Permissions[perm] != level {
			t.Fatalf("permission %s = %q", perm, manifest.Permissions[perm])
		}
	}
	for _, e := range []string{"push", "pull_request", "pull_request_review", "pull_request_review_comment", "pull_request_review_thread", "issue_comment", "check_run", "status"} {
		if !contains(manifest.Events, e) {
			t.Fatalf("missing event %s in %v", e, manifest.Events)
		}
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			cookie = c
		}
	}
	if cookie == nil || cookie.Value != state || !cookie.HttpOnly || !cookie.Secure {
		t.Fatalf("state cookie %+v", cookie)
	}

	// The callback must come back to the browser that started the flow.
	if rec := do("GET", "/setup/callback?code=good-code&state="+state, "198.51.100.1:1", nil, nil); rec.Code != 400 {
		t.Fatalf("callback without cookie: %d", rec.Code)
	}
	if rec := do("GET", "/setup/callback?code=good-code&state=forged", "198.51.100.1:1", nil, &http.Cookie{Name: cookieName, Value: "forged"}); rec.Code != 400 {
		t.Fatalf("callback with unknown state: %d", rec.Code)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("GitHub called before a valid callback: %v", fake.calls)
	}

	rec = do("GET", "/setup/callback?code=good-code&state="+state, "198.51.100.1:1", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "POST /api/v3/app-manifests/good-code/conversions" {
		t.Fatalf("conversion calls %v", fake.calls)
	}
	page := html.UnescapeString(rec.Body.String())
	for _, want := range []string{
		"UNBOTTLE_GITHUB_APP_ID=4242", "UNBOTTLE_GITHUB_CLIENT_ID=Iv1.abc123", "UNBOTTLE_GITHUB_CLIENT_SECRET=client-secret-value",
		"UNBOTTLE_WEBHOOK_SECRET=webhook-secret-value", "MIIfakekeymaterial", "UNBOTTLE_SECRET=",
		"UNBOTTLE_GITHUB_WEB_URL=" + ghs.URL, "UNBOTTLE_GITHUB_API_URL=" + ghs.URL + "/api/v3",
		"https://ghe.example/apps/unbottle-acme/installations/new",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("result page lacks %q:\n%s", want, page)
		}
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("credentials page must not be cached")
	}

	// States are single-use.
	if rec := do("GET", "/setup/callback?code=good-code&state="+state, "198.51.100.1:1", nil, cookie); rec.Code != 400 {
		t.Fatalf("replayed callback: %d", rec.Code)
	}

	for _, secret := range []string{"client-secret-value", "webhook-secret-value", "MIIfakekeymaterial", "good-code", "setup-token"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs leak %q:\n%s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "app_id=4242") {
		t.Fatalf("expected an audit log line:\n%s", logs.String())
	}
}

func TestConversionError(t *testing.T) {
	fake := &fakeGitHub{codes: map[string]bool{}}
	ghs := httptest.NewServer(fake)
	defer ghs.Close()
	h := &Handler{PublicURL: "http://127.0.0.1:7420", WebURL: ghs.URL, APIURL: ghs.URL + "/api/v3"}
	req := httptest.NewRequest("POST", "/setup", strings.NewReader("org="))
	req.RemoteAddr = "[::1]:4000"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), ghs.URL+"/settings/apps/new?state=") {
		t.Fatalf("personal-account start: %d %s", rec.Code, rec.Body)
	}
	c := rec.Result().Cookies()[0]
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/setup/callback?code=expired&state="+c.Value, nil)
	req.AddCookie(c)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "404") {
		t.Fatalf("expired code: %d %s", rec.Code, rec.Body)
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
