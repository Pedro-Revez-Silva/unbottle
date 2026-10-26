package api

import (
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A refused WorkOS sign-in has no Unbottle session, so the ordinary sign-out can't end the
// identity provider's session and signing in again would return the same account. The
// refusal page offers a sign-out bound to the browser that signed in; it grants nothing.

var deniedFlow = regexp.MustCompile(`action="/auth/workos/denied-signout"><input type="hidden" name="flow" value="([^"]+)"`)

// signInPage completes AuthKit as user and returns the callback's status and page.
func (b *browser) signInPage(user string) (int, string) {
	b.e.t.Helper()
	cb, err := b.e.wo.Authorize(b.startSignIn(""), user)
	if err != nil {
		b.e.t.Fatal(err)
	}
	resp, err := b.c.Get(cb)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

var continueLink = regexp.MustCompile(`<a href="([^"]+)">Continue signing out</a>`)

// deniedSignOut posts the refusal page's sign-out form. It returns the response and the
// identity provider's logout URL the answer continues to, if any.
func (b *browser) deniedSignOut(flow, origin string) (*http.Response, string) {
	b.e.t.Helper()
	req, _ := http.NewRequest("POST", b.e.ts.URL+"/auth/workos/denied-signout", strings.NewReader(url.Values{"flow": {flow}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := continueLink.FindStringSubmatch(string(body))
	if m == nil {
		return resp, ""
	}
	if !strings.Contains(string(body), `<meta http-equiv="refresh" content="0;url=`+m[1]+`">`) {
		b.e.t.Fatalf("sign-out page doesn't continue automatically:\n%s", body)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") || !strings.Contains(csp, "default-src 'none'") {
		b.e.t.Fatalf("sign-out page CSP: %q", csp)
	}
	return resp, html.UnescapeString(m[1])
}

func (e *wenv) denied(b *browser, user string) string {
	e.t.Helper()
	code, body := b.signInPage(user)
	m := deniedFlow.FindStringSubmatch(body)
	if code != 403 || !strings.Contains(body, "No workspace access") || m == nil {
		e.t.Fatalf("refusal page: %d\n%s", code, body)
	}
	if !strings.Contains(body, "You signed in as <strong>") {
		e.t.Fatalf("refusal page doesn't say which account was used:\n%s", body)
	}
	if strings.Contains(body, "rt_") || strings.Contains(body, "session_") {
		e.t.Fatalf("refusal page shows a WorkOS credential or session:\n%s", body)
	}
	return m[1]
}

func TestDeniedSignInCanSignOutAndUseAnotherAccount(t *testing.T) {
	e := newWorkOSEnv(t)
	// The invited account and a different WorkOS user (e.g. the same person through another
	// sign-in method) with the same email: never matched or merged.
	e.member("user_alice", orgAcme, "member")
	e.wo.AddUser("user_other", "alice@example.test")

	// This browser is signed in as Alice; another browser of Alice's too.
	b := e.newBrowser()
	if resp := b.signIn("user_alice", ""); resp.StatusCode != 302 {
		t.Fatalf("alice: %d", resp.StatusCode)
	}
	elsewhere := e.newBrowser()
	if resp := elsewhere.signIn("user_alice", ""); resp.StatusCode != 302 {
		t.Fatalf("alice elsewhere: %d", resp.StatusCode)
	}
	revokes := e.wo.Called("POST /user_management/sessions/revoke")

	// Refused, with a sign-out that another browser can't use.
	flow := e.denied(b, "user_other")
	if resp, next := e.newBrowser().deniedSignOut(flow, ""); resp.StatusCode != 400 || next != "" {
		t.Fatalf("sign-out from another browser: %d", resp.StatusCode)
	}
	if len(e.wo.LoggedOut()) != 0 || b.do("GET", "/api/me", nil, nil) != 200 {
		t.Fatal("a refused attempt from another browser ended a session")
	}

	// Cross-site posts are refused before the state is used.
	flow = e.denied(b, "user_other")
	if resp, next := b.deniedSignOut(flow, "https://evil.example"); resp.StatusCode != 403 || next != "" {
		t.Fatalf("cross-site sign-out: %d", resp.StatusCode)
	}
	if b.do("GET", "/api/me", nil, nil) != 200 {
		t.Fatal("cross-site post ended the session")
	}

	resp, next := b.deniedSignOut(flow, e.ts.URL)
	loc, _ := url.Parse(next)
	if resp.StatusCode != 200 || loc == nil || loc.Path != "/user_management/sessions/logout" || loc.Query().Get("return_to") != e.ts.URL+"/" {
		t.Fatalf("sign-out: %d %q", resp.StatusCode, next)
	}
	if strings.Contains(loc.RawQuery, "rt_") || strings.Contains(loc.RawQuery, "token") {
		t.Fatalf("logout URL carries a credential: %s", loc)
	}
	sid := loc.Query().Get("session_id")
	var cleared []string
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			cleared = append(cleared, c.Name)
		}
	}
	if !strings.Contains(strings.Join(cleared, ","), "unbottle_session") || !strings.Contains(strings.Join(cleared, ","), "unbottle_flow") {
		t.Fatalf("sign-out kept cookies: cleared %v", cleared)
	}
	// This browser's earlier Alice session ended (its WorkOS session revoked); the refused
	// session is left to the browser's logout, not revoked first. Alice's other browser is
	// untouched.
	if b.do("GET", "/api/me", nil, nil) != 401 || elsewhere.do("GET", "/api/me", nil, nil) != 200 {
		t.Fatal("wrong sessions ended")
	}
	if n := e.wo.Called("POST /user_management/sessions/revoke"); n != revokes+1 {
		t.Fatalf("revocations: %d, want %d", n, revokes+1)
	}
	if out := b.get(loc.String()); out.StatusCode != 302 || out.Header.Get("Location") != e.ts.URL+"/" {
		t.Fatalf("provider logout: %d %s", out.StatusCode, out.Header.Get("Location"))
	}
	if got := e.wo.LoggedOut(); len(got) != 1 || got[0] != sid {
		t.Fatalf("provider sessions logged out: %v, want [%s]", got, sid)
	}

	// The link is single-use.
	if resp, next := b.deniedSignOut(flow, e.ts.URL); resp.StatusCode != 400 || next != "" || len(e.wo.LoggedOut()) != 1 {
		t.Fatalf("replayed sign-out: %d", resp.StatusCode)
	}

	// Nothing was granted to the refused account, and Alice's account is unchanged.
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM users u WHERE u.workos_user_id='user_other' AND (
		EXISTS(SELECT 1 FROM sessions s WHERE s.user_id=u.id) OR EXISTS(SELECT 1 FROM tenant_members m WHERE m.user_id=u.id)
		OR EXISTS(SELECT 1 FROM repo_grants g WHERE g.user_id=u.id) OR EXISTS(SELECT 1 FROM api_tokens t WHERE t.user_id=u.id))`).Scan(&n)
	if n != 0 {
		t.Fatal("the refused account was granted a session, membership, grant or token")
	}
	var aliceWorkOS string
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM users WHERE email='alice@example.test'`).Scan(&n)
	e.srv.DB.QueryRow(`SELECT workos_user_id FROM users WHERE email='alice@example.test'`).Scan(&aliceWorkOS)
	if n != 1 || aliceWorkOS != "user_alice" {
		t.Fatalf("accounts matched by email: %d %q", n, aliceWorkOS)
	}
	if code := b.do("GET", "/api/repos", nil, nil); code != 401 {
		t.Fatalf("repositories after refusal: %d", code)
	}

	// The same browser can now sign in with another account.
	if resp := b.signIn("user_alice", ""); resp.StatusCode != 302 || b.do("GET", "/api/me", nil, nil) != 200 {
		t.Fatalf("sign in after sign-out: %d", resp.StatusCode)
	}

	// The link expires with the sign-in state.
	flow = e.denied(b, "user_other")
	e.advance(11 * time.Minute)
	if resp, next := b.deniedSignOut(flow, ""); resp.StatusCode != 400 || next != "" {
		t.Fatalf("expired sign-out: %d", resp.StatusCode)
	}
}

// Refusals after a WorkOS session exists (impersonation) offer the sign-out too; one that
// stopped at organization selection has no WorkOS session, and the page says so.
func TestDeniedSignInWithoutProviderSession(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("user_carol", orgAcme, "member")
	e.wo.SetImpersonation(true)
	code, body := e.newBrowser().signInPage("user_carol")
	if code != 403 || !strings.Contains(body, "Impersonation not allowed") || !deniedFlow.MatchString(body) {
		t.Fatalf("impersonation refusal: %d\n%s", code, body)
	}
	e.wo.SetImpersonation(false)

	e.wo.RequireSelection = true
	e.member("user_multi", orgEvil, "member")
	e.wo.SetMembership("user_multi", "org_other02", "active", "member")
	b := e.newBrowser()
	code, body = b.signInPage("user_multi")
	if code != 403 || !strings.Contains(body, "No workspace access") || deniedFlow.MatchString(body) ||
		!strings.Contains(body, "didn&#39;t start a session with your identity provider") {
		t.Fatalf("selection refusal: %d\n%s", code, body)
	}
	var n int
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM oauth_states WHERE purpose='workos_denied'`).Scan(&n)
	if n != 1 || b.do("GET", "/api/me", nil, nil) != 401 {
		t.Fatalf("selection refusal stored a sign-out (%d) or signed in", n)
	}
}

// The ordinary sign-out keeps its JSON answer and semantics.
func TestLogoutJSONUnchanged(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("user_alice", orgAcme, "member")
	b := e.newBrowser()
	if resp := b.signIn("user_alice", ""); resp.StatusCode != 302 {
		t.Fatalf("alice: %d", resp.StatusCode)
	}
	var out struct {
		LogoutURL string `json:"logoutUrl"`
	}
	revokes := e.wo.Called("POST /user_management/sessions/revoke")
	if code := b.do("POST", "/auth/logout", nil, &out); code != 200 {
		t.Fatalf("logout: %d", code)
	}
	u, _ := url.Parse(out.LogoutURL)
	if u == nil || u.Path != "/user_management/sessions/logout" || u.Query().Get("session_id") == "" || u.Query().Get("return_to") != e.ts.URL+"/" {
		t.Fatalf("logout URL: %q", out.LogoutURL)
	}
	if b.do("GET", "/api/me", nil, nil) != 401 || e.wo.Called("POST /user_management/sessions/revoke") != revokes+1 {
		t.Fatal("logout didn't end the session")
	}
	if code := b.do("POST", "/auth/logout", nil, &out); code != 200 || out.LogoutURL != "" {
		t.Fatalf("logout without a session: %d %q", code, out.LogoutURL)
	}
}
