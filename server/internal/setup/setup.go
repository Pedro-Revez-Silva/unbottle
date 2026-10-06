// Package setup serves /setup, which creates Unbottle's GitHub App through GitHub's App
// manifest flow and shows the resulting credentials for the admin's .env. It is only
// mounted while GitHub sign-in is unconfigured, and only answers requests from loopback
// or carrying UNBOTTLE_SETUP_TOKEN.
package setup

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

const (
	cookieName = "unbottle_setup"
	stateTTL   = time.Hour // GitHub's limit for completing the flow
)

type Handler struct {
	PublicURL string
	WebURL    string // https://github.com or a GitHub Enterprise host
	APIURL    string // REST base; empty for api.github.com
	Token     string // UNBOTTLE_SETUP_TOKEN; empty allows loopback only
	HTTP      *http.Client

	mu     sync.Mutex
	states map[string]time.Time
}

func (h *Handler) web() string {
	if h.WebURL == "" {
		return "https://github.com"
	}
	return strings.TrimRight(h.WebURL, "/")
}

func (h *Handler) public() string { return strings.TrimRight(h.PublicURL, "/") }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' "+h.web())
	switch {
	case r.URL.Path == "/setup" && r.Method == http.MethodGet:
		if h.allowed(w, r) {
			h.render(w, http.StatusOK, page{Step: "start", Token: r.URL.Query().Get("token"), PublicURL: h.public(), WebURL: h.web()})
		}
	case r.URL.Path == "/setup" && r.Method == http.MethodPost:
		if h.allowed(w, r) {
			h.start(w, r)
		}
	case r.URL.Path == "/setup/callback" && r.Method == http.MethodGet:
		h.callback(w, r)
	default:
		http.NotFound(w, r)
	}
}

// allowed admits loopback clients and holders of the setup token. Proxy headers are
// deliberately ignored: behind a reverse proxy every request needs the token.
func (h *Handler) allowed(w http.ResponseWriter, r *http.Request) bool {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return true
		}
	}
	tok := r.URL.Query().Get("token")
	if r.Method == http.MethodPost {
		tok = r.PostFormValue("token")
	}
	if h.Token != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(h.Token)) == 1 {
		return true
	}
	h.render(w, http.StatusForbidden, page{Step: "forbidden"})
	return false
}

var orgName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

// Manifest returns the GitHub App registration Unbottle needs: user-to-server sign-in,
// background access to PRs and code, and the webhooks Unbottle consumes.
func (h *Handler) Manifest(name string) map[string]any {
	pub := h.public()
	return map[string]any{
		"name":                     name,
		"url":                      pub,
		"description":              "Unbottle: PR reviews with walkthroughs, video and diagrams.",
		"hook_attributes":          map[string]any{"url": pub + "/webhooks/github", "active": true},
		"redirect_url":             pub + "/setup/callback",
		"callback_urls":            []string{pub + "/auth/callback"},
		"public":                   false,
		"request_oauth_on_install": false,
		"default_permissions": map[string]string{
			"pull_requests": "write",
			"contents":      "write",
			"issues":        "read",
			"checks":        "read",
			"statuses":      "read",
			"metadata":      "read",
			"members":       "read",
		},
		"default_events": []string{
			"push", "pull_request", "pull_request_review", "pull_request_review_comment",
			"pull_request_review_thread", "issue_comment", "check_run", "status",
		},
	}
}

func (h *Handler) start(w http.ResponseWriter, r *http.Request) {
	org := strings.TrimSpace(r.PostFormValue("org"))
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		name = "Unbottle"
	}
	if org != "" && !orgName.MatchString(org) {
		h.render(w, http.StatusBadRequest, page{Step: "start", Token: r.PostFormValue("token"), PublicURL: h.public(), WebURL: h.web(), Error: "That doesn't look like a GitHub organization name."})
		return
	}
	state := randHex(16)
	h.mu.Lock()
	if h.states == nil {
		h.states = map[string]time.Time{}
	}
	for s, exp := range h.states {
		if time.Now().After(exp) {
			delete(h.states, s)
		}
	}
	h.states[state] = time.Now().Add(stateTTL)
	h.mu.Unlock()

	// Binds the callback to this browser, so a leaked callback URL is useless elsewhere.
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: state, Path: "/setup", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: strings.HasPrefix(h.public(), "https://"), MaxAge: int(stateTTL.Seconds()),
	})
	action := h.web() + "/settings/apps/new"
	if org != "" {
		action = h.web() + "/organizations/" + url.PathEscape(org) + "/settings/apps/new"
	}
	m, _ := json.Marshal(h.Manifest(name))
	h.render(w, http.StatusOK, page{Step: "redirect", Action: action + "?state=" + state, Manifest: string(m), Org: org, WebURL: h.web()})
}

func (h *Handler) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	c, err := r.Cookie(cookieName)
	if state == "" || code == "" || err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 || !h.consume(state) {
		h.render(w, http.StatusBadRequest, page{Step: "error", Error: "This setup link is invalid or has expired. Start again from /setup in the same browser."})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/setup", MaxAge: -1})
	app, err := gh.ConvertManifest(r.Context(), h.HTTP, h.APIURL, code)
	if err != nil {
		slog.WarnContext(r.Context(), "GitHub App manifest conversion failed", "err", err)
		h.render(w, http.StatusBadGateway, page{Step: "error", Error: "GitHub didn't accept the setup code: " + err.Error()})
		return
	}
	slog.InfoContext(r.Context(), "GitHub App created from manifest", "app_id", app.ID, "slug", app.Slug)
	secret := make([]byte, 32)
	rand.Read(secret)
	h.render(w, http.StatusOK, page{
		Step:           "done",
		App:            app,
		UnbottleSecret: base64.RawURLEncoding.EncodeToString(secret),
		InstallURL:     strings.TrimRight(app.HTMLURL, "/") + "/installations/new",
		PublicURL:      h.public(),
		WebURL:         h.web(),
		APIURL:         h.APIURL,
	})
}

func (h *Handler) consume(state string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	exp, ok := h.states[state]
	delete(h.states, state)
	return ok && time.Now().Before(exp)
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type page struct {
	Step           string
	Token          string
	PublicURL      string
	WebURL         string
	APIURL         string
	Error          string
	Action         string
	Manifest       string
	Org            string
	App            gh.AppCredentials
	UnbottleSecret string
	InstallURL     string
}

//go:embed setup.html
var pageHTML string

var tmpl = template.Must(template.New("setup").Parse(pageHTML))

func (h *Handler) render(w http.ResponseWriter, code int, p page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := tmpl.Execute(w, p); err != nil {
		slog.Error("render setup page", "err", err)
	}
}
