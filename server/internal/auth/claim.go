package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
)

// Accounts from GitHub sign-in (before WorkOS) hold a verified GitHub account and own their
// history: comments, drafts, reviews, media, queued GitHub work. When the same person signs
// in with WorkOS they get a new local account, and linking the same GitHub account is
// refused (one link per GitHub account). ClaimLegacyAccount resolves that explicitly: the
// WorkOS identity moves onto the old account, which keeps its ID and therefore all of its
// history and queued work; whatever the new account already had moves with it, and the new
// account is retired. Nothing is matched by email or login.
//
// It runs in two ways, each verifying both sides:
//   - online: a signed-in WorkOS user completes GitHub OAuth for that GitHub account and
//     confirms on a separate page (flows.go);
//   - offline: an operator runs `unbottle-server claim-account` with a recorded ownership
//     confirmation.

// ErrNotClaimable: the GitHub account's existing Unbottle account can't be claimed (it is
// already tied to a WorkOS user, isn't active, or doesn't exist).
var ErrNotClaimable = errors.New("that GitHub account's Unbottle account can't be claimed")

// LegacyHolder returns the account that holds githubID if it is claimable: active and not
// yet tied to any WorkOS user.
func (s *Service) LegacyHolder(ctx context.Context, githubID int64) (int64, bool) {
	var uid int64
	var wid sql.NullString
	var status string
	if s.DB.QueryRowContext(ctx, `SELECT id, workos_user_id, status FROM users WHERE github_id=?`, githubID).Scan(&uid, &wid, &status) != nil {
		return 0, false
	}
	return uid, !wid.Valid && status == "active"
}

// ClaimLegacyAccount gives WorkOS user workosUser the legacy account legacyID (which must
// hold githubID). newID is the account WorkOS sign-in created for that user, or 0 if they
// haven't signed in yet. how ("online" or "operator") and detail are audited.
func (s *Service) ClaimLegacyAccount(ctx context.Context, legacyID, newID, githubID int64, workosUser, how string, detail map[string]any) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var lw sql.NullString
	var lgid sql.NullInt64
	var lstatus string
	if err := tx.QueryRowContext(ctx, `SELECT workos_user_id, github_id, status FROM users WHERE id=?`, legacyID).Scan(&lw, &lgid, &lstatus); err != nil ||
		lw.Valid || lstatus != "active" || !lgid.Valid || lgid.Int64 != githubID {
		return ErrNotClaimable
	}
	var email string
	if newID != 0 {
		var nw sql.NullString
		var ngid sql.NullInt64
		var nstatus string
		if err := tx.QueryRowContext(ctx, `SELECT workos_user_id, github_id, status, email FROM users WHERE id=?`, newID).Scan(&nw, &ngid, &nstatus, &email); err != nil ||
			!nw.Valid || nw.String != workosUser || nstatus != "active" {
			return fmt.Errorf("%w: the WorkOS account doesn't match", ErrNotClaimable)
		}
		if ngid.Valid {
			return fmt.Errorf("%w: the WorkOS account already has a GitHub account linked; disconnect it first", ErrNotClaimable)
		}
	} else {
		var other int64
		if tx.QueryRowContext(ctx, `SELECT id FROM users WHERE workos_user_id=?`, workosUser).Scan(&other) == nil {
			return fmt.Errorf("%w: that WorkOS user already has an account (id %d); claim with it", ErrNotClaimable, other)
		}
	}
	steps := []struct {
		q    string
		args []any
	}{}
	add := func(q string, args ...any) {
		steps = append(steps, struct {
			q    string
			args []any
		}{q, args})
	}
	// The old account's GitHub-sign-in sessions and tokens end; access is re-verified.
	add(`DELETE FROM sessions WHERE user_id=? AND tenant_id=?`, legacyID, TenantGitHub)
	add(`DELETE FROM api_tokens WHERE user_id=? AND tenant_id=?`, legacyID, TenantGitHub)
	add(`DELETE FROM repo_grants WHERE user_id IN (?, ?) AND source='github'`, legacyID, newID)
	if newID != 0 {
		add(`UPDATE users SET workos_user_id=NULL, status='merged' WHERE id=?`, newID)
		for _, col := range [][2]string{
			{"comments", "author_id"}, {"prs", "author_id"}, {"pr_reviews", "author_id"}, {"walkthrough_proposals", "author_id"},
			{"media", "uploader_id"}, {"sync_jobs", "actor_id"}, {"repos", "created_by"}, {"sessions", "user_id"}, {"api_tokens", "user_id"},
		} {
			add(`UPDATE `+col[0]+` SET `+col[1]+`=? WHERE `+col[1]+`=?`, legacyID, newID)
		}
		add(`UPDATE sync_jobs SET actor_github_id=? WHERE actor_id=? AND actor_github_id=0`, githubID, legacyID)
		// Memberships: the new account's (verified with WorkOS) replace the old account's.
		add(`DELETE FROM tenant_members WHERE user_id=? AND tenant_id IN (SELECT tenant_id FROM tenant_members WHERE user_id=?)`, legacyID, newID)
		add(`UPDATE tenant_members SET user_id=? WHERE user_id=?`, legacyID, newID)
		// Local grants merge (the higher permission wins); review state merges (viewed hunks
		// union, the most recent "last reviewed" wins). Nothing of another account is used.
		add(`INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, github_id, verified_at, granted_by)
			SELECT tenant_id, ?, repo_id, perm, 'local', 0, verified_at, granted_by FROM repo_grants WHERE user_id=? AND source='local'
			ON CONFLICT(tenant_id, user_id, repo_id) DO UPDATE SET perm=MAX(repo_grants.perm, excluded.perm), source='local', github_id=0`, legacyID, newID)
		add(`DELETE FROM repo_grants WHERE user_id=?`, newID)
		add(`INSERT OR IGNORE INTO viewed(pr_id, user_id, hunk_id) SELECT pr_id, ?, hunk_id FROM viewed WHERE user_id=?`, legacyID, newID)
		add(`DELETE FROM viewed WHERE user_id=?`, newID)
		add(`INSERT INTO reviews(pr_id, user_id, head_sha, at) SELECT pr_id, ?, head_sha, at FROM reviews WHERE user_id=?
			ON CONFLICT(pr_id, user_id) DO UPDATE SET head_sha=excluded.head_sha, at=excluded.at WHERE excluded.at > reviews.at`, legacyID, newID)
		add(`DELETE FROM reviews WHERE user_id=?`, newID)
		// Queued work keyed by user (per-user viewed changes, a reviewer's verdict order)
		// follows the account.
		add(`UPDATE sync_job_keys SET key=replace(key, ':u'||?, ':u'||?) WHERE (key LIKE 'viewed:%' OR key LIKE 'reviewer:%') AND key LIKE '%:u'||?`, newID, legacyID, newID)
		add(`UPDATE sync_jobs SET entity=replace(entity, ':u'||?, ':u'||?) WHERE kind='viewed.set' AND entity LIKE '%:u'||?`, newID, legacyID, newID)
	}
	add(`UPDATE users SET workos_user_id=?, email=CASE WHEN ?<>'' THEN ? ELSE email END WHERE id=?`, workosUser, email, email, legacyID)
	for _, st := range steps {
		if _, err := tx.ExecContext(ctx, st.q, st.args...); err != nil {
			return fmt.Errorf("claim account: %w", err)
		}
	}
	d := map[string]any{"method": how, "legacyUser": legacyID, "retiredUser": newID, "githubId": githubID, "workosUser": workosUser}
	for k, v := range detail {
		d[k] = v
	}
	actor, kind := legacyID, audit.KindUser
	if how == "operator" {
		actor, kind = 0, audit.KindOperator
	}
	audit.Record(ctx, tx, audit.Entry{ActorID: actor, ActorKind: kind, Action: "account.claimed", Target: fmt.Sprintf("user:%d", legacyID), Detail: d})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.dropClient(legacyID)
	s.dropClient(newID)
	if s.OnRevoked != nil {
		s.OnRevoked(legacyID, 0)
		if newID != 0 {
			s.OnRevoked(newID, 0)
		}
	}
	if s.OnSignIn != nil {
		s.OnSignIn(ctx, legacyID)
	}
	return nil
}
