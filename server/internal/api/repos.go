package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

type Repo struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Source      string `json:"source"`
	GitHubOwner string `json:"githubOwner"`
	GitHubRepo  string `json:"githubRepo"`
	LastFetched string `json:"lastFetched"`
	TenantID    int64  `json:"-"`
	// Authority decides who may access the repository: "github" (each user's own GitHub
	// permission) or "local" (explicit Unbottle grants).
	Authority string `json:"authority"`
	// Transport decides whose GitHub credentials copy review work to GitHub: "user" (each
	// person's own account) or "bot". It never decides access.
	Transport string `json:"transport"`
	// Native: hosted by Unbottle only (no GitHub, no source path); content arrives as
	// uploaded git bundles.
	Native bool   `json:"native"`
	Mirror string `json:"-"`
	// GitHubRepoID is the immutable ID of the GitHub repository verified at registration
	// (0: never verified, e.g. data from before this was recorded). IdentityConflict is set
	// when owner/name later resolved to a different repository.
	GitHubRepoID     int64  `json:"-"`
	IdentityConflict string `json:"-"`
	// Description is free text set by the repository's administrators.
	Description string `json:"description"`
	Visibility  string `json:"visibility"`
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

const repoCols = `id, name, source, github_owner, github_repo, COALESCE(last_fetched,''), tenant_id, authority, mirror, github_repo_id, identity_conflict, transport, description, visibility`

func scanRepo(sc interface{ Scan(...any) error }) (Repo, error) {
	var r Repo
	err := sc.Scan(&r.ID, &r.Name, &r.Source, &r.GitHubOwner, &r.GitHubRepo, &r.LastFetched, &r.TenantID, &r.Authority, &r.Mirror, &r.GitHubRepoID, &r.IdentityConflict, &r.Transport, &r.Description, &r.Visibility)
	r.Native = r.Source == "" && r.GitHubOwner == ""
	return r, err
}

// loadRepo loads a repository by a trusted condition (IDs from the database). Requests
// look repositories up with repoNamed, which is scoped to the caller's tenant.
func (s *Server) loadRepo(ctx context.Context, q string, args ...any) (Repo, error) {
	return scanRepo(s.DB.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repos WHERE `+q, args...))
}

// repoNamed finds a repository by name in the caller's tenant.
func (s *Server) repoNamed(ctx context.Context, name string) (Repo, error) {
	id, ok := auth.FromContext(ctx)
	if !ok {
		return Repo{}, errf(404, "repo not found")
	}
	r, err := s.loadRepo(ctx, "tenant_id=? AND name=?", id.Tenant.ID, name)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errf(404, "repo not found")
	}
	return r, err
}

func (s *Server) tenantRepos(ctx context.Context, tenant int64) ([]Repo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+repoCols+` FROM repos WHERE tenant_id=? ORDER BY name`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// repoCacheKey identifies a repository in in-memory caches: its tenant and immutable ID.
func repoCacheKey(r Repo) string { return fmt.Sprintf("t%d/r%d", r.TenantID, r.ID) }

// mirrorName is the repository's own directory under MirrorRoot, never shared with another
// repository: the old (globally unique) name for repositories from before tenancy, and a
// random storage ID under "store/" (unreachable by names, which can't contain "/") for
// repositories created since. Rows without one (inserted by hand) use their ID.
func (r Repo) mirrorName() string {
	if r.Mirror != "" {
		return r.Mirror
	}
	return fmt.Sprintf("store/id-%d", r.ID)
}

// newMirrorName is a fresh, collision-proof storage ID for a new repository.
func newMirrorName() string { return "store/" + newSyncKey() }

func (s *Server) mirror(r Repo) (*gitx.Mirror, error) {
	name := r.mirrorName()
	if m, ok := s.mirrors.Load(name); ok {
		return m.(*gitx.Mirror), nil
	}
	m, err := gitx.Open(s.MirrorRoot, name, r.Source)
	if err != nil {
		return nil, err
	}
	actual, _ := s.mirrors.LoadOrStore(name, m)
	return actual.(*gitx.Mirror), nil
}

func (s *Server) fetch(ctx context.Context, r Repo) error {
	if r.Native {
		// Hosted by Unbottle: nothing to fetch from (see uploadBundle).
		_, err := s.mirror(r)
		return err
	}
	ctx, err := s.repositoryReadContext(ctx, r)
	if err != nil {
		return err
	}
	// Never fetch whatever repository now answers at owner/name into this mirror.
	r, err = s.verifyRepoIdentity(ctx, r)
	if err != nil {
		return err
	}
	m, err := s.mirror(r)
	if err != nil {
		return err
	}
	if err := m.FetchFrom(ctx, r.Source, s.gitEnv(ctx, r)); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE repos SET last_fetched=? WHERE id=?`, time.Now().UTC().Format(time.RFC3339), r.ID)
	return err
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) error {
	id, _ := auth.FromContext(r.Context())
	repos, err := s.tenantRepos(r.Context(), id.Tenant.ID)
	if err != nil {
		return err
	}
	readable, err := s.readableRepoIDs(r.Context())
	if err != nil {
		return err
	}
	type syncState struct {
		listedAt string
		err      string
	}
	synced := map[int64]syncState{}
	if srows, err := s.DB.QueryContext(r.Context(), `SELECT rs.repo_id, COALESCE(rs.listed_at,''), COALESCE(rs.error,'') FROM repo_sync rs JOIN repos r ON r.id=rs.repo_id WHERE r.tenant_id=?`, id.Tenant.ID); err == nil {
		for srows.Next() {
			var rid int64
			var st syncState
			if srows.Scan(&rid, &st.listedAt, &st.err) == nil {
				synced[rid] = st
			}
		}
		srows.Close()
	}
	pendingList := map[int64]bool{}
	if prows, err := s.DB.QueryContext(r.Context(), `SELECT t.repo_id FROM inbound_tasks t JOIN repos r ON r.id=t.repo_id WHERE r.tenant_id=? AND t.key LIKE 'list:%'`, id.Tenant.ID); err == nil {
		for prows.Next() {
			var rid int64
			if prows.Scan(&rid) == nil {
				pendingList[rid] = true
			}
		}
		prows.Close()
	}
	out := []any{}
	for _, x := range repos {
		if readable[x.ID] {
			item := repoListItem{Repo: x, View: viewFull, InEffect: s.visibilityInEffect(x)}
			if x.GitHubOwner != "" {
				st := synced[x.ID]
				if st.listedAt == "" {
					if st.err != "" {
						item.ImportState = "error"
						item.ImportError = st.err
					} else if pendingList[x.ID] {
						item.ImportState = "importing"
					}
				}
			}
			out = append(out, item)
		} else if item, ok := s.publishedListItem(r.Context(), x); ok {
			out = append(out, item)
		}
	}
	return ok(w, out)
}

// addRepo registers a repository by GitHub URL, "owner/repo" or local path, mirrors it and fetches.
func (s *Server) addRepo(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name   string `json:"name"`
		Source string `json:"source"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	src := strings.TrimSpace(in.Source)
	if src == "" {
		return errf(400, "source is required")
	}
	var owner, name string
	if o, n, isGH := gh.ParseRemote(src); isGH {
		owner, name = o, n
		src = "https://github.com/" + o + "/" + n + ".git"
	} else if parts := strings.Split(src, "/"); len(parts) == 2 && !strings.HasPrefix(src, ".") && !strings.HasPrefix(src, "/") && !strings.HasPrefix(src, "~") {
		owner, name = parts[0], parts[1]
		src = "https://github.com/" + owner + "/" + name + ".git"
	} else {
		if s.Auth.CurrentMode() != auth.ModeDev {
			// Local paths would expose the server's filesystem to signed-in users.
			return errf(400, "add repositories as owner/repo or a GitHub URL")
		}
		abs, err := filepath.Abs(expandHome(src))
		if err != nil {
			return errf(400, "invalid path")
		}
		if _, err := os.Stat(abs); err != nil {
			return errf(400, "path %s not found", abs)
		}
		src = abs
		// A local checkout of a GitHub repo still links to GitHub for publishing.
		if out, err := exec.CommandContext(r.Context(), "git", "-C", abs, "remote", "get-url", "origin").Output(); err == nil {
			owner, name, _ = gh.ParseRemote(string(out))
		}
		if name == "" {
			name = filepath.Base(abs)
		}
	}
	if in.Name == "" {
		in.Name = name
	}
	if !repoName.MatchString(in.Name) {
		return errf(400, "Use only letters, numbers, dots, hyphens or underscores in the repository name.")
	}
	ctx := r.Context()
	caller, _ := auth.FromContext(ctx)
	var githubID int64
	if owner != "" && s.Auth.CurrentMode() != auth.ModeDev {
		// Connecting a GitHub repository needs the caller's own read access to it, and
		// records the repository's immutable ID GitHub reports for that path now.
		if caller.GH == nil || caller.User.GitHubID == 0 {
			return errf(403, "link your GitHub account to add GitHub repositories")
		}
		meta, _, err := s.githubRepo(ctx, caller, owner, name)
		if err != nil {
			return err
		}
		p := parsePerm(meta.Permission)
		if p < permRead {
			return errf(404, "repository not found on GitHub")
		}
		githubID = meta.ID
		if o, n, ok := strings.Cut(meta.FullName, "/"); ok && (o != owner || n != name) {
			owner, name = o, n // GitHub's current name, if the given one was renamed
			if strings.HasPrefix(src, "https://github.com/") {
				src = "https://github.com/" + owner + "/" + name + ".git"
			}
		}
	} else if owner != "" && caller.GH != nil {
		// Dev mode: record the ID too when GitHub can say, so the repository can move to a
		// signed-in tenant later.
		cctx, cancel := context.WithTimeout(ctx, accessCheckTimeout)
		if meta, err := caller.GH.Repo(cctx, owner, name); err == nil {
			githubID = meta.ID
		}
		cancel()
	}
	if owner != "" {
		// A GitHub repository belongs to one workspace, so webhooks and imports can't cross.
		var other int64
		s.DB.QueryRowContext(ctx, `SELECT tenant_id FROM repos WHERE (github_owner=? COLLATE NOCASE AND github_repo=? COLLATE NOCASE) OR (github_repo_id=? AND github_repo_id>0) LIMIT 1`,
			owner, name, githubID).Scan(&other)
		if other != 0 && other != caller.Tenant.ID {
			return errf(409, "%s/%s is already registered in another workspace on this server", owner, name)
		}
	}
	authority := "github"
	if owner == "" {
		authority = "local"
	}
	mirror := newMirrorName()
	res, err := s.DB.ExecContext(ctx, `INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, authority, mirror, created_by, github_repo_id) VALUES(?,?,?,?,?,?,?,?,?)`,
		caller.Tenant.ID, in.Name, src, owner, nameIf(owner, name), authority, mirror, caller.User.ID, githubID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return errf(409, "repo %q already exists", in.Name)
		}
		return err
	}
	id, _ := res.LastInsertId()
	if authority == "local" && s.Auth.CurrentMode() != auth.ModeDev {
		s.DB.ExecContext(ctx, `INSERT INTO repo_grants(tenant_id, user_id, repo_id, perm, source, verified_at) VALUES(?,?,?,?, 'local', ?)`, caller.Tenant.ID, caller.User.ID, id, int(permAdmin), nowMS())
	}
	repo, err := s.loadRepo(ctx, "id=?", id)
	if err != nil {
		return err
	}
	if err := s.fetch(auth.System(ctx, "initial fetch"), repo); err != nil {
		s.DB.Exec(`DELETE FROM repos WHERE id=?`, id)
		os.RemoveAll(filepath.Join(s.MirrorRoot, repo.mirrorName()+".git"))
		s.mirrors.Delete(repo.mirrorName())
		return errf(400, "could not fetch %s: %s", src, gh.Describe(err))
	}
	s.audit(ctx, "repo.added", fmt.Sprintf("repo:%d", id), map[string]any{"github": owner + "/" + name, "authority": authority})
	repo, _ = s.loadRepo(ctx, "id=?", id)
	s.Events.Publish(Event{Type: "repos", Tenant: caller.Tenant.ID})
	if owner != "" {
		// Start the first import immediately instead of waiting for the periodic scan.
		// Connecting is explicit user intent, even when periodic polling is disabled.
		if err := s.noteInbound(ctx, fmt.Sprintf("list:%d", id), id, 0); err != nil {
			return err
		}
	}
	return writeJSON(w, http.StatusCreated, repo)
}

// gitEnv passes credentials to git at runtime only; nothing is written to the mirror's
// config. A configured bot remains the explicit service transport. OAuth-only mode uses
// the current caller, or the verified repository connection supplied for background work.
func (s *Server) gitEnv(ctx context.Context, r Repo) []string {
	if r.GitHubOwner == "" || !strings.HasPrefix(r.Source, "https://") {
		return nil
	}
	var c *gh.Client
	if s.Bot != nil {
		c = s.Bot(ctx, r.GitHubOwner, r.GitHubRepo)
	} else if id, ok := auth.FromContext(ctx); ok && id.Tenant.ID == r.TenantID && !id.GHStale {
		c = id.GH
	}
	if c == nil || c.Token() == "" {
		return nil
	}
	host := r.Source[:strings.Index(r.Source[len("https://"):], "/")+len("https://")]
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + host + "/.extraheader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+c.Token())),
	}
}

func nameIf(owner, name string) string {
	if owner == "" {
		return ""
	}
	return name
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func (s *Server) repoByPath(r *http.Request) (Repo, error) {
	repo, err := s.repoNamed(r.Context(), r.PathValue("repo"))
	if err != nil {
		return repo, err
	}
	if r.Method == http.MethodGet || strings.HasSuffix(r.URL.Path, "/fetch") || strings.HasSuffix(r.URL.Path, "/import") {
		return repo, s.canRead(r.Context(), repo)
	}
	return repo, s.canWrite(r.Context(), repo)
}

func (s *Server) fetchRepo(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.repoByPath(r)
	if err != nil {
		return err
	}
	if err := s.fetch(r.Context(), repo); err != nil {
		return err
	}
	// Refresh every open PR in the repo so heads, revisions and staleness are current.
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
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
		if _, err := s.refresh(r.Context(), id, false); err != nil {
			return err
		}
	}
	return ok(w, map[string]any{"refreshed": len(ids)})
}

func (s *Server) listBranches(w http.ResponseWriter, r *http.Request) error {
	repo, view, _, err := s.viewedRepo(r)
	if err != nil {
		return err
	}
	m, err := s.storeFor(r.Context(), repo, view)
	if err != nil {
		return err
	}
	b, err := m.Branches(r.Context())
	if err != nil {
		return err
	}
	if b == nil {
		b = []string{}
	}
	return ok(w, b)
}

// importGitHub pulls open PRs that were opened on github.com so they can be reviewed in Unbottle.
func (s *Server) importGitHub(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.repoByPath(r)
	if err != nil {
		return err
	}
	if !s.hasGH(r.Context(), repo) || repo.GitHubOwner == "" {
		return errf(400, "repo is not linked to GitHub or no GitHub token configured")
	}
	if err := s.fetch(r.Context(), repo); err != nil {
		return err
	}
	prs, err := s.ghc(r.Context(), repo).ListOpenPRs(r.Context(), repo.GitHubOwner, repo.GitHubRepo)
	if err != nil {
		return err
	}
	n := 0
	for _, p := range prs {
		id, created, err := s.upsertGitHubPR(r.Context(), repo, p)
		if err != nil {
			return err
		}
		if created {
			n++
		}
		if _, err := s.refresh(r.Context(), id, false); err != nil {
			return err
		}
	}
	s.Events.Publish(Event{Type: "repos", Tenant: repo.TenantID})
	return ok(w, map[string]any{"imported": n, "open": len(prs)})
}

// upsertGitHubPR tracks the PR head through refs/pull/N/head so forks and deleted branches
// work. For a known PR, fields with a local change still waiting to sync keep the local
// value (title, open/closed, reviewers and labels); a merge on GitHub always applies.
func (s *Server) upsertGitHubPR(ctx context.Context, repo Repo, p gh.PR) (int64, bool, error) {
	var id int64
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, p.Number).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if aid, ok := s.adoptPublished(ctx, repo, p); ok {
			id, err = aid, nil
		}
	}
	if err == nil {
		dirty := func(kind string) string {
			return `EXISTS (SELECT 1 FROM sync_jobs WHERE pr_id=prs.id AND kind='` + kind + `' AND state IN ` + openStates + `)`
		}
		_, err = s.DB.ExecContext(ctx, `UPDATE prs SET
			title=CASE WHEN `+dirty(jobPRText)+` THEN title ELSE ? END,
			state=CASE WHEN ?='merged' OR NOT `+dirty(jobPRState)+` THEN ? ELSE state END,
			github_url=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, p.Title, p.State, p.State, p.URL, id)
		if err == nil {
			s.storeMeta(ctx, id, p.Meta)
			if p.AuthorID > 0 {
				s.DB.ExecContext(ctx, `UPDATE prs SET author_github_id=? WHERE id=? AND author_github_id=0`, p.AuthorID, id)
				s.DB.ExecContext(ctx, `UPDATE prs SET author_id=(SELECT id FROM users WHERE github_id=? AND status='active')
					WHERE id=? AND author_id=0 AND author_github_id=? AND EXISTS (SELECT 1 FROM users WHERE github_id=? AND status='active')`, p.AuthorID, id, p.AuthorID, p.AuthorID)
			}
		}
		return id, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO prs(repo_id, title, body, author, author_github_id, author_id, base_ref, head_ref, state, github_number, github_url, draft)
		VALUES(?,?,?,?,?,COALESCE((SELECT id FROM users WHERE github_id=? AND github_id>0 AND status='active'),0),?,?,?,?,?,?)`,
		repo.ID, p.Title, stripUnbottleBlock(p.Body), p.Author, p.AuthorID, p.AuthorID, p.BaseRef, refPull(p.Number), p.State, p.Number, p.URL, p.Draft)
	if err != nil {
		return 0, false, err
	}
	id, _ = res.LastInsertId()
	s.storeMeta(ctx, id, p.Meta)
	return id, true, nil
}

func refPull(n int) string { return "refs/pull/" + itoa(int64(n)) + "/head" }

func stripUnbottleBlock(body string) string {
	i := strings.Index(body, gh.MarkerStart)
	j := strings.Index(body, gh.MarkerEnd)
	if i >= 0 && j > i {
		return strings.TrimSpace(body[:i] + body[j+len(gh.MarkerEnd):])
	}
	return body
}
