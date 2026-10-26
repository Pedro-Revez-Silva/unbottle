package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
)

// The experimental Continuous Lab (continuous-versioning proof of concept; API contract in
// the core report's API-CONTRACT.md). A lab is attached to one Unbottle-hosted repository
// with local authority and reuses its tenant, membership and local grants; it never reads
// or writes the repository's Git refs. Content is whole-file snapshots in the lab object
// store (continuous.Objects); metadata lives in SQLite (migration 016).
//
// Every lab write: authorizes the request, stores new objects durably, re-authenticates
// the credential, then commits all metadata in one transaction on a connection with
// synchronous=FULL, re-checking membership and the grant inside it. A response is sent
// only after that commit.
//
// Privacy is per snapshot: a change and its revisions are visible only to its owner until
// the owner shares an exact revision; others then see only shared revisions, with the
// title and description captured at share time.

// SetContinuousLab turns the lab on with o as its object store (nil turns it off). It's
// read on every request, so it can change after Routes.
func (s *Server) SetContinuousLab(o *continuous.Objects) { s.lab.Store(o) }

// ContinuousLab is the lab's object store, nil when the lab is off.
func (s *Server) ContinuousLab() *continuous.Objects { return s.lab.Load() }

// labStage runs the test hook, if any, at a named point of a lab write.
func (s *Server) labStage(ctx context.Context, stage string) error {
	if h := s.labHook.Load(); h != nil {
		return (*h)(ctx, stage)
	}
	return nil
}

const (
	labBackend          = "lab"
	labMaxRequestBytes  = 24 << 20
	labMaxInputs        = 20
	labMaxTitle         = 200
	labMaxMessage       = 2000
	labMaxDescription   = 10000
	labListLimit        = 200
	labMaxIdempotencyKB = 128
)

func labRev(id string) RevisionID { return RevisionID{Backend: labBackend, ID: id} }

func labNow() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

var labIDEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newLabID is an unguessable identifier: prefix + 26 base32 characters (128 random bits).
func newLabID(prefix string) string {
	b := make([]byte, 16)
	rand.Read(b)
	return prefix + strings.ToLower(labIDEncoding.EncodeToString(b))
}

func validIdemKey(k string) bool {
	if k == "" || len(k) > labMaxIdempotencyKB {
		return false
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

// labDecode reads a strict JSON body (unknown fields refused) of at most n bytes.
func labDecode(w http.ResponseWriter, r *http.Request, n int64, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, n))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			return errReason(413, "too_large", nil, "the request is larger than %d bytes", n)
		}
		if errors.Is(err, io.EOF) {
			return errReason(400, "invalid_input", nil, "a JSON body is required")
		}
		return errReason(400, "invalid_input", nil, "invalid JSON: %v", err)
	}
	return nil
}

// --- lab context ---

type labRow struct {
	ID, TenantID, RepoID int64
	CreatedBy            int64
	CreatedAt            string
	ChannelVersion       int64
	ChannelRevision      string
	ChannelUpdatedAt     string
	PolicyVersion        int64
	// Workflow: "checkpoints" or "integration", fixed at creation (contract v2).
	Workflow string
	// The development integration head (contract v2).
	IntegrationVersion   int64
	IntegrationRevision  string
	IntegrationUpdatedAt string
}

const labCols = `id, tenant_id, repo_id, created_by, created_at, channel_version, channel_revision, channel_updated_at, policy_version,
	integration_version, integration_revision, integration_updated_at, workflow`

func scanLab(sc interface{ Scan(...any) error }) (labRow, error) {
	var l labRow
	err := sc.Scan(&l.ID, &l.TenantID, &l.RepoID, &l.CreatedBy, &l.CreatedAt, &l.ChannelVersion, &l.ChannelRevision, &l.ChannelUpdatedAt, &l.PolicyVersion,
		&l.IntegrationVersion, &l.IntegrationRevision, &l.IntegrationUpdatedAt, &l.Workflow)
	return l, err
}

type labCtx struct {
	repo Repo
	perm perm
	lab  labRow
	uid  int64
	objs *continuous.Objects
}

func labEligible(repo Repo) bool { return repo.Native && repo.Authority == "local" }

// Lab workflows (contract v2): fixed when the lab is created.
const (
	labIntegration = "integration" // integrate into the development head; candidates freeze its snapshots
	labCheckpoints = "checkpoints" // v1: candidates compose selected shared revisions
)

// requireWorkflow refuses an operation of the other workflow, before anything changes.
func requireWorkflow(l labRow, want string) error {
	if l.Workflow == want {
		return nil
	}
	return errReason(409, "workflow_mismatch", map[string]any{"workflow": l.Workflow, "required": want},
		"this lab uses the %s workflow; that operation belongs to the %s workflow", l.Workflow, want)
}

func errLabDisabled() error {
	return errReason(404, "continuous_disabled", nil, "the Continuous Lab is not enabled on this server")
}

// labAccess resolves the repository (404 when the caller can't read it), requires need,
// and loads its lab.
func (s *Server) labAccess(r *http.Request, need perm) (labCtx, error) {
	objs := s.ContinuousLab()
	if objs == nil {
		return labCtx{}, errLabDisabled()
	}
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return labCtx{}, withReason(err)
	}
	c := labCtx{repo: repo, perm: p, uid: userIDOf(r.Context()), objs: objs}
	if !labEligible(repo) {
		return c, errReason(404, "lab_not_found", map[string]any{"eligible": false, "canCreate": false}, "%s has no lab", repo.Name)
	}
	c.lab, err = scanLab(s.DB.QueryRowContext(r.Context(), `SELECT `+labCols+` FROM lab_labs WHERE repo_id=? AND tenant_id=?`, repo.ID, repo.TenantID))
	if errors.Is(err, sql.ErrNoRows) {
		return c, errReason(404, "lab_not_found", map[string]any{"eligible": true, "canCreate": p >= permAdmin}, "%s has no lab yet", repo.Name)
	}
	if err != nil {
		return c, err
	}
	if p < need {
		return c, errReason(403, "forbidden", nil, "you need %s access to %s", need, repo.Name)
	}
	return c, nil
}

// labTx runs fn in a transaction on a dedicated connection with synchronous=FULL, so a
// commit is on stable storage before the caller acknowledges it. The connection goes back
// to the pool at the database's usual setting (NORMAL), or is discarded if that can't be
// restored. The "commit" test stage runs just before the commit.
func (s *Server) labTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
		return err
	}
	defer func() {
		if _, err := conn.ExecContext(context.Background(), `PRAGMA synchronous=NORMAL`); err != nil {
			conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := s.labStage(ctx, "commit"); err != nil {
		return err
	}
	return tx.Commit()
}

// labWriter re-checks, inside tx, the caller's credential, membership and grant (need),
// and that the lab still exists for the repository. It returns the current lab row.
func (s *Server) labWriter(ctx context.Context, tx *sql.Tx, c labCtx, need perm) (labRow, error) {
	if _, err := s.stillWriter(ctx, tx, c.repo, need); err != nil {
		return labRow{}, withReason(err)
	}
	l, err := scanLab(tx.QueryRowContext(ctx, `SELECT `+labCols+` FROM lab_labs WHERE id=? AND repo_id=?`, c.lab.ID, c.repo.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return l, errReason(404, "lab_not_found", nil, "%s has no lab", c.repo.Name)
	}
	return l, err
}

func labEvent(ctx context.Context, q execer, lab int64, typ string, visibleTo, actor int64, f map[string]any) error {
	str := func(k string) string { v, _ := f[k].(string); return v }
	pv, _ := f["policyVersion"].(int64)
	_, err := q.ExecContext(ctx, `INSERT INTO lab_events(lab_id, type, visible_to, actor_id, change_id, revision_id, candidate_id, release_id, validation_id, policy_version, at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, lab, typ, visibleTo, actor, str("change"), str("revision"), str("candidate"), str("release"), str("validation"), pv, labNow())
	return err
}

// --- idempotency ---

func labRequestHash(route, target string, body any) string {
	b, _ := json.Marshal(struct {
		Route  string `json:"route"`
		Target string `json:"target"`
		Body   any    `json:"body"`
	}{route, target, body})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type labReplay struct {
	status int
	body   []byte
}

// labIdempotent returns the saved response for (lab, caller, key), or nil when the key is
// new. The same key with a different request is a conflict.
func labIdempotent(ctx context.Context, q execer, lab, uid int64, key, hash string) (*labReplay, error) {
	var h, resp string
	var status int
	err := q.QueryRowContext(ctx, `SELECT request_hash, status, response FROM lab_idempotency WHERE lab_id=? AND user_id=? AND key=?`, lab, uid, key).Scan(&h, &status, &resp)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	case h != hash:
		return nil, errReason(409, "idempotency_mismatch", nil, "idempotency key %q was already used for a different request", key)
	}
	return &labReplay{status: status, body: []byte(resp)}, nil
}

func labRemember(ctx context.Context, q execer, lab, uid int64, key, hash string, status int, resp any) error {
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO lab_idempotency(lab_id, user_id, key, request_hash, status, response, created_at) VALUES(?,?,?,?,?,?,?)`,
		lab, uid, key, hash, status, string(b), labNow())
	return err
}

// writeReplay sends a saved response with "replayed": true.
func writeReplay(w http.ResponseWriter, rp *labReplay) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rp.body, &m); err != nil {
		return err
	}
	m["replayed"] = json.RawMessage("true")
	return writeJSON(w, rp.status, m)
}

// --- users ---

type labUser struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func labUserOf(ctx context.Context, q execer, uid int64) labUser {
	u := auth.User{ID: uid}
	q.QueryRowContext(ctx, `SELECT login, name FROM users WHERE id=?`, uid).Scan(&u.Login, &u.Name)
	return labUser{ID: uid, Name: displayHandle(u)}
}

// --- capabilities and the lab itself ---

func (s *Server) continuousCapabilities(w http.ResponseWriter, r *http.Request) error {
	if s.ContinuousLab() == nil {
		return ok(w, map[string]any{"enabled": false, "apiVersion": 2})
	}
	return ok(w, map[string]any{
		"enabled": true, "apiVersion": 2, "backend": labBackend, "integration": true, "workflows": []string{labIntegration, labCheckpoints},
		"limits": map[string]any{
			"maxFiles": continuous.MaxFiles, "maxFileBytes": continuous.MaxFileBytes, "maxTotalBytes": continuous.MaxTotalBytes,
			"maxOperations": continuous.MaxOperations, "maxPathBytes": continuous.MaxPathBytes, "maxSegmentBytes": continuous.MaxSegmentBytes,
			"maxRules": continuous.MaxRules, "maxRequestBytes": labMaxRequestBytes, "maxCandidateInputs": labMaxInputs,
		},
		"ruleKinds": continuous.RuleKinds,
		"exports":   []string{"source_tar", "git_bundle"},
	})
}

type labChannel struct {
	Name      string     `json:"name"`
	Version   int64      `json:"version"`
	Revision  RevisionID `json:"revision"`
	UpdatedAt string     `json:"updatedAt"`
}

type labOut struct {
	Repo          string      `json:"repo"`
	CreatedAt     string      `json:"createdAt"`
	CreatedBy     labUser     `json:"createdBy"`
	Channel       labChannel  `json:"channel"`
	Policy        labPolicyID `json:"policy"`
	LatestRelease *labRelease `json:"latestRelease"`
	Permission    string      `json:"permission"`
	Integration   labIntHead  `json:"integration"`
	Workflow      string      `json:"workflow"`
}

type labPolicyID struct {
	Version   int64  `json:"version"`
	Hash      string `json:"hash"`
	RuleCount int    `json:"ruleCount"`
}

func (s *Server) labView(ctx context.Context, q execer, c labCtx, l labRow) (labOut, error) {
	out := labOut{Repo: c.repo.Name, CreatedAt: l.CreatedAt, CreatedBy: labUserOf(ctx, q, l.CreatedBy),
		Channel:    labChannel{Name: "main", Version: l.ChannelVersion, Revision: labRev(l.ChannelRevision), UpdatedAt: l.ChannelUpdatedAt},
		Permission: c.perm.String(), Integration: labIntHeadOf(l), Workflow: l.Workflow}
	if l.PolicyVersion > 0 {
		p, err := labPolicyAt(ctx, q, l.ID, l.PolicyVersion)
		if err != nil {
			return out, err
		}
		out.Policy = labPolicyID{Version: p.Version, Hash: p.Hash, RuleCount: len(p.Rules)}
	}
	var rel string
	switch err := q.QueryRowContext(ctx, `SELECT id FROM lab_releases WHERE lab_id=? ORDER BY number DESC LIMIT 1`, l.ID).Scan(&rel); {
	case err == nil:
		r, err := labReleaseView(ctx, q, l.ID, rel)
		if err != nil {
			return out, err
		}
		out.LatestRelease = &r
	case !errors.Is(err, sql.ErrNoRows):
		return out, err
	}
	return out, nil
}

func (s *Server) getLab(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	v, err := s.labView(r.Context(), s.DB, c, c.lab)
	if err != nil {
		return err
	}
	return ok(w, v)
}

// createLab attaches a lab to a hosted repository: channel main at version 1 with an
// empty revision. Repository administrators only.
func (s *Server) createLab(w http.ResponseWriter, r *http.Request) error {
	objs := s.ContinuousLab()
	if objs == nil {
		return errLabDisabled()
	}
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return withReason(err)
	}
	if !labEligible(repo) {
		return errReason(409, "not_eligible", nil, "a lab needs a repository hosted by Unbottle with local access control")
	}
	if p < permAdmin {
		return errReason(403, "forbidden", nil, "only administrators of %s can create its lab", repo.Name)
	}
	var in struct {
		Workflow string `json:"workflow"`
	}
	if r.ContentLength != 0 {
		if err := labDecode(w, r, 1<<10, &in); err != nil {
			return err
		}
	}
	switch in.Workflow {
	case "":
		in.Workflow = labIntegration
	case labIntegration, labCheckpoints:
	default:
		return errReason(400, "invalid_input", nil, "workflow must be %s or %s", labIntegration, labCheckpoints)
	}
	ctx, err := s.reverifyWriter(r.Context())
	if err != nil {
		return err
	}
	c := labCtx{repo: repo, perm: p, uid: userIDOf(ctx), objs: objs}
	var out labOut
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.stillWriter(ctx, tx, repo, permAdmin); err != nil {
			return withReason(err)
		}
		var n int
		tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM lab_labs WHERE repo_id=?`, repo.ID).Scan(&n)
		if n > 0 {
			return errReason(409, "lab_exists", nil, "%s already has a lab", repo.Name)
		}
		now, rev := labNow(), newLabID("lrev_")
		res, err := tx.ExecContext(ctx, `INSERT INTO lab_labs(tenant_id, repo_id, created_by, created_at, channel_version, channel_revision, channel_updated_at,
			integration_version, integration_revision, integration_updated_at, workflow) VALUES(?,?,?,?,1,?,?,1,?,?,?)`,
			repo.TenantID, repo.ID, c.uid, now, rev, now, rev, now, in.Workflow)
		if err != nil {
			return err
		}
		lid, _ := res.LastInsertId()
		empty := continuous.Manifest{}
		if err := insertLabRev(ctx, tx, labRevRow{ID: rev, LabID: lid, Kind: "channel", Manifest: empty, ManifestHash: empty.Hash(), Message: "Empty lab channel", CreatedBy: c.uid, CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_channel_history(lab_id, version, revision_id, at) VALUES(?,1,?,?)`, lid, rev, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_integration_history(lab_id, version, revision_id, at) VALUES(?,1,?,?)`, lid, rev, now); err != nil {
			return err
		}
		if err := labEvent(ctx, tx, lid, "lab.created", 0, c.uid, map[string]any{"revision": rev}); err != nil {
			return err
		}
		s.auditTx(ctx, tx, "lab.created", fmt.Sprintf("repo:%d", repo.ID), map[string]any{"lab": lid, "workflow": in.Workflow})
		l, err := scanLab(tx.QueryRowContext(ctx, `SELECT `+labCols+` FROM lab_labs WHERE id=?`, lid))
		if err != nil {
			return err
		}
		c.lab = l
		out, err = s.labView(ctx, tx, c, l)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, out)
}

func (s *Server) getLabChannel(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rows, err := s.DB.QueryContext(ctx, `SELECT version, revision_id, release_id, at FROM lab_channel_history WHERE lab_id=? ORDER BY version DESC LIMIT ?`, c.lab.ID, labListLimit)
	if err != nil {
		return err
	}
	defer rows.Close()
	type hist struct {
		Version  int64      `json:"version"`
		Revision RevisionID `json:"revision"`
		Release  *string    `json:"release"`
		At       string     `json:"at"`
	}
	history := []hist{}
	for rows.Next() {
		var h hist
		var rev, rel string
		if err := rows.Scan(&h.Version, &rev, &rel, &h.At); err != nil {
			return err
		}
		h.Revision = labRev(rev)
		if rel != "" {
			h.Release = &rel
		}
		history = append(history, h)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	l := c.lab
	return ok(w, map[string]any{
		"channel": labChannel{Name: "main", Version: l.ChannelVersion, Revision: labRev(l.ChannelRevision), UpdatedAt: l.ChannelUpdatedAt},
		"history": history,
	})
}

// labRoutes registers the lab's routes. Each answers 404 continuous_disabled while the
// lab is off.
func (s *Server) labRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/continuous", s.continuousCapabilities)
	l := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error {
			if s.ContinuousLab() == nil {
				return errLabDisabled()
			}
			return withReason(fn(w, r))
		})
	}
	const p = "/api/repos/{repo}/lab"
	l("GET "+p, s.getLab)
	l("POST "+p, s.createLab)
	l("GET "+p+"/channel", s.getLabChannel)
	l("GET "+p+"/changes", s.listLabChanges)
	l("POST "+p+"/changes", s.createLabChange)
	l("GET "+p+"/changes/{change}", s.getLabChange)
	l("PATCH "+p+"/changes/{change}", s.patchLabChange)
	l("POST "+p+"/changes/{change}/saves", s.saveLabChange)
	l("POST "+p+"/changes/{change}/shares", s.shareLabChange)
	l("POST "+p+"/changes/{change}/adopt", s.adoptLabRevision)
	l("POST "+p+"/changes/{change}/rebase", s.rebaseLabChange)
	l("GET "+p+"/integration", s.getLabIntegration)
	l("POST "+p+"/integrate", s.integrateLabRevision)
	l("GET "+p+"/revisions/{rev}", s.getLabRevision)
	l("GET "+p+"/revisions/{rev}/manifest", s.getLabManifest)
	l("GET "+p+"/revisions/{rev}/tree", s.getLabTree)
	l("GET "+p+"/revisions/{rev}/file", s.getLabFile)
	l("GET "+p+"/revisions/{rev}/raw", s.getLabRaw)
	l("GET "+p+"/revisions/{rev}/diff", s.getLabDiff)
	l("GET "+p+"/policy", s.getLabPolicy)
	l("PUT "+p+"/policy", s.putLabPolicy)
	l("GET "+p+"/candidates", s.listLabCandidates)
	l("POST "+p+"/candidates", s.createLabCandidate)
	l("GET "+p+"/candidates/{cand}", s.getLabCandidate)
	l("POST "+p+"/candidates/{cand}/validate", s.validateLabCandidate)
	l("GET "+p+"/candidates/{cand}/validations", s.listLabValidations)
	l("POST "+p+"/candidates/{cand}/promote", s.promoteLabCandidate)
	l("GET "+p+"/releases", s.listLabReleases)
	l("GET "+p+"/releases/{rel}", s.getLabRelease)
	l("GET "+p+"/releases/{rel}/artifact", s.getLabArtifact)
	l("GET "+p+"/releases/{rel}/git-bundle", s.getLabGitBundle)
	l("GET "+p+"/events", s.listLabEvents)
}
