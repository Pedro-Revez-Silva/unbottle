package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

type PR struct {
	ID                    int64         `json:"id"`
	Repo                  string        `json:"repo"`
	Title                 string        `json:"title"`
	Body                  string        `json:"body"`
	Author                string        `json:"author"`
	AuthorID              int64         `json:"authorId,omitempty"` // stable local account; 0 for unowned imports
	BaseRef               string        `json:"baseRef"`
	HeadRef               string        `json:"headRef"`
	BaseSHA               string        `json:"baseSha"`
	HeadSHA               string        `json:"headSha"`
	MergeBase             string        `json:"mergeBase"`
	State                 string        `json:"state"`
	Draft                 bool          `json:"draft"`
	GitHubLinked          bool          `json:"githubLinked,omitempty"`
	GitHubNumber          int           `json:"githubNumber"`
	GitHubURL             string        `json:"githubUrl"`
	CreatedAt             string        `json:"createdAt"`
	UpdatedAt             string        `json:"updatedAt"`
	TextRevision          int64         `json:"textRevision"`
	CommittedTextRevision int64         `json:"committedTextRevision,omitempty"`
	Stats                 *PRStats      `json:"stats,omitempty"`
	Revisions             []Revision    `json:"revisions,omitempty"`
	Commits               []gitx.Commit `json:"commits,omitempty"`
	LastReviewed          string        `json:"lastReviewed,omitempty"`
	Meta                  gh.Meta       `json:"meta"`
	Sync                  *PRSync       `json:"sync,omitempty"`
	// Permission is the current viewer's repository permission, on the detail response.
	// It guides controls only; every mutation independently enforces server access.
	Permission string       `json:"permission,omitempty"`
	Change     *prChangeOut `json:"change,omitempty"`

	stored storedPRStats
}

type PRStats struct {
	Files    int `json:"files"`
	Adds     int `json:"adds"`
	Dels     int `json:"dels"`
	Comments int `json:"comments"`
	Media    int `json:"media"`
}

type Revision struct {
	HeadSHA string `json:"headSha"`
	BaseSHA string `json:"baseSha"`
	SeenAt  string `json:"seenAt"`
}

const prCols = `p.id, r.name, p.title, p.body, p.author, p.base_ref, p.head_ref, p.base_sha, p.head_sha, p.merge_base, p.state, p.draft, p.github_number, p.github_url, p.created_at, p.updated_at, p.meta, p.author_id, p.text_revision, p.stats_files, p.stats_adds, p.stats_dels, p.stats_sha`

func scanPR(sc interface{ Scan(...any) error }) (PR, error) {
	var p PR
	var meta string
	err := sc.Scan(&p.ID, &p.Repo, &p.Title, &p.Body, &p.Author, &p.BaseRef, &p.HeadRef, &p.BaseSHA, &p.HeadSHA, &p.MergeBase, &p.State, &p.Draft, &p.GitHubNumber, &p.GitHubURL, &p.CreatedAt, &p.UpdatedAt, &meta, &p.AuthorID, &p.TextRevision,
		&p.stored.files, &p.stored.adds, &p.stored.dels, &p.stored.sha)
	p.Meta = parseMeta(meta)
	return p, err
}

func (s *Server) loadPR(ctx context.Context, id int64) (PR, Repo, error) {
	p, err := scanPR(s.DB.QueryRowContext(ctx, `SELECT `+prCols+` FROM prs p JOIN repos r ON r.id=p.repo_id WHERE p.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, Repo{}, errf(404, "PR not found")
	}
	if err != nil {
		return p, Repo{}, err
	}
	repo, err := s.loadRepo(ctx, "id=(SELECT repo_id FROM prs WHERE id=?)", id)
	return p, repo, err
}

// prFromPath loads the PR named in the URL, hiding it from users who can't read its repo
// on GitHub and requiring write access for anything but reads.
func (s *Server) prFromPath(r *http.Request) (PR, Repo, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return PR{}, Repo{}, err
	}
	return s.openPR(r.Context(), id, needsWrite(r))
}

// openPR loads a PR for the caller in ctx, applying the same access rules as the REST API.
func (s *Server) openPR(ctx context.Context, id int64, write bool) (PR, Repo, error) {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil {
		return p, repo, err
	}
	check := s.canRead
	if write {
		check = s.canWrite
	}
	if err := check(ctx, repo); err != nil {
		if isHTTP(err, 404) {
			return PR{}, Repo{}, errf(404, "PR not found")
		}
		return PR{}, Repo{}, err
	}
	return p, repo, nil
}

// needsWrite: reads need read access. Writes need write access, except review actions
// (comments, reviews, viewed state, attaching media, walkthrough proposals), which
// GitHub-style permissions allow anyone who can read the repo.
func needsWrite(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return false
	}
	switch tail := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]; tail {
	case "comments", "reviews", "viewed", "reviewed", "sync-comments", "refresh", "media", "compare", "proposals":
		return false
	}
	return true
}

func (s *Server) listPRs(w http.ResponseWriter, r *http.Request) error {
	out, err := s.listPRsFor(r.Context(), r.URL.Query().Get("state"), r.URL.Query().Get("repo"))
	if err != nil {
		return err
	}
	return ok(w, out)
}

// listPRsFor lists PRs the caller can read. state "" or "all" means any state.
func (s *Server) listPRsFor(ctx context.Context, state, repoName string) ([]PR, error) {
	readable, err := s.readableRepoIDs(ctx)
	if err != nil {
		return nil, err
	}
	caller, _ := auth.FromContext(ctx)
	if caller == nil {
		return []PR{}, nil
	}
	q := `SELECT ` + prCols + `, p.repo_id, r.github_owner,
		(SELECT COUNT(*) FROM comments c WHERE c.pr_id=p.id AND (c.pending=0 OR c.author_id=?)),
		(SELECT COUNT(*) FROM media m WHERE m.pr_id=p.id)
		FROM prs p JOIN repos r ON r.id=p.repo_id`
	args := []any{caller.User.ID, caller.Tenant.ID}
	where := []string{"r.tenant_id=?"}
	if state != "" && state != "all" {
		where = append(where, "p.state=?")
		args = append(args, state)
	}
	if repoName != "" {
		where = append(where, "r.name=?")
		args = append(args, repoName)
	}
	q += " WHERE " + strings.Join(where, " AND ")
	q += " ORDER BY p.updated_at DESC LIMIT 500"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PR{}
	var missing []statsBackfill
	for rows.Next() {
		var p PR
		var repoID int64
		var ghOwner, meta string
		st := &PRStats{}
		if err := rows.Scan(&p.ID, &p.Repo, &p.Title, &p.Body, &p.Author, &p.BaseRef, &p.HeadRef, &p.BaseSHA, &p.HeadSHA, &p.MergeBase, &p.State, &p.Draft, &p.GitHubNumber, &p.GitHubURL, &p.CreatedAt, &p.UpdatedAt, &meta, &p.AuthorID, &p.TextRevision,
			&p.stored.files, &p.stored.adds, &p.stored.dels, &p.stored.sha, &repoID, &ghOwner, &st.Comments, &st.Media); err != nil {
			return nil, err
		}
		p.GitHubLinked = ghOwner != ""
		p.Meta = parseMeta(meta)
		if !readable[repoID] {
			continue
		}
		p.Stats = st
		p.Body = ""
		p.applyStoredStats(st)
		if p.statsMissing() {
			missing = append(missing, statsBackfill{p, repoID})
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	s.backfillPRStats(ctx, missing)
	return out, nil
}

type createPRIn struct {
	Repo      string   `json:"repo"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	BaseRef   string   `json:"baseRef"`
	HeadRef   string   `json:"headRef"`
	Publish   bool     `json:"publish"`
	Draft     bool     `json:"draft"`
	Reviewers []string `json:"reviewers"`
	Assignees []string `json:"assignees"`
	Labels    []string `json:"labels"`
}

func (s *Server) createPR(w http.ResponseWriter, r *http.Request) error {
	var in createPRIn
	if err := decode(r, &in); err != nil {
		return err
	}
	p, err := s.createPRFor(r.Context(), in)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, p)
}

func (s *Server) createPRFor(ctx context.Context, in createPRIn) (PR, error) {
	if in.Repo == "" || in.HeadRef == "" || strings.TrimSpace(in.Title) == "" {
		return PR{}, errf(400, "repo, title and headRef are required")
	}
	repo, err := s.repoNamed(ctx, in.Repo)
	if err != nil {
		return PR{}, errf(404, "repo %q not found", in.Repo)
	}
	if err := s.canWrite(ctx, repo); err != nil {
		return PR{}, err
	}
	if in.BaseRef == "" {
		in.BaseRef = "main"
	}
	for _, ref := range []string{in.BaseRef, in.HeadRef} {
		if strings.HasPrefix(strings.TrimPrefix(ref, "refs/"), "unbottle/") {
			return PR{}, errf(400, "%s is internal to Unbottle; give a branch", ref)
		}
	}
	user := userOf(ctx)
	for _, r := range in.Reviewers {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(r), "@"), user) {
			return PR{}, errf(422, "you can't request your own review")
		}
	}
	if in.Publish && (repo.GitHubOwner == "" || !s.githubConfigured()) {
		return PR{}, errf(400, "repo %s is not linked to GitHub", repo.Name)
	}
	m, err := s.mirror(repo)
	if err != nil {
		return PR{}, err
	}
	// Fetch to see the newest branches. If the remote can't be reached, the mirror's copy
	// is good enough when it already has both branches.
	var ferr error
	if repo.GitHubOwner != "" && s.ghDown() {
		ferr = errors.New("GitHub is unreachable")
	} else {
		fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		ferr = s.fetch(fctx, repo)
		cancel()
	}
	for _, ref := range []string{in.BaseRef, in.HeadRef} {
		if _, err := m.ResolveRef(ctx, ref); err != nil {
			if ferr != nil {
				return PR{}, errf(502, "branch %q isn't in Unbottle's copy of %s and fetching failed: %v", ref, repo.Name, ferr)
			}
			return PR{}, errf(400, "branch %q not found; push it first", ref)
		}
	}
	// Reviewers, assignees and labels are Unbottle state from the start; publishing copies
	// them to GitHub.
	meta := gh.Meta{Reviewers: []string{}, TeamReviewers: []string{}, Assignees: []string{}, Labels: []gh.Label{}, Draft: in.Draft, BaseRef: in.BaseRef}
	users, teams := splitTeams(in.Reviewers)
	meta.Reviewers = append(meta.Reviewers, users...)
	meta.TeamReviewers = append(meta.TeamReviewers, teams...)
	meta.Assignees = append(meta.Assignees, in.Assignees...)
	for _, l := range in.Labels {
		meta.Labels = append(meta.Labels, gh.Label{Name: l})
	}
	mb, _ := json.Marshal(meta)
	res, err := s.DB.ExecContext(ctx, `INSERT INTO prs(repo_id, title, body, author, author_id, base_ref, head_ref, draft, meta, sync_key) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		repo.ID, in.Title, in.Body, user, userIDOf(ctx), in.BaseRef, in.HeadRef, in.Draft, string(mb), newSyncKey())
	if err != nil {
		return PR{}, err
	}
	id, _ := res.LastInsertId()
	if _, err := s.refresh(ctx, id, false); err != nil {
		return PR{}, err
	}
	if in.Publish {
		if err := s.publish(ctx, id, in.Draft); err != nil {
			return PR{}, err
		}
	}
	p, _, err := s.loadPR(ctx, id)
	if err != nil {
		return PR{}, err
	}
	s.Events.Publish(Event{Type: "pr", PR: id})
	return p, nil
}

func (s *Server) getPR(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if p.HeadSHA == "" {
		// Imported or reset PRs resolve their head lazily on first view.
		if _, err := s.refresh(r.Context(), p.ID, false); err == nil {
			p, repo, _ = s.loadPR(r.Context(), p.ID)
		}
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT head_sha, base_sha, seen_at FROM revisions WHERE pr_id=? ORDER BY seen_at, rowid`, p.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var rv Revision
		rows.Scan(&rv.HeadSHA, &rv.BaseSHA, &rv.SeenAt)
		p.Revisions = append(p.Revisions, rv)
	}
	rows.Close()
	s.DB.QueryRowContext(r.Context(), `SELECT head_sha FROM reviews WHERE pr_id=? AND user_id=?`, p.ID, userIDOf(r.Context())).Scan(&p.LastReviewed)
	if p.MergeBase != "" && p.HeadSHA != "" {
		if m, err := s.mirror(repo); err == nil {
			p.Commits, _ = m.Log(r.Context(), p.MergeBase, p.HeadSHA)
		}
		// Never block PR details on a cold diff parse: include stats when cached, and let
		// the page's parallel /diff read supply them otherwise.
		if d, ok := s.Cache.Peek(repoCacheKey(repo)+":"+p.MergeBase, p.HeadSHA); ok {
			p.Stats = &PRStats{Files: len(d.Files), Adds: d.Adds, Dels: d.Dels}
		} else if p.statsStored() {
			p.Stats = &PRStats{}
			p.applyStoredStats(p.Stats)
		}
	}
	if st, err := s.prSync(r.Context(), p, repo); err == nil {
		p.Sync = &st
	}
	if p.Change, err = s.prChange(r.Context(), p, repo); err != nil {
		return err
	}
	level, err := s.permission(r.Context(), repo)
	if err != nil {
		return err
	}
	if level < permRead {
		return errf(404, "PR not found")
	}
	p.GitHubLinked = repo.GitHubOwner != ""
	p.Permission = level.String()
	return ok(w, p)
}

// updatePR changes the title, description or state in Unbottle; the GitHub PR follows
// through the sync queue.
func (s *Server) updatePR(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Title                *string `json:"title"`
		Body                 *string `json:"body"`
		State                *string `json:"state"`
		ExpectedTextRevision *int64  `json:"expectedTextRevision"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	seen := p
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return errf(400, "title can't be empty")
	}
	if in.State != nil {
		if *in.State != "open" && *in.State != "closed" {
			return errf(400, "state must be open or closed")
		}
		if seen.State == "merged" {
			return errf(409, "PR is already merged")
		}
		p.State = *in.State
	}
	review, backed, err := reviewOfPR(ctx, s.DB, p.ID)
	if err != nil {
		return err
	}
	if backed && p.State == "open" && seen.State != "open" {
		return errChangeReview("PR %d reviews change %s: reopen it by requesting a review of the change again", p.ID, review.ChangeID)
	}
	closing := backed && p.State == "closed" && seen.State == "open"
	if closing {
		unlock := s.refLock.lock(repo.ID)
		defer unlock()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var before PR
	if err := tx.QueryRowContext(ctx, `SELECT title, body, text_revision FROM prs WHERE id=?`, p.ID).Scan(&before.Title, &before.Body, &before.TextRevision); err != nil {
		return err
	}
	if in.ExpectedTextRevision != nil && *in.ExpectedTextRevision != before.TextRevision {
		return errReason(http.StatusConflict, "text_changed", map[string]any{"textRevision": before.TextRevision, "title": before.Title, "body": before.Body},
			"the title or description changed after revision %d; it is now at revision %d", *in.ExpectedTextRevision, before.TextRevision)
	}
	after := before
	if in.Title != nil {
		after.Title = *in.Title
	}
	if in.Body != nil {
		after.Body = *in.Body
	}
	sets, args := []string{"updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')"}, []any{}
	if in.Title != nil {
		sets, args = append(sets, "title=?"), append(args, after.Title)
	}
	if in.Body != nil {
		sets, args = append(sets, "body=?"), append(args, after.Body)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE prs SET `+strings.Join(sets, ", ")+` WHERE id=?`, append(args, p.ID)...); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT text_revision FROM prs WHERE id=?`, p.ID).Scan(&after.TextRevision); err != nil {
		return err
	}
	if closing {
		if err := s.refuseCloseWhileLanding(ctx, tx, repo, review); err != nil {
			return err
		}
	}
	if p.State != seen.State {
		res, err := tx.ExecContext(ctx, `UPDATE prs SET state=? WHERE id=? AND state=? AND head_sha=?`, p.State, p.ID, seen.State, seen.HeadSHA)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errf(409, "PR %d changed meanwhile; reload it", p.ID)
		}
	}
	queued := false
	if s.mirrored(ctx, tx, p, repo) {
		var title *string
		if in.Title != nil && *in.Title != seen.Title {
			title = &after.Title
		}
		bodyMoves := in.Body != nil && *in.Body != seen.Body
		if title != nil || bodyMoves {
			if err := queueText(ctx, tx, p.ID, userOf(ctx), userIDOf(ctx), title, bodyMoves); err != nil {
				return err
			}
			queued = true
		}
		if p.State != seen.State {
			if _, err := enqueue(ctx, tx, newJob{Kind: jobPRState, PRID: p.ID, Entity: fmt.Sprintf("pr:%d", p.ID), Actor: userOf(ctx),
				Payload: statePayload{p.State}, Keys: []jobKey{subj(fmt.Sprintf("pr:%d:state", p.ID))}}); err != nil {
				return err
			}
			queued = true
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if closing {
		s.dropReviewRef(ctx, repo, review.ChangeID)
		s.publishChanges(repo)
	}
	if queued {
		s.afterEnqueue(p.ID)
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	p, _, err = s.loadPR(ctx, p.ID)
	if err != nil {
		return err
	}
	p.CommittedTextRevision = after.TextRevision
	return ok(w, p)
}

// queueText asks for the GitHub PR's title and/or managed description block to be brought up
// to date. A queued request is extended rather than duplicated: it renders the latest
// Unbottle state when it runs.
func queueText(ctx context.Context, tx execer, prID int64, actor string, actorID int64, title *string, body bool) error {
	entity := fmt.Sprintf("pr:%d", prID)
	if jid, payload := queuedJob(ctx, tx, jobPRText, entity, actorID); jid > 0 {
		var pl textPayload
		json.Unmarshal([]byte(payload), &pl)
		if title != nil {
			pl.Title = title
		}
		pl.Body = pl.Body || body
		b, _ := json.Marshal(pl)
		_, err := tx.ExecContext(ctx, `UPDATE sync_jobs SET payload=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, string(b), jid)
		return err
	}
	_, err := enqueue(ctx, tx, newJob{Kind: jobPRText, PRID: prID, Entity: entity, Actor: actor, ActorID: actorID, Payload: textPayload{Title: title, Body: body},
		Keys: []jobKey{subj(fmt.Sprintf("pr:%d:text", prID))}})
	return err
}

// queueBodySync refreshes the GitHub PR's managed block (walkthrough outline, video link)
// after Unbottle content changed, acting as actor.
func (s *Server) queueBodySync(ctx context.Context, prID int64, actor string, actorID int64) {
	p, repo, err := s.loadPR(ctx, prID)
	if err != nil || actorID == 0 {
		return
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if !s.mirrored(ctx, tx, p, repo) {
		return
	}
	if err := queueText(ctx, tx, prID, actor, actorID, nil, true); err != nil {
		slog.Warn("queue GitHub description update", "pr", prID, "err", err)
		return
	}
	if tx.Commit() == nil {
		s.afterEnqueue(prID)
	}
}

func (s *Server) refreshPR(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	changed, err := s.refresh(r.Context(), p.ID, true)
	if err != nil {
		return errf(502, "couldn't fetch the latest pushes (%v); Unbottle still shows head %.7s", err, p.HeadSHA)
	}
	return ok(w, map[string]bool{"changed": changed})
}

// refresh re-resolves the PR's refs, records a new revision when the head moved, and
// pins it so earlier revisions stay diffable after force-pushes.
func (s *Server) refresh(ctx context.Context, id int64, doFetch bool) (bool, error) {
	_, repo, err := s.loadPR(ctx, id)
	if err != nil {
		return false, err
	}
	if doFetch {
		if err := s.fetch(ctx, repo); err != nil {
			return false, err
		}
	}
	changed, err := s.refreshUnderLock(ctx, repo, id)
	if err != nil {
		return changed, err
	}
	s.ensurePRStats(ctx, id)
	return changed, nil
}

func (s *Server) refreshUnderLock(ctx context.Context, repo Repo, id int64) (bool, error) {
	unlock := s.refLock.lock(repo.ID)
	defer unlock()
	return s.refreshLocked(ctx, id)
}

const refreshAttempts = 3

func (s *Server) refreshLocked(ctx context.Context, id int64) (bool, error) {
	for attempt := 1; ; attempt++ {
		changed, settled, err := s.refreshOnce(ctx, id)
		if err != nil || settled {
			return changed, err
		}
		if attempt == refreshAttempts {
			return false, fmt.Errorf("PR %d kept changing during refresh", id)
		}
	}
}

func (s *Server) refreshOnce(ctx context.Context, id int64) (changed, settled bool, err error) {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil {
		return false, true, err
	}
	m, err := s.mirror(repo)
	if err != nil {
		return false, true, err
	}
	if _, backed, err := reviewOfPR(ctx, s.DB, id); err != nil {
		return false, true, err
	} else if backed {
		changed, err := s.refreshReviewTarget(ctx, m, p)
		return changed, true, err
	}
	head, err := m.ResolveRef(ctx, p.HeadRef)
	if err != nil {
		if p.HeadSHA != "" && m.HasCommit(ctx, p.HeadSHA) {
			return false, true, nil
		}
		return false, true, err
	}
	base, err := m.ResolveRef(ctx, p.BaseRef)
	if err != nil {
		return false, true, err
	}
	mb, err := m.MergeBase(ctx, base, head)
	if err != nil {
		return false, true, fmt.Errorf("no common history between %s and %s: %w", p.BaseRef, p.HeadRef, err)
	}
	if err := s.changeStage(ctx, "pr-refresh-read"); err != nil {
		return false, true, err
	}
	if head == p.HeadSHA && base == p.BaseSHA && mb == p.MergeBase {
		return s.repairRevision(ctx, m, p)
	}
	if err := m.Pin(ctx, id, head); err != nil {
		return false, true, err
	}
	if err := m.Pin(ctx, id, mb); err != nil {
		return false, true, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, true, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE prs SET head_sha=?, base_sha=?, merge_base=?, stats_sha=CASE WHEN head_sha=? AND merge_base=? THEN stats_sha ELSE '' END, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=? AND base_ref=? AND head_ref=? AND head_sha=? AND base_sha=? AND merge_base=?`,
		head, base, mb, head, mb, id, p.BaseRef, p.HeadRef, p.HeadSHA, p.BaseSHA, p.MergeBase)
	if err != nil {
		return false, true, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, false, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO revisions(pr_id, head_sha, base_sha) VALUES(?,?,?)`, id, head, mb); err != nil {
		return false, true, err
	}
	if err := tx.Commit(); err != nil {
		return false, true, err
	}
	s.Events.Publish(Event{Type: "pr", PR: id})
	return true, true, nil
}

func (s *Server) repairRevision(ctx context.Context, m *gitx.Mirror, p PR) (changed, settled bool, err error) {
	if p.HeadSHA == "" {
		return false, true, nil
	}
	var present int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM revisions WHERE pr_id=? AND head_sha=?`, p.ID, p.HeadSHA).Scan(&present); err != nil {
		return false, true, err
	}
	if present > 0 {
		return false, true, nil
	}
	if err := m.Pin(ctx, p.ID, p.HeadSHA); err != nil {
		return false, true, err
	}
	if err := m.Pin(ctx, p.ID, p.MergeBase); err != nil {
		return false, true, err
	}
	res, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO revisions(pr_id, head_sha, base_sha) SELECT id, head_sha, merge_base FROM prs WHERE id=? AND base_ref=? AND head_ref=? AND head_sha=? AND base_sha=? AND merge_base=?`,
		p.ID, p.BaseRef, p.HeadRef, p.HeadSHA, p.BaseSHA, p.MergeBase)
	if err != nil {
		return false, true, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var moved int
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM prs WHERE id=? AND base_ref=? AND head_ref=? AND head_sha=? AND base_sha=? AND merge_base=?`, p.ID, p.BaseRef, p.HeadRef, p.HeadSHA, p.BaseSHA, p.MergeBase).Scan(&moved); err != nil {
			return false, true, err
		}
		return false, moved == 1, nil
	}
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	return true, true, nil
}

func (s *Server) publishPR(w http.ResponseWriter, r *http.Request) error {
	pr, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	if err := s.refuseForChangeReview(r.Context(), pr, "a review of a change can't be published to GitHub"); err != nil {
		return err
	}
	id := pr.ID
	var in struct {
		Draft bool `json:"draft"`
	}
	if r.ContentLength > 0 {
		if err := decode(r, &in); err != nil {
			return err
		}
	}
	if err := s.publish(r.Context(), id, in.Draft); err != nil {
		return err
	}
	p, _, err := s.loadPR(r.Context(), id)
	if err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "pr", PR: id})
	return ok(w, p)
}

// publish queues opening the PR on GitHub (or updating its description when it is already
// there), as the caller. GitHub gets a compact summary plus a link back; the walkthrough and
// media stay in Unbottle. Repeated requests while publication is pending are no-ops.
func (s *Server) publish(ctx context.Context, id int64, draft bool) error {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil {
		return err
	}
	if repo.GitHubOwner == "" {
		return errf(400, "repo %s is not linked to GitHub", repo.Name)
	}
	if !s.githubConfigured() {
		return errf(400, "no GitHub token configured")
	}
	user := userOf(ctx)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	switch {
	case p.GitHubNumber > 0:
		if err := queueText(ctx, tx, id, user, userIDOf(ctx), nil, true); err != nil {
			return err
		}
	case hasOpenJob(ctx, tx, fmt.Sprintf("pr:%d", id), jobPRPublish):
		return nil
	default:
		if _, err := tx.ExecContext(ctx, `UPDATE prs SET draft=?, sync_key=CASE WHEN sync_key='' THEN ? ELSE sync_key END WHERE id=?`, draft, newSyncKey(), id); err != nil {
			return err
		}
		if _, err := enqueue(ctx, tx, newJob{Kind: jobPRPublish, PRID: id, Entity: fmt.Sprintf("pr:%d", id), Actor: user,
			Payload: publishPayload{Draft: draft}, Keys: []jobKey{subj(fmt.Sprintf("pr:%d", id))}}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.afterEnqueue(id)
	return nil
}

func (s *Server) githubBlock(ctx context.Context, p PR) string {
	var b strings.Builder
	link := strings.TrimRight(s.PublicURL, "/") + "/prs/" + strconv.FormatInt(p.ID, 10)
	if strings.TrimSpace(p.Body) != "" {
		b.WriteString(strings.TrimSpace(p.Body))
		b.WriteString("\n\n")
	}
	var mid int64
	var title string
	if err := s.DB.QueryRowContext(ctx, `SELECT id, title FROM media WHERE pr_id=? AND kind='video' AND status='ready' ORDER BY id LIMIT 1`, p.ID).Scan(&mid, &title); err == nil && s.publicMediaReachable() {
		fmt.Fprintf(&b, "[![%s](%s/media/%d/preview)](%s)\n\n", mdEscape(firstNonEmpty(title, "Walkthrough video")), strings.TrimRight(s.PublicURL, "/"), mid, link)
	}
	var sections []string
	rows, err := s.DB.QueryContext(ctx, `SELECT title FROM sections WHERE pr_id=? ORDER BY position`, p.ID)
	if err == nil {
		for rows.Next() {
			var t string
			rows.Scan(&t)
			sections = append(sections, t)
		}
		rows.Close()
	}
	if len(sections) > 0 {
		b.WriteString("**Walkthrough**\n")
		for i, t := range sections {
			fmt.Fprintf(&b, "%d. %s\n", i+1, mdEscape(t))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "**[Review in Unbottle →](%s)**\n", link)
	var key string
	s.DB.QueryRowContext(ctx, `SELECT sync_key FROM prs WHERE id=?`, p.ID).Scan(&key)
	marker, _ := json.Marshal(map[string]any{"id": p.ID, "key": key})
	fmt.Fprintf(&b, "<!-- unbottle:meta %s -->", marker)
	return b.String()
}

// GitHub's image proxy (camo) can only fetch media if Unbottle is reachable from the internet.
func (s *Server) publicMediaReachable() bool {
	u := strings.ToLower(s.PublicURL)
	return u != "" && !strings.Contains(u, "localhost") && !strings.Contains(u, "127.0.0.1")
}

func mdEscape(s string) string {
	return strings.NewReplacer("[", `\[`, "]", `\]`, "\n", " ").Replace(s)
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
