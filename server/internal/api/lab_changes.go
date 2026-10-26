package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
)

type labChangeRow struct {
	ID, Title, Description string
	LabID, Owner           int64
	BaseKind               string
	BaseVersion            int64
	BaseRevision           string
	Head, HeadSavedAt      string
	CreatedAt              string
}

func loadLabChange(ctx context.Context, q execer, lab int64, id string) (labChangeRow, error) {
	var c labChangeRow
	err := q.QueryRowContext(ctx, `SELECT id, lab_id, owner_id, title, description, base_kind, base_version, base_revision, head, head_saved_at, created_at
		FROM lab_changes WHERE id=? AND lab_id=?`, id, lab).
		Scan(&c.ID, &c.LabID, &c.Owner, &c.Title, &c.Description, &c.BaseKind, &c.BaseVersion, &c.BaseRevision, &c.Head, &c.HeadSavedAt, &c.CreatedAt)
	return c, err
}

type labShareOut struct {
	Revision    RevisionID `json:"revision"`
	SharedAt    string     `json:"sharedAt"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
}

type labChangeOut struct {
	ID           string        `json:"id"`
	Owner        labUser       `json:"owner"`
	IsOwner      bool          `json:"isOwner"`
	Title        string        `json:"title"`
	Description  string        `json:"description"`
	CreatedAt    string        `json:"createdAt"`
	Base         labBase       `json:"base"`
	Head         *RevisionID   `json:"head,omitempty"`
	HeadSavedAt  string        `json:"headSavedAt,omitempty"`
	Revisions    []labRevOut   `json:"revisions"`
	Shared       []labShareOut `json:"shared"`
	Dependencies *[]labDepOut  `json:"dependencies,omitempty"`
}

func labShares(ctx context.Context, q execer, change string) ([]labShareOut, error) {
	rows, err := q.QueryContext(ctx, `SELECT revision_id, shared_at, title, description FROM lab_shares WHERE change_id=? ORDER BY shared_at DESC, rowid DESC`, change)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []labShareOut{}
	for rows.Next() {
		var s labShareOut
		var rev string
		if err := rows.Scan(&rev, &s.SharedAt, &s.Title, &s.Description); err != nil {
			return nil, err
		}
		s.Revision = labRev(rev)
		out = append(out, s)
	}
	return out, rows.Err()
}

// labChangeView describes a change for the caller: the owner sees everything; anyone else
// sees only shared revisions and the shared title, and nothing at all (404) before a share.
func labChangeView(ctx context.Context, q execer, c labCtx, ch labChangeRow) (labChangeOut, error) {
	owner := c.uid != 0 && ch.Owner == c.uid
	shares, err := labShares(ctx, q, ch.ID)
	if err != nil {
		return labChangeOut{}, err
	}
	if !owner && len(shares) == 0 {
		return labChangeOut{}, errLabNotFound("change", ch.ID)
	}
	out := labChangeOut{ID: ch.ID, Owner: labUserOf(ctx, q, ch.Owner), IsOwner: owner, Title: ch.Title, Description: ch.Description,
		CreatedAt: ch.CreatedAt, Base: mkLabBase(ch.BaseKind, ch.BaseVersion, ch.BaseRevision), Shared: shares}
	query := `SELECT r.id FROM lab_revisions r WHERE r.change_id=? ORDER BY r.created_at DESC, r.rowid DESC LIMIT ?`
	if owner {
		h := labRev(ch.Head)
		out.Head, out.HeadSavedAt = &h, ch.HeadSavedAt
		head, err := loadLabRev(ctx, q, ch.LabID, ch.Head, false)
		if err != nil {
			return out, err
		}
		d := depsOut(head.Deps)
		out.Dependencies = &d
	} else {
		out.Title, out.Description = shares[0].Title, shares[0].Description
		// The change's current base can have moved by a private rebase: others see the
		// base of the latest shared revision.
		latest, err := loadLabRev(ctx, q, ch.LabID, shares[0].Revision.ID, false)
		if err != nil {
			return out, err
		}
		out.Base = mkLabBase(latest.BaseKind, latest.BaseVersion, latest.BaseRevision)
		query = `SELECT r.id FROM lab_revisions r JOIN lab_shares s ON s.revision_id=r.id WHERE r.change_id=? ORDER BY r.created_at DESC, r.rowid DESC LIMIT ?`
	}
	rows, err := q.QueryContext(ctx, query, ch.ID, labListLimit)
	if err != nil {
		return out, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return out, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out.Revisions = []labRevOut{}
	for _, id := range ids {
		r, err := loadLabRev(ctx, q, ch.LabID, id, false)
		if err != nil {
			return out, err
		}
		out.Revisions = append(out.Revisions, labRevView(ctx, q, c, r, false))
	}
	return out, nil
}

// visibleLabChange loads a change the caller may see (owner, or shared at least once).
func (s *Server) visibleLabChange(ctx context.Context, q execer, c labCtx, id string) (labChangeRow, labChangeOut, error) {
	if !strings.HasPrefix(id, "chg_") || len(id) > 64 {
		return labChangeRow{}, labChangeOut{}, errLabNotFound("change", id)
	}
	ch, err := loadLabChange(ctx, q, c.lab.ID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ch, labChangeOut{}, errLabNotFound("change", id)
	}
	if err != nil {
		return ch, labChangeOut{}, err
	}
	v, err := labChangeView(ctx, q, c, ch)
	return ch, v, err
}

// ownLabChange loads a change for its owner's edits; anyone else gets 404.
func ownLabChange(ctx context.Context, q execer, c labCtx, id string) (labChangeRow, error) {
	ch, err := loadLabChange(ctx, q, c.lab.ID, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (c.uid == 0 || ch.Owner != c.uid) {
		return ch, errLabNotFound("change", id)
	}
	return ch, err
}

func (s *Server) listLabChanges(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM lab_changes ch WHERE lab_id=? AND (owner_id=? OR EXISTS (SELECT 1 FROM lab_shares s WHERE s.change_id=ch.id))
		ORDER BY created_at DESC, rowid DESC LIMIT ?`, c.lab.ID, c.uid, labListLimit)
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
	out := []labChangeOut{}
	for _, id := range ids {
		ch, err := loadLabChange(ctx, s.DB, c.lab.ID, id)
		if err != nil {
			return err
		}
		v, err := labChangeView(ctx, s.DB, c, ch)
		if err != nil {
			return err
		}
		out = append(out, v)
	}
	return ok(w, map[string]any{"changes": out})
}

func (s *Server) getLabChange(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	_, v, err := s.visibleLabChange(r.Context(), s.DB, c, r.PathValue("change"))
	if err != nil {
		return err
	}
	return ok(w, v)
}

func checkTitle(title, desc string) error {
	switch {
	case strings.TrimSpace(title) == "" || len(title) > labMaxTitle:
		return errReason(400, "invalid_input", nil, "title is required (at most %d bytes)", labMaxTitle)
	case len(desc) > labMaxDescription:
		return errReason(400, "invalid_input", nil, "description is at most %d bytes", labMaxDescription)
	}
	return nil
}

// createLabChange starts a logical change on the current channel revision with a private
// workspace head holding the base's content.
func (s *Server) createLabChange(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		Title                  string `json:"title"`
		Description            string `json:"description"`
		BaseChannelVersion     *int64 `json:"baseChannelVersion"`
		BaseIntegrationVersion *int64 `json:"baseIntegrationVersion"`
	}
	if err := labDecode(w, r, 64<<10, &in); err != nil {
		return err
	}
	if err := checkTitle(in.Title, in.Description); err != nil {
		return err
	}
	if in.BaseChannelVersion != nil && in.BaseIntegrationVersion != nil {
		return errReason(400, "invalid_input", nil, "give baseChannelVersion or baseIntegrationVersion, not both")
	}
	ctx, err := s.reverifyWriter(r.Context())
	if err != nil {
		return err
	}
	var out labChangeOut
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permWrite)
		if err != nil {
			return err
		}
		if in.BaseChannelVersion != nil && *in.BaseChannelVersion != l.ChannelVersion {
			return errReason(409, "stale_channel", map[string]any{"channelVersion": l.ChannelVersion}, "the channel is at version %d", l.ChannelVersion)
		}
		baseKind, baseVersion, baseRev := "channel", l.ChannelVersion, l.ChannelRevision
		if in.BaseIntegrationVersion != nil {
			if err := requireWorkflow(l, labIntegration); err != nil {
				return err
			}
		}
		if in.BaseIntegrationVersion == nil && in.BaseChannelVersion == nil && l.Workflow == labIntegration {
			// Integration labs start new work from the development head by default.
			v := l.IntegrationVersion
			in.BaseIntegrationVersion = &v
		}
		if in.BaseIntegrationVersion != nil {
			baseKind, baseVersion = "integration", *in.BaseIntegrationVersion
			if baseRev, err = labIntegrationAt(ctx, tx, l, baseVersion); err != nil {
				return err
			}
		}
		base, err := loadLabRev(ctx, tx, l.ID, baseRev, true)
		if err != nil {
			return err
		}
		now, id, head := labNow(), newLabID("chg_"), newLabID("lrev_")
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_changes(id, lab_id, owner_id, title, description, base_kind, base_version, base_revision, head, head_saved_at, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			id, l.ID, c.uid, in.Title, in.Description, baseKind, baseVersion, baseRev, head, now, now); err != nil {
			return err
		}
		if err := insertLabRev(ctx, tx, labRevRow{ID: head, LabID: l.ID, Kind: "workspace", ChangeID: id, Parents: []string{base.ID},
			BaseKind: baseKind, BaseVersion: baseVersion, BaseRevision: baseRev, Manifest: base.Manifest, ManifestHash: base.ManifestHash,
			Message: "Workspace created", CreatedBy: c.uid, CreatedAt: now}); err != nil {
			return err
		}
		if err := labEvent(ctx, tx, l.ID, "change.created", c.uid, c.uid, map[string]any{"change": id, "revision": head}); err != nil {
			return err
		}
		ch, err := loadLabChange(ctx, tx, l.ID, id)
		if err != nil {
			return err
		}
		out, err = labChangeView(ctx, tx, c, ch)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, out)
}

func (s *Server) patchLabChange(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		Title       *string `json:"title"`
		Description *string `json:"description"`
	}
	if err := labDecode(w, r, 64<<10, &in); err != nil {
		return err
	}
	id := r.PathValue("change")
	if _, err := ownLabChange(r.Context(), s.DB, c, id); err != nil {
		return err
	}
	ctx, err := s.reverifyWriter(r.Context())
	if err != nil {
		return err
	}
	var out labChangeOut
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permWrite)
		if err != nil {
			return err
		}
		ch, err := ownLabChange(ctx, tx, c, id)
		if err != nil {
			return err
		}
		if in.Title != nil {
			ch.Title = *in.Title
		}
		if in.Description != nil {
			ch.Description = *in.Description
		}
		if err := checkTitle(ch.Title, ch.Description); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE lab_changes SET title=?, description=? WHERE id=?`, ch.Title, ch.Description, ch.ID); err != nil {
			return err
		}
		if err := labEvent(ctx, tx, l.ID, "change.updated", c.uid, c.uid, map[string]any{"change": ch.ID}); err != nil {
			return err
		}
		out, err = labChangeView(ctx, tx, c, ch)
		return err
	})
	if err != nil {
		return err
	}
	return ok(w, out)
}

// --- saving ---

type labOp struct {
	Op            string  `json:"op"`
	Path          string  `json:"path"`
	Mode          string  `json:"mode,omitempty"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 *string `json:"contentBase64,omitempty"`
}

type labSaveIn struct {
	ExpectedHead   string  `json:"expectedHead"`
	IdempotencyKey string  `json:"idempotencyKey"`
	Message        string  `json:"message"`
	Operations     []labOp `json:"operations"`
}

type labSaveOut struct {
	Revision labRevOut    `json:"revision"`
	Change   labChangeOut `json:"change"`
	Replayed bool         `json:"replayed"`
}

// labManifestErr turns an engine path/limit error into its API reason.
func labManifestErr(err error) error {
	var pe *continuous.PathError
	if !errors.As(err, &pe) {
		return err
	}
	extra := map[string]any{}
	if len(pe.Paths) > 0 {
		extra["paths"] = pe.Paths
	}
	switch {
	case errors.Is(err, continuous.ErrMode):
		return errReason(400, "unsupported_mode", extra, "%s", pe.Msg)
	case errors.Is(err, continuous.ErrCollision):
		return errReason(400, "path_collision", extra, "%s", pe.Msg)
	case errors.Is(err, continuous.ErrLimit):
		return errReason(413, "too_large", extra, "%s", pe.Msg)
	}
	return errReason(400, "invalid_path", extra, "%s", pe.Msg)
}

// applyLabOps applies a save's operations to base, returning the new manifest and the
// content of every put.
func applyLabOps(base continuous.Manifest, ops []labOp) (continuous.Manifest, [][]byte, error) {
	if len(ops) == 0 || len(ops) > continuous.MaxOperations {
		return nil, nil, errReason(400, "invalid_input", nil, "a save needs 1 to %d operations", continuous.MaxOperations)
	}
	files := base.Map()
	seen := map[string]bool{}
	var blobs [][]byte
	for i, op := range ops {
		if err := continuous.CheckPath(op.Path); err != nil {
			return nil, nil, labManifestErr(err)
		}
		if seen[op.Path] {
			return nil, nil, errReason(400, "invalid_input", nil, "%s appears in more than one operation", op.Path)
		}
		seen[op.Path] = true
		switch op.Op {
		case "put":
			mode := op.Mode
			if mode == "" {
				mode = continuous.ModeFile
			}
			if err := continuous.CheckMode(mode); err != nil {
				return nil, nil, labManifestErr(err)
			}
			var b []byte
			switch {
			case op.Content != nil && op.ContentBase64 == nil:
				b = []byte(*op.Content)
			case op.ContentBase64 != nil && op.Content == nil:
				var err error
				if b, err = base64.StdEncoding.DecodeString(*op.ContentBase64); err != nil {
					return nil, nil, errReason(400, "invalid_input", nil, "operation %d: contentBase64 is not valid base64", i+1)
				}
			default:
				return nil, nil, errReason(400, "invalid_input", nil, "operation %d: give exactly one of content or contentBase64", i+1)
			}
			if len(b) > continuous.MaxFileBytes {
				return nil, nil, errReason(413, "too_large", map[string]any{"paths": []string{op.Path}}, "%s is larger than %d bytes", op.Path, continuous.MaxFileBytes)
			}
			files[op.Path] = continuous.Entry{Path: op.Path, Mode: mode, Size: int64(len(b)), SHA256: continuous.Digest(b)}
			blobs = append(blobs, b)
		case "delete":
			if op.Mode != "" || op.Content != nil || op.ContentBase64 != nil {
				return nil, nil, errReason(400, "invalid_input", nil, "operation %d: delete takes only a path", i+1)
			}
			if _, ok := files[op.Path]; !ok {
				return nil, nil, errReason(400, "invalid_input", nil, "%s doesn't exist in the expected head", op.Path)
			}
			delete(files, op.Path)
		default:
			return nil, nil, errReason(400, "invalid_input", nil, "operation %d: op must be put or delete", i+1)
		}
	}
	m := make(continuous.Manifest, 0, len(files))
	for _, e := range files {
		m = append(m, e)
	}
	m, err := continuous.Normalize(m)
	if err != nil {
		return nil, nil, labManifestErr(err)
	}
	return m, blobs, nil
}

// labCommitRevision records a new head revision of an owner's change, under the
// expected-head check, in a durable transaction: the shared tail of saves and adopts.
// replay answers a lost-response retry found inside the transaction.
type labNewRev struct {
	kind, message, expected, key, hash string
	parents                            []string
	deps                               []labDep
	manifest                           continuous.Manifest
	event                              string
	// rebaseTo, when set, is the new base (an integration snapshot) for the revision and
	// the change.
	rebaseTo *labBaseRow
}

type labBaseRow struct {
	kind     string
	version  int64
	revision string
}

func (s *Server) labCommitRevision(ctx context.Context, w http.ResponseWriter, c labCtx, changeID string, nr labNewRev) error {
	var out labSaveOut
	var replay *labReplay
	err := s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permWrite)
		if err != nil {
			return err
		}
		ch, err := ownLabChange(ctx, tx, c, changeID)
		if err != nil {
			return err
		}
		if replay, err = labIdempotent(ctx, tx, l.ID, c.uid, nr.key, nr.hash); err != nil || replay != nil {
			return err
		}
		if ch.Head != nr.expected {
			return errReason(409, "stale_head", map[string]any{"currentHead": labRev(ch.Head)}, "the workspace head moved; expected %s, now %s", nr.expected, ch.Head)
		}
		now, id := labNow(), newLabID("lrev_")
		base := labBaseRow{ch.BaseKind, ch.BaseVersion, ch.BaseRevision}
		if nr.rebaseTo != nil {
			// The target must still be the integration head.
			if l.IntegrationVersion != nr.rebaseTo.version {
				return errReason(409, "stale_integration", map[string]any{"integrationVersion": l.IntegrationVersion}, "the integration head is at version %d", l.IntegrationVersion)
			}
			base = *nr.rebaseTo
			if _, err := tx.ExecContext(ctx, `UPDATE lab_changes SET base_kind=?, base_version=?, base_revision=? WHERE id=?`, base.kind, base.version, base.revision, ch.ID); err != nil {
				return err
			}
		}
		row := labRevRow{ID: id, LabID: l.ID, Kind: nr.kind, ChangeID: ch.ID, Parents: nr.parents, BaseKind: base.kind, BaseVersion: base.version, BaseRevision: base.revision,
			Deps: nr.deps, Manifest: nr.manifest, ManifestHash: nr.manifest.Hash(), Message: nr.message, CreatedBy: c.uid, CreatedAt: now}
		if err := insertLabRev(ctx, tx, row); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE lab_changes SET head=?, head_saved_at=? WHERE id=? AND head=?`, id, now, ch.ID, nr.expected)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errReason(409, "stale_head", nil, "the workspace head moved")
		}
		ev := map[string]any{"change": ch.ID, "revision": id}
		if err := labEvent(ctx, tx, l.ID, nr.event, c.uid, c.uid, ev); err != nil {
			return err
		}
		if ch, err = loadLabChange(ctx, tx, l.ID, ch.ID); err != nil {
			return err
		}
		saved, err := loadLabRev(ctx, tx, l.ID, id, false)
		if err != nil {
			return err
		}
		out.Revision = labRevView(ctx, tx, c, saved, true)
		if out.Change, err = labChangeView(ctx, tx, c, ch); err != nil {
			return err
		}
		if err := labRemember(ctx, tx, l.ID, c.uid, nr.key, nr.hash, http.StatusCreated, out); err != nil {
			return err
		}
		return s.labStage(ctx, "before-commit")
	})
	if err != nil {
		return err
	}
	if replay != nil {
		return writeReplay(w, replay)
	}
	return writeJSON(w, http.StatusCreated, out)
}

// saveLabChange applies atomic multi-file operations to the owner's workspace head.
func (s *Server) saveLabChange(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in labSaveIn
	if err := labDecode(w, r, labMaxRequestBytes, &in); err != nil {
		return err
	}
	if !validIdemKey(in.IdempotencyKey) {
		return errReason(400, "invalid_input", nil, "idempotencyKey is required: 1-%d of A-Z a-z 0-9 . _ : -", labMaxIdempotencyKB)
	}
	if len(in.Message) > labMaxMessage {
		return errReason(400, "invalid_input", nil, "message is at most %d bytes", labMaxMessage)
	}
	ctx := r.Context()
	changeID := r.PathValue("change")
	ch, err := ownLabChange(ctx, s.DB, c, changeID)
	if err != nil {
		return err
	}
	hash := labRequestHash("save", ch.ID, in)
	if rp, err := labIdempotent(ctx, s.DB, c.lab.ID, c.uid, in.IdempotencyKey, hash); err != nil || rp != nil {
		if err != nil {
			return err
		}
		return writeReplay(w, rp)
	}
	if ch.Head != in.ExpectedHead {
		return errReason(409, "stale_head", map[string]any{"currentHead": labRev(ch.Head)}, "the workspace head moved; expected %s, now %s", in.ExpectedHead, ch.Head)
	}
	head, err := loadLabRev(ctx, s.DB, c.lab.ID, ch.Head, true)
	if err != nil {
		return err
	}
	m, blobs, err := applyLabOps(head.Manifest, in.Operations)
	if err != nil {
		return err
	}
	if _, err := c.objs.PutAll(c.repo.TenantID, c.repo.ID, blobs); err != nil {
		return fmt.Errorf("storing lab objects: %w", err)
	}
	if err := s.labStage(ctx, "objects-stored"); err != nil {
		return err
	}
	// The upload may have taken a while: authenticate the same credential again.
	ctx, err = s.reverifyWriter(ctx)
	if err != nil {
		return err
	}
	return s.labCommitRevision(ctx, w, c, ch.ID, labNewRev{kind: "save", message: in.Message, expected: in.ExpectedHead, key: in.IdempotencyKey, hash: hash,
		parents: []string{head.ID}, deps: head.Deps, manifest: m, event: "change.saved"})
}

// shareLabChange shares one exact revision of the owner's change, with the change's title
// and description as they are now.
func (s *Server) shareLabChange(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		Revision string `json:"revision"`
	}
	if err := labDecode(w, r, 4<<10, &in); err != nil {
		return err
	}
	id := r.PathValue("change")
	if _, err := ownLabChange(r.Context(), s.DB, c, id); err != nil {
		return err
	}
	ctx, err := s.reverifyWriter(r.Context())
	if err != nil {
		return err
	}
	var out labShareOut
	status := http.StatusCreated
	err = s.labTx(ctx, func(tx *sql.Tx) error {
		l, err := s.labWriter(ctx, tx, c, permWrite)
		if err != nil {
			return err
		}
		ch, err := ownLabChange(ctx, tx, c, id)
		if err != nil {
			return err
		}
		rev, err := loadLabRev(ctx, tx, l.ID, in.Revision, false)
		if errors.Is(err, sql.ErrNoRows) || err == nil && rev.ChangeID != ch.ID {
			return errLabNotFound("revision", in.Revision)
		}
		if err != nil {
			return err
		}
		if rev.SharedAt != "" {
			status = http.StatusOK
			return tx.QueryRowContext(ctx, `SELECT shared_at, title, description FROM lab_shares WHERE revision_id=?`, rev.ID).Scan(&out.SharedAt, &out.Title, &out.Description)
		}
		now := labNow()
		if _, err := tx.ExecContext(ctx, `INSERT INTO lab_shares(revision_id, lab_id, change_id, title, description, shared_by, shared_at) VALUES(?,?,?,?,?,?,?)`,
			rev.ID, l.ID, ch.ID, ch.Title, ch.Description, c.uid, now); err != nil {
			return err
		}
		out.SharedAt, out.Title, out.Description = now, ch.Title, ch.Description
		return labEvent(ctx, tx, l.ID, "change.shared", 0, c.uid, map[string]any{"change": ch.ID, "revision": rev.ID})
	})
	if err != nil {
		return err
	}
	out.Revision = labRev(in.Revision)
	return writeJSON(w, status, out)
}

// mergeDeps adds to into the pinned dependencies; two different revisions of the same
// change can't both be dependencies. upgrade names the change whose pin the caller is
// replacing explicitly (the one being adopted).
func mergeDeps(into []labDep, add []labDep, upgrade string) ([]labDep, error) {
	byChange := map[string]string{}
	var out []labDep
	for _, d := range into {
		if d.Change == upgrade {
			continue
		}
		byChange[d.Change] = d.Revision
		out = append(out, d)
	}
	for _, d := range add {
		if have, ok := byChange[d.Change]; ok {
			if have != d.Revision {
				return nil, errReason(409, "dependency_mismatch", map[string]any{"dependency": labDepOut{d.Change, labRev(d.Revision)}, "pinned": labDepOut{d.Change, labRev(have)}},
					"change %s is already pinned at %s, not %s", d.Change, have, d.Revision)
			}
			continue
		}
		byChange[d.Change] = d.Revision
		out = append(out, d)
	}
	return out, nil
}

func labConflict(cs []continuous.Conflict) error {
	if cs == nil {
		cs = []continuous.Conflict{}
	}
	return errReason(409, "conflict", map[string]any{"conflicts": cs}, "%d path(s) conflict", len(cs))
}

// composeErr reports a composition that isn't a valid snapshot as a conflict.
func composeErr(err error) error {
	var pe *continuous.PathError
	if errors.As(err, &pe) && errors.Is(err, continuous.ErrCollision) {
		var cs []continuous.Conflict
		for _, p := range pe.Paths {
			cs = append(cs, continuous.Conflict{Path: p, Kind: "path_collision"})
		}
		return labConflict(cs)
	}
	return labManifestErr(err)
}

// adoptLabRevision composes another change's shared revision into the owner's workspace,
// three-way from that change's immutable base, and pins it as a dependency.
func (s *Server) adoptLabRevision(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		Revision       string `json:"revision"`
		ExpectedHead   string `json:"expectedHead"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := labDecode(w, r, 4<<10, &in); err != nil {
		return err
	}
	if !validIdemKey(in.IdempotencyKey) {
		return errReason(400, "invalid_input", nil, "idempotencyKey is required: 1-%d of A-Z a-z 0-9 . _ : -", labMaxIdempotencyKB)
	}
	ctx := r.Context()
	ch, err := ownLabChange(ctx, s.DB, c, r.PathValue("change"))
	if err != nil {
		return err
	}
	hash := labRequestHash("adopt", ch.ID, in)
	if rp, err := labIdempotent(ctx, s.DB, c.lab.ID, c.uid, in.IdempotencyKey, hash); err != nil || rp != nil {
		if err != nil {
			return err
		}
		return writeReplay(w, rp)
	}
	theirs, err := visibleLabRev(ctx, s.DB, c, in.Revision, true)
	if err != nil {
		return err
	}
	switch {
	case theirs.ChangeID == "":
		return errReason(400, "invalid_input", nil, "only a change's shared revision can be adopted")
	case theirs.ChangeID == ch.ID:
		return errReason(400, "own_change", nil, "%s is a revision of this change", theirs.ID)
	case theirs.SharedAt == "":
		return errReason(400, "invalid_input", nil, "only shared revisions can be adopted; share %s first", theirs.ID)
	}
	if ch.Head != in.ExpectedHead {
		return errReason(409, "stale_head", map[string]any{"currentHead": labRev(ch.Head)}, "the workspace head moved; expected %s, now %s", in.ExpectedHead, ch.Head)
	}
	head, err := loadLabRev(ctx, s.DB, c.lab.ID, ch.Head, true)
	if err != nil {
		return err
	}
	base, err := loadLabRev(ctx, s.DB, c.lab.ID, theirs.BaseRevision, true)
	if err != nil {
		return err
	}
	comp := continuous.NewComposer(head.Manifest, "")
	if cs := comp.Apply(base.Manifest, theirs.Manifest, theirs.ID); cs != nil {
		return labConflict(cs)
	}
	m, err := comp.Result()
	if err != nil {
		return composeErr(err)
	}
	deps, err := mergeDeps(head.Deps, append(append([]labDep{}, theirs.Deps...), labDep{Change: theirs.ChangeID, Revision: theirs.ID}), theirs.ChangeID)
	if err != nil {
		return err
	}
	if ctx, err = s.reverifyWriter(ctx); err != nil {
		return err
	}
	return s.labCommitRevision(ctx, w, c, ch.ID, labNewRev{kind: "adopt", message: "Adopted " + theirs.ID, expected: in.ExpectedHead, key: in.IdempotencyKey, hash: hash,
		parents: []string{head.ID, theirs.ID}, deps: deps, manifest: m, event: "change.adopted"})
}
