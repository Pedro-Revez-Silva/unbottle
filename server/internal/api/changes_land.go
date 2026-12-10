package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

type branchRefresh struct {
	dirty bool
}

func (s *Server) landChange(w http.ResponseWriter, r *http.Request) error {
	return landBusy(s.landChangeAt(w, r))
}

func (s *Server) landChangeAt(w http.ResponseWriter, r *http.Request) error {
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
	ctx := r.Context()
	switch {
	case ch.State == "landed" && ch.Head == in.ExpectedHead:
		return ok(w, map[string]any{"change": changeView(ctx, s.DB, c.repo, c.uid, ch), "commit": ch.LandedCommit, "replayed": true})
	case ch.State != "open":
		return errChangeClosed(ch)
	case ch.Head != in.ExpectedHead:
		return errStaleHead(ch, in.ExpectedHead)
	}
	res := s.runLand(ctx, c, st, ch, in.ExpectedHead, nil)
	switch {
	case res.err != nil:
		return res.err
	case res.moved != "":
		return writeLandMoved(w, "commit", res.moved)
	}
	return ok(w, map[string]any{"change": res.out, "commit": res.out.LandedCommit, "replayed": res.replayed})
}

func landMessage(ch changeRow) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(ch.Title))
	if d := strings.TrimSpace(ch.Description); d != "" {
		b.WriteString("\n\n")
		b.WriteString(d)
	}
	b.WriteString("\n\nUnbottle-Change: ")
	b.WriteString(ch.ID)
	b.WriteString("\n")
	return b.String()
}

type landOutcome int

const (
	landMoved landOutcome = iota
	landStale
	landRefused
	landUnknown
)

type landFinish struct {
	outcome landOutcome
	out     changeOut
	err     error
}

func (s *Server) reverifyForLand(ctx context.Context) (context.Context, error) {
	ctx, err := s.reverifyWriter(ctx)
	if err != nil && s.dbBusy(ctx) {
		return ctx, errLandBusy()
	}
	return ctx, landBusy(err)
}

func (s *Server) landCaller(ctx context.Context, repo Repo) (context.Context, error) {
	ctx, err := s.reverifyForLand(ctx)
	if err != nil {
		return ctx, err
	}
	p, err := s.permission(ctx, repo)
	switch {
	case errors.Is(err, errNoAccess) || err == nil && p < permRead:
		err = errReason(404, "repo_not_found", nil, "repo not found")
	case err != nil:
	case p < permWrite:
		err = errReason(403, "forbidden", nil, "you need write access to %s", repo.Name)
	default:
		return ctx, nil
	}
	if s.dbBusy(ctx) {
		return ctx, errLandBusy()
	}
	return ctx, landBusy(err)
}

func (s *Server) landOne(ctx context.Context, job *landJob) landResult {
	c, st := job.c, job.store
	for attempt := 0; attempt < changeLandAttempts; attempt++ {
		ctx, err := s.landCaller(ctx, c.repo)
		if err != nil {
			return landResult{err: err}
		}
		ch, err := loadChange(ctx, s.DB, c.repo, job.changeID)
		if err != nil {
			return landResult{err: landBusy(err)}
		}
		switch {
		case ch.State == "landed" && job.review != nil:
			matched, merr := s.matchesReviewedMerge(ctx, ch, job.review)
			if merr != nil {
				return landResult{err: landBusy(merr)}
			}
			if matched {
				return landResult{out: changeView(ctx, s.DB, c.repo, c.uid, ch), replayed: true}
			}
			return landResult{err: errReason(409, "review_changed", map[string]any{"pr": job.review.PR}, "PR %d no longer matches the landed revision", job.review.PR)}
		case ch.State == "landed" && ch.Head == job.expected:
			return landResult{out: changeView(ctx, s.DB, c.repo, c.uid, ch), replayed: true}
		case ch.State != "open":
			return landResult{err: errChangeClosed(ch)}
		case ch.Head != job.expected:
			return landResult{err: errStaleHead(ch, job.expected)}
		case ch.Landing != "":
			return landResult{err: errLandSettling(ch.ID), settle: true}
		}
		rules, err := loadProtections(ctx, s.DB, c.repo)
		if err != nil {
			return landResult{err: landBusy(err)}
		}
		review, err := s.landGate(ctx, s.DB, st, c.repo, ch, rules, job.review)
		if err != nil {
			return landResult{err: landBusy(err)}
		}
		commit, tip, err := s.prepareLand(ctx, st, c, ch)
		if err != nil {
			return landResult{err: landBusy(err)}
		}
		if err := s.changeStage(ctx, "land-copied"); err != nil {
			return landResult{err: err}
		}
		res, err := s.DB.ExecContext(ctx, `UPDATE changes SET landing=?, landing_by=? WHERE id=? AND state='open' AND head=? AND landing=''`, commit, c.uid, ch.ID, job.expected)
		if err != nil {
			return landResult{err: landBusy(err)}
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		fin := s.finishLand(ctx, st, c, ch, review, job.review, commit, tip)
		switch fin.outcome {
		case landMoved:
			if fin.err != nil {
				return s.recordOwnMove(ctx, job, ch, review, commit, fin.err)
			}
			pr := int64(0)
			if review != nil {
				pr = review.PR
			}
			s.afterLand(c.eng, c.repo, ch.Target, pr)
			return landResult{out: fin.out}
		case landStale:
			if err := s.clearLanding(ctx, ch.ID, commit); err != nil {
				return landResult{err: landBusy(err), settle: true}
			}
			continue
		case landRefused:
			if hasReason(fin.err, "busy") {
				return landResult{err: fin.err, settle: true}
			}
			if err := s.clearLanding(ctx, ch.ID, commit); err != nil {
				return landResult{err: fin.err, settle: true}
			}
			return landResult{err: fin.err}
		default:
			slog.ErrorContext(ctx, "change land outcome unknown; the land queue settles it from the branch", "change", ch.ID, "commit", commit, "err", fin.err)
			return landResult{err: errLandUnknown(ch.ID), settle: true}
		}
	}
	return landResult{err: errReason(409, "target_moving", nil, "the target branch kept moving during %d attempts; try again", changeLandAttempts)}
}

func errNothingToLand(ch changeRow) error {
	return errReason(409, "nothing_to_land", nil, "landing %s would not change %s", ch.ID, ch.Target)
}

func (s *Server) prepareLand(ctx context.Context, st *changes.Store, c changeCtx, ch changeRow) (string, string, error) {
	tip, err := st.Tip(ctx, ch.Target)
	if errors.Is(err, changes.ErrNotFound) {
		return "", "", errReason(409, "target_not_found", nil, "branch %s doesn't exist", ch.Target)
	}
	if err != nil {
		return "", "", err
	}
	tipTree, err := st.TreeOf(ctx, tip)
	if err != nil {
		return "", "", err
	}
	var tree string
	if tip == ch.Base {
		if tree, err = st.TreeOf(ctx, ch.Head); err != nil {
			return "", "", err
		}
	} else {
		res, err := st.Merge(ctx, ch.Base, tip, ch.Head, changeMaxConflicts)
		if err != nil {
			return "", "", err
		}
		if !res.Clean {
			return "", "", errReason(409, "conflict", map[string]any{"conflicts": res.Conflicts, "conflictsTruncated": res.Truncated, "tip": tip},
				"%d path(s) conflict with %s; sync the change first", len(res.Conflicts), ch.Target)
		}
		tree = res.Tree
	}
	if tree == tipTree {
		return "", "", errNothingToLand(ch)
	}
	when := time.Now()
	author := s.personSignature(ctx, ch.Owner, when)
	committer := s.personSignature(ctx, c.uid, when)
	commit, err := st.Write("commit", changes.CommitObject(tree, []string{tip}, author, committer, landMessage(ch)))
	if err != nil {
		return "", "", err
	}
	if _, err := st.CopyToMain(ctx, commit, tipTree); err != nil {
		return "", "", fmt.Errorf("copying change objects into the repository: %w", err)
	}
	return commit, tip, nil
}

func (s *Server) recordOwnMove(ctx context.Context, job *landJob, ch changeRow, review *changeReview, commit string, cause error) landResult {
	eng := job.c.eng
	rev := job.review
	if rev == nil && review != nil {
		rev = &reviewExpectation{PR: review.PR, Head: review.HeadSHA}
	}
	eng.rememberMove(ch.ID, commit, ch.Head, rev)
	slog.ErrorContext(ctx, "recording a landed change failed", "change", ch.ID, "commit", commit, "err", cause)
	if db.IsBusy(cause) {
		s.scheduleBranchRefresh(eng, job.c.repo, ch.Target)
		return landResult{moved: commit, settle: true}
	}
	uid := job.c.uid
	r, err := s.settleLandIntent(ctx, eng, job.store, job.c.repo, ch.ID, &uid)
	if err != nil || r.out == nil {
		if err != nil {
			slog.WarnContext(ctx, "recording a landed change again failed; the land queue records it", "change", ch.ID, "err", err)
		}
		s.scheduleBranchRefresh(eng, job.c.repo, ch.Target)
		return landResult{moved: commit, settle: true}
	}
	s.afterLand(eng, job.c.repo, ch.Target, r.pr)
	return landResult{out: *r.out}
}

func (s *Server) finishLand(ctx context.Context, st *changes.Store, c changeCtx, ch changeRow, review *changeReview, expect *reviewExpectation, commit, tip string) landFinish {
	refused := func(err error) landFinish { return landFinish{outcome: landRefused, err: landBusy(err)} }
	ctx, err := s.reverifyForLand(ctx)
	if err != nil {
		return refused(err)
	}
	unlock := s.refLock.lock(c.repo.ID)
	defer unlock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return refused(err)
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, c.repo, permWrite); err != nil {
		return refused(withReason(err))
	}
	rules, err := loadProtections(ctx, tx, c.repo)
	if err != nil {
		return refused(err)
	}
	now, err := s.landGate(ctx, tx, st, c.repo, ch, rules, expect)
	if err != nil {
		return refused(err)
	}
	if (now == nil) != (review == nil) || now != nil && now.HeadSHA != review.HeadSHA {
		return refused(errReason(409, "review_changed", nil, "the review of %s changed while it was being landed; check it and land again", ch.ID))
	}
	cur, err := loadChange(ctx, tx, c.repo, ch.ID)
	if err != nil {
		return refused(err)
	}
	switch {
	case cur.State != "open":
		return refused(errChangeClosed(cur))
	case cur.Head != ch.Head || cur.Landing != commit:
		return refused(errStaleHead(cur, ch.Head))
	}
	if err := s.changeStage(ctx, "before-move"); err != nil {
		return refused(err)
	}
	if c.eng.stopped() {
		return refused(errLandStoppedBeforeMove())
	}
	err = st.MoveBranch(ctx, ch.Target, commit, tip)
	if err == nil {
		err = s.changeStage(ctx, "land-ack")
	}
	if err != nil {
		if errors.Is(err, changes.ErrStale) {
			return landFinish{outcome: landStale, err: err}
		}
		return landFinish{outcome: landUnknown, err: err}
	}
	afterMove := func(cause error) landFinish {
		tx.Rollback()
		return landFinish{outcome: landMoved, err: cause}
	}
	at := labNow()
	if _, err := tx.ExecContext(ctx, `UPDATE changes SET state='landed', landed_commit=?, landing='', landing_by=0, closed_at=?, updated_at=? WHERE id=?`, commit, at, at, ch.ID); err != nil {
		return afterMove(err)
	}
	if _, err := s.endReview(ctx, tx, ch.ID, "merged", commit); err != nil {
		return afterMove(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM change_paths WHERE change_id=?`, ch.ID); err != nil {
		return afterMove(err)
	}
	ref := "refs/heads/" + ch.Target
	s.auditTx(ctx, tx, "change.landed", changeAuditTarget(c.repo), map[string]any{"change": ch.ID, "target": ch.Target, "commit": commit, "parent": tip, "owner": ch.Owner})
	s.auditTx(ctx, tx, "repo.refs_updated", changeAuditTarget(c.repo), map[string]any{"source": "change", "refs": []map[string]string{{"ref": ref, "old": tip, "new": commit}}})
	landed := cur
	landed.State, landed.LandedCommit, landed.Landing, landed.ClosedAt, landed.UpdatedAt = "landed", commit, "", at, at
	out := changeView(ctx, tx, c.repo, c.uid, landed)
	if err := s.changeStage(ctx, "land-commit"); err != nil {
		return afterMove(err)
	}
	if err := tx.Commit(); err != nil {
		return afterMove(err)
	}
	if err := s.changeStage(ctx, "land-committed"); err != nil {
		slog.WarnContext(ctx, "land committed hook", "err", err)
	}
	if review != nil {
		s.dropReviewRef(ctx, c.repo, ch.ID)
	}
	return landFinish{outcome: landMoved, out: out}
}

func landedOn(ctx context.Context, m *gitx.Mirror, commit, tip string) (bool, error) {
	if tip == "" {
		return false, nil
	}
	if commit == tip {
		return true, nil
	}
	err := m.SafeCmd(ctx, nil, "merge-base", "--is-ancestor", commit, tip).Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	}
	return false, fmt.Errorf("checking whether %s is on the branch: %w", commit, err)
}

func (s *Server) clearLanding(ctx context.Context, id, commit string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE changes SET landing='', landing_by=0 WHERE id=? AND landing=?`, id, commit)
	if err != nil {
		slog.WarnContext(ctx, "clearing a change's landing intent; the land queue settles it", "change", id, "err", err)
	}
	return err
}

func (s *Server) systemAudit(ctx context.Context, tx *sql.Tx, repo Repo, action string, detail map[string]any) {
	audit.Record(ctx, tx, audit.Entry{TenantID: repo.TenantID, ActorKind: audit.KindSystem, Action: action, Target: changeAuditTarget(repo), Detail: detail})
}

func (s *Server) recoverLandings(ctx context.Context, eng *changeEngine) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT repo_id, target FROM changes WHERE landing<>'' AND state='open' ORDER BY repo_id, target`)
	if err != nil {
		return err
	}
	type branch struct {
		repo   int64
		target string
	}
	var list []branch
	for rows.Next() {
		var b branch
		if err := rows.Scan(&b.repo, &b.target); err != nil {
			rows.Close()
			return err
		}
		list = append(list, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, b := range list {
		repo, err := s.loadRepo(ctx, "id=?", b.repo)
		if err != nil {
			return err
		}
		s.settleNow(eng, repo, b.target)
	}
	if eng.stopped() {
		return nil
	}
	s.settleReviewRefs(ctx)
	return s.refreshAfterStart(ctx, eng)
}

func (s *Server) refreshAfterStart(ctx context.Context, eng *changeEngine) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT p.repo_id, p.base_ref FROM prs p JOIN change_stores c ON c.repo_id=p.repo_id WHERE p.state='open'
		UNION SELECT DISTINCT p.repo_id, p.head_ref FROM prs p JOIN change_stores c ON c.repo_id=p.repo_id WHERE p.state='open'`)
	if err != nil {
		return err
	}
	type branch struct {
		repo int64
		name string
	}
	var list []branch
	for rows.Next() {
		var b branch
		if err := rows.Scan(&b.repo, &b.name); err != nil {
			rows.Close()
			return err
		}
		list = append(list, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, b := range list {
		repo, err := s.loadRepo(ctx, "id=?", b.repo)
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(b.name, "refs/heads/")
		if !seen[landKey(repo, name)] {
			seen[landKey(repo, name)] = true
			s.scheduleBranchRefresh(eng, repo, name)
		}
	}
	return nil
}

func (s *Server) scheduleBranchRefresh(eng *changeEngine, repo Repo, branch string) {
	if eng == nil || eng.stopped() {
		return
	}
	key := landKey(repo, branch)
	eng.rmu.Lock()
	if st := eng.refreshing[key]; st != nil {
		st.dirty = true
		eng.rmu.Unlock()
		return
	}
	st := &branchRefresh{}
	eng.refreshing[key] = st
	eng.rmu.Unlock()
	go func() {
		ctx := auth.System(context.Background(), "refresh after a change landed")
		for {
			if err := s.changeStage(ctx, "branch-refresh"); err != nil {
				slog.Warn("branch refresh hook", "err", err)
			}
			eng.refreshRuns.Add(1)
			s.refreshBranchPRs(ctx, repo, branch)
			eng.rmu.Lock()
			if !st.dirty {
				delete(eng.refreshing, key)
				eng.rmu.Unlock()
				return
			}
			st.dirty = false
			eng.rmu.Unlock()
		}
	}()
}

func (s *Server) refreshBranchPRs(ctx context.Context, repo Repo, branch string) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, base_ref, head_ref FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
	if err != nil {
		slog.Warn("listing PRs to refresh", "repo", repo.ID, "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		var b, h string
		if err := rows.Scan(&id, &b, &h); err != nil {
			break
		}
		if strings.TrimPrefix(b, "refs/heads/") == branch || strings.TrimPrefix(h, "refs/heads/") == branch {
			ids = append(ids, id)
		}
	}
	rows.Close()
	var refreshed []int64
	for _, id := range ids {
		unlock := s.refLock.lock(repo.ID)
		err := s.changeStage(ctx, "pr-refresh")
		if err == nil {
			_, err = s.refreshLocked(ctx, id)
		}
		unlock()
		if err != nil {
			slog.Warn("refreshing a PR after a change landed", "pr", id, "err", err)
			continue
		}
		refreshed = append(refreshed, id)
	}
	s.ensurePRStatsBatch(ctx, refreshed)
	if _, err := s.DB.ExecContext(ctx, `UPDATE repos SET last_fetched=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, repo.ID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("recording a repository update", "repo", repo.ID, "err", err)
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID, Repo: repo.ID})
}
