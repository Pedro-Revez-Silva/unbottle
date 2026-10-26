package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
)

// --- policy ---

type labPolicy struct {
	Version   int64             `json:"version"`
	Hash      string            `json:"hash"`
	Rules     []continuous.Rule `json:"rules"`
	UpdatedAt string            `json:"updatedAt,omitempty"`
	UpdatedBy *labUser          `json:"updatedBy,omitempty"`
	createdBy int64
}

func labPolicyAt(ctx context.Context, q execer, lab, version int64) (labPolicy, error) {
	p := labPolicy{Version: version, Rules: []continuous.Rule{}}
	if version == 0 {
		return p, nil
	}
	var rules string
	err := q.QueryRowContext(ctx, `SELECT rules, hash, created_by, created_at FROM lab_policies WHERE lab_id=? AND version=?`, lab, version).
		Scan(&rules, &p.Hash, &p.createdBy, &p.UpdatedAt)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(rules), &p.Rules); err != nil {
		return p, err
	}
	if continuous.PolicyHash(p.Rules) != p.Hash {
		return p, fmt.Errorf("policy %d: %w", version, continuous.ErrIntegrity)
	}
	return p, nil
}

func (s *Server) getLabPolicy(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	v := c.lab.PolicyVersion
	if q := r.URL.Query().Get("version"); q != "" {
		n, err := strconv.ParseInt(q, 10, 64)
		if err != nil || n < 1 || n > c.lab.PolicyVersion {
			return errLabNotFound("policy version", q)
		}
		v = n
	}
	ctx := r.Context()
	p, err := labPolicyAt(ctx, s.DB, c.lab.ID, v)
	if err != nil {
		return err
	}
	if p.createdBy != 0 {
		u := labUserOf(ctx, s.DB, p.createdBy)
		p.UpdatedBy = &u
	}
	return ok(w, p)
}

// putLabPolicy sets a new policy version (repository administrators only).
func (s *Server) putLabPolicy(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permAdmin)
	if err != nil {
		return err
	}
	var in struct {
		ExpectedVersion *int64            `json:"expectedVersion"`
		Rules           []continuous.Rule `json:"rules"`
	}
	if err := labDecode(w, r, 256<<10, &in); err != nil {
		return err
	}
	if in.ExpectedVersion == nil {
		return errReason(400, "invalid_input", nil, "expectedVersion is required")
	}
	if err := continuous.CheckRules(in.Rules); err != nil {
		return errReason(400, "invalid_input", nil, "%v", err)
	}
	ctx, err := s.reverifyWriter(r.Context())
	if err != nil {
		return err
	}
	var out labPolicy
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permAdmin)
		if err != nil {
			return err
		}
		if l.PolicyVersion != *in.ExpectedVersion {
			return errReason(409, "stale_policy_version", map[string]any{"version": l.PolicyVersion}, "the policy is at version %d", l.PolicyVersion)
		}
		v, hash, now := l.PolicyVersion+1, continuous.PolicyHash(in.Rules), labNow()
		rules, _ := json.Marshal(in.Rules)
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_policies(lab_id, version, rules, hash, created_by, created_at) VALUES(?,?,?,?,?,?)`, l.ID, v, string(rules), hash, c.uid, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE lab_labs SET policy_version=? WHERE id=? AND policy_version=?`, v, l.ID, l.PolicyVersion); err != nil {
			return err
		}
		if err := labEvent(ctx, tx, l.ID, "policy.updated", 0, c.uid, map[string]any{"policyVersion": v}); err != nil {
			return err
		}
		s.auditTx(ctx, tx, "lab.policy_updated", fmt.Sprintf("repo:%d", c.repo.ID), map[string]any{"version": v, "hash": hash, "rules": len(in.Rules)})
		u := labUserOf(ctx, tx, c.uid)
		out = labPolicy{Version: v, Hash: hash, Rules: in.Rules, UpdatedAt: now, UpdatedBy: &u}
		return nil
	})
	if err != nil {
		return err
	}
	return ok(w, out)
}

// --- candidates ---

type labCandRow struct {
	ID, RevisionID, BaseRevision, ManifestHash, PolicyHash, CreatedAt, ReleaseID string
	LabID, BaseVersion, PolicyVersion, CreatedBy                                 int64
	// A candidate freezing an integration snapshot (0 and '' otherwise).
	IntegrationVersion  int64
	IntegrationRevision string
}

func loadLabCand(ctx context.Context, q execer, lab int64, id string) (labCandRow, error) {
	var c labCandRow
	if !strings.HasPrefix(id, "cand_") || len(id) > 64 {
		return c, errLabNotFound("candidate", id)
	}
	err := q.QueryRowContext(ctx, `SELECT id, lab_id, revision_id, base_version, base_revision, manifest_hash, policy_version, policy_hash, created_by, created_at, release_id,
		integration_version, integration_revision FROM lab_candidates WHERE id=? AND lab_id=?`, id, lab).
		Scan(&c.ID, &c.LabID, &c.RevisionID, &c.BaseVersion, &c.BaseRevision, &c.ManifestHash, &c.PolicyVersion, &c.PolicyHash, &c.CreatedBy, &c.CreatedAt, &c.ReleaseID,
			&c.IntegrationVersion, &c.IntegrationRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return c, errLabNotFound("candidate", id)
	}
	return c, err
}

type labInputOut struct {
	Change   string     `json:"change"`
	Revision RevisionID `json:"revision"`
	Title    string     `json:"title"`
}

type labIntRef struct {
	Version  int64      `json:"version"`
	Revision RevisionID `json:"revision"`
}

type labPolicyRef struct {
	Version int64  `json:"version"`
	Hash    string `json:"hash"`
}

type labCandOut struct {
	ID               string         `json:"id"`
	Revision         RevisionID     `json:"revision"`
	Base             labBase        `json:"base"`
	Inputs           []labInputOut  `json:"inputs"`
	ManifestHash     string         `json:"manifestHash"`
	Policy           labPolicyRef   `json:"policy"`
	Status           string         `json:"status"`
	LatestValidation *labValidation `json:"latestValidation"`
	Release          *string        `json:"release"`
	Integration      *labIntRef     `json:"integration"`
	CreatedBy        labUser        `json:"createdBy"`
	CreatedAt        string         `json:"createdAt"`
}

type labValidation struct {
	ID           string              `json:"id"`
	Candidate    string              `json:"candidate"`
	ManifestHash string              `json:"manifestHash"`
	Policy       labPolicyRef        `json:"policy"`
	Status       string              `json:"status"`
	Results      []continuous.Result `json:"results"`
	Receipt      string              `json:"receipt"`
	StartedAt    string              `json:"startedAt"`
	CompletedAt  string              `json:"completedAt"`
	RunBy        labUser             `json:"runBy"`
	Scope        string              `json:"scope"`
}

const labValidationCols = `id, candidate_id, manifest_hash, policy_version, policy_hash, status, results, receipt, started_at, completed_at, run_by`

func scanLabValidation(ctx context.Context, q execer, sc interface{ Scan(...any) error }) (labValidation, error) {
	var v labValidation
	var results string
	var by int64
	if err := sc.Scan(&v.ID, &v.Candidate, &v.ManifestHash, &v.Policy.Version, &v.Policy.Hash, &v.Status, &results, &v.Receipt, &v.StartedAt, &v.CompletedAt, &by); err != nil {
		return v, err
	}
	if err := json.Unmarshal([]byte(results), &v.Results); err != nil {
		return v, err
	}
	v.RunBy, v.Scope = labUserOf(ctx, q, by), "declarative-rules-only"
	return v, nil
}

func latestLabValidation(ctx context.Context, q execer, cand string) (*labValidation, error) {
	v, err := scanLabValidation(ctx, q, q.QueryRowContext(ctx, `SELECT `+labValidationCols+` FROM lab_validations WHERE candidate_id=? ORDER BY seq DESC LIMIT 1`, cand))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func labCandInputs(ctx context.Context, q execer, cand string) ([]labInputOut, error) {
	rows, err := q.QueryContext(ctx, `SELECT change_id, revision_id, title FROM lab_candidate_inputs WHERE candidate_id=? ORDER BY position`, cand)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []labInputOut{}
	for rows.Next() {
		var in labInputOut
		var rev string
		if err := rows.Scan(&in.Change, &rev, &in.Title); err != nil {
			return nil, err
		}
		in.Revision = labRev(rev)
		out = append(out, in)
	}
	return out, rows.Err()
}

func labCandView(ctx context.Context, q execer, cr labCandRow) (labCandOut, error) {
	out := labCandOut{ID: cr.ID, Revision: labRev(cr.RevisionID), Base: mkLabBase("channel", cr.BaseVersion, cr.BaseRevision),
		ManifestHash: cr.ManifestHash, Policy: labPolicyRef{cr.PolicyVersion, cr.PolicyHash}, CreatedBy: labUserOf(ctx, q, cr.CreatedBy), CreatedAt: cr.CreatedAt}
	if cr.IntegrationRevision != "" {
		out.Integration = &labIntRef{Version: cr.IntegrationVersion, Revision: labRev(cr.IntegrationRevision)}
	}
	var err error
	if out.Inputs, err = labCandInputs(ctx, q, cr.ID); err != nil {
		return out, err
	}
	if out.LatestValidation, err = latestLabValidation(ctx, q, cr.ID); err != nil {
		return out, err
	}
	switch {
	case cr.ReleaseID != "":
		rel := cr.ReleaseID
		out.Status, out.Release = "promoted", &rel
	case out.LatestValidation == nil:
		out.Status = "pending"
	case out.LatestValidation.Status == "passed":
		out.Status = "passed"
	default:
		out.Status = "failed"
	}
	return out, nil
}

func (s *Server) listLabCandidates(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM lab_candidates WHERE lab_id=? ORDER BY created_at DESC, rowid DESC LIMIT ?`, c.lab.ID, labListLimit)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := []labCandOut{}
	for _, id := range ids {
		cr, err := loadLabCand(ctx, s.DB, c.lab.ID, id)
		if err != nil {
			return err
		}
		v, err := labCandView(ctx, s.DB, cr)
		if err != nil {
			return err
		}
		out = append(out, v)
	}
	return ok(w, map[string]any{"candidates": out})
}

func (s *Server) getLabCandidate(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	cr, err := loadLabCand(r.Context(), s.DB, c.lab.ID, r.PathValue("cand"))
	if err != nil {
		return err
	}
	v, err := labCandView(r.Context(), s.DB, cr)
	if err != nil {
		return err
	}
	return ok(w, v)
}

// promotedRevision reports whether rev was an input of a promoted candidate of lab.
func promotedRevision(ctx context.Context, q execer, lab int64, rev string) bool {
	var n int
	q.QueryRowContext(ctx, `SELECT COUNT(*) FROM lab_candidate_inputs i JOIN lab_candidates c ON c.id=i.candidate_id
		WHERE c.lab_id=? AND c.release_id<>'' AND i.revision_id=?`, lab, rev).Scan(&n)
	return n > 0
}

type labCandIn struct {
	BaseChannelVersion *int64   `json:"baseChannelVersion"`
	Inputs             []string `json:"inputs,omitempty"`
	IntegrationVersion *int64   `json:"integrationVersion,omitempty"`
	IdempotencyKey     string   `json:"idempotencyKey,omitempty"`
}

// composeCandidate checks the inputs (shared, one per change, dependency closure) and
// composes them onto the channel revision base, three-way from each input's change base.
func composeCandidate(ctx context.Context, q execer, c labCtx, l labRow, ids []string) (continuous.Manifest, []labRevRow, []string, error) {
	var inputs []labRevRow
	byChange := map[string]string{}
	for _, id := range ids {
		r, err := visibleLabRev(ctx, q, c, id, true)
		if err != nil {
			return nil, nil, nil, err
		}
		if r.ChangeID == "" || r.SharedAt == "" {
			return nil, nil, nil, errReason(400, "invalid_input", nil, "candidate inputs must be shared change revisions; %s isn't", id)
		}
		if prev, dup := byChange[r.ChangeID]; dup {
			return nil, nil, nil, errReason(400, "invalid_input", nil, "%s and %s are revisions of the same change", prev, id)
		}
		byChange[r.ChangeID] = r.ID
		inputs = append(inputs, r)
	}
	for _, r := range inputs {
		for _, d := range r.Deps {
			have, ok := byChange[d.Change]
			switch {
			case ok && have == d.Revision:
			case ok:
				return nil, nil, nil, errReason(409, "dependency_mismatch", map[string]any{"dependency": labDepOut{d.Change, labRev(d.Revision)}, "input": labDepOut{d.Change, labRev(have)}},
					"%s depends on %s, but the candidate includes %s of that change", r.ID, d.Revision, have)
			case promotedRevision(ctx, q, l.ID, d.Revision):
			default:
				return nil, nil, nil, errReason(409, "dependency_missing", map[string]any{"dependency": labDepOut{d.Change, labRev(d.Revision)}, "input": labRev(r.ID)},
					"%s depends on %s of change %s; include it", r.ID, d.Revision, d.Change)
			}
		}
	}
	base, err := loadLabRev(ctx, q, l.ID, l.ChannelRevision, true)
	if err != nil {
		return nil, nil, nil, err
	}
	comp := continuous.NewComposer(base.Manifest, "")
	var conflicts []continuous.Conflict
	bases := map[string]continuous.Manifest{}
	for _, r := range inputs {
		b, ok := bases[r.BaseRevision]
		if !ok {
			br, err := loadLabRev(ctx, q, l.ID, r.BaseRevision, true)
			if err != nil {
				return nil, nil, nil, err
			}
			b, bases[r.BaseRevision] = br.Manifest, br.Manifest
		}
		conflicts = append(conflicts, comp.Apply(b, r.Manifest, r.ID)...)
	}
	if len(conflicts) > 0 {
		return nil, nil, nil, labConflict(conflicts)
	}
	m, err := comp.Result()
	if err != nil {
		return nil, nil, nil, composeErr(err)
	}
	parents := []string{base.ID}
	for _, r := range inputs {
		parents = append(parents, r.ID)
	}
	return m, inputs, parents, nil
}

func (s *Server) createLabCandidate(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in labCandIn
	if err := labDecode(w, r, 64<<10, &in); err != nil {
		return err
	}
	switch {
	case in.BaseChannelVersion == nil:
		return errReason(400, "invalid_input", nil, "baseChannelVersion is required")
	case in.IntegrationVersion != nil && len(in.Inputs) > 0:
		return errReason(400, "invalid_input", nil, "give inputs or integrationVersion, not both")
	case in.IntegrationVersion == nil && (len(in.Inputs) == 0 || len(in.Inputs) > labMaxInputs):
		return errReason(400, "invalid_input", nil, "a candidate needs 1 to %d inputs", labMaxInputs)
	case in.IdempotencyKey != "" && !validIdemKey(in.IdempotencyKey):
		return errReason(400, "invalid_input", nil, "idempotencyKey: 1-%d of A-Z a-z 0-9 . _ : -", labMaxIdempotencyKB)
	}
	want := labCheckpoints
	if in.IntegrationVersion != nil {
		want = labIntegration
	}
	if err := requireWorkflow(c.lab, want); err != nil {
		return err
	}
	ctx := r.Context()
	hash := labRequestHash("candidate", "", in)
	if in.IdempotencyKey != "" {
		if rp, err := labIdempotent(ctx, s.DB, c.lab.ID, c.uid, in.IdempotencyKey, hash); err != nil || rp != nil {
			if err != nil {
				return err
			}
			return writeReplay(w, rp)
		}
	}
	if *in.BaseChannelVersion != c.lab.ChannelVersion {
		return errReason(409, "stale_channel", map[string]any{"channelVersion": c.lab.ChannelVersion}, "the channel is at version %d", c.lab.ChannelVersion)
	}
	if ctx, err = s.reverifyWriter(ctx); err != nil {
		return err
	}
	var out labCandOut
	var replay *labReplay
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permWrite)
		if err != nil {
			return err
		}
		if in.IdempotencyKey != "" {
			if replay, err = labIdempotent(ctx, tx, l.ID, c.uid, in.IdempotencyKey, hash); err != nil || replay != nil {
				return err
			}
		}
		if *in.BaseChannelVersion != l.ChannelVersion {
			return errReason(409, "stale_channel", map[string]any{"channelVersion": l.ChannelVersion}, "the channel is at version %d", l.ChannelVersion)
		}
		if err := requireWorkflow(l, want); err != nil {
			return err
		}
		// Composed inside the transaction: the channel can't move under it.
		var m continuous.Manifest
		var inputs []labRevRow
		var parents []string
		var intRev string
		if in.IntegrationVersion != nil {
			// The whole content is one exact integration snapshot.
			if intRev, err = labIntegrationAt(ctx, tx, l, *in.IntegrationVersion); err != nil {
				return err
			}
			snap, err := loadLabRev(ctx, tx, l.ID, intRev, true)
			if err != nil {
				return err
			}
			m, parents = snap.Manifest, []string{snap.ID}
		} else if m, inputs, parents, err = composeCandidate(ctx, tx, c, l, in.Inputs); err != nil {
			return err
		}
		var intVersion int64
		if in.IntegrationVersion != nil {
			intVersion = *in.IntegrationVersion
		}
		pol, err := labPolicyAt(ctx, tx, l.ID, l.PolicyVersion)
		if err != nil {
			return err
		}
		now, id, rev := labNow(), newLabID("cand_"), newLabID("lrev_")
		if err := insertLabRev(ctx, tx, labRevRow{ID: rev, LabID: l.ID, Kind: "candidate", Parents: parents, BaseVersion: l.ChannelVersion, BaseRevision: l.ChannelRevision,
			Manifest: m, ManifestHash: m.Hash(), Message: "Candidate " + id, CreatedBy: c.uid, CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_candidates(id, lab_id, revision_id, base_version, base_revision, manifest_hash, policy_version, policy_hash, created_by, created_at,
			integration_version, integration_revision) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, l.ID, rev, l.ChannelVersion, l.ChannelRevision, m.Hash(), pol.Version, pol.Hash, c.uid, now,
			intVersion, intRev); err != nil {
			return err
		}
		for i, r := range inputs {
			var title string
			tx.QueryRowContext(ctx, `SELECT title FROM lab_shares WHERE revision_id=?`, r.ID).Scan(&title)
			if _, err := tx.ExecContext(ctx, `INSERT INTO lab_candidate_inputs(candidate_id, position, change_id, revision_id, title) VALUES(?,?,?,?,?)`, id, i, r.ChangeID, r.ID, title); err != nil {
				return err
			}
		}
		if err := labEvent(ctx, tx, l.ID, "candidate.created", 0, c.uid, map[string]any{"candidate": id, "revision": rev}); err != nil {
			return err
		}
		cr, err := loadLabCand(ctx, tx, l.ID, id)
		if err != nil {
			return err
		}
		if out, err = labCandView(ctx, tx, cr); err != nil {
			return err
		}
		if in.IdempotencyKey != "" {
			return labRemember(ctx, tx, l.ID, c.uid, in.IdempotencyKey, hash, http.StatusCreated, out)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if replay != nil {
		return writeReplay(w, replay)
	}
	return writeJSON(w, http.StatusCreated, out)
}

// --- validation ---

func labReceipt(cand, manifestHash, policyHash string, results []continuous.Result) string {
	b, _ := json.Marshal(results)
	h := sha256.New()
	fmt.Fprintf(h, "unbottle-lab-validation-v1\n%s\n%s\n%s\n", cand, manifestHash, policyHash)
	h.Write(b)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// validateLabCandidate runs the candidate's bound policy over its stored content, on the
// server. Nothing a client sends can set the outcome.
func (s *Server) validateLabCandidate(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	// The body is empty or {}: an outcome, status or result can't be submitted.
	var in struct{}
	if r.ContentLength != 0 {
		if err := labDecode(w, r, 1<<10, &in); err != nil {
			return err
		}
	}
	ctx := r.Context()
	cr, err := loadLabCand(ctx, s.DB, c.lab.ID, r.PathValue("cand"))
	if err != nil {
		return err
	}
	pol, err := labPolicyAt(ctx, s.DB, c.lab.ID, cr.PolicyVersion)
	if err != nil {
		return err
	}
	if len(pol.Rules) == 0 {
		return errReason(409, "policy_missing", nil, "this candidate was created without a policy; set one and create a new candidate")
	}
	started := labNow()
	var results []continuous.Result
	status := "passed"
	rev, err := loadLabRev(ctx, s.DB, c.lab.ID, cr.RevisionID, true)
	switch {
	case errors.Is(err, continuous.ErrIntegrity) || err == nil && (rev.ManifestHash != cr.ManifestHash || rev.Kind != "candidate"):
		status = "error"
		results = []continuous.Result{{Rule: "integrity", Kind: "integrity", Status: "error", Message: "the candidate's stored manifest doesn't match its hash"}}
	case err != nil:
		return err
	default:
		// Every object of the candidate is read back and re-hashed first, whether or not a
		// rule looks at it: a pass never covers content that is missing or damaged.
		read := labRead(c)
		cache := map[string][]byte{}
		for _, e := range rev.Manifest {
			b, err := read(e)
			if err != nil {
				status = "error"
				results = append(results, continuous.Result{Rule: "integrity", Kind: "integrity", Status: "error", Message: e.Path + ": stored content is missing or doesn't match its hash"})
				continue
			}
			cache[e.Path] = b
		}
		if status == "error" {
			break
		}
		results = continuous.Evaluate(pol.Rules, rev.Manifest, func(e continuous.Entry) ([]byte, error) { return cache[e.Path], nil })
		for _, res := range results {
			if res.Status == "error" {
				status = "error"
				break
			}
			if res.Status != "passed" {
				status = "failed"
			}
		}
	}
	if err := s.labStage(ctx, "validating"); err != nil {
		return err
	}
	if ctx, err = s.reverifyWriter(ctx); err != nil {
		return err
	}
	var out labValidation
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permWrite)
		if err != nil {
			return err
		}
		id, now := newLabID("val_"), labNow()
		receipt := labReceipt(cr.ID, cr.ManifestHash, pol.Hash, results)
		b, _ := json.Marshal(results)
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_validations(id, lab_id, candidate_id, manifest_hash, policy_version, policy_hash, status, results, receipt, run_by, started_at, completed_at, seq)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?, (SELECT COALESCE(MAX(seq),0)+1 FROM lab_validations WHERE candidate_id=?))`,
			id, l.ID, cr.ID, cr.ManifestHash, pol.Version, pol.Hash, status, string(b), receipt, c.uid, started, now, cr.ID); err != nil {
			return err
		}
		if err := labEvent(ctx, tx, l.ID, "candidate.validated", 0, c.uid, map[string]any{"candidate": cr.ID, "validation": id}); err != nil {
			return err
		}
		out, err = scanLabValidation(ctx, tx, tx.QueryRowContext(ctx, `SELECT `+labValidationCols+` FROM lab_validations WHERE id=?`, id))
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, out)
}

func (s *Server) listLabValidations(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	cr, err := loadLabCand(ctx, s.DB, c.lab.ID, r.PathValue("cand"))
	if err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+labValidationCols+` FROM lab_validations WHERE candidate_id=? ORDER BY seq DESC LIMIT ?`, cr.ID, labListLimit)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []labValidation{}
	for rows.Next() {
		v, err := scanLabValidation(ctx, s.DB, rows)
		if err != nil {
			return err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return ok(w, map[string]any{"validations": out})
}

// --- promotion and releases ---

type labArtifact struct {
	Format string `json:"format"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type labRelease struct {
	ID              string       `json:"id"`
	Number          int64        `json:"number"`
	Candidate       string       `json:"candidate"`
	Revision        RevisionID   `json:"revision"`
	Channel         labChannelV  `json:"channel"`
	ManifestHash    string       `json:"manifestHash"`
	Validation      string       `json:"validation"`
	Policy          labPolicyRef `json:"policy"`
	Artifact        labArtifact  `json:"artifact"`
	PreviousRelease *string      `json:"previousRelease"`
	PromotedBy      labUser      `json:"promotedBy"`
	PromotedAt      string       `json:"promotedAt"`
}

type labChannelV struct {
	Name    string `json:"name"`
	Version int64  `json:"version"`
}

func labReleaseView(ctx context.Context, q execer, lab int64, id string) (labRelease, error) {
	var r labRelease
	var rev, prev string
	var by int64
	if !strings.HasPrefix(id, "rel_") || len(id) > 64 {
		return r, errLabNotFound("release", id)
	}
	err := q.QueryRowContext(ctx, `SELECT id, number, candidate_id, revision_id, channel_version, manifest_hash, validation_id, policy_version, policy_hash,
		artifact_sha256, artifact_size, previous_release, promoted_by, promoted_at FROM lab_releases WHERE id=? AND lab_id=?`, id, lab).
		Scan(&r.ID, &r.Number, &r.Candidate, &rev, &r.Channel.Version, &r.ManifestHash, &r.Validation, &r.Policy.Version, &r.Policy.Hash,
			&r.Artifact.SHA256, &r.Artifact.Size, &prev, &by, &r.PromotedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errLabNotFound("release", id)
	}
	if err != nil {
		return r, err
	}
	r.Revision, r.Channel.Name, r.Artifact.Format, r.PromotedBy = labRev(rev), "main", "tar", labUserOf(ctx, q, by)
	r.Artifact.SHA256 = "sha256:" + r.Artifact.SHA256
	if prev != "" {
		r.PreviousRelease = &prev
	}
	return r, nil
}

// promoteLabCandidate makes a validated candidate the channel's next version and records
// its release with a source archive. Repository administrators only; the channel version,
// the policy and the validation must all still match.
func (s *Server) promoteLabCandidate(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permAdmin)
	if err != nil {
		return err
	}
	var in struct {
		ExpectedChannelVersion *int64 `json:"expectedChannelVersion"`
	}
	if err := labDecode(w, r, 4<<10, &in); err != nil {
		return err
	}
	if in.ExpectedChannelVersion == nil {
		return errReason(400, "invalid_input", nil, "expectedChannelVersion is required")
	}
	ctx := r.Context()
	cr, err := loadLabCand(ctx, s.DB, c.lab.ID, r.PathValue("cand"))
	if err != nil {
		return err
	}
	if cr.ReleaseID != "" {
		rel, err := labReleaseView(ctx, s.DB, c.lab.ID, cr.ReleaseID)
		if err != nil {
			return err
		}
		return ok(w, rel) // already promoted: a retry gets the same release
	}
	if err := labPromotable(c.lab, cr, *in.ExpectedChannelVersion); err != nil {
		return err
	}
	// The artifact is built from the candidate's verified content before anything is
	// recorded; an unreferenced archive is all a failure leaves behind.
	rev, err := loadLabRev(ctx, s.DB, c.lab.ID, cr.RevisionID, true)
	if err != nil {
		return err
	}
	if rev.ManifestHash != cr.ManifestHash {
		return fmt.Errorf("candidate %s: %w: manifest", cr.ID, continuous.ErrIntegrity)
	}
	archive, err := continuous.Tar(rev.Manifest, labRead(c))
	if err != nil {
		return err
	}
	digest, err := c.objs.Put(c.repo.TenantID, c.repo.ID, archive)
	if err != nil {
		return fmt.Errorf("storing release artifact: %w", err)
	}
	if ctx, err = s.reverifyWriter(ctx); err != nil {
		return err
	}
	var out labRelease
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permAdmin)
		if err != nil {
			return err
		}
		cur, err := loadLabCand(ctx, tx, l.ID, cr.ID)
		if err != nil {
			return err
		}
		if cur.ReleaseID != "" {
			out, err = labReleaseView(ctx, tx, l.ID, cur.ReleaseID)
			return err
		}
		if err := labPromotable(l, cur, *in.ExpectedChannelVersion); err != nil {
			return err
		}
		pol, err := labPolicyAt(ctx, tx, l.ID, l.PolicyVersion)
		if err != nil {
			return err
		}
		v, err := latestLabValidation(ctx, tx, cur.ID)
		switch {
		case err != nil:
			return err
		case v == nil:
			return errReason(409, "not_validated", nil, "validate the candidate first")
		case v.Status != "passed":
			return errReason(409, "validation_failed", map[string]any{"validation": v.ID}, "the latest validation of %s is %s", cur.ID, v.Status)
		case v.ManifestHash != cur.ManifestHash || v.Policy.Hash != cur.PolicyHash || v.Policy.Hash != pol.Hash || v.Policy.Version != pol.Version ||
			v.Receipt != labReceipt(cur.ID, cur.ManifestHash, pol.Hash, v.Results):
			return errReason(409, "not_validated", nil, "the latest validation doesn't match this candidate's content and the current policy")
		}
		id, now := newLabID("rel_"), labNow()
		var number int64
		var prev string
		tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(number),0)+1 FROM lab_releases WHERE lab_id=?`, l.ID).Scan(&number)
		tx.QueryRowContext(ctx, `SELECT id FROM lab_releases WHERE lab_id=? ORDER BY number DESC LIMIT 1`, l.ID).Scan(&prev)
		next := l.ChannelVersion + 1
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_releases(id, lab_id, number, candidate_id, revision_id, channel_version, manifest_hash, validation_id, policy_version, policy_hash,
			artifact_sha256, artifact_size, previous_release, promoted_by, promoted_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, l.ID, number, cur.ID, cur.RevisionID, next, cur.ManifestHash, v.ID, pol.Version, pol.Hash, digest, len(archive), prev, c.uid, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE lab_labs SET channel_version=?, channel_revision=?, channel_updated_at=? WHERE id=? AND channel_version=?`,
			next, cur.RevisionID, now, l.ID, l.ChannelVersion)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errReason(409, "stale_channel", nil, "the channel moved")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_channel_history(lab_id, version, revision_id, release_id, at) VALUES(?,?,?,?,?)`, l.ID, next, cur.RevisionID, id, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE lab_candidates SET release_id=? WHERE id=? AND release_id=''`, id, cur.ID); err != nil {
			return err
		}
		if err := labEvent(ctx, tx, l.ID, "release.promoted", 0, c.uid, map[string]any{"candidate": cur.ID, "release": id, "revision": cur.RevisionID}); err != nil {
			return err
		}
		s.auditTx(ctx, tx, "lab.promoted", fmt.Sprintf("repo:%d", c.repo.ID), map[string]any{"release": id, "candidate": cur.ID, "channelVersion": next, "manifest": cur.ManifestHash})
		out, err = labReleaseView(ctx, tx, l.ID, id)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, out)
}

// labPromotable checks the channel and policy the candidate was built against are current.
func labPromotable(l labRow, cr labCandRow, expected int64) error {
	want := labCheckpoints
	if cr.IntegrationRevision != "" {
		want = labIntegration
	}
	if err := requireWorkflow(l, want); err != nil {
		return err
	}
	switch {
	case cr.BaseVersion != expected || expected != l.ChannelVersion:
		return errReason(409, "stale_channel", map[string]any{"channelVersion": l.ChannelVersion, "candidateBase": cr.BaseVersion},
			"the channel is at version %d; this candidate was built on version %d", l.ChannelVersion, cr.BaseVersion)
	case l.PolicyVersion == 0 || cr.PolicyVersion == 0:
		return errReason(409, "policy_missing", nil, "promotion needs a policy with at least one rule")
	case cr.PolicyVersion != l.PolicyVersion:
		return errReason(409, "policy_stale", map[string]any{"policyVersion": l.PolicyVersion}, "the policy changed to version %d; create and validate a new candidate", l.PolicyVersion)
	}
	return nil
}

func (s *Server) listLabReleases(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM lab_releases WHERE lab_id=? ORDER BY number DESC LIMIT ?`, c.lab.ID, labListLimit)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := []labRelease{}
	for _, id := range ids {
		rel, err := labReleaseView(ctx, s.DB, c.lab.ID, id)
		if err != nil {
			return err
		}
		out = append(out, rel)
	}
	return ok(w, map[string]any{"releases": out})
}

func (s *Server) getLabRelease(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	rel, err := labReleaseView(r.Context(), s.DB, c.lab.ID, r.PathValue("rel"))
	if err != nil {
		return err
	}
	return ok(w, rel)
}

func (s *Server) getLabArtifact(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	rel, err := labReleaseView(r.Context(), s.DB, c.lab.ID, r.PathValue("rel"))
	if err != nil {
		return err
	}
	b, err := c.objs.Get(c.repo.TenantID, c.repo.ID, strings.TrimPrefix(rel.Artifact.SHA256, "sha256:"))
	if err != nil {
		return err
	}
	labAttachment(w, "application/x-tar", fmt.Sprintf("%s-release-%d.tar", c.repo.Name, rel.Number))
	w.Header().Set("X-Unbottle-Artifact-SHA256", rel.Artifact.SHA256)
	_, err = w.Write(b)
	return err
}

// getLabGitBundle exports a release as a Git bundle with one root commit (see
// continuous.GitBundle); the repository's own Git data is never touched.
func (s *Server) getLabGitBundle(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rel, err := labReleaseView(ctx, s.DB, c.lab.ID, r.PathValue("rel"))
	if err != nil {
		return err
	}
	rev, err := loadLabRev(ctx, s.DB, c.lab.ID, rel.Revision.ID, true)
	if err != nil {
		return err
	}
	when, err := time.Parse("2006-01-02T15:04:05.000Z", rel.PromotedAt)
	if err != nil {
		return err
	}
	ref := fmt.Sprintf("refs/heads/lab-release-%d", rel.Number)
	msg := fmt.Sprintf("Unbottle Lab release %d\n\nRelease: %s\nCandidate: %s\nManifest: %s\nPolicy: version %d (%s)\n",
		rel.Number, rel.ID, rel.Candidate, rel.ManifestHash, rel.Policy.Version, rel.Policy.Hash)
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	b, commit, err := continuous.GitBundle(cctx, c.objs.Scratch(), rev.Manifest, labRead(c), continuous.BundleMeta{Ref: ref, Message: msg, When: when})
	if err != nil {
		return err
	}
	labAttachment(w, "application/octet-stream", fmt.Sprintf("%s-release-%d.bundle", c.repo.Name, rel.Number))
	w.Header().Set("X-Unbottle-Git-Commit", commit)
	w.Header().Set("X-Unbottle-Git-Ref", ref)
	_, err = w.Write(b)
	return err
}
