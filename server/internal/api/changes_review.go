package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

func reviewRef(changeID string) string { return "refs/unbottle/review/" + changeID }

type changeReview struct {
	PR         int64
	State      string
	Draft      bool
	AuthorID   int64
	HeadSHA    string
	ChangeID   string
	ChangeHead string
	Saves      int64
}

func scanChangeReview(row *sql.Row) (changeReview, bool, error) {
	var r changeReview
	err := row.Scan(&r.PR, &r.State, &r.Draft, &r.AuthorID, &r.HeadSHA, &r.ChangeID, &r.ChangeHead, &r.Saves)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

const changeReviewCols = `id, state, draft, author_id, head_sha, change_id, change_head, change_saves`

func loadChangeReview(ctx context.Context, q execer, changeID string) (changeReview, bool, error) {
	return scanChangeReview(q.QueryRowContext(ctx, `SELECT `+changeReviewCols+` FROM prs WHERE change_id=?`, changeID))
}

func reviewOfPR(ctx context.Context, q execer, prID int64) (changeReview, bool, error) {
	return scanChangeReview(q.QueryRowContext(ctx, `SELECT `+changeReviewCols+` FROM prs WHERE id=? AND change_id IS NOT NULL`, prID))
}

type changeReviewOut struct {
	PR         int64       `json:"pr"`
	State      string      `json:"state"`
	Revision   *RevisionID `json:"revision"`
	ChangeHead string      `json:"changeHead"`
	Moved      bool        `json:"moved"`
	NewerSaves int64       `json:"newerSaves"`
}

func describeReview(r changeReview, ch changeRow) *changeReviewOut {
	return &changeReviewOut{PR: r.PR, State: r.State, Revision: gitRevision(r.HeadSHA), ChangeHead: r.ChangeHead,
		Moved: ch.Head != r.ChangeHead, NewerSaves: max(ch.Saves-r.Saves, 0)}
}

func errChangeReview(format string, a ...any) error {
	return errReason(409, "change_review", nil, format, a...)
}

func (s *Server) refuseForChangeReview(ctx context.Context, p PR, what string) error {
	r, found, err := reviewOfPR(ctx, s.DB, p.ID)
	if err != nil || !found {
		return err
	}
	return errChangeReview("PR %d reviews change %s: %s", p.ID, r.ChangeID, what)
}

type reviewRequestOut struct {
	Change   changeOut   `json:"change"`
	PR       int64       `json:"pr"`
	Revision *RevisionID `json:"revision"`
	Created  bool        `json:"created"`
	Updated  bool        `json:"updated"`
}

func (s *Server) requestChangeReview(w http.ResponseWriter, r *http.Request) error {
	c, st, ch, err := s.openChange(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		ExpectedHead string `json:"expectedHead"`
	}
	if err := changeDecode(w, r, 4<<10, &in); err != nil {
		return err
	}
	out, status, err := s.requestReviewFor(r.Context(), c, st, ch, in.ExpectedHead)
	if err != nil {
		return err
	}
	return writeJSON(w, status, out)
}

func (s *Server) requestReviewFor(ctx context.Context, c changeCtx, st *changes.Store, ch changeRow, expected string) (reviewRequestOut, int, error) {
	switch {
	case ch.Owner != c.uid:
		return reviewRequestOut{}, 0, errNotOwner(ch)
	case ch.State != "open":
		return reviewRequestOut{}, 0, errChangeClosed(ch)
	case ch.Landing != "":
		return reviewRequestOut{}, 0, s.errLanding(c, ch)
	case expected == "":
		return reviewRequestOut{}, 0, errReason(400, "expected_head_required", nil, "give expectedHead: the head of %s you mean to put up for review", ch.ID)
	case ch.Head != expected:
		return reviewRequestOut{}, 0, errStaleHead(ch, expected)
	}
	prev, found, err := loadChangeReview(ctx, s.DB, ch.ID)
	if err != nil {
		return reviewRequestOut{}, 0, err
	}
	if found && prev.State == "open" && prev.ChangeHead == ch.Head && prev.HeadSHA != "" {
		return reviewRequestOut{Change: changeView(ctx, s.DB, c.repo, c.uid, ch), PR: prev.PR, Revision: gitRevision(prev.HeadSHA)}, http.StatusOK, nil
	}
	commit, err := s.captureReview(ctx, st, ch)
	if err != nil {
		return reviewRequestOut{}, 0, err
	}
	if err := s.changeStage(ctx, "review-copied"); err != nil {
		return reviewRequestOut{}, 0, err
	}
	res, err := s.recordReview(ctx, c, st, ch, commit)
	if err != nil {
		return reviewRequestOut{}, 0, err
	}
	if res.Created || res.Updated {
		s.ensurePRStats(ctx, res.PR)
		s.publishChanges(c.repo)
		s.Events.Publish(Event{Type: "pr", PR: res.PR})
	}
	cur, err := loadChange(ctx, s.DB, c.repo, ch.ID)
	if err != nil {
		return reviewRequestOut{}, 0, err
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	return reviewRequestOut{Change: changeView(ctx, s.DB, c.repo, c.uid, cur), PR: res.PR, Revision: gitRevision(res.Head), Created: res.Created, Updated: res.Updated}, status, nil
}

func reviewMessage(ch changeRow) string {
	return landMessage(ch) + "Unbottle-Review: " + newLabID("rv_") + "\n"
}

func (s *Server) captureReview(ctx context.Context, st *changes.Store, ch changeRow) (string, error) {
	headTree, err := st.TreeOf(ctx, ch.Head)
	if err != nil {
		return "", err
	}
	baseTree, err := st.TreeOf(ctx, ch.Base)
	if err != nil {
		return "", err
	}
	if headTree == baseTree {
		return "", errReason(409, "nothing_to_review", nil, "%s changes nothing yet; save something before asking for a review", ch.ID)
	}
	when := time.Now()
	owner := s.personSignature(ctx, ch.Owner, when)
	commit, err := st.Write("commit", changes.CommitObject(headTree, []string{ch.Base}, owner, owner, reviewMessage(ch)))
	if err != nil {
		return "", err
	}
	if _, err := st.CopyToMain(ctx, commit, baseTree); err != nil {
		return "", fmt.Errorf("copying the review's objects into the repository: %w", err)
	}
	return commit, nil
}

type captureResult struct {
	PR      int64
	Head    string
	Created bool
	Updated bool
}

func (s *Server) recordReview(ctx context.Context, c changeCtx, st *changes.Store, ch changeRow, commit string) (captureResult, error) {
	ctx, err := s.reverifyWriter(ctx)
	if err != nil {
		return captureResult{}, err
	}
	m, err := s.mirror(c.repo)
	if err != nil {
		return captureResult{}, err
	}
	unlock := s.refLock.lock(c.repo.ID)
	defer unlock()
	tip, err := st.Tip(ctx, ch.Target)
	if errors.Is(err, changes.ErrNotFound) {
		tip, err = "", nil
	}
	if err != nil {
		return captureResult{}, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return captureResult{}, err
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, c.repo, permWrite); err != nil {
		return captureResult{}, withReason(err)
	}
	cur, err := loadChange(ctx, tx, c.repo, ch.ID)
	if err != nil {
		return captureResult{}, err
	}
	switch {
	case cur.State != "open":
		return captureResult{}, errChangeClosed(cur)
	case cur.Landing != "":
		return captureResult{}, s.errLanding(c, cur)
	case cur.Owner != c.uid:
		return captureResult{}, errNotOwner(cur)
	case cur.Head != ch.Head:
		return captureResult{}, errStaleHead(cur, ch.Head)
	}
	prev, found, err := loadChangeReview(ctx, tx, ch.ID)
	if err != nil {
		return captureResult{}, err
	}
	if found && prev.State == "open" && prev.ChangeHead == cur.Head && prev.HeadSHA != "" {
		return captureResult{PR: prev.PR, Head: prev.HeadSHA}, nil
	}
	pr := prev.PR
	if found {
		if err := execOne(ctx, tx, `UPDATE prs SET state='open', title=?, body=?, base_ref=?, head_ref=?, head_sha=?, base_sha=?, merge_base=?, change_head=?, change_saves=?,
			updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`,
			cur.Title, cur.Description, cur.Target, reviewRef(cur.ID), commit, tip, cur.Base, cur.Head, cur.Saves, pr); err != nil {
			return captureResult{}, err
		}
	} else {
		meta, _ := json.Marshal(gh.Meta{Reviewers: []string{}, TeamReviewers: []string{}, Assignees: []string{}, Labels: []gh.Label{}, BaseRef: cur.Target})
		res, err := tx.ExecContext(ctx, `INSERT INTO prs(repo_id, title, body, author, author_id, base_ref, head_ref, head_sha, base_sha, merge_base, meta, sync_key, change_id, change_head, change_saves)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.repo.ID, cur.Title, cur.Description, userOf(ctx), c.uid, cur.Target, reviewRef(cur.ID), commit, tip, cur.Base,
			string(meta), newSyncKey(), cur.ID, cur.Head, cur.Saves)
		if err != nil {
			return captureResult{}, err
		}
		pr, _ = res.LastInsertId()
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO revisions(pr_id, head_sha, base_sha) VALUES(?,?,?)`, pr, commit, cur.Base); err != nil {
		return captureResult{}, err
	}
	s.auditTx(ctx, tx, "change.review_requested", changeAuditTarget(c.repo), map[string]any{"change": cur.ID, "pr": pr, "revision": commit, "changeHead": cur.Head})
	if err := s.changeStage(ctx, "review-record"); err != nil {
		return captureResult{}, err
	}
	old, err := m.RefValue(ctx, reviewRef(cur.ID))
	if err != nil {
		return captureResult{}, err
	}
	if err := m.UpdateRefs(ctx, []gitx.RefUpdate{{Ref: reviewRef(cur.ID), Old: old, New: commit}}); err != nil {
		return captureResult{}, err
	}
	if err := tx.Commit(); err != nil {
		if rerr := m.UpdateRefs(context.WithoutCancel(ctx), []gitx.RefUpdate{{Ref: reviewRef(cur.ID), Old: commit, New: old}}); rerr != nil {
			slog.ErrorContext(ctx, "restoring a review ref after a failed review request", "change", cur.ID, "err", rerr)
		}
		return captureResult{}, err
	}
	for _, sha := range []string{commit, cur.Base} {
		if err := m.Pin(ctx, pr, sha); err != nil {
			slog.ErrorContext(ctx, "pinning a review revision", "pr", pr, "sha", sha, "err", err)
		}
	}
	return captureResult{PR: pr, Head: commit, Created: !found, Updated: found}, nil
}

func (s *Server) dropReviewRef(ctx context.Context, repo Repo, changeID string) {
	m, err := s.mirror(repo)
	if err != nil {
		slog.ErrorContext(ctx, "removing a review ref", "change", changeID, "err", err)
		return
	}
	ref := reviewRef(changeID)
	old, err := m.RefValue(ctx, ref)
	if err != nil || old == gitx.NullOID {
		return
	}
	if err := m.UpdateRefs(ctx, []gitx.RefUpdate{{Ref: ref, Old: old, New: gitx.NullOID}}); err != nil {
		slog.ErrorContext(ctx, "removing a review ref", "change", changeID, "err", err)
	}
}

func (s *Server) endReview(ctx context.Context, tx *sql.Tx, changeID, state, mergedSHA string) (int64, error) {
	var pr int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM prs WHERE change_id=? AND state='open'`, changeID).Scan(&pr)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE prs SET state=?, merged_sha=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, state, mergedSHA, pr); err != nil {
		return 0, err
	}
	return pr, nil
}

func (s *Server) refuseCloseWhileLanding(ctx context.Context, tx *sql.Tx, repo Repo, r changeReview) error {
	var landing, target string
	err := tx.QueryRowContext(ctx, `SELECT landing, target FROM changes WHERE id=? AND state='open'`, r.ChangeID).Scan(&landing, &target)
	if errors.Is(err, sql.ErrNoRows) || err == nil && landing == "" {
		return nil
	}
	if err != nil {
		return err
	}
	eng := s.changes.Load()
	if !eng.landingNow(repo, target, r.ChangeID) {
		s.nudgeLands(eng, repo, target)
	}
	return errReason(409, "landing", map[string]any{"retryAfter": landRetryAfterSeconds},
		"change %s of PR %d is being landed; its review can't be closed until the land is settled", r.ChangeID, r.PR)
}

func errReviewOutdated(r changeReview, ch changeRow) error {
	return errReason(409, "review_outdated", map[string]any{"pr": r.PR, "revision": gitRevision(r.HeadSHA), "newerSaves": max(ch.Saves-r.Saves, 0)},
		"%s was saved or synced after the revision PR %d shows; update the review, then land", ch.ID, r.PR)
}

type reviewExpectation struct {
	PR   int64
	Head string
}

func reviewMatches(ctx context.Context, st *changes.Store, r changeReview, ch changeRow) (bool, error) {
	if r.HeadSHA == "" {
		return false, nil
	}
	parent, err := st.FirstParent(ctx, r.HeadSHA)
	if err != nil || parent != ch.Base {
		return false, err
	}
	reviewed, err := st.TreeOf(ctx, r.HeadSHA)
	if err != nil {
		return false, err
	}
	current, err := st.TreeOf(ctx, ch.Head)
	if err != nil {
		return false, err
	}
	return reviewed == current, nil
}

func (s *Server) landGate(ctx context.Context, q execer, st *changes.Store, repo Repo, ch changeRow, rules []protection, expect *reviewExpectation) (*changeReview, error) {
	r, found, err := loadChangeReview(ctx, q, ch.ID)
	if err != nil {
		return nil, err
	}
	if expect != nil && (!found || r.State != "open" || r.PR != expect.PR || r.HeadSHA != expect.Head) {
		return nil, errReason(409, "review_changed", map[string]any{"pr": expect.PR, "expected": expect.Head, "actual": r.HeadSHA, "state": r.State},
			"PR %d is no longer open at the revision you saw; reload it", expect.PR)
	}
	if !found || r.State != "open" {
		if b, rule := landBlocker(rules, ch.Target); b != "" {
			return nil, errReason(409, "protected_branch", map[string]any{"rule": rule.Pattern},
				"%s is protected (%s): it needs a reviewed pull request; request a review of %s first", ch.Target, rule.Pattern, ch.ID)
		}
		return nil, landRequiredChecks(ctx, q, repo, ch, rules, nil, false)
	}
	matches, err := reviewMatches(ctx, st, r, ch)
	if err != nil {
		return nil, err
	}
	if !matches {
		return nil, errReviewOutdated(r, ch)
	}
	blockers, err := s.reviewBlockers(ctx, q, repo, r, rules, ch.Target)
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		extra := map[string]any{"pr": r.PR, "blockers": blockers}
		if list, unmet, err := changeRequiredChecks(ctx, q, repo, ch, rules, &r, true); err != nil {
			return nil, err
		} else if list != nil {
			extra["requiredChecks"] = list
			if len(unmet) > 0 {
				extra["blockers"] = append(blockers, requiredChecksSentence(list))
			}
		}
		return nil, errReason(409, "review_not_ready", extra, "PR %d can't land %s yet: %s", r.PR, ch.ID, blockers[0])
	}
	if err := landRequiredChecks(ctx, q, repo, ch, rules, &r, true); err != nil {
		return nil, err
	}
	return &r, nil
}

func changeRequiredChecks(ctx context.Context, q execer, repo Repo, ch changeRow, rules []protection, r *changeReview, matches bool) ([]requiredCheck, []requiredCheck, error) {
	rule := matchProtection(rules, ch.Target)
	if rule == nil || len(rule.RequiredChecks) == 0 {
		return nil, nil, nil
	}
	list, err := requiredChecksOn(ctx, q, repo.ID, rule.RequiredChecks, changeCheckContent(ch, r, matches))
	if err != nil {
		return nil, nil, err
	}
	return list, unmetChecks(list), nil
}

func landRequiredChecks(ctx context.Context, q execer, repo Repo, ch changeRow, rules []protection, r *changeReview, matches bool) error {
	list, unmet, err := changeRequiredChecks(ctx, q, repo, ch, rules, r, matches)
	if err != nil || len(unmet) == 0 {
		return err
	}
	rule := matchProtection(rules, ch.Target)
	return errReason(409, "checks_required", map[string]any{"rule": rule.Pattern, "commit": ch.Head, "requiredChecks": list},
		"%s is protected (%s): %s", ch.Target, rule.Pattern, requiredChecksSentence(list))
}

func changeCheckContent(ch changeRow, r *changeReview, matches bool) []string {
	if r != nil && matches {
		return []string{ch.Head, r.HeadSHA}
	}
	return []string{ch.Head}
}

func (s *Server) openReview(ctx context.Context, q execer, st *changes.Store, ch changeRow) (*changeReview, bool, error) {
	r, found, err := loadChangeReview(ctx, q, ch.ID)
	if err != nil || !found || r.State != "open" {
		return nil, false, err
	}
	matches, err := reviewMatches(ctx, st, r, ch)
	if err != nil {
		return nil, false, err
	}
	return &r, matches, nil
}

func (s *Server) applyCheckBlockers(ctx context.Context, st *changes.Store, repo Repo, ch changeRow, rules []protection, out *changeStatus) error {
	r, matches, err := s.openReview(ctx, s.DB, st, ch)
	if err != nil {
		return err
	}
	list, unmet, err := changeRequiredChecks(ctx, s.DB, repo, ch, rules, r, matches)
	if err != nil || list == nil {
		return err
	}
	out.RequiredChecks = list
	if len(unmet) > 0 {
		out.Blockers = append(out.Blockers, "checks_required")
	}
	out.Landable = len(out.Blockers) == 0
	return nil
}

func (s *Server) reviewBlockers(ctx context.Context, q execer, repo Repo, r changeReview, rules []protection, target string) ([]string, error) {
	blockers := []string{}
	if r.Draft {
		blockers = append(blockers, "draft PR")
	}
	rule := matchProtection(rules, target)
	if rule == nil {
		return blockers, nil
	}
	approvals, requested, unresolved, err := s.reviewGate(ctx, q, PR{ID: r.PR, AuthorID: r.AuthorID}, repo, r.HeadSHA)
	if err != nil {
		return nil, err
	}
	if approvals < rule.RequiredApprovals {
		blockers = append(blockers, fmt.Sprintf("needs %d approval(s) at the current head from someone other than the author (has %d)", rule.RequiredApprovals, approvals))
	}
	if rule.BlockOnChangesRequested && requested > 0 {
		blockers = append(blockers, fmt.Sprintf("%d reviewer(s) requested changes", requested))
	}
	if rule.RequireResolvedThreads && unresolved > 0 {
		blockers = append(blockers, fmt.Sprintf("%d unresolved thread(s)", unresolved))
	}
	return blockers, nil
}

type prChangeOut struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	Target     string `json:"target"`
	ChangeHead string `json:"changeHead"`
	Moved      bool   `json:"moved"`
	NewerSaves int64  `json:"newerSaves"`
}

func (s *Server) prChange(ctx context.Context, p PR, repo Repo) (*prChangeOut, error) {
	r, found, err := reviewOfPR(ctx, s.DB, p.ID)
	if err != nil || !found {
		return nil, err
	}
	ch, err := loadChange(ctx, s.DB, repo, r.ChangeID)
	if err != nil {
		return nil, err
	}
	d := describeReview(r, ch)
	return &prChangeOut{ID: ch.ID, State: ch.State, Target: ch.Target, ChangeHead: r.ChangeHead, Moved: d.Moved, NewerSaves: d.NewerSaves}, nil
}

func (s *Server) landReviewedPR(w http.ResponseWriter, r *http.Request, p PR, repo Repo, rev changeReview, in mergeIn) error {
	return landBusy(s.landReviewedPRAt(w, r, p, repo, rev, in))
}

func (s *Server) matchesReviewedMerge(ctx context.Context, ch changeRow, review *reviewExpectation) (bool, error) {
	if review == nil || ch.State != "landed" || ch.LandedCommit == "" {
		return false, nil
	}
	var merged string
	err := s.DB.QueryRowContext(ctx, `SELECT merged_sha FROM prs WHERE id=? AND state='merged' AND head_sha=?`, review.PR, review.Head).Scan(&merged)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return merged == ch.LandedCommit, nil
}

func (s *Server) replayReviewedLand(w http.ResponseWriter, r *http.Request, p PR, repo Repo, rev changeReview, in mergeIn) (bool, error) {
	if p.State != "merged" || in.ExpectedHeadSHA == "" || in.ExpectedHeadSHA != p.HeadSHA {
		return false, nil
	}
	ctx := r.Context()
	var merged string
	if err := s.DB.QueryRowContext(ctx, `SELECT merged_sha FROM prs WHERE id=? AND state='merged' AND head_sha=?`, p.ID, p.HeadSHA).Scan(&merged); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	ch, err := loadChange(ctx, s.DB, repo, rev.ChangeID)
	if err != nil {
		return false, err
	}
	if ch.State != "landed" || merged == "" || ch.LandedCommit != merged {
		return false, nil
	}
	return true, ok(w, map[string]any{"sha": merged, "change": changeView(ctx, s.DB, repo, userIDOf(ctx), ch), "replayed": true})
}

func (s *Server) landReviewedPRAt(w http.ResponseWriter, r *http.Request, p PR, repo Repo, rev changeReview, in mergeIn) error {
	ctx := r.Context()
	if p.State != "open" {
		if done, err := s.replayReviewedLand(w, r, p, repo, rev, in); done || err != nil {
			return err
		}
		return errReason(409, "review_changed", map[string]any{"pr": p.ID, "state": p.State}, "PR %d is %s", p.ID, p.State)
	}
	if in.ExpectedHeadSHA != "" && in.ExpectedHeadSHA != p.HeadSHA {
		return errReason(409, "head_changed", map[string]any{"expected": in.ExpectedHeadSHA, "actual": p.HeadSHA}, "the PR head moved to %.12s; review it before landing", p.HeadSHA)
	}
	if in.Method != "" && in.Method != "land" && in.Method != "squash" {
		return errChangeReview("PR %d reviews change %s, which lands through the change queue as one commit on the target's tip; method %q doesn't apply (use land)", p.ID, rev.ChangeID, in.Method)
	}
	eng := s.changes.Load()
	if eng == nil {
		return errChangesDisabled()
	}
	level, err := s.permission(ctx, repo)
	if err != nil {
		return withReason(err)
	}
	if level < permWrite {
		return errReason(403, "forbidden", nil, "you need write access to %s", repo.Name)
	}
	c := changeCtx{repo: repo, perm: level, uid: userIDOf(ctx), eng: eng}
	ch, err := loadChange(ctx, s.DB, repo, rev.ChangeID)
	if err != nil {
		return err
	}
	if ch.State != "open" {
		if ch.State == "landed" && in.ExpectedHeadSHA != "" {
			matched, merr := s.matchesReviewedMerge(ctx, ch, &reviewExpectation{PR: p.ID, Head: in.ExpectedHeadSHA})
			if merr != nil {
				return merr
			}
			if matched {
				return ok(w, map[string]any{"sha": ch.LandedCommit, "change": changeView(ctx, s.DB, repo, userIDOf(ctx), ch), "replayed": true})
			}
		}
		return errChangeClosed(ch)
	}
	st, err := s.changeStore(ctx, eng, repo, false)
	if err == nil && st == nil {
		err = errChangeNotFound(ch.ID)
	}
	if err != nil {
		return err
	}
	res := s.runLand(ctx, c, st, ch, ch.Head, &reviewExpectation{PR: p.ID, Head: p.HeadSHA})
	switch {
	case res.err != nil:
		return res.err
	case res.moved != "":
		return writeLandMoved(w, "sha", res.moved)
	}
	body := map[string]any{"sha": res.out.LandedCommit, "change": res.out}
	if res.replayed {
		body["replayed"] = true
	}
	return ok(w, body)
}

func (s *Server) applyReviewBlockers(ctx context.Context, st *changes.Store, repo Repo, ch changeRow, rules []protection, out *changeStatus) error {
	r, found, err := loadChangeReview(ctx, s.DB, ch.ID)
	if err != nil || !found || r.State != "open" {
		return err
	}
	kept := out.Blockers[:0]
	for _, b := range out.Blockers {
		if b != "protected_branch" {
			kept = append(kept, b)
		}
	}
	out.Blockers = kept
	if _, err := s.landGate(ctx, s.DB, st, repo, ch, rules, nil); err != nil {
		switch {
		case hasReason(err, "review_outdated"):
			out.Blockers = append(out.Blockers, "review_outdated")
		case hasReason(err, "review_not_ready"):
			out.Blockers = append(out.Blockers, "review_not_ready")
		case hasReason(err, "checks_required"):
		default:
			return err
		}
	}
	out.Landable = len(out.Blockers) == 0
	return nil
}

func (s *Server) changeReviewStatus(ctx context.Context, p PR, repo Repo, ns *nativeStatus) error {
	r, found, err := reviewOfPR(ctx, s.DB, p.ID)
	if err != nil || !found {
		return err
	}
	block := func(f string, a ...any) { ns.Blockers = append(ns.Blockers, fmt.Sprintf(f, a...)) }
	if len(ns.Methods) > 0 {
		ns.Methods = []string{"land"}
	}
	ns.FastForward = false
	ch, err := loadChange(ctx, s.DB, repo, r.ChangeID)
	if err != nil {
		return err
	}
	eng := s.changes.Load()
	switch {
	case ch.State != "open":
		block("change %s is %s", ch.ID, ch.State)
	case eng == nil:
		block("changes are turned off on this server")
	default:
		st, err := s.changeStore(ctx, eng, repo, false)
		if err == nil && st == nil {
			err = errChangeNotFound(ch.ID)
		}
		if err != nil {
			return err
		}
		matches, err := reviewMatches(ctx, st, r, ch)
		if err != nil {
			return err
		}
		if !matches {
			block("change %s has %d newer save(s) or sync(s) than this revision; update the review", ch.ID, max(ch.Saves-r.Saves, 0))
		}
		if err := ns.applyRequiredChecks(ctx, s.DB, repo, changeCheckContent(ch, &r, matches)); err != nil {
			return err
		}
	}
	ns.CanMerge = len(ns.Blockers) == 0 && len(ns.Methods) > 0
	return nil
}

func (s *Server) refreshReviewTarget(ctx context.Context, m *gitx.Mirror, p PR) (bool, error) {
	tip, err := m.RefValue(ctx, "refs/heads/"+p.BaseRef)
	if err != nil {
		return false, err
	}
	if tip == gitx.NullOID {
		tip = ""
	}
	if tip == p.BaseSHA {
		return false, nil
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE prs SET base_sha=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND change_id IS NOT NULL AND base_sha=?`, tip, p.ID, p.BaseSHA)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return true, nil
}

func (s *Server) settleReviewRefs(ctx context.Context) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT repo_id FROM change_stores`)
	if err != nil {
		slog.ErrorContext(ctx, "listing repositories with changes", "err", err)
		return
	}
	var repos []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		repos = append(repos, id)
	}
	rows.Close()
	for _, id := range repos {
		repo, err := s.loadRepo(ctx, "id=?", id)
		if err != nil {
			continue
		}
		s.settleRepoReviewRefs(ctx, repo)
	}
}

func (s *Server) settleRepoReviewRefs(ctx context.Context, repo Repo) {
	m, err := s.mirror(repo)
	if err != nil {
		return
	}
	unlock := s.refLock.lock(repo.ID)
	defer unlock()
	refs, err := m.Refs(ctx, "refs/unbottle/review/", 0)
	if err != nil {
		slog.ErrorContext(ctx, "listing review refs", "repo", repo.ID, "err", err)
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT change_id, head_sha FROM prs WHERE repo_id=? AND change_id IS NOT NULL AND state='open' AND head_sha<>''`, repo.ID)
	if err != nil {
		slog.ErrorContext(ctx, "listing open reviews", "repo", repo.ID, "err", err)
		return
	}
	want := map[string]string{}
	for rows.Next() {
		var change, head string
		if err := rows.Scan(&change, &head); err != nil {
			rows.Close()
			slog.ErrorContext(ctx, "listing open reviews", "repo", repo.ID, "err", err)
			return
		}
		want[reviewRef(change)] = head
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		slog.ErrorContext(ctx, "listing open reviews", "repo", repo.ID, "err", err)
		return
	}
	rows.Close()
	have := map[string]string{}
	for _, ref := range refs {
		have[ref.Name] = ref.Object
	}
	var updates []gitx.RefUpdate
	for name, old := range have {
		head, open := want[name]
		if !open {
			head = gitx.NullOID
		}
		if head != old {
			updates = append(updates, gitx.RefUpdate{Ref: name, Old: old, New: head})
		}
	}
	for name, head := range want {
		if _, ok := have[name]; !ok {
			updates = append(updates, gitx.RefUpdate{Ref: name, Old: gitx.NullOID, New: head})
		}
	}
	for _, u := range updates {
		if err := m.UpdateRefs(ctx, []gitx.RefUpdate{u}); err != nil {
			slog.ErrorContext(ctx, "settling a review ref", "ref", u.Ref, "err", err)
		}
	}
}

func (s *Server) reviewedHead(ctx context.Context, tx *sql.Tx, p PR, seen string) (string, error) {
	var head string
	var change sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT head_sha, change_id FROM prs WHERE id=?`, p.ID).Scan(&head, &change); err != nil {
		return "", err
	}
	switch {
	case seen == "" && !change.Valid:
		return p.HeadSHA, nil
	case seen == "" && change.Valid:
		return "", errReason(400, "head_required", nil, "PR %d reviews change %s: give the revision you reviewed (headSha over REST, head in MCP)", p.ID, change.String)
	case seen != "" && seen != head:
		return "", errReason(409, "head_changed", map[string]any{"expected": seen, "actual": head}, "PR %d moved to %.12s since the revision you reviewed; review it again", p.ID, head)
	}
	return head, nil
}
