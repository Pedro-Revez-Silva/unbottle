package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	workos "github.com/workos/workos-go/v10"
)

// WorkOS is what Unbottle needs from WorkOS AuthKit. The production implementation wraps the
// official SDK (NewWorkOS); tests point that same implementation at a protocol fixture.
//
// Errors wrapping ErrUpstreamDenied are definitive refusals (revoked refresh token, no such
// membership); anything else is transient and only bounded leases may cover it.
type WorkOS interface {
	// AuthorizeURL returns the AuthKit hosted sign-in URL and the PKCE verifier for it.
	AuthorizeURL(redirectURI, state, orgHint string) (url, verifier string, err error)
	// ExchangeCode completes sign-in. It may return *OrgSelectionRequired.
	ExchangeCode(ctx context.Context, code, verifier string) (*Authenticated, error)
	SelectOrganization(ctx context.Context, pendingToken, orgID string) (*Authenticated, error)
	// Refresh exchanges a refresh token for a session scoped to orgID; WorkOS refuses it once
	// the session was revoked or the user can no longer use that organization.
	Refresh(ctx context.Context, refreshToken, orgID string) (*Authenticated, error)
	// Membership returns the user's membership of orgID in any status, or nil if none exists.
	Membership(ctx context.Context, userID, orgID string) (*Membership, error)
	RevokeSession(ctx context.Context, sessionID string) error
	LogoutURL(sessionID, returnTo string) string
	VerifyWebhook(sigHeader string, body []byte) (*Event, error)
	// Events lists events of the given types after cursor (oldest first).
	Events(ctx context.Context, types []string, after string, since time.Time) ([]Event, error)
}

// Authenticated is a WorkOS session whose access token was verified by the SDK (signature,
// issuer, audience when present) and whose identity claims Unbottle checked.
type Authenticated struct {
	UserID         string
	Email          string
	Name           string
	AvatarURL      string
	OrganizationID string
	SessionID      string
	Role           string
	RefreshToken   string
	Impersonated   bool
}

type Membership struct {
	ID             string
	UserID         string
	OrganizationID string
	Status         string // active | inactive | pending
	Role           string
	UpdatedAt      string
}

type Event struct {
	ID        string
	Type      string
	CreatedAt string
	Data      map[string]any
}

type OrgSelectionRequired struct {
	PendingToken string
	OrgIDs       []string
}

func (e *OrgSelectionRequired) Error() string { return "WorkOS asks which organization to sign in to" }

var ErrUpstreamDenied = errors.New("refused by the identity provider")

// WorkOSConfig configures the SDK-backed implementation.
type WorkOSConfig struct {
	APIKey   string
	ClientID string
	BaseURL  string // empty: WorkOS production API
	Issuer   string // empty: the SDK default; set for a custom auth domain
	// WebhookSecret verifies POST /webhooks/workos; empty disables webhooks (polling only).
	WebhookSecret string
	HTTPClient    *http.Client
	// NoRetry turns off the SDK's retry of failed requests (tests).
	NoRetry bool
}

type sdkWorkOS struct {
	c        *workos.Client
	cfg      WorkOSConfig
	password string // seals the transient session the SDK verifies; never stored
	verifier *workos.WebhookVerifier
}

// NewWorkOS returns the official-SDK implementation.
func NewWorkOS(cfg WorkOSConfig) (WorkOS, error) {
	if cfg.APIKey == "" || cfg.ClientID == "" {
		return nil, errors.New("WorkOS needs an API key and a client ID")
	}
	retries := 1
	if cfg.NoRetry {
		retries = 0
	}
	opts := []workos.ClientOption{workos.WithClientID(cfg.ClientID), workos.WithMaxRetries(retries)}
	if cfg.BaseURL != "" {
		opts = append(opts, workos.WithBaseURL(strings.TrimRight(cfg.BaseURL, "/")))
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	opts = append(opts, workos.WithHTTPClient(hc))
	w := &sdkWorkOS{c: workos.NewClient(cfg.APIKey, opts...), cfg: cfg, password: randToken(32)}
	if cfg.WebhookSecret != "" {
		w.verifier = workos.NewWebhookVerifier(cfg.WebhookSecret)
	}
	return w, nil
}

func (w *sdkWorkOS) AuthorizeURL(redirectURI, state, orgHint string) (string, string, error) {
	// The SDK helper generates PKCE but does not select the hosted AuthKit provider.
	// Without this selector WorkOS treats the request as direct SSO and rejects it.
	provider := "authkit"
	p := workos.AuthKitAuthorizationURLParams{RedirectURI: redirectURI, State: &state, Provider: &provider}
	if orgHint != "" {
		p.OrganizationID = &orgHint
	}
	res, err := w.c.GetAuthKitPKCEAuthorizationURL(p)
	if err != nil {
		return "", "", err
	}
	return res.URL, res.CodeVerifier, nil
}

func (w *sdkWorkOS) ExchangeCode(ctx context.Context, code, verifier string) (*Authenticated, error) {
	resp, err := w.c.UserManagement().AuthenticateWithCode(ctx, &workos.UserManagementAuthenticateWithCodeParams{Code: code, CodeVerifier: &verifier})
	if err != nil {
		return nil, w.classify(err)
	}
	return w.verified(ctx, resp)
}

func (w *sdkWorkOS) SelectOrganization(ctx context.Context, pending, orgID string) (*Authenticated, error) {
	resp, err := w.c.UserManagement().AuthenticateWithOrganizationSelection(ctx, &workos.UserManagementAuthenticateWithOrganizationSelectionParams{
		PendingAuthenticationToken: pending, OrganizationID: orgID})
	if err != nil {
		return nil, w.classify(err)
	}
	return w.verified(ctx, resp)
}

func (w *sdkWorkOS) Refresh(ctx context.Context, refreshToken, orgID string) (*Authenticated, error) {
	p := &workos.UserManagementAuthenticateWithRefreshTokenParams{RefreshToken: refreshToken}
	if orgID != "" {
		p.OrganizationID = &orgID
	}
	resp, err := w.c.UserManagement().AuthenticateWithRefreshToken(ctx, p)
	if err != nil {
		return nil, w.classify(err)
	}
	return w.verified(ctx, resp)
}

// verified checks the returned access token with the SDK's session verification (JWKS
// signature, issuer, audience when present, expiry) and then the identity claims Unbottle
// relies on: the subject is the returned user, the token was issued to this application
// (client_id, when the token carries it) and the organization matches the response.
func (w *sdkWorkOS) verified(ctx context.Context, resp *workos.AuthenticateResponse) (*Authenticated, error) {
	if resp == nil || resp.User == nil || resp.AccessToken == "" {
		return nil, fmt.Errorf("%w: incomplete WorkOS authentication response", ErrUpstreamDenied)
	}
	sealed, err := workos.SealSessionFromAuthResponse(resp.AccessToken, resp.RefreshToken, resp.User, resp.Impersonator, w.password)
	if err != nil {
		return nil, err
	}
	var opts []workos.SessionOption
	if w.cfg.Issuer != "" {
		opts = append(opts, workos.WithSessionIssuer(w.cfg.Issuer))
	}
	res, err := w.c.AuthenticateSession(ctx, sealed, w.password, opts...)
	if errors.Is(err, workos.ErrSigningKeyUnavailable) {
		return nil, fmt.Errorf("WorkOS signing keys unavailable: %w", err)
	}
	if err != nil {
		return nil, err
	}
	if !res.Authenticated {
		return nil, fmt.Errorf("%w: WorkOS access token rejected (%s; %s)", ErrUpstreamDenied, res.Reason, tokenRejectionHint(resp.AccessToken, w.cfg))
	}
	claims, err := jwtPayload(resp.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpstreamDenied, err)
	}
	if sub, _ := claims["sub"].(string); sub != resp.User.ID {
		return nil, fmt.Errorf("%w: access token subject doesn't match the user", ErrUpstreamDenied)
	}
	if cid, ok := claims["client_id"].(string); ok && cid != w.cfg.ClientID {
		return nil, fmt.Errorf("%w: access token was issued to another WorkOS application", ErrUpstreamDenied)
	}
	org := ""
	if resp.OrganizationID != nil {
		org = *resp.OrganizationID
	}
	if res.OrganizationID != org {
		return nil, fmt.Errorf("%w: access token organization doesn't match the response", ErrUpstreamDenied)
	}
	a := &Authenticated{
		UserID: resp.User.ID, Email: resp.User.Email, OrganizationID: org, SessionID: res.SessionID, Role: res.Role,
		RefreshToken: resp.RefreshToken, Impersonated: resp.Impersonator != nil,
	}
	if a.SessionID == "" {
		return nil, fmt.Errorf("%w: access token has no session", ErrUpstreamDenied)
	}
	var name []string
	for _, p := range []*string{resp.User.FirstName, resp.User.LastName} {
		if p != nil && *p != "" {
			name = append(name, *p)
		}
	}
	a.Name = strings.Join(name, " ")
	if resp.User.ProfilePictureURL != nil {
		a.AvatarURL = *resp.User.ProfilePictureURL
	}
	return a, nil
}

// jwtPayload only decodes claims. Authorization uses it after SDK verification;
// rejection diagnostics may inspect them only to return fixed, non-secret hints.
func jwtPayload(tok string) (map[string]any, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed access token")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("malformed access token")
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, errors.New("malformed access token")
	}
	return m, nil
}

func (w *sdkWorkOS) Membership(ctx context.Context, userID, orgID string) (*Membership, error) {
	it := w.c.OrganizationMembership().List(ctx, &workos.OrganizationMembershipListParams{
		UserID: &userID, OrganizationID: &orgID,
		Statuses: []workos.UserManagementOrganizationMembershipStatuses{
			workos.OrganizationMembershipCreatedDataStatusActive, workos.OrganizationMembershipCreatedDataStatusInactive, workos.OrganizationMembershipCreatedDataStatusPending,
		},
	})
	for it.Next() {
		m := it.Current()
		if m.UserID != userID || m.OrganizationID != orgID {
			continue
		}
		out := &Membership{ID: m.ID, UserID: m.UserID, OrganizationID: m.OrganizationID, Status: string(m.Status), UpdatedAt: m.UpdatedAt}
		if m.Role != nil {
			out.Role = m.Role.Slug
		}
		return out, nil
	}
	if err := it.Err(); err != nil {
		return nil, w.classify(err)
	}
	return nil, nil
}

func (w *sdkWorkOS) RevokeSession(ctx context.Context, sessionID string) error {
	return w.c.UserManagement().RevokeSession(ctx, &workos.UserManagementRevokeSessionParams{SessionID: sessionID})
}

func (w *sdkWorkOS) LogoutURL(sessionID, returnTo string) string {
	p := &workos.UserManagementGetLogoutURLParams{SessionID: sessionID}
	if returnTo != "" {
		p.ReturnTo = &returnTo
	}
	return w.c.UserManagement().GetLogoutURL(p)
}

func (w *sdkWorkOS) VerifyWebhook(sig string, body []byte) (*Event, error) {
	if w.verifier == nil {
		return nil, errors.New("WorkOS webhooks are not configured")
	}
	ev, err := w.verifier.ConstructEvent(sig, string(body))
	if err != nil {
		return nil, err
	}
	return &Event{ID: ev.ID, Type: ev.Event, CreatedAt: ev.CreatedAt, Data: ev.Data}, nil
}

func (w *sdkWorkOS) Events(ctx context.Context, types []string, after string, since time.Time) ([]Event, error) {
	asc, limit := "asc", 100
	p := &workos.EventsListParams{Events: types}
	p.Order, p.Limit = &asc, &limit
	if after != "" {
		p.After = &after
	} else if !since.IsZero() {
		s := since.UTC().Format(time.RFC3339)
		p.RangeStart = &s
	}
	it := w.c.Events().List(ctx, p)
	var out []Event
	for len(out) < 1000 && it.Next() {
		ev := it.Current()
		out = append(out, Event{ID: ev.ID, Type: ev.Event, CreatedAt: ev.CreatedAt, Data: ev.Data})
	}
	if err := it.Err(); err != nil {
		return out, w.classify(err)
	}
	return out, nil
}

// classify marks definitive refusals. Rate limits, server errors and network failures stay
// transient. A refused API key is an operator problem, not a verdict on a user, so it is
// transient too (leases bound how long that can last).
func (w *sdkWorkOS) classify(err error) error {
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var sel *workos.OrganizationSelectionRequiredError
	if errors.As(err, &sel) {
		out := &OrgSelectionRequired{PendingToken: sel.PendingAuthenticationToken}
		for _, o := range sel.Organizations {
			out.OrgIDs = append(out.OrgIDs, o.ID)
		}
		return out
	}
	var api *workos.APIError
	if errors.As(err, &api) {
		switch {
		case api.ErrorCode == "invalid_grant", api.Code == "invalid_grant":
			return fmt.Errorf("%w: %s", ErrUpstreamDenied, safeAPIError(api))
		case api.StatusCode == http.StatusTooManyRequests || api.StatusCode >= 500 || api.StatusCode == http.StatusUnauthorized:
			return errors.New(safeAPIError(api))
		case api.StatusCode >= 400:
			return fmt.Errorf("%w: %s", ErrUpstreamDenied, safeAPIError(api))
		}
	}
	return err
}

// safeAPIError describes a WorkOS API error without its raw body or pending tokens, so it
// can be logged.
func safeAPIError(e *workos.APIError) string {
	code := e.Code
	if code == "" {
		code = e.ErrorCode
	}
	return fmt.Sprintf("WorkOS API %d %s (request %s)", e.StatusCode, code, e.RequestID)
}
