package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

// Inbound synchronization: GitHub -> Unbottle. Webhooks record durable tasks (inbound_tasks)
// instead of doing the work in the request, and a reconciler runs them, retrying with
// backoff. Besides webhooks, every open PR known to Unbottle is re-read periodically, and
// each linked repository's open PRs are listed periodically to discover PRs opened or
// reopened while a webhook was missed (and ones closed there). Missed or undeliverable
// webhooks therefore only delay changes. Freshness is kept in pr_sync and repo_sync.
//
// Pulls never discard Unbottle work: rows with a local change still waiting to sync keep
// the local version, deletions are only inferred from complete listings, tombstones stay
// deleted, and GitHub copies carrying an Unbottle marker are matched to their original
// instead of being imported again.

// DefaultPullInterval is how often open PRs are re-read from GitHub without a webhook.
const DefaultPullInterval = 10 * time.Minute

const (
	inboundTick     = 15 * time.Second
	inboundBatch    = 20
	inboundTimeout  = 90 * time.Second
	jobRetention    = 14 * 24 * time.Hour
	maxInboundDelay = 30 * time.Minute
)

func (s *Server) pullInterval() time.Duration {
	if s.PullInterval == 0 {
		return DefaultPullInterval
	}
	return s.PullInterval
}

// noteInbound records (or brings forward) a durable inbound task.
func (s *Server) noteInbound(ctx context.Context, key string, repoID int64, number int) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO inbound_tasks(key, repo_id, number, due_at) VALUES(?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET due_at=MIN(due_at, excluded.due_at)`, key, repoID, number, nowMS())
	if err == nil {
		select {
		case s.inboundKick <- struct{}{}:
		default:
		}
	}
	return err
}

func (s *Server) reconcileLoop(ctx context.Context) {
	t := time.NewTicker(inboundTick)
	defer t.Stop()
	for {
		s.ReconcileOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.inboundKick:
		}
	}
}

// ReconcileOnce schedules stale PRs and runs due inbound tasks. Exported for tests.
func (s *Server) ReconcileOnce(ctx context.Context) {
	s.initSync()
	if s.pullInterval() > 0 {
		s.scheduleStale(ctx)
		s.scheduleDiscovery(ctx)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT key, repo_id, number, attempts FROM inbound_tasks WHERE due_at<=? ORDER BY due_at LIMIT ?`, nowMS(), inboundBatch)
	if err != nil {
		slog.Error("inbound tasks", "err", err)
		return
	}
	type task struct {
		key      string
		repo     int64
		number   int
		attempts int
	}
	var tasks []task
	for rows.Next() {
		var t task
		rows.Scan(&t.key, &t.repo, &t.number, &t.attempts)
		tasks = append(tasks, t)
	}
	rows.Close()
	for _, t := range tasks {
		if ctx.Err() != nil {
			return
		}
		tctx, cancel := context.WithTimeout(ctx, inboundTimeout)
		err := s.runInbound(tctx, t.key, t.repo, t.number)
		cancel()
		if err == nil {
			s.DB.ExecContext(ctx, `DELETE FROM inbound_tasks WHERE key=? AND due_at<=?`, t.key, nowMS())
			continue
		}
		wait := backoff(t.attempts + 1)
		f := gh.Classify(err)
		if f.After > wait {
			wait = f.After
		}
		var ue *url.Error
		if f.Retry && (f.Status > 0 || errors.As(err, &ue)) {
			s.ghFailed(err) // GitHub itself didn't answer: say so in the UI
		}
		if wait > maxInboundDelay {
			wait = maxInboundDelay
		}
		slog.Warn("inbound sync failed; will retry", "task", t.key, "in", wait.Round(time.Second), "err", err)
		s.DB.ExecContext(ctx, `UPDATE inbound_tasks SET attempts=attempts+1, last_error=?, due_at=? WHERE key=?`, err.Error(), nowMS()+wait.Milliseconds(), t.key)
	}
	cutoff := time.Now().Add(-jobRetention).UTC().Format("2006-01-02T15:04:05Z")
	s.DB.ExecContext(ctx, `DELETE FROM sync_jobs WHERE state IN ('done','cancelled') AND done_at<>'' AND done_at<?`, cutoff)
}

// scheduleStale queues a pull for open GitHub PRs not read within the pull interval.
func (s *Server) scheduleStale(ctx context.Context) {
	cutoff := time.Now().Add(-s.pullInterval()).UTC().Format("2006-01-02T15:04:05Z")
	rows, err := s.DB.QueryContext(ctx, `SELECT p.repo_id, p.github_number FROM prs p JOIN repos r ON r.id=p.repo_id
		LEFT JOIN pr_sync ps ON ps.pr_id=p.id
		WHERE p.state='open' AND p.github_number>0 AND r.github_owner<>'' AND COALESCE(NULLIF(ps.attempted_at,''), '0')<?
		ORDER BY COALESCE(ps.attempted_at,'') LIMIT ?`, cutoff, inboundBatch)
	if err != nil {
		return
	}
	type due struct {
		repo int64
		n    int
	}
	var ds []due
	for rows.Next() {
		var d due
		rows.Scan(&d.repo, &d.n)
		ds = append(ds, d)
	}
	rows.Close()
	for _, d := range ds {
		s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO inbound_tasks(key, repo_id, number, due_at) VALUES(?,?,?,?)`,
			fmt.Sprintf("pr:%d:%d", d.repo, d.n), d.repo, d.n, nowMS())
	}
}

// scheduleDiscovery queues a listing of open PRs for linked repositories not listed within
// the pull interval: one paged API call per repository per interval. A failing listing
// keeps its backoff in inbound_tasks, so restarts don't hammer GitHub.
func (s *Server) scheduleDiscovery(ctx context.Context) {
	cutoff := time.Now().Add(-s.pullInterval()).UTC().Format("2006-01-02T15:04:05Z")
	rows, err := s.DB.QueryContext(ctx, `SELECT r.id FROM repos r LEFT JOIN repo_sync rs ON rs.repo_id=r.id
		WHERE r.github_owner<>'' AND r.identity_conflict='' AND COALESCE(NULLIF(rs.attempted_at,''), '0')<?
		ORDER BY COALESCE(rs.attempted_at,'') LIMIT ?`, cutoff, inboundBatch)
	if err != nil {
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
		s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO inbound_tasks(key, repo_id, number, due_at) VALUES(?,?,0,?)`, fmt.Sprintf("list:%d", id), id, nowMS())
	}
}

// discoverPRs lists the repository's open PRs on GitHub and queues a pull for each one
// Unbottle doesn't have open: new, or reopened there. Open PRs GitHub no longer lists
// (closed or merged there) are queued too. Pulls import, update and adopt as usual.
func (s *Server) discoverPRs(ctx context.Context, client *gh.Client, repo Repo) error {
	prs, err := client.ListOpenPRs(ctx, repo.GitHubOwner, repo.GitHubRepo)
	if err != nil {
		return err
	}
	open := map[int]bool{}
	var due []int
	for _, gp := range prs {
		open[gp.Number] = true
		var state string
		err := s.DB.QueryRowContext(ctx, `SELECT state FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, gp.Number).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && state != "open") {
			due = append(due, gp.Number)
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT github_number FROM prs WHERE repo_id=? AND state='open' AND github_number>0`, repo.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var n int
		rows.Scan(&n)
		if !open[n] {
			due = append(due, n)
		}
	}
	rows.Close()
	for _, n := range due {
		s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO inbound_tasks(key, repo_id, number, due_at) VALUES(?,?,?,?)`, fmt.Sprintf("pr:%d:%d", repo.ID, n), repo.ID, n, nowMS())
	}
	if len(due) > 0 {
		slog.Info("periodic reconciliation found PRs to pull", "repo", repo.Name, "prs", due)
		select {
		case s.inboundKick <- struct{}{}:
		default:
		}
	}
	return nil
}

func (s *Server) noteListed(repoID int64, err error) {
	var prevListed, prevErr string
	var tenantID int64
	s.DB.QueryRow(`SELECT COALESCE(rs.listed_at,''), COALESCE(rs.error,''), r.tenant_id FROM repos r LEFT JOIN repo_sync rs ON rs.repo_id=r.id WHERE r.id=?`, repoID).Scan(&prevListed, &prevErr, &tenantID)
	now := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	if err != nil {
		s.DB.Exec(`INSERT INTO repo_sync(repo_id, attempted_at, error) VALUES(?,?,?)
			ON CONFLICT(repo_id) DO UPDATE SET attempted_at=excluded.attempted_at, error=excluded.error`, repoID, now, err.Error())
		if tenantID > 0 && prevListed == "" && prevErr != err.Error() {
			s.Events.Publish(Event{Type: "repos", Tenant: tenantID})
		}
		return
	}
	s.ghOK()
	s.DB.Exec(`INSERT INTO repo_sync(repo_id, listed_at, attempted_at, error) VALUES(?,?,?,'')
		ON CONFLICT(repo_id) DO UPDATE SET listed_at=excluded.listed_at, attempted_at=excluded.attempted_at, error=''`, repoID, now, now)
	if tenantID > 0 && (prevListed == "" || prevErr != "") {
		s.Events.Publish(Event{Type: "repos", Tenant: tenantID})
	}
}

func (s *Server) runInbound(ctx context.Context, key string, repoID int64, number int) error {
	repo, err := s.loadRepo(ctx, "id=?", repoID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, err = s.repositoryReadContext(ctx, repo)
	if err != nil {
		s.noteListed(repo.ID, err)
		return err
	}
	// Nothing is pulled from a path that may now be a different repository (fetches check
	// this themselves).
	verify := func() error {
		var err error
		if repo, err = s.verifyRepoIdentity(ctx, repo); errors.Is(err, errRepoIdentity) {
			slog.Warn("inbound GitHub work skipped", "repo", repo.ID, "err", err)
		}
		return err
	}
	switch {
	case strings.HasPrefix(key, "fetch:"):
		return s.fetchAndRefresh(ctx, repo)
	case strings.HasPrefix(key, "list:"):
		// A configured bot, or the repository's explicitly connected account in proxy
		// mode. repositoryReadContext has rechecked that person's membership and access.
		client := s.readClient(ctx, repo, 0)
		if client == nil {
			s.noteListed(repo.ID, errors.New("no authorized GitHub connection can list this repository's PRs in the background; manual imports still work"))
			return nil
		}
		if err := verify(); err != nil {
			s.noteListed(repo.ID, err)
			if errors.Is(err, errRepoIdentity) {
				return nil
			}
			return err
		}
		err := s.discoverPRs(ctx, client, repo)
		s.noteListed(repo.ID, err)
		return err
	case strings.HasPrefix(key, "pr:"):
		var id int64
		s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, number).Scan(&id)
		client := s.readClient(ctx, repo, id)
		if client == nil {
			// Nothing can read this repo in the background (no bot, author can't sign in).
			// Recorded so the PR shows it; signed-in users can still pull manually.
			if id > 0 {
				s.notePulled(id, errors.New("no credentials can read this repository in the background"))
			}
			return nil
		}
		if err := verify(); err != nil {
			if id > 0 {
				s.notePulled(id, err)
			}
			if errors.Is(err, errRepoIdentity) {
				return nil
			}
			return err
		}
		_, err := s.pullGitHubPR(ctx, client, repo, number)
		return err
	}
	return nil
}

// readClient picks credentials for background reads: the caller's own account inside a
// request (including an explicit repository connection supplied by repositoryReadContext),
// otherwise the configured bot. Other users' credentials are never searched or borrowed.
// Reads never grant access. A
// local-authority repository's members needn't have GitHub at all, so reads for a caller
// without a linked account (already authorized by a local grant) use the bot, as the
// background reconciler would.
func (s *Server) readClient(ctx context.Context, repo Repo, prID int64) *gh.Client {
	if id, ok := auth.FromContext(ctx); ok {
		if id.GH != nil && !id.GHStale {
			return id.GH
		}
		if repo.Authority != "local" || id.GH != nil {
			return nil
		}
	}
	if s.Bot != nil && repo.GitHubOwner != "" {
		return s.Bot(ctx, repo.GitHubOwner, repo.GitHubRepo)
	}
	return nil
}

func (s *Server) fetchAndRefresh(ctx context.Context, repo Repo) error {
	if err := s.fetch(ctx, repo); err != nil {
		return err
	}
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
		if _, err := s.refresh(ctx, id, false); err != nil {
			slog.Warn("refresh", "pr", id, "err", err)
		}
	}
	return nil
}

// pullGitHubPR reads one GitHub PR into Unbottle: its fields and head (importing it if new),
// then reviews and comments. Freshness is recorded either way.
func (s *Server) pullGitHubPR(ctx context.Context, client *gh.Client, repo Repo, number int) (int, error) {
	gp, err := client.GetPR(ctx, repo.GitHubOwner, repo.GitHubRepo, number)
	if err != nil {
		var id int64
		if s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, number).Scan(&id) == nil {
			s.notePulled(id, err)
		}
		if gh.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	id, _, err := s.upsertGitHubPR(ctx, repo, gp)
	if err != nil {
		return 0, err
	}
	// Fetch when the mirror doesn't hold GitHub's head under the PR's ref: the commit may be
	// known (e.g. under a branch) while refs/pull/N/head, which an imported PR follows, isn't.
	if m, err := s.mirror(repo); err == nil && gp.HeadSHA != "" {
		var ref string
		s.DB.QueryRowContext(ctx, `SELECT head_ref FROM prs WHERE id=?`, id).Scan(&ref)
		cur, rerr := m.ResolveRef(ctx, ref)
		if !m.HasCommit(ctx, gp.HeadSHA) || (gp.State == "open" && (rerr != nil || cur != gp.HeadSHA)) {
			if err := s.fetch(ctx, repo); err != nil {
				slog.Warn("fetch for pulled PR", "pr", id, "err", err)
			}
		}
	}
	if _, err := s.refresh(ctx, id, false); err != nil {
		slog.Debug("refresh pulled PR", "pr", id, "err", err)
	}
	p, _, err := s.loadPR(ctx, id)
	if err != nil {
		return 0, err
	}
	n, err := s.pullDiscussion(ctx, client, p, repo)
	s.notePulled(id, err)
	s.Events.Publish(Event{Type: "pr", PR: id})
	return n, err
}

func (s *Server) pullDiscussion(ctx context.Context, client *gh.Client, p PR, repo Repo) (int, error) {
	n, err := s.pullReviews(ctx, client, p, repo)
	if err != nil {
		return n, err
	}
	k, err := s.pullComments(ctx, client, p, repo)
	return n + k, err
}

func (s *Server) notePulled(prID int64, err error) {
	now := time.Now().UTC().Format(time.RFC3339)
	if err != nil {
		s.DB.Exec(`INSERT INTO pr_sync(pr_id, attempted_at, error) VALUES(?,?,?)
			ON CONFLICT(pr_id) DO UPDATE SET attempted_at=excluded.attempted_at, error=excluded.error`, prID, now, err.Error())
		return
	}
	s.ghOK()
	s.DB.Exec(`INSERT INTO pr_sync(pr_id, pulled_at, attempted_at, error) VALUES(?,?,?,'')
		ON CONFLICT(pr_id) DO UPDATE SET pulled_at=excluded.pulled_at, attempted_at=excluded.attempted_at, error=''`, prID, now, now)
	s.Events.Publish(Event{Type: "sync", PR: prID})
}

// syncComments is the manual "sync now": queued outbound work is retried immediately and
// the PR is read from GitHub. A failed read leaves Unbottle's data as it is.
func (s *Server) syncComments(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if res, err := s.DB.ExecContext(ctx, `UPDATE sync_jobs SET run_after=? WHERE pr_id=? AND state='queued' AND run_after>?`, nowMS(), p.ID, nowMS()); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			s.kickSync()
		}
	}
	if p.GitHubNumber == 0 || repo.GitHubOwner == "" {
		return ok(w, map[string]int{"imported": 0})
	}
	client := s.readClient(ctx, repo, p.ID)
	if client == nil {
		return errf(400, "no GitHub credentials can read %s", repo.Name)
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	n, err := s.pullGitHubPR(pctx, client, repo, p.GitHubNumber)
	if err != nil {
		if gh.Classify(err).Retry {
			s.ghFailed(err)
		}
		return errf(502, "couldn't read from GitHub (%v); everything saved in Unbottle is unchanged", err)
	}
	return ok(w, map[string]int{"imported": n})
}

// pullComments imports comments made on github.com, rebuilds reply threads and copies
// thread resolution. Unique github_id makes it idempotent.
func (s *Server) pullComments(ctx context.Context, client *gh.Client, p PR, repo Repo) (int, error) {
	if p.GitHubNumber == 0 {
		return 0, nil
	}
	// What Unbottle had mapped before GitHub was read. GitHub's listing can only update or
	// delete these, and only if they haven't changed locally since: a comment synced, edited
	// or resolved while the listing was in flight is newer than the listing.
	type known struct {
		id       int64
		body     string
		deleted  bool
		resolved bool
	}
	before := map[int64]known{}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, github_id, body, deleted, resolved FROM comments WHERE pr_id=? AND github_id>0`, p.ID)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var k known
		var gid int64
		rows.Scan(&k.id, &gid, &k.body, &k.deleted, &k.resolved)
		before[gid] = k
	}
	rows.Close()
	cs, err := client.ListComments(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return 0, err
	}
	notDirty := "NOT " + fmt.Sprintf(dirtySQL, `'comment:'||comments.id`)
	n := 0
	seen := map[int64]bool{}
	imported := map[int64]bool{}
	for _, c := range cs {
		seen[c.ID] = true
		key, body := gh.SplitMarker(c.Body)
		if key != "" {
			// Written by Unbottle: the comment text is what follows the bot's attribution
			// line and the anchor/reply wrapper.
			body = stripTransport(stripAttribution(body))
			// One of ours: record the GitHub ID if we didn't get to (timeout, crash).
			res, err := s.DB.ExecContext(ctx, `UPDATE comments SET github_id=?, github_url=?, github_kind=?, github_via=`+fmt.Sprintf(createdViaSQL, `'comment:'||comments.id`)+` WHERE pr_id=? AND sync_key=? AND github_id=0
				AND NOT EXISTS (SELECT 1 FROM comments x WHERE x.pr_id=? AND x.github_id=?)`, c.ID, c.URL, c.Kind, p.ID, key, p.ID, c.ID)
			if err != nil {
				return n, err
			}
			if k, _ := res.RowsAffected(); k > 0 {
				continue
			}
		}
		side := c.Side
		if side == "" {
			side = "RIGHT"
		}
		var parent, review int64
		if c.InReplyTo > 0 {
			s.DB.QueryRowContext(ctx, `SELECT id FROM comments WHERE pr_id=? AND github_id=?`, p.ID, c.InReplyTo).Scan(&parent)
		}
		if c.ReviewID > 0 {
			s.DB.QueryRowContext(ctx, `SELECT id FROM pr_reviews WHERE pr_id=? AND github_id=?`, p.ID, c.ReviewID).Scan(&review)
		}
		created := c.Created.UTC().Format("2006-01-02T15:04:05Z")
		res, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO comments(pr_id, parent_id, author, body, file_path, line, side, commit_sha, github_id, github_url, github_kind, created_at, review_id, sync_key)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, p.ID, parent, c.Author, body, c.Path, c.Line, side, c.Commit, c.ID, c.URL, c.Kind, created, review, "")
		if err != nil {
			return n, err
		}
		s.bindGitHubAuthor(ctx, "comments", p.ID, c.ID, c.AuthorID)
		if k, _ := res.RowsAffected(); k > 0 {
			n++
			imported[c.ID] = true
			continue
		}
		// Existing comment: pick up edits made on github.com, unless ours is still syncing
		// or changed since the listing was requested.
		k, ok := before[c.ID]
		if !ok {
			continue
		}
		edited := ""
		if !c.Updated.IsZero() && c.Updated.Sub(c.Created) > time.Second {
			edited = c.Updated.UTC().Format(time.RFC3339)
		}
		if res, err := s.DB.ExecContext(ctx, `UPDATE comments SET body=?, edited_at=CASE WHEN ?<>'' THEN ? ELSE edited_at END
			WHERE id=? AND github_id=? AND deleted=0 AND body=? AND body<>? AND `+notDirty, body, edited, edited, k.id, c.ID, k.body, body); err == nil {
			if k, _ := res.RowsAffected(); k > 0 {
				n++
			}
		}
	}
	// Comments missing from GitHub's complete listing were deleted there.
	for gid, k := range before {
		if seen[gid] || k.deleted {
			continue
		}
		if res, err := s.DB.ExecContext(ctx, `UPDATE comments SET deleted=1, body='' WHERE id=? AND github_id=? AND deleted=0 AND body=? AND `+notDirty, k.id, gid, k.body); err == nil {
			if k, _ := res.RowsAffected(); k > 0 {
				n++
			}
		}
	}
	if threads, err := client.Threads(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber); err == nil {
		for _, t := range threads {
			if len(t.CommentIDs) == 0 {
				continue
			}
			gid := t.CommentIDs[0]
			s.DB.ExecContext(ctx, `UPDATE comments SET github_thread=? WHERE github_id=? AND pr_id=?`, t.ID, gid, p.ID)
			if k, ok := before[gid]; ok {
				s.DB.ExecContext(ctx, `UPDATE comments SET resolved=? WHERE github_id=? AND pr_id=? AND resolved=? AND `+notDirty, t.Resolved, gid, p.ID, k.resolved)
			} else if imported[gid] {
				s.DB.ExecContext(ctx, `UPDATE comments SET resolved=? WHERE github_id=? AND pr_id=?`, t.Resolved, gid, p.ID)
			}
		}
	} else {
		slog.Warn("read review threads", "pr", p.ID, "err", err)
	}
	s.Events.Publish(Event{Type: "comments", PR: p.ID})
	return n, nil
}

func (s *Server) pullReviews(ctx context.Context, client *gh.Client, p PR, repo Repo) (int, error) {
	if p.GitHubNumber == 0 {
		return 0, nil
	}
	rs, err := client.ListReviews(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, rv := range rs {
		if rv.State == "PENDING" {
			continue
		}
		key, body := gh.SplitMarker(rv.Body)
		if key != "" {
			body = stripAttribution(body)
			res, err := s.DB.ExecContext(ctx, `UPDATE pr_reviews SET github_id=?, github_url=?, github_via=`+fmt.Sprintf(createdViaSQL, `'review:'||pr_reviews.id`)+` WHERE pr_id=? AND sync_key=? AND github_id=0
				AND NOT EXISTS (SELECT 1 FROM pr_reviews x WHERE x.pr_id=? AND x.github_id=?)`, rv.ID, rv.URL, p.ID, key, p.ID, rv.ID)
			if err != nil {
				return n, err
			}
			if k, _ := res.RowsAffected(); k > 0 {
				continue
			}
		}
		at := rv.SubmittedAt.UTC().Format("2006-01-02T15:04:05Z")
		res, err := s.DB.ExecContext(ctx, `INSERT INTO pr_reviews(pr_id, author, state, body, commit_sha, github_id, github_url, submitted_at) VALUES(?,?,?,?,?,?,?,?)
			ON CONFLICT(pr_id, github_id) WHERE github_id > 0 DO UPDATE SET state=excluded.state, body=excluded.body
			WHERE (pr_reviews.state<>excluded.state OR pr_reviews.body<>excluded.body) AND pr_reviews.github_via<>'bot'`,
			p.ID, rv.Author, rv.State, body, rv.Commit, rv.ID, rv.URL, at)
		if err != nil {
			return n, err
		}
		s.bindGitHubAuthor(ctx, "pr_reviews", p.ID, rv.ID, rv.AuthorID)
		if k, _ := res.RowsAffected(); k > 0 {
			n++
		}
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return n, nil
}

// createdViaSQL is the owner (empty or "bot") of a GitHub copy adopted by marker: the
// transport of the job that created it. %s is the entity key expression.
const createdViaSQL = `COALESCE((SELECT CASE WHEN cj.transport='bot' THEN 'bot' ELSE '' END FROM sync_jobs cj JOIN sync_job_keys ck ON ck.job_id=cj.id
	WHERE ck.key=%s AND ck.subject=1 AND cj.kind IN ('comment.create','review.submit','pr.publish') ORDER BY cj.id DESC LIMIT 1), '')`

// adoptPublished matches a GitHub PR carrying an Unbottle marker to the local PR whose
// publication produced it, so an unknown publish outcome never yields a second PR row. It
// does the same catch-up as a successful publication (see published), in one transaction,
// before anything else from GitHub is applied to the PR.
func (s *Server) adoptPublished(ctx context.Context, repo Repo, p gh.PR) (int64, bool) {
	_, key := prMarker(p.Body)
	if key == "" {
		return 0, false
	}
	var id int64
	if err := s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND sync_key=? AND github_number=0`, repo.ID, key).Scan(&id); err != nil {
		return 0, false
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, false
	}
	defer tx.Rollback()
	var actor, transport string
	var actorID int64
	tx.QueryRowContext(ctx, `SELECT actor, actor_id, transport FROM sync_jobs WHERE pr_id=? AND kind=? ORDER BY id DESC LIMIT 1`, id, jobPRPublish).Scan(&actor, &actorID, &transport)
	if transport == transportBot {
		tx.ExecContext(ctx, `UPDATE prs SET github_via='bot' WHERE id=? AND github_number=0`, id)
	}
	if _, err := s.published(ctx, tx, id, repo, p, actor, actorID); err != nil {
		slog.Warn("adopt published PR", "pr", id, "err", err)
		return 0, false
	}
	var number int
	tx.QueryRowContext(ctx, `SELECT github_number FROM prs WHERE id=?`, id).Scan(&number)
	if err := tx.Commit(); err != nil || number != p.Number {
		return 0, false
	}
	slog.Info("adopted a PR whose publication outcome was unknown", "pr", id, "number", p.Number)
	s.afterEnqueue(id)
	return id, true
}

// bindGitHubAuthor records the numeric GitHub account that wrote an imported comment or
// review and, when a local account has linked (verified) that GitHub account, makes it the
// owner. Logins and emails are never used: a renamed or re-used login can't take over
// content. Content by unlinked GitHub accounts stays unowned until such a link exists
// (see auth.BindImported). Copies the bot posted keep their local author: the bot is only
// their transport author.
func (s *Server) bindGitHubAuthor(ctx context.Context, table string, prID, githubObjectID, authorGitHubID int64) {
	if authorGitHubID <= 0 || githubObjectID <= 0 || (table != "comments" && table != "pr_reviews") {
		return
	}
	s.DB.ExecContext(ctx, `UPDATE `+table+` SET author_github_id=? WHERE pr_id=? AND github_id=? AND author_github_id=0 AND github_via<>'bot'`, authorGitHubID, prID, githubObjectID)
	s.DB.ExecContext(ctx, `UPDATE `+table+` SET author_id=(SELECT id FROM users WHERE github_id=? AND status='active')
		WHERE pr_id=? AND github_id=? AND author_id=0 AND author_github_id=? AND EXISTS (SELECT 1 FROM users WHERE github_id=? AND status='active')`,
		authorGitHubID, prID, githubObjectID, authorGitHubID, authorGitHubID)
}
