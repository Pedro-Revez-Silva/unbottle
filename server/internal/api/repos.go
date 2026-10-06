package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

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
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (s *Server) loadRepo(ctx context.Context, q string, args ...any) (Repo, error) {
	var r Repo
	var lf sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT id, name, source, github_owner, github_repo, last_fetched FROM repos WHERE `+q, args...).
		Scan(&r.ID, &r.Name, &r.Source, &r.GitHubOwner, &r.GitHubRepo, &lf)
	r.LastFetched = lf.String
	return r, err
}

func (s *Server) mirror(r Repo) (*gitx.Mirror, error) {
	if m, ok := s.mirrors.Load(r.Name); ok {
		return m.(*gitx.Mirror), nil
	}
	m, err := gitx.Open(s.MirrorRoot, r.Name, r.Source)
	if err != nil {
		return nil, err
	}
	actual, _ := s.mirrors.LoadOrStore(r.Name, m)
	return actual.(*gitx.Mirror), nil
}

func (s *Server) fetch(ctx context.Context, r Repo) error {
	m, err := s.mirror(r)
	if err != nil {
		return err
	}
	if err := m.Fetch(ctx, s.gitEnv(ctx, r)); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE repos SET last_fetched=? WHERE id=?`, time.Now().UTC().Format(time.RFC3339), r.ID)
	return err
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) error {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id, name, source, github_owner, github_repo, COALESCE(last_fetched,'') FROM repos ORDER BY name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	readable, err := s.readableRepoIDs(r.Context())
	if err != nil {
		return err
	}
	out := []Repo{}
	for rows.Next() {
		var x Repo
		if err := rows.Scan(&x.ID, &x.Name, &x.Source, &x.GitHubOwner, &x.GitHubRepo, &x.LastFetched); err != nil {
			return err
		}
		if readable == nil || readable[x.ID] {
			out = append(out, x)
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
		if s.Auth.Enabled() {
			// Local paths would expose the server's filesystem to every signed-in user.
			return errf(400, "with GitHub sign-in enabled, add repositories as owner/repo or a GitHub URL")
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
		return errf(400, "name must match %s", repoName)
	}
	if owner != "" {
		if err := s.canWrite(r.Context(), Repo{GitHubOwner: owner, GitHubRepo: name}); err != nil {
			return err
		}
	}
	res, err := s.DB.ExecContext(r.Context(), `INSERT INTO repos(name, source, github_owner, github_repo) VALUES(?,?,?,?)`, in.Name, src, owner, nameIf(owner, name))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return errf(409, "repo %q already exists", in.Name)
		}
		return err
	}
	id, _ := res.LastInsertId()
	repo, err := s.loadRepo(r.Context(), "id=?", id)
	if err != nil {
		return err
	}
	if err := s.fetch(r.Context(), repo); err != nil {
		s.DB.Exec(`DELETE FROM repos WHERE id=?`, id)
		os.RemoveAll(filepath.Join(s.MirrorRoot, repo.Name+".git"))
		s.mirrors.Delete(repo.Name)
		return errf(400, "could not fetch %s: %v", src, err)
	}
	repo, _ = s.loadRepo(r.Context(), "id=?", id)
	s.Events.Publish(Event{Type: "repos"})
	return writeJSON(w, http.StatusCreated, repo)
}

// gitEnv passes credentials to git at runtime only; nothing is written to the mirror's
// config. Fetches use the bot so mirrors don't depend on who triggered them.
func (s *Server) gitEnv(ctx context.Context, r Repo) []string {
	if r.GitHubOwner == "" || !strings.HasPrefix(r.Source, "https://") || s.Bot == nil {
		return nil
	}
	c := s.Bot(ctx, r.GitHubOwner, r.GitHubRepo)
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
	repo, err := s.loadRepo(r.Context(), "name=?", r.PathValue("repo"))
	if errors.Is(err, sql.ErrNoRows) {
		return repo, errf(404, "repo not found")
	}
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
	repo, err := s.repoByPath(r)
	if err != nil {
		return err
	}
	m, err := s.mirror(repo)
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
	s.Events.Publish(Event{Type: "repos"})
	return ok(w, map[string]any{"imported": n, "open": len(prs)})
}

// upsertGitHubPR tracks the PR head through refs/pull/N/head so forks and deleted branches work.
func (s *Server) upsertGitHubPR(ctx context.Context, repo Repo, p gh.PR) (int64, bool, error) {
	var id int64
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, p.Number).Scan(&id)
	if err == nil {
		_, err = s.DB.ExecContext(ctx, `UPDATE prs SET title=?, state=?, base_ref=?, github_url=?, draft=?, updated_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, p.Title, p.State, p.BaseRef, p.URL, p.Draft, id)
		if err == nil {
			s.storeMeta(ctx, id, p.Meta)
		}
		return id, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO prs(repo_id, title, body, author, base_ref, head_ref, state, github_number, github_url, draft) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		repo.ID, p.Title, stripUnbottleBlock(p.Body), p.Author, p.BaseRef, refPull(p.Number), p.State, p.Number, p.URL, p.Draft)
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
