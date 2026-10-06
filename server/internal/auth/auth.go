// Package auth signs users in with GitHub and resolves each request to a user with a
// GitHub client acting as them.
//
// Browser sessions use an opaque cookie whose SHA-256 is stored server-side, with a
// per-session CSRF token required on writes. CLI and CI use bearer API tokens (also
// stored hashed). GitHub tokens are encrypted at rest with AES-GCM.
package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

const (
	cookieName  = "unbottle_session"
	sessionTTL  = 30 * 24 * time.Hour
	stateTTL    = 10 * time.Minute
	tokenPrefix = "unbottle_"
)

type User struct {
	ID        int64  `json:"id"`
	GitHubID  int64  `json:"githubId"`
	Login     string `json:"login"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
}

type Identity struct {
	User   User
	GH     *gh.Client // acts as the user; nil in dev mode without a token
	CSRF   string     // empty for bearer-token requests
	Bearer bool
}

type Service struct {
	DB        *sql.DB
	OAuth     *gh.OAuth // nil: single-user dev mode
	APIURL    string    // GitHub REST base for user clients
	PublicURL string
	key       []byte

	// Dev mode: everyone is this user, acting with this client (may be nil).
	DevUser   User
	DevClient *gh.Client

	mu      sync.Mutex
	clients map[int64]cachedClient
}

type cachedClient struct {
	c      *gh.Client
	expiry time.Time
}

// New derives the encryption key from secret. Changing the secret makes stored GitHub
// tokens undecryptable, which simply forces users to sign in again.
func New(db *sql.DB, secret string) (*Service, error) {
	if len(secret) < 32 {
		return nil, errors.New("UNBOTTLE_SECRET must be at least 32 characters")
	}
	k := sha256.Sum256([]byte("unbottle-token-encryption:" + secret))
	return &Service{DB: db, key: k[:], clients: map[int64]cachedClient{}}, nil
}

func (s *Service) Enabled() bool { return s.OAuth != nil }

func randToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hash(v string) string {
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}

func (s *Service) seal(plain string) ([]byte, error) {
	if plain == "" {
		return nil, nil
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	rand.Read(nonce)
	return g.Seal(nonce, nonce, []byte(plain), nil), nil
}

func (s *Service) open(sealed []byte) (string, error) {
	if len(sealed) == 0 {
		return "", nil
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(sealed) < g.NonceSize() {
		return "", errors.New("sealed token too short")
	}
	out, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], nil)
	return string(out), err
}

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// --- Request authentication ---

type ctxKey struct{}

func FromContext(ctx context.Context) (*Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(*Identity)
	return id, ok
}

func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

var ErrUnauthenticated = errors.New("sign in required")

// Authenticate resolves the request's user from a bearer API token or session cookie.
func (s *Service) Authenticate(r *http.Request) (*Identity, error) {
	if !s.Enabled() {
		return &Identity{User: s.DevUser, GH: s.DevClient}, nil
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return s.fromAPIToken(r.Context(), strings.TrimPrefix(h, "Bearer "))
	}
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return nil, ErrUnauthenticated
	}
	var uid int64
	var csrf, exp string
	err = s.DB.QueryRowContext(r.Context(), `SELECT user_id, csrf, expires_at FROM sessions WHERE id_hash=?`, hash(c.Value)).Scan(&uid, &csrf, &exp)
	if err != nil || time.Now().After(parseTS(exp)) {
		return nil, ErrUnauthenticated
	}
	id, err := s.identity(r.Context(), uid)
	if err != nil {
		return nil, err
	}
	id.CSRF = csrf
	return id, nil
}

func (s *Service) fromAPIToken(ctx context.Context, tok string) (*Identity, error) {
	if !strings.HasPrefix(tok, tokenPrefix) {
		return nil, ErrUnauthenticated
	}
	var uid, tid int64
	if err := s.DB.QueryRowContext(ctx, `SELECT id, user_id FROM api_tokens WHERE hash=?`, hash(tok)).Scan(&tid, &uid); err != nil {
		return nil, ErrUnauthenticated
	}
	s.DB.ExecContext(ctx, `UPDATE api_tokens SET last_used_at=? WHERE id=?`, ts(time.Now()), tid)
	id, err := s.identity(ctx, uid)
	if err != nil {
		return nil, err
	}
	id.Bearer = true
	return id, nil
}

// identity loads the user and a GitHub client acting as them, refreshing expiring tokens.
func (s *Service) identity(ctx context.Context, uid int64) (*Identity, error) {
	var u User
	var access, refresh []byte
	var exp, rexp string
	err := s.DB.QueryRowContext(ctx, `SELECT id, github_id, login, name, avatar_url, access_token, refresh_token, token_expires_at, refresh_expires_at FROM users WHERE id=?`, uid).
		Scan(&u.ID, &u.GitHubID, &u.Login, &u.Name, &u.AvatarURL, &access, &refresh, &exp, &rexp)
	if err != nil {
		return nil, ErrUnauthenticated
	}
	s.mu.Lock()
	cc, ok := s.clients[uid]
	s.mu.Unlock()
	if ok && (cc.expiry.IsZero() || time.Until(cc.expiry) > 2*time.Minute) {
		return &Identity{User: u, GH: cc.c}, nil
	}
	tok, err := s.open(access)
	if err != nil {
		return nil, fmt.Errorf("%w: stored GitHub token unreadable (secret changed?)", ErrUnauthenticated)
	}
	expiry := parseTS(exp)
	if !expiry.IsZero() && time.Until(expiry) < 2*time.Minute {
		rt, err := s.open(refresh)
		if err != nil || rt == "" || (!parseTS(rexp).IsZero() && time.Now().After(parseTS(rexp))) {
			return nil, fmt.Errorf("%w: GitHub session expired", ErrUnauthenticated)
		}
		nt, err := s.OAuth.Refresh(ctx, rt)
		if err != nil {
			slog.Warn("refresh GitHub token", "user", u.Login, "err", err)
			return nil, fmt.Errorf("%w: GitHub session expired", ErrUnauthenticated)
		}
		if err := s.storeToken(ctx, uid, nt); err != nil {
			return nil, err
		}
		tok, expiry = nt.AccessToken, nt.ExpiresAt
	}
	c, err := gh.NewWithToken(tok, s.APIURL)
	if err != nil {
		return nil, err
	}
	c.Login = u.Login
	s.mu.Lock()
	s.clients[uid] = cachedClient{c, expiry}
	s.mu.Unlock()
	return &Identity{User: u, GH: c}, nil
}

func (s *Service) storeToken(ctx context.Context, uid int64, t gh.Token) error {
	a, err := s.seal(t.AccessToken)
	if err != nil {
		return err
	}
	r, err := s.seal(t.RefreshToken)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE users SET access_token=?, refresh_token=?, token_expires_at=?, refresh_expires_at=? WHERE id=?`,
		a, r, ts(t.ExpiresAt), ts(t.RefreshExpiresAt), uid)
	s.mu.Lock()
	delete(s.clients, uid)
	s.mu.Unlock()
	return err
}

// CheckCSRF enforces the double-submit token on cookie-authenticated writes.
func CheckCSRF(r *http.Request, id *Identity) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if id.Bearer || id.CSRF == "" {
		return true
	}
	got := r.Header.Get("X-CSRF-Token")
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(id.CSRF)) == 1
}

// --- OAuth web flow ---

func (s *Service) redirectURI() string { return strings.TrimRight(s.PublicURL, "/") + "/auth/callback" }

// Login starts the flow. ?cli_port=N&cli_nonce=X hands the result to a CLI listening on
// loopback, so the CLI never sees the GitHub token, only an Unbottle API token.
func (s *Service) Login(w http.ResponseWriter, r *http.Request) {
	if !s.Enabled() {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	state := randToken(24)
	returnTo := safeReturn(r.URL.Query().Get("return_to"))
	port, _ := strconv.Atoi(r.URL.Query().Get("cli_port"))
	if port < 1024 || port > 65535 {
		port = 0
	}
	nonce := r.URL.Query().Get("cli_nonce")
	if len(nonce) > 128 {
		nonce = ""
	}
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO oauth_states(state, return_to, cli_port, cli_nonce) VALUES(?,?,?,?)`, state, returnTo, port, nonce); err != nil {
		http.Error(w, "could not start sign-in", http.StatusInternalServerError)
		return
	}
	s.DB.ExecContext(r.Context(), `DELETE FROM oauth_states WHERE created_at < ?`, ts(time.Now().Add(-stateTTL)))
	http.Redirect(w, r, s.OAuth.AuthorizeURL(s.redirectURI(), state), http.StatusFound)
}

func safeReturn(p string) string {
	// Only same-origin paths; reject scheme-relative and backslash tricks.
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, "\\\\") {
		return "/"
	}
	return p
}

func (s *Service) Callback(w http.ResponseWriter, r *http.Request) {
	if !s.Enabled() {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		http.Error(w, "GitHub sign-in was cancelled: "+e, http.StatusForbidden)
		return
	}
	var returnTo, nonce, created string
	var port int
	err := s.DB.QueryRowContext(r.Context(), `DELETE FROM oauth_states WHERE state=? RETURNING return_to, cli_port, cli_nonce, created_at`, q.Get("state")).
		Scan(&returnTo, &port, &nonce, &created)
	if err != nil || time.Since(parseTS(created)) > stateTTL {
		http.Error(w, "sign-in link expired; try again", http.StatusBadRequest)
		return
	}
	tok, err := s.OAuth.Exchange(r.Context(), q.Get("code"), s.redirectURI())
	if err != nil {
		slog.Warn("oauth exchange", "err", err)
		http.Error(w, "GitHub sign-in failed", http.StatusBadGateway)
		return
	}
	c, err := gh.NewWithToken(tok.AccessToken, s.APIURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	gu, err := c.Me(r.Context())
	if err != nil {
		http.Error(w, "could not read your GitHub profile", http.StatusBadGateway)
		return
	}
	uid, err := s.upsertUser(r.Context(), gu, tok)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if port > 0 {
		apiTok, err := s.CreateAPIToken(r.Context(), uid, "CLI ("+time.Now().Format("2006-01-02")+")")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cb := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Path: "/callback",
			RawQuery: url.Values{"token": {apiTok}, "nonce": {nonce}, "login": {gu.Login}}.Encode()}
		http.Redirect(w, r, cb.String(), http.StatusFound)
		return
	}
	if err := s.startSession(w, r, uid); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, returnTo, http.StatusFound)
}

func (s *Service) upsertUser(ctx context.Context, gu gh.User, tok gh.Token) (int64, error) {
	var uid int64
	err := s.DB.QueryRowContext(ctx, `INSERT INTO users(github_id, login, name, avatar_url) VALUES(?,?,?,?)
		ON CONFLICT(github_id) DO UPDATE SET login=excluded.login, name=excluded.name, avatar_url=excluded.avatar_url,
		  last_seen_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		RETURNING id`, gu.ID, gu.Login, gu.Name, gu.AvatarURL).Scan(&uid)
	if err != nil {
		return 0, err
	}
	return uid, s.storeToken(ctx, uid, tok)
}

func (s *Service) startSession(w http.ResponseWriter, r *http.Request, uid int64) error {
	sid := randToken(32)
	_, err := s.DB.ExecContext(r.Context(), `INSERT INTO sessions(id_hash, user_id, csrf, expires_at) VALUES(?,?,?,?)`,
		hash(sid), uid, randToken(24), ts(time.Now().Add(sessionTTL)))
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: sid, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: strings.HasPrefix(s.PublicURL, "https://"), MaxAge: int(sessionTTL.Seconds()),
	})
	return nil
}

func (s *Service) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.DB.ExecContext(r.Context(), `DELETE FROM sessions WHERE id_hash=?`, hash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	w.WriteHeader(http.StatusNoContent)
}

// --- API tokens ---

type APIToken struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	CreatedAt  string `json:"createdAt"`
	LastUsedAt string `json:"lastUsedAt,omitempty"`
}

// CreateAPIToken returns the secret once; only its hash is stored.
func (s *Service) CreateAPIToken(ctx context.Context, uid int64, name string) (string, error) {
	tok := tokenPrefix + randToken(30)
	_, err := s.DB.ExecContext(ctx, `INSERT INTO api_tokens(user_id, name, hash, prefix) VALUES(?,?,?,?)`, uid, name, hash(tok), tok[:len(tokenPrefix)+6])
	return tok, err
}

func (s *Service) ListAPITokens(ctx context.Context, uid int64) ([]APIToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, prefix, created_at, last_used_at FROM api_tokens WHERE user_id=? ORDER BY id DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIToken{}
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.Name, &t.Prefix, &t.CreatedAt, &t.LastUsedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) RevokeAPIToken(ctx context.Context, uid, id int64) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM api_tokens WHERE id=? AND user_id=?`, id, uid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ClientFor returns a GitHub client acting as a stored user, for work done on their
// behalf outside a request (e.g. finishing a review submission). Nil if unavailable.
func (s *Service) ClientFor(ctx context.Context, login string) *gh.Client {
	if !s.Enabled() {
		return s.DevClient
	}
	var uid int64
	if err := s.DB.QueryRowContext(ctx, `SELECT id FROM users WHERE login=? COLLATE NOCASE`, login).Scan(&uid); err != nil {
		return nil
	}
	id, err := s.identity(ctx, uid)
	if err != nil {
		return nil
	}
	return id.GH
}
