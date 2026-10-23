package gh

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OAuth performs GitHub's web application flow. It works for OAuth Apps and for GitHub
// Apps acting on behalf of a user (user-to-server tokens, which may expire and refresh).
type OAuth struct {
	ClientID     string
	ClientSecret string
	WebURL       string // https://github.com or a GitHub Enterprise host
	HTTP         *http.Client
}

type Token struct {
	AccessToken      string
	RefreshToken     string
	ExpiresAt        time.Time // zero when the token doesn't expire
	RefreshExpiresAt time.Time
}

func (o *OAuth) web() string {
	if o.WebURL == "" {
		return "https://github.com"
	}
	return strings.TrimRight(o.WebURL, "/")
}

func (o *OAuth) AuthorizeURL(redirectURI, state string) string {
	q := url.Values{
		"client_id":    {o.ClientID},
		"redirect_uri": {redirectURI},
		"state":        {state},
		// Ignored by GitHub Apps, whose permissions come from the App configuration.
		"scope": {"repo read:org"},
	}
	return o.web() + "/login/oauth/authorize?" + q.Encode()
}

func (o *OAuth) Exchange(ctx context.Context, code, redirectURI string) (Token, error) {
	return o.token(ctx, url.Values{"code": {code}, "redirect_uri": {redirectURI}})
}

func (o *OAuth) Refresh(ctx context.Context, refreshToken string) (Token, error) {
	return o.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}})
}

func (o *OAuth) token(ctx context.Context, form url.Values) (Token, error) {
	form.Set("client_id", o.ClientID)
	form.Set("client_secret", o.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, "POST", o.web()+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	hc := o.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Token{}, err
	}
	defer resp.Body.Close()
	var res struct {
		AccessToken           string `json:"access_token"`
		RefreshToken          string `json:"refresh_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		Error                 string `json:"error"`
		ErrorDescription      string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil {
		code := resp.StatusCode
		if code < 400 {
			code = http.StatusBadGateway // unreadable answer: treat like an outage, not a refusal
		}
		return Token{}, &HTTPError{Status: code, Message: "token endpoint: " + err.Error()}
	}
	if res.Error != "" {
		return Token{}, &OAuthError{Code: res.Error, Description: res.ErrorDescription}
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return Token{}, &HTTPError{Status: resp.StatusCode, Message: "token endpoint unavailable"}
	}
	if res.AccessToken == "" {
		return Token{}, errors.New("github oauth: no access token returned")
	}
	t := Token{AccessToken: res.AccessToken, RefreshToken: res.RefreshToken}
	now := time.Now()
	if res.ExpiresIn > 0 {
		t.ExpiresAt = now.Add(time.Duration(res.ExpiresIn) * time.Second)
	}
	if res.RefreshTokenExpiresIn > 0 {
		t.RefreshExpiresAt = now.Add(time.Duration(res.RefreshTokenExpiresIn) * time.Second)
	}
	return t, nil
}

type User struct {
	ID        int64  `json:"id"`
	Login     string `json:"login"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url"`
}

func (c *Client) Me(ctx context.Context) (User, error) {
	u, _, err := c.c.Users.Get(ctx, "")
	if err != nil {
		return User{}, err
	}
	return User{ID: u.GetID(), Login: u.GetLogin(), Name: u.GetName(), AvatarURL: u.GetAvatarURL()}, nil
}

// App mints installation tokens for a GitHub App, used for background work (fetching,
// webhooks, imports) that isn't attributable to a signed-in user.
type App struct {
	ID     int64
	Key    *rsa.PrivateKey
	APIURL string // REST base; empty for api.github.com
	HTTP   *http.Client

	mu     sync.Mutex
	tokens map[string]appToken // owner -> token
}

type appToken struct {
	token string
	exp   time.Time
}

func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	b, _ := pem.Decode(pemBytes)
	if b == nil {
		return nil, errors.New("private key: no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return rk, nil
}

// JWT signs the short-lived app assertion GitHub requires for /app endpoints.
func (a *App) JWT(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(), // tolerate clock skew
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": fmt.Sprint(a.ID),
	})
	signing := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

func (a *App) api() string {
	if a.APIURL == "" {
		return "https://api.github.com"
	}
	return strings.TrimRight(a.APIURL, "/")
}

// InstallationToken returns a cached token for the installation covering owner/repo.
func (a *App) InstallationToken(ctx context.Context, owner, repo string) (string, error) {
	a.mu.Lock()
	if t, ok := a.tokens[owner]; ok && time.Until(t.exp) > 5*time.Minute {
		a.mu.Unlock()
		return t.token, nil
	}
	a.mu.Unlock()

	jwt, err := a.JWT(time.Now())
	if err != nil {
		return "", err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err := a.call(ctx, "GET", fmt.Sprintf("/repos/%s/%s/installation", url.PathEscape(owner), url.PathEscape(repo)), jwt, &inst); err != nil {
		return "", fmt.Errorf("find app installation for %s/%s: %w", owner, repo, err)
	}
	var tok struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := a.call(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", inst.ID), jwt, &tok); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	a.mu.Lock()
	if a.tokens == nil {
		a.tokens = map[string]appToken{}
	}
	a.tokens[owner] = appToken{tok.Token, tok.ExpiresAt}
	a.mu.Unlock()
	return tok.Token, nil
}

func (a *App) call(ctx context.Context, method, path, jwt string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, a.api()+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	hc := a.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// NewWithToken builds a client without calling /user (installation tokens can't).
func NewWithToken(token, apiURL string) (*Client, error) {
	c := newRaw(token)
	gql := "https://api.github.com/graphql"
	if apiURL != "" {
		u, err := url.Parse(strings.TrimSuffix(apiURL, "/") + "/")
		if err != nil {
			return nil, err
		}
		c.BaseURL = u
		gql = strings.TrimSuffix(strings.TrimSuffix(apiURL, "/"), "/v3") + "/graphql"
	}
	return &Client{c: c, graphqlURL: gql, token: token}, nil
}
