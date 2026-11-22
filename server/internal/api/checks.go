package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

const (
	checkMaxName        = 100
	checkMaxSummary     = 300
	checkMaxDetails     = 16 << 10
	checkMaxURL         = 2048
	checkMaxAgent       = 100
	checkMaxAnnotations = 100
	checkMaxTitle       = 200
	checkMaxMessage     = 4096
	checkMaxCommitAnns  = 1000
	checkKeep           = 20
	checkMaxNames       = 200
	checkMaxBody        = 1 << 20
	checkMaxHeads       = 100
)

var checkNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

var checkStatuses = map[string]bool{"running": true, "passed": true, "failed": true, "neutral": true, "skipped": true}

var checkLevels = map[string]bool{"notice": true, "warning": true, "failure": true}

type checkAnnotation struct {
	Path      string `json:"path"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Side      string `json:"side"`
	Level     string `json:"level"`
	Title     string `json:"title"`
	Message   string `json:"message"`
}

type checkReporter struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type checkReport struct {
	ID              int64             `json:"id"`
	Commit          string            `json:"commit"`
	Name            string            `json:"name"`
	Status          string            `json:"status"`
	Summary         string            `json:"summary"`
	Details         string            `json:"details"`
	URL             string            `json:"url"`
	StartedAt       string            `json:"startedAt"`
	FinishedAt      string            `json:"finishedAt"`
	Reporter        checkReporter     `json:"reporter"`
	Agent           string            `json:"agent"`
	Annotations     []checkAnnotation `json:"annotations"`
	AnnotationCount int               `json:"annotationCount"`
	ReportedAt      string            `json:"reportedAt"`
}

type checkIn struct {
	Commit      string            `json:"commit"`
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	Summary     string            `json:"summary"`
	Details     string            `json:"details"`
	URL         string            `json:"url"`
	StartedAt   string            `json:"startedAt"`
	FinishedAt  string            `json:"finishedAt"`
	Agent       string            `json:"agent"`
	Annotations []checkAnnotation `json:"annotations"`
}

func checkInvalid(field, format string, a ...any) error {
	return errReason(400, "invalid_input", map[string]any{"field": field}, format, a...)
}

func validCommit(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func normalizeTime(field, v string) (string, error) {
	if v == "" {
		return "", nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "", checkInvalid(field, "%s must be an RFC 3339 time", field)
	}
	return t.UTC().Format(time.RFC3339), nil
}

func (in *checkIn) validate() error {
	in.Commit = strings.ToLower(strings.TrimSpace(in.Commit))
	if !validCommit(in.Commit) {
		return checkInvalid("commit", "commit must be a full 40-character commit ID")
	}
	if len(in.Name) == 0 || len(in.Name) > checkMaxName || !checkNameRE.MatchString(in.Name) {
		return checkInvalid("name", "name must be 1 to %d characters of letters, digits and . _ : / -, starting with a letter or digit", checkMaxName)
	}
	if !checkStatuses[in.Status] {
		return checkInvalid("status", "status must be running, passed, failed, neutral or skipped")
	}
	if !utf8.ValidString(in.Summary) || strings.ContainsAny(in.Summary, "\r\n") || len(in.Summary) > checkMaxSummary {
		return checkInvalid("summary", "summary must be one line of at most %d bytes", checkMaxSummary)
	}
	if !utf8.ValidString(in.Details) || len(in.Details) > checkMaxDetails {
		return checkInvalid("details", "details must be at most %d bytes of UTF-8", checkMaxDetails)
	}
	if in.URL != "" {
		u, err := url.Parse(in.URL)
		if err != nil || len(in.URL) > checkMaxURL || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return checkInvalid("url", "url must be an http or https link of at most %d bytes", checkMaxURL)
		}
	}
	if !utf8.ValidString(in.Agent) || strings.ContainsAny(in.Agent, "\r\n") || len(in.Agent) > checkMaxAgent {
		return checkInvalid("agent", "agent must be one line of at most %d bytes", checkMaxAgent)
	}
	var err error
	if in.StartedAt, err = normalizeTime("startedAt", in.StartedAt); err != nil {
		return err
	}
	if in.FinishedAt, err = normalizeTime("finishedAt", in.FinishedAt); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if in.Status == "running" {
		if in.FinishedAt != "" {
			return checkInvalid("finishedAt", "a running check has no finishedAt")
		}
		if in.StartedAt == "" {
			in.StartedAt = now
		}
	} else if in.FinishedAt == "" {
		in.FinishedAt = now
	}
	if len(in.Annotations) > checkMaxAnnotations {
		return checkInvalid("annotations", "at most %d annotations per report", checkMaxAnnotations)
	}
	for i := range in.Annotations {
		a := &in.Annotations[i]
		field := "annotations[" + strconv.Itoa(i) + "]"
		if err := changes.CheckPath(a.Path); err != nil || a.Path == "" {
			return checkInvalid(field+".path", "%s.path must be a repository-relative path", field)
		}
		if a.StartLine < 1 {
			return checkInvalid(field+".startLine", "%s.startLine must be 1 or more", field)
		}
		if a.EndLine == 0 {
			a.EndLine = a.StartLine
		}
		if a.EndLine < a.StartLine {
			return checkInvalid(field+".endLine", "%s.endLine must not be before startLine", field)
		}
		switch a.Side {
		case "":
			a.Side = "right"
		case "left", "right":
		default:
			return checkInvalid(field+".side", "%s.side must be left (the old version) or right (the new one)", field)
		}
		if !checkLevels[a.Level] {
			return checkInvalid(field+".level", "%s.level must be notice, warning or failure", field)
		}
		if !utf8.ValidString(a.Title) || strings.ContainsAny(a.Title, "\r\n") || len(a.Title) > checkMaxTitle {
			return checkInvalid(field+".title", "%s.title must be one line of at most %d bytes", field, checkMaxTitle)
		}
		if !utf8.ValidString(a.Message) || a.Message == "" || len(a.Message) > checkMaxMessage {
			return checkInvalid(field+".message", "%s.message must be 1 to %d bytes of UTF-8", field, checkMaxMessage)
		}
	}
	if in.Annotations == nil {
		in.Annotations = []checkAnnotation{}
	}
	return nil
}

func (s *Server) commitKnown(ctx context.Context, repo Repo, sha string) (bool, error) {
	if m, err := s.mirror(repo); err == nil && m.HasCommit(ctx, sha) {
		return true, nil
	}
	if eng := s.changes.Load(); eng != nil && labEligible(repo) {
		st, err := s.changeStore(ctx, eng, repo, false)
		if err != nil {
			return false, err
		}
		if st != nil {
			if info, err := st.Info(ctx, sha); err == nil && info.Type == "commit" {
				return true, nil
			}
		}
	}
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM revisions v JOIN prs p ON p.id=v.pr_id WHERE p.repo_id=? AND v.head_sha=?`, repo.ID, sha).Scan(&n)
	return n > 0, err
}

func (s *Server) reportCheck(w http.ResponseWriter, r *http.Request) error {
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return withReason(err)
	}
	if p < permWrite {
		return errReason(403, "forbidden", nil, "you need write access to %s to report checks", repo.Name)
	}
	var in checkIn
	if err := changeDecode(w, r, checkMaxBody, &in); err != nil {
		return err
	}
	if err := in.validate(); err != nil {
		return err
	}
	ctx := r.Context()
	known, err := s.commitKnown(ctx, repo, in.Commit)
	if err != nil {
		return err
	}
	if !known {
		return errReason(404, "commit_not_found", map[string]any{"commit": in.Commit}, "%s has no commit %s", repo.Name, in.Commit)
	}
	anns, err := json.Marshal(in.Annotations)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.stillCheckWriter(ctx, tx, repo); err != nil {
		return withReason(err)
	}
	var names, existing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT name), COUNT(*) FILTER (WHERE name=?) FROM check_reports WHERE repo_id=? AND commit_sha=?`,
		in.Name, repo.ID, in.Commit).Scan(&names, &existing); err != nil {
		return err
	}
	if existing == 0 && names >= checkMaxNames {
		return errReason(409, "too_many_checks", map[string]any{"limit": checkMaxNames}, "%s already has %d check names", in.Commit, checkMaxNames)
	}
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(json_array_length(c.annotations)), 0) FROM check_reports c WHERE c.repo_id=? AND c.commit_sha=? AND c.name<>?
		AND c.id=(SELECT MAX(id) FROM check_reports x WHERE x.repo_id=c.repo_id AND x.commit_sha=c.commit_sha AND x.name=c.name)`,
		repo.ID, in.Commit, in.Name).Scan(&others); err != nil {
		return err
	}
	if others+len(in.Annotations) > checkMaxCommitAnns {
		return errReason(409, "too_many_annotations", map[string]any{"limit": checkMaxCommitAnns},
			"the current checks on %.12s would have more than %d annotations together", in.Commit, checkMaxCommitAnns)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO check_reports(repo_id, commit_sha, name, status, summary, details, url, started_at, finished_at, reporter_id, agent, annotations)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, repo.ID, in.Commit, in.Name, in.Status, in.Summary, in.Details, in.URL, in.StartedAt, in.FinishedAt,
		userIDOf(ctx), in.Agent, string(anns))
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `DELETE FROM check_reports WHERE repo_id=? AND commit_sha=? AND name=? AND id NOT IN
		(SELECT id FROM check_reports WHERE repo_id=? AND commit_sha=? AND name=? ORDER BY id DESC LIMIT ?)`,
		repo.ID, in.Commit, in.Name, repo.ID, in.Commit, in.Name, checkKeep); err != nil {
		return err
	}
	out, err := checkByID(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "checks", Tenant: repo.TenantID, Repo: repo.ID})
	return writeJSON(w, http.StatusCreated, out)
}

const checkColumns = `c.id, c.commit_sha, c.name, c.status, c.summary, c.details, c.url, c.started_at, c.finished_at, c.reporter_id,
	COALESCE(NULLIF(u.name,''), u.login, ''), c.agent, c.annotations, c.created_at, json_array_length(c.annotations)`

var checkColumnsLight = strings.NewReplacer("c.annotations,", "'[]',", "c.details,", "'',").Replace(checkColumns)

func scanCheck(sc interface{ Scan(...any) error }) (checkReport, error) {
	var c checkReport
	var anns string
	err := sc.Scan(&c.ID, &c.Commit, &c.Name, &c.Status, &c.Summary, &c.Details, &c.URL, &c.StartedAt, &c.FinishedAt, &c.Reporter.ID,
		&c.Reporter.Name, &c.Agent, &anns, &c.ReportedAt, &c.AnnotationCount)
	if err != nil {
		return c, err
	}
	c.Annotations = []checkAnnotation{}
	if err := json.Unmarshal([]byte(anns), &c.Annotations); err != nil {
		return c, err
	}
	if len(c.Annotations) > checkMaxAnnotations {
		c.Annotations = c.Annotations[:checkMaxAnnotations]
	}
	return c, nil
}

func checkByID(ctx context.Context, q execer, id int64) (checkReport, error) {
	return scanCheck(q.QueryRowContext(ctx, `SELECT `+checkColumns+` FROM check_reports c LEFT JOIN users u ON u.id=c.reporter_id WHERE c.id=?`, id))
}

func (s *Server) latestChecks(ctx context.Context, repoID int64, commit string, full bool) ([]checkReport, bool, error) {
	cols := checkColumnsLight
	if full {
		cols = checkColumns
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+cols+` FROM check_reports c LEFT JOIN users u ON u.id=c.reporter_id
		WHERE c.repo_id=? AND c.commit_sha=? AND c.id=(SELECT MAX(id) FROM check_reports x WHERE x.repo_id=c.repo_id AND x.commit_sha=c.commit_sha AND x.name=c.name)
		ORDER BY c.name LIMIT ?`, repoID, commit, checkMaxNames+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []checkReport{}
	for rows.Next() {
		c, err := scanCheck(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, c)
	}
	truncated := len(out) > checkMaxNames
	if truncated {
		out = out[:checkMaxNames]
	}
	return out, truncated, rows.Err()
}

func commitParam(r *http.Request) (string, error) {
	c := strings.ToLower(r.URL.Query().Get("commit"))
	if !validCommit(c) {
		return "", checkInvalid("commit", "commit must be a full 40-character commit ID")
	}
	return c, nil
}

func (s *Server) listCommitChecks(w http.ResponseWriter, r *http.Request) error {
	repo, _, err := s.accessRepo(r)
	if err != nil {
		return withReason(err)
	}
	commit, err := commitParam(r)
	if err != nil {
		return err
	}
	checks, truncated, err := s.latestChecks(r.Context(), repo.ID, commit, true)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"commit": commit, "checks": checks, "truncated": truncated})
}

func (s *Server) getCheckHistory(w http.ResponseWriter, r *http.Request) error {
	repo, _, err := s.accessRepo(r)
	if err != nil {
		return withReason(err)
	}
	commit, err := commitParam(r)
	if err != nil {
		return err
	}
	name := r.URL.Query().Get("name")
	if len(name) == 0 || len(name) > checkMaxName || !checkNameRE.MatchString(name) {
		return checkInvalid("name", "name must be 1 to %d characters of letters, digits and . _ : / -, starting with a letter or digit", checkMaxName)
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+checkColumns+` FROM check_reports c LEFT JOIN users u ON u.id=c.reporter_id
		WHERE c.repo_id=? AND c.commit_sha=? AND c.name=? ORDER BY c.id DESC LIMIT ?`, repo.ID, commit, name, checkKeep)
	if err != nil {
		return err
	}
	defer rows.Close()
	history := []checkReport{}
	for rows.Next() {
		c, err := scanCheck(rows)
		if err != nil {
			return err
		}
		history = append(history, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(history) == 0 {
		return errReason(404, "check_not_found", nil, "no check %q on %.12s", name, commit)
	}
	return ok(w, map[string]any{"commit": commit, "name": name, "current": history[0], "history": history})
}

type checkSet struct {
	Commit  string        `json:"commit"`
	Current bool          `json:"current"`
	Ago     int           `json:"ago"`
	Checks  []checkReport `json:"checks"`
}

func (s *Server) checkSets(ctx context.Context, repoID int64, commits []string) ([]checkSet, error) {
	out := []checkSet{}
	for i, c := range commits {
		checks, _, err := s.latestChecks(ctx, repoID, c, i == 0)
		if err != nil {
			return nil, err
		}
		if i > 0 && len(checks) == 0 {
			continue
		}
		out = append(out, checkSet{Commit: c, Current: i == 0, Ago: i, Checks: checks})
	}
	return out, nil
}

func prRevisionsNewestFirst(ctx context.Context, q execer, p PR) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT head_sha FROM revisions WHERE pr_id=? ORDER BY seen_at DESC, rowid DESC`, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	if p.HeadSHA != "" {
		out = append(out, p.HeadSHA)
	}
	for len(out) < checkMaxHeads && rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		if sha != p.HeadSHA && validCommit(sha) {
			out = append(out, sha)
		}
	}
	return out, rows.Err()
}

func (s *Server) listPRChecks(w http.ResponseWriter, r *http.Request) error {
	p, repo, err := s.prFromPath(r)
	if err != nil {
		return err
	}
	commits, err := prRevisionsNewestFirst(r.Context(), s.DB, p)
	if err != nil {
		return err
	}
	sets, err := s.checkSets(r.Context(), repo.ID, commits)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"headSha": p.HeadSHA, "revisions": sets})
}

func (s *Server) changeHeadsNewestFirst(ctx context.Context, st *changes.Store, ch changeRow) ([]string, error) {
	out := []string{}
	for cur := ch.Head; cur != "" && len(out) < checkMaxHeads; {
		out = append(out, cur)
		shared, err := st.MainHas(ctx, cur)
		if err != nil {
			return nil, err
		}
		if shared {
			break
		}
		parent, err := st.FirstParent(ctx, cur)
		if errors.Is(err, changes.ErrNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		cur = parent
	}
	return out, nil
}

func (s *Server) listChangeChecks(w http.ResponseWriter, r *http.Request) error {
	c, st, ch, err := s.openChange(r, permRead)
	if err != nil {
		return err
	}
	heads, err := s.changeHeadsNewestFirst(r.Context(), st, ch)
	if err != nil {
		return err
	}
	sets, err := s.checkSets(r.Context(), c.repo.ID, heads)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"head": ch.Head, "heads": sets, "view": checksForView(sets)})
}

func checkToGH(c checkReport, ago int) gh.Check {
	g := gh.Check{Name: c.Name, URL: c.URL, Summary: c.Summary, StartedAt: c.StartedAt, CompletedAt: c.FinishedAt, Source: "unbottle",
		CommitSHA: c.Commit, RevisionsAgo: ago, Reporter: c.Reporter.Name, Agent: c.Agent, Details: c.Details}
	switch c.Status {
	case "running":
		g.Status = "in_progress"
	case "passed":
		g.Status, g.Conclusion = "completed", "success"
	case "failed":
		g.Status, g.Conclusion = "completed", "failure"
	default:
		g.Status, g.Conclusion = "completed", c.Status
	}
	if ago > 0 {
		g.AnnotationCount = c.AnnotationCount
		return g
	}
	for _, a := range c.Annotations {
		g.Annotations = append(g.Annotations, gh.Annotation{Path: a.Path, StartLine: a.StartLine, EndLine: a.EndLine, Side: a.Side, Level: a.Level, Title: a.Title, Message: a.Message})
	}
	return g
}

func checksForView(sets []checkSet) []gh.Check {
	out := []gh.Check{}
	seen := map[string]bool{}
	for _, set := range sets {
		for _, c := range set.Checks {
			if seen[c.Name] {
				continue
			}
			seen[c.Name] = true
			out = append(out, checkToGH(c, set.Ago))
		}
	}
	return out
}

func (s *Server) prHostedChecks(ctx context.Context, p PR, repo Repo) ([]gh.Check, error) {
	commits, err := prRevisionsNewestFirst(ctx, s.DB, p)
	if err != nil || len(commits) == 0 {
		return nil, err
	}
	sets, err := s.checkSets(ctx, repo.ID, commits)
	if err != nil {
		return nil, err
	}
	return checksForView(sets), nil
}

func checkWord(c gh.Check) string {
	switch {
	case c.Status != "completed":
		return "running"
	case c.Conclusion == "success":
		return "passed"
	case c.Conclusion == "failure":
		return "failed"
	}
	return c.Conclusion
}

func (s *Server) stillCheckWriter(ctx context.Context, tx *sql.Tx, repo Repo) error {
	cur, err := scanRepo(tx.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repos WHERE id=?`, repo.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return errf(404, "repo not found")
	}
	if err != nil {
		return err
	}
	if cur.TenantID != repo.TenantID || cur.Authority != repo.Authority || cur.Native != repo.Native {
		return errReason(409, "access_changed", nil, "access to %s changed while the report was sent; report again", repo.Name)
	}
	if repo.Native {
		_, err := s.stillWriter(ctx, tx, repo, permWrite)
		return err
	}
	if repo.Authority != "local" || auth.IsSystem(ctx) || s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev {
		return nil
	}
	id, ok := auth.FromContext(ctx)
	if !ok {
		return errf(401, "sign in required")
	}
	if !s.Auth.StillActive(ctx, tx, id) {
		return errReason(401, "signed_out", nil, "your credentials or workspace membership are no longer valid")
	}
	var p int
	tx.QueryRowContext(ctx, `SELECT perm FROM repo_grants WHERE tenant_id=? AND user_id=? AND repo_id=? AND source='local'`, id.Tenant.ID, id.User.ID, repo.ID).Scan(&p)
	switch {
	case perm(p) < permRead:
		return errf(404, "repo not found")
	case perm(p) < permWrite:
		return errReason(403, "forbidden", nil, "you need write access to %s to report checks", repo.Name)
	}
	return nil
}
