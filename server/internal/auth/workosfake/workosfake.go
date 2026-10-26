// Package workosfake is an in-memory stand-in for the parts of the WorkOS API Unbottle uses,
// speaking the same HTTP protocol so the official SDK (and its JWT verification) runs
// unchanged against it: AuthKit code exchange with PKCE, refresh, organization selection,
// RS256 access tokens with a JWKS endpoint, organization memberships, session revocation,
// the events list and signed webhooks. It is a test fixture, not a description of WorkOS's
// complete behaviour.
package workosfake

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	workos "github.com/workos/workos-go/v10"
)

type Membership struct {
	ID        string
	User      string
	Org       string
	Status    string // active | inactive | pending
	Role      string
	UpdatedAt time.Time
}

type session struct {
	id      string
	user    string
	org     string
	revoked bool
}

type Fake struct {
	ClientID string
	Issuer   string
	// WebhookSecret signs webhooks sent with Webhook.
	WebhookSecret string

	mu        sync.Mutex
	key       *rsa.PrivateKey
	kid       string
	users     map[string]string    // id -> email
	names     map[string][2]string // id -> first, last name (default "Test", id without "user_")
	members   map[string]*Membership
	codes     map[string]codeGrant
	refresh   map[string]string // refresh token -> session id
	sessions  map[string]*session
	pending   map[string]string // pending token -> user
	events    []workos.EventSchema
	down      bool
	n         int
	impersona bool
	// RequireSelection makes code exchange answer organization_selection_required for
	// users in more than one organization, as WorkOS does when configured to.
	RequireSelection bool
	// TokenClientID overrides the client_id claim (to simulate another application's token).
	TokenClientID string
	calls         map[string]int
	loggedOut     []string
}

type codeGrant struct {
	user, challenge, org string
}

func New(clientID string) *Fake {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return &Fake{ClientID: clientID, Issuer: "https://api.workos.com/", WebhookSecret: "whsec_test_secret", key: k, kid: "key_1",
		users: map[string]string{}, members: map[string]*Membership{}, codes: map[string]codeGrant{}, refresh: map[string]string{},
		sessions: map[string]*session{}, pending: map[string]string{}, calls: map[string]int{}}
}

func (f *Fake) id(prefix string) string {
	f.n++
	return fmt.Sprintf("%s_%04d%s", prefix, f.n, strings.Repeat("x", 4))
}

// AddUser registers a WorkOS user.
func (f *Fake) AddUser(id, email string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[id] = email
}

// SetName gives a user a display name, e.g. so two users can share one.
func (f *Fake) SetName(id, first, last string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.names == nil {
		f.names = map[string][2]string{}
	}
	f.names[id] = [2]string{first, last}
}

// SetMembership creates or changes user's membership of org and records the event.
func (f *Fake) SetMembership(user, org, status, role string) *Membership {
	f.mu.Lock()
	defer f.mu.Unlock()
	var m *Membership
	for _, x := range f.members {
		if x.User == user && x.Org == org {
			m = x
		}
	}
	ev := "organization_membership.updated"
	if m == nil {
		m = &Membership{ID: f.id("om"), User: user, Org: org}
		f.members[m.ID] = m
		ev = "organization_membership.created"
	}
	m.Status, m.Role, m.UpdatedAt = status, role, time.Now().UTC()
	f.events = append(f.events, f.event(ev, f.membershipJSON(m)))
	return m
}

// DeleteMembership removes it and records the event.
func (f *Fake) DeleteMembership(user, org string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, x := range f.members {
		if x.User == user && x.Org == org {
			x.UpdatedAt = time.Now().UTC()
			f.events = append(f.events, f.event("organization_membership.deleted", f.membershipJSON(x)))
			delete(f.members, id)
		}
	}
}

// RevokeSessions ends every session of user (as a WorkOS dashboard revocation would).
func (f *Fake) RevokeSessions(user string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.user == user && !s.revoked {
			s.revoked = true
			f.events = append(f.events, f.event("session.revoked", map[string]any{"object": "session", "id": s.id, "user_id": s.user}))
		}
	}
}

// SetDown makes every API call fail with 503.
func (f *Fake) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// SetImpersonation makes new sign-ins carry an impersonator.
func (f *Fake) SetImpersonation(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.impersona = on
}

func (f *Fake) Called(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[key]
}

// LoggedOut lists the sessions ended through the browser logout URL, in order.
func (f *Fake) LoggedOut() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.loggedOut...)
}

// Authorize simulates the hosted AuthKit page: user signs in, and the browser is sent to
// redirectURI with a code bound to the PKCE challenge. It returns that callback URL.
func (f *Fake) Authorize(authorizeURL, user string) (string, error) {
	u, err := url.Parse(authorizeURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if q.Get("provider") != "authkit" {
		return "", fmt.Errorf("hosted AuthKit sign-in requires provider=authkit")
	}
	if q.Get("client_id") != f.ClientID || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		return "", fmt.Errorf("authorize URL lacks client or PKCE: %s", authorizeURL)
	}
	f.mu.Lock()
	code := f.id("code")
	f.codes[code] = codeGrant{user: user, challenge: q.Get("code_challenge"), org: q.Get("organization_id")}
	f.mu.Unlock()
	cb, _ := url.Parse(q.Get("redirect_uri"))
	cq := cb.Query()
	cq.Set("code", code)
	cq.Set("state", q.Get("state"))
	cb.RawQuery = cq.Encode()
	return cb.String(), nil
}

func (f *Fake) membershipJSON(m *Membership) map[string]any {
	return map[string]any{"object": "organization_membership", "id": m.ID, "user_id": m.User, "organization_id": m.Org, "status": m.Status,
		"role": map[string]any{"slug": m.Role}, "created_at": m.UpdatedAt.Format(time.RFC3339Nano), "updated_at": m.UpdatedAt.Format(time.RFC3339Nano)}
}

func (f *Fake) event(typ string, data map[string]any) workos.EventSchema {
	return workos.EventSchema{Object: "event", ID: f.id("event"), Event: typ, Data: data, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
}

// LastEvent returns the newest event (to deliver as a webhook).
func (f *Fake) LastEvent() workos.EventSchema {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.events[len(f.events)-1]
}

// ClearEvents forgets recorded events (so polling sees nothing, simulating loss).
func (f *Fake) ClearEvents() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = nil
}

// Webhook builds a signed webhook delivery for ev, signed at ts.
func (f *Fake) Webhook(target string, ev workos.EventSchema, ts time.Time, secret string) *http.Request {
	body, _ := json.Marshal(ev)
	t := fmt.Sprint(ts.UnixMilli())
	sig := workos.ComputeWebhookSignature(secret, t, string(body))
	req, _ := http.NewRequest("POST", target, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("WorkOS-Signature", "t="+t+", v1="+sig)
	return req
}

func (f *Fake) activeOrgs(user string) []string {
	var out []string
	for _, m := range f.members {
		if m.User == user && m.Status == "active" {
			out = append(out, m.Org)
		}
	}
	return out
}

func (f *Fake) memberActive(user, org string) bool {
	for _, m := range f.members {
		if m.User == user && m.Org == org && m.Status == "active" {
			return true
		}
	}
	return false
}

// issue creates a session (or continues sid) and returns the authenticate response.
func (f *Fake) issue(user, org, sid string) map[string]any {
	if sid == "" {
		sid = f.id("session")
		f.sessions[sid] = &session{id: sid, user: user, org: org}
	}
	f.sessions[sid].org = org
	rt := f.id("rt")
	f.refresh[rt] = sid
	claims := map[string]any{"iss": f.Issuer, "sub": user, "sid": sid, "exp": time.Now().Add(5 * time.Minute).Unix(), "iat": time.Now().Unix(),
		"client_id": f.ClientID}
	if f.TokenClientID != "" {
		claims["client_id"] = f.TokenClientID
	}
	if org != "" {
		claims["org_id"] = org
		for _, m := range f.members {
			if m.User == user && m.Org == org {
				claims["role"] = m.Role
			}
		}
	}
	resp := map[string]any{
		"user":          f.userObject(user),
		"access_token":  f.sign(claims),
		"refresh_token": rt,
	}
	if org != "" {
		resp["organization_id"] = org
	}
	if f.impersona {
		resp["impersonator"] = map[string]any{"email": "admin@workos.example", "reason": "support"}
	}
	return resp
}

func (f *Fake) sign(claims map[string]any) string {
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": f.kid})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, d[:])
	if err != nil {
		panic(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func oauthErr(w http.ResponseWriter, code, desc string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code, "error_description": desc})
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[r.Method+" "+r.URL.Path]++
	if f.down {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/sso/jwks/"+f.ClientID:
		pub := f.key.PublicKey
		writeJSON(w, 200, map[string]any{"keys": []map[string]any{{"kty": "RSA", "kid": f.kid, "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())}}})
	case r.Method == "POST" && r.URL.Path == "/user_management/authenticate":
		var in map[string]string
		json.NewDecoder(r.Body).Decode(&in)
		if in["client_id"] != f.ClientID || in["client_secret"] == "" {
			writeJSON(w, 401, map[string]string{"error": "invalid_client"})
			return
		}
		switch in["grant_type"] {
		case "authorization_code":
			g, ok := f.codes[in["code"]]
			delete(f.codes, in["code"])
			sum := sha256.Sum256([]byte(in["code_verifier"]))
			if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
				oauthErr(w, "invalid_grant", "code invalid, used or PKCE mismatch")
				return
			}
			orgs := f.activeOrgs(g.user)
			if g.org != "" {
				if !f.memberActive(g.user, g.org) {
					oauthErr(w, "invalid_grant", "not a member")
					return
				}
				writeJSON(w, 200, f.issue(g.user, g.org, ""))
				return
			}
			if f.RequireSelection && len(orgs) > 1 {
				tok := f.id("pending")
				f.pending[tok] = g.user
				var list []map[string]string
				for _, o := range orgs {
					list = append(list, map[string]string{"id": o, "name": o})
				}
				writeJSON(w, 403, map[string]any{"code": "organization_selection_required", "message": "select", "pending_authentication_token": tok,
					"user": map[string]any{"id": g.user, "email": f.users[g.user]}, "organizations": list})
				return
			}
			org := ""
			if len(orgs) == 1 {
				org = orgs[0]
			}
			writeJSON(w, 200, f.issue(g.user, org, ""))
		case "refresh_token":
			sid, ok := f.refresh[in["refresh_token"]]
			delete(f.refresh, in["refresh_token"]) // rotated
			s := f.sessions[sid]
			if !ok || s == nil || s.revoked {
				oauthErr(w, "invalid_grant", "refresh token revoked")
				return
			}
			org := in["organization_id"]
			if org == "" {
				org = s.org
			}
			if org != "" && !f.memberActive(s.user, org) {
				oauthErr(w, "invalid_grant", "user is not a member of the organization")
				return
			}
			writeJSON(w, 200, f.issue(s.user, org, sid))
		case "urn:workos:oauth:grant-type:organization-selection":
			user, ok := f.pending[in["pending_authentication_token"]]
			delete(f.pending, in["pending_authentication_token"])
			if !ok || !f.memberActive(user, in["organization_id"]) {
				oauthErr(w, "invalid_grant", "selection invalid")
				return
			}
			writeJSON(w, 200, f.issue(user, in["organization_id"], ""))
		default:
			oauthErr(w, "unsupported_grant_type", in["grant_type"])
		}
	case r.Method == "GET" && r.URL.Path == "/user_management/organization_memberships":
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			writeJSON(w, 401, map[string]string{"message": "unauthorized"})
			return
		}
		q := r.URL.Query()
		var data []map[string]any
		for _, m := range f.members {
			if (q.Get("user_id") == "" || m.User == q.Get("user_id")) && (q.Get("organization_id") == "" || m.Org == q.Get("organization_id")) {
				data = append(data, f.membershipJSON(m))
			}
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": data, "list_metadata": map[string]any{"before": nil, "after": nil}})
	case r.Method == "POST" && r.URL.Path == "/user_management/sessions/revoke":
		var in map[string]string
		json.NewDecoder(r.Body).Decode(&in)
		if s := f.sessions[in["session_id"]]; s != nil {
			s.revoked = true
		}
		w.WriteHeader(200)
		w.Write([]byte("{}"))
	case r.Method == "GET" && r.URL.Path == "/user_management/sessions/logout":
		// The browser-facing logout: ends the session (and, at WorkOS, the hosted sign-in)
		// and returns to return_to.
		s := f.sessions[r.URL.Query().Get("session_id")]
		if s == nil {
			http.Error(w, "unknown session", http.StatusBadRequest)
			return
		}
		s.revoked = true
		f.loggedOut = append(f.loggedOut, s.id)
		if to := r.URL.Query().Get("return_to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		w.WriteHeader(200)
	case r.Method == "GET" && r.URL.Path == "/events":
		after := r.URL.Query().Get("after")
		types := map[string]bool{}
		for _, t := range r.URL.Query()["events"] {
			types[t] = true
		}
		var data []workos.EventSchema
		started := after == ""
		for _, e := range f.events {
			if !started {
				started = e.ID == after
				continue
			}
			if len(types) == 0 || types[e.Event] {
				data = append(data, e)
			}
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": data, "list_metadata": map[string]any{"after": nil}})
	default:
		http.NotFound(w, r)
	}
}

func (f *Fake) userObject(user string) map[string]any {
	first, last := "Test", strings.TrimPrefix(user, "user_")
	if n, ok := f.names[user]; ok {
		first, last = n[0], n[1]
	}
	return map[string]any{"object": "user", "id": user, "email": f.users[user], "first_name": first, "last_name": last}
}
