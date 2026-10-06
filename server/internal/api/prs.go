package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

type PR struct {
	ID           int64         `json:"id"`
	Repo         string        `json:"repo"`
	Title        string        `json:"title"`
	Body         string        `json:"body"`
	Author       string        `json:"author"`
	BaseRef      string        `json:"baseRef"`
	HeadRef      string        `json:"headRef"`
	BaseSHA      string        `json:"baseSha"`
	HeadSHA      string        `json:"headSha"`
	MergeBase    string        `json:"mergeBase"`
	State        string        `json:"state"`
	Draft        bool          `json:"draft"`
	GitHubNumber int           `json:"githubNumber"`
	GitHubURL    string        `json:"githubUrl"`
	CreatedAt    string        `json:"createdAt"`
	UpdatedAt    string        `json:"updatedAt"`
	Stats        *PRStats      `json:"stats,omitempty"`
	Revisions    []Revision    `json:"revisions,omitempty"`
	Commits      []gitx.Commit `json:"commits,omitempty"`
	LastReviewed string        `json:"lastReviewed,omitempty"`
	Meta         gh.Meta       `json:"meta"`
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

const prCols = `p.id, r.name, p.title, p.body, p.author, p.base_ref, p.head_ref, p.base_sha, p.head_sha, p.merge_base, p.state, p.draft, p.github_number, p.github_url, p.created_at, p.updated_at, p.meta`

func scanPR(sc interface{ Scan(...any) error }) (PR, error) {
	var p PR
	var meta string
	err := sc.Scan(&p.ID, &p.Repo, &p.Title, &p.Body, &p.Author, &p.BaseRef, &p.HeadRef, &p.BaseSHA, &p.HeadSHA, &p.MergeBase, &p.State, &p.Draft, &p.GitHubNumber, &p.GitHubURL, &p.CreatedAt, &p.UpdatedAt, &meta)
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
	repo, err := s.loadRepo(ctx, "name=?", p.Repo)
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
	q := `SELECT ` + prCols + `, p.repo_id,
		(SELECT COUNT(*) FROM comments c WHERE c.pr_id=p.id),
		(SELECT COUNT(*) FROM media m WHERE m.pr_id=p.id)
		FROM prs p JOIN repos r ON r.id=p.repo_id`
	var args []any
	var where []string
	if state != "" && state != "all" {
		where = append(where, "p.state=?")
		args = append(args, state)
	}
	if repoName != "" {
		where = append(where, "r.name=?")
		args = append(args, repoName)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY p.updated_at DESC LIMIT 500"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PR{}
	for rows.Next() {
		var p PR
		var repoID int64
		var meta string
		st := &PRStats{}
		if err := rows.Scan(&p.ID, &p.Repo, &p.Title, &p.Body, &p.Author, &p.BaseRef, &p.HeadRef, &p.BaseSHA, &p.HeadSHA, &p.MergeBase, &p.State, &p.Draft, &p.GitHubNumber, &p.GitHubURL, &p.CreatedAt, &p.UpdatedAt, &meta, &repoID, &st.Comments, &st.Media); err != nil {
			return nil, err
		}
		p.Meta = parseMeta(meta)
		if readable != nil && !readable[repoID] {
			continue
		}
		p.Stats = st
		p.Body = ""
		out = append(out, p)
	}
	return out, rows.Err()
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
	repo, err := s.loadRepo(ctx, "name=?", in.Repo)
	if err != nil {
		return PR{}, errf(404, "repo %q not found", in.Repo)
	}
	if err := s.canWrite(ctx, repo); err != nil {
		return PR{}, err
	}
	if in.BaseRef == "" {
		in.BaseRef = "main"
	}
	if err := s.fetch(ctx, repo); err != nil {
		return PR{}, err
	}
	m, err := s.mirror(repo)
	if err != nil {
		return PR{}, err
	}
	for _, ref := range []string{in.BaseRef, in.HeadRef} {
		if _, err := m.ResolveRef(ctx, ref); err != nil {
			return PR{}, errf(400, "branch %q not found; push it first", ref)
		}
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO prs(repo_id, title, body, author, base_ref, head_ref) VALUES(?,?,?,?,?,?)`,
		repo.ID, in.Title, in.Body, userOf(ctx), in.BaseRef, in.HeadRef)
	if err != nil {
		return PR{}, err
	}
	id, _ := res.LastInsertId()
	if _, err := s.refresh(ctx, id, false); err != nil {
		return PR{}, err
	}
	if in.Publish {
		if err := s.publish(ctx, id, in.Draft); err != nil {
			return PR{}, errf(502, "PR saved in Unbottle (id %d) but GitHub publish failed: %v", id, err)
		}
		if err := s.applyInitialMeta(ctx, id, in.Reviewers, in.Assignees, in.Labels); err != nil {
			return PR{}, errf(502, "PR opened, but setting reviewers/labels failed: %v", err)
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
	s.DB.QueryRowContext(r.Context(), `SELECT head_sha FROM reviews WHERE pr_id=? AND user=?`, p.ID, s.user(r)).Scan(&p.LastReviewed)
	if p.MergeBase != "" && p.HeadSHA != "" {
		if m, err := s.mirror(repo); err == nil {
			p.Commits, _ = m.Log(r.Context(), p.MergeBase, p.HeadSHA)
		}
		if d, err := s.diffFor(r.Context(), repo, p.MergeBase, p.HeadSHA); err == nil {
			p.Stats = &PRStats{Files: len(d.Files), Adds: d.Adds, Dels: d.Dels}
		}
	}
	return ok(w, p)
}

func (s *Server) updatePR(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	var in struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		State *string `json:"state"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Title != nil {
		p.Title = *in.Title
	}
	if in.Body != nil {
		p.Body = *in.Body
	}
	if in.State != nil {
		if *in.State != "open" && *in.State != "closed" {
			return errf(400, "state must be open or closed")
		}
		if p.State == "merged" {
			return errf(409, "PR is already merged")
		}
		if *in.State != p.State {
			if err := s.setPRState(r.Context(), p, repo, *in.State); err != nil {
				return errf(502, "GitHub: %v", err)
			}
		}
		p.State = *in.State
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE prs SET title=?, body=?, state=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, p.Title, p.Body, p.State, p.ID); err != nil {
		return err
	}
	s.syncGitHubBody(r.Context(), p.ID)
	s.Events.Publish(Event{Type: "pr", PR: p.ID})
	p, _, err = s.loadPR(r.Context(), p.ID)
	if err != nil {
		return err
	}
	return ok(w, p)
}

func (s *Server) refreshPR(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	changed, err := s.refresh(r.Context(), p.ID, true)
	if err != nil {
		return err
	}
	return ok(w, map[string]bool{"changed": changed})
}

// refresh re-resolves the PR's refs, records a new revision when the head moved, and
// pins it so earlier revisions stay diffable after force-pushes.
func (s *Server) refresh(ctx context.Context, id int64, doFetch bool) (bool, error) {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil {
		return false, err
	}
	if doFetch {
		if err := s.fetch(ctx, repo); err != nil {
			return false, err
		}
	}
	m, err := s.mirror(repo)
	if err != nil {
		return false, err
	}
	head, err := m.ResolveRef(ctx, p.HeadRef)
	if err != nil {
		if p.HeadSHA != "" && m.HasCommit(ctx, p.HeadSHA) {
			// Branch deleted (e.g. after merge): keep reviewing the last known head.
			return false, nil
		}
		return false, err
	}
	base, err := m.ResolveRef(ctx, p.BaseRef)
	if err != nil {
		return false, err
	}
	mb, err := m.MergeBase(ctx, base, head)
	if err != nil {
		return false, fmt.Errorf("no common history between %s and %s: %w", p.BaseRef, p.HeadRef, err)
	}
	if head == p.HeadSHA && base == p.BaseSHA && mb == p.MergeBase {
		return false, nil
	}
	if err := m.Pin(ctx, id, head); err != nil {
		return false, err
	}
	if err := m.Pin(ctx, id, mb); err != nil {
		return false, err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE prs SET head_sha=?, base_sha=?, merge_base=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, head, base, mb, id); err != nil {
		return false, err
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO revisions(pr_id, head_sha, base_sha) VALUES(?,?,?)`, id, head, mb); err != nil {
		return false, err
	}
	s.Events.Publish(Event{Type: "pr", PR: id})
	return true, nil
}

func (s *Server) publishPR(w http.ResponseWriter, r *http.Request) error {
	pr, _, err := s.prFromPath(r)
	if err != nil {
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

// publish opens the GitHub PR (or updates its body). GitHub gets a compact summary plus a
// link back; the full walkthrough and media stay in Unbottle.
func (s *Server) publish(ctx context.Context, id int64, draft bool) error {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil {
		return err
	}
	if !s.hasGH(ctx, repo) {
		return errf(400, "no GitHub token configured")
	}
	if repo.GitHubOwner == "" {
		return errf(400, "repo %s is not linked to GitHub", repo.Name)
	}
	if p.GitHubNumber > 0 {
		return s.syncGitHubBody(ctx, id)
	}
	body := gh.MergeBody("", s.githubBlock(ctx, p))
	gp, err := s.ghc(ctx, repo).CreatePR(ctx, repo.GitHubOwner, repo.GitHubRepo, p.Title, body, p.BaseRef, p.HeadRef, draft)
	if err != nil {
		return err
	}
	if _, err = s.DB.ExecContext(ctx, `UPDATE prs SET github_number=?, github_url=?, draft=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, gp.Number, gp.URL, gp.Draft, id); err != nil {
		return err
	}
	// Comments written before publishing are mirrored now so GitHub has the full discussion.
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM comments WHERE pr_id=? AND pending=0 AND github_id=0 ORDER BY id`, id)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var cid int64
		rows.Scan(&cid)
		ids = append(ids, cid)
	}
	rows.Close()
	p.GitHubNumber = gp.Number
	for _, cid := range ids {
		s.pushComment(ctx, p, repo, cid)
	}
	return nil
}

func (s *Server) syncGitHubBody(ctx context.Context, id int64) error {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil || !s.hasGH(ctx, repo) || p.GitHubNumber == 0 {
		return err
	}
	cur, err := s.ghc(ctx, repo).GetPR(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber)
	if err != nil {
		return err
	}
	return s.ghc(ctx, repo).UpdateBody(ctx, repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber, gh.MergeBody(cur.Body, s.githubBlock(ctx, p)))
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
	fmt.Fprintf(&b, "<!-- unbottle:meta {\"id\":%d} -->", p.ID)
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

func (s *Server) applyInitialMeta(ctx context.Context, id int64, reviewers, assignees, labels []string) error {
	p, repo, err := s.loadPR(ctx, id)
	if err != nil {
		return err
	}
	c := s.ghc(ctx, repo)
	if c == nil || p.GitHubNumber == 0 {
		return nil
	}
	o, n, num := repo.GitHubOwner, repo.GitHubRepo, p.GitHubNumber
	if users, teams := splitTeams(reviewers); len(users)+len(teams) > 0 {
		if err := c.RequestReviewers(ctx, o, n, num, users, teams); err != nil {
			return err
		}
	}
	if len(assignees) > 0 {
		if err := c.AddAssignees(ctx, o, n, num, assignees); err != nil {
			return err
		}
	}
	if len(labels) > 0 {
		if err := c.SetLabels(ctx, o, n, num, labels); err != nil {
			return err
		}
	}
	_, err = s.refreshMeta(ctx, p, repo)
	return err
}
