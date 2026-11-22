package api

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Outbound synchronization. Unbottle is the system of record for reviews: an accepted
// action is saved together with a sync job in one SQLite transaction, and workers mirror it
// to GitHub afterwards. Nothing the user saved depends on GitHub answering.
//
//   - Jobs that share a key run strictly in creation order; an unfinished (queued, running
//     or blocked) job holds back later jobs on its keys. Keys are entities ("comment:12",
//     "review:3", "pr:4:meta"); a reply also holds its parent's key, so it waits for the
//     parent to exist on GitHub, and every job on a PR whose publication is still pending
//     holds "pr:<id>" so it runs after the PR exists.
//   - Transient failures (outage, 5xx, timeout, rate limit) back off and retry without a
//     limit, honouring Retry-After and rate-limit resets. Definitive ones (refused
//     credentials, no access, validation) block the job until someone retries or discards it.
//   - A job acts as the user who did the action, with their stored credentials, unless the
//     repository's administrators chose bot transport (repos.transport='bot'): then the
//     configured GitHub App / bot sends it, attributed to the local author in the body. The
//     choice is recorded on the job when it is saved, with the destination's GitHub ID, so
//     a later change of transport or binding never redirects it. There is never a fallback
//     from one to the other; jobs blocked on credentials resume when the user signs in again.
//   - Creating comments, reviews and PRs isn't idempotent on GitHub, so the job is marked
//     "sent" before the request and the GitHub copy carries a hidden marker (sync_key). If
//     the outcome was unknown (timeout, crash), the next attempt looks for the marker before
//     posting again, and inbound pulls adopt marked copies instead of importing duplicates.
//   - A worker holds a lease while running a job; jobs left running by a crash are picked up
//     again at start-up (or when the lease expires) and reconcile as above.
//   - Review work on a linked PR that isn't on GitHub yet is saved as "held" jobs: the same
//     snapshots, in the same order, released when the PR is published (or adopted).

const (
	jobCommentCreate = "comment.create"
	jobCommentEdit   = "comment.edit"
	jobCommentDelete = "comment.delete"
	jobThreadResolve = "thread.resolve"
	jobReviewSubmit  = "review.submit"
	jobViewed        = "viewed.set"
	jobPRPublish     = "pr.publish"
	jobPRText        = "pr.text"
	jobPRState       = "pr.state"
	jobPRMeta        = "pr.meta"
)

const (
	jobTimeout   = 60 * time.Second
	jobLease     = jobTimeout + 30*time.Second
	maxBackoff   = 15 * time.Minute
	openStates   = `('queued','running','blocked','held')`
	syncIdleTick = 3 * time.Second
)

type job struct {
	ID          int64
	Kind        string
	PRID        int64
	Entity      string
	Actor       string // GitHub login at enqueue time (display)
	ActorID     int64  // stable local user the job acts as
	ActorGitHub int64  // GitHub account it must act as
	TenantID    int64  // tenant the change was made in
	Payload     json.RawMessage
	// Transport is whose credentials send it (transportUser or transportBot); DestRepoID
	// the GitHub repository it was saved for (0: saved before this was recorded).
	Transport   string
	DestRepoID  int64
	State       string
	Phase       string
	Attempts    int
	RunAfter    int64
	LastError   string
	BlockReason string
	CreatedAt   string
	UpdatedAt   string
}

type jobKey struct {
	key     string
	subject bool // the job changes this entity (vs. only waiting for it)
}

func subj(k string) jobKey { return jobKey{k, true} }
func dep(k string) jobKey  { return jobKey{k, false} }

type newJob struct {
	Kind    string
	PRID    int64
	Entity  string
	Actor   string
	ActorID int64 // 0: the requesting user (when Actor is them)
	Payload any
	Keys    []jobKey
	// Transport overrides the repository's current transport (e.g. an edit goes through
	// whoever owns the GitHub copy). "" picks it as described in jobTransport.
	Transport string
}

const (
	transportUser = "user"
	transportBot  = "bot"
)

// jobTransport decides, when a change is saved, whose credentials will send it. A change
// to an existing GitHub copy uses the credentials that own that copy, or that its pending
// creation will use, whatever the repository's transport is now: a PR's title, state and
// metadata follow the PR's copy (prs.github_via; PR changes held for publication are
// re-pointed when it is published, see published), a comment's edit, deletion and
// resolution follow the comment's copy. Anything new uses the repository's current
// transport. Dispatch still re-checks the actor, the destination and the permission.
func jobTransport(ctx context.Context, tx execer, j newJob) string {
	if j.Transport != "" {
		return j.Transport
	}
	if j.Kind == jobViewed {
		return transportUser // personal GitHub state; never sent by the bot
	}
	if j.Kind == jobPRText || j.Kind == jobPRState || j.Kind == jobPRMeta {
		var number int
		var via string
		if tx.QueryRowContext(ctx, `SELECT github_number, github_via FROM prs WHERE id=?`, j.PRID).Scan(&number, &via) == nil && number > 0 {
			if via == transportBot {
				return transportBot
			}
			return transportUser
		}
		var t string
		if tx.QueryRowContext(ctx, `SELECT transport FROM sync_jobs WHERE pr_id=? AND kind=? AND state<>'cancelled' ORDER BY id DESC LIMIT 1`, j.PRID, jobPRPublish).Scan(&t) == nil && t != "" {
			return t
		}
	}
	if strings.HasPrefix(j.Entity, "comment:") && j.Kind != jobCommentCreate {
		var gid int64
		var via string
		if tx.QueryRowContext(ctx, `SELECT github_id, github_via FROM comments WHERE id=?`, entityID(j.Entity)).Scan(&gid, &via) == nil && gid > 0 {
			if via == transportBot {
				return transportBot
			}
			return transportUser
		}
		var t string
		if tx.QueryRowContext(ctx, `SELECT j.transport FROM sync_jobs j JOIN sync_job_keys k ON k.job_id=j.id
			WHERE k.key=? AND k.subject=1 AND j.kind IN (?,?) AND j.state<>'cancelled' ORDER BY j.id DESC LIMIT 1`, j.Entity, jobCommentCreate, jobReviewSubmit).Scan(&t) == nil && t != "" {
			return t
		}
	}
	var t string
	tx.QueryRowContext(ctx, `SELECT r.transport FROM prs p JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, j.PRID).Scan(&t)
	if t == transportBot {
		return transportBot
	}
	return transportUser
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func nowMS() int64 { return time.Now().UnixMilli() }

func newSyncKey() string {
	b := make([]byte, 12)
	crand.Read(b)
	return hex.EncodeToString(b)
}

// enqueue records a job inside the caller's transaction. When the PR's publication is still
// pending, the job also waits for it; when the PR isn't on GitHub and no publication is
// pending, the job is held until it is published.
func enqueue(ctx context.Context, tx execer, j newJob) (int64, error) {
	if j.Actor == "" {
		return 0, errors.New("sync job without an actor")
	}
	payload, err := json.Marshal(j.Payload)
	if err != nil {
		return 0, err
	}
	state := "queued"
	if j.Kind != jobPRPublish {
		var pending, number int
		tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_jobs WHERE pr_id=? AND kind=? AND state IN `+openStates, j.PRID, jobPRPublish).Scan(&pending)
		tx.QueryRowContext(ctx, `SELECT github_number FROM prs WHERE id=?`, j.PRID).Scan(&number)
		switch {
		case pending > 0:
			j.Keys = append(j.Keys, dep(fmt.Sprintf("pr:%d", j.PRID)))
		case number == 0:
			state = "held"
		}
	}
	// The job is bound to a stable local user, the GitHub account they act as, and the
	// tenant: dispatch re-checks all three, so a renamed or reassigned GitHub login, a
	// re-linked account or a moved repository can't redirect it.
	if j.ActorID == 0 {
		if id, ok := auth.FromContext(ctx); ok && strings.EqualFold(displayHandle(id.User), j.Actor) {
			j.ActorID = id.User.ID
		}
	}
	var actorGitHub, tenant, dest int64
	var gid sql.NullInt64
	tx.QueryRowContext(ctx, `SELECT github_id FROM users WHERE id=?`, j.ActorID).Scan(&gid)
	actorGitHub = gid.Int64
	tx.QueryRowContext(ctx, `SELECT r.tenant_id, r.github_repo_id FROM prs p JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, j.PRID).Scan(&tenant, &dest)
	res, err := tx.ExecContext(ctx, `INSERT INTO sync_jobs(kind, pr_id, entity, actor, payload, run_after, state, actor_id, actor_github_id, tenant_id, transport, dest_github_repo_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.Kind, j.PRID, j.Entity, j.Actor, string(payload), nowMS(), state, j.ActorID, actorGitHub, tenant, jobTransport(ctx, tx, j), dest)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	seen := map[string]bool{}
	for _, k := range j.Keys {
		if seen[k.key] {
			continue
		}
		seen[k.key] = true
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_job_keys(job_id, key, subject) VALUES(?,?,?)`, id, k.key, k.subject); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// githubConfigured: some identity can act on GitHub at all (sign-in, or a dev-mode token).
func (s *Server) githubConfigured() bool {
	return s.Auth != nil && (s.Auth.Enabled() || s.Auth.DevClient != nil)
}

// linked reports whether review work in repo is recorded for GitHub at all. On a PR that
// isn't published yet it is held (see enqueue); repos without GitHub stay local.
func (s *Server) linked(repo Repo) bool {
	return repo.GitHubOwner != "" && s.githubConfigured()
}

// mirrored reports whether changes to this PR should be copied to GitHub: the repo is linked,
// GitHub is configured, and the PR is on GitHub or its publication is queued.
func (s *Server) mirrored(ctx context.Context, q execer, p PR, repo Repo) bool {
	if repo.GitHubOwner == "" || !s.githubConfigured() {
		return false
	}
	if p.GitHubNumber > 0 {
		return true
	}
	var n int
	q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_jobs WHERE pr_id=? AND kind=? AND state IN `+openStates, p.ID, jobPRPublish).Scan(&n)
	return n > 0
}

// hasOpenJob reports an unfinished job changing key (e.g. "comment:4"), optionally of a kind.
func hasOpenJob(ctx context.Context, q execer, key, kind string) bool {
	var n int
	q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_job_keys k JOIN sync_jobs j ON j.id=k.job_id
		WHERE k.key=? AND k.subject=1 AND j.state IN `+openStates+` AND (?='' OR j.kind=?)`, key, kind, kind).Scan(&n)
	return n > 0
}

// dirtySQL is true for a row whose local change hasn't reached GitHub yet; inbound pulls
// leave such rows alone (local intent wins while it is unsynced). %s is the key expression.
const dirtySQL = `EXISTS (SELECT 1 FROM sync_job_keys dk JOIN sync_jobs dj ON dj.id=dk.job_id
	WHERE dk.key=%s AND dk.subject=1 AND dj.state IN ` + openStates + `)`

func (s *Server) kickSync() {
	select {
	case s.syncKick <- struct{}{}:
	default:
	}
}

// afterEnqueue tells workers and watchers that a PR has new sync work.
func (s *Server) afterEnqueue(prID int64) {
	s.kickSync()
	s.Events.Publish(Event{Type: "sync", PR: prID})
}

// --- Worker ---

// StartSync recovers jobs a previous process left running, then starts outbound workers
// and the inbound reconciler. They stop when ctx ends; WaitSync waits for them.
func (s *Server) StartSync(ctx context.Context, workers int) {
	s.initSync()
	if n, err := s.recoverJobs(context.Background()); err != nil {
		slog.Error("recover sync jobs", "err", err)
	} else if n > 0 {
		slog.Info("resuming sync jobs interrupted by a restart", "jobs", n)
	}
	// Native merges interrupted by the previous process: completed when their result
	// landed, abandoned otherwise. This runs before requests are served (see main).
	s.recoverNativeMergesAtStartup(auth.System(context.Background(), "recover native merges"))
	s.startPublishedStores(auth.System(context.Background(), "check published stores"))
	if n, err := s.adoptLegacyFailures(context.Background()); err != nil {
		slog.Error("adopt earlier sync failures", "err", err)
	} else if n > 0 {
		slog.Info("earlier comment sync failures listed as blocked sync jobs", "comments", n)
	}
	for i := 0; i < workers; i++ {
		s.syncWG.Add(1)
		go func() {
			defer s.syncWG.Done()
			s.syncWorker(ctx)
		}()
	}
	s.syncWG.Add(1)
	go func() {
		defer s.syncWG.Done()
		s.reconcileLoop(ctx)
	}()
}

func (s *Server) WaitSync() { s.syncWG.Wait() }

func (s *Server) initSync() {
	s.syncOnce.Do(func() {
		s.syncStarted = time.Now().UTC().Truncate(time.Second)
		if s.DB != nil {
			s.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM sync_jobs`).Scan(&s.inheritedJobs)
		}
		if s.syncKick == nil {
			s.syncKick = make(chan struct{}, 1)
		}
		if s.inboundKick == nil {
			s.inboundKick = make(chan struct{}, 1)
		}
	})
}

// recoverJobs requeues jobs that were running when the process stopped. Their phase is
// kept, so creates that may have reached GitHub reconcile before posting again.
func (s *Server) recoverJobs(ctx context.Context) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE sync_jobs SET state='queued', lease_until=0, run_after=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE state='running'`, nowMS())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// adoptLegacyFailures turns comments that failed to reach GitHub before the sync queue
// existed (sync_error set, never retried) into blocked jobs. They aren't retried
// automatically: the old failure may have been an unknown outcome, and those posts carry no
// marker to check for, so a person decides to retry or discard.
func (s *Server) adoptLegacyFailures(ctx context.Context) (int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.id, c.pr_id, c.parent_id, c.author, c.body, c.file_path, c.line, c.sync_error, c.author_id FROM comments c
		JOIN prs p ON p.id=c.pr_id WHERE c.sync_error<>'' AND c.github_id=0 AND c.pending=0 AND c.deleted=0 AND p.github_number>0
		AND NOT EXISTS (SELECT 1 FROM sync_jobs j WHERE j.entity='comment:'||c.id)`)
	if err != nil {
		return 0, err
	}
	type legacy struct {
		id, pr, parent int64
		authorID       int64
		author, body   string
		path, syncErr  string
		line           int
	}
	var ls []legacy
	for rows.Next() {
		var l legacy
		rows.Scan(&l.id, &l.pr, &l.parent, &l.author, &l.body, &l.path, &l.line, &l.syncErr, &l.authorID)
		ls = append(ls, l)
	}
	rows.Close()
	for _, l := range ls {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		key := fmt.Sprintf("comment:%d", l.id)
		mode, keys := "issue", []jobKey{subj(key)}
		switch {
		case l.parent > 0:
			mode = "reply"
			keys = append(keys, dep(fmt.Sprintf("comment:%d", l.parent)))
		case l.path != "" && l.line > 0:
			mode = "line"
		}
		jid, err := enqueue(ctx, tx, newJob{Kind: jobCommentCreate, PRID: l.pr, Entity: key, Actor: l.author, ActorID: l.authorID, Payload: commentCreatePayload{Mode: mode, Body: l.body}, Keys: keys})
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE sync_jobs SET state='blocked', block_reason='rejected', last_error=? WHERE id=?`,
				"Failed before Unbottle kept a sync queue ("+l.syncErr+"); retry to post it to GitHub, or discard", jid)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE comments SET sync_error='', sync_key=CASE WHEN sync_key='' THEN ? ELSE sync_key END WHERE id=?`, newSyncKey(), l.id)
		}
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
	}
	return len(ls), nil
}

func (s *Server) syncWorker(ctx context.Context) {
	t := time.NewTicker(syncIdleTick)
	defer t.Stop()
	for {
		for ctx.Err() == nil {
			ran, err := s.runNextJob(ctx)
			if err != nil {
				slog.Error("sync worker", "err", err)
				break
			}
			if !ran {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.syncKick:
		case <-t.C:
		}
	}
}

// DrainSync runs every job that is runnable now, in the calling goroutine, until none is
// left. Tests use it to make synchronization deterministic.
func (s *Server) DrainSync(ctx context.Context) (int, error) {
	s.initSync()
	n := 0
	for {
		ran, err := s.runNextJob(ctx)
		if err != nil || !ran {
			return n, err
		}
		n++
	}
}

// claim atomically takes the oldest runnable job: due, and with no earlier unfinished job
// sharing any of its keys.
func (s *Server) claim(ctx context.Context) (*job, error) {
	now := nowMS()
	row := s.DB.QueryRowContext(ctx, `UPDATE sync_jobs SET state='running', attempts=attempts+1, lease_until=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		WHERE id = (
		  SELECT j.id FROM sync_jobs j
		  WHERE ((j.state='queued' AND j.run_after<=?) OR (j.state='running' AND j.lease_until<?))
		    AND (j.kind='`+jobPRPublish+`' OR NOT EXISTS (SELECT 1 FROM prs p WHERE p.id=j.pr_id AND p.github_number=0))
		    AND NOT EXISTS (
		      SELECT 1 FROM sync_job_keys k
		      JOIN sync_job_keys k2 ON k2.key=k.key AND k2.job_id<k.job_id
		      JOIN sync_jobs j2 ON j2.id=k2.job_id
		      WHERE k.job_id=j.id AND j2.state IN `+openStates+`)
		  ORDER BY j.id LIMIT 1)
		RETURNING id, kind, pr_id, entity, actor, payload, state, phase, attempts, run_after, last_error, block_reason, created_at, updated_at, actor_id, actor_github_id, tenant_id, transport, dest_github_repo_id`,
		now+jobLease.Milliseconds(), now, now)
	var j job
	var payload string
	err := row.Scan(&j.ID, &j.Kind, &j.PRID, &j.Entity, &j.Actor, &payload, &j.State, &j.Phase, &j.Attempts, &j.RunAfter, &j.LastError, &j.BlockReason, &j.CreatedAt, &j.UpdatedAt,
		&j.ActorID, &j.ActorGitHub, &j.TenantID, &j.Transport, &j.DestRepoID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j.Payload = json.RawMessage(payload)
	return &j, nil
}

func (s *Server) runNextJob(ctx context.Context) (bool, error) {
	j, err := s.claim(ctx)
	if err != nil || j == nil {
		return false, err
	}
	s.Events.Publish(Event{Type: "sync", PR: j.PRID})
	jctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	// Nothing reaches GitHub unless the actor may still make this change now.
	var apply func(*sql.Tx) error
	runErr := s.authorizeJob(jctx, j)
	if runErr == nil {
		apply, runErr = s.runJob(jctx, j)
	}
	// The outcome is recorded even if the worker is stopping; apply only touches the database.
	if err := s.finishJob(context.WithoutCancel(jctx), j, apply, runErr); err != nil {
		return true, err
	}
	return true, nil
}

// blockError is a definitive failure that needs a person: retrying won't help until
// something changes (credentials, access, the content GitHub rejected).
type blockError struct {
	reason string // auth | denied | rejected | conflict
	msg    string
}

func (e *blockError) Error() string { return e.msg }

func blocked(reason, format string, a ...any) error {
	return &blockError{reason, fmt.Sprintf(format, a...)}
}

// retryError asks for another attempt later without counting as a GitHub failure.
type retryError struct {
	msg   string
	after time.Duration
}

func (e *retryError) Error() string { return e.msg }

func backoff(attempts int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < attempts && d < maxBackoff; i++ {
		d *= 2
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	return d + time.Duration(rand.Int64N(int64(d)/5+1))
}

// finishJob records the outcome. On success the handler's local changes (e.g. the GitHub
// IDs of what it created) commit together with the job's completion.
func (s *Server) finishJob(ctx context.Context, j *job, apply func(tx *sql.Tx) error, runErr error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var be *blockError
	var re *retryError
	switch {
	case runErr == nil:
		if apply != nil {
			if err := apply(tx); err != nil {
				tx.Rollback()
				return s.finishJob(ctx, j, nil, fmt.Errorf("saving the GitHub result: %w", err))
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE sync_jobs SET state='done', phase='', last_error='', block_reason='', lease_until=0, done_at=strftime('%Y-%m-%dT%H:%M:%SZ','now'), updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='running'`, j.ID)
		s.ghOK()
	case errors.As(runErr, &be):
		_, err = tx.ExecContext(ctx, `UPDATE sync_jobs SET state='blocked', block_reason=?, last_error=?, lease_until=0, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='running'`, be.reason, be.msg, j.ID)
		slog.Warn("sync job blocked", "job", j.ID, "kind", j.Kind, "pr", j.PRID, "reason", be.reason, "err", be.msg)
	case errors.As(runErr, &re):
		_, err = tx.ExecContext(ctx, `UPDATE sync_jobs SET state='queued', last_error=?, run_after=?, lease_until=0, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='running'`,
			re.msg, nowMS()+re.after.Milliseconds(), j.ID)
	default:
		f := gh.Classify(runErr)
		if f.Retry {
			wait := backoff(j.Attempts)
			if f.After > wait {
				wait = f.After
			}
			_, err = tx.ExecContext(ctx, `UPDATE sync_jobs SET state='queued', last_error=?, run_after=?, lease_until=0, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='running'`,
				"GitHub unavailable: "+describeErr(runErr), nowMS()+wait.Milliseconds(), j.ID)
			s.ghFailed(runErr)
			slog.Info("sync job will retry", "job", j.ID, "kind", j.Kind, "pr", j.PRID, "in", wait.Round(time.Second), "err", runErr)
			break
		}
		reason := "rejected"
		switch f.Status {
		case 401:
			reason = "auth"
			if s.Auth != nil {
				s.Auth.InvalidateUser(j.ActorID)
			}
		case 403, 404:
			reason = "denied"
		}
		_, err = tx.ExecContext(ctx, `UPDATE sync_jobs SET state='blocked', block_reason=?, last_error=?, lease_until=0, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND state='running'`,
			reason, "GitHub refused: "+describeErr(runErr), j.ID)
		slog.Warn("sync job blocked", "job", j.ID, "kind", j.Kind, "pr", j.PRID, "reason", reason, "err", runErr)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "sync", PR: j.PRID})
	if runErr == nil {
		s.publishJobDone(j)
	}
	return nil
}

// describeErr keeps a step's context ("request reviewers: ...") but drops request URLs.
func describeErr(err error) string {
	if inner := errors.Unwrap(err); inner != nil {
		if prefix, ok := strings.CutSuffix(err.Error(), inner.Error()); ok && prefix != "" {
			return prefix + gh.Describe(inner)
		}
	}
	return gh.Describe(err)
}

func (s *Server) publishJobDone(j *job) {
	switch j.Kind {
	case jobCommentCreate, jobCommentEdit, jobCommentDelete, jobThreadResolve:
		s.Events.Publish(Event{Type: "comments", PR: j.PRID})
	case jobReviewSubmit:
		s.Events.Publish(Event{Type: "comments", PR: j.PRID})
		s.Events.Publish(Event{Type: "pr", PR: j.PRID})
	case jobPRPublish, jobPRText, jobPRState, jobPRMeta:
		s.Events.Publish(Event{Type: "pr", PR: j.PRID})
	}
}

// mustReconcile: before a non-idempotent create, look for an existing GitHub copy (by
// marker) when a previous attempt may have reached GitHub, or when the job was inherited
// from an earlier process. The latter covers a database restored from a backup taken
// before the job ran: the copy GitHub received afterwards is adopted, not duplicated.
func (s *Server) mustReconcile(j *job) bool {
	return j.Phase == "sent" || s.inherited(j.ID, j.CreatedAt)
}

// inherited: the job existed before this process started, so its empty phase doesn't prove
// it never reached GitHub (another process, or the database was restored from a backup).
func (s *Server) inherited(id int64, createdAt string) bool {
	s.initSync()
	if id <= s.inheritedJobs {
		return true
	}
	created, err := time.Parse("2006-01-02T15:04:05Z", createdAt)
	return err != nil || created.Before(s.syncStarted)
}

// markSent records, before a non-idempotent request, that it may reach GitHub.
func (s *Server) markSent(ctx context.Context, j *job) error {
	if j.Phase == "sent" {
		return nil
	}
	_, err := s.DB.ExecContext(context.WithoutCancel(ctx), `UPDATE sync_jobs SET phase='sent' WHERE id=?`, j.ID)
	if err == nil {
		j.Phase = "sent"
	}
	return err
}

// actorClient returns the client acting as the job's user and their recorded GitHub
// account, never anyone else.
func (s *Server) actorClient(ctx context.Context, j *job, repo Repo) (*gh.Client, error) {
	if j.Transport == transportBot {
		return s.botTransport(ctx, repo)
	}
	if s.Auth == nil {
		return nil, blocked("auth", "GitHub isn't configured")
	}
	c, err := s.Auth.ActorClient(ctx, j.ActorID, j.ActorGitHub)
	switch {
	case errors.Is(err, auth.ErrNoCredentials):
		return nil, blocked("auth", "%s needs to link their GitHub account in Unbottle again before this can be copied to GitHub", actorName(j))
	case errors.Is(err, auth.ErrIdentityChanged):
		return nil, blocked("auth", "%s's linked GitHub account changed since this was saved; it can only be sent as the original account", actorName(j))
	}
	return c, err
}

func actorName(j *job) string {
	if j.Actor != "" {
		return j.Actor
	}
	return fmt.Sprintf("user %d", j.ActorID)
}

// authorizeJob re-checks, right before anything is sent, that the job's actor may still
// make this change: the repository is still in the tenant the change was made in, the
// actor is still an active member of it, still linked to the same GitHub account, and still
// has the repository permission the change needs. A revocation blocks the job; when access
// can't be verified (beyond the outage leases) it waits instead of sending.
func (s *Server) authorizeJob(ctx context.Context, j *job) error {
	var repo Repo
	var err error
	if repo, err = s.loadRepo(ctx, "id=(SELECT repo_id FROM prs WHERE id=?)", j.PRID); err != nil {
		return nil // PR gone: the handler has nothing to do
	}
	if j.TenantID != repo.TenantID {
		return blocked("denied", "this change was saved in another workspace than the repository's")
	}
	var kind, status string
	s.DB.QueryRowContext(ctx, `SELECT kind, status FROM tenants WHERE id=?`, repo.TenantID).Scan(&kind, &status)
	if kind == "quarantine" || status != "active" {
		return &retryError{msg: "the repository's workspace is quarantined or disabled; waiting for an operator", after: time.Hour}
	}
	if j.DestRepoID != 0 && repo.GitHubRepoID != j.DestRepoID {
		// An operator bound the repository to another GitHub repository after this was
		// saved: it is never copied somewhere it wasn't written for.
		return blocked("denied", "the repository was bound to a different GitHub repository after this change was saved; it won't be sent there")
	}
	if s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev {
		return nil
	}
	if j.ActorID == 0 {
		return blocked("auth", "this change has no verified author in Unbottle; discard it, or have its author redo it")
	}
	id, err := s.Auth.ActorIdentity(ctx, j.ActorID, j.TenantID)
	switch {
	case errors.Is(err, auth.ErrIdentityUnverified):
		return &retryError{msg: "waiting to verify " + actorName(j) + "'s workspace access", after: 5 * time.Minute}
	case err != nil:
		return blocked("denied", "%s no longer has access to this workspace", actorName(j))
	}
	if j.Transport == transportBot {
		return s.authorizeBotJob(ctx, j, repo, id)
	}
	if id.User.GitHubID == 0 || id.GH == nil {
		return blocked("auth", "%s needs to link their GitHub account in Unbottle again before this can be copied to GitHub", actorName(j))
	}
	if j.ActorGitHub != 0 && id.User.GitHubID != j.ActorGitHub {
		return blocked("auth", "%s's linked GitHub account changed since this was saved; it can only be sent as the original account", actorName(j))
	}
	actorCtx := auth.WithIdentity(ctx, id)
	// A cached permission can support local review during an outage, but is not proof
	// that today's owner/name still identifies the destination of this queued record.
	if repo, err = s.verifyRepoIdentity(actorCtx, repo); err != nil {
		switch {
		case errors.Is(err, errRepoIdentity), isNotFound(err):
			return blocked("denied", "GitHub could not confirm the original repository for this change")
		case gh.Classify(err).Status == 401:
			return blocked("auth", "%s needs to link their GitHub account in Unbottle again", actorName(j))
		default:
			// Preserve GitHub's failure classification and Retry-After so finishJob
			// also records the outage and informs clients using stored access.
			return err
		}
	}
	p, err := s.permission(actorCtx, repo)
	if err != nil {
		if isHTTP(err, 503) {
			return &retryError{msg: "waiting to verify " + actorName(j) + "'s repository access", after: time.Minute}
		}
		if isHTTP(err, 401) {
			return blocked("auth", "%s needs to link their GitHub account in Unbottle again", actorName(j))
		}
		return err
	}
	need := permRead
	switch j.Kind {
	case jobPRPublish, jobPRText, jobPRState, jobPRMeta:
		need = permWrite
		var author int64
		s.DB.QueryRowContext(ctx, `SELECT author_id FROM prs WHERE id=?`, j.PRID).Scan(&author)
		if author == j.ActorID && j.Kind != jobPRMeta {
			need = permRead // GitHub lets people edit and close their own PRs
		}
	}
	if p < need {
		s.audit(auth.WithIdentity(ctx, id), "sync.job_denied", fmt.Sprintf("job:%d", j.ID), map[string]any{"kind": j.Kind, "need": need.String(), "have": p.String()})
		return blocked("denied", "%s no longer has %s access to %s", actorName(j), need.String(), repoLabel(repo))
	}
	return nil
}

// authorizeBotJob re-checks a change the bot will send. The bot only transports: the
// actor must still be an active member (checked by the caller) with the repository
// permission the change needs under the repository's own authority (a local grant, or
// their own GitHub permission), and the bot must confirm the destination is still the
// recorded GitHub repository. The actor's GitHub account isn't needed for a local-authority
// repository. Because GitHub only sees the bot, the local check is the whole gate, so
// changes GitHub would restrict (resolving others' threads, editing others' PRs,
// publishing) need write access here.
func (s *Server) authorizeBotJob(ctx context.Context, j *job, repo Repo, id *auth.Identity) error {
	if j.Kind == jobViewed {
		return blocked("rejected", "viewed state is personal on GitHub; the bot can't set it for %s", actorName(j))
	}
	if _, err := s.botTransport(ctx, repo); err != nil {
		return err
	}
	if _, err := s.verifyRepoIdentity(ctx, repo); err != nil {
		switch {
		case errors.Is(err, errRepoIdentity), isNotFound(err):
			return blocked("denied", "the GitHub bot could not confirm the original repository for this change")
		case gh.Classify(err).Status == 401:
			return &retryError{msg: "the GitHub bot's credentials were refused; waiting for an operator", after: 10 * time.Minute}
		}
		return err
	}
	p, err := s.permission(auth.WithIdentity(ctx, id), repo)
	if err != nil {
		if isHTTP(err, 503) {
			return &retryError{msg: "waiting to verify " + actorName(j) + "'s repository access", after: time.Minute}
		}
		if isHTTP(err, 401) {
			return blocked("auth", "%s needs to link their GitHub account in Unbottle again", actorName(j))
		}
		return err
	}
	need := permRead
	var prAuthor int64
	s.DB.QueryRowContext(ctx, `SELECT author_id FROM prs WHERE id=?`, j.PRID).Scan(&prAuthor)
	switch j.Kind {
	case jobPRPublish, jobPRMeta:
		need = permWrite
	case jobPRText, jobPRState:
		if prAuthor != j.ActorID {
			need = permWrite
		}
	case jobThreadResolve, jobCommentEdit, jobCommentDelete:
		var author int64
		s.DB.QueryRowContext(ctx, `SELECT author_id FROM comments WHERE id=?`, entityID(j.Entity)).Scan(&author)
		if author != j.ActorID && !(j.Kind == jobThreadResolve && prAuthor == j.ActorID) {
			need = permWrite
		}
	}
	if p < need {
		s.audit(auth.WithIdentity(ctx, id), "sync.job_denied", fmt.Sprintf("job:%d", j.ID), map[string]any{"kind": j.Kind, "need": need.String(), "have": p.String(), "transport": transportBot})
		return blocked("denied", "%s no longer has %s access to %s", actorName(j), need.String(), repoLabel(repo))
	}
	return nil
}

// botTransport returns the bot's client for repo's GitHub repository. Without one (no
// GitHub App installation or bot token for it) the job waits for an operator.
func (s *Server) botTransport(ctx context.Context, repo Repo) (*gh.Client, error) {
	var c *gh.Client
	if s.Bot != nil && repo.GitHubOwner != "" {
		c = s.Bot(ctx, repo.GitHubOwner, repo.GitHubRepo)
	}
	if c == nil {
		return nil, &retryError{msg: fmt.Sprintf("the GitHub bot has no access to %s/%s; waiting for an operator to install it", repo.GitHubOwner, repo.GitHubRepo), after: 10 * time.Minute}
	}
	return c, nil
}

// requeueForActor resumes jobs blocked on a user's credentials once they sign in or link
// GitHub again. Dispatch re-checks everything, including the GitHub account.
func (s *Server) requeueForActor(ctx context.Context, uid int64) {
	rows, err := s.DB.QueryContext(ctx, `UPDATE sync_jobs SET state='queued', run_after=?, block_reason='', updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		WHERE state='blocked' AND block_reason='auth' AND actor_id=? RETURNING pr_id`, nowMS(), uid)
	if err != nil {
		slog.Warn("resume sync jobs after sign-in", "user", uid, "err", err)
		return
	}
	prs := map[int64]bool{}
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		prs[id] = true
	}
	rows.Close()
	for id := range prs {
		s.afterEnqueue(id)
	}
}

// --- GitHub reachability ---

// ghHealth remembers whether GitHub answered recently, so requests stop waiting on it during
// an outage and the UI can say so.
type ghHealth struct {
	mu          sync.Mutex
	lastOK      time.Time
	lastFailure time.Time
	lastErr     string
}

const ghDownFor = 30 * time.Second

func (s *Server) ghOK() {
	s.gh.mu.Lock()
	s.gh.lastOK = time.Now()
	s.gh.mu.Unlock()
}

func (s *Server) ghFailed(err error) {
	s.gh.mu.Lock()
	s.gh.lastFailure, s.gh.lastErr = time.Now(), err.Error()
	s.gh.mu.Unlock()
}

// ghDown: the last GitHub call failed transiently within ghDownFor and nothing has worked
// since. Callers skip optional GitHub calls and use what Unbottle has.
func (s *Server) ghDown() bool {
	s.gh.mu.Lock()
	defer s.gh.mu.Unlock()
	return !s.gh.lastFailure.IsZero() && s.gh.lastFailure.After(s.gh.lastOK) && time.Since(s.gh.lastFailure) < ghDownFor
}

// --- Status for people and agents ---

// SyncState is how far one Unbottle object has got to GitHub.
type SyncState struct {
	State       string `json:"state"` // queued | syncing | blocked | synced | local
	Error       string `json:"error,omitempty"`
	Reason      string `json:"reason,omitempty"` // for blocked: auth | denied | rejected | conflict
	Job         int64  `json:"job,omitempty"`
	Attempts    int    `json:"attempts,omitempty"`
	NextAttempt string `json:"nextAttempt,omitempty"`
}

func rank(state string) int {
	switch state {
	case "blocked":
		return 3
	case "syncing":
		return 2
	case "queued":
		return 1
	}
	return 0
}

func jobState(j job) *SyncState {
	st := &SyncState{State: j.State, Error: j.LastError, Job: j.ID, Attempts: j.Attempts}
	switch j.State {
	case "running":
		st.State = "syncing"
	case "blocked":
		st.Reason = j.BlockReason
	case "held":
		// Saved for GitHub, copied when the PR is published.
		st.State = "local"
	case "queued":
		if j.RunAfter > nowMS() {
			st.NextAttempt = time.UnixMilli(j.RunAfter).UTC().Format(time.RFC3339)
		}
	}
	return st
}

// openJobs lists a PR's unfinished jobs with the entities they change.
func (s *Server) openJobs(ctx context.Context, prID int64) ([]job, map[string][]int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT j.id, j.kind, j.entity, j.actor, j.state, j.phase, j.attempts, j.run_after, j.last_error, j.block_reason, j.created_at, j.updated_at, j.actor_id,
		COALESCE((SELECT group_concat(key, ' ') FROM sync_job_keys k WHERE k.job_id=j.id AND k.subject=1), '')
		FROM sync_jobs j WHERE j.pr_id=? AND j.state IN `+openStates+` ORDER BY j.id`, prID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []job
	subjects := map[string][]int{}
	for rows.Next() {
		var j job
		var keys string
		if err := rows.Scan(&j.ID, &j.Kind, &j.Entity, &j.Actor, &j.State, &j.Phase, &j.Attempts, &j.RunAfter, &j.LastError, &j.BlockReason, &j.CreatedAt, &j.UpdatedAt, &j.ActorID, &keys); err != nil {
			return nil, nil, err
		}
		j.PRID = prID
		for _, k := range strings.Fields(keys) {
			subjects[k] = append(subjects[k], len(out))
		}
		out = append(out, j)
	}
	return out, subjects, rows.Err()
}

// entityStates maps entity keys to their most serious unfinished sync state.
func (s *Server) entityStates(ctx context.Context, prID int64) (map[string]*SyncState, error) {
	jobs, subjects, err := s.openJobs(ctx, prID)
	if err != nil {
		return nil, err
	}
	out := map[string]*SyncState{}
	for k, idx := range subjects {
		var best *SyncState
		for _, i := range idx {
			st := jobState(jobs[i])
			if best == nil || rank(st.State) > rank(best.State) {
				best = st
			}
		}
		out[k] = best
	}
	return out, nil
}

// PRSync summarises a PR's synchronization with GitHub, both directions.
type PRSync struct {
	Mirrored bool `json:"mirrored"` // changes are copied to GitHub
	Queued   int  `json:"queued"`
	Syncing  int  `json:"syncing"`
	Blocked  int  `json:"blocked"`
	// Held: saved review work copied once the PR is published.
	Held      int    `json:"held"`
	LastError string `json:"lastError,omitempty"`
	// LastPushedAt is when a change last reached GitHub; PulledAt when GitHub was last read.
	LastPushedAt string     `json:"lastPushedAt,omitempty"`
	PulledAt     string     `json:"pulledAt,omitempty"`
	PullError    string     `json:"pullError,omitempty"`
	GitHubDown   bool       `json:"githubDown,omitempty"`
	Publish      *SyncState `json:"publish,omitempty"`
	Jobs         []JobInfo  `json:"jobs"`
}

type JobInfo struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	Entity      string `json:"entity,omitempty"`
	Actor       string `json:"actor"`
	ActorID     int64  `json:"actorId,omitempty"` // stable local account the job acts for
	State       string `json:"state"`
	Error       string `json:"error,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Attempts    int    `json:"attempts"`
	NextAttempt string `json:"nextAttempt,omitempty"`
	CreatedAt   string `json:"createdAt"`
	UpdatedAt   string `json:"updatedAt"`
	// Waiting: held back by an earlier job on the same object rather than failing itself.
	Waiting bool `json:"waiting,omitempty"`
}

func (s *Server) prSync(ctx context.Context, p PR, repo Repo) (PRSync, error) {
	out := PRSync{Mirrored: s.mirrored(ctx, s.DB, p, repo), Jobs: []JobInfo{}, GitHubDown: s.ghDown()}
	jobs, _, err := s.openJobs(ctx, p.ID)
	if err != nil {
		return out, err
	}
	blockedKeys := map[string]bool{}
	for _, j := range jobs {
		st := jobState(j)
		info := JobInfo{ID: j.ID, Kind: j.Kind, Entity: j.Entity, Actor: j.Actor, ActorID: j.ActorID, State: st.State, Error: st.Error, Reason: st.Reason,
			Attempts: j.Attempts, NextAttempt: st.NextAttempt, CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt}
		switch st.State {
		case "queued":
			out.Queued++
			if j.Attempts == 0 && blockedKeys[j.Entity] {
				info.Waiting = true
			}
		case "syncing":
			out.Syncing++
		case "blocked":
			out.Blocked++
			blockedKeys[j.Entity] = true
		case "local":
			out.Held++
			info.State = "held"
		}
		if st.Error != "" && (out.LastError == "" || st.State == "blocked") {
			out.LastError = st.Error
		}
		if j.Kind == jobPRPublish {
			out.Publish = st
		}
		out.Jobs = append(out.Jobs, info)
	}
	s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(done_at),'') FROM sync_jobs WHERE pr_id=? AND state='done'`, p.ID).Scan(&out.LastPushedAt)
	s.DB.QueryRowContext(ctx, `SELECT pulled_at, error FROM pr_sync WHERE pr_id=?`, p.ID).Scan(&out.PulledAt, &out.PullError)
	return out, nil
}

func (s *Server) getPRSync(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	st, err := s.prSync(r.Context(), p, repo)
	if err != nil {
		return err
	}
	return ok(w, st)
}

// loadJobFor finds a job and checks the caller may act on it: anyone who can read the PR
// may retry or discard their own work; other people's needs write access to the repo.
func (s *Server) loadJobFor(ctx context.Context, id int64) (job, error) {
	var j job
	err := s.DB.QueryRowContext(ctx, `SELECT id, kind, pr_id, entity, actor, state, phase, attempts, actor_id, tenant_id FROM sync_jobs WHERE id=?`, id).
		Scan(&j.ID, &j.Kind, &j.PRID, &j.Entity, &j.Actor, &j.State, &j.Phase, &j.Attempts, &j.ActorID, &j.TenantID)
	if err != nil {
		return j, errf(404, "sync job not found")
	}
	_, repo, err := s.openPR(ctx, j.PRID, false)
	if err != nil {
		return j, errf(404, "sync job not found")
	}
	if j.ActorID == 0 || j.ActorID != userIDOf(ctx) {
		if err := s.canWrite(ctx, repo); err != nil {
			return j, errf(403, "only %s or someone with write access can change this sync job", j.Actor)
		}
	}
	return j, nil
}

func (s *Server) retryJob(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "jid")
	if err != nil {
		return err
	}
	j, err := s.loadJobFor(r.Context(), id)
	if err != nil {
		return err
	}
	if err := s.retryJobNow(r.Context(), j); err != nil {
		return err
	}
	s.audit(r.Context(), "sync.job_retried", fmt.Sprintf("job:%d", j.ID), map[string]any{"kind": j.Kind, "pr": j.PRID, "actor": j.ActorID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) retryJobNow(ctx context.Context, j job) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE sync_jobs SET state='queued', run_after=?, block_reason='', updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		WHERE id=? AND state IN ('queued','blocked')`, nowMS(), j.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if j.State == "held" {
			return errf(409, "this change is copied to GitHub when the PR is published")
		}
		return errf(409, "sync job is %s", j.State)
	}
	s.afterEnqueue(j.PRID)
	return nil
}

// discardJob stops copying one change to GitHub. The Unbottle data stays as it is; for an
// edit, the next pull from GitHub may then bring GitHub's version back.
func (s *Server) discardJob(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "jid")
	if err != nil {
		return err
	}
	j, err := s.loadJobFor(r.Context(), id)
	if err != nil {
		return err
	}
	res, err := s.DB.ExecContext(r.Context(), `UPDATE sync_jobs SET state='cancelled', updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now'), done_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
		WHERE id=? AND state IN ('queued','blocked','held')`, j.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errf(409, "sync job is %s and can't be discarded", j.State)
	}
	if j.Kind == jobReviewSubmit {
		// Comments posted separately as part of the review stop with it.
		s.DB.ExecContext(r.Context(), `UPDATE sync_jobs SET state='cancelled', updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now'), done_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
			WHERE state IN ('queued','blocked','held') AND id IN (SELECT job_id FROM sync_job_keys WHERE key=? AND subject=0)`, j.Entity)
	}
	if j.Kind == jobPRPublish {
		// Not publishing after all: what waited for it is kept until a later publication,
		// which releases it (it no longer waits on this one's key).
		s.DB.ExecContext(r.Context(), `UPDATE sync_jobs SET state='held', block_reason='', updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
			WHERE pr_id=? AND state IN ('queued','blocked') AND kind<>?`, j.PRID, jobPRPublish)
		s.DB.ExecContext(r.Context(), `DELETE FROM sync_job_keys WHERE key=? AND subject=0
			AND job_id IN (SELECT id FROM sync_jobs WHERE pr_id=? AND state='held')`, fmt.Sprintf("pr:%d", j.PRID), j.PRID)
	}
	slog.Info("sync job discarded", "job", j.ID, "kind", j.Kind, "pr", j.PRID, "by", userIDOf(r.Context()))
	s.audit(r.Context(), "sync.job_discarded", fmt.Sprintf("job:%d", j.ID), map[string]any{"kind": j.Kind, "pr": j.PRID, "actor": j.ActorID})
	s.afterEnqueue(j.PRID)
	s.publishJobDone(&j)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// syncOverview is the caller's view of synchronization across Unbottle.
func (s *Server) syncOverview(w http.ResponseWriter, r *http.Request) error {
	me := userIDOf(r.Context())
	out := map[string]any{"githubConfigured": s.githubConfigured(), "githubDown": s.ghDown(), "accessGraceHours": s.accessGrace().Hours()}
	s.gh.mu.Lock()
	if !s.gh.lastFailure.IsZero() && s.gh.lastFailure.After(s.gh.lastOK) {
		out["githubError"] = s.gh.lastErr
		out["githubErrorAt"] = s.gh.lastFailure.UTC().Format(time.RFC3339)
	}
	if !s.gh.lastOK.IsZero() {
		out["githubOkAt"] = s.gh.lastOK.UTC().Format(time.RFC3339)
	}
	s.gh.mu.Unlock()
	var queued, blockedN int
	s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FILTER (WHERE state IN ('queued','running')), COUNT(*) FILTER (WHERE state='blocked') FROM sync_jobs WHERE actor_id=? AND actor_id<>0`, me).Scan(&queued, &blockedN)
	out["mine"] = map[string]int{"pending": queued, "blocked": blockedN}
	if id, ok := auth.FromContext(r.Context()); ok {
		out["githubSessionStale"] = id.GHStale
		if a := s.degradedAccess(id.User.ID); !a.IsZero() {
			out["accessVerifiedAt"] = a.UTC().Format(time.RFC3339)
		}
	}
	return ok(w, out)
}
