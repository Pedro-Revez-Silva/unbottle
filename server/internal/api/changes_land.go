package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

type landJob struct {
	ctx      context.Context
	c        changeCtx
	store    *changes.Store
	changeID string
	expected string
	review   *reviewExpectation
	done     chan landResult
}

type landResult struct {
	out changeOut
	err error
}

type landQueue struct {
	jobs    []*landJob
	running bool
}

type branchRefresh struct {
	dirty bool
}

func landKey(repo Repo, target string) string {
	return strconv.FormatInt(repo.ID, 10) + "\x00" + target
}

func (s *Server) enqueueLand(eng *changeEngine, key string, job *landJob) error {
	eng.qmu.Lock()
	defer eng.qmu.Unlock()
	q := eng.queues[key]
	if q == nil {
		q = &landQueue{}
		eng.queues[key] = q
	}
	if len(q.jobs) >= changeMaxQueued {
		return errReason(503, "busy", nil, "too many lands are waiting for this branch; try again shortly")
	}
	q.jobs = append(q.jobs, job)
	if !q.running {
		q.running = true
		go s.drainLands(eng, key, q)
	}
	return nil
}

func (s *Server) drainLands(eng *changeEngine, key string, q *landQueue) {
	for {
		eng.qmu.Lock()
		if len(q.jobs) == 0 {
			q.running = false
			delete(eng.queues, key)
			eng.qmu.Unlock()
			return
		}
		job := q.jobs[0]
		q.jobs = q.jobs[1:]
		eng.qmu.Unlock()
		if err := job.ctx.Err(); err != nil {
			job.done <- landResult{err: err}
			continue
		}
		out, err := s.landOne(context.WithoutCancel(job.ctx), job)
		job.done <- landResult{out: out, err: err}
	}
}

func (s *Server) landChange(w http.ResponseWriter, r *http.Request) error {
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
	out, err := s.runLand(ctx, c, st, ch.ID, in.ExpectedHead, nil)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"change": out, "commit": out.LandedCommit, "replayed": false})
}

func (s *Server) runLand(ctx context.Context, c changeCtx, st *changes.Store, changeID, expected string, review *reviewExpectation) (changeOut, error) {
	var target string
	if err := s.DB.QueryRowContext(ctx, `SELECT target FROM changes WHERE id=?`, changeID).Scan(&target); err != nil {
		return changeOut{}, err
	}
	job := &landJob{ctx: ctx, c: c, store: st, changeID: changeID, expected: expected, review: review, done: make(chan landResult, 1)}
	if err := s.enqueueLand(c.eng, landKey(c.repo, target), job); err != nil {
		return changeOut{}, err
	}
	select {
	case res := <-job.done:
		return res.out, res.err
	case <-ctx.Done():
		return changeOut{}, ctx.Err()
	}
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

func (s *Server) landCaller(ctx context.Context, repo Repo) (context.Context, error) {
	ctx, err := s.reverifyWriter(ctx)
	if err != nil {
		return ctx, err
	}
	p, err := s.permission(ctx, repo)
	switch {
	case errors.Is(err, errNoAccess) || err == nil && p < permRead:
		return ctx, errReason(404, "repo_not_found", nil, "repo not found")
	case err != nil:
		return ctx, err
	case p < permWrite:
		return ctx, errReason(403, "forbidden", nil, "you need write access to %s", repo.Name)
	}
	return ctx, nil
}

func (s *Server) landOne(ctx context.Context, job *landJob) (changeOut, error) {
	c, st := job.c, job.store
	ctx, err := s.landCaller(ctx, c.repo)
	if err != nil {
		return changeOut{}, err
	}
	settled, err := s.resolveLanding(ctx, st, c.repo, job.changeID)
	if err != nil {
		return changeOut{}, err
	}
	if settled {
		s.afterLand(c.eng, c.repo, job.changeID)
	}
	for attempt := 0; attempt < changeLandAttempts; attempt++ {
		ctx, err := s.landCaller(ctx, c.repo)
		if err != nil {
			return changeOut{}, err
		}
		ch, err := loadChange(ctx, s.DB, c.repo, job.changeID)
		if err != nil {
			return changeOut{}, err
		}
		switch {
		case ch.State == "landed" && ch.Head == job.expected:
			return changeView(ctx, s.DB, c.repo, c.uid, ch), nil
		case ch.State != "open":
			return changeOut{}, errChangeClosed(ch)
		case ch.Head != job.expected:
			return changeOut{}, errStaleHead(ch, job.expected)
		}
		rules, err := loadProtections(ctx, s.DB, c.repo)
		if err != nil {
			return changeOut{}, err
		}
		review, err := s.landGate(ctx, s.DB, st, c.repo, ch, rules, job.review)
		if err != nil {
			return changeOut{}, err
		}
		commit, tip, err := s.prepareLand(ctx, st, c, ch)
		if err != nil {
			return changeOut{}, err
		}
		if err := s.changeStage(ctx, "land-copied"); err != nil {
			return changeOut{}, err
		}
		res, err := s.DB.ExecContext(ctx, `UPDATE changes SET landing=?, landing_by=? WHERE id=? AND state='open' AND head=? AND landing=''`, commit, c.uid, ch.ID, job.expected)
		if err != nil {
			return changeOut{}, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		outcome, err := s.finishLand(ctx, st, c, ch, review, job.review, commit, tip)
		switch outcome {
		case landMoved:
			if err == nil {
				s.publishChanges(c.repo)
				if review != nil {
					s.Events.Publish(Event{Type: "pr", PR: review.PR})
				}
			}
			s.scheduleBranchRefresh(c.eng, c.repo, ch.Target)
			landed, lerr := loadChange(ctx, s.DB, c.repo, ch.ID)
			if lerr != nil {
				return changeOut{}, lerr
			}
			return changeView(ctx, s.DB, c.repo, c.uid, landed), err
		case landStale:
			s.clearLanding(ctx, ch.ID, commit)
			continue
		case landRefused:
			s.clearLanding(ctx, ch.ID, commit)
			return changeOut{}, err
		default:
			slog.ErrorContext(ctx, "change land outcome unknown; left for recovery", "change", ch.ID, "commit", commit, "err", err)
			return changeOut{}, err
		}
	}
	return changeOut{}, errReason(409, "target_moving", nil, "the target branch kept moving during %d attempts; try again", changeLandAttempts)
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

func (s *Server) finishLand(ctx context.Context, st *changes.Store, c changeCtx, ch changeRow, review *changeReview, expect *reviewExpectation, commit, tip string) (landOutcome, error) {
	ctx, err := s.reverifyWriter(ctx)
	if err != nil {
		return landRefused, err
	}
	unlock := s.refLock.lock(c.repo.ID)
	defer unlock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return landRefused, err
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, c.repo, permWrite); err != nil {
		return landRefused, withReason(err)
	}
	rules, err := loadProtections(ctx, tx, c.repo)
	if err != nil {
		return landRefused, err
	}
	now, err := s.landGate(ctx, tx, st, c.repo, ch, rules, expect)
	if err != nil {
		return landRefused, err
	}
	if (now == nil) != (review == nil) || now != nil && now.HeadSHA != review.HeadSHA {
		return landRefused, errReason(409, "review_changed", nil, "the review of %s changed while it was being landed; check it and land again", ch.ID)
	}
	cur, err := loadChange(ctx, tx, c.repo, ch.ID)
	if err != nil {
		return landRefused, err
	}
	switch {
	case cur.State != "open":
		return landRefused, errChangeClosed(cur)
	case cur.Head != ch.Head || cur.Landing != commit:
		return landRefused, errStaleHead(cur, ch.Head)
	}
	if err := s.changeStage(ctx, "before-move"); err != nil {
		return landRefused, err
	}
	if err := st.MoveBranch(ctx, ch.Target, commit, tip); err != nil {
		if errors.Is(err, changes.ErrStale) {
			return landStale, err
		}
		return landUnknown, err
	}
	afterMove := func(cause error) (landOutcome, error) {
		tx.Rollback()
		return landMoved, s.recoverAfterMove(ctx, st, c.repo, ch.ID, cause)
	}
	at := labNow()
	if _, err := tx.ExecContext(ctx, `UPDATE changes SET state='landed', landed_commit=?, landing='', closed_at=?, updated_at=? WHERE id=?`, commit, at, at, ch.ID); err != nil {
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
	if err := s.changeStage(ctx, "land-commit"); err != nil {
		return afterMove(err)
	}
	if err := tx.Commit(); err != nil {
		return afterMove(err)
	}
	if review != nil {
		s.dropReviewRef(ctx, c.repo, ch.ID)
	}
	return landMoved, nil
}

func (s *Server) recoverAfterMove(ctx context.Context, st *changes.Store, repo Repo, id string, cause error) error {
	slog.ErrorContext(ctx, "recording a landed change failed; recovering", "change", id, "err", cause)
	if _, err := s.resolveLanding(ctx, st, repo, id); err != nil {
		return fmt.Errorf("the branch moved but recording the land failed (%v); it is completed on the next land or restart: %w", cause, err)
	}
	return nil
}

func (s *Server) afterLand(eng *changeEngine, repo Repo, id string) {
	var target string
	if err := s.DB.QueryRow(`SELECT target FROM changes WHERE id=?`, id).Scan(&target); err != nil {
		slog.Warn("finding a recovered change's target", "change", id, "err", err)
		return
	}
	s.publishChanges(repo)
	if r, found, err := loadChangeReview(context.Background(), s.DB, id); err == nil && found && r.State == "merged" {
		s.Events.Publish(Event{Type: "pr", PR: r.PR})
	}
	s.scheduleBranchRefresh(eng, repo, target)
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

func (s *Server) clearLanding(ctx context.Context, id, commit string) {
	if _, err := s.DB.ExecContext(ctx, `UPDATE changes SET landing='', landing_by=0 WHERE id=? AND landing=?`, id, commit); err != nil {
		slog.WarnContext(ctx, "clearing a change's landing intent", "change", id, "err", err)
	}
}

func (s *Server) systemAudit(ctx context.Context, tx *sql.Tx, repo Repo, action string, detail map[string]any) {
	audit.Record(ctx, tx, audit.Entry{TenantID: repo.TenantID, ActorKind: audit.KindSystem, Action: action, Target: changeAuditTarget(repo), Detail: detail})
}

func (s *Server) resolveLanding(ctx context.Context, st *changes.Store, repo Repo, id string) (bool, error) {
	var target, landing, state string
	var by int64
	err := s.DB.QueryRowContext(ctx, `SELECT target, landing, landing_by, state FROM changes WHERE id=? AND repo_id=?`, id, repo.ID).Scan(&target, &landing, &by, &state)
	if err != nil || landing == "" || state != "open" {
		return false, err
	}
	m, err := s.mirror(repo)
	if err != nil {
		return false, err
	}
	tip, err := st.Tip(ctx, target)
	if err != nil && !errors.Is(err, changes.ErrNotFound) {
		return false, err
	}
	present, err := st.MainHas(ctx, landing)
	if err != nil {
		return false, err
	}
	landed := false
	if present {
		if landed, err = landedOn(ctx, m, landing, tip); err != nil {
			return false, err
		}
	}
	parent := ""
	if landed {
		if parent, err = st.FirstParent(ctx, landing); err != nil {
			return false, err
		}
	}
	sys := auth.System(ctx, "recover a change land")
	tx, err := s.DB.BeginTx(sys, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	moved := false
	var reviewPR int64
	if landed {
		now := labNow()
		res, err := tx.ExecContext(sys, `UPDATE changes SET state='landed', landed_commit=?, landing='', landing_by=0, closed_at=?, updated_at=? WHERE id=? AND landing=? AND state='open'`,
			landing, now, now, id, landing)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			moved = true
			if _, err := tx.ExecContext(sys, `DELETE FROM change_paths WHERE change_id=?`, id); err != nil {
				return false, err
			}
			s.systemAudit(sys, tx, repo, "change.landed", map[string]any{"change": id, "target": target, "commit": landing, "parent": parent, "by": by, "recovered": true})
			s.systemAudit(sys, tx, repo, "repo.refs_updated", map[string]any{"source": "change", "recovered": true,
				"refs": []map[string]string{{"ref": "refs/heads/" + target, "old": parent, "new": landing}}})
			if reviewPR, err = s.endReview(sys, tx, id, "merged", landing); err != nil {
				return false, err
			}
		}
	} else if _, err := tx.ExecContext(sys, `UPDATE changes SET landing='', landing_by=0 WHERE id=? AND landing=?`, id, landing); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if reviewPR != 0 {
		s.dropReviewRef(sys, repo, id)
	}
	return moved, nil
}

func (s *Server) recoverLandings(ctx context.Context, eng *changeEngine) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, repo_id FROM changes WHERE landing<>'' AND state='open'`)
	if err != nil {
		return err
	}
	type pending struct {
		id   string
		repo int64
	}
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.repo); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range list {
		repo, err := s.loadRepo(ctx, "id=?", p.repo)
		if err != nil {
			return err
		}
		st, err := s.changeStore(ctx, eng, repo, false)
		if err != nil || st == nil {
			return fmt.Errorf("recovering change %s: %v", p.id, err)
		}
		if _, err := s.resolveLanding(ctx, st, repo, p.id); err != nil {
			return fmt.Errorf("recovering change %s: %w", p.id, err)
		}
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
	if eng == nil {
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
	for _, id := range ids {
		unlock := s.refLock.lock(repo.ID)
		err := s.changeStage(ctx, "pr-refresh")
		if err == nil {
			_, err = s.refresh(ctx, id, false)
		}
		unlock()
		if err != nil {
			slog.Warn("refreshing a PR after a change landed", "pr", id, "err", err)
		}
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE repos SET last_fetched=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, repo.ID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("recording a repository update", "repo", repo.ID, "err", err)
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID, Repo: repo.ID})
}
