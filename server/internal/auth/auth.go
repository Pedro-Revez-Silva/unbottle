// Package auth resolves each request to a local user acting in one tenant.
//
// Three modes exist (see Mode). In WorkOS mode a tenant is a configured WorkOS organization;
// users sign in with AuthKit, need an active membership that Unbottle re-verifies, and link
// a GitHub account separately to reach GitHub-backed repositories. GitHub-compatibility mode
// keeps the older GitHub sign-in with one fixed tenant. Dev mode is one local user on
// loopback.
//
// Browser sessions use an opaque cookie whose SHA-256 is stored server-side, bound to one
// tenant, with a per-session CSRF token required on writes. CLI and CI use bearer API tokens
// (stored hashed, bound to a tenant, with an expiry). GitHub tokens and WorkOS refresh tokens
// are encrypted at rest with AES-GCM.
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
	"hash/fnv"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

type Mode string

const (
	// ModeWorkOS is the secure hosted, multi-tenant mode.
	ModeWorkOS Mode = "workos"
	// ModeGitHub is the GitHub sign-in compatibility mode: one tenant, GitHub as identity.
	ModeGitHub Mode = "github-compat"
	// ModeDev is a single local user on a loopback address, for development and tests.
	ModeDev Mode = "dev"
)

// Fixed tenants seeded by the tenancy migration.
const (
	TenantLegacy int64 = 1 // quarantined pre-tenancy data; nobody can sign in to it
	TenantGitHub int64 = 2 // GitHub-compatibility mode
	TenantLocal  int64 = 3 // dev mode
)

const (
	stateTTL    = 10 * time.Minute
	tokenPrefix = "unbottle_"

	DefaultSessionTTL       = 7 * 24 * time.Hour
	DefaultCompatSessionTTL = 30 * 24 * time.Hour
	DefaultTokenTTL         = 90 * 24 * time.Hour
	DefaultIdentityLease    = time.Hour
	DefaultIdentityRecheck  = 5 * time.Minute

	upstreamTimeout = 4 * time.Second
)

type User struct {
	ID        int64  `json:"id"`
	GitHubID  int64  `json:"githubId"`
	Login     string `json:"login"` // linked GitHub login; "" when no GitHub account is linked
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
	Email     string `json:"email,omitempty"`
}

type Tenant struct {
	ID     int64  `json:"id"`
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	OrgID  string `json:"-"`
	Status string `json:"-"`
}

type Identity struct {
	User   User
	Tenant Tenant
	Role   string     // tenant role (WorkOS role slug); grants no repository access by itself
	GH     *gh.Client // acts as the user's linked GitHub account; nil when none
	CSRF   string     // empty for bearer-token requests
	Bearer bool
	// GHStale: the GitHub token expired and couldn't be refreshed (GitHub unreachable).
	GHStale bool
	// SessionHash identifies the browser session ("" for tokens and dev mode).
	SessionHash string
	// TokenHash identifies the API token a request authenticated with ("" otherwise).
	TokenHash string
	// IdentityVerifiedAt is when WorkOS last confirmed the session and membership.
	// IdentityDegraded: that confirmation is older than the recheck interval because WorkOS
	// couldn't be reached; it is honoured only within the identity lease.
	IdentityVerifiedAt time.Time
	IdentityDegraded   bool
	TokenExpiresAt     time.Time
}

type Service struct {
	DB        *sql.DB
	Mode      Mode
	OAuth     *gh.OAuth // GitHub OAuth: sign-in (compat) or account linking (WorkOS)
	APIURL    string    // GitHub REST base for user clients
	PublicURL string
	key       []byte
	secret    string

	// Dev mode: everyone is this user, acting with this client (may be nil).
	DevUser   User
	DevClient *gh.Client

	WorkOS WorkOS
	// IdentityLease bounds how long a WorkOS verification is honoured while WorkOS can't be
	// reached (0: never). IdentityRecheck is how often it is re-verified when it can be.
	IdentityLease      time.Duration
	IdentityRecheck    time.Duration
	SessionTTL         time.Duration
	TokenTTL           time.Duration
	AllowImpersonation bool

	// OnSignIn runs after a user signs in or links GitHub, e.g. to resume work blocked on
	// their credentials. OnRevoked runs when a user's access in a tenant (0: all tenants)
	// is withdrawn, so caches can drop it.
	OnSignIn  func(ctx context.Context, uid int64)
	OnRevoked func(uid, tenant int64)

	// Now is the clock (tests).
	Now func() time.Time

	mu            sync.Mutex
	clients       map[int64]cachedClient
	refreshing    map[int64]*sync.Mutex
	bgRefreshing  map[int64]bool
	refreshFailed map[int64]time.Time
	lockStripes   [256]sync.Mutex
	useMu         sync.Mutex
	useClaimed    map[string]time.Time
	usePruned     time.Time
	reconcilerWG  sync.WaitGroup
}

const tokenUseInterval = time.Minute

type cachedClient struct {
	c      *gh.Client
	expiry time.Time
}

// New derives the encryption key from secret. Changing the secret makes stored GitHub and
// WorkOS tokens undecryptable, which forces users to sign in (and link GitHub) again.
func New(db *sql.DB, secret string) (*Service, error) {
	if len(secret) < 32 {
		return nil, errors.New("UNBOTTLE_SECRET must be at least 32 characters")
	}
	k := sha256.Sum256([]byte("unbottle-token-encryption:" + secret))
	return &Service{DB: db, key: k[:], secret: secret, clients: map[int64]cachedClient{}}, nil
}

// Enabled reports whether people sign in (anything but dev mode).
func (s *Service) Enabled() bool { return s.mode() != ModeDev }

func (s *Service) mode() Mode {
	switch {
	case s.Mode != "":
		return s.Mode
	case s.OAuth != nil:
		return ModeGitHub
	}
	return ModeDev
}

// CurrentMode is the configured mode.
func (s *Service) CurrentMode() Mode { return s.mode() }

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) lease() time.Duration { return s.IdentityLease }

func (s *Service) recheck() time.Duration {
	if s.IdentityRecheck > 0 {
		return s.IdentityRecheck
	}
	return DefaultIdentityRecheck
}

func (s *Service) sessionTTL() time.Duration {
	switch {
	case s.SessionTTL > 0:
		return s.SessionTTL
	case s.mode() == ModeGitHub:
		return DefaultCompatSessionTTL
	}
	return DefaultSessionTTL
}

func (s *Service) tokenTTL() time.Duration {
	if s.TokenTTL > 0 {
		return s.TokenTTL
	}
	return DefaultTokenTTL
}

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
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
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

func ms(t time.Time) int64 { return t.UnixMilli() }

// lock returns a striped mutex for name (per session or per user and tenant) so concurrent
// requests share one upstream re-verification without growing a map over server uptime.
func (s *Service) lock(name string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(name))
	return &s.lockStripes[h.Sum32()%uint32(len(s.lockStripes))]
}

func (s *Service) audit(ctx context.Context, e audit.Entry) { audit.Record(ctx, s.DB, e) }

// --- Request context ---

type ctxKey struct{}
type systemKey struct{}

func FromContext(ctx context.Context) (*Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(*Identity)
	return id, ok && id != nil
}

func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// System marks ctx as trusted background work (sync workers, reconciliation, media
// processing). Missing identity is never treated as permission; code that needs to act on
// any repository has to say so with this.
func System(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, systemKey{}, reason)
}

func IsSystem(ctx context.Context) bool {
	_, ok := ctx.Value(systemKey{}).(string)
	return ok
}

var (
	ErrUnauthenticated = errors.New("sign in required")
	// ErrForbiddenHost: dev mode refuses requests addressed to a non-loopback host or sent
	// from a non-loopback origin (DNS rebinding).
	ErrForbiddenHost = errors.New("this development server only answers on loopback addresses")
	// ErrNotMember: the user has no active membership of the tenant.
	ErrNotMember = errors.New("you no longer have access to this workspace")
	// ErrIdentityUnverified: WorkOS couldn't confirm the session or membership within the
	// identity lease.
	ErrIdentityUnverified = errors.New("your workspace access can't be verified with the identity provider right now")
)

// Authenticate resolves the request's user and tenant from a bearer API token or session cookie.
func (s *Service) Authenticate(r *http.Request) (*Identity, error) {
	if s.mode() == ModeDev {
		if !LoopbackRequest(r) {
			return nil, ErrForbiddenHost
		}
		return s.devIdentity(), nil
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return s.fromAPIToken(r.Context(), strings.TrimPrefix(h, "Bearer "))
	}
	c, err := r.Cookie(s.cookieName())
	if err != nil || c.Value == "" {
		return nil, ErrUnauthenticated
	}
	return s.fromSession(r.Context(), c.Value)
}

func (s *Service) devIdentity() *Identity {
	return &Identity{User: s.DevUser, GH: s.DevClient, Role: "admin",
		Tenant: Tenant{ID: TenantLocal, Slug: "local", Name: "Local development", Kind: "dev", Status: "active"}}
}

// EnsureDevUser gives dev mode a stable local account, so authorship is recorded by ID.
func (s *Service) EnsureDevUser(ctx context.Context, login string) error {
	var uid int64
	err := s.DB.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM kv WHERE key='dev_user_id'`).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		res, err := s.DB.ExecContext(ctx, `INSERT INTO users(login, name) VALUES(?, 'Local developer')`, login)
		if err != nil {
			return err
		}
		uid, _ = res.LastInsertId()
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('dev_user_id', ?)`, fmt.Sprint(uid)); err != nil {
			return err
		}
		s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO tenant_members(tenant_id, user_id, role, status) VALUES(?,?, 'admin', 'active')`, TenantLocal, uid)
	} else if err != nil {
		return err
	} else {
		s.DB.ExecContext(ctx, `UPDATE users SET login=? WHERE id=?`, login, uid)
	}
	s.DevUser = User{ID: uid, Login: login, Name: "Local developer"}
	return nil
}

// LoopbackRequest: the Host (and Origin, when sent) name a loopback address.
func LoopbackRequest(r *http.Request) bool {
	if !loopbackHost(r.Host) {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		u, err := url.Parse(o)
		if err != nil || !loopbackHost(u.Host) {
			return false
		}
	}
	return true
}

func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Service) secureCookies() bool { return strings.HasPrefix(s.PublicURL, "https://") }

func (s *Service) cookieName() string {
	if s.secureCookies() {
		return "__Host-unbottle_session"
	}
	return "unbottle_session"
}

func (s *Service) tenantByID(ctx context.Context, id int64) (Tenant, error) {
	var t Tenant
	var org sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT id, slug, name, kind, COALESCE(workos_org_id,''), status FROM tenants WHERE id=?`, id).
		Scan(&t.ID, &t.Slug, &t.Name, &t.Kind, &org, &t.Status)
	t.OrgID = org.String
	return t, err
}

// usable: the tenant is active and belongs to this mode. Tenants of another mode (e.g. the
// GitHub-compatibility tenant in a WorkOS deployment) and the legacy quarantine never are.
func (s *Service) usable(t Tenant) bool {
	if t.Status != "active" {
		return false
	}
	switch s.mode() {
	case ModeWorkOS:
		return t.Kind == "workos" && t.OrgID != ""
	case ModeGitHub:
		return t.ID == TenantGitHub
	case ModeDev:
		return t.ID == TenantLocal
	}
	return false
}

func (s *Service) fromAPIToken(ctx context.Context, tok string) (*Identity, error) {
	if !strings.HasPrefix(tok, tokenPrefix) {
		return nil, ErrUnauthenticated
	}
	return s.fromTokenHash(ctx, hash(tok))
}

func (s *Service) fromTokenHash(ctx context.Context, h string) (*Identity, error) {
	var uid, tid, tenantID int64
	var exp, lastUsed string
	if err := s.DB.QueryRowContext(ctx, `SELECT id, user_id, tenant_id, expires_at, last_used_at FROM api_tokens WHERE hash=?`, h).Scan(&tid, &uid, &tenantID, &exp, &lastUsed); err != nil {
		return nil, ErrUnauthenticated
	}
	expiry := parseTS(exp)
	if expiry.IsZero() || !s.now().Before(expiry) {
		return nil, fmt.Errorf("%w: API token expired", ErrUnauthenticated)
	}
	t, err := s.tenantByID(ctx, tenantID)
	if err != nil || !s.usable(t) {
		return nil, ErrUnauthenticated
	}
	s.recordTokenUse(h, parseTS(lastUsed))
	id, err := s.identity(ctx, uid, t)
	if err != nil {
		return nil, err
	}
	id.Bearer = true
	id.TokenHash = h
	id.TokenExpiresAt = expiry
	return id, nil
}

func (s *Service) claimTokenUse(h string, last time.Time) (time.Time, time.Time, bool) {
	now := s.now().Round(0)
	cutoff := now.Add(-tokenUseInterval).Truncate(time.Second)
	if !last.Before(cutoff) {
		return now, cutoff, false
	}
	s.useMu.Lock()
	defer s.useMu.Unlock()
	if at, ok := s.useClaimed[h]; ok && !at.Before(cutoff) {
		return now, cutoff, false
	}
	if s.useClaimed == nil {
		s.useClaimed = map[string]time.Time{}
	}
	if len(s.useClaimed) >= 10000 && now.Sub(s.usePruned) >= tokenUseInterval {
		for k, at := range s.useClaimed {
			if at.Before(cutoff) {
				delete(s.useClaimed, k)
			}
		}
		s.usePruned = now
	}
	s.useClaimed[h] = now
	return now, cutoff, true
}

func (s *Service) recordTokenUse(h string, last time.Time) {
	now, cutoff, claimed := s.claimTokenUse(h, last)
	if !claimed {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.writeTokenUse(ctx, h, now, cutoff); err != nil {
			slog.Warn("recording API token use", "err", err)
		}
	}()
}

func (s *Service) writeTokenUse(ctx context.Context, h string, now, cutoff time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE api_tokens SET last_used_at=? WHERE hash=? AND last_used_at<?`, ts(now), h, ts(cutoff))
	return err
}

// Querier is the part of *sql.DB and *sql.Tx that StillActive needs.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// StillActive re-checks, inside the caller's transaction, that the credential behind id
// (its browser session or API token), the user and their membership of id's tenant are
// still active. A write that took long (a large push) calls it immediately before
// changing anything, in the same write transaction, so a revocation committed meanwhile
// wins. Dev mode has nothing to revoke.
func (s *Service) StillActive(ctx context.Context, q Querier, id *Identity) bool {
	if s.mode() == ModeDev {
		return true
	}
	if id == nil || id.User.ID == 0 {
		return false
	}
	now := ts(s.now())
	var n int
	// As in identity: the account must be active; WorkOS mode also needs an active
	// membership (the GitHub-compatibility tenant has no membership records of its own).
	q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u JOIN tenants t ON t.id=? WHERE u.id=? AND u.status='active' AND t.status='active'`, id.Tenant.ID, id.User.ID).Scan(&n)
	if n == 0 {
		return false
	}
	if s.mode() == ModeWorkOS {
		// The membership must be active and its last WorkOS verification within the
		// recheck interval or, while WorkOS can't be reached, the identity lease (the
		// same bound requests get; see requireMembership).
		var at int64
		if q.QueryRowContext(ctx, `SELECT verified_at FROM tenant_members WHERE tenant_id=? AND user_id=? AND status='active'`, id.Tenant.ID, id.User.ID).Scan(&at) != nil {
			return false
		}
		age := s.now().Sub(time.UnixMilli(at))
		if age >= s.recheck() && (s.lease() <= 0 || age >= s.lease()) {
			return false
		}
	}
	switch {
	case id.TokenHash != "":
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE hash=? AND user_id=? AND tenant_id=? AND expires_at>?`, id.TokenHash, id.User.ID, id.Tenant.ID, now).Scan(&n)
		return err == nil && n > 0
	case id.SessionHash != "":
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id_hash=? AND user_id=? AND tenant_id=? AND expires_at>?`, id.SessionHash, id.User.ID, id.Tenant.ID, now).Scan(&n)
		return err == nil && n > 0
	}
	return false
}

// Reverify authenticates id's credential (its API token or browser session) again, as a
// new request would: expiry, revocation, the user, the membership and, in WorkOS mode,
// re-verification with WorkOS within the identity lease. A write that took long (a large
// push, a merge) calls it after the slow part and before its write transaction, so the
// request's original authentication can't outlive the lease. It returns the fresh
// identity, which must be the same user in the same tenant.
func (s *Service) Reverify(ctx context.Context, id *Identity) (*Identity, error) {
	if s.mode() == ModeDev {
		return id, nil
	}
	if id == nil {
		return nil, ErrUnauthenticated
	}
	var fresh *Identity
	var err error
	switch {
	case id.TokenHash != "":
		fresh, err = s.fromTokenHash(ctx, id.TokenHash)
	case id.SessionHash != "":
		fresh, err = s.fromSessionHash(ctx, id.SessionHash)
	default:
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	if fresh.User.ID != id.User.ID || fresh.Tenant.ID != id.Tenant.ID {
		return nil, ErrUnauthenticated
	}
	return fresh, nil
}

// AuthenticateToken resolves an API token (the Git HTTP credential) like a bearer request.
func (s *Service) AuthenticateToken(ctx context.Context, tok string) (*Identity, error) {
	if s.mode() == ModeDev {
		return nil, ErrUnauthenticated
	}
	return s.fromAPIToken(ctx, tok)
}

type sessionRow struct {
	hash      string
	uid       int64
	csrf      string
	expires   time.Time
	tenant    int64
	workosSID string
	upstream  []byte
	validated time.Time
}

func (s *Service) loadSession(ctx context.Context, h string) (sessionRow, error) {
	r := sessionRow{hash: h}
	var exp string
	var validated int64
	err := s.DB.QueryRowContext(ctx, `SELECT user_id, csrf, expires_at, tenant_id, workos_session_id, upstream, validated_at FROM sessions WHERE id_hash=?`, h).
		Scan(&r.uid, &r.csrf, &exp, &r.tenant, &r.workosSID, &r.upstream, &validated)
	r.expires, r.validated = parseTS(exp), time.UnixMilli(validated)
	return r, err
}

func (s *Service) fromSession(ctx context.Context, cookie string) (*Identity, error) {
	return s.fromSessionHash(ctx, hash(cookie))
}

func (s *Service) fromSessionHash(ctx context.Context, h string) (*Identity, error) {
	sess, err := s.loadSession(ctx, h)
	if err != nil || !s.now().Before(sess.expires) {
		return nil, ErrUnauthenticated
	}
	t, err := s.tenantByID(ctx, sess.tenant)
	if err != nil || !s.usable(t) {
		return nil, ErrUnauthenticated
	}
	verified, degraded := time.Time{}, false
	if s.mode() == ModeWorkOS {
		if verified, degraded, err = s.checkSession(ctx, sess, t); err != nil {
			return nil, err
		}
	}
	id, err := s.identity(ctx, sess.uid, t)
	if err != nil {
		return nil, err
	}
	id.CSRF = sess.csrf
	id.SessionHash = sess.hash
	if s.mode() == ModeWorkOS && (verified.Before(id.IdentityVerifiedAt) || id.IdentityVerifiedAt.IsZero()) {
		id.IdentityVerifiedAt = verified
	}
	id.IdentityDegraded = id.IdentityDegraded || degraded
	return id, nil
}

// identity loads the user acting in tenant t: their account, tenant membership (verified
// with WorkOS in WorkOS mode) and a GitHub client for their linked GitHub account.
func (s *Service) identity(ctx context.Context, uid int64, t Tenant) (*Identity, error) {
	var u User
	var status string
	var gid sql.NullInt64
	var exp string
	var access []byte
	err := s.DB.QueryRowContext(ctx, `SELECT id, github_id, login, name, avatar_url, email, status, access_token, token_expires_at FROM users WHERE id=?`, uid).
		Scan(&u.ID, &gid, &u.Login, &u.Name, &u.AvatarURL, &u.Email, &status, &access, &exp)
	if err != nil || status != "active" {
		return nil, ErrUnauthenticated
	}
	u.GitHubID = gid.Int64
	id := &Identity{User: u, Tenant: t, Role: "member"}
	switch s.mode() {
	case ModeWorkOS:
		m, err := s.requireMembership(ctx, t, uid)
		if err != nil {
			return nil, err
		}
		id.Role, id.IdentityVerifiedAt, id.IdentityDegraded = m.role, m.verified, m.degraded
	case ModeGitHub:
		if !gid.Valid {
			return nil, ErrUnauthenticated
		}
	}
	if !gid.Valid || len(access) == 0 {
		// No linked GitHub account: GitHub-backed repositories stay out of reach.
		u.Login = ""
		id.User = u
		return id, nil
	}
	c, stale, err := s.githubClient(ctx, uid, u.Login)
	if errors.Is(err, ErrNoCredentials) && s.mode() == ModeGitHub {
		return nil, fmt.Errorf("%w: GitHub session expired", ErrUnauthenticated)
	}
	if err != nil && !errors.Is(err, ErrNoCredentials) {
		return nil, err
	}
	id.GH, id.GHStale = c, stale
	return id, nil
}

// --- GitHub credentials of a linked account ---

// refreshWindow is how close to expiry a user token is refreshed.
const refreshWindow = 2 * time.Minute

// githubClient returns a client acting as the user's linked GitHub account. A token close to
// expiry is refreshed in the background while it is still valid; an expired one is refreshed
// inline (bounded). If GitHub can't be reached the result is marked stale. ErrNoCredentials
// means GitHub definitively refused the stored grant.
func (s *Service) githubClient(ctx context.Context, uid int64, login string) (*gh.Client, bool, error) {
	s.mu.Lock()
	cc, ok := s.clients[uid]
	s.mu.Unlock()
	if ok && (cc.expiry.IsZero() || time.Until(cc.expiry) > refreshWindow) {
		return cc.c, false, nil
	}
	var access []byte
	var exp string
	if err := s.DB.QueryRowContext(ctx, `SELECT access_token, token_expires_at FROM users WHERE id=? AND github_id IS NOT NULL`, uid).Scan(&access, &exp); err != nil {
		return nil, false, ErrNoCredentials
	}
	tok, err := s.open(access)
	if err != nil || tok == "" {
		return nil, false, fmt.Errorf("%w: stored GitHub token unreadable (secret changed?)", ErrNoCredentials)
	}
	expiry := parseTS(exp)
	stale := false
	switch {
	case expiry.IsZero() || time.Until(expiry) > refreshWindow:
	case time.Now().Before(expiry):
		s.startBackgroundRefresh(uid)
	case s.recentlyFailed(uid):
		stale = true
	default:
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		nt, err := s.refreshUser(rctx, uid)
		cancel()
		switch {
		case err == nil:
			tok, expiry = nt.AccessToken, nt.ExpiresAt
		case errors.Is(err, ErrNoCredentials):
			return nil, false, err
		default:
			s.mu.Lock()
			if s.refreshFailed == nil {
				s.refreshFailed = map[int64]time.Time{}
			}
			s.refreshFailed[uid] = time.Now()
			s.mu.Unlock()
			slog.Warn("refresh GitHub token; continuing with the local session", "user", uid, "err", err)
			stale = true
		}
	}
	c, err := gh.NewWithToken(tok, s.APIURL)
	if err != nil {
		return nil, false, err
	}
	c.Login = login
	if !stale {
		s.mu.Lock()
		s.clients[uid] = cachedClient{c, expiry}
		s.mu.Unlock()
	}
	return c, stale, nil
}

func (s *Service) recentlyFailed(uid int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.refreshFailed[uid]
	return ok && time.Since(t) < 30*time.Second
}

// ErrNoCredentials means GitHub definitively refused the stored credentials (or there are
// none): the user has to link GitHub (or sign in, in compatibility mode) again.
var ErrNoCredentials = errors.New("no usable GitHub credentials; link your GitHub account again")

// ErrIdentityChanged: the user's linked GitHub account is not the one recorded for the work.
var ErrIdentityChanged = errors.New("the linked GitHub account changed since this was saved")

func (s *Service) userLock(uid int64) *sync.Mutex { return s.lock(fmt.Sprintf("gh:%d", uid)) }

func (s *Service) startBackgroundRefresh(uid int64) {
	s.mu.Lock()
	if s.bgRefreshing == nil {
		s.bgRefreshing = map[int64]bool{}
	}
	if s.bgRefreshing[uid] {
		s.mu.Unlock()
		return
	}
	s.bgRefreshing[uid] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.bgRefreshing, uid)
			s.mu.Unlock()
		}()
		s.refreshInBackground(uid)
	}()
}

func (s *Service) refreshInBackground(uid int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := s.refreshUser(ctx, uid); err != nil {
		slog.Warn("background GitHub token refresh", "user", uid, "err", err)
	}
}

// refreshUser exchanges the stored refresh token, one exchange per user at a time (GitHub
// rotates refresh tokens). It returns ErrNoCredentials when GitHub refuses, and drops the
// user's GitHub-verified grants since the authorization behind them is gone.
func (s *Service) refreshUser(ctx context.Context, uid int64) (gh.Token, error) {
	mu := s.userLock(uid)
	mu.Lock()
	defer mu.Unlock()
	var access, refresh []byte
	var exp, rexp string
	if err := s.DB.QueryRowContext(ctx, `SELECT access_token, refresh_token, token_expires_at, refresh_expires_at FROM users WHERE id=? AND github_id IS NOT NULL`, uid).
		Scan(&access, &refresh, &exp, &rexp); err != nil {
		return gh.Token{}, ErrNoCredentials
	}
	if e := parseTS(exp); e.IsZero() || time.Until(e) > refreshWindow {
		tok, err := s.open(access)
		if err != nil {
			return gh.Token{}, ErrNoCredentials
		}
		return gh.Token{AccessToken: tok, ExpiresAt: e}, nil
	}
	rt, err := s.open(refresh)
	if err != nil || rt == "" || (!parseTS(rexp).IsZero() && time.Now().After(parseTS(rexp))) {
		s.githubRevoked(ctx, uid, "refresh token expired")
		return gh.Token{}, ErrNoCredentials
	}
	if s.OAuth == nil {
		return gh.Token{}, ErrNoCredentials
	}
	nt, err := s.OAuth.Refresh(ctx, rt)
	if err != nil {
		var oe *gh.OAuthError
		if errors.As(err, &oe) {
			s.githubRevoked(ctx, uid, "GitHub refused the refresh token")
			return gh.Token{}, fmt.Errorf("%w (%v)", ErrNoCredentials, err)
		}
		return gh.Token{}, err
	}
	if err := s.storeToken(ctx, uid, nt); err != nil {
		return gh.Token{}, err
	}
	return nt, nil
}

// githubRevoked forgets access verified with a GitHub grant GitHub no longer honours.
func (s *Service) githubRevoked(ctx context.Context, uid int64, why string) {
	s.DB.ExecContext(ctx, `DELETE FROM repo_grants WHERE user_id=? AND source='github'`, uid)
	s.dropClient(uid)
	if s.OnRevoked != nil {
		s.OnRevoked(uid, 0)
	}
	s.audit(ctx, audit.Entry{ActorID: uid, ActorKind: audit.KindGitHub, Action: "github.grant_revoked", Target: fmt.Sprintf("user:%d", uid), Detail: map[string]any{"reason": why}})
}

func (s *Service) dropClient(uid int64) {
	s.mu.Lock()
	delete(s.clients, uid)
	s.mu.Unlock()
}

// InvalidateUser drops the cached GitHub client after GitHub rejected its token.
func (s *Service) InvalidateUser(uid int64) { s.dropClient(uid) }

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
	s.dropClient(uid)
	return err
}

// ActorClient returns a GitHub client acting as a stored user, for work done on their behalf
// after the request that asked for it (the sync queue). It never substitutes another
// identity: the user's linked GitHub account must still be wantGitHubID (when non-zero).
// ErrNoCredentials / ErrIdentityChanged mean the user must act; other errors are transient.
// In dev mode the configured token is the user.
func (s *Service) ActorClient(ctx context.Context, uid, wantGitHubID int64) (*gh.Client, error) {
	if s.mode() == ModeDev {
		if s.DevClient == nil {
			return nil, ErrNoCredentials
		}
		return s.DevClient, nil
	}
	var gid sql.NullInt64
	var login, status string
	if err := s.DB.QueryRowContext(ctx, `SELECT github_id, login, status FROM users WHERE id=?`, uid).Scan(&gid, &login, &status); err != nil || status != "active" {
		return nil, ErrNoCredentials
	}
	if !gid.Valid {
		return nil, ErrNoCredentials
	}
	if wantGitHubID != 0 && gid.Int64 != wantGitHubID {
		return nil, ErrIdentityChanged
	}
	c, stale, err := s.githubClient(ctx, uid, login)
	if err != nil {
		return nil, err
	}
	if stale {
		return nil, errors.New("GitHub token refresh failed; will retry")
	}
	return c, nil
}

// GitHubIDOf returns the GitHub account currently linked to uid (0: none).
func (s *Service) GitHubIDOf(ctx context.Context, uid int64) int64 {
	var gid sql.NullInt64
	s.DB.QueryRowContext(ctx, `SELECT github_id FROM users WHERE id=?`, uid).Scan(&gid)
	return gid.Int64
}

// CheckCSRF enforces the double-submit token and same-origin requests on
// cookie-authenticated writes.
func (s *Service) CheckCSRF(r *http.Request, id *Identity) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if id.Bearer || id.CSRF == "" {
		return true
	}
	if o := r.Header.Get("Origin"); o != "" && s.PublicURL != "" {
		pu, err1 := url.Parse(s.PublicURL)
		ou, err2 := url.Parse(o)
		if err1 != nil || err2 != nil || !strings.EqualFold(pu.Scheme+"://"+pu.Host, ou.Scheme+"://"+ou.Host) {
			return false
		}
	}
	got := r.Header.Get("X-CSRF-Token")
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(id.CSRF)) == 1
}

// CheckCSRF is the package-level form used by older callers.
func CheckCSRF(r *http.Request, id *Identity) bool {
	return (&Service{}).CheckCSRF(r, id)
}

// --- Sessions ---

// startSession signs the browser in. A session the browser already had (another account,
// workspace or an earlier sign-in) is ended in the same transaction, so any tab or event
// stream still holding it is signed out rather than keeping the previous identity's view.
func (s *Service) startSession(w http.ResponseWriter, r *http.Request, uid int64, tenant int64, workosSID string, upstream []byte) error {
	sid := randToken(32)
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if c, err := r.Cookie(s.cookieName()); err == nil && c.Value != "" {
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM sessions WHERE id_hash=?`, hash(c.Value)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(r.Context(), `INSERT INTO sessions(id_hash, user_id, csrf, expires_at, tenant_id, workos_session_id, upstream, validated_at) VALUES(?,?,?,?,?,?,?,?)`,
		hash(sid), uid, randToken(24), ts(s.now().Add(s.sessionTTL())), tenant, workosSID, upstream, ms(s.now())); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(), Value: sid, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: s.secureCookies(), MaxAge: int(s.sessionTTL().Seconds()),
	})
	return nil
}

func (s *Service) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode})
}

// Logout ends the browser session. In WorkOS mode it also ends the WorkOS session and
// returns the AuthKit logout URL for the browser to visit.
func (s *Service) Logout(w http.ResponseWriter, r *http.Request) {
	out := map[string]string{}
	if c, err := r.Cookie(s.cookieName()); err == nil {
		if sess, err := s.loadSession(r.Context(), hash(c.Value)); err == nil {
			s.DB.ExecContext(r.Context(), `DELETE FROM sessions WHERE id_hash=?`, sess.hash)
			if s.mode() == ModeWorkOS && s.WorkOS != nil && sess.workosSID != "" {
				ctx, cancel := context.WithTimeout(r.Context(), upstreamTimeout)
				if err := s.WorkOS.RevokeSession(ctx, sess.workosSID); err != nil {
					slog.Warn("revoke WorkOS session at sign-out", "err", err)
				}
				cancel()
				out["logoutUrl"] = s.WorkOS.LogoutURL(sess.workosSID, strings.TrimRight(s.PublicURL, "/")+"/")
			}
			s.audit(r.Context(), audit.Entry{TenantID: sess.tenant, ActorID: sess.uid, ActorKind: audit.KindUser, Action: "session.signed_out"})
		}
	}
	s.clearSessionCookie(w)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"logoutUrl":%q}`, out["logoutUrl"])
}

// --- API tokens ---

type APIToken struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	CreatedAt  string `json:"createdAt"`
	LastUsedAt string `json:"lastUsedAt,omitempty"`
	ExpiresAt  string `json:"expiresAt"`
}

// CreateAPIToken returns the secret once; only its hash is stored. The token acts as uid in
// tenant only, inherits every revocation of that user and tenant, and expires.
func (s *Service) CreateAPIToken(ctx context.Context, uid, tenant int64, name string) (string, error) {
	tok := tokenPrefix + randToken(30)
	exp := s.now().Add(s.tokenTTL())
	_, err := s.DB.ExecContext(ctx, `INSERT INTO api_tokens(user_id, tenant_id, name, hash, prefix, expires_at) VALUES(?,?,?,?,?,?)`,
		uid, tenant, name, hash(tok), tok[:len(tokenPrefix)+6], ts(exp))
	if err == nil {
		s.audit(ctx, audit.Entry{TenantID: tenant, ActorID: uid, ActorKind: audit.KindUser, Action: "api_token.created", Detail: map[string]any{"prefix": tok[:len(tokenPrefix)+6], "expiresAt": ts(exp)}})
	}
	return tok, err
}

func (s *Service) ListAPITokens(ctx context.Context, uid, tenant int64) ([]APIToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, prefix, created_at, last_used_at, expires_at FROM api_tokens WHERE user_id=? AND tenant_id=? ORDER BY id DESC`, uid, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIToken{}
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.Name, &t.Prefix, &t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) RevokeAPIToken(ctx context.Context, uid, tenant, id int64) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM api_tokens WHERE id=? AND user_id=? AND tenant_id=?`, id, uid, tenant)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	s.audit(ctx, audit.Entry{TenantID: tenant, ActorID: uid, ActorKind: audit.KindUser, Action: "api_token.revoked", Target: fmt.Sprintf("api_token:%d", id)})
	return nil
}

// ActorIdentity is the identity a stored user acts with in tenant, for work done on their
// behalf later (the sync queue): the same membership checks as a request apply.
func (s *Service) ActorIdentity(ctx context.Context, uid, tenant int64) (*Identity, error) {
	t, err := s.tenantByID(ctx, tenant)
	if err != nil || !s.usable(t) {
		return nil, ErrNotMember
	}
	return s.identity(ctx, uid, t)
}

// BindImported gives uid ownership of content imported from GitHub that its now verified
// GitHub account wrote and that nobody owns yet (author_github_id recorded at import).
func (s *Service) BindImported(ctx context.Context, uid, githubID int64) {
	if uid == 0 || githubID <= 0 {
		return
	}
	var n int64
	for _, table := range []string{"comments", "pr_reviews", "prs"} {
		if res, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET author_id=? WHERE author_id=0 AND author_github_id=?`, uid, githubID); err == nil {
			k, _ := res.RowsAffected()
			n += k
		}
	}
	if n > 0 {
		s.audit(ctx, audit.Entry{ActorID: uid, ActorKind: audit.KindGitHub, Action: "authorship.bound", Target: fmt.Sprintf("user:%d", uid),
			Detail: map[string]any{"githubId": githubID, "items": n}})
	}
}
