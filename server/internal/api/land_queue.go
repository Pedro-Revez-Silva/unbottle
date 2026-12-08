package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

const (
	landRetryAfterSeconds = 1
	landSettleFirst       = time.Second
	landSettleMax         = 30 * time.Second
)

type landTimer interface{ Stop() bool }

type landMove struct {
	commit     string
	head       string
	reviewPR   int64
	reviewHead string
}

type landJob struct {
	ctx      context.Context
	c        changeCtx
	store    *changes.Store
	changeID string
	target   string
	expected string
	review   *reviewExpectation
	done     chan landResult
}

type landResult struct {
	out      changeOut
	moved    string
	replayed bool
	err      error
	settle   bool
}

type landQueue struct {
	repo     Repo
	target   string
	jobs     []*landJob
	running  bool
	active   string
	settling bool
	dirty    bool
	claimed  string
	timer    landTimer
	timerGen uint64
	backoff  time.Duration
}

func landKey(repo Repo, target string) string {
	return strconv.FormatInt(repo.ID, 10) + "\x00" + target
}

func errLandBusy() error {
	return errReason(http.StatusServiceUnavailable, "busy", map[string]any{"retryAfter": landRetryAfterSeconds},
		"the database was too busy to land this change and this land moved nothing; send the same land again after %d second(s)", landRetryAfterSeconds)
}

func errLandSettling(id string) error {
	return errReason(http.StatusServiceUnavailable, "busy", map[string]any{"retryAfter": landRetryAfterSeconds},
		"an earlier land of %s is still being settled and this land moved nothing; send the same land again after %d second(s)", id, landRetryAfterSeconds)
}

func errLandUnknown(id string) error {
	return errReason(http.StatusServiceUnavailable, "unavailable", map[string]any{"retryAfter": landRetryAfterSeconds},
		"Git could not tell whether a land of %s moved the branch; send the same land again after %d second(s) to learn the outcome", id, landRetryAfterSeconds)
}

func errLandStopping() error {
	return errReason(http.StatusServiceUnavailable, "unavailable", map[string]any{"retryAfter": landRetryAfterSeconds},
		"the server is stopping changes and did not start this land; send the same land again after %d second(s) to learn the outcome", landRetryAfterSeconds)
}

func errLandStoppedBeforeMove() error {
	return errReason(http.StatusServiceUnavailable, "unavailable", map[string]any{"retryAfter": landRetryAfterSeconds},
		"the server is stopping changes and stopped this land before it moved the branch; send the same land again after %d second(s)", landRetryAfterSeconds)
}

func landBusy(err error) error {
	if db.IsBusy(err) {
		return errLandBusy()
	}
	return err
}

func writeLandMoved(w http.ResponseWriter, field, commit string) error {
	w.Header().Set("Retry-After", strconv.Itoa(landRetryAfterSeconds))
	return writeJSON(w, http.StatusAccepted, map[string]any{field: commit, "recorded": false, "retryAfter": landRetryAfterSeconds})
}

func (eng *changeEngine) stopped() bool {
	select {
	case <-eng.stop:
		return true
	default:
		return false
	}
}

func (eng *changeEngine) queueLocked(repo Repo, target string) *landQueue {
	key := landKey(repo, target)
	q := eng.queues[key]
	if q == nil {
		q = &landQueue{repo: repo, target: target}
		eng.queues[key] = q
	}
	return q
}

func (eng *changeEngine) releaseLocked(q *landQueue) {
	key := landKey(q.repo, q.target)
	if !q.running && !q.settling && q.timer == nil && len(q.jobs) == 0 && eng.queues[key] == q {
		delete(eng.queues, key)
	}
}

func (eng *changeEngine) knownMove(id string) (landMove, bool) {
	if eng == nil {
		return landMove{}, false
	}
	eng.qmu.Lock()
	defer eng.qmu.Unlock()
	mv, ok := eng.moved[id]
	return mv, ok
}

func (eng *changeEngine) rememberMove(id, commit, head string, review *reviewExpectation) {
	mv := landMove{commit: commit, head: head}
	if review != nil {
		mv.reviewPR = review.PR
		mv.reviewHead = review.Head
	}
	eng.qmu.Lock()
	defer eng.qmu.Unlock()
	eng.moved[id] = mv
}

func (eng *changeEngine) forgetMove(id, commit string) {
	eng.qmu.Lock()
	defer eng.qmu.Unlock()
	if mv, ok := eng.moved[id]; ok && (commit == "" || mv.commit == commit) {
		delete(eng.moved, id)
	}
}

func (eng *changeEngine) landingNow(repo Repo, target, id string) bool {
	if eng == nil {
		return false
	}
	eng.qmu.Lock()
	defer eng.qmu.Unlock()
	q := eng.queues[landKey(repo, target)]
	return q != nil && q.active == id
}

func (eng *changeEngine) afterFn(d time.Duration, f func()) landTimer {
	if eng.afterFunc != nil {
		return eng.afterFunc(d, f)
	}
	return time.AfterFunc(d, f)
}

func (q *landQueue) cancelRetry() {
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	q.timerGen++
}

func (s *Server) armRetryLocked(eng *changeEngine, q *landQueue) {
	q.cancelRetry()
	q.backoff = min(max(2*q.backoff, landSettleFirst), landSettleMax)
	gen := q.timerGen
	q.timer = eng.afterFn(q.backoff, func() { s.retryFired(eng, q, gen) })
}

func (s *Server) retryFired(eng *changeEngine, q *landQueue, gen uint64) {
	eng.qmu.Lock()
	if q.timerGen != gen {
		eng.qmu.Unlock()
		return
	}
	q.timer = nil
	q.timerGen++
	start := s.requestPassLocked(eng, q)
	eng.releaseLocked(q)
	eng.qmu.Unlock()
	if start {
		go s.settleLoop(eng, q)
	}
}

func (s *Server) requestPassLocked(eng *changeEngine, q *landQueue) bool {
	if eng.stopped() {
		return false
	}
	q.cancelRetry()
	q.dirty = true
	if q.settling {
		return false
	}
	q.settling = true
	eng.work.Add(1)
	return true
}

func (s *Server) nudgeLands(eng *changeEngine, repo Repo, target string) {
	if eng == nil {
		return
	}
	eng.qmu.Lock()
	q := eng.queueLocked(repo, target)
	start := s.requestPassLocked(eng, q)
	eng.releaseLocked(q)
	eng.qmu.Unlock()
	if start {
		go s.settleLoop(eng, q)
	}
}

func (s *Server) settleNow(eng *changeEngine, repo Repo, target string) {
	eng.qmu.Lock()
	q := eng.queueLocked(repo, target)
	start := s.requestPassLocked(eng, q)
	eng.releaseLocked(q)
	eng.qmu.Unlock()
	if start {
		s.settleLoop(eng, q)
	}
}

func (s *Server) settleLoop(eng *changeEngine, q *landQueue) {
	defer eng.work.Done()
	for {
		eng.qmu.Lock()
		if eng.stopped() || !q.dirty {
			q.settling = false
			eng.releaseLocked(q)
			eng.qmu.Unlock()
			return
		}
		q.dirty = false
		eng.qmu.Unlock()
		pending := s.settlePass(eng, q)
		eng.qmu.Lock()
		switch {
		case !pending:
			q.backoff = 0
		case !q.dirty && !eng.stopped():
			s.armRetryLocked(eng, q)
		}
		eng.qmu.Unlock()
	}
}

func (s *Server) settlePass(eng *changeEngine, q *landQueue) bool {
	ctx := auth.System(context.Background(), "settle change land intents")
	if err := s.changeStage(ctx, "land-settle"); err != nil {
		slog.WarnContext(ctx, "land settle hook", "err", err)
	}
	ids, err := s.intentsOn(ctx, q.repo, q.target)
	if err != nil {
		slog.WarnContext(ctx, "listing land intents; tried again later", "repo", q.repo.ID, "target", q.target, "err", err)
		return true
	}
	if len(ids) == 0 {
		return false
	}
	st, err := s.changeStore(ctx, eng, q.repo, false)
	if err != nil || st == nil {
		slog.WarnContext(ctx, "opening a changes store to settle land intents; tried again later", "repo", q.repo.ID, "err", err)
		return true
	}
	pending := false
	for _, id := range ids {
		eng.qmu.Lock()
		if eng.stopped() {
			eng.qmu.Unlock()
			return true
		}
		if q.active == id {
			eng.qmu.Unlock()
			pending = true
			continue
		}
		q.claimed = id
		eng.qmu.Unlock()
		r, err := s.settleLandIntent(ctx, eng, st, q.repo, id, nil)
		eng.qmu.Lock()
		q.claimed = ""
		eng.qmu.Unlock()
		if err != nil {
			slog.WarnContext(ctx, "settling a land intent; tried again later", "change", id, "err", err)
			pending = true
			continue
		}
		if r.recorded {
			s.afterLand(eng, q.repo, q.target, r.pr)
		}
	}
	return pending
}

func (s *Server) intentsOn(ctx context.Context, repo Repo, target string) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM changes WHERE repo_id=? AND target=? AND landing<>'' AND state='open'`, repo.ID, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

type settledLand struct {
	recorded bool
	pr       int64
	out      *changeOut
}

func (s *Server) settleLandIntent(ctx context.Context, eng *changeEngine, st *changes.Store, repo Repo, id string, viewer *int64) (settledLand, error) {
	var target, landing, state, head string
	var by int64
	err := s.DB.QueryRowContext(ctx, `SELECT target, landing, landing_by, state, head FROM changes WHERE id=? AND repo_id=?`, id, repo.ID).Scan(&target, &landing, &by, &state, &head)
	if err != nil {
		return settledLand{}, err
	}
	if landing == "" || state != "open" {
		if state == "landed" {
			eng.forgetMove(id, "")
		}
		return settledLand{}, nil
	}
	mv, known := eng.knownMove(id)
	landed := known && mv.commit == landing
	if !landed {
		if landed, err = s.inspectIntent(ctx, st, repo, target, landing); err != nil {
			return settledLand{}, err
		}
		if landed {
			var rev *reviewExpectation
			if r, found, rerr := loadChangeReview(ctx, s.DB, id); rerr == nil && found && r.State == "open" && r.ChangeHead == head {
				rev = &reviewExpectation{PR: r.PR, Head: r.HeadSHA}
			}
			eng.rememberMove(id, landing, head, rev)
		}
	}
	parent := ""
	if landed {
		if parent, err = st.FirstParent(ctx, landing); err != nil {
			return settledLand{}, err
		}
	}
	if err := s.changeStage(ctx, "land-record"); err != nil {
		return settledLand{}, err
	}
	if eng.stopped() {
		return settledLand{}, errLandStopping()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return settledLand{}, err
	}
	defer tx.Rollback()
	out := settledLand{}
	if landed {
		if out, err = s.recordSettled(ctx, tx, repo, id, target, landing, parent, by); err != nil {
			return settledLand{}, err
		}
		if out.recorded && viewer != nil {
			ch, err := loadChange(ctx, tx, repo, id)
			if err != nil {
				return settledLand{}, err
			}
			v := changeView(ctx, tx, repo, *viewer, ch)
			out.out = &v
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE changes SET landing='', landing_by=0 WHERE id=? AND landing=?`, id, landing); err != nil {
		return settledLand{}, err
	}
	if err := tx.Commit(); err != nil {
		return settledLand{}, err
	}
	if landed {
		eng.forgetMove(id, landing)
	}
	if out.pr != 0 {
		s.dropReviewRef(ctx, repo, id)
	}
	return out, nil
}

func (s *Server) recordSettled(ctx context.Context, tx *sql.Tx, repo Repo, id, target, landing, parent string, by int64) (settledLand, error) {
	now := labNow()
	res, err := tx.ExecContext(ctx, `UPDATE changes SET state='landed', landed_commit=?, landing='', landing_by=0, closed_at=?, updated_at=? WHERE id=? AND landing=? AND state='open'`,
		landing, now, now, id, landing)
	if err != nil {
		return settledLand{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return settledLand{}, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM change_paths WHERE change_id=?`, id); err != nil {
		return settledLand{}, err
	}
	s.systemAudit(ctx, tx, repo, "change.landed", map[string]any{"change": id, "target": target, "commit": landing, "parent": parent, "by": by, "recovered": true})
	s.systemAudit(ctx, tx, repo, "repo.refs_updated", map[string]any{"source": "change", "recovered": true,
		"refs": []map[string]string{{"ref": "refs/heads/" + target, "old": parent, "new": landing}}})
	pr, err := s.endReview(ctx, tx, id, "merged", landing)
	if err != nil {
		return settledLand{}, err
	}
	return settledLand{recorded: true, pr: pr}, nil
}

func (s *Server) inspectIntent(ctx context.Context, st *changes.Store, repo Repo, target, commit string) (bool, error) {
	if err := s.changeStage(ctx, "land-inspect"); err != nil {
		return false, err
	}
	m, err := s.mirror(repo)
	if err != nil {
		return false, err
	}
	present, err := st.MainHas(ctx, commit)
	if err != nil || !present {
		return false, err
	}
	tip, err := st.Tip(ctx, target)
	if err != nil && !errors.Is(err, changes.ErrNotFound) {
		return false, err
	}
	return landedOn(ctx, m, commit, tip)
}

func (s *Server) afterLand(eng *changeEngine, repo Repo, target string, pr int64) {
	s.publishChanges(repo)
	if pr != 0 {
		s.Events.Publish(Event{Type: "pr", PR: pr})
	}
	s.scheduleBranchRefresh(eng, repo, target)
}

func (s *Server) enqueueLand(eng *changeEngine, job *landJob) error {
	eng.qmu.Lock()
	if eng.stopped() {
		eng.qmu.Unlock()
		return errLandStopping()
	}
	q := eng.queueLocked(job.c.repo, job.target)
	if len(q.jobs) >= changeMaxQueued {
		eng.qmu.Unlock()
		return errReason(503, "busy", nil, "too many lands are waiting for this branch; try again shortly")
	}
	q.jobs = append(q.jobs, job)
	drain, settle := !q.running, false
	if drain {
		q.running = true
		settle = s.requestPassLocked(eng, q)
	}
	eng.qmu.Unlock()
	if drain {
		go s.drainLands(eng, q)
	}
	if settle {
		go s.settleLoop(eng, q)
	}
	return nil
}

func (s *Server) drainLands(eng *changeEngine, q *landQueue) {
	for {
		eng.qmu.Lock()
		if len(q.jobs) == 0 {
			q.running = false
			eng.releaseLocked(q)
			eng.qmu.Unlock()
			return
		}
		job := q.jobs[0]
		q.jobs[0] = nil
		q.jobs = q.jobs[1:]
		if eng.stopped() {
			eng.qmu.Unlock()
			job.done <- s.stoppedAnswer(eng, job)
			continue
		}
		eng.work.Add(1)
		eng.qmu.Unlock()
		res := s.runLandJob(eng, q, job)
		eng.qmu.Lock()
		q.active = ""
		settle := res.settle && s.requestPassLocked(eng, q)
		eng.qmu.Unlock()
		if settle {
			go s.settleLoop(eng, q)
		}
		eng.work.Done()
		job.done <- res
	}
}

func answerFromMove(job *landJob, mv landMove) landResult {
	if job.review != nil {
		if mv.head == job.expected && mv.reviewPR == job.review.PR && mv.reviewHead == job.review.Head {
			return landResult{moved: mv.commit, settle: true}
		}
		return landResult{err: errReason(409, "review_changed", map[string]any{"pr": job.review.PR}, "PR %d no longer matches the landed revision", job.review.PR)}
	}
	if mv.head == job.expected {
		return landResult{moved: mv.commit, settle: true}
	}
	return landResult{err: errStaleHead(changeRow{ID: job.changeID, Head: mv.head}, job.expected)}
}

func (s *Server) stoppedAnswer(eng *changeEngine, job *landJob) landResult {
	if mv, ok := eng.knownMove(job.changeID); ok {
		res := answerFromMove(job, mv)
		res.settle = false
		return res
	}
	ctx := context.WithoutCancel(job.ctx)
	ch, err := loadChange(ctx, s.DB, job.c.repo, job.changeID)
	if err == nil && ch.State == "landed" {
		if job.review != nil {
			matched, merr := s.matchesReviewedMerge(ctx, ch, job.review)
			if merr == nil && matched {
				return landResult{out: changeView(ctx, s.DB, job.c.repo, job.c.uid, ch), replayed: true}
			}
			if merr == nil {
				return landResult{err: errReason(409, "review_changed", map[string]any{"pr": job.review.PR}, "PR %d no longer matches the landed revision", job.review.PR)}
			}
		} else if ch.Head == job.expected {
			return landResult{out: changeView(ctx, s.DB, job.c.repo, job.c.uid, ch), replayed: true}
		}
	}
	return landResult{err: errLandStopping()}
}

func (s *Server) runLandJob(eng *changeEngine, q *landQueue, job *landJob) landResult {
	if err := job.ctx.Err(); err != nil {
		return landResult{err: err}
	}
	if mv, ok := eng.knownMove(job.changeID); ok {
		return answerFromMove(job, mv)
	}
	eng.qmu.Lock()
	if q.claimed == job.changeID {
		eng.qmu.Unlock()
		return landResult{err: errLandSettling(job.changeID), settle: true}
	}
	q.active = job.changeID
	eng.qmu.Unlock()
	return s.landOne(context.WithoutCancel(job.ctx), job)
}

func (s *Server) runLand(ctx context.Context, c changeCtx, st *changes.Store, ch changeRow, expected string, review *reviewExpectation) landResult {
	job := &landJob{ctx: ctx, c: c, store: st, changeID: ch.ID, target: ch.Target, expected: expected, review: review, done: make(chan landResult, 1)}
	if mv, ok := c.eng.knownMove(job.changeID); ok {
		res := answerFromMove(job, mv)
		if res.settle {
			s.nudgeLands(c.eng, c.repo, ch.Target)
		}
		return res
	}
	if err := s.enqueueLand(c.eng, job); err != nil {
		if c.eng.stopped() {
			return s.stoppedAnswer(c.eng, job)
		}
		return landResult{err: err}
	}
	select {
	case res := <-job.done:
		return res
	case <-ctx.Done():
		return landResult{err: ctx.Err()}
	}
}

func (s *Server) stopEngine(eng *changeEngine) {
	eng.qmu.Lock()
	if !eng.stopped() {
		close(eng.stop)
	}
	for _, q := range eng.queues {
		q.cancelRetry()
	}
	eng.qmu.Unlock()
	eng.work.Wait()
	eng.qmu.Lock()
	for _, q := range eng.queues {
		eng.releaseLocked(q)
	}
	eng.qmu.Unlock()
	eng.mu.Lock()
	for _, st := range eng.stores {
		st.Close()
	}
	eng.stores = map[int64]*changes.Store{}
	eng.mu.Unlock()
}

func (s *Server) dbBusy(ctx context.Context) bool {
	var n int
	return db.IsBusy(s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM repos WHERE id=0`).Scan(&n))
}
