package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Sign-in and account-linking flows. Every flow's state is single-use, expires after ten
// minutes and is bound to the browser that started it by a flow cookie, so a callback URL
// carried to another browser (login CSRF, session fixation) is refused. WorkOS sign-in also
// uses PKCE.

const (
	purposeGitHubSignIn = "github_signin"
	purposeGitHubLink   = "github_link"
	purposeWorkOSSignIn = "workos_signin"
	purposeWorkOSSelect = "workos_select"
	purposeGitHubClaim  = "github_claim"
	purposeWorkOSDenied = "workos_denied"
)

func (s *Service) flowCookieName() string {
	if s.secureCookies() {
		return "__Host-unbottle_flow"
	}
	return "unbottle_flow"
}

// bindFlow sets (or reuses) the browser's flow cookie and returns its hash for the state.
func (s *Service) bindFlow(w http.ResponseWriter, r *http.Request) string {
	v := ""
	if c, err := r.Cookie(s.flowCookieName()); err == nil && len(c.Value) >= 32 && len(c.Value) <= 64 {
		v = c.Value
	} else {
		v = randToken(32)
	}
	http.SetCookie(w, &http.Cookie{Name: s.flowCookieName(), Value: v, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: s.secureCookies(), MaxAge: int(stateTTL.Seconds())})
	return hash(v)
}

func (s *Service) flowMatches(r *http.Request, want string) bool {
	c, err := r.Cookie(s.flowCookieName())
	return err == nil && want != "" && subtle.ConstantTimeCompare([]byte(hash(c.Value)), []byte(want)) == 1
}

type flowState struct {
	state       string
	purpose     string
	returnTo    string
	cliPort     int
	cliNonce    string
	created     time.Time
	browserHash string
	verifier    []byte
	userID      int64
	tenantID    int64
	sessionHash string
	pending     []byte
}

func (s *Service) saveState(ctx context.Context, f flowState) error {
	s.DB.ExecContext(ctx, `DELETE FROM oauth_states WHERE created_at < ?`, ts(s.now().Add(-stateTTL)))
	_, err := s.DB.ExecContext(ctx, `INSERT INTO oauth_states(state, purpose, return_to, cli_port, cli_nonce, browser_hash, verifier, user_id, tenant_id, session_hash, pending, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, f.state, f.purpose, f.returnTo, f.cliPort, f.cliNonce, f.browserHash, f.verifier, f.userID, f.tenantID, f.sessionHash, f.pending, ts(s.now()))
	return err
}

// takeState consumes a state: it is deleted whether or not the rest of the flow succeeds.
func (s *Service) takeState(ctx context.Context, state string) (flowState, error) {
	f := flowState{state: state}
	var created string
	if state == "" {
		return f, sql.ErrNoRows
	}
	err := s.DB.QueryRowContext(ctx, `DELETE FROM oauth_states WHERE state=? RETURNING purpose, return_to, cli_port, cli_nonce, created_at, browser_hash, verifier, user_id, tenant_id, session_hash, pending`, state).
		Scan(&f.purpose, &f.returnTo, &f.cliPort, &f.cliNonce, &created, &f.browserHash, &f.verifier, &f.userID, &f.tenantID, &f.sessionHash, &f.pending)
	if err != nil {
		return f, err
	}
	if s.now().Sub(parseTS(created)) > stateTTL {
		return f, sql.ErrNoRows
	}
	return f, nil
}

// SafeReturn keeps a post-sign-in destination on this site: an absolute path with no
// scheme, host, backslashes or control characters.
func SafeReturn(p string) string {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n\t") {
		return "/"
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	return p
}

func cliParams(r *http.Request) (int, string) {
	port, _ := strconv.Atoi(r.URL.Query().Get("cli_port"))
	if port < 1024 || port > 65535 {
		return 0, ""
	}
	nonce := r.URL.Query().Get("cli_nonce")
	if nonce == "" || len(nonce) > 128 {
		return 0, ""
	}
	return port, nonce
}

// pageStyle gives the server-rendered pages (errors, workspace choice, account claim) the
// app's dark theme, so sign-in doesn't flip to a different-looking site. Inline only: the
// pages' CSP allows no other sources.
const pageStyle = `<style>:root{color-scheme:dark}body{margin:0;min-height:100vh;display:grid;place-items:center;padding:1rem;box-sizing:border-box;font:15px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;background:#0c0d10;color:#ecedef}` +
	`.box{width:100%;max-width:28rem;box-sizing:border-box;border:1px solid #24272e;border-radius:12px;padding:1.5rem;background:#181b21}` +
	`.brand{display:flex;align-items:center;gap:.5rem;margin:0 0 1rem;font-weight:700}.mark{display:inline-grid;place-items:center;width:22px;height:22px;border-radius:6px;background:#ecedef;color:#0c0d10}` +
	`h1{font-size:1.3rem;margin:0 0 .5rem}p{margin:.5rem 0}.muted{color:#8a8f99}form{margin:1rem 0}` +
	`button{font:inherit;display:flex;align-items:center;justify-content:space-between;gap:.75rem;width:100%;box-sizing:border-box;margin:.4rem 0;padding:.6rem .9rem;border-radius:6px;border:1px solid transparent;background:#ecedef;color:#0c0d10;font-weight:600;cursor:pointer;text-align:left}button:hover{background:#fff}` +
	`button.choice{border-color:#24272e;background:#121419;color:#ecedef;font-weight:400}button.choice:hover{border-color:#7ea6ff;background:#20242c}.slug{color:#8a8f99;font-size:.85em}` +
	`a{color:#7ea6ff}:focus-visible{outline:2px solid #7ea6ff;outline-offset:2px}</style>`

const pageBrand = `<div class="brand"><span class="mark" aria-hidden="true"><svg viewBox="0 0 24 24" width="22" height="22" fill="currentColor"><path d="M5.5 5h3.8v8.2a2.7 2.7 0 0 0 5.4 0V8h3.8v5.2a6.5 6.5 0 0 1-13 0z"/></svg></span>Unbottle</div>`

// page renders a small self-contained result page (errors, organization choice).
var pageTmpl = template.Must(template.New("p").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.Title}} · Unbottle</title>{{if .Continue}}<meta http-equiv="refresh" content="0;url={{.Continue}}">{{end}}
` + pageStyle + `</head>
<body><main class="box">` + pageBrand + `<h1>{{.Title}}</h1>{{if .Account}}<p>You signed in as <strong>{{.Account}}</strong>.</p>{{end}}<p>{{.Message}}</p>{{if .Choices}}<form method="post" action="/auth/workos/select"><input type="hidden" name="flow" value="{{.Flow}}">{{range .Choices}}<button class="choice" name="tenant" value="{{.Slug}}"><span>{{.Name}}</span>{{if ne .Name .Slug}}<span class="slug">{{.Slug}}</span>{{end}}</button>{{end}}</form>{{end}}
{{if .SignOut}}<form method="post" action="/auth/workos/denied-signout"><input type="hidden" name="flow" value="{{.SignOut}}"><button>Sign out and use another account</button></form>{{end}}{{if .Note}}<p class="muted">{{.Note}}</p>{{end}}{{if .Continue}}<p><a href="{{.Continue}}">Continue signing out</a></p>{{end}}
<p class="muted"><a href="/">Back to Unbottle</a></p></main></body></html>`))

type choice struct{ Slug, Name string }

func page(w http.ResponseWriter, code int, title, msg string) {
	renderPage(w, code, map[string]any{"Title": title, "Message": msg})
}

func renderPage(w http.ResponseWriter, code int, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	pageTmpl.Execute(w, data)
}

// --- Entry points ---

// Login starts sign-in: WorkOS AuthKit in WorkOS mode, GitHub in compatibility mode.
// ?cli_port=N&cli_nonce=X hands the result to a CLI listening on loopback as an API token.
// ?tenant=<slug> (WorkOS) asks for a particular workspace.
func (s *Service) Login(w http.ResponseWriter, r *http.Request) {
	switch s.mode() {
	case ModeWorkOS:
		s.workosLogin(w, r)
	case ModeGitHub:
		s.githubSignIn(w, r)
	default:
		http.Redirect(w, r, "/", http.StatusFound)
	}
}

func (s *Service) githubRedirectURI() string {
	return strings.TrimRight(s.PublicURL, "/") + "/auth/callback"
}
func (s *Service) workosRedirectURI() string {
	return strings.TrimRight(s.PublicURL, "/") + "/auth/workos/callback"
}

func (s *Service) githubSignIn(w http.ResponseWriter, r *http.Request) {
	port, nonce := cliParams(r)
	f := flowState{state: randToken(24), purpose: purposeGitHubSignIn, returnTo: SafeReturn(r.URL.Query().Get("return_to")), cliPort: port, cliNonce: nonce,
		browserHash: s.bindFlow(w, r)}
	if err := s.saveState(r.Context(), f); err != nil {
		page(w, http.StatusInternalServerError, "Sign-in unavailable", "Unbottle could not start sign-in. Try again.")
		return
	}
	http.Redirect(w, r, s.OAuth.AuthorizeURL(s.githubRedirectURI(), f.state), http.StatusFound)
}

// StartGitHubLink begins linking a GitHub account to the signed-in WorkOS user. Only a
// browser session can link (an API token can't), and the callback must return to the same
// session and browser.
func (s *Service) StartGitHubLink(w http.ResponseWriter, r *http.Request, id *Identity) (string, error) {
	if s.mode() != ModeWorkOS {
		return "", errors.New("GitHub accounts are linked in WorkOS mode; in compatibility mode GitHub is how you sign in")
	}
	if s.OAuth == nil {
		return "", errors.New("GitHub linking isn't configured on this server (UNBOTTLE_GITHUB_CLIENT_ID)")
	}
	if id.Bearer || id.SessionHash == "" {
		return "", errors.New("link GitHub from a browser session")
	}
	var in struct {
		ReturnTo string `json:"returnTo"`
	}
	json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4096)).Decode(&in)
	f := flowState{state: randToken(24), purpose: purposeGitHubLink, returnTo: SafeReturn(in.ReturnTo), userID: id.User.ID, tenantID: id.Tenant.ID,
		sessionHash: id.SessionHash, browserHash: s.bindFlow(w, r)}
	if err := s.saveState(r.Context(), f); err != nil {
		return "", err
	}
	return s.OAuth.AuthorizeURL(s.githubRedirectURI(), f.state), nil
}

// Callback is GitHub's OAuth redirect, for compatibility sign-in and for account linking.
func (s *Service) Callback(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	q := r.URL.Query()
	f, err := s.takeState(r.Context(), q.Get("state"))
	if err != nil || (f.purpose != purposeGitHubSignIn && f.purpose != purposeGitHubLink) {
		page(w, http.StatusBadRequest, "Sign-in link expired", "This sign-in link has expired or was already used. Start again from Unbottle.")
		return
	}
	if !s.flowMatches(r, f.browserHash) {
		s.audit(r.Context(), audit.Entry{TenantID: f.tenantID, ActorID: f.userID, ActorKind: audit.KindUser, Action: "auth.flow_rejected", Detail: map[string]any{"purpose": f.purpose, "reason": "browser mismatch"}})
		page(w, http.StatusBadRequest, "Start sign-in again", "This sign-in was started in a different browser. Start again from the browser you want to use.")
		return
	}
	if q.Get("error") != "" {
		page(w, http.StatusForbidden, "GitHub sign-in cancelled", "GitHub did not authorize Unbottle.")
		return
	}
	switch {
	case f.purpose == purposeGitHubSignIn && s.mode() == ModeGitHub:
		s.finishGitHubSignIn(w, r, f, q.Get("code"))
	case f.purpose == purposeGitHubLink && s.mode() == ModeWorkOS:
		s.finishGitHubLink(w, r, f, q.Get("code"))
	default:
		page(w, http.StatusBadRequest, "Start sign-in again", "This sign-in link belongs to a different server configuration.")
	}
}

func (s *Service) githubIdentity(ctx context.Context, code string) (gh.User, gh.Token, error) {
	tok, err := s.OAuth.Exchange(ctx, code, s.githubRedirectURI())
	if err != nil {
		return gh.User{}, gh.Token{}, err
	}
	c, err := gh.NewWithToken(tok.AccessToken, s.APIURL)
	if err != nil {
		return gh.User{}, gh.Token{}, err
	}
	gu, err := c.Me(ctx)
	if err != nil {
		return gh.User{}, gh.Token{}, err
	}
	if gu.ID == 0 {
		return gh.User{}, gh.Token{}, errors.New("GitHub returned no account ID")
	}
	return gu, tok, nil
}

func (s *Service) finishGitHubSignIn(w http.ResponseWriter, r *http.Request, f flowState, code string) {
	ctx := r.Context()
	gu, tok, err := s.githubIdentity(ctx, code)
	if err != nil {
		slog.Warn("GitHub sign-in", "err", err)
		page(w, http.StatusBadGateway, "GitHub sign-in failed", "Unbottle couldn't confirm your GitHub account. Try again.")
		return
	}
	var uid int64
	err = s.DB.QueryRowContext(ctx, `INSERT INTO users(github_id, login, name, avatar_url, github_linked_at) VALUES(?,?,?,?,?)
		ON CONFLICT(github_id) DO UPDATE SET login=excluded.login, name=excluded.name, avatar_url=excluded.avatar_url,
		  last_seen_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		RETURNING id`, gu.ID, gu.Login, gu.Name, gu.AvatarURL, ts(s.now())).Scan(&uid)
	if err == nil {
		err = s.storeToken(ctx, uid, tok)
	}
	if err == nil {
		_, err = s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO tenant_members(tenant_id, user_id, role, status, verified_at) VALUES(?,?, 'member', 'active', ?)`, TenantGitHub, uid, ms(s.now()))
	}
	if err != nil {
		slog.Error("store GitHub sign-in", "err", err)
		page(w, http.StatusInternalServerError, "Sign-in failed", "Unbottle couldn't save your sign-in. Try again.")
		return
	}
	var status string
	s.DB.QueryRowContext(ctx, `SELECT status FROM tenant_members WHERE tenant_id=? AND user_id=?`, TenantGitHub, uid).Scan(&status)
	if status != "active" {
		page(w, http.StatusForbidden, "Access removed", "Your access to this Unbottle server was removed.")
		return
	}
	s.audit(ctx, audit.Entry{TenantID: TenantGitHub, ActorID: uid, ActorKind: audit.KindUser, Action: "session.signed_in", Detail: map[string]any{"method": "github", "githubId": gu.ID, "cli": f.cliPort > 0}})
	s.BindImported(ctx, uid, gu.ID)
	if s.OnSignIn != nil {
		s.OnSignIn(ctx, uid)
	}
	s.finishSignIn(w, r, f, uid, TenantGitHub, "", nil, gu.Login)
}

// finishSignIn hands an API token to a waiting CLI, or starts a browser session.
func (s *Service) finishSignIn(w http.ResponseWriter, r *http.Request, f flowState, uid, tenant int64, workosSID string, upstream []byte, display string) {
	if f.cliPort > 0 {
		apiTok, err := s.CreateAPIToken(r.Context(), uid, tenant, "CLI ("+s.now().Format("2006-01-02")+")")
		if err != nil {
			page(w, http.StatusInternalServerError, "Sign-in failed", "Unbottle couldn't create a token for the CLI.")
			return
		}
		cb := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(f.cliPort)), Path: "/callback",
			RawQuery: url.Values{"token": {apiTok}, "nonce": {f.cliNonce}, "login": {display}}.Encode()}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, cb.String(), http.StatusFound)
		return
	}
	if err := s.startSession(w, r, uid, tenant, workosSID, upstream); err != nil {
		page(w, http.StatusInternalServerError, "Sign-in failed", "Unbottle couldn't start your session.")
		return
	}
	http.Redirect(w, r, SafeReturn(f.returnTo), http.StatusFound)
}

func (s *Service) finishGitHubLink(w http.ResponseWriter, r *http.Request, f flowState, code string) {
	ctx := r.Context()
	c, err := r.Cookie(s.cookieName())
	if err != nil || hash(c.Value) != f.sessionHash {
		page(w, http.StatusBadRequest, "Start again", "Your Unbottle session changed while linking GitHub. Sign in and link again.")
		return
	}
	sess, err := s.loadSession(ctx, f.sessionHash)
	if err != nil || sess.uid != f.userID || sess.tenant != f.tenantID || !s.now().Before(sess.expires) {
		page(w, http.StatusBadRequest, "Start again", "Your Unbottle session ended while linking GitHub. Sign in and link again.")
		return
	}
	gu, tok, err := s.githubIdentity(ctx, code)
	if err != nil {
		slog.Warn("GitHub account link", "err", err)
		page(w, http.StatusBadGateway, "GitHub didn't confirm your account", "Unbottle couldn't confirm your GitHub account. Try again.")
		return
	}
	refuse := func(reason, msg string) {
		s.audit(ctx, audit.Entry{TenantID: f.tenantID, ActorID: f.userID, ActorKind: audit.KindUser, Action: "github.link_refused", Detail: map[string]any{"githubId": gu.ID, "reason": reason}})
		page(w, http.StatusConflict, "GitHub account not linked", msg)
	}
	var other int64
	s.DB.QueryRowContext(ctx, `SELECT id FROM users WHERE github_id=?`, gu.ID).Scan(&other)
	var current sql.NullInt64
	s.DB.QueryRowContext(ctx, `SELECT github_id FROM users WHERE id=?`, f.userID).Scan(&current)
	if other != 0 && other != f.userID {
		if legacy, ok := s.LegacyHolder(ctx, gu.ID); ok && legacy == other && !current.Valid {
			// The person proved control of this GitHub account, which belongs to an account
			// from GitHub sign-in that no WorkOS user has claimed: offer to claim it.
			s.offerClaim(w, r, f, legacy, gu, tok)
			return
		}
		refuse("linked to another account", "That GitHub account is already linked to a different Unbottle account. Accounts are never merged automatically; ask an administrator.")
		return
	}
	if current.Valid && current.Int64 != gu.ID {
		refuse("different account already linked", "Your Unbottle account is linked to a different GitHub account. Disconnect it in Settings first.")
		return
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE users SET github_id=?, login=?, avatar_url=CASE WHEN avatar_url='' THEN ? ELSE avatar_url END, github_linked_at=? WHERE id=?`,
		gu.ID, gu.Login, gu.AvatarURL, ts(s.now()), f.userID); err != nil {
		refuse("store failed", "Unbottle couldn't save the link. Try again.")
		return
	}
	if err := s.storeToken(ctx, f.userID, tok); err != nil {
		page(w, http.StatusInternalServerError, "GitHub account not linked", "Unbottle couldn't save the link. Try again.")
		return
	}
	s.audit(ctx, audit.Entry{TenantID: f.tenantID, ActorID: f.userID, ActorKind: audit.KindUser, Action: "github.linked", Target: fmt.Sprintf("user:%d", f.userID),
		Detail: map[string]any{"githubId": gu.ID, "githubLogin": gu.Login, "relinked": current.Valid}})
	s.BindImported(ctx, f.userID, gu.ID)
	if s.OnSignIn != nil {
		s.OnSignIn(ctx, f.userID)
	}
	http.Redirect(w, r, SafeReturn(f.returnTo), http.StatusFound)
}

// UnlinkGitHub disconnects the user's GitHub account: tokens are deleted and access verified
// with them is forgotten in every tenant.
func (s *Service) UnlinkGitHub(ctx context.Context, id *Identity) error {
	if s.mode() != ModeWorkOS {
		return errors.New("in compatibility mode GitHub is your sign-in; sign out instead")
	}
	var prev sql.NullInt64
	s.DB.QueryRowContext(ctx, `SELECT github_id FROM users WHERE id=?`, id.User.ID).Scan(&prev)
	if _, err := s.DB.ExecContext(ctx, `UPDATE users SET github_id=NULL, login='', access_token=NULL, refresh_token=NULL, token_expires_at='', refresh_expires_at='', github_linked_at='' WHERE id=?`, id.User.ID); err != nil {
		return err
	}
	s.DB.ExecContext(ctx, `DELETE FROM repo_grants WHERE user_id=? AND source='github'`, id.User.ID)
	s.dropClient(id.User.ID)
	if s.OnRevoked != nil {
		s.OnRevoked(id.User.ID, 0)
	}
	s.audit(ctx, audit.Entry{TenantID: id.Tenant.ID, ActorID: id.User.ID, ActorKind: audit.KindUser, Action: "github.unlinked", Detail: map[string]any{"githubId": prev.Int64}})
	return nil
}

// --- WorkOS AuthKit ---

func (s *Service) workosLogin(w http.ResponseWriter, r *http.Request) {
	port, nonce := cliParams(r)
	f := flowState{state: randToken(24), purpose: purposeWorkOSSignIn, returnTo: SafeReturn(r.URL.Query().Get("return_to")), cliPort: port, cliNonce: nonce}
	orgHint := ""
	if slug := r.URL.Query().Get("tenant"); slug != "" {
		t, err := s.tenantBySlug(r.Context(), slug)
		if err != nil || !s.usable(t) {
			page(w, http.StatusNotFound, "Unknown workspace", "That workspace isn't available on this server.")
			return
		}
		f.tenantID, orgHint = t.ID, t.OrgID
	}
	authURL, verifier, err := s.WorkOS.AuthorizeURL(s.workosRedirectURI(), f.state, orgHint)
	if err == nil {
		f.verifier, err = s.seal(verifier)
	}
	if err == nil {
		f.browserHash = s.bindFlow(w, r)
		err = s.saveState(r.Context(), f)
	}
	if err != nil {
		slog.Error("start WorkOS sign-in", "err", err)
		page(w, http.StatusInternalServerError, "Sign-in unavailable", "Unbottle could not start sign-in. Try again.")
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

// WorkOSCallback completes AuthKit sign-in.
func (s *Service) WorkOSCallback(w http.ResponseWriter, r *http.Request) {
	if s.mode() != ModeWorkOS {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	f, err := s.takeState(ctx, q.Get("state"))
	if err != nil || f.purpose != purposeWorkOSSignIn {
		page(w, http.StatusBadRequest, "Sign-in link expired", "This sign-in link has expired or was already used. Start again from Unbottle.")
		return
	}
	if !s.flowMatches(r, f.browserHash) {
		s.audit(ctx, audit.Entry{ActorKind: audit.KindUser, Action: "auth.flow_rejected", Detail: map[string]any{"purpose": f.purpose, "reason": "browser mismatch"}})
		page(w, http.StatusBadRequest, "Start sign-in again", "This sign-in was started in a different browser. Start again from the browser you want to use.")
		return
	}
	if q.Get("error") != "" {
		page(w, http.StatusForbidden, "Sign-in cancelled", "The identity provider did not complete sign-in.")
		return
	}
	verifier, err := s.open(f.verifier)
	if err != nil || verifier == "" {
		page(w, http.StatusBadRequest, "Start sign-in again", "This sign-in link can't be completed.")
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	a, err := s.WorkOS.ExchangeCode(cctx, q.Get("code"), verifier)
	var sel *OrgSelectionRequired
	switch {
	case errors.As(err, &sel):
		s.chooseFromSelection(w, r, f, sel)
		return
	case err != nil:
		s.signInFailed(w, r, err)
		return
	}
	s.resolveTenant(w, r, f, a)
}

func (s *Service) signInFailed(w http.ResponseWriter, r *http.Request, err error) {
	slog.Warn("WorkOS sign-in", "err", err)
	if errors.Is(err, ErrUpstreamDenied) {
		s.audit(r.Context(), audit.Entry{ActorKind: audit.KindWorkOS, Action: "session.sign_in_refused", Detail: map[string]any{"reason": "identity provider refused"}})
		page(w, http.StatusForbidden, "Sign-in refused", "The identity provider refused this sign-in.")
		return
	}
	page(w, http.StatusBadGateway, "Sign-in unavailable", "Unbottle couldn't reach the identity provider. Try again shortly.")
}

const noWorkspaceMsg = "The account you signed in with isn't an active member of any workspace this Unbottle server serves. An administrator can add it, or you can use another account."

// denyNoWorkspace refuses a sign-in whose WorkOS session was verified (a is non-nil) or that
// stopped at organization selection, before WorkOS issued any session (a is nil).
func (s *Service) denyNoWorkspace(w http.ResponseWriter, r *http.Request, f flowState, a *Authenticated) {
	workosUser := ""
	if a != nil {
		workosUser = a.UserID
	}
	s.audit(r.Context(), audit.Entry{ActorKind: audit.KindWorkOS, Action: "session.sign_in_refused", Detail: map[string]any{"reason": "no allowed workspace", "workosUser": workosUser}})
	s.denySignIn(w, r, f, a, "No workspace access", noWorkspaceMsg)
}

type deniedSignIn struct {
	SessionID string `json:"sid"`
	User      string `json:"user"`
}

// denySignIn renders a refused sign-in. No Unbottle session exists for it, so POST
// /auth/logout can't end the identity provider's session and signing in again would return
// the same account. When WorkOS issued a session, the page offers a sign-out bound to this
// browser by a single-use state (only the session and user IDs are kept, sealed); without
// one there is nothing at WorkOS for Unbottle to end, and the page says so.
func (s *Service) denySignIn(w http.ResponseWriter, r *http.Request, f flowState, a *Authenticated, title, msg string) {
	if a == nil || a.SessionID == "" || s.WorkOS == nil {
		renderPage(w, http.StatusForbidden, map[string]any{"Title": title, "Message": msg,
			"Note": "Unbottle didn't start a session with your identity provider for this sign-in. To use another account, sign out at your identity provider if it signs you in automatically, then sign in to Unbottle again."})
		return
	}
	b, _ := json.Marshal(deniedSignIn{SessionID: a.SessionID, User: a.UserID})
	sealed, err := s.seal(string(b))
	next := flowState{state: randToken(24), purpose: purposeWorkOSDenied, browserHash: f.browserHash, pending: sealed}
	if err == nil {
		err = s.saveState(r.Context(), next)
	}
	if err != nil {
		slog.Error("save denied sign-in", "err", err)
		page(w, http.StatusForbidden, title, msg)
		return
	}
	renderPage(w, http.StatusForbidden, map[string]any{"Title": title, "Message": msg, "SignOut": next.state, "Account": a.Email})
}

// WorkOSDeniedSignOut ends a refused sign-in's WorkOS session so another account can be used.
// It accepts only the single-use state from denySignIn, in the browser that signed in, from
// this site, and continues to the identity provider's logout. It never creates a session or
// membership. The browser's own Unbottle session, if it still had one from an earlier
// sign-in, ends too; no other session is touched.
func (s *Service) WorkOSDeniedSignOut(w http.ResponseWriter, r *http.Request) {
	if s.mode() != ModeWorkOS || s.WorkOS == nil {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	if o := r.Header.Get("Origin"); o != "" && !s.sameSite(o) {
		page(w, http.StatusForbidden, "Sign-out refused", "Sign out from Unbottle itself.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		page(w, http.StatusBadRequest, "Start again", "The request couldn't be read.")
		return
	}
	f, err := s.takeState(ctx, r.PostForm.Get("flow"))
	if err != nil || f.purpose != purposeWorkOSDenied {
		page(w, http.StatusBadRequest, "Sign-out link expired", "This sign-out link has expired or was already used. Sign in again to get a new one.")
		return
	}
	if !s.flowMatches(r, f.browserHash) {
		s.audit(ctx, audit.Entry{ActorKind: audit.KindUser, Action: "auth.flow_rejected", Detail: map[string]any{"purpose": f.purpose, "reason": "browser mismatch"}})
		page(w, http.StatusBadRequest, "Start again", "This sign-out was started in a different browser.")
		return
	}
	raw, err := s.open(f.pending)
	var d deniedSignIn
	if err != nil || json.Unmarshal([]byte(raw), &d) != nil || d.SessionID == "" {
		page(w, http.StatusBadRequest, "Start again", "This sign-out can't be completed.")
		return
	}
	if c, err := r.Cookie(s.cookieName()); err == nil {
		if sess, err := s.loadSession(ctx, hash(c.Value)); err == nil {
			s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash=?`, sess.hash)
			// The refused session itself is ended by the browser's logout below; revoking it
			// first could leave the identity provider's own sign-in in place.
			if sess.workosSID != "" && sess.workosSID != d.SessionID {
				cctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
				if err := s.WorkOS.RevokeSession(cctx, sess.workosSID); err != nil {
					slog.Warn("revoke WorkOS session at sign-out", "err", err)
				}
				cancel()
			}
			s.audit(ctx, audit.Entry{TenantID: sess.tenant, ActorID: sess.uid, ActorKind: audit.KindUser, Action: "session.signed_out"})
		}
	}
	s.clearSessionCookie(w)
	http.SetCookie(w, &http.Cookie{Name: s.flowCookieName(), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode})
	s.audit(ctx, audit.Entry{ActorKind: audit.KindWorkOS, Action: "session.refused_signed_out", Detail: map[string]any{"workosUser": d.User}})
	// The page's CSP (form-action 'self') would block a redirect from this form post to the
	// identity provider, so a same-site page continues there; a link covers browsers that
	// don't follow the refresh.
	logout := s.WorkOS.LogoutURL(d.SessionID, strings.TrimRight(s.PublicURL, "/")+"/")
	if u, err := url.Parse(logout); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		slog.Error("WorkOS logout URL unusable")
		logout = "/"
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	renderPage(w, http.StatusOK, map[string]any{"Title": "Signing you out", "Continue": logout,
		"Message": "Unbottle is ending this sign-in with your identity provider, then returns to the Unbottle sign-in page, where you can use another account."})
}

// sameSite reports whether origin is this server's public origin.
func (s *Service) sameSite(origin string) bool {
	pu, err1 := url.Parse(s.PublicURL)
	ou, err2 := url.Parse(origin)
	return err1 == nil && err2 == nil && s.PublicURL != "" && strings.EqualFold(pu.Scheme+"://"+pu.Host, ou.Scheme+"://"+ou.Host)
}

// allowedTenants: usable tenants, optionally limited to one requested tenant.
func (s *Service) allowedTenants(ctx context.Context, only int64) ([]Tenant, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM tenants WHERE kind='workos' AND status='active' ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	var out []Tenant
	for _, id := range ids {
		if only != 0 && id != only {
			continue
		}
		if t, err := s.tenantByID(ctx, id); err == nil && s.usable(t) {
			out = append(out, t)
		}
	}
	return out, nil
}

// resolveTenant picks the tenant for a completed AuthKit sign-in. The organization comes only
// from verified tokens and WorkOS memberships, never from the request.
func (s *Service) resolveTenant(w http.ResponseWriter, r *http.Request, f flowState, a *Authenticated) {
	ctx := r.Context()
	if a.OrganizationID != "" {
		if t, err := s.tenantByOrg(ctx, a.OrganizationID); err == nil && s.usable(t) && (f.tenantID == 0 || f.tenantID == t.ID) {
			s.finishWorkOS(w, r, f, a, t)
			return
		}
	}
	allowed, err := s.allowedTenants(ctx, f.tenantID)
	if err != nil {
		page(w, http.StatusInternalServerError, "Sign-in failed", "Unbottle couldn't load its workspaces.")
		return
	}
	var candidates []Tenant
	for _, t := range allowed {
		cctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
		m, err := s.WorkOS.Membership(cctx, a.UserID, t.OrgID)
		cancel()
		if err != nil && !errors.Is(err, ErrUpstreamDenied) {
			s.signInFailed(w, r, err)
			return
		}
		if m != nil && m.Status == "active" {
			candidates = append(candidates, t)
		}
	}
	switch len(candidates) {
	case 0:
		s.denyNoWorkspace(w, r, f, a)
	case 1:
		s.scopeAndFinish(w, r, f, a.RefreshToken, a.UserID, candidates[0])
	default:
		s.offerChoice(w, r, f, pendingSignIn{Kind: "refresh", Token: a.RefreshToken, User: a.UserID}, candidates)
	}
}

// scopeAndFinish refreshes the session into tenant t's organization, then finishes.
func (s *Service) scopeAndFinish(w http.ResponseWriter, r *http.Request, f flowState, refreshToken, workosUser string, t Tenant) {
	cctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	a, err := s.WorkOS.Refresh(cctx, refreshToken, t.OrgID)
	if err != nil {
		s.signInFailed(w, r, err)
		return
	}
	if a.UserID != workosUser || a.OrganizationID != t.OrgID {
		s.signInFailed(w, r, fmt.Errorf("%w: organization switch returned another identity", ErrUpstreamDenied))
		return
	}
	s.finishWorkOS(w, r, f, a, t)
}

type pendingSignIn struct {
	Kind   string   `json:"kind"` // select: an AuthKit pending token | refresh: a refresh token
	Token  string   `json:"token"`
	User   string   `json:"user"`
	Slugs  []string `json:"slugs"`
	Return string   `json:"return"`
	Port   int      `json:"port"`
	Nonce  string   `json:"nonce"`
}

func (s *Service) chooseFromSelection(w http.ResponseWriter, r *http.Request, f flowState, sel *OrgSelectionRequired) {
	ctx := r.Context()
	allowed, err := s.allowedTenants(ctx, f.tenantID)
	if err != nil {
		page(w, http.StatusInternalServerError, "Sign-in failed", "Unbottle couldn't load its workspaces.")
		return
	}
	offered := map[string]bool{}
	for _, o := range sel.OrgIDs {
		offered[o] = true
	}
	var candidates []Tenant
	for _, t := range allowed {
		if offered[t.OrgID] {
			candidates = append(candidates, t)
		}
	}
	switch len(candidates) {
	case 0:
		s.denyNoWorkspace(w, r, f, nil)
	case 1:
		s.selectAndFinish(w, r, f, sel.PendingToken, candidates[0])
	default:
		s.offerChoice(w, r, f, pendingSignIn{Kind: "select", Token: sel.PendingToken}, candidates)
	}
}

func (s *Service) selectAndFinish(w http.ResponseWriter, r *http.Request, f flowState, pending string, t Tenant) {
	cctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	a, err := s.WorkOS.SelectOrganization(cctx, pending, t.OrgID)
	if err != nil {
		s.signInFailed(w, r, err)
		return
	}
	if a.OrganizationID != t.OrgID {
		s.signInFailed(w, r, fmt.Errorf("%w: WorkOS signed in to another organization", ErrUpstreamDenied))
		return
	}
	s.finishWorkOS(w, r, f, a, t)
}

// offerChoice asks which workspace to use. The pending credential is stored encrypted under
// a new single-use state bound to the same browser.
func (s *Service) offerChoice(w http.ResponseWriter, r *http.Request, f flowState, p pendingSignIn, candidates []Tenant) {
	p.Return, p.Port, p.Nonce = f.returnTo, f.cliPort, f.cliNonce
	var choices []choice
	for _, t := range candidates {
		p.Slugs = append(p.Slugs, t.Slug)
		name := t.Name
		if name == "" {
			name = t.Slug
		}
		choices = append(choices, choice{t.Slug, name})
	}
	b, _ := json.Marshal(p)
	sealed, err := s.seal(string(b))
	next := flowState{state: randToken(24), purpose: purposeWorkOSSelect, browserHash: f.browserHash, pending: sealed}
	if err == nil {
		err = s.saveState(r.Context(), next)
	}
	if err != nil {
		page(w, http.StatusInternalServerError, "Sign-in failed", "Unbottle couldn't continue sign-in.")
		return
	}
	renderPage(w, http.StatusOK, map[string]any{"Title": "Choose a workspace", "Message": "Your account belongs to more than one workspace on this server.", "Choices": choices, "Flow": next.state})
}

// WorkOSSelect receives the workspace chosen on the page from offerChoice.
func (s *Service) WorkOSSelect(w http.ResponseWriter, r *http.Request) {
	if s.mode() != ModeWorkOS {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		page(w, http.StatusBadRequest, "Start sign-in again", "The workspace choice couldn't be read.")
		return
	}
	f, err := s.takeState(r.Context(), r.PostForm.Get("flow"))
	if err != nil || f.purpose != purposeWorkOSSelect || !s.flowMatches(r, f.browserHash) {
		page(w, http.StatusBadRequest, "Start sign-in again", "This sign-in has expired or was started in another browser.")
		return
	}
	raw, err := s.open(f.pending)
	var p pendingSignIn
	if err != nil || json.Unmarshal([]byte(raw), &p) != nil {
		page(w, http.StatusBadRequest, "Start sign-in again", "This sign-in can't be completed.")
		return
	}
	slug := r.PostForm.Get("tenant")
	offered := false
	for _, x := range p.Slugs {
		offered = offered || x == slug
	}
	t, err := s.tenantBySlug(r.Context(), slug)
	if !offered || err != nil || !s.usable(t) {
		page(w, http.StatusForbidden, "Workspace unavailable", "That workspace wasn't offered for this sign-in.")
		return
	}
	f.returnTo, f.cliPort, f.cliNonce = p.Return, p.Port, p.Nonce
	if p.Kind == "select" {
		s.selectAndFinish(w, r, f, p.Token, t)
	} else {
		s.scopeAndFinish(w, r, f, p.Token, p.User, t)
	}
}

type upstreamSession struct {
	RefreshToken string `json:"rt"`
	SessionID    string `json:"sid"`
	OrgID        string `json:"org"`
	UserID       string `json:"user"`
}

func (s *Service) sealUpstream(a *Authenticated) ([]byte, error) {
	b, _ := json.Marshal(upstreamSession{a.RefreshToken, a.SessionID, a.OrganizationID, a.UserID})
	return s.seal(string(b))
}

func (s *Service) openUpstream(b []byte) (upstreamSession, error) {
	var u upstreamSession
	raw, err := s.open(b)
	if err != nil || raw == "" {
		return u, errors.New("stored WorkOS session unreadable")
	}
	return u, json.Unmarshal([]byte(raw), &u)
}

// finishWorkOS signs a verified AuthKit user into tenant t: the local account is found by
// WorkOS user ID only (created on first sign-in, never matched by email), and the WorkOS
// membership is verified authoritatively before any session exists.
func (s *Service) finishWorkOS(w http.ResponseWriter, r *http.Request, f flowState, a *Authenticated, t Tenant) {
	ctx := r.Context()
	if a.Impersonated && !s.AllowImpersonation {
		s.audit(ctx, audit.Entry{TenantID: t.ID, ActorKind: audit.KindWorkOS, Action: "session.sign_in_refused", Detail: map[string]any{"reason": "impersonation", "workosUser": a.UserID}})
		s.denySignIn(w, r, f, a, "Impersonation not allowed", "This server doesn't accept impersonated sessions.")
		return
	}
	var uid int64
	var status string
	err := s.DB.QueryRowContext(ctx, `INSERT INTO users(workos_user_id, email, name, avatar_url) VALUES(?,?,?,?)
		ON CONFLICT(workos_user_id) DO UPDATE SET email=excluded.email,
		  name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE users.name END,
		  avatar_url=CASE WHEN excluded.avatar_url<>'' THEN excluded.avatar_url ELSE users.avatar_url END,
		  last_seen_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		RETURNING id, status`, a.UserID, a.Email, a.Name, a.AvatarURL).Scan(&uid, &status)
	if err != nil || status != "active" {
		s.denySignIn(w, r, f, a, "Sign-in refused", "This account can't sign in to Unbottle.")
		return
	}
	active, err := s.verifyMembership(ctx, t, uid)
	switch {
	case err != nil:
		s.signInFailed(w, r, err)
		return
	case !active:
		s.denyNoWorkspace(w, r, f, a)
		return
	}
	// Record memberships of the server's other workspaces too, so the user can switch to
	// them (each switch is verified with WorkOS again). Best effort.
	if others, err := s.allowedTenants(ctx, 0); err == nil {
		for _, o := range others {
			if o.ID != t.ID {
				s.verifyMembership(ctx, o, uid)
			}
		}
	}
	upstream, err := s.sealUpstream(a)
	if err != nil {
		page(w, http.StatusInternalServerError, "Sign-in failed", "Unbottle couldn't start your session.")
		return
	}
	s.audit(ctx, audit.Entry{TenantID: t.ID, ActorID: uid, ActorKind: audit.KindUser, Action: "session.signed_in", Detail: map[string]any{"method": "workos", "workosUser": a.UserID, "cli": f.cliPort > 0}})
	if s.OnSignIn != nil {
		s.OnSignIn(ctx, uid)
	}
	if f.cliPort > 0 {
		// The CLI keeps only a tenant-bound API token; the WorkOS session isn't needed.
		cctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
		s.WorkOS.RevokeSession(cctx, a.SessionID)
		cancel()
	}
	display := a.Email
	if display == "" {
		display = a.Name
	}
	s.finishSignIn(w, r, f, uid, t.ID, a.SessionID, upstream, display)
}

// SwitchTenant moves a browser session to another workspace the user belongs to. WorkOS
// re-issues the session for that organization; a new local session (cookie and CSRF token)
// replaces the old one.
func (s *Service) SwitchTenant(w http.ResponseWriter, r *http.Request, id *Identity, slug string) error {
	ctx := r.Context()
	if s.mode() != ModeWorkOS || id.Bearer || id.SessionHash == "" {
		return errors.New("switch workspaces from a browser session")
	}
	t, err := s.tenantBySlug(ctx, slug)
	if err != nil || !s.usable(t) {
		return ErrNotMember
	}
	if t.ID == id.Tenant.ID {
		return nil
	}
	sess, err := s.loadSession(ctx, id.SessionHash)
	if err != nil {
		return ErrUnauthenticated
	}
	up, err := s.openUpstream(sess.upstream)
	if err != nil {
		return ErrUnauthenticated
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	a, err := s.WorkOS.Refresh(cctx, up.RefreshToken, t.OrgID)
	cancel()
	if errors.Is(err, ErrUpstreamDenied) {
		s.audit(ctx, audit.Entry{TenantID: t.ID, ActorID: id.User.ID, ActorKind: audit.KindUser, Action: "tenant.switch_refused"})
		return ErrNotMember
	}
	if err != nil {
		return ErrIdentityUnverified
	}
	if a.UserID != up.UserID || a.OrganizationID != t.OrgID {
		return ErrNotMember
	}
	active, err := s.verifyMembership(ctx, t, id.User.ID)
	if err != nil {
		return ErrIdentityUnverified
	}
	if !active {
		return ErrNotMember
	}
	upstream, err := s.sealUpstream(a)
	if err != nil {
		return err
	}
	// startSession ends the browser's current session (id.SessionHash) atomically.
	if err := s.startSession(w, r, id.User.ID, t.ID, a.SessionID, upstream); err != nil {
		return err
	}
	s.audit(ctx, audit.Entry{TenantID: t.ID, ActorID: id.User.ID, ActorKind: audit.KindUser, Action: "tenant.switched", Detail: map[string]any{"from": id.Tenant.Slug}})
	return nil
}

var claimTmpl = template.Must(template.New("c").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Use your existing Unbottle account · Unbottle</title>
` + pageStyle + `</head>
<body><main class="box">` + pageBrand + `<h1>Use your existing Unbottle account?</h1>
<p>GitHub confirmed you control <strong>@{{.Login}}</strong>. That GitHub account already has an Unbottle account from before company sign-in, with {{.Items}} comments, reviews and pending changes.</p>
<p class="muted">Continuing makes it your account: your company sign-in moves to it, it keeps its history, drafts and queued GitHub work, and anything you did since signing in moves with you. Its old GitHub sign-in sessions and API tokens stop working.</p>
<form method="post" action="/auth/github/claim"><input type="hidden" name="flow" value="{{.Flow}}"><button>Use my existing account</button></form>
<p class="muted"><a href="/settings">Cancel</a></p></main></body></html>`))

type pendingClaim struct {
	Legacy  int64  `json:"legacy"`
	GitHub  int64  `json:"github"`
	Login   string `json:"login"`
	Access  string `json:"access"`
	Refresh string `json:"refresh"`
	Exp     string `json:"exp"`
	RExp    string `json:"rexp"`
	Return  string `json:"return"`
}

func (s *Service) offerClaim(w http.ResponseWriter, r *http.Request, f flowState, legacy int64, gu gh.User, tok gh.Token) {
	b, _ := json.Marshal(pendingClaim{Legacy: legacy, GitHub: gu.ID, Login: gu.Login, Access: tok.AccessToken, Refresh: tok.RefreshToken,
		Exp: ts(tok.ExpiresAt), RExp: ts(tok.RefreshExpiresAt), Return: f.returnTo})
	sealed, err := s.seal(string(b))
	next := flowState{state: randToken(24), purpose: purposeGitHubClaim, browserHash: f.browserHash, userID: f.userID, tenantID: f.tenantID,
		sessionHash: f.sessionHash, pending: sealed}
	if err == nil {
		err = s.saveState(r.Context(), next)
	}
	if err != nil {
		page(w, http.StatusInternalServerError, "GitHub account not linked", "Unbottle couldn't continue. Try again.")
		return
	}
	var items int
	s.DB.QueryRowContext(r.Context(), `SELECT (SELECT COUNT(*) FROM comments WHERE author_id=?) + (SELECT COUNT(*) FROM pr_reviews WHERE author_id=?) +
		(SELECT COUNT(*) FROM sync_jobs WHERE actor_id=? AND state IN ('queued','blocked','held'))`, legacy, legacy, legacy).Scan(&items)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	claimTmpl.Execute(w, map[string]any{"Login": gu.Login, "Items": items, "Flow": next.state})
}

// GitHubClaim completes the claim offered by offerClaim: same browser, same session, and
// the old account is still unclaimed.
func (s *Service) GitHubClaim(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.mode() != ModeWorkOS {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		page(w, http.StatusBadRequest, "Start again", "The request couldn't be read.")
		return
	}
	f, err := s.takeState(ctx, r.PostForm.Get("flow"))
	if err != nil || f.purpose != purposeGitHubClaim || !s.flowMatches(r, f.browserHash) {
		page(w, http.StatusBadRequest, "Start again", "This link has expired or was opened in another browser. Link GitHub again from Settings.")
		return
	}
	c, err := r.Cookie(s.cookieName())
	if err != nil || hash(c.Value) != f.sessionHash {
		page(w, http.StatusBadRequest, "Start again", "Your Unbottle session changed. Sign in and link GitHub again.")
		return
	}
	sess, err := s.loadSession(ctx, f.sessionHash)
	if err != nil || sess.uid != f.userID || !s.now().Before(sess.expires) {
		page(w, http.StatusBadRequest, "Start again", "Your Unbottle session ended. Sign in and link GitHub again.")
		return
	}
	raw, err := s.open(f.pending)
	var p pendingClaim
	if err != nil || json.Unmarshal([]byte(raw), &p) != nil {
		page(w, http.StatusBadRequest, "Start again", "This link can't be completed.")
		return
	}
	var wid string
	s.DB.QueryRowContext(ctx, `SELECT COALESCE(workos_user_id,'') FROM users WHERE id=?`, f.userID).Scan(&wid)
	if err := s.ClaimLegacyAccount(ctx, p.Legacy, f.userID, p.GitHub, wid, "online", map[string]any{"githubLogin": p.Login, "tenant": f.tenantID}); err != nil {
		s.audit(ctx, audit.Entry{TenantID: f.tenantID, ActorID: f.userID, ActorKind: audit.KindUser, Action: "account.claim_refused", Detail: map[string]any{"githubId": p.GitHub, "reason": err.Error()}})
		page(w, http.StatusConflict, "Account not claimed", err.Error())
		return
	}
	s.DB.ExecContext(ctx, `UPDATE users SET login=?, github_linked_at=? WHERE id=?`, p.Login, ts(s.now()), p.Legacy)
	if err := s.storeToken(ctx, p.Legacy, gh.Token{AccessToken: p.Access, RefreshToken: p.Refresh, ExpiresAt: parseTS(p.Exp), RefreshExpiresAt: parseTS(p.RExp)}); err != nil {
		slog.Warn("store GitHub token after claim", "err", err)
	}
	s.BindImported(ctx, p.Legacy, p.GitHub)
	http.Redirect(w, r, SafeReturn(p.Return), http.StatusFound)
}
