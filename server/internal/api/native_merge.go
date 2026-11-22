package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// Native PR merges (API-CONTRACT "Native PR merge"). A merge names the exact head it
// merges (and optionally the base it expects), is checked against the base branch's
// protection at that head, and moves the base branch with a compare-and-swap through
// applyRefChanges, which re-checks the merging user, the protection and the readiness in
// the transaction that also marks the PR merged. A merge intent is recorded first, so a
// crash between the ref update and that transaction is completed on the next start.

// unresolvedThreadsSQL counts a PR's unresolved, submitted line threads. A root its author
// deleted is no longer a thread unless replies remain (then it is still a discussion to
// resolve); otherwise deleting your own comment would leave a blocker nobody can see.
const unresolvedThreadsSQL = `SELECT COUNT(*) FROM comments c WHERE c.pr_id=? AND c.parent_id=0 AND c.resolved=0 AND c.pending=0 AND c.file_path<>''
	AND (c.deleted=0 OR EXISTS (SELECT 1 FROM comments r WHERE r.parent_id=c.id AND r.deleted=0 AND r.pending=0))`

type nativeStatus struct {
	Methods           []string        `json:"methods"`
	FastForward       bool            `json:"fastForward"`
	Conflicts         bool            `json:"conflicts"`
	BaseRef           string          `json:"baseRef"`
	BaseSHA           string          `json:"baseSha"`
	HeadSHA           string          `json:"headSha"`
	Protection        *protection     `json:"protection"`
	RequiredApprovals int             `json:"requiredApprovals"`
	ApprovalsAtHead   int             `json:"approvalsAtHead"`
	ChangesRequested  int             `json:"changesRequested"`
	UnresolvedThreads int             `json:"unresolvedThreads"`
	RequiredChecks    []requiredCheck `json:"requiredChecks"`
	CanMerge          bool            `json:"canMerge"`
	Blockers          []string        `json:"blockers"`
	checkBlocker      string
}

// reviewGate counts, for PR p at head, approvals at exactly that head from other users who
// are still active members able to read the repository, reviewers whose latest verdict
// requests changes, and unresolved threads.
func (s *Server) reviewGate(ctx context.Context, q execer, p PR, repo Repo, head string) (approvals, changes, unresolved int, err error) {
	rows, err := q.QueryContext(ctx, `SELECT author_id, state, commit_sha FROM pr_reviews WHERE pr_id=? AND author_id>0 ORDER BY submitted_at, id`, p.ID)
	if err != nil {
		return 0, 0, 0, err
	}
	type verdict struct{ state, sha string }
	latest := map[int64]verdict{}
	var order []int64
	for rows.Next() {
		var uid int64
		var v verdict
		if err := rows.Scan(&uid, &v.state, &v.sha); err != nil {
			rows.Close()
			return 0, 0, 0, err
		}
		prev, seen := latest[uid]
		if !seen {
			order = append(order, uid)
		}
		if v.state == "COMMENTED" && seen && prev.state != "COMMENTED" || v.state == "DISMISSED" {
			continue
		}
		latest[uid] = v
	}
	rows.Close()
	dev := s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev
	for _, uid := range order {
		v := latest[uid]
		switch v.state {
		case "CHANGES_REQUESTED":
			changes++
		case "APPROVED":
			if v.sha != head || uid == p.AuthorID {
				continue
			}
			if !dev {
				var n int
				q.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_grants g
					JOIN tenant_members m ON m.tenant_id=g.tenant_id AND m.user_id=g.user_id AND m.status='active'
					JOIN users u ON u.id=g.user_id AND u.status='active'
					WHERE g.repo_id=? AND g.tenant_id=? AND g.user_id=? AND g.source='local' AND g.perm>=?`, repo.ID, repo.TenantID, uid, int(permRead)).Scan(&n)
				if n == 0 {
					continue
				}
			}
			approvals++
		}
	}
	err = q.QueryRowContext(ctx, unresolvedThreadsSQL, p.ID).Scan(&unresolved)
	return approvals, changes, unresolved, err
}

// nativeReadiness evaluates whether p can be merged now, at base and head.
func (s *Server) nativeReadiness(ctx context.Context, q execer, p PR, repo Repo, m *gitx.Mirror, base, head string) (nativeStatus, error) {
	st := nativeStatus{Methods: []string{}, Blockers: []string{}, RequiredChecks: []requiredCheck{}, BaseRef: p.BaseRef, BaseSHA: base, HeadSHA: head}
	block := func(f string, a ...any) { st.Blockers = append(st.Blockers, fmt.Sprintf(f, a...)) }
	switch {
	case p.State != "open":
		block("PR is %s", p.State)
	case p.Draft:
		block("draft PR")
	}
	if base == "" || base == gitx.NullOID {
		block("the base branch %s doesn't exist", p.BaseRef)
	}
	if head == "" {
		block("the PR has no head commit")
	}
	if len(st.Blockers) == 0 {
		switch {
		case m.SafeIsAncestor(ctx, head, base):
			block("nothing to merge: %s already contains the head", p.BaseRef)
		case m.SafeIsAncestor(ctx, base, head):
			st.FastForward = true
			st.Methods = append(st.Methods, "merge", "squash", "fast-forward")
		default:
			if _, err := m.MergeTree(ctx, base, head); errors.Is(err, gitx.ErrConflict) {
				st.Conflicts = true
				block("merge conflicts with %s", p.BaseRef)
			} else if err != nil {
				return st, err
			} else {
				st.Methods = append(st.Methods, "merge", "squash")
			}
		}
	}
	rules, err := loadProtections(ctx, q, repo)
	if err != nil {
		return st, err
	}
	st.Protection = matchProtection(rules, p.BaseRef)
	approvals, changes, unresolved, err := s.reviewGate(ctx, q, p, repo, head)
	if err != nil {
		return st, err
	}
	st.ApprovalsAtHead, st.ChangesRequested, st.UnresolvedThreads = approvals, changes, unresolved
	if r := st.Protection; r != nil {
		st.RequiredApprovals = r.RequiredApprovals
		if approvals < r.RequiredApprovals {
			block("needs %d approval(s) at the current head from someone other than the author (has %d)", r.RequiredApprovals, approvals)
		}
		if r.BlockOnChangesRequested && changes > 0 {
			block("%d reviewer(s) requested changes", changes)
		}
		if r.RequireResolvedThreads && unresolved > 0 {
			block("%d unresolved thread(s)", unresolved)
		}
		if err := st.applyRequiredChecks(ctx, q, repo, prCheckSubject(p, head)); err != nil {
			return st, err
		}
	}
	st.CanMerge = len(st.Blockers) == 0 && len(st.Methods) > 0
	return st, nil
}

func (st *nativeStatus) applyRequiredChecks(ctx context.Context, q execer, repo Repo, subject checkSubject) error {
	if st.checkBlocker != "" {
		kept := st.Blockers[:0]
		for _, b := range st.Blockers {
			if b != st.checkBlocker {
				kept = append(kept, b)
			}
		}
		st.Blockers, st.checkBlocker = kept, ""
	}
	st.RequiredChecks = []requiredCheck{}
	if st.Protection == nil || len(st.Protection.RequiredChecks) == 0 {
		return nil
	}
	list, err := requiredChecksOn(ctx, q, repo.ID, st.Protection.RequiredChecks, subject)
	if err != nil {
		return err
	}
	st.RequiredChecks = list
	if unmet := unmetChecks(list); len(unmet) > 0 {
		st.checkBlocker = requiredChecksMessage(subject.content[0], unmet)
		st.Blockers = append(st.Blockers, st.checkBlocker)
	}
	return nil
}

func prCheckSubject(p PR, head string) checkSubject {
	return checkSubject{content: []string{head}, history: func(ctx context.Context, q execer) ([]string, error) {
		return prRevisionsNewestFirst(ctx, q, p)
	}}
}

// nativeStatusFor is the status block of a native PR at its current refs.
func (s *Server) nativeStatusFor(ctx context.Context, p PR, repo Repo) (nativeStatus, error) {
	m, err := s.mirror(repo)
	if err != nil {
		return nativeStatus{}, err
	}
	base, err := m.RefValue(ctx, "refs/heads/"+p.BaseRef)
	if err != nil {
		return nativeStatus{}, err
	}
	st, err := s.nativeReadiness(ctx, s.DB, p, repo, m, base, p.HeadSHA)
	if err != nil || p.State != "open" {
		return st, err
	}
	branch := strings.TrimPrefix(p.HeadRef, "refs/heads/")
	if moved, err := m.RefValue(ctx, "refs/heads/"+branch); err == nil && moved != gitx.NullOID && moved != p.HeadSHA {
		st.Blockers = append(st.Blockers, fmt.Sprintf("%s moved to %s; the PR shows it once it is refreshed", branch, short7(moved)))
		st.CanMerge = false
		if err := st.applyRequiredChecks(ctx, s.DB, repo, prCheckSubject(p, moved)); err != nil {
			return st, err
		}
	}
	return st, nil
}

type mergeIn struct {
	Method          string `json:"method"`
	Title           string `json:"title"`
	Message         string `json:"message"`
	ExpectedHeadSHA string `json:"expectedHeadSha"`
	ExpectedBaseSHA string `json:"expectedBaseSha"`
}

func mergeAuthor(id *auth.Identity) gitx.Person {
	if id == nil {
		return gitx.Person{Name: "Unbottle", Email: "noreply@users.noreply.unbottle"}
	}
	name := strings.TrimSpace(id.User.Name)
	if name == "" || strings.Contains(name, "@") {
		name = displayHandle(id.User)
	}
	// Always the stable no-reply address: an account's email isn't a choice to publish
	// it in Git history.
	return gitx.Person{Name: name, Email: fmt.Sprintf("user-%d@users.noreply.unbottle", id.User.ID)}
}

func (s *Server) mergeNative(w http.ResponseWriter, r *http.Request, p PR, repo Repo, in mergeIn) error {
	ctx := r.Context()
	if in.Method == "" {
		in.Method = "merge"
	}
	switch in.Method {
	case "merge", "squash", "fast-forward":
	case "rebase":
		return errReason(400, "method_unsupported", nil, "rebase merges aren't supported for repositories hosted by Unbottle; use merge, squash or fast-forward")
	default:
		return errReason(400, "method_unsupported", nil, "method must be merge, squash or fast-forward")
	}
	if !gitx.IsSHA(in.ExpectedHeadSHA) {
		return errReason(400, "invalid_input", nil, "expectedHeadSha (the full head commit you reviewed) is required")
	}
	if in.ExpectedBaseSHA != "" && !gitx.IsSHA(in.ExpectedBaseSHA) {
		return errReason(400, "invalid_input", nil, "expectedBaseSha must be a full commit SHA")
	}
	m, err := s.mirror(repo)
	if err != nil {
		return err
	}
	s.recoverNativeMerges(ctx, p.ID)
	if _, err := s.refresh(ctx, p.ID, false); err != nil {
		slog.WarnContext(ctx, "refresh before merge", "pr", p.ID, "err", err)
	}
	if p, _, err = s.loadPR(ctx, p.ID); err != nil {
		return err
	}
	if p.State != "open" {
		return errReason(409, "not_open", nil, "PR is %s", p.State)
	}
	if p.HeadSHA != in.ExpectedHeadSHA {
		return errReason(409, "head_changed", map[string]any{"expected": in.ExpectedHeadSHA, "actual": p.HeadSHA}, "the PR head moved to %s; review it before merging", short7(p.HeadSHA))
	}
	baseRef := "refs/heads/" + p.BaseRef
	base, err := m.RefValue(ctx, baseRef)
	if err != nil {
		return err
	}
	if in.ExpectedBaseSHA != "" && base != in.ExpectedBaseSHA {
		return errReason(409, "base_changed", map[string]any{"expected": in.ExpectedBaseSHA, "actual": base}, "%s moved to %s", p.BaseRef, short7(base))
	}
	st, err := s.nativeReadiness(ctx, s.DB, p, repo, m, base, p.HeadSHA)
	if err != nil {
		return err
	}
	if st.Conflicts {
		return errReason(409, "merge_conflict", map[string]any{"blockers": st.Blockers}, "the PR conflicts with %s", p.BaseRef)
	}
	if !st.CanMerge {
		return errReason(409, "merge_blocked", map[string]any{"blockers": st.Blockers, "requiredChecks": st.RequiredChecks}, "can't merge yet: %s", strings.Join(st.Blockers, "; "))
	}
	head := p.HeadSHA
	who := mergeAuthor(callerID(ctx))
	var newSHA string
	switch in.Method {
	case "fast-forward":
		if !st.FastForward {
			return errReason(409, "merge_blocked", map[string]any{"blockers": []string{p.BaseRef + " has commits the PR doesn't; merge or squash instead"}}, "not a fast-forward")
		}
		newSHA = head
	default:
		tree, err := m.MergeTree(ctx, base, head)
		if errors.Is(err, gitx.ErrConflict) {
			return errReason(409, "merge_conflict", nil, "the PR conflicts with %s", p.BaseRef)
		} else if err != nil {
			return err
		}
		title := strings.TrimSpace(in.Title)
		parents := []string{base, head}
		if in.Method == "squash" {
			parents = []string{base}
			if title == "" {
				title = fmt.Sprintf("%s (PR #%d)", p.Title, p.ID)
			}
		} else if title == "" {
			title = fmt.Sprintf("Merge PR #%d: %s", p.ID, p.Title)
		}
		msg := strings.ReplaceAll(title, "\n", " ") + "\n"
		if body := strings.TrimSpace(in.Message); body != "" {
			msg += "\n" + body + "\n"
		}
		if newSHA, err = m.CommitTree(ctx, tree, parents, msg, who); err != nil {
			return err
		}
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO native_merges(tenant_id, repo_id, pr_id, actor_id, method, base_ref, old_base, head_sha, new_sha) VALUES(?,?,?,?,?,?,?,?,?)`,
		repo.TenantID, repo.ID, p.ID, userIDOf(ctx), in.Method, baseRef, base, head, newSHA)
	if err != nil {
		return err
	}
	intent, _ := res.LastInsertId()
	var gateErr error
	mergeChecks := prCheckSubject(p, head)
	out, err := s.applyRefChanges(ctx, repo, m, nil, []gitx.RefUpdate{{Ref: baseRef, Old: base, New: newSHA}}, refWrite{
		Source: "merge", Atomic: true, Merge: true,
		Claim:   func() error { return s.claimIntent(ctx, intent) },
		Release: func() { s.releaseIntent(context.WithoutCancel(ctx), intent) },
		Checks:  &mergeChecks,
		InTx: func(tx *sql.Tx) error {
			// Final checks with the transaction's view: the PR is still open at this head,
			// its head branch hasn't moved, and the protection is still satisfied.
			cur, _, err := s.loadPRTx(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			if cur.State != "open" || cur.HeadSHA != head {
				gateErr = errReason(409, "head_changed", map[string]any{"expected": head, "actual": cur.HeadSHA}, "the PR changed meanwhile; reload it")
				return gateErr
			}
			if hv, err := m.RefValue(ctx, "refs/heads/"+strings.TrimPrefix(cur.HeadRef, "refs/heads/")); err == nil && hv != gitx.NullOID && hv != head {
				gateErr = errReason(409, "head_changed", map[string]any{"expected": head, "actual": hv}, "%s moved to %s; review it before merging", cur.HeadRef, short7(hv))
				return gateErr
			}
			again, err := s.nativeReadiness(ctx, tx, cur, repo, m, base, head)
			if err != nil {
				return err
			}
			if !again.CanMerge {
				gateErr = errReason(409, "merge_blocked", map[string]any{"blockers": again.Blockers, "requiredChecks": again.RequiredChecks}, "can't merge: %s", strings.Join(again.Blockers, "; "))
				return gateErr
			}
			return nil
		},
		AfterRefs: func(tx *sql.Tx) error {
			// This request moved the branch with its claimed intent: record exactly that.
			if err := execOne(ctx, tx, `UPDATE prs SET state='merged', merged_sha=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='open'`, newSHA, p.ID); err != nil {
				return err
			}
			if err := execOne(ctx, tx, `UPDATE native_merges SET state='done', finished_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='pending' AND claimed_at<>''`, intent); err != nil {
				return err
			}
			s.auditTx(ctx, tx, "pr.merged", fmt.Sprintf("pr:%d", p.ID), map[string]any{"method": in.Method, "base": p.BaseRef, "from": base, "to": newSHA, "head": head})
			return nil
		},
	})
	if err != nil || refusal(out) != nil {
		// This request owns the intent, so it settles it: refused outcomes mean the ref
		// was never moved; an error may have come after the ref update, so the
		// repository decides.
		s.settleOwnIntent(context.WithoutCancel(ctx), intent, err != nil)
		if gateErr != nil {
			return gateErr
		}
		if err != nil {
			return err
		}
		e := refusal(out)
		switch out[0].Reason {
		case "stale_ref":
			return errReason(409, "stale_ref", nil, "%s changed during the merge; reload and try again", p.BaseRef)
		case "checks_required":
			return errReason(409, "merge_blocked", map[string]any{"blockers": []string{out[0].Msg}, "requiredChecks": out[0].checks}, "can't merge: %s", out[0].Msg)
		}
		return e
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	s.Events.Publish(Event{Type: "status", PR: p.ID})
	merged, _, err := s.loadPR(ctx, p.ID)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"sha": newSHA, "method": in.Method, "baseRef": p.BaseRef, "previousBaseSha": base, "headSha": head, "pr": merged})
}

func (s *Server) loadPRTx(ctx context.Context, tx *sql.Tx, id int64) (PR, Repo, error) {
	p, err := scanPR(tx.QueryRowContext(ctx, `SELECT `+prCols+` FROM prs p JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, id))
	if err != nil {
		return p, Repo{}, err
	}
	repo, err := scanRepo(tx.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repos WHERE id=(SELECT repo_id FROM prs WHERE id=?)`, id))
	return p, repo, err
}

// Merge intent lifecycle. A request records a pending intent, then, holding the ref lock,
// claims it once its compare-and-swap can still apply, and only then updates the base
// branch. A losing request (the base moved first) never claims, even when it computed the
// same SHA as the winner (a fast-forward, or a byte-identical merge commit), so the claim,
// not the SHA, identifies the request that moved the branch. At most one intent per PR can
// be claimed and unsettled, and a PR completes at most once.

var errIntentBusy = errReason(409, "busy", nil, "an earlier merge of this PR is still being settled; try again shortly")

// execOne runs a statement that must change exactly one row.
func execOne(ctx context.Context, q execer, query string, args ...any) error {
	res, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("expected one row to change, %d did", n)
	}
	return nil
}

// claimIntent records that this request is about to apply intent's ref update. It is
// refused while another intent of the same PR is claimed and unsettled, or done.
func (s *Server) claimIntent(ctx context.Context, intent int64) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE native_merges SET claimed_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id=? AND state='pending' AND claimed_at=''
		AND NOT EXISTS (SELECT 1 FROM native_merges o WHERE o.pr_id=native_merges.pr_id AND o.id<>native_merges.id
			AND (o.state='done' OR (o.state='pending' AND o.claimed_at<>'')))`, intent)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errIntentBusy
	}
	return nil
}

// releaseIntent abandons a claimed intent whose ref update didn't happen. If that fails
// the claim stays and recovery, seeing the branch without the result, abandons it.
func (s *Server) releaseIntent(ctx context.Context, intent int64) {
	if _, err := s.DB.ExecContext(ctx, `UPDATE native_merges SET state='abandoned', finished_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='pending'`, intent); err != nil {
		slog.ErrorContext(ctx, "release native merge intent; recovery will settle it", "intent", intent, "err", err)
	}
}

// recoverNativeMerges completes merge intents whose result has landed and abandons claimed
// intents that never moved the branch. It runs while requests are being served (before
// each native merge), so it never abandons an unclaimed intent: that may belong to a merge
// still running in another request. pr 0 means every PR.
func (s *Server) recoverNativeMerges(ctx context.Context, pr int64) {
	s.settleIntents(ctx, pr, 0, false)
}

// recoverNativeMergesAtStartup settles every pending intent before requests are served:
// landed ones are completed (the claimed one first) and the rest are abandoned.
func (s *Server) recoverNativeMergesAtStartup(ctx context.Context) {
	s.settleIntents(ctx, 0, 0, true)
}

// settleOwnIntent settles the intent of a merge that just failed in this request. When the
// failure happened before any ref update (refsUnknown false) it is abandoned at once;
// otherwise the base branch decides.
func (s *Server) settleOwnIntent(ctx context.Context, intent int64, refsUnknown bool) {
	if !refsUnknown {
		s.releaseIntent(ctx, intent)
		return
	}
	s.settleIntents(ctx, 0, intent, true)
}

// completeIntent marks a landed merge's PR merged and its intent done in one transaction.
// superseded reports an intent that can't be its PR's completion: the PR is no longer open
// or another intent already completed it (a loser with the same SHA as the winner). On a
// failure nothing changes and the intent stays pending for the next recovery.
func (s *Server) completeIntent(ctx context.Context, intent, pr int64, sha string) (completed, superseded bool, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()
	var state string
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT state FROM native_merges WHERE id=?`, intent).Scan(&state); err != nil {
		return false, false, err
	}
	if state != "pending" {
		return false, false, nil // settled meanwhile
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM native_merges WHERE pr_id=? AND id<>? AND state='done'`, pr, intent).Scan(&others); err != nil {
		return false, false, err
	}
	if others > 0 {
		return false, true, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE prs SET state='merged', merged_sha=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='open'`, sha, pr)
	if err != nil {
		return false, false, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, false, err
	} else if n == 0 {
		return false, true, nil
	}
	if err := execOne(ctx, tx, `UPDATE native_merges SET state='done', finished_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='pending'`, intent); err != nil {
		return false, false, err
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// settleIntents settles pending intents (of one PR, one intent, or all), each decided
// under the repository's ref lock from its state read again there:
//   - unclaimed: never completed; abandoned when abandon is set (startup, or its own
//     request), otherwise left for the request that may still own it;
//   - claimed (including 'legacy' rows from before claims) and landed (the branch
//     contains the result) and its PR's first completion: done;
//   - claimed but not landed, or superseded: abandoned (the claiming request no longer
//     holds the lock, so the claim is orphaned).
func (s *Server) settleIntents(ctx context.Context, pr, only int64, abandon bool) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, repo_id, pr_id, base_ref, new_sha FROM native_merges
		WHERE state='pending' AND (?=0 OR pr_id=?) AND (?=0 OR id=?) ORDER BY id`, pr, pr, only, only)
	if err != nil {
		return
	}
	type intent struct {
		id, repo, pr int64
		ref, newSHA  string
	}
	var items []intent
	for rows.Next() {
		var it intent
		rows.Scan(&it.id, &it.repo, &it.pr, &it.ref, &it.newSHA)
		items = append(items, it)
	}
	rows.Close()
	for _, it := range items {
		repo, err := s.loadRepo(ctx, "id=?", it.repo)
		if err != nil {
			continue
		}
		unlock := s.refLock.lock(repo.ID)
		s.settleIntent(ctx, repo, it.id, it.pr, it.ref, it.newSHA, abandon)
		unlock()
	}
}

func (s *Server) settleIntent(ctx context.Context, repo Repo, id, pr int64, ref, newSHA string, abandon bool) {
	var state, claimedAt string
	if err := s.DB.QueryRowContext(ctx, `SELECT state, claimed_at FROM native_merges WHERE id=?`, id).Scan(&state, &claimedAt); err != nil || state != "pending" {
		return
	}
	claimed := claimedAt != ""
	m, err := s.mirror(repo)
	if err != nil {
		return
	}
	cur, err := m.RefValue(ctx, ref)
	if err != nil {
		return
	}
	if !claimed {
		// It never reached its ref update, whatever the branch contains now (another
		// request's identical result, or a push of the same head): abandoned at startup or
		// by its own request, never completed.
		if abandon {
			s.releaseIntent(ctx, id)
		}
		return
	}
	landed := cur != gitx.NullOID && (cur == newSHA || m.SafeIsAncestor(ctx, newSHA, cur))
	if landed {
		completed, superseded, err := s.completeIntent(ctx, id, pr, newSHA)
		switch {
		case err != nil:
			slog.ErrorContext(ctx, "complete native merge; it stays pending and is retried", "pr", pr, "intent", id, "err", err)
			return
		case completed:
			slog.Info("completed an interrupted native merge", "pr", pr, "sha", newSHA)
			s.Events.Publish(Event{Type: "pr", PR: pr})
			return
		case !superseded:
			return
		}
	}
	// Claimed but not landed, or superseded: the claiming request no longer holds the
	// lock, so the claim is orphaned.
	s.releaseIntent(ctx, id)
}
