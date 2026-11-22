package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
)

const (
	secretFileMaxBytes  = 1 << 20
	secretFilesPerRepo  = 200
	secretFileVersions  = 20
	secretFilesPurpose  = "secret-files"
	secretFileReadMeta  = "secret_file.read"
	secretFileWriteMeta = "secret_file.written"
	secretFileDropMeta  = "secret_file.deleted"
)

type secretFileAuthor struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
}

type secretFileMeta struct {
	Path      string           `json:"path"`
	Version   int64            `json:"version"`
	Size      int64            `json:"size"`
	Deleted   bool             `json:"deleted"`
	UpdatedAt string           `json:"updatedAt"`
	UpdatedBy secretFileAuthor `json:"updatedBy"`
}

type secretFileLimits struct {
	MaxFileBytes int `json:"maxFileBytes"`
	MaxFiles     int `json:"maxFiles"`
	VersionsKept int `json:"versionsKept"`
}

var secretFileLimitsInEffect = secretFileLimits{MaxFileBytes: secretFileMaxBytes, MaxFiles: secretFilesPerRepo, VersionsKept: secretFileVersions}

type secretFileHandler = func(http.ResponseWriter, *http.Request) error

func errSecretFilesDisabled() error {
	return errReason(404, "secret_files_disabled", nil, "secret files are not enabled on this server")
}

func errSecretFileNotFound(p string) error {
	return errReason(404, "secret_file_not_found", map[string]any{"path": p}, "there is no secret file %s", p)
}

func (s *Server) secretFileRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	metadata := func(pattern string, fn secretFileHandler) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error {
			if !s.SecretFiles || s.Auth == nil {
				return errSecretFilesDisabled()
			}
			return withReason(fn(w, r))
		})
	}
	content := func(pattern string, fn secretFileHandler) {
		metadata(pattern, func(w http.ResponseWriter, r *http.Request) error {
			if id, ok := auth.FromContext(r.Context()); !ok || !id.Bearer {
				return errReason(403, "token_required", nil, "secret file contents are sent to and accepted from API tokens only, never a browser session; use the unbottle CLI")
			}
			return fn(w, r)
		})
	}
	metadata("GET /api/repos/{repo}/secret-files", s.listSecretFiles)
	metadata("GET /api/repos/{repo}/secret-files/versions", s.secretFileVersions)
	content("GET /api/repos/{repo}/secret-file", s.readSecretFile)
	content("PUT /api/repos/{repo}/secret-file", s.writeSecretFile)
	content("DELETE /api/repos/{repo}/secret-file", s.deleteSecretFile)
}

func (s *Server) secretFileRepo(r *http.Request) (Repo, error) {
	repo, err := s.repoNamed(r.Context(), r.PathValue("repo"))
	if err != nil {
		return Repo{}, err
	}
	p, err := s.permission(r.Context(), repo)
	if errors.Is(err, errNoAccess) || err == nil && p < permWrite {
		return Repo{}, errf(404, "repo not found")
	}
	if err != nil {
		return Repo{}, err
	}
	if !repo.Native {
		return Repo{}, errReason(409, "not_hosted", nil, "secret files belong to repositories hosted by Unbottle, and %s isn't one", repo.Name)
	}
	return repo, nil
}

const secretFileReservedDir = ".unbottle-change"

func secretFilePath(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if err := changes.CheckPath(p); err != nil {
		return "", errReason(400, "invalid_path", map[string]any{"path": p}, "%v", err)
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.EqualFold(seg, secretFileReservedDir) {
			return "", errReason(400, "invalid_path", map[string]any{"path": p}, "%s is the change client's own folder", secretFileReservedDir)
		}
	}
	return p, nil
}

func (s *Server) stillSecretWriter(ctx context.Context, tx *sql.Tx, repo Repo) error {
	p, err := s.stillWriter(ctx, tx, repo, permWrite)
	if err != nil && (p >= permRead || isHTTP(err, 404)) {
		return errf(404, "repo not found")
	}
	return err
}

func (s *Server) stillSecretWriterToken(ctx context.Context, tx *sql.Tx, repo Repo) (int64, error) {
	if err := s.stillSecretWriter(ctx, tx, repo); err != nil {
		return 0, err
	}
	id, _ := auth.FromContext(ctx)
	var token int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM api_tokens WHERE hash=?`, id.TokenHash).Scan(&token); err != nil {
		return 0, errReason(401, "signed_out", nil, "your API token is no longer valid")
	}
	return token, nil
}

func secretFileContext(repo Repo, p string, version int64) []byte {
	return []byte(fmt.Sprintf("secret-file\x00%d\x00%d\x00%s\x00%d", repo.TenantID, repo.ID, p, version))
}

func formatMS(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }

const secretFileCols = `f.path, f.version, f.size, f.deleted, f.created_at, f.created_by, COALESCE(u.login, ''), COALESCE(u.name, '')`

func scanSecretFile(row interface{ Scan(...any) error }) (secretFileMeta, error) {
	var m secretFileMeta
	var at int64
	err := row.Scan(&m.Path, &m.Version, &m.Size, &m.Deleted, &at, &m.UpdatedBy.ID, &m.UpdatedBy.Login, &m.UpdatedBy.Name)
	m.UpdatedAt = formatMS(at)
	return m, err
}

func (s *Server) secretFileReadTx(ctx context.Context, repo Repo) (*sql.Tx, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := s.stillSecretWriter(ctx, tx, repo); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (s *Server) listSecretFiles(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.secretFileRepo(r)
	if err != nil {
		return err
	}
	tx, err := s.secretFileReadTx(r.Context(), repo)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(r.Context(), `SELECT `+secretFileCols+` FROM secret_files f LEFT JOIN users u ON u.id=f.created_by
		WHERE f.repo_id=? AND f.deleted=0 AND f.version=(SELECT MAX(g.version) FROM secret_files g WHERE g.repo_id=f.repo_id AND g.path=f.path)
		ORDER BY f.path`, repo.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	files := []secretFileMeta{}
	for rows.Next() {
		m, err := scanSecretFile(rows)
		if err != nil {
			return err
		}
		files = append(files, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	tx.Rollback()
	return ok(w, map[string]any{"files": files, "limits": secretFileLimitsInEffect})
}

func (s *Server) secretFileVersions(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.secretFileRepo(r)
	if err != nil {
		return err
	}
	p, err := secretFilePath(r)
	if err != nil {
		return err
	}
	tx, err := s.secretFileReadTx(r.Context(), repo)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(r.Context(), `SELECT `+secretFileCols+` FROM secret_files f LEFT JOIN users u ON u.id=f.created_by
		WHERE f.repo_id=? AND f.path=? ORDER BY f.version DESC`, repo.ID, p)
	if err != nil {
		return err
	}
	defer rows.Close()
	versions := []secretFileMeta{}
	for rows.Next() {
		m, err := scanSecretFile(rows)
		if err != nil {
			return err
		}
		versions = append(versions, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	tx.Rollback()
	if len(versions) == 0 {
		return errSecretFileNotFound(p)
	}
	return ok(w, map[string]any{"path": p, "versions": versions})
}

func (s *Server) secretFileAudit(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, repo Repo, action, p string, version, token int64) error {
	id, _ := auth.FromContext(ctx)
	err := audit.RecordRequired(ctx, q, audit.Entry{TenantID: repo.TenantID, ActorID: id.User.ID, ActorKind: audit.KindUser, Action: action,
		Target: fmt.Sprintf("repo:%d", repo.ID), Detail: map[string]any{"path": p, "version": version, "token": token}})
	if err != nil {
		slog.ErrorContext(ctx, "secret file audit write failed", "action", action, "repo", repo.ID, "err", err)
		return errReason(503, "audit_unavailable", nil, "the audit log can't be written right now, so nothing was done; try again")
	}
	return nil
}

func (s *Server) readSecretFile(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.secretFileRepo(r)
	if err != nil {
		return err
	}
	p, err := secretFilePath(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	token, err := s.stillSecretWriterToken(ctx, tx, repo)
	if err != nil {
		return err
	}
	q := `SELECT version, deleted, sealed FROM secret_files WHERE repo_id=? AND path=? ORDER BY version DESC LIMIT 1`
	args := []any{repo.ID, p}
	if v := r.URL.Query().Get("version"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return errReason(400, "invalid_version", nil, "version must be a positive number")
		}
		q = `SELECT version, deleted, sealed FROM secret_files WHERE repo_id=? AND path=? AND version=?`
		args = append(args, n)
	}
	var version int64
	var deleted bool
	var sealed []byte
	switch err := tx.QueryRowContext(ctx, q, args...).Scan(&version, &deleted, &sealed); {
	case errors.Is(err, sql.ErrNoRows):
		return errSecretFileNotFound(p)
	case err != nil:
		return err
	case deleted:
		return errSecretFileNotFound(p)
	}
	plain, err := s.Auth.Sealer(secretFilesPurpose).Open(sealed, secretFileContext(repo, p, version))
	if err != nil {
		slog.ErrorContext(ctx, "secret file can't be decrypted", "repo", repo.ID, "version", version, "err", err)
		return errReason(500, "secret_file_undecryptable", nil,
			"this secret file can't be decrypted with the server's current UNBOTTLE_SECRET; it was written under another secret, or the stored copy is damaged")
	}
	if err := s.secretFileAudit(ctx, tx, repo, secretFileReadMeta, p, version, token); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Unbottle-Secret-Version", strconv.FormatInt(version, 10))
	w.Header().Set("Content-Length", strconv.Itoa(len(plain)))
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(plain)
	return err
}

func readSecretFileBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	tooLarge := errReason(413, "too_large", map[string]any{"maxFileBytes": secretFileMaxBytes}, "a secret file can hold at most %d bytes", secretFileMaxBytes)
	if r.ContentLength > secretFileMaxBytes {
		return nil, tooLarge
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, secretFileMaxBytes))
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return nil, tooLarge
	}
	return body, err
}

type secretFileLatest struct {
	version int64
	live    bool
}

func latestSecretFile(ctx context.Context, tx *sql.Tx, repo Repo, p string) (secretFileLatest, error) {
	var l secretFileLatest
	var deleted bool
	err := tx.QueryRowContext(ctx, `SELECT version, deleted FROM secret_files WHERE repo_id=? AND path=? ORDER BY version DESC LIMIT 1`, repo.ID, p).Scan(&l.version, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return l, nil
	}
	l.live = err == nil && !deleted
	return l, err
}

func (s *Server) recordSecretFileVersion(ctx context.Context, repo Repo, p string, sealFor func(version int64) ([]byte, error), size int64, deleting bool) (secretFileMeta, bool, error) {
	id, _ := auth.FromContext(ctx)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return secretFileMeta{}, false, err
	}
	defer tx.Rollback()
	token, err := s.stillSecretWriterToken(ctx, tx, repo)
	if err != nil {
		return secretFileMeta{}, false, err
	}
	latest, err := latestSecretFile(ctx, tx, repo, p)
	if err != nil {
		return secretFileMeta{}, false, err
	}
	switch {
	case deleting && !latest.live:
		return secretFileMeta{}, false, errSecretFileNotFound(p)
	case !deleting && !latest.live:
		var live int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM secret_files f WHERE f.repo_id=? AND f.deleted=0
			AND f.version=(SELECT MAX(g.version) FROM secret_files g WHERE g.repo_id=f.repo_id AND g.path=f.path)`, repo.ID).Scan(&live); err != nil {
			return secretFileMeta{}, false, err
		}
		if live >= secretFilesPerRepo {
			return secretFileMeta{}, false, errReason(409, "too_many_secret_files", map[string]any{"maxFiles": secretFilesPerRepo},
				"%s already has %d secret files, the most a repository can hold; remove one first", repo.Name, secretFilesPerRepo)
		}
		var other string
		err := tx.QueryRowContext(ctx, `SELECT f.path FROM secret_files f WHERE f.repo_id=? AND f.deleted=0
			AND f.version=(SELECT MAX(g.version) FROM secret_files g WHERE g.repo_id=f.repo_id AND g.path=f.path)
			AND (substr(f.path, 1, length(?)+1) = ? || '/' OR substr(?, 1, length(f.path)+1) = f.path || '/') LIMIT 1`, repo.ID, p, p, p).Scan(&other)
		switch {
		case err == nil:
			return secretFileMeta{}, false, errReason(409, "path_conflict", map[string]any{"conflictsWith": other},
				"%s and the secret file %s can't both exist: one would be a folder of the other", p, other)
		case !errors.Is(err, sql.ErrNoRows):
			return secretFileMeta{}, false, err
		}
	}
	version := latest.version + 1
	var sealed []byte
	if !deleting {
		if sealed, err = sealFor(version); err != nil {
			return secretFileMeta{}, false, err
		}
	}
	now := nowMS()
	if _, err := tx.ExecContext(ctx, `INSERT INTO secret_files(repo_id, tenant_id, path, version, size, deleted, sealed, created_by, token_id, created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		repo.ID, repo.TenantID, p, version, size, deleting, sealed, id.User.ID, token, now); err != nil {
		return secretFileMeta{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM secret_files WHERE repo_id=? AND path=? AND version<=?`, repo.ID, p, version-secretFileVersions); err != nil {
		return secretFileMeta{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM secret_files WHERE repo_id=? AND path IN (SELECT f.path FROM secret_files f WHERE f.repo_id=? AND f.deleted=1
		AND f.version=(SELECT MAX(g.version) FROM secret_files g WHERE g.repo_id=f.repo_id AND g.path=f.path) ORDER BY f.rowid DESC LIMIT -1 OFFSET ?)
		AND version < (SELECT MAX(h.version) FROM secret_files h WHERE h.repo_id=secret_files.repo_id AND h.path=secret_files.path)`,
		repo.ID, repo.ID, secretFilesPerRepo); err != nil {
		return secretFileMeta{}, false, err
	}
	action := secretFileWriteMeta
	if deleting {
		action = secretFileDropMeta
	}
	if err := s.secretFileAudit(ctx, tx, repo, action, p, version, token); err != nil {
		return secretFileMeta{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return secretFileMeta{}, false, err
	}
	var login, name string
	s.DB.QueryRowContext(ctx, `SELECT login, name FROM users WHERE id=?`, id.User.ID).Scan(&login, &name)
	return secretFileMeta{Path: p, Version: version, Size: size, Deleted: deleting, UpdatedAt: formatMS(now),
		UpdatedBy: secretFileAuthor{ID: id.User.ID, Login: login, Name: name}}, !latest.live, nil
}

func (s *Server) writeSecretFile(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.secretFileRepo(r)
	if err != nil {
		return err
	}
	p, err := secretFilePath(r)
	if err != nil {
		return err
	}
	body, err := readSecretFileBody(w, r)
	if err != nil {
		return err
	}
	sealer := s.Auth.Sealer(secretFilesPurpose)
	meta, created, err := s.recordSecretFileVersion(r.Context(), repo, p, func(version int64) ([]byte, error) {
		return sealer.Seal(body, secretFileContext(repo, p, version))
	}, int64(len(body)), false)
	if err != nil {
		return err
	}
	if created {
		return writeJSON(w, http.StatusCreated, meta)
	}
	return ok(w, meta)
}

func (s *Server) deleteSecretFile(w http.ResponseWriter, r *http.Request) error {
	repo, err := s.secretFileRepo(r)
	if err != nil {
		return err
	}
	p, err := secretFilePath(r)
	if err != nil {
		return err
	}
	meta, _, err := s.recordSecretFileVersion(r.Context(), repo, p, nil, 0, true)
	if err != nil {
		return err
	}
	return ok(w, meta)
}
