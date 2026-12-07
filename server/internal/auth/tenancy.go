package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
)

// --- Tenant configuration ---

// TenantBinding binds a local tenant slug to a WorkOS organization. Only configured
// organizations can sign in; the binding is configuration, never taken from a request.
type TenantBinding struct {
	Slug  string
	OrgID string
}

var (
	slugPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	orgPattern   = regexp.MustCompile(`^org_[A-Za-z0-9]{4,64}$`)
	reservedSlug = map[string]bool{"legacy": true, "github": true, "local": true}
)

// ParseTenantBindings parses "slug=org_ID[,slug=org_ID...]".
func ParseTenantBindings(v string) ([]TenantBinding, error) {
	var out []TenantBinding
	seenSlug, seenOrg := map[string]bool{}, map[string]bool{}
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		slug, org, ok := strings.Cut(part, "=")
		slug, org = strings.TrimSpace(slug), strings.TrimSpace(org)
		switch {
		case !ok || !slugPattern.MatchString(slug):
			return nil, fmt.Errorf("tenant %q: want slug=org_ID with a lower-case slug", part)
		case reservedSlug[slug]:
			return nil, fmt.Errorf("tenant slug %q is reserved", slug)
		case !orgPattern.MatchString(org):
			return nil, fmt.Errorf("tenant %q: %q is not a WorkOS organization ID", slug, org)
		case seenSlug[slug] || seenOrg[org]:
			return nil, fmt.Errorf("tenant %q: slug or organization listed twice", slug)
		}
		seenSlug[slug], seenOrg[org] = true, true
		out = append(out, TenantBinding{slug, org})
	}
	if len(out) == 0 {
		return nil, errors.New("no tenants configured")
	}
	return out, nil
}

// ConfigureTenants applies the configured bindings at start-up. A slug or organization that
// is already bound differently is refused rather than silently re-pointed at other data.
// WorkOS tenants no longer configured are disabled (their data stays, nobody can reach it).
func (s *Service) ConfigureTenants(ctx context.Context, bindings []TenantBinding) error {
	keep := map[int64]bool{}
	for _, b := range bindings {
		var id int64
		var org sql.NullString
		var kind, status string
		err := s.DB.QueryRowContext(ctx, `SELECT id, workos_org_id, kind, status FROM tenants WHERE slug=?`, b.Slug).Scan(&id, &org, &kind, &status)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			var other string
			if s.DB.QueryRowContext(ctx, `SELECT slug FROM tenants WHERE workos_org_id=?`, b.OrgID).Scan(&other) == nil {
				return fmt.Errorf("WorkOS organization %s is already bound to tenant %q; refusing to bind it to %q", b.OrgID, other, b.Slug)
			}
			res, err := s.DB.ExecContext(ctx, `INSERT INTO tenants(slug, name, kind, workos_org_id, status) VALUES(?,?, 'workos', ?, 'active')`, b.Slug, b.Slug, b.OrgID)
			if err != nil {
				return err
			}
			id, _ = res.LastInsertId()
			s.audit(ctx, audit.Entry{TenantID: id, ActorKind: audit.KindOperator, Action: "tenant.created", Target: b.Slug, Detail: map[string]any{"organization": b.OrgID}})
		case err != nil:
			return err
		case kind != "workos" || org.String != b.OrgID:
			return fmt.Errorf("tenant %q is bound to a different organization (%s); refusing to rebind it to %s. Use a new slug (see docs/security.md)", b.Slug, org.String, b.OrgID)
		case status != "active":
			s.DB.ExecContext(ctx, `UPDATE tenants SET status='active' WHERE id=?`, id)
			s.audit(ctx, audit.Entry{TenantID: id, ActorKind: audit.KindOperator, Action: "tenant.enabled", Target: b.Slug})
		}
		keep[id] = true
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, slug FROM tenants WHERE kind='workos' AND status='active'`)
	if err != nil {
		return err
	}
	type t struct {
		id   int64
		slug string
	}
	var off []t
	for rows.Next() {
		var x t
		rows.Scan(&x.id, &x.slug)
		if !keep[x.id] {
			off = append(off, x)
		}
	}
	rows.Close()
	for _, x := range off {
		s.DB.ExecContext(ctx, `UPDATE tenants SET status='disabled' WHERE id=?`, x.id)
		s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE tenant_id=?`, x.id)
		s.audit(ctx, audit.Entry{TenantID: x.id, ActorKind: audit.KindOperator, Action: "tenant.disabled", Target: x.slug, Detail: map[string]any{"reason": "no longer configured"}})
	}
	return nil
}

func (s *Service) tenantBySlug(ctx context.Context, slug string) (Tenant, error) {
	var id int64
	if err := s.DB.QueryRowContext(ctx, `SELECT id FROM tenants WHERE slug=?`, slug).Scan(&id); err != nil {
		return Tenant{}, err
	}
	return s.tenantByID(ctx, id)
}

func (s *Service) tenantByOrg(ctx context.Context, org string) (Tenant, error) {
	var id int64
	if err := s.DB.QueryRowContext(ctx, `SELECT id FROM tenants WHERE workos_org_id=? AND kind='workos'`, org).Scan(&id); err != nil {
		return Tenant{}, err
	}
	return s.tenantByID(ctx, id)
}

// TenantsOf lists the usable tenants where uid has an active membership (for switching).
func (s *Service) TenantsOf(ctx context.Context, uid int64) []Tenant {
	rows, err := s.DB.QueryContext(ctx, `SELECT tenant_id FROM tenant_members WHERE user_id=? AND status='active'`, uid)
	if err != nil {
		return nil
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
		if t, err := s.tenantByID(ctx, id); err == nil && s.usable(t) {
			out = append(out, t)
		}
	}
	return out
}

// --- Membership ---

type membership struct {
	role     string
	verified time.Time
	degraded bool
}

// requireMembership checks that uid is an active member of tenant t. A verification older
// than the recheck interval is renewed with WorkOS; if WorkOS can't answer, the last
// verification is honoured only within the identity lease.
func (s *Service) requireMembership(ctx context.Context, t Tenant, uid int64) (membership, error) {
	read := func() (string, string, time.Time, error) {
		var role, status string
		var at int64
		err := s.DB.QueryRowContext(ctx, `SELECT role, status, verified_at FROM tenant_members WHERE tenant_id=? AND user_id=?`, t.ID, uid).Scan(&role, &status, &at)
		return role, status, time.UnixMilli(at), err
	}
	role, status, at, err := read()
	if err != nil || status != "active" {
		return membership{}, ErrNotMember
	}
	if s.now().Sub(at) < s.recheck() {
		return membership{role: role, verified: at}, nil
	}
	mu := s.lock(fmt.Sprintf("m:%d:%d", t.ID, uid))
	mu.Lock()
	defer mu.Unlock()
	if role, status, at, err = read(); err != nil || status != "active" {
		return membership{}, ErrNotMember
	}
	if s.now().Sub(at) < s.recheck() {
		return membership{role: role, verified: at}, nil
	}
	active, verr := s.verifyMembership(ctx, t, uid)
	if verr == nil {
		if !active {
			return membership{}, ErrNotMember
		}
		role, _, at, _ = read()
		return membership{role: role, verified: at}, nil
	}
	if s.lease() > 0 && s.now().Sub(at) < s.lease() {
		return membership{role: role, verified: at, degraded: true}, nil
	}
	slog.Warn("WorkOS membership can't be re-verified; refusing", "tenant", t.Slug, "user", uid, "verified", at, "err", verr)
	return membership{}, ErrIdentityUnverified
}

// memberRow is the recorded membership of uid in t.
type memberRow struct {
	exists   bool
	status   string
	role     string
	version  int64
	sourceAt string
	verified time.Time
}

func (s *Service) memberRow(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tenant, uid int64) memberRow {
	var r memberRow
	var at int64
	if q.QueryRowContext(ctx, `SELECT status, role, version, source_updated_at, verified_at FROM tenant_members WHERE tenant_id=? AND user_id=?`, tenant, uid).
		Scan(&r.status, &r.role, &r.version, &r.sourceAt, &at) == nil {
		r.exists, r.verified = true, time.UnixMilli(at)
	}
	return r
}

// verifyMembership asks WorkOS for uid's current membership of t and applies it, unless
// the recorded membership changed while WorkOS was being asked (e.g. a revocation webhook
// arrived): then the answer is stale and the recorded state stands. It returns whether the
// membership is active as recorded afterwards, and an error only when WorkOS couldn't answer.
func (s *Service) verifyMembership(ctx context.Context, t Tenant, uid int64) (bool, error) {
	var wid sql.NullString
	if err := s.DB.QueryRowContext(ctx, `SELECT workos_user_id FROM users WHERE id=?`, uid).Scan(&wid); err != nil || !wid.Valid {
		return false, nil
	}
	if s.WorkOS == nil {
		return false, errors.New("WorkOS isn't configured")
	}
	before := s.memberRow(ctx, s.DB, t.ID, uid).version
	cctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	m, err := s.WorkOS.Membership(cctx, wid.String, t.OrgID)
	cancel()
	if err != nil && !errors.Is(err, ErrUpstreamDenied) {
		return false, err
	}
	u := membershipUpdate{status: "removed", authoritative: true, expect: &before, source: "workos"}
	if m != nil && m.UserID == wid.String && m.OrganizationID == t.OrgID {
		u.status, u.role, u.mid, u.updatedAt = m.Status, m.Role, m.ID, m.UpdatedAt
	}
	return s.applyMembership(ctx, t, uid, u).status == "active", nil
}

type membershipUpdate struct {
	status, role, mid, updatedAt string
	// authoritative: read from WorkOS just now (refreshes verified_at). A webhook payload
	// isn't, and is only ever applied when restrictive.
	authoritative bool
	// expect: apply only if the recorded version is still this (the version seen before
	// an authoritative read started).
	expect *int64
	source string
}

// applyMembership records a membership state and returns the state in effect afterwards.
// An update is discarded when the membership changed since its read began (version), or
// when it is older than the state already applied (WorkOS updated_at); on equal timestamps
// a restriction wins over an activation. Any non-active state immediately ends the user's
// sessions, API tokens and repository grants in the tenant.
func (s *Service) applyMembership(ctx context.Context, t Tenant, uid int64, u membershipUpdate) memberRow {
	if u.role == "" {
		u.role = "member"
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		slog.Error("record tenant membership", "tenant", t.Slug, "user", uid, "err", err)
		return s.memberRow(ctx, s.DB, t.ID, uid)
	}
	defer tx.Rollback()
	cur := s.memberRow(ctx, tx, t.ID, uid)
	stale := ""
	switch {
	case u.expect != nil && cur.version != *u.expect:
		stale = "membership changed while WorkOS was being read"
	case cur.exists && u.updatedAt != "" && cur.sourceAt != "":
		nu, err1 := time.Parse(time.RFC3339Nano, u.updatedAt)
		ca, err2 := time.Parse(time.RFC3339Nano, cur.sourceAt)
		if err1 == nil && err2 == nil && (nu.Before(ca) || nu.Equal(ca) && u.status == "active" && cur.status != "active") {
			stale = "older than the state already applied"
		}
	}
	if stale != "" {
		slog.Info("membership update discarded", "tenant", t.Slug, "user", uid, "status", u.status, "source", u.source, "reason", stale)
		return cur
	}
	if !cur.exists && u.status != "active" {
		return cur // never a member: nothing to record or revoke
	}
	var verified any = nil
	if u.authoritative {
		verified = ms(s.now())
	}
	var mid any = nil
	if u.mid != "" {
		mid = u.mid
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id, user_id, role, status, workos_membership_id, source_updated_at, verified_at, version) VALUES(?,?,?,?,?,?,COALESCE(?,0),1)
		ON CONFLICT(tenant_id, user_id) DO UPDATE SET role=excluded.role, status=excluded.status,
		  workos_membership_id=COALESCE(excluded.workos_membership_id, tenant_members.workos_membership_id),
		  source_updated_at=CASE WHEN excluded.source_updated_at<>'' THEN excluded.source_updated_at ELSE tenant_members.source_updated_at END,
		  verified_at=COALESCE(?, tenant_members.verified_at), version=tenant_members.version+1`, t.ID, uid, u.role, u.status, mid, u.updatedAt, verified, verified)
	if err == nil && u.status != "active" {
		err = revokeTenantAccessTx(ctx, tx, t.ID, uid)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		slog.Error("record tenant membership", "tenant", t.Slug, "user", uid, "err", err)
		return s.memberRow(ctx, s.DB, t.ID, uid)
	}
	if u.status != "active" && s.OnRevoked != nil {
		s.OnRevoked(uid, t.ID)
	}
	if cur.status != u.status {
		s.audit(ctx, audit.Entry{TenantID: t.ID, ActorID: uid, ActorKind: audit.KindWorkOS, Action: "membership." + u.status, Target: fmt.Sprintf("user:%d", uid),
			Detail: map[string]any{"previous": cur.status, "source": u.source, "role": u.role}})
	}
	return s.memberRow(ctx, s.DB, t.ID, uid)
}

func revokeTenantAccessTx(ctx context.Context, tx *sql.Tx, tenant, uid int64) error {
	for _, q := range []string{
		`DELETE FROM sessions WHERE tenant_id=? AND user_id=?`,
		`DELETE FROM api_tokens WHERE tenant_id=? AND user_id=?`,
		`DELETE FROM repo_grants WHERE tenant_id=? AND user_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, tenant, uid); err != nil {
			return err
		}
	}
	return nil
}

// checkSession re-verifies a WorkOS-backed session older than the recheck interval by
// refreshing it in its organization. A definitive refusal ends the session; if WorkOS can't
// answer, the last verification is honoured only within the identity lease.
func (s *Service) checkSession(ctx context.Context, sess sessionRow, t Tenant) (time.Time, bool, error) {
	if s.now().Sub(sess.validated) < s.recheck() {
		return sess.validated, false, nil
	}
	mu := s.lock("s:" + sess.hash)
	mu.Lock()
	defer mu.Unlock()
	cur, err := s.loadSession(ctx, sess.hash)
	if err != nil {
		return time.Time{}, false, ErrUnauthenticated
	}
	if s.now().Sub(cur.validated) < s.recheck() {
		return cur.validated, false, nil
	}
	end := func(reason string) (time.Time, bool, error) {
		s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash=?`, cur.hash)
		s.audit(ctx, audit.Entry{TenantID: t.ID, ActorID: cur.uid, ActorKind: audit.KindWorkOS, Action: "session.revoked", Detail: map[string]any{"reason": reason}})
		return time.Time{}, false, ErrUnauthenticated
	}
	up, err := s.openUpstream(cur.upstream)
	if err != nil || up.RefreshToken == "" {
		return end("stored WorkOS session unreadable")
	}
	cctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	a, err := s.WorkOS.Refresh(cctx, up.RefreshToken, t.OrgID)
	cancel()
	var sel *OrgSelectionRequired
	switch {
	case err == nil:
		if a.UserID != up.UserID || a.OrganizationID != t.OrgID {
			return end("WorkOS returned another identity")
		}
		if a.Impersonated && !s.AllowImpersonation {
			return end("impersonated session")
		}
		sealed, err := s.sealUpstream(a)
		if err != nil {
			return time.Time{}, false, err
		}
		now := s.now()
		s.DB.ExecContext(ctx, `UPDATE sessions SET upstream=?, validated_at=?, workos_session_id=? WHERE id_hash=?`, sealed, ms(now), a.SessionID, cur.hash)
		return now, false, nil
	case errors.Is(err, ErrUpstreamDenied), errors.As(err, &sel):
		return end("WorkOS refused the session")
	}
	if s.lease() > 0 && s.now().Sub(cur.validated) < s.lease() {
		slog.Warn("WorkOS unreachable; honouring the session within the identity lease", "tenant", t.Slug, "user", cur.uid, "verified", cur.validated, "err", err)
		return cur.validated, true, nil
	}
	slog.Warn("WorkOS session can't be re-verified; refusing", "tenant", t.Slug, "user", cur.uid, "err", err)
	return time.Time{}, false, ErrIdentityUnverified
}

// --- Events: webhooks and polling ---

var watchedEvents = []string{
	"organization_membership.created", "organization_membership.updated", "organization_membership.deleted",
	"user.deleted", "session.revoked", "organization.deleted",
}

// WorkOSWebhook receives signed WorkOS events. The SDK verifies the signature and its
// timestamp (replay window); event IDs are recorded so a replayed or duplicate delivery is
// applied once. Events may arrive out of order: restrictive changes apply unless older than
// the state already applied, and nothing is re-activated from an event payload; access is
// only restored from an authoritative membership read.
func (s *Service) WorkOSWebhook(w http.ResponseWriter, r *http.Request) {
	if s.mode() != ModeWorkOS || s.WorkOS == nil {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ev, err := s.WorkOS.VerifyWebhook(r.Header.Get("WorkOS-Signature"), body)
	if err != nil {
		slog.Warn("WorkOS webhook rejected", "err", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	s.HandleEvent(r.Context(), *ev, "webhook")
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// HandleEvent applies one WorkOS event once. Destructive events record their dedup row
// and apply all revocations in a single transaction so transient SQLITE_BUSY rolls back
// cleanly and allows WorkOS/the reconciler to retry.
func (s *Service) HandleEvent(ctx context.Context, ev Event, source string) {
	if ev.ID == "" {
		return
	}
	str := func(k string) string { v, _ := ev.Data[k].(string); return v }
	switch ev.Type {
	case "organization_membership.created", "organization_membership.updated", "organization_membership.deleted":
		res, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO workos_events(id, event, created_at, source) VALUES(?,?,?,?)`, ev.ID, ev.Type, ev.CreatedAt, source)
		if err != nil {
			slog.Error("record WorkOS event", "err", err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return
		}
		t, err := s.tenantByOrg(ctx, str("organization_id"))
		if err != nil {
			return
		}
		uid := s.userByWorkOS(ctx, str("user_id"))
		if uid == 0 {
			return
		}
		status := str("status")
		if ev.Type == "organization_membership.deleted" {
			status = "removed"
		}
		if status != "active" {
			role := ""
			if m, ok := ev.Data["role"].(map[string]any); ok {
				role, _ = m["slug"].(string)
			}
			// Ordering against what's recorded is checked by applyMembership.
			s.applyMembership(ctx, t, uid, membershipUpdate{status: status, role: role, mid: str("id"), updatedAt: str("updated_at"), source: "event " + ev.ID})
		}
		// Whatever the payload said, the current state comes from WorkOS itself.
		if _, err := s.verifyMembership(ctx, t, uid); err != nil {
			slog.Warn("WorkOS membership re-read after event failed; the reconciler retries", "event", ev.ID, "err", err)
		}
	case "user.deleted":
		uid := s.userByWorkOS(ctx, str("id"))
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			slog.Error("WorkOS user.deleted tx", "event", ev.ID, "err", err)
			return
		}
		defer tx.Rollback()
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO workos_events(id, event, created_at, source) VALUES(?,?,?,?)`, ev.ID, ev.Type, ev.CreatedAt, source)
		if err != nil {
			slog.Error("record WorkOS event", "event", ev.ID, "err", err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return
		}
		if uid != 0 {
			for _, q := range []string{
				`UPDATE users SET status='deleted' WHERE id=?`,
				`UPDATE tenant_members SET status='removed', version=version+1 WHERE user_id=?`,
				`DELETE FROM sessions WHERE user_id=?`,
				`DELETE FROM api_tokens WHERE user_id=?`,
				`DELETE FROM repo_grants WHERE user_id=?`,
			} {
				if _, err := tx.ExecContext(ctx, q, uid); err != nil {
					slog.Error("WorkOS user.deleted revoke", "event", ev.ID, "user", uid, "err", err)
					return
				}
			}
		}
		if err := tx.Commit(); err != nil {
			slog.Error("WorkOS user.deleted commit", "event", ev.ID, "err", err)
			return
		}
		if uid != 0 {
			if s.OnRevoked != nil {
				s.OnRevoked(uid, 0)
			}
			s.audit(ctx, audit.Entry{ActorID: uid, ActorKind: audit.KindWorkOS, Action: "user.deleted", Target: fmt.Sprintf("user:%d", uid), Detail: map[string]any{"event": ev.ID}})
		}
	case "session.revoked":
		sid := str("id")
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			slog.Error("WorkOS session.revoked tx", "event", ev.ID, "err", err)
			return
		}
		defer tx.Rollback()
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO workos_events(id, event, created_at, source) VALUES(?,?,?,?)`, ev.ID, ev.Type, ev.CreatedAt, source)
		if err != nil {
			slog.Error("record WorkOS event", "event", ev.ID, "err", err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return
		}
		var revoked int64
		if sid != "" {
			dres, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE workos_session_id=?`, sid)
			if err != nil {
				slog.Error("WorkOS session.revoked delete", "event", ev.ID, "err", err)
				return
			}
			revoked, _ = dres.RowsAffected()
		}
		if err := tx.Commit(); err != nil {
			slog.Error("WorkOS session.revoked commit", "event", ev.ID, "err", err)
			return
		}
		if revoked > 0 {
			s.audit(ctx, audit.Entry{ActorKind: audit.KindWorkOS, Action: "session.revoked", Detail: map[string]any{"event": ev.ID, "reason": "revoked in WorkOS"}})
		}
	case "organization.deleted":
		t, terr := s.tenantByOrg(ctx, str("id"))
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			slog.Error("WorkOS organization.deleted tx", "event", ev.ID, "err", err)
			return
		}
		defer tx.Rollback()
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO workos_events(id, event, created_at, source) VALUES(?,?,?,?)`, ev.ID, ev.Type, ev.CreatedAt, source)
		if err != nil {
			slog.Error("record WorkOS event", "event", ev.ID, "err", err)
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return
		}
		if terr == nil {
			for _, q := range []string{
				`UPDATE tenants SET status='disabled' WHERE id=?`,
				`UPDATE tenant_members SET status='removed', version=version+1 WHERE tenant_id=?`,
				`DELETE FROM sessions WHERE tenant_id=?`,
				`DELETE FROM api_tokens WHERE tenant_id=?`,
				`DELETE FROM repo_grants WHERE tenant_id=?`,
			} {
				if _, err := tx.ExecContext(ctx, q, t.ID); err != nil {
					slog.Error("WorkOS organization.deleted revoke", "event", ev.ID, "tenant", t.ID, "err", err)
					return
				}
			}
		}
		if err := tx.Commit(); err != nil {
			slog.Error("WorkOS organization.deleted commit", "event", ev.ID, "err", err)
			return
		}
		if terr == nil {
			if s.OnRevoked != nil {
				s.OnRevoked(0, t.ID)
			}
			s.audit(ctx, audit.Entry{TenantID: t.ID, ActorKind: audit.KindWorkOS, Action: "tenant.disabled", Target: t.Slug, Detail: map[string]any{"reason": "organization deleted in WorkOS", "event": ev.ID}})
		}
	default:
		if _, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO workos_events(id, event, created_at, source) VALUES(?,?,?,?)`, ev.ID, ev.Type, ev.CreatedAt, source); err != nil {
			slog.Error("record WorkOS event", "err", err)
		}
	}
}

func (s *Service) userByWorkOS(ctx context.Context, wid string) int64 {
	var uid int64
	if wid != "" {
		s.DB.QueryRowContext(ctx, `SELECT id FROM users WHERE workos_user_id=?`, wid).Scan(&uid)
	}
	return uid
}

// StartReconciler polls WorkOS events (so a missed webhook still takes effect) and
// re-verifies the memberships of everyone holding a session or API token, every recheck
// interval. Together with the identity lease this bounds how long a removal can go
// unnoticed even if every webhook is lost.
func (s *Service) StartReconciler(ctx context.Context) {
	if s.mode() != ModeWorkOS || s.WorkOS == nil {
		return
	}
	s.reconcilerWG.Add(1)
	go func() {
		defer s.reconcilerWG.Done()
		t := time.NewTicker(s.recheck())
		defer t.Stop()
		for {
			s.ReconcileOnce(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// WaitReconciler blocks until the background WorkOS reconciler stops after ctx is cancelled.
func (s *Service) WaitReconciler() { s.reconcilerWG.Wait() }

func (s *Service) ReconcileOnce(ctx context.Context) {
	ctx = System(ctx, "workos reconciliation")
	var cursor string
	s.DB.QueryRowContext(ctx, `SELECT value FROM kv WHERE key='workos_events_after'`).Scan(&cursor)
	since := s.now().Add(-24 * time.Hour)
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	evs, err := s.WorkOS.Events(cctx, watchedEvents, cursor, since)
	cancel()
	for _, ev := range evs {
		s.HandleEvent(ctx, ev, "poll")
		s.DB.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES('workos_events_after', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, ev.ID)
	}
	if err != nil {
		slog.Warn("poll WorkOS events", "err", err)
	}

	now := s.now()
	rows, err := s.DB.QueryContext(ctx, `SELECT tm.tenant_id, tm.user_id FROM tenant_members tm JOIN tenants t ON t.id=tm.tenant_id
		WHERE t.kind='workos' AND t.status='active' AND tm.status='active' AND tm.verified_at < ?
		  AND (EXISTS (SELECT 1 FROM sessions x WHERE x.user_id=tm.user_id AND x.tenant_id=tm.tenant_id AND x.expires_at > ?)
		    OR EXISTS (SELECT 1 FROM api_tokens x WHERE x.user_id=tm.user_id AND x.tenant_id=tm.tenant_id AND x.expires_at > ?))
		ORDER BY tm.verified_at LIMIT 200`, ms(now.Add(-s.recheck())), ts(now), ts(now))
	if err != nil {
		return
	}
	type pair struct{ tenant, uid int64 }
	var due []pair
	for rows.Next() {
		var p pair
		rows.Scan(&p.tenant, &p.uid)
		due = append(due, p)
	}
	rows.Close()
	for _, p := range due {
		t, err := s.tenantByID(ctx, p.tenant)
		if err != nil {
			continue
		}
		if _, err := s.verifyMembership(ctx, t, p.uid); err != nil {
			slog.Warn("re-verify WorkOS membership", "tenant", t.Slug, "user", p.uid, "err", err)
			break // WorkOS is unreachable; leases cover the gap
		}
	}
	s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, ts(now))
	s.DB.ExecContext(ctx, `DELETE FROM oauth_states WHERE created_at < ?`, ts(now.Add(-stateTTL)))
	cutoff30d := ts(now.Add(-30 * 24 * time.Hour))
	s.DB.ExecContext(ctx, `DELETE FROM webhook_deliveries WHERE received_at < ?`, cutoff30d)
	s.DB.ExecContext(ctx, `DELETE FROM workos_events WHERE received_at < ?`, cutoff30d)
	s.DB.ExecContext(ctx, `DELETE FROM change_idempotency WHERE created_at < ?`, cutoff30d)
	s.DB.ExecContext(ctx, `DELETE FROM lab_idempotency WHERE created_at < ?`, cutoff30d)
}
