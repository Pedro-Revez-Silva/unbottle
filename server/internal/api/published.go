package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

const (
	visibilityPrivate   = "private"
	visibilityWorkspace = "workspace"
	visibilityPublic    = "public"
)

type repoView string

const (
	viewNone      repoView = ""
	viewPublished repoView = "published"
	viewFull      repoView = "full"
)

const (
	publishedStoresDir    = "published"
	publishedBuildTimeout = 10 * time.Minute
)

func errVisibilityDisabled() error {
	return errReason(404, "repo_visibility_disabled", nil, "repository visibility is not enabled on this server")
}

func errPublicDisabled() error {
	return errReason(400, "public_repos_disabled", nil, "public repositories are not enabled on this server")
}

func readableByWorkspace(visibility string) bool {
	return visibility == visibilityWorkspace || visibility == visibilityPublic
}

func (s *Server) publicReposOn() bool { return s.RepoVisibility && s.PublicRepos && s.PublicDB != nil }

func (s *Server) workspaceVisible(repo Repo) bool {
	return s.RepoVisibility && readableByWorkspace(repo.Visibility) && repo.Native && repo.Authority == "local"
}

func (s *Server) publiclyVisible(repo Repo) bool {
	return s.publicReposOn() && repo.Visibility == visibilityPublic && s.workspaceVisible(repo)
}

func (s *Server) readerView(ctx context.Context, repo Repo) (repoView, perm, error) {
	p, err := s.permission(ctx, repo)
	switch {
	case err != nil && !errors.Is(err, errNoAccess):
		return viewNone, permNone, err
	case err == nil && p >= permRead:
		return viewFull, p, nil
	case s.readsPublishedOnly(ctx, repo):
		return viewPublished, permNone, nil
	}
	return viewNone, permNone, nil
}

func (s *Server) readsPublishedOnly(ctx context.Context, repo Repo) bool {
	id, ok := auth.FromContext(ctx)
	if !ok || id.User.ID == 0 || repo.TenantID != id.Tenant.ID || !s.workspaceVisible(repo) {
		return false
	}
	return activeMember(ctx, s.DB, repo.TenantID, id.User.ID)
}

func (s *Server) viewedRepo(r *http.Request) (Repo, repoView, perm, error) {
	repo, err := s.repoNamed(r.Context(), r.PathValue("repo"))
	if err != nil {
		return repo, viewNone, permNone, err
	}
	view, p, err := s.readerView(r.Context(), repo)
	if err != nil {
		return repo, viewNone, permNone, err
	}
	if view == viewNone {
		return repo, viewNone, permNone, errf(404, "repo not found")
	}
	return repo, view, p, nil
}

type publication struct {
	Name string
	Tip  string
	By   int64
	At   string
}

type publicationState struct {
	store      string
	visibility string
	rows       []publication
}

func (p publicationState) refs() map[string]string {
	out := map[string]string{}
	for _, r := range p.rows {
		out["refs/heads/"+r.Name] = r.Tip
	}
	return out
}

func (p publicationState) byName() map[string]publication {
	out := map[string]publication{}
	for _, r := range p.rows {
		out[r.Name] = r
	}
	return out
}

func (p publicationState) tips() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, r := range p.rows {
		if !seen[r.Tip] {
			seen[r.Tip] = true
			out = append(out, r.Tip)
		}
	}
	return out
}

func (p publicationState) same(o publicationState) bool {
	if p.store != o.store || len(p.rows) != len(o.rows) {
		return false
	}
	for i := range p.rows {
		if p.rows[i].Name != o.rows[i].Name || p.rows[i].Tip != o.rows[i].Tip {
			return false
		}
	}
	return true
}

func loadPublications(ctx context.Context, q execer, repoID int64) (publicationState, error) {
	var st publicationState
	rows, err := q.QueryContext(ctx, `SELECT r.published_store, r.visibility, b.name, b.tip, b.published_by, b.published_at
		FROM repos r LEFT JOIN published_branches b ON b.repo_id=r.id WHERE r.id=? ORDER BY b.name`, repoID)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var name, tip, at sql.NullString
		var by sql.NullInt64
		if err := rows.Scan(&st.store, &st.visibility, &name, &tip, &by, &at); err != nil {
			return st, err
		}
		found = true
		if name.Valid {
			st.rows = append(st.rows, publication{Name: name.String, Tip: tip.String, By: by.Int64, At: at.String})
		}
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	if !found {
		return st, sql.ErrNoRows
	}
	return st, nil
}

func (s *Server) currentPublications(ctx context.Context, repoID int64) (publicationState, error) {
	return loadPublications(ctx, s.DB, repoID)
}

func (s *Server) storeFor(ctx context.Context, repo Repo, view repoView) (*gitx.Mirror, error) {
	if view != viewPublished {
		return s.mirror(repo)
	}
	return s.publishedStore(ctx, repo)
}

const reasonPublishedUnavailable = "published_view_unavailable"

func errPublishedUnavailable(repo Repo) error {
	return errReason(503, reasonPublishedUnavailable, nil, "the published copy of %s can't be served right now; try again later", repo.Name)
}

func hasReason(err error, reason string) bool {
	var he *httpError
	return errors.As(err, &he) && he.reason == reason
}

func (s *Server) publishedStore(ctx context.Context, repo Repo) (*gitx.Mirror, error) {
	st, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	if m, err := s.verifiedSnapshot(ctx, st); err == nil {
		return m, nil
	}
	unlock := s.refLock.lock(repo.ID)
	err = s.ensurePublished(auth.System(context.WithoutCancel(ctx), "verify or rebuild a published store"), repo.ID)
	unlock()
	if err != nil {
		slog.Error("a published store can't be served", "repo", repo.ID, "err", err)
		return nil, errPublishedUnavailable(repo)
	}
	if st, err = s.currentPublications(ctx, repo.ID); err != nil {
		return nil, err
	}
	m, err := s.verifiedSnapshot(ctx, st)
	if err != nil {
		slog.Error("a published store can't be served", "repo", repo.ID, "err", err)
		return nil, errPublishedUnavailable(repo)
	}
	return m, nil
}

func (s *Server) servablePublishedStore(ctx context.Context, repo Repo) (*gitx.Mirror, error) {
	st, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	if m, ok := s.alreadyVerified(st); ok {
		return m, nil
	}
	return nil, errPublishedUnavailable(repo)
}

func (s *Server) alreadyVerified(st publicationState) (*gitx.Mirror, bool) {
	if _, ok := s.verifiedSnaps.Load(st.store); !ok || st.store == "" {
		return nil, false
	}
	m, err := gitx.OpenExisting(s.MirrorRoot, st.store)
	return m, err == nil
}

func (s *Server) verifiedSnapshot(ctx context.Context, st publicationState) (*gitx.Mirror, error) {
	if st.store == "" {
		return nil, os.ErrNotExist
	}
	m, err := gitx.OpenExisting(s.MirrorRoot, st.store)
	if err != nil {
		s.verifiedSnaps.Delete(st.store)
		return nil, err
	}
	if _, ok := s.verifiedSnaps.Load(st.store); ok {
		return m, nil
	}
	if err := m.MatchesSnapshot(ctx, st.refs()); err != nil {
		return nil, err
	}
	s.verifiedSnaps.Store(st.store, true)
	return m, nil
}

func (s *Server) isPublishedStore(m *gitx.Mirror) bool {
	return strings.HasPrefix(m.Dir, filepath.Join(s.MirrorRoot, publishedStoresDir)+string(os.PathSeparator))
}

func (s *Server) auditRequired(ctx context.Context, tx *sql.Tx, action, target string, detail map[string]any) error {
	e := audit.Entry{ActorKind: audit.KindSystem, Action: action, Target: target, Detail: detail}
	if id, ok := auth.FromContext(ctx); ok {
		e.TenantID, e.ActorID, e.ActorKind = id.Tenant.ID, id.User.ID, audit.KindUser
	}
	if err := audit.RecordRequired(ctx, tx, e); err != nil {
		return fmt.Errorf("record %s: %w", action, err)
	}
	return nil
}

func snapshotHEAD(ctx context.Context, full *gitx.Mirror, refs map[string]string) string {
	if target := full.HEADTarget(ctx); refs[target] != "" {
		return target
	}
	for _, ref := range []string{"refs/heads/main", "refs/heads/master"} {
		if refs[ref] != "" {
			return ref
		}
	}
	names := make([]string, 0, len(refs))
	for ref := range refs {
		names = append(names, ref)
	}
	sort.Strings(names)
	if len(names) > 0 {
		return names[0]
	}
	return gitx.EmptySnapshotHEAD
}

func publishedCommitMissing(err error) error {
	var missing *gitx.MissingCommitsError
	if !errors.As(err, &missing) {
		return err
	}
	names := make([]string, 0, len(missing.Refs))
	for _, ref := range missing.Refs {
		names = append(names, strings.TrimPrefix(ref, "refs/heads/"))
	}
	return errReason(409, "published_commit_missing", map[string]any{"publications": names},
		"the repository no longer has the published commits of %s; withdraw them or publish them again first", strings.Join(names, ", "))
}

func (s *Server) buildSnapshot(ctx context.Context, repo Repo, refs map[string]string) (string, error) {
	full, err := s.mirror(repo)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, publishedBuildTimeout)
	defer cancel()
	name := publishedStoresDir + "/" + newSyncKey()
	started := time.Now()
	if _, err := gitx.BuildSnapshot(ctx, full, s.MirrorRoot, name, refs, snapshotHEAD(ctx, full, refs)); err != nil {
		slog.Error("build a published store", "repo", repo.ID, "err", err)
		return "", fmt.Errorf("building the published copy failed: %w", err)
	}
	slog.Info("built a published store", "repo", repo.ID, "store", name, "branches", len(refs), "took", time.Since(started))
	return name, nil
}

func (s *Server) discardStore(name string) {
	if name == "" {
		return
	}
	s.verifiedSnaps.Delete(name)
	if err := os.RemoveAll(filepath.Join(s.MirrorRoot, name+".git")); err != nil {
		slog.Error("remove a published store", "store", name, "err", err)
	}
}

func errPublicationsChanged() error {
	return errf(409, "the repository's publications changed meanwhile; reload and try again")
}

func (s *Server) replacePublications(ctx context.Context, repo Repo, before publicationState, after map[string]string, write func(tx *sql.Tx, store string) error) error {
	store, err := s.buildSnapshot(ctx, repo, after)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			s.discardStore(store)
		}
	}()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now, err := loadPublications(ctx, tx, repo.ID)
	if err != nil {
		return err
	}
	if !now.same(before) {
		return errPublicationsChanged()
	}
	if err := write(tx, store); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	s.verifiedSnaps.Store(store, true)
	s.discardStore(before.store)
	return nil
}

func (s *Server) validVisibility(to string) error {
	switch to {
	case visibilityPrivate, visibilityWorkspace:
	case visibilityPublic:
		if !s.publicReposOn() {
			return errPublicDisabled()
		}
	default:
		if s.publicReposOn() {
			return errf(400, "visibility must be private, workspace or public")
		}
		return errf(400, "visibility must be private or workspace")
	}
	return nil
}

func visibilityChange(repo Repo, to string) error {
	if to == repo.Visibility {
		return errf(409, "%s is already %s", repo.Name, to)
	}
	if to != visibilityPrivate && (!repo.Native || repo.Authority != "local") {
		return errf(409, "only repositories hosted by Unbottle with Unbottle permissions can be readable by the workspace")
	}
	return nil
}

func (s *Server) previewVisibility(w http.ResponseWriter, r *http.Request) error {
	if !s.RepoVisibility {
		return errVisibilityDisabled()
	}
	repo, _, err := s.requireRepoAdmin(r)
	if err != nil {
		return err
	}
	to := r.URL.Query().Get("to")
	if err := s.validVisibility(to); err != nil {
		return err
	}
	if err := visibilityChange(repo, to); err != nil {
		return err
	}
	ctx := r.Context()
	st, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	var first any
	if repo.Visibility == visibilityPrivate {
		full, err := s.mirror(repo)
		if err != nil {
			return err
		}
		name, tip, err := namedFirstPublication(ctx, full)
		if err != nil {
			return err
		}
		if tip != "" {
			first = map[string]any{"branch": name, "revision": gitRevision(tip)}
		}
	}
	names := make([]string, 0, len(st.rows))
	for _, p := range st.rows {
		names = append(names, p.Name)
	}
	return ok(w, map[string]any{"level": repo.Visibility, "audience": s.visibilityInEffect(repo), "target": to,
		"firstPublication": first, "published": names})
}

func (s *Server) setVisibility(w http.ResponseWriter, r *http.Request) error {
	if !s.RepoVisibility {
		return errVisibilityDisabled()
	}
	repo, id, err := s.requireRepoAdmin(r)
	if err != nil {
		return err
	}
	var in struct {
		Visibility       string  `json:"visibility"`
		Confirm          string  `json:"confirm"`
		ExpectedBranch   *string `json:"expectedBranch"`
		ExpectedRevision *string `json:"expectedRevision"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := s.validVisibility(in.Visibility); err != nil {
		return err
	}
	if in.Confirm != repo.Name {
		return errf(400, "%s (%q)", confirmHint, repo.Name)
	}
	if err := visibilityChange(repo, in.Visibility); err != nil {
		return err
	}
	unlock := s.refLock.lock(repo.ID)
	defer unlock()
	ctx, err := s.reverifyWriter(r.Context())
	if err != nil {
		return err
	}
	named := in.ExpectedBranch != nil || in.ExpectedRevision != nil
	var first map[string]string
	if named {
		if _, _, err := s.requireRepoAdmin(r.WithContext(ctx)); err != nil {
			return err
		}
		if repo, err = s.loadRepo(ctx, "id=?", repo.ID); err != nil {
			return err
		}
		if first, err = s.firstPublicationIs(ctx, repo, in.ExpectedBranch, in.ExpectedRevision); err != nil {
			return err
		}
		if err := visibilityChange(repo, in.Visibility); err != nil {
			return err
		}
	}
	switch {
	case in.Visibility == visibilityPrivate:
		err = s.closeToGrants(ctx, repo)
	case repo.Visibility == visibilityPrivate:
		if named {
			err = s.openWith(ctx, repo, id, in.Visibility, first)
		} else {
			err = s.openToWorkspace(ctx, repo, id, in.Visibility)
		}
	default:
		err = s.changeAudience(ctx, repo, in.Visibility)
	}
	if err != nil {
		return err
	}
	s.accessChanged(repo)
	s.Events.Publish(Event{Type: "access", Tenant: repo.TenantID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) openToWorkspace(ctx context.Context, repo Repo, id *auth.Identity, visibility string) error {
	full, err := s.mirror(repo)
	if err != nil {
		return err
	}
	first := map[string]string{}
	if def, tip := firstPublication(ctx, full); tip != "" {
		first[def] = tip
	}
	return s.openWith(ctx, repo, id, visibility, first)
}

func (s *Server) openWith(ctx context.Context, repo Repo, id *auth.Identity, visibility string, first map[string]string) error {
	before, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	after := map[string]string{}
	published := []string{}
	for name, tip := range first {
		after["refs/heads/"+name] = tip
		published = append(published, name)
	}
	return s.replacePublications(ctx, repo, before, after, func(tx *sql.Tx, store string) error {
		if _, err := s.stillWriter(ctx, tx, repo, permAdmin); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE repos SET visibility=?, published_store=? WHERE id=? AND visibility=? AND published_store=''`,
			visibility, store, repo.ID, visibilityPrivate)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errPublicationsChanged()
		}
		for _, name := range published {
			if _, err := tx.ExecContext(ctx, `INSERT INTO published_branches(repo_id, name, tip, published_by) VALUES(?,?,?,?)`, repo.ID, name, after["refs/heads/"+name], id.User.ID); err != nil {
				return err
			}
		}
		return s.auditRequired(ctx, tx, "repo.visibility_changed", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"from": visibilityPrivate, "to": visibility, "published": published})
	})
}

func (s *Server) firstPublicationIs(ctx context.Context, repo Repo, branch, revision *string) (map[string]string, error) {
	name, tip := "", ""
	if repo.Visibility == visibilityPrivate {
		full, err := s.mirror(repo)
		if err != nil {
			return nil, err
		}
		if name, tip, err = namedFirstPublication(ctx, full); err != nil {
			return nil, err
		}
	}
	if branch == nil || revision == nil || *branch != name || *revision != tip {
		return nil, errReason(409, "first_publication_changed", map[string]any{"branch": name, "revision": tip},
			"switching %s now would publish %q at %q, not what was confirmed", repo.Name, name, tip)
	}
	first := map[string]string{}
	if tip != "" {
		first[name] = tip
	}
	return first, nil
}

func namedFirstPublication(ctx context.Context, full *gitx.Mirror) (string, string, error) {
	head, err := full.HEADRef(ctx)
	if err != nil {
		return "", "", err
	}
	def, ok := strings.CutPrefix(head, "refs/heads/")
	if !ok {
		return "", "", nil
	}
	tip, err := full.RefValue(ctx, "refs/heads/"+def)
	if err != nil {
		return "", "", err
	}
	if tip == gitx.NullOID {
		return "", "", nil
	}
	return def, tip, nil
}

func firstPublication(ctx context.Context, full *gitx.Mirror) (string, string) {
	def, ok := strings.CutPrefix(full.HEADTarget(ctx), "refs/heads/")
	if !ok {
		return "", ""
	}
	tip, err := full.Peel(ctx, "refs/heads/"+def)
	if err != nil {
		return "", ""
	}
	return def, tip
}

func (s *Server) changeAudience(ctx context.Context, repo Repo, visibility string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, repo, permAdmin); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE repos SET visibility=? WHERE id=? AND visibility=?`, visibility, repo.ID, repo.Visibility)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errPublicationsChanged()
	}
	if err := s.auditRequired(ctx, tx, "repo.visibility_changed", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"from": repo.Visibility, "to": visibility}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) closeToGrants(ctx context.Context, repo Repo) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, repo, permAdmin); err != nil {
		return err
	}
	var store, from string
	if err := tx.QueryRowContext(ctx, `SELECT published_store, visibility FROM repos WHERE id=? AND visibility IN (?,?)`, repo.ID, visibilityWorkspace, visibilityPublic).Scan(&store, &from); err != nil {
		return errPublicationsChanged()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET visibility=?, published_store='' WHERE id=?`, visibilityPrivate, repo.ID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM published_branches WHERE repo_id=?`, repo.ID)
	if err != nil {
		return err
	}
	withdrawn, _ := res.RowsAffected()
	if err := s.auditRequired(ctx, tx, "repo.visibility_changed", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"from": from, "to": visibilityPrivate, "withdrawn": withdrawn}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.discardStore(store)
	return nil
}

func (s *Server) publicationTarget(r *http.Request) (Repo, *gitx.Mirror, error) {
	if !s.RepoVisibility {
		return Repo{}, nil, errVisibilityDisabled()
	}
	repo, m, err := s.writableNative(r)
	if err != nil {
		return repo, m, err
	}
	if !readableByWorkspace(repo.Visibility) {
		return repo, m, errReason(409, "not_workspace_visible", nil, "%s is private; make it readable by the workspace first", repo.Name)
	}
	return repo, m, nil
}

func (s *Server) publishBranch(w http.ResponseWriter, r *http.Request) error {
	repo, m, err := s.publicationTarget(r)
	if err != nil {
		return err
	}
	var in struct {
		Name             string `json:"name"`
		ExpectedRevision string `json:"expectedRevision"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	if !validRefName(ctx, "refs/heads/", in.Name) {
		return errReason(400, "invalid_input", nil, "invalid branch name %q", in.Name)
	}
	if in.ExpectedRevision == "" {
		return errReason(400, "expected_revision_required", nil, "give expectedRevision: the branch tip you mean to publish")
	}
	if !gitx.IsSHA(in.ExpectedRevision) {
		return errReason(400, "invalid_revision", nil, "expectedRevision must be a full commit SHA")
	}
	unlock := s.refLock.lock(repo.ID)
	defer unlock()
	if ctx, err = s.stillPublisher(ctx, repo); err != nil {
		return err
	}
	ref := "refs/heads/" + in.Name
	cur, err := m.RefValue(ctx, ref)
	if err != nil {
		return err
	}
	if cur == gitx.NullOID {
		return errReason(404, "revision_not_found", nil, "branch %q doesn't exist", in.Name)
	}
	if cur != in.ExpectedRevision {
		return errReason(409, "stale_ref", map[string]any{"expected": in.ExpectedRevision, "actual": cur}, "%s is at %s, not %s", in.Name, short7(cur), short7(in.ExpectedRevision))
	}
	before, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	if other := conflictingPublication(before, in.Name); other != "" {
		return errReason(409, "publication_conflict", map[string]any{"conflictsWith": other},
			"%s can't be published while %s is published, because Git can't hold both names; withdraw %s first", in.Name, other, other)
	}
	previous, existed := before.byName()[in.Name]
	if existed && previous.Tip == cur {
		return ok(w, publishedBranchOut(previous))
	}
	after := before.refs()
	after[ref] = cur
	uid := userIDOf(ctx)
	err = s.replacePublications(ctx, repo, before, after, func(tx *sql.Tx, store string) error {
		if err := s.writePublication(ctx, tx, repo, store); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO published_branches(repo_id, name, tip, published_by) VALUES(?,?,?,?)
			ON CONFLICT(repo_id, name) DO UPDATE SET tip=excluded.tip, published_by=excluded.published_by, published_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')`,
			repo.ID, in.Name, cur, uid); err != nil {
			return err
		}
		detail := map[string]any{"branch": in.Name, "revision": cur}
		if existed {
			detail["previous"] = previous.Tip
		}
		return s.auditRequired(ctx, tx, "branch.published", fmt.Sprintf("repo:%d", repo.ID), detail)
	})
	if err != nil {
		return publishedCommitMissing(err)
	}
	now, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	status := http.StatusCreated
	if existed {
		status = http.StatusOK
	}
	return writeJSON(w, status, publishedBranchOut(now.byName()[in.Name]))
}

const previewShown = 10

func (s *Server) previewPublication(w http.ResponseWriter, r *http.Request) error {
	repo, m, err := s.publicationTarget(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	name := r.URL.Query().Get("name")
	if !validRefName(ctx, "refs/heads/", name) {
		return errReason(400, "invalid_input", nil, "invalid branch name %q", name)
	}
	ctx, cancel := context.WithTimeout(ctx, browseTimeout)
	defer cancel()
	cur, err := m.RefValue(ctx, "refs/heads/"+name)
	if err != nil {
		return err
	}
	if cur == gitx.NullOID {
		return errReason(404, "revision_not_found", nil, "branch %q doesn't exist", name)
	}
	st, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	borrow := ""
	if st.store != "" {
		borrow = filepath.Join(s.MirrorRoot, st.store+".git", "objects")
	}
	got, err := m.NewlyReadable(ctx, cur, st.tips(), borrow, previewShown)
	if err != nil {
		return err
	}
	commits := make([]historyCommit, 0, len(got.Newest))
	for _, c := range got.Newest {
		commits = append(commits, historyEntry(c))
	}
	var oldest any
	if got.Oldest != nil {
		oldest = historyEntry(*got.Oldest)
	}
	var publication any
	if p, ok := st.byName()[name]; ok {
		publication = publishedBranchOut(p)
	}
	return ok(w, map[string]any{
		"name": name, "revision": gitRevision(cur), "publication": publication,
		"level": st.visibility, "audience": s.audienceOf(repo, st),
		"conflictsWith": nilIfEmpty(conflictingPublication(st, name)), "wholeHistory": got.Whole,
		"becomesReadable": map[string]any{"total": got.Total, "commits": commits, "oldest": oldest},
	})
}

func (s *Server) audienceOf(repo Repo, st publicationState) string {
	repo.Visibility = st.visibility
	return s.visibilityInEffect(repo)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func historyEntry(c gitx.LogEntry) historyCommit {
	return historyCommit{SHA: c.SHA, Revision: gitRevision(c.SHA), Parents: c.Parents, AuthorName: c.AuthorName,
		AuthorDate: c.AuthorDate, CommitterName: c.CommitterName, CommitterDate: c.CommitterDate, Subject: c.Subject}
}

func (s *Server) withdrawBranch(w http.ResponseWriter, r *http.Request) error {
	repo, _, err := s.publicationTarget(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	name := r.PathValue("branch")
	if !validRefName(ctx, "refs/heads/", name) {
		return errReason(400, "invalid_input", nil, "invalid branch name %q", name)
	}
	unlock := s.refLock.lock(repo.ID)
	defer unlock()
	if ctx, err = s.stillPublisher(ctx, repo); err != nil {
		return err
	}
	before, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	previous, existed := before.byName()[name]
	if !existed {
		return errReason(404, "not_published", nil, "%s isn't published", name)
	}
	after := before.refs()
	delete(after, "refs/heads/"+name)
	err = s.replacePublications(ctx, repo, before, after, func(tx *sql.Tx, store string) error {
		if err := s.writePublication(ctx, tx, repo, store); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM published_branches WHERE repo_id=? AND name=?`, repo.ID, name); err != nil {
			return err
		}
		return s.auditRequired(ctx, tx, "branch.withdrawn", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"branch": name, "revision": previous.Tip})
	})
	if err != nil {
		return publishedCommitMissing(err)
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) stillPublisher(ctx context.Context, repo Repo) (context.Context, error) {
	ctx, err := s.reverifyWriter(ctx)
	if err != nil {
		return ctx, err
	}
	return ctx, s.canWrite(ctx, repo)
}

func conflictingPublication(st publicationState, name string) string {
	for _, p := range st.rows {
		if p.Name != name && (strings.HasPrefix(p.Name, name+"/") || strings.HasPrefix(name, p.Name+"/")) {
			return p.Name
		}
	}
	return ""
}

func (s *Server) writePublication(ctx context.Context, tx *sql.Tx, repo Repo, store string) error {
	if _, err := s.stillWriter(ctx, tx, repo, permWrite); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE repos SET published_store=? WHERE id=? AND visibility IN (?,?)`, store, repo.ID, visibilityWorkspace, visibilityPublic)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errReason(409, "not_workspace_visible", nil, "%s is private; make it readable by the workspace first", repo.Name)
	}
	return nil
}

func publishedBranchOut(p publication) map[string]any {
	return map[string]any{"name": p.Name, "ref": "refs/heads/" + p.Name, "revision": gitRevision(p.Tip), "published": true,
		"publishedBy": p.By, "publishedAt": p.At}
}

func (s *Server) ensurePublished(ctx context.Context, repoID int64) error {
	repo, err := s.loadRepo(ctx, "id=?", repoID)
	if err != nil || !s.workspaceVisible(repo) {
		return err
	}
	st, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	if _, err := s.verifiedSnapshot(ctx, st); err == nil {
		return nil
	}
	err = s.replacePublications(ctx, repo, st, st.refs(), func(tx *sql.Tx, store string) error {
		_, err := tx.ExecContext(ctx, `UPDATE repos SET published_store=? WHERE id=?`, store, repo.ID)
		return err
	})
	if err == nil {
		slog.Info("rebuilt a published store from its publications", "repo", repo.ID)
	}
	return err
}

func (s *Server) startPublishedStores(ctx context.Context) {
	if !s.RepoVisibility {
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM repos WHERE visibility IN (?,?)`, visibilityWorkspace, visibilityPublic)
	if err != nil {
		slog.Error("list workspace-readable repositories", "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		unlock := s.refLock.lock(id)
		if err := s.ensurePublished(ctx, id); err != nil {
			slog.Error("check a published store at start; its published view answers 503 published_view_unavailable until a verify or rebuild succeeds", "repo", id, "err", err)
		}
		unlock()
	}
	s.removeUnreferencedStores(ctx)
}

func (s *Server) removeUnreferencedStores(ctx context.Context) {
	referenced := map[string]bool{}
	rows, err := s.DB.QueryContext(ctx, `SELECT published_store FROM repos WHERE published_store<>''`)
	if err != nil {
		slog.Error("list published stores", "err", err)
		return
	}
	for rows.Next() {
		var name string
		rows.Scan(&name)
		referenced[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		slog.Error("list published stores", "err", err)
		return
	}
	rows.Close()
	entries, err := os.ReadDir(filepath.Join(s.MirrorRoot, publishedStoresDir))
	if err != nil {
		return
	}
	for _, e := range entries {
		name := publishedStoresDir + "/" + strings.TrimSuffix(e.Name(), ".git")
		if e.IsDir() && strings.HasSuffix(e.Name(), ".git") && referenced[name] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.MirrorRoot, publishedStoresDir, e.Name())); err != nil {
			slog.Error("remove an unreferenced published store", "path", e.Name(), "err", err)
		}
	}
}

type branchPublication struct {
	Revision    *RevisionID `json:"revision"`
	Moved       bool        `json:"moved"`
	PublishedBy int64       `json:"publishedBy"`
	PublishedAt string      `json:"publishedAt"`
}

type unbranchedPublication struct {
	Name        string            `json:"name"`
	Ref         string            `json:"ref"`
	Publication branchPublication `json:"publication"`
}

func describePublication(p publication, branchTip string) branchPublication {
	return branchPublication{Revision: gitRevision(p.Tip), Moved: branchTip != p.Tip, PublishedBy: p.By, PublishedAt: p.At}
}

type publishedRepoSummary struct {
	ID            int64     `json:"id"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Visibility    string    `json:"visibility"`
	View          repoView  `json:"view"`
	DefaultBranch string    `json:"defaultBranch"`
	Clone         cloneInfo `json:"clone"`
}

type repoListItem struct {
	Repo
	View        repoView `json:"view"`
	InEffect    string   `json:"visibilityInEffect"`
	ImportState string   `json:"importState,omitempty"`
	ImportError string   `json:"importError,omitempty"`
}

func (s *Server) visibilityInEffect(repo Repo) string {
	switch {
	case s.publiclyVisible(repo):
		return visibilityPublic
	case s.workspaceVisible(repo):
		return visibilityWorkspace
	}
	return visibilityPrivate
}

func (s *Server) summarizePublished(repo Repo, defaultBranch string) publishedRepoSummary {
	d := publishedRepoSummary{ID: repo.ID, Name: repo.Name, Description: repo.Description, Visibility: repo.Visibility, View: viewPublished,
		DefaultBranch: defaultBranch}
	if u := s.cloneURL(repo); u != "" {
		d.Clone = cloneInfo{HTTP: &u, Enabled: true}
	}
	return d
}

func (s *Server) publishedListItem(ctx context.Context, repo Repo) (publishedRepoSummary, bool) {
	if !s.readsPublishedOnly(ctx, repo) {
		return publishedRepoSummary{}, false
	}
	st, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return publishedRepoSummary{}, false
	}
	pub, err := s.verifiedSnapshot(ctx, st)
	if err != nil {
		return s.summarizePublished(repo, ""), true
	}
	return s.summarizePublished(repo, s.defaultBranch(ctx, repo, pub)), true
}

type publishedRepoDetail struct {
	publishedRepoSummary
	Backend string      `json:"backend"`
	Head    *RevisionID `json:"head"`
	Empty   bool        `json:"empty"`
}

func (s *Server) publishedDetailFor(ctx context.Context, repo Repo, pub *gitx.Mirror) publishedRepoDetail {
	d := publishedRepoDetail{publishedRepoSummary: s.summarizePublished(repo, s.defaultBranch(ctx, repo, pub)), Backend: "git"}
	if sha, err := pub.Peel(ctx, "refs/heads/"+d.DefaultBranch); err == nil {
		d.Head = gitRevision(sha)
	}
	d.Empty = d.Head == nil
	return d
}

type publishedBranchInfo struct {
	Name      string      `json:"name"`
	Ref       string      `json:"ref"`
	Revision  *RevisionID `json:"revision"`
	Default   bool        `json:"default"`
	Published bool        `json:"published"`
	UpdatedAt string      `json:"updatedAt"`
}

func (s *Server) publishedRefs(ctx context.Context, repo Repo, pub *gitx.Mirror) (map[string]any, error) {
	def := s.defaultBranch(ctx, repo, pub)
	heads, err := pub.Refs(ctx, "refs/heads/", maxRefsListed+1)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"defaultBranch": def, "head": nil, "tags": []tagInfo{}, "truncated": len(heads) > maxRefsListed}
	branches := []publishedBranchInfo{}
	for i, h := range heads {
		if i == maxRefsListed {
			break
		}
		name := strings.TrimPrefix(h.Name, "refs/heads/")
		b := publishedBranchInfo{Name: name, Ref: h.Name, Revision: gitRevision(h.Commit), Default: name == def, Published: true, UpdatedAt: h.Date}
		if b.Default {
			out["head"] = b.Revision
		}
		branches = append(branches, b)
	}
	out["branches"] = branches
	return out, nil
}
