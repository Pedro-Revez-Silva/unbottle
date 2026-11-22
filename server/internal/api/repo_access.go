package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// Repository authorization management (docs/repository-permissions.md).
//
// A repository's authority decides who may access it:
//   - "github" (the default for GitHub repositories): each person's own linked GitHub
//     account's permission, verified with GitHub;
//   - "local": explicit Unbottle grants (read, write, admin) managed here.
//
// Moving a GitHub repository to local authority needs the caller's current admin
// permission under GitHub authority plus an explicit confirmation, and makes the caller its
// first local administrator in the same transaction. Only a repository's administrators
// manage its grants; a repository always keeps at least one active administrator; grants
// go only to active members of the repository's workspace. A WorkOS workspace role grants
// nothing here: workspace administrators see the inventory (names and settings, no
// content) and can appoint another member as administrator of a local repository that has
// none left, never themselves.
//
// The GitHub transport (user or bot) is a separate, explicit administrator choice and
// never grants access.

const confirmHint = "type the repository name to confirm"

type grantInfo struct {
	UserID     int64  `json:"userId"`
	Name       string `json:"name"`
	Login      string `json:"login,omitempty"`
	Email      string `json:"email,omitempty"`
	Permission string `json:"permission"`
	GrantedBy  int64  `json:"grantedBy,omitempty"`
	Active     bool   `json:"active"`
}

type memberInfo struct {
	UserID int64  `json:"userId"`
	Name   string `json:"name"`
	Login  string `json:"login,omitempty"`
	Email  string `json:"email,omitempty"`
}

// accessRepo finds a repository in the caller's tenant and the caller's permission on it;
// repositories the caller can't read don't exist for them.
func (s *Server) accessRepo(r *http.Request) (Repo, perm, error) {
	repo, err := s.repoNamed(r.Context(), r.PathValue("repo"))
	if err != nil {
		return repo, permNone, err
	}
	p, err := s.permission(r.Context(), repo)
	if err != nil {
		if errors.Is(err, errNoAccess) {
			return repo, permNone, errf(404, "repo not found")
		}
		return repo, permNone, err
	}
	if p < permRead {
		return repo, permNone, errf(404, "repo not found")
	}
	return repo, p, nil
}

func (s *Server) requireRepoAdmin(r *http.Request) (Repo, *auth.Identity, error) {
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return repo, nil, err
	}
	if p < permAdmin {
		return repo, nil, errf(403, "only administrators of %s can change its access settings", repo.Name)
	}
	id, _ := auth.FromContext(r.Context())
	return repo, id, nil
}

func permName(p perm) string { return p.String() }

func parseGrantPerm(v string) (perm, error) {
	switch v {
	case "read":
		return permRead, nil
	case "write":
		return permWrite, nil
	case "admin":
		return permAdmin, nil
	}
	return permNone, errf(400, "permission must be read, write or admin")
}

// activeAdmins counts local administrators of repo who are still active members.
func activeAdmins(ctx context.Context, q execer, repo Repo) int {
	var n int
	q.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_grants g
		JOIN tenant_members m ON m.tenant_id=g.tenant_id AND m.user_id=g.user_id AND m.status='active'
		JOIN users u ON u.id=g.user_id AND u.status='active'
		WHERE g.repo_id=? AND g.tenant_id=? AND g.source='local' AND g.perm>=?`, repo.ID, repo.TenantID, int(permAdmin)).Scan(&n)
	return n
}

// activeMember reports whether uid is an active account with an active membership of tenant.
func activeMember(ctx context.Context, q execer, tenant, uid int64) bool {
	var n int
	q.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id=m.user_id
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND u.status='active'`, tenant, uid).Scan(&n)
	return n > 0
}

func (s *Server) botAvailable(ctx context.Context, repo Repo) bool {
	return repo.GitHubOwner != "" && s.Bot != nil && s.Bot(ctx, repo.GitHubOwner, repo.GitHubRepo) != nil
}

// getRepoAccess describes a repository's access settings. Anyone who can read it sees the
// settings and their own permission; administrators also see the grants and the members
// they can grant to.
func (s *Server) getRepoAccess(w http.ResponseWriter, r *http.Request) error {
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	out := map[string]any{
		"repo":         repo.Name,
		"authority":    repo.Authority,
		"transport":    repo.Transport,
		"native":       repo.Native,
		"github":       repo.GitHubOwner != "",
		"githubRepo":   strings.Trim(repo.GitHubOwner+"/"+repo.GitHubRepo, "/"),
		"permission":   permName(p),
		"canAdmin":     p >= permAdmin,
		"botAvailable": s.botAvailable(ctx, repo),
		"confirmHint":  confirmHint,
		"devMode":      s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev,
	}
	out["visibility"], out["visibilityAvailable"], out["publicAvailable"] = repo.Visibility, s.RepoVisibility, s.publicReposOn()
	if p >= permAdmin {
		grants, err := s.repoGrants(ctx, repo)
		if err != nil {
			return err
		}
		members, err := s.tenantMembers(ctx, repo.TenantID)
		if err != nil {
			return err
		}
		out["grants"], out["members"] = grants, members
		out["activeAdmins"] = activeAdmins(ctx, s.DB, repo)
	}
	return ok(w, out)
}

func (s *Server) repoGrants(ctx context.Context, repo Repo) ([]grantInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT g.user_id, u.name, u.login, u.email, g.perm, g.granted_by,
		COALESCE((SELECT m.status='active' AND u.status='active' FROM tenant_members m WHERE m.tenant_id=g.tenant_id AND m.user_id=g.user_id), 0)
		FROM repo_grants g JOIN users u ON u.id=g.user_id WHERE g.repo_id=? AND g.tenant_id=? AND g.source='local' ORDER BY g.perm DESC, lower(u.name), g.user_id`, repo.ID, repo.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []grantInfo{}
	for rows.Next() {
		var g grantInfo
		var p int
		if err := rows.Scan(&g.UserID, &g.Name, &g.Login, &g.Email, &p, &g.GrantedBy, &g.Active); err != nil {
			return nil, err
		}
		g.Permission = perm(p).String()
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Server) tenantMembers(ctx context.Context, tenant int64) ([]memberInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT u.id, u.name, u.login, u.email FROM tenant_members m JOIN users u ON u.id=m.user_id
		WHERE m.tenant_id=? AND m.status='active' AND u.status='active' ORDER BY lower(u.name), u.id`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []memberInfo{}
	for rows.Next() {
		var m memberInfo
		if err := rows.Scan(&m.UserID, &m.Name, &m.Login, &m.Email); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// accessChanged invalidates what depended on repo's access and tells open pages: lists
// refresh for the workspace, and the affected users' pages reload what they show (a
// revoked user's open review disappears).
func (s *Server) accessChanged(repo Repo, users ...int64) {
	s.perms.dropRepoAll(repo.ID)
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	for _, u := range users {
		s.Events.PublishTo(userKeyOf(u), Event{Type: "access", Tenant: repo.TenantID})
	}
}

// setGrant gives a member read, write or admin access to a local-authority repository.
func (s *Server) setGrant(w http.ResponseWriter, r *http.Request) error {
	repo, id, err := s.requireRepoAdmin(r)
	if err != nil {
		return err
	}
	if repo.Authority != "local" {
		return errf(409, "%s uses GitHub permissions; switch it to Unbottle permissions first", repo.Name)
	}
	target, err := pathID(r, "uid")
	if err != nil {
		return err
	}
	var in struct {
		Permission string `json:"permission"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	p, err := parseGrantPerm(in.Permission)
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if !activeMember(ctx, tx, repo.TenantID, target) {
		return errf(422, "user %d isn't an active member of this workspace", target)
	}
	var prev int
	tx.QueryRowContext(ctx, `SELECT perm FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='local'`, repo.TenantID, target, repo.ID).Scan(&prev)
	if perm(prev) == permAdmin && p < permAdmin && activeAdmins(ctx, tx, repo) <= 1 {
		return errf(409, "%s needs at least one administrator; make someone else an administrator first", repo.Name)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, github_id, verified_at, granted_by) VALUES(?,?,?,?, 'local', 0, ?, ?)
		ON CONFLICT(tenant_id, user_id, repo_id) DO UPDATE SET perm=excluded.perm, source='local', github_id=0, verified_at=excluded.verified_at, granted_by=excluded.granted_by`,
		repo.TenantID, target, repo.ID, int(p), nowMS(), id.User.ID); err != nil {
		return err
	}
	s.auditTx(ctx, tx, "grant.local_set", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"user": target, "from": perm(prev).String(), "to": p.String()})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.accessChanged(repo, target)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// revokeGrant removes a member's local grant.
func (s *Server) revokeGrant(w http.ResponseWriter, r *http.Request) error {
	repo, _, err := s.requireRepoAdmin(r)
	if err != nil {
		return err
	}
	if repo.Authority != "local" {
		return errf(409, "%s uses GitHub permissions; its access is managed on GitHub", repo.Name)
	}
	target, err := pathID(r, "uid")
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var prev int
	if err := tx.QueryRowContext(ctx, `SELECT perm FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='local'`, repo.TenantID, target, repo.ID).Scan(&prev); err != nil {
		return errf(404, "that user has no access to %s", repo.Name)
	}
	if perm(prev) == permAdmin && activeMember(ctx, tx, repo.TenantID, target) && activeAdmins(ctx, tx, repo) <= 1 {
		return errf(409, "%s needs at least one administrator; make someone else an administrator first", repo.Name)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='local'`, repo.TenantID, target, repo.ID); err != nil {
		return err
	}
	s.auditTx(ctx, tx, "grant.local_revoked", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"user": target, "from": perm(prev).String()})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.accessChanged(repo, target)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// setAuthority switches a repository between GitHub permissions and Unbottle permissions.
// To local: the caller must be an administrator now (for a GitHub repository, by their own
// GitHub permission) and becomes the first local administrator in the same transaction;
// GitHub-verified grants stop applying. Back to GitHub: local grants are removed, so a
// later switch starts again from the switching administrator.
func (s *Server) setAuthority(w http.ResponseWriter, r *http.Request) error {
	repo, id, err := s.requireRepoAdmin(r)
	if err != nil {
		return err
	}
	var in struct {
		Authority string `json:"authority"`
		Confirm   string `json:"confirm"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Authority != "local" && in.Authority != "github" {
		return errf(400, "authority must be local or github")
	}
	if in.Confirm != repo.Name {
		return errf(400, "%s (%q)", confirmHint, repo.Name)
	}
	if in.Authority == repo.Authority {
		return errf(409, "%s already uses %s permissions", repo.Name, in.Authority)
	}
	if in.Authority == "github" && (repo.GitHubOwner == "" || repo.GitHubRepoID == 0 || repo.IdentityConflict != "") {
		return errf(409, "%s has no verified GitHub repository to take permissions from", repo.Name)
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE repos SET authority=? WHERE id=? AND authority=?`, in.Authority, repo.ID, repo.Authority)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errf(409, "the repository's settings changed meanwhile; reload and try again")
	}
	var removed int64
	if in.Authority == "local" {
		res, err = tx.ExecContext(ctx, `DELETE FROM repo_grants WHERE repo_id=? AND source='github'`, repo.ID)
		if err == nil {
			removed, _ = res.RowsAffected()
			_, err = tx.ExecContext(ctx, `INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, github_id, verified_at, granted_by) VALUES(?,?,?,?, 'local', 0, ?, ?)
				ON CONFLICT(tenant_id, user_id, repo_id) DO UPDATE SET perm=excluded.perm, source='local', github_id=0, verified_at=excluded.verified_at, granted_by=excluded.granted_by`,
				repo.TenantID, id.User.ID, repo.ID, int(permAdmin), nowMS(), id.User.ID)
		}
	} else {
		res, err = tx.ExecContext(ctx, `DELETE FROM repo_grants WHERE repo_id=? AND source='local'`, repo.ID)
		if err == nil {
			removed, _ = res.RowsAffected()
		}
	}
	if err != nil {
		return err
	}
	s.auditTx(ctx, tx, "repo.authority_changed", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"from": repo.Authority, "to": in.Authority, "grantsRemoved": removed})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.repoChecked.Delete(repo.ID)
	s.accessChanged(repo)
	// Everyone in the workspace may have gained or lost access.
	s.Events.Publish(Event{Type: "access", Tenant: repo.TenantID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// setTransport chooses whose GitHub credentials copy review work to GitHub. Changes already
// saved keep the transport recorded with them.
func (s *Server) setTransport(w http.ResponseWriter, r *http.Request) error {
	repo, _, err := s.requireRepoAdmin(r)
	if err != nil {
		return err
	}
	var in struct {
		Transport string `json:"transport"`
		Confirm   string `json:"confirm"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Transport != transportUser && in.Transport != transportBot {
		return errf(400, "transport must be user or bot")
	}
	if in.Confirm != repo.Name {
		return errf(400, "%s (%q)", confirmHint, repo.Name)
	}
	if repo.GitHubOwner == "" {
		return errf(409, "%s isn't linked to GitHub", repo.Name)
	}
	if in.Transport == repo.Transport {
		return errf(409, "%s already uses %s transport", repo.Name, in.Transport)
	}
	ctx := r.Context()
	if in.Transport == transportBot && !s.botAvailable(ctx, repo) {
		return errf(409, "the server's GitHub App or bot has no access to %s/%s", repo.GitHubOwner, repo.GitHubRepo)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE repos SET transport=? WHERE id=? AND transport=?`, in.Transport, repo.ID, repo.Transport)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errf(409, "the repository's settings changed meanwhile; reload and try again")
	}
	s.auditTx(ctx, tx, "repo.transport_changed", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"from": repo.Transport, "to": in.Transport})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// createNativeRepo creates an empty repository hosted by Unbottle, at a storage path the
// server generates (never one the client names), with the caller as its administrator.
func (s *Server) createNativeRepo(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if !repoName.MatchString(in.Name) || len(in.Name) > 100 {
		return errf(400, "Use only letters, numbers, dots, hyphens or underscores in the repository name.")
	}
	ctx := r.Context()
	id, _ := auth.FromContext(ctx)
	if id.User.ID == 0 {
		return errf(403, "creating a repository needs a signed-in user")
	}
	mirror := newMirrorName()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO repos(tenant_id, name, source, authority, mirror, created_by) VALUES(?,?, '', 'local', ?, ?)`,
		id.Tenant.ID, in.Name, mirror, id.User.ID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return errf(409, "repo %q already exists", in.Name)
		}
		return err
	}
	rid, _ := res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, github_id, verified_at, granted_by) VALUES(?,?,?,?, 'local', 0, ?, ?)`,
		id.Tenant.ID, id.User.ID, rid, int(permAdmin), nowMS(), id.User.ID); err != nil {
		return err
	}
	if _, err := gitx.Open(s.MirrorRoot, mirror, ""); err != nil {
		return err
	}
	s.auditTx(ctx, tx, "repo.created", fmt.Sprintf("repo:%d", rid), map[string]any{"name": in.Name, "authority": "local", "native": true})
	if err := tx.Commit(); err != nil {
		os.RemoveAll(filepath.Join(s.MirrorRoot, mirror+".git"))
		return err
	}
	repo, err := s.loadRepo(ctx, "id=?", rid)
	if err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "repos", Tenant: id.Tenant.ID})
	return writeJSON(w, http.StatusCreated, repo)
}

// MaxBundleBytes bounds one uploaded git bundle.
const MaxBundleBytes = 512 << 20

// uploadBundle imports branches into an Unbottle-hosted repository from a git bundle
// (git bundle create FILE BRANCH...). It needs write access. The branches are applied as
// one atomic ref update under the same branch protection as a Git push; a branch that
// would lose commits needs force=1, and expect=<branch>:<sha> pins a branch's old value.
func (s *Server) uploadBundle(w http.ResponseWriter, r *http.Request) error {
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return err
	}
	if p < permWrite {
		return errf(403, "you need write access to %s", repo.Name)
	}
	if !repo.Native {
		return errf(409, "%s gets its branches from %s; bundles are only for repositories hosted by Unbottle", repo.Name, repoLabel(repo))
	}
	ctx := r.Context()
	q := r.URL.Query()
	force := q.Get("force") == "1" || q.Get("force") == "true"
	expect := map[string]string{}
	for _, e := range q["expect"] {
		b, sha, ok := strings.Cut(e, ":")
		if !ok || !gitx.IsSHA(sha) || !validRefName(ctx, "refs/heads/", b) {
			return errReason(400, "invalid_input", nil, "expect must be <branch>:<40-hex sha>")
		}
		expect[b] = sha
	}
	m, err := s.mirror(repo)
	if err != nil {
		return err
	}
	dir := filepath.Join(s.MirrorRoot, "incoming")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "bundle-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, MaxBundleBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return errf(413, "bundles are limited to %d MiB", MaxBundleBytes>>20)
		}
		return err
	}
	if n == 0 {
		return errf(400, "empty bundle")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	heads, err := s.importBundle(ctx, repo, m, f, force, expect)
	if err != nil {
		return err
	}
	s.audit(ctx, "repo.bundle_imported", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"branches": heads, "bytes": n})
	refreshed := 0
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if changed, err := s.refresh(ctx, id, false); err == nil && changed {
			refreshed++
			s.Events.Publish(Event{Type: "pr", PR: id})
		}
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	return ok(w, map[string]any{"branches": heads, "refreshed": refreshed})
}

// adminRepos is the workspace inventory for workspace administrators: names and settings,
// never content, and which local repositories have no active administrator.
func (s *Server) adminRepos(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if id.Role != "admin" {
		return errf(403, "only workspace administrators can see the repository inventory")
	}
	repos, err := s.tenantRepos(r.Context(), id.Tenant.ID)
	if err != nil {
		return err
	}
	type item struct {
		Name         string `json:"name"`
		Authority    string `json:"authority"`
		Transport    string `json:"transport"`
		Native       bool   `json:"native"`
		GitHubRepo   string `json:"githubRepo,omitempty"`
		ActiveAdmins int    `json:"activeAdmins"`
		Conflict     bool   `json:"identityConflict,omitempty"`
	}
	out := []item{}
	for _, x := range repos {
		it := item{Name: x.Name, Authority: x.Authority, Transport: x.Transport, Native: x.Native, Conflict: x.IdentityConflict != "",
			GitHubRepo: strings.Trim(x.GitHubOwner+"/"+x.GitHubRepo, "/")}
		if x.Authority == "local" {
			it.ActiveAdmins = activeAdmins(r.Context(), s.DB, x)
		}
		out = append(out, it)
	}
	return ok(w, map[string]any{"repos": out, "members": mustMembers(s.tenantMembers(r.Context(), id.Tenant.ID))})
}

func mustMembers(m []memberInfo, err error) []memberInfo {
	if err != nil {
		return []memberInfo{}
	}
	return m
}

// recoverRepoAdmin lets a workspace administrator appoint another active member as
// administrator of a local repository that has no active administrator left (they all
// left the workspace). Never themselves, and never for a GitHub-permission repository.
func (s *Server) recoverRepoAdmin(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	if id.Role != "admin" {
		return errf(403, "only workspace administrators can do this")
	}
	ctx := r.Context()
	repo, err := s.loadRepo(ctx, "tenant_id=? AND name=?", id.Tenant.ID, r.PathValue("repo"))
	if errors.Is(err, sql.ErrNoRows) {
		return errf(404, "repo not found")
	} else if err != nil {
		return err
	}
	var in struct {
		UserID  int64  `json:"userId"`
		Confirm string `json:"confirm"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Confirm != repo.Name {
		return errf(400, "%s (%q)", confirmHint, repo.Name)
	}
	if repo.Authority != "local" {
		return errf(409, "%s uses GitHub permissions; its administrators are its GitHub administrators", repo.Name)
	}
	if in.UserID == id.User.ID {
		return errf(403, "a workspace administrator can't appoint themselves; choose another member")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if activeAdmins(ctx, tx, repo) > 0 {
		return errf(409, "%s still has an administrator; ask them", repo.Name)
	}
	if !activeMember(ctx, tx, repo.TenantID, in.UserID) {
		return errf(422, "user %d isn't an active member of this workspace", in.UserID)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, github_id, verified_at, granted_by) VALUES(?,?,?,?, 'local', 0, ?, ?)
		ON CONFLICT(tenant_id, user_id, repo_id) DO UPDATE SET perm=excluded.perm, source='local', github_id=0, verified_at=excluded.verified_at, granted_by=excluded.granted_by`,
		repo.TenantID, in.UserID, repo.ID, int(permAdmin), nowMS(), id.User.ID); err != nil {
		return err
	}
	s.auditTx(ctx, tx, "repo.admin_recovered", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"user": in.UserID})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.accessChanged(repo, in.UserID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// auditTx records a user action in the same transaction as the change it describes.
func (s *Server) auditTx(ctx context.Context, tx *sql.Tx, action, target string, detail map[string]any) {
	e := audit.Entry{ActorKind: audit.KindSystem, Action: action, Target: target, Detail: detail}
	if id, ok := auth.FromContext(ctx); ok {
		e.TenantID, e.ActorID, e.ActorKind = id.Tenant.ID, id.User.ID, audit.KindUser
	}
	audit.Record(ctx, tx, e)
}
