package api

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// Native repository administration and the single gate every ref write of a repository
// hosted by Unbottle goes through (Git push, bundle import, branch API, native merge).
//
// applyRefChanges takes the repository's ref lock, opens a write transaction (which
// serializes with grant, membership, token and protection changes), re-checks the actor
// and every ref against the current branch protection, and only then moves verified
// objects into the repository and applies the ref updates as compare-and-swap operations.
// A policy or permission change committed before that transaction applies to the write;
// one committed later waits for it.

type protection struct {
	ID                      int64    `json:"id"`
	Pattern                 string   `json:"pattern"`
	RequirePullRequest      bool     `json:"requirePullRequest"`
	RequiredApprovals       int      `json:"requiredApprovals"`
	BlockOnChangesRequested bool     `json:"blockOnChangesRequested"`
	RequireResolvedThreads  bool     `json:"requireResolvedThreads"`
	AllowForcePush          bool     `json:"allowForcePush"`
	AllowDeletion           bool     `json:"allowDeletion"`
	RequiredChecks          []string `json:"requiredChecks,omitempty"`
	CreatedBy               int64    `json:"createdBy"`
	UpdatedBy               int64    `json:"updatedBy"`
	UpdatedAt               string   `json:"updatedAt"`
}

const protectionCols = `id, pattern, require_pull_request, required_approvals, block_on_changes_requested, require_resolved_threads, allow_force_push, allow_deletion, required_checks, created_by, updated_by, updated_at`

func scanProtection(sc interface{ Scan(...any) error }) (protection, error) {
	var p protection
	var checks string
	if err := sc.Scan(&p.ID, &p.Pattern, &p.RequirePullRequest, &p.RequiredApprovals, &p.BlockOnChangesRequested, &p.RequireResolvedThreads,
		&p.AllowForcePush, &p.AllowDeletion, &checks, &p.CreatedBy, &p.UpdatedBy, &p.UpdatedAt); err != nil {
		return p, err
	}
	var err error
	p.RequiredChecks, err = decodeRequiredChecks(checks)
	return p, err
}

func (s *Server) protections(ctx context.Context, repo Repo) ([]protection, error) {
	return loadProtections(ctx, s.DB, repo)
}

func loadProtections(ctx context.Context, q execer, repo Repo) ([]protection, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+protectionCols+` FROM branch_protections WHERE repo_id=? AND tenant_id=? ORDER BY id`, repo.ID, repo.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protection{}
	for rows.Next() {
		p, err := scanProtection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// matchProtection is the rule protecting branch: an exact pattern first, else the first
// matching glob ("*" within one path segment) by ID.
func matchProtection(rules []protection, branch string) *protection {
	for i := range rules {
		if rules[i].Pattern == branch {
			return &rules[i]
		}
	}
	for i := range rules {
		if strings.ContainsAny(rules[i].Pattern, "*?[") {
			if ok, _ := path.Match(rules[i].Pattern, branch); ok {
				return &rules[i]
			}
		}
	}
	return nil
}

// refLocks serializes ref writes per repository within this process (Git's own ref
// locks and compare-and-swap protect against anything else).
type refLocks struct {
	m       sync.Map
	waiting atomic.Pointer[func(repo int64)]
}

func (l *refLocks) lock(repo int64) func() {
	v, _ := l.m.LoadOrStore(repo, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	if !mu.TryLock() {
		if hook := l.waiting.Load(); hook != nil {
			(*hook)(repo)
		}
		mu.Lock()
	}
	return mu.Unlock
}

// refOutcome is the result for one requested ref change.
type refOutcome struct {
	Ref    string `json:"ref"`
	Reason string `json:"reason,omitempty"` // "" = applied
	Msg    string `json:"message,omitempty"`
	rule   *protection
	checks []requiredCheck
}

type refWrite struct {
	Source string // push | bundle | api | merge
	Atomic bool
	// AllowNonFF: unprotected branches may be rewound or rewritten (a forced push; bundle
	// imports need an explicit force=1).
	AllowNonFF bool
	// Merge: the update is the native merge of a PR, the only way to move a branch whose
	// protection requires pull requests. InTx runs in the write transaction before refs
	// change (final readiness checks); AfterRefs after they changed (record the merge).
	Merge     bool
	InTx      func(tx *sql.Tx) error
	AfterRefs func(tx *sql.Tx) error
	// Claim records, under the ref lock and before the update, that this write is about
	// to apply its changes (every old value still matches); Release undoes the claim
	// when the update then didn't happen. Both run with the ref lock held. A claim left
	// in place means the update happened or its outcome is unknown.
	Claim        func() error
	Release      func()
	CheckContent []string
}

var errRefusedWrite = errors.New("ref write refused")

// stillWriter re-checks the caller inside tx: credential, user and membership still
// active, the repository still the same native repository of their tenant, and the
// required local grant. It returns the caller's current permission.
func (s *Server) stillWriter(ctx context.Context, tx *sql.Tx, repo Repo, need perm) (perm, error) {
	if auth.IsSystem(ctx) {
		return permAdmin, nil
	}
	id, ok := auth.FromContext(ctx)
	if !ok {
		return permNone, errf(401, "sign in required")
	}
	cur, err := scanRepo(tx.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repos WHERE id=?`, repo.ID))
	if err != nil || cur.TenantID != id.Tenant.ID || !cur.Native {
		return permNone, errf(404, "repo not found")
	}
	if s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev {
		return permAdmin, nil
	}
	if !s.Auth.StillActive(ctx, tx, id) {
		return permNone, errReason(401, "signed_out", nil, "your credentials or workspace membership are no longer valid")
	}
	if cur.Authority != "local" {
		return permNone, errf(404, "repo not found")
	}
	var p int
	tx.QueryRowContext(ctx, `SELECT perm FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='local'`, id.Tenant.ID, id.User.ID, repo.ID).Scan(&p)
	switch {
	case perm(p) < permRead:
		return permNone, errf(404, "repo not found")
	case perm(p) < need:
		return perm(p), errReason(403, "forbidden", nil, "you need %s access to %s", need, repo.Name)
	}
	return perm(p), nil
}

// reverifyWriter replaces the request's identity with a fresh authentication of the same
// credential (see auth.Service.Reverify). Trusted background work passes unchanged.
func (s *Server) reverifyWriter(ctx context.Context) (context.Context, error) {
	if auth.IsSystem(ctx) || s.Auth == nil {
		return ctx, nil
	}
	id, ok := auth.FromContext(ctx)
	if !ok {
		return ctx, errf(401, "sign in required")
	}
	fresh, err := s.Auth.Reverify(ctx, id)
	switch {
	case err == nil:
		return auth.WithIdentity(ctx, fresh), nil
	case errors.Is(err, auth.ErrIdentityUnverified):
		return ctx, errReason(503, "unavailable", nil, "%v", err)
	}
	return ctx, errReason(401, "signed_out", nil, "your credentials or workspace membership are no longer valid")
}

// checkRefName: only branches and tags, with valid names.
func checkRefName(ctx context.Context, ref string) (kind, short string, ok bool) {
	for _, k := range []struct{ prefix, kind string }{{"refs/heads/", "branch"}, {"refs/tags/", "tag"}} {
		if strings.HasPrefix(ref, k.prefix) {
			short = strings.TrimPrefix(ref, k.prefix)
			return k.kind, short, validRefName(ctx, k.prefix, short)
		}
	}
	return "", "", false
}

// applyRefChanges applies ref changes to a native repository after policy checks (see
// the top of this file). q holds the objects being pushed (nil when they already exist in
// the repository). It returns one outcome per change; when any change is refused and the
// write is atomic, nothing changes.
func (s *Server) applyRefChanges(ctx context.Context, repo Repo, m *gitx.Mirror, q *gitx.Quarantine, changes []gitx.RefUpdate, w refWrite) ([]refOutcome, error) {
	if !repo.Native {
		return nil, errReason(409, "read_only_mirror", nil, "%s mirrors %s; change it there", repo.Name, repoLabel(repo))
	}
	unlock := s.refLock.lock(repo.ID)
	locked := true
	release := func() {
		if locked {
			locked = false
			unlock()
		}
	}
	defer release()
	out := make([]refOutcome, len(changes))
	typeOf := func(oid string) string {
		if q != nil {
			return q.Type(ctx, oid)
		}
		if !m.HasObject(ctx, oid) {
			return ""
		}
		if m.HasCommit(ctx, oid) {
			return "commit"
		}
		return "tag-or-other"
	}
	ancestor := func(a, b string) bool {
		if q != nil {
			return q.IsAncestor(ctx, a, b)
		}
		return m.SafeIsAncestor(ctx, a, b)
	}
	seen := map[string]bool{}
	// Checks that need no transaction: names, objects, ancestry.
	ff := make([]bool, len(changes))
	for i, c := range changes {
		out[i].Ref = c.Ref
		kind, _, valid := checkRefName(ctx, c.Ref)
		switch {
		case !valid:
			out[i].Reason, out[i].Msg = "ref_not_allowed", "only branches (refs/heads/) and tags (refs/tags/) with valid names can be written"
		case seen[c.Ref]:
			out[i].Reason, out[i].Msg = "invalid_input", "ref given twice"
		case !gitx.IsSHA(c.Old) || !gitx.IsSHA(c.New):
			out[i].Reason, out[i].Msg = "invalid_input", "invalid object ID"
		case c.New != gitx.NullOID:
			t := typeOf(c.New)
			switch {
			case t == "":
				out[i].Reason, out[i].Msg = "missing_objects", "the new object is missing"
			case kind == "branch" && t != "commit":
				out[i].Reason, out[i].Msg = "invalid_input", "a branch must point to a commit"
			case kind == "tag" && t != "commit" && t != "tag" && t != "tag-or-other":
				out[i].Reason, out[i].Msg = "invalid_input", "a tag must point to a commit or a tag object"
			}
		}
		seen[c.Ref] = true
		ff[i] = c.Old == gitx.NullOID || c.New == gitx.NullOID || ancestor(c.Old, c.New)
	}

	// Current ref values and the default branch, read once under the ref lock (the
	// compare-and-swap update re-verifies every old value anyway), so the write
	// transaction below stays short.
	current := map[string]string{}
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		refs, err := m.Refs(ctx, prefix, 0)
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			current[r.Name] = r.Object
		}
	}
	def := s.defaultBranch(ctx, repo, m)

	// Authenticate the caller again now that the slow part (upload, verification, merge
	// computation) is over, with any network check outside the database lock; the
	// transaction below then re-checks the local state so a revocation committed
	// meanwhile still wins.
	// Claim the update when it can still apply (the compare-and-swap below re-checks).
	// Deferred after the ref lock, so a release runs while it is still held.
	claimed, moved, unknown := false, false, false
	if w.Claim != nil {
		matches := true
		for _, c := range changes {
			cur, exists := current[c.Ref]
			if !exists {
				cur = gitx.NullOID
			}
			matches = matches && cur == c.Old
		}
		if matches {
			if err := w.Claim(); err != nil {
				return nil, err
			}
			claimed = true
			defer func() {
				if claimed && !moved && !unknown && w.Release != nil {
					w.Release()
				}
			}()
		}
	}

	ctx, err := s.reverifyWriter(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.changeStage(ctx, "ref-write"); err != nil {
		return nil, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	level, err := s.stillWriter(ctx, tx, repo, permWrite)
	if err != nil {
		return nil, err
	}
	rules, err := loadProtections(ctx, tx, repo)
	if err != nil {
		return nil, err
	}
	for i, c := range changes {
		if out[i].Reason != "" {
			continue
		}
		kind, short, _ := checkRefName(ctx, c.Ref)
		cur, exists := current[c.Ref]
		if !exists {
			cur = gitx.NullOID
		}
		if cur != c.Old {
			out[i].Reason, out[i].Msg = "stale_ref", fmt.Sprintf("%s is at %s, not %s; fetch first", c.Ref, short7(cur), short7(c.Old))
			continue
		}
		if kind == "tag" {
			if c.Old != gitx.NullOID && level < permAdmin {
				out[i].Reason, out[i].Msg = "forbidden", "moving or deleting a tag needs admin access"
			}
			continue
		}
		rule := matchProtection(rules, short)
		out[i].rule = rule
		switch {
		case c.New == gitx.NullOID && short == def:
			out[i].Reason, out[i].Msg = "default_branch", fmt.Sprintf("%s is the default branch; choose another default first", short)
		case c.New == gitx.NullOID && rule != nil && !rule.AllowDeletion:
			out[i].Reason, out[i].Msg = "protected_branch", fmt.Sprintf("%s is protected (%s) against deletion", short, rule.Pattern)
		case c.New == gitx.NullOID || c.Old == gitx.NullOID:
		case rule != nil && rule.RequirePullRequest && !w.Merge:
			out[i].Reason, out[i].Msg = "protected_branch", fmt.Sprintf("%s is protected (%s): changes must be merged through a pull request", short, rule.Pattern)
		case !ff[i] && rule != nil && !rule.AllowForcePush:
			out[i].Reason, out[i].Msg = "protected_branch", fmt.Sprintf("%s is protected (%s) against force pushes", short, rule.Pattern)
		case !ff[i] && rule == nil && !w.AllowNonFF:
			out[i].Reason, out[i].Msg = "non_fast_forward", fmt.Sprintf("%s would lose commits (not a fast-forward); use force=1 to replace it", short)
		}
		if out[i].Reason == "" && c.New != gitx.NullOID && rule != nil && len(rule.RequiredChecks) > 0 {
			content := []string{c.New}
			if w.CheckContent != nil {
				content = w.CheckContent
			}
			list, err := requiredChecksOn(ctx, tx, repo.ID, rule.RequiredChecks, content)
			if err != nil {
				return nil, err
			}
			out[i].checks = list
			if len(unmetChecks(list)) > 0 {
				out[i].Reason, out[i].Msg = "checks_required", fmt.Sprintf("%s is protected (%s): %s", short, rule.Pattern, requiredChecksSentence(list))
			}
		}
	}
	var accepted []gitx.RefUpdate
	refused := false
	for i, c := range changes {
		if out[i].Reason == "" {
			accepted = append(accepted, c)
		} else {
			refused = true
		}
	}
	if refused && w.Atomic {
		for i := range out {
			if out[i].Reason == "" {
				out[i].Reason, out[i].Msg = "atomic", "atomic update refused because another ref was refused"
			}
		}
		accepted = nil
	}
	if len(accepted) > 0 && w.InTx != nil {
		if err := w.InTx(tx); err != nil {
			return nil, err
		}
	}
	if len(accepted) > 0 && q != nil {
		if err := q.Migrate(); err != nil {
			return nil, err
		}
	}
	var applied []gitx.RefUpdate
	if w.Atomic || len(accepted) == 1 {
		if err := m.UpdateRefs(ctx, accepted); err != nil {
			if !errors.Is(err, gitx.ErrStale) {
				unknown = len(accepted) > 0
				return nil, err
			}
			for i := range out {
				if out[i].Reason == "" {
					out[i].Reason, out[i].Msg = "stale_ref", "the ref changed meanwhile; fetch and try again"
				}
			}
		} else {
			applied = accepted
			moved = len(accepted) > 0
		}
	} else {
		for _, c := range accepted {
			if err := m.UpdateRefs(ctx, []gitx.RefUpdate{c}); err != nil {
				for i := range out {
					if out[i].Ref == c.Ref {
						out[i].Reason, out[i].Msg = "stale_ref", "the ref changed meanwhile; fetch and try again"
					}
				}
				if !errors.Is(err, gitx.ErrStale) {
					slog.WarnContext(ctx, "ref update", "repo", repo.ID, "ref", c.Ref, "err", err)
				}
				continue
			}
			applied = append(applied, c)
		}
	}
	if len(applied) > 0 {
		s.fixHEAD(ctx, m, applied)
		refs := make([]map[string]string, 0, len(applied))
		for _, a := range applied {
			refs = append(refs, map[string]string{"ref": a.Ref, "old": a.Old, "new": a.New})
		}
		if w.AfterRefs != nil {
			if err := w.AfterRefs(tx); err != nil {
				// The refs moved but their record (e.g. the PR marked merged) couldn't be
				// written: nothing partial is committed, the merge intent stays pending and
				// recovery completes it. The ref update itself is still audited.
				slog.ErrorContext(ctx, "after ref update; left for recovery", "repo", repo.ID, "err", err)
				tx.Rollback()
				s.audit(ctx, "repo.refs_updated", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"source": w.Source, "refs": refs})
				refreshIDs := s.afterRefsChanged(repo, applied)
				release()
				if len(refreshIDs) > 0 {
					s.ensurePRStatsBatch(auth.System(context.Background(), "PR diff stats after ref update"), refreshIDs)
				}
				return out, err
			}
		}
		s.auditTx(ctx, tx, "repo.refs_updated", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"source": w.Source, "refs": refs})
	}
	var rejected []map[string]string
	for _, o := range out {
		if o.Reason != "" {
			rejected = append(rejected, map[string]string{"ref": o.Ref, "reason": o.Reason})
		}
	}
	if len(rejected) > 0 {
		s.auditTx(ctx, tx, "repo.ref_update_refused", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"source": w.Source, "refs": rejected})
	}
	if err := tx.Commit(); err != nil {
		slog.ErrorContext(ctx, "commit ref update record", "repo", repo.ID, "err", err)
		if len(applied) > 0 && w.AfterRefs != nil {
			return out, err
		}
	}
	var refreshIDs []int64
	if len(applied) > 0 {
		refreshIDs = s.afterRefsChanged(repo, applied)
	}
	release()
	if len(refreshIDs) > 0 {
		s.ensurePRStatsBatch(auth.System(context.Background(), "PR diff stats after ref update"), refreshIDs)
	}
	return out, nil
}

func short7(sha string) string {
	if sha == gitx.NullOID {
		return "nothing"
	}
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// fixHEAD points HEAD at a branch when the one it names doesn't exist and branches now
// do (the first push to a new repository): main if pushed, else the first branch created.
func (s *Server) fixHEAD(ctx context.Context, m *gitx.Mirror, applied []gitx.RefUpdate) {
	target := m.HEADTarget(ctx)
	if target != "" {
		if _, err := m.Peel(ctx, target); err == nil {
			return
		}
	}
	pick := ""
	for _, a := range applied {
		if strings.HasPrefix(a.Ref, "refs/heads/") && a.New != gitx.NullOID {
			if a.Ref == "refs/heads/main" {
				pick = a.Ref
				break
			}
			if pick == "" {
				pick = a.Ref
			}
		}
	}
	if pick != "" {
		if err := m.SetHEAD(ctx, pick); err != nil {
			slog.WarnContext(ctx, "set HEAD", "err", err)
		}
	}
}

// afterRefsChanged refreshes open PRs that use a changed branch and tells open pages.
func (s *Server) afterRefsChanged(repo Repo, applied []gitx.RefUpdate) []int64 {
	branches := map[string]bool{}
	for _, a := range applied {
		if b, ok := strings.CutPrefix(a.Ref, "refs/heads/"); ok {
			branches[b] = true
		}
	}
	ctx := auth.System(context.Background(), "refresh after ref update")
	var updated []int64
	rows, err := s.DB.QueryContext(ctx, `SELECT id, base_ref, head_ref FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
	if err == nil {
		var ids []int64
		for rows.Next() {
			var id int64
			var b, h string
			rows.Scan(&id, &b, &h)
			if branches[b] || branches[h] || branches[strings.TrimPrefix(h, "refs/heads/")] {
				ids = append(ids, id)
			}
		}
		rows.Close()
		for _, id := range ids {
			if changed, err := s.refreshLocked(ctx, id); err == nil && changed {
				updated = append(updated, id)
				s.Events.Publish(Event{Type: "pr", PR: id})
			}
		}
	}
	s.DB.Exec(`UPDATE repos SET last_fetched=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, repo.ID)
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	return updated
}

// refusal turns refused ref outcomes into one API error.
func refusal(out []refOutcome) error {
	var refs []map[string]any
	first := refOutcome{}
	for _, o := range out {
		if o.Reason != "" && o.Reason != "atomic" {
			if first.Reason == "" {
				first = o
			}
			ref := map[string]any{"ref": o.Ref, "branch": strings.TrimPrefix(o.Ref, "refs/heads/"), "reason": o.Reason, "message": o.Msg}
			if o.checks != nil {
				ref["requiredChecks"] = o.checks
			}
			refs = append(refs, ref)
		}
	}
	if first.Reason == "" {
		return nil
	}
	code := 409
	switch first.Reason {
	case "invalid_input", "ref_not_allowed":
		code = 400
	case "forbidden":
		code = 403
	}
	extra := map[string]any{"refs": refs}
	if first.rule != nil {
		extra["rule"] = first.rule.Pattern
	}
	if first.checks != nil {
		extra["requiredChecks"] = first.checks
	}
	return errReason(code, first.Reason, extra, "%s", first.Msg)
}

// --- Repository settings ---

func (s *Server) patchRepo(w http.ResponseWriter, r *http.Request) error {
	repo, _, err := s.requireRepoAdmin(r)
	if err != nil {
		return err
	}
	var in struct {
		Description   *string `json:"description"`
		DefaultBranch *string `json:"defaultBranch"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	m, err := s.mirror(repo)
	if err != nil {
		return err
	}
	changed := map[string]any{}
	if in.DefaultBranch != nil {
		b := *in.DefaultBranch
		if !repo.Native {
			return errReason(409, "read_only_mirror", nil, "%s's default branch is decided on GitHub", repo.Name)
		}
		if !validRefName(ctx, "refs/heads/", b) {
			return errReason(400, "invalid_input", nil, "invalid branch name %q", b)
		}
		unlock := s.refLock.lock(repo.ID)
		defer unlock()
		if _, err := m.Peel(ctx, "refs/heads/"+b); err != nil {
			if refs, _ := m.Refs(ctx, "refs/heads/", 1); len(refs) > 0 {
				return errReason(404, "revision_not_found", nil, "branch %q doesn't exist", b)
			}
		}
		if prev := s.defaultBranch(ctx, repo, m); prev != b {
			if err := m.SetHEAD(ctx, "refs/heads/"+b); err != nil {
				return err
			}
			changed["defaultBranch"] = map[string]string{"from": prev, "to": b}
		}
	}
	if in.Description != nil {
		d := strings.TrimSpace(*in.Description)
		if len(d) > 1000 {
			return errReason(400, "invalid_input", nil, "the description is limited to 1000 characters")
		}
		if d != repo.Description {
			if _, err := s.DB.ExecContext(ctx, `UPDATE repos SET description=? WHERE id=?`, d, repo.ID); err != nil {
				return err
			}
			changed["description"] = true
		}
	}
	if len(changed) > 0 {
		s.audit(ctx, "repo.settings_changed", fmt.Sprintf("repo:%d", repo.ID), changed)
		s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	}
	repo, err = s.loadRepo(ctx, "id=?", repo.ID)
	if err != nil {
		return err
	}
	p, err := s.permission(ctx, repo)
	if err != nil {
		return err
	}
	d, err := s.repoDetailFor(ctx, repo, p, m)
	if err != nil {
		return err
	}
	return ok(w, d)
}

// --- Branches ---

func (s *Server) writableNative(r *http.Request) (Repo, *gitx.Mirror, error) {
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return repo, nil, err
	}
	if !repo.Native {
		return repo, nil, errReason(409, "read_only_mirror", nil, "%s mirrors %s; change its branches there", repo.Name, repoLabel(repo))
	}
	if p < permWrite {
		return repo, nil, errReason(403, "forbidden", nil, "you need write access to %s", repo.Name)
	}
	m, err := s.mirror(repo)
	return repo, m, err
}

func (s *Server) createBranch(w http.ResponseWriter, r *http.Request) error {
	repo, m, err := s.writableNative(r)
	if err != nil {
		return err
	}
	var in struct {
		Name     string `json:"name"`
		Revision string `json:"revision"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	if !validRefName(ctx, "refs/heads/", in.Name) {
		return errReason(400, "invalid_input", nil, "invalid branch name %q", in.Name)
	}
	if strings.TrimSpace(in.Revision) == "" {
		return errReason(400, "invalid_input", nil, "revision is required")
	}
	v, err := s.resolveRevision(ctx, repo, m, in.Revision)
	if err != nil {
		return err
	}
	ref := "refs/heads/" + in.Name
	if cur, err := m.RefValue(ctx, ref); err == nil && cur != gitx.NullOID {
		return errReason(409, "exists", nil, "branch %q already exists", in.Name)
	}
	out, err := s.applyRefChanges(ctx, repo, m, nil, []gitx.RefUpdate{{Ref: ref, Old: gitx.NullOID, New: v.SHA}}, refWrite{Source: "api", Atomic: true})
	if err != nil {
		return err
	}
	if err := refusal(out); err != nil {
		if out[0].Reason == "stale_ref" {
			return errReason(409, "exists", nil, "branch %q already exists", in.Name)
		}
		return err
	}
	s.audit(ctx, "repo.branch_created", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"branch": in.Name, "revision": v.SHA})
	return writeJSON(w, http.StatusCreated, map[string]any{"name": in.Name, "ref": ref, "revision": gitRevision(v.SHA)})
}

func (s *Server) deleteBranch(w http.ResponseWriter, r *http.Request) error {
	repo, m, err := s.writableNative(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	name := r.PathValue("branch")
	if !validRefName(ctx, "refs/heads/", name) {
		return errReason(400, "invalid_input", nil, "invalid branch name %q", name)
	}
	exp := r.URL.Query().Get("expectedRevision")
	if exp == "" {
		return errReason(400, "expected_revision_required", nil, "give expectedRevision: the branch tip you mean to delete")
	}
	if !gitx.IsSHA(exp) {
		return errReason(400, "invalid_revision", nil, "expectedRevision must be a full commit SHA")
	}
	ref := "refs/heads/" + name
	cur, err := m.RefValue(ctx, ref)
	if err != nil {
		return err
	}
	if cur == gitx.NullOID {
		return errReason(404, "revision_not_found", nil, "branch %q doesn't exist", name)
	}
	if cur != exp {
		return errReason(409, "stale_ref", map[string]any{"expected": exp, "actual": cur}, "%s is at %s, not %s", name, short7(cur), short7(exp))
	}
	out, err := s.applyRefChanges(ctx, repo, m, nil, []gitx.RefUpdate{{Ref: ref, Old: exp, New: gitx.NullOID}}, refWrite{Source: "api", Atomic: true})
	if err != nil {
		return err
	}
	if err := refusal(out); err != nil {
		return err
	}
	s.audit(ctx, "repo.branch_deleted", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"branch": name, "revision": exp})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// --- Branch protection ---

type protectionIn struct {
	Pattern                 string    `json:"pattern"`
	RequirePullRequest      *bool     `json:"requirePullRequest"`
	RequiredApprovals       int       `json:"requiredApprovals"`
	BlockOnChangesRequested *bool     `json:"blockOnChangesRequested"`
	RequireResolvedThreads  bool      `json:"requireResolvedThreads"`
	AllowForcePush          bool      `json:"allowForcePush"`
	AllowDeletion           bool      `json:"allowDeletion"`
	RequiredChecks          *[]string `json:"requiredChecks"`
}

func (in protectionIn) validate(ctx context.Context) error {
	p := in.Pattern
	if p == "" || len(p) > 255 {
		return errReason(400, "invalid_input", nil, "pattern is required")
	}
	if _, err := path.Match(p, ""); err != nil {
		return errReason(400, "invalid_input", nil, "invalid pattern %q", p)
	}
	if !validRefName(ctx, "refs/heads/", strings.NewReplacer("*", "x", "?", "x").Replace(p)) || strings.ContainsAny(p, "[]\\") {
		return errReason(400, "invalid_input", nil, "pattern must be a branch name, optionally with * or ? wildcards")
	}
	if in.RequiredApprovals < 0 || in.RequiredApprovals > 10 {
		return errReason(400, "invalid_input", nil, "requiredApprovals must be 0 to 10")
	}
	if in.RequiredChecks != nil {
		return validRequiredChecks(*in.RequiredChecks)
	}
	return nil
}

func (in protectionIn) checksOr(kept []string) string {
	if in.RequiredChecks == nil {
		return encodeRequiredChecks(kept)
	}
	return encodeRequiredChecks(*in.RequiredChecks)
}

func boolOr(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

func (s *Server) protectionAdmin(r *http.Request) (Repo, error) {
	repo, _, err := s.requireRepoAdmin(r)
	if err != nil {
		return repo, err
	}
	if !repo.Native {
		return repo, errReason(409, "read_only_mirror", nil, "%s's branch protection is managed on GitHub", repo.Name)
	}
	return repo, nil
}

func (s *Server) protectionTx(ctx context.Context, repo Repo) (*sql.Tx, error) {
	if err := s.changeStage(ctx, "protection-write"); err != nil {
		return nil, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := s.stillWriter(ctx, tx, repo, permAdmin); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (s *Server) listProtections(w http.ResponseWriter, r *http.Request) error {
	repo, _, err := s.accessRepo(r)
	if err != nil {
		return err
	}
	ps, err := s.protections(r.Context(), repo)
	if err != nil {
		return err
	}
	return ok(w, ps)
}

func (s *Server) loadProtection(ctx context.Context, q execer, repo Repo, id int64) (protection, error) {
	p, err := scanProtection(q.QueryRowContext(ctx, `SELECT `+protectionCols+` FROM branch_protections WHERE id=? AND repo_id=? AND tenant_id=?`, id, repo.ID, repo.TenantID))
	if errors.Is(err, sql.ErrNoRows) {
		return p, errReason(404, "not_found", nil, "no such protection rule")
	}
	return p, err
}

func (s *Server) createProtection(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.protectionAdmin(r)
	if err != nil {
		return err
	}
	var in protectionIn
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	if err := in.validate(ctx); err != nil {
		return err
	}
	uid := userIDOf(ctx)
	tx, err := s.protectionTx(ctx, repo)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO branch_protections(tenant_id, repo_id, pattern, require_pull_request, required_approvals, block_on_changes_requested,
		require_resolved_threads, allow_force_push, allow_deletion, required_checks, created_by, updated_by) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		repo.TenantID, repo.ID, in.Pattern, boolOr(in.RequirePullRequest, true), in.RequiredApprovals, boolOr(in.BlockOnChangesRequested, true),
		in.RequireResolvedThreads, in.AllowForcePush, in.AllowDeletion, in.checksOr(nil), uid, uid)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return errReason(409, "exists", nil, "a rule for %q already exists", in.Pattern)
		}
		return err
	}
	id, _ := res.LastInsertId()
	p, err := s.loadProtection(ctx, tx, repo, id)
	if err != nil {
		return err
	}
	s.auditTx(ctx, tx, "repo.protection_created", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"rule": p})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	return writeJSON(w, http.StatusCreated, p)
}

func (s *Server) updateProtection(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.protectionAdmin(r)
	if err != nil {
		return err
	}
	pid, err := pathID(r, "pid")
	if err != nil {
		return err
	}
	var in protectionIn
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	if err := in.validate(ctx); err != nil {
		return err
	}
	tx, err := s.protectionTx(ctx, repo)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before, err := s.loadProtection(ctx, tx, repo, pid)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE branch_protections SET pattern=?, require_pull_request=?, required_approvals=?, block_on_changes_requested=?,
		require_resolved_threads=?, allow_force_push=?, allow_deletion=?, required_checks=?, updated_by=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`,
		in.Pattern, boolOr(in.RequirePullRequest, true), in.RequiredApprovals, boolOr(in.BlockOnChangesRequested, true),
		in.RequireResolvedThreads, in.AllowForcePush, in.AllowDeletion, in.checksOr(before.RequiredChecks), userIDOf(ctx), pid); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return errReason(409, "exists", nil, "a rule for %q already exists", in.Pattern)
		}
		return err
	}
	after, err := s.loadProtection(ctx, tx, repo, pid)
	if err != nil {
		return err
	}
	s.auditTx(ctx, tx, "repo.protection_updated", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"from": before, "to": after})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	return ok(w, after)
}

func (s *Server) deleteProtection(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.protectionAdmin(r)
	if err != nil {
		return err
	}
	pid, err := pathID(r, "pid")
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.protectionTx(ctx, repo)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before, err := s.loadProtection(ctx, tx, repo, pid)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM branch_protections WHERE id=?`, pid); err != nil {
		return err
	}
	s.auditTx(ctx, tx, "repo.protection_deleted", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"rule": before})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// --- Bundle import ---

// importBundle reads an uploaded bundle into a quarantine and applies its branches as one
// atomic, policy-checked ref update. Tags and other refs in the bundle are ignored, as
// before.
func (s *Server) importBundle(ctx context.Context, repo Repo, m *gitx.Mirror, body io.Reader, force bool, expect map[string]string) ([]string, error) {
	br := bufio.NewReaderSize(body, 64<<10)
	hdr, err := gitx.ReadBundleHeader(br)
	if err != nil {
		return nil, errReason(400, "invalid_input", nil, "not a usable git bundle for this repository: %v", err)
	}
	for _, p := range hdr.Prerequisites {
		if !m.HasObject(ctx, p) {
			return nil, errReason(400, "invalid_input", nil, "not a usable git bundle for this repository: it needs commit %s, which %s doesn't have", short7(p), repo.Name)
		}
	}
	var changes []gitx.RefUpdate
	var heads []string
	seen := map[string]bool{}
	for _, ref := range hdr.Refs {
		if !strings.HasPrefix(ref.Ref, "refs/heads/") || seen[ref.Ref] {
			continue
		}
		seen[ref.Ref] = true
		old, err := m.RefValue(ctx, ref.Ref)
		if err != nil {
			return nil, err
		}
		short := strings.TrimPrefix(ref.Ref, "refs/heads/")
		if want, ok := expect[short]; ok && want != old {
			return nil, errReason(409, "stale_ref", map[string]any{"expected": want, "actual": old, "refs": []map[string]string{{"ref": ref.Ref, "branch": short, "reason": "stale_ref"}}},
				"%s is at %s, not %s", short, short7(old), short7(want))
		}
		if old == ref.New {
			heads = append(heads, short)
			continue
		}
		changes = append(changes, gitx.RefUpdate{Ref: ref.Ref, Old: old, New: ref.New})
		heads = append(heads, short)
	}
	if len(heads) == 0 {
		return nil, errReason(400, "invalid_input", nil, "the bundle contains no branches (create it with git bundle create FILE BRANCH...)")
	}
	q, err := m.NewQuarantine()
	if err != nil {
		return nil, err
	}
	defer q.Discard()
	if err := q.IndexPack(ctx, br); err != nil {
		return nil, errReason(400, "invalid_input", nil, "not a usable git bundle for this repository: %v", err)
	}
	var tips []string
	for _, c := range changes {
		tips = append(tips, c.New)
	}
	if err := q.Connected(ctx, tips); err != nil {
		return nil, errReason(400, "invalid_input", nil, "%v", err)
	}
	if len(changes) == 0 {
		return heads, nil
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Ref < changes[j].Ref })
	out, err := s.applyRefChanges(ctx, repo, m, q, changes, refWrite{Source: "bundle", Atomic: true, AllowNonFF: force})
	if err != nil {
		return nil, err
	}
	if err := refusal(out); err != nil {
		return nil, err
	}
	return heads, nil
}
