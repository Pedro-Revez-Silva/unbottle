package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
)

// Development integration (API contract v2). Besides the release channel, a lab has an
// integration head that writers advance by integrating exact saved revisions. Acceptance
// order is the order of the serialized integration transactions: the first accepted
// change to a path wins and a later, different change to it from an older base is a
// conflict the proposer resolves (rebase) and integrates again. Integrating isn't
// validation or release, and it never touches the integrated change's workspace head.
//
// A change's revisions are a linear chain (every save moves the head by compare-and-swap),
// so "an earlier revision of the same change" is "created before it". Integrating
// revision R merges R's changes since its baseline onto the current head, three-way per
// path. The baseline is R's latest already-integrated ancestor that has R's base (its
// content is already in the head), or else R's own base. So an agent can integrate a
// checkpoint, keep editing the same file and integrate again without conflicting with
// itself.

type labIntHead struct {
	Version   int64      `json:"version"`
	Revision  RevisionID `json:"revision"`
	UpdatedAt string     `json:"updatedAt"`
}

func labIntHeadOf(l labRow) labIntHead {
	return labIntHead{Version: l.IntegrationVersion, Revision: labRev(l.IntegrationRevision), UpdatedAt: l.IntegrationUpdatedAt}
}

type labIntSource struct {
	Change   string     `json:"change"`
	Revision RevisionID `json:"revision"`
}

type labIntEntry struct {
	Version      int64         `json:"version"`
	Revision     RevisionID    `json:"revision"`
	Source       *labIntSource `json:"source"`
	Author       *labUser      `json:"author"`
	IntegratedBy *labUser      `json:"integratedBy"`
	At           string        `json:"at"`
}

// labIntegrationAt is the snapshot at integration version v of lab.
func labIntegrationAt(ctx context.Context, q execer, l labRow, v int64) (string, error) {
	var rev string
	err := q.QueryRowContext(ctx, `SELECT revision_id FROM lab_integration_history WHERE lab_id=? AND version=?`, l.ID, v).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errReason(404, "not_found", map[string]any{"integrationVersion": l.IntegrationVersion}, "integration version %d doesn't exist", v)
	}
	return rev, err
}

func labIntEntryAt(ctx context.Context, q execer, lab, v int64) (labIntEntry, error) {
	var e labIntEntry
	var rev, src, ch string
	var author, by int64
	err := q.QueryRowContext(ctx, `SELECT version, revision_id, source_revision, change_id, author_id, integrated_by, at FROM lab_integration_history WHERE lab_id=? AND version=?`, lab, v).
		Scan(&e.Version, &rev, &src, &ch, &author, &by, &e.At)
	if err != nil {
		return e, err
	}
	e.Revision = labRev(rev)
	if src != "" {
		e.Source = &labIntSource{Change: ch, Revision: labRev(src)}
		a, b := labUserOf(ctx, q, author), labUserOf(ctx, q, by)
		e.Author, e.IntegratedBy = &a, &b
	}
	return e, nil
}

func (s *Server) getLabIntegration(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	before := c.lab.IntegrationVersion + 1
	if v := r.URL.Query().Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return errReason(400, "invalid_input", nil, "before must be an integration version")
		}
		before = n
	}
	ctx := r.Context()
	history := []labIntEntry{}
	for v := before - 1; v >= 1 && v > before-1-labListLimit; v-- {
		e, err := labIntEntryAt(ctx, s.DB, c.lab.ID, v)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		history = append(history, e)
	}
	return ok(w, map[string]any{"integration": labIntHeadOf(c.lab), "history": history})
}

// labBaseline is the snapshot rev's changes are measured from when it's merged onto the
// integration head: its latest integrated earlier revision with the same base, or its base.
func labBaseline(ctx context.Context, q execer, lab int64, rev labRevRow) (labRevRow, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT r.id FROM lab_revisions r JOIN lab_integration_history h ON h.lab_id=r.lab_id AND h.source_revision=r.id
		WHERE r.lab_id=? AND r.change_id=? AND r.base_revision=? AND r.rowid < (SELECT rowid FROM lab_revisions WHERE id=?)
		ORDER BY r.rowid DESC LIMIT 1`, lab, rev.ChangeID, rev.BaseRevision, rev.ID).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id = rev.BaseRevision
	case err != nil:
		return labRevRow{}, err
	}
	return loadLabRev(ctx, q, lab, id, true)
}

func errIntegrationConflict(version int64, base, current, proposed string, cs []continuous.Conflict, unresolved []string) error {
	if cs == nil {
		cs = []continuous.Conflict{}
	}
	extra := map[string]any{"integrationVersion": version, "base": labRev(base), "current": labRev(current), "proposed": labRev(proposed), "conflicts": cs}
	if unresolved != nil {
		extra["unresolved"] = unresolved
	}
	return errReason(409, "integration_conflict", extra, "%d path(s) changed on the integration head since this revision's base; rebase and resolve them", len(cs))
}

// collisionConflicts lists every path of files that can't coexist with another (case or
// file/directory collision of paths each side added independently), skipping paths
// already reported, as path_collision conflicts.
func collisionConflicts(files map[string]continuous.Entry, already []continuous.Conflict) []continuous.Conflict {
	seen := map[string]bool{}
	for _, c := range already {
		seen[c.Path] = true
	}
	var cs []continuous.Conflict
	for _, p := range continuous.Collisions(files) {
		if !seen[p] {
			cs = append(cs, continuous.Conflict{Path: p, Kind: "path_collision"})
		}
	}
	return cs
}

func isChangeRevision(r labRevRow) bool {
	switch r.Kind {
	case "workspace", "save", "adopt", "rebase":
		return r.ChangeID != ""
	}
	return false
}

// isBusy: SQLite couldn't take the write lock within busy_timeout.
func isBusy(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked"))
}

type labIntegrateOut struct {
	Integration labIntHead  `json:"integration"`
	Entry       labIntEntry `json:"entry"`
	SharedNow   bool        `json:"sharedNow"`
	Replayed    bool        `json:"replayed"`
}

// integrateLabRevision accepts an exact revision into the development head.
func (s *Server) integrateLabRevision(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		Revision       string `json:"revision"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := labDecode(w, r, 4<<10, &in); err != nil {
		return err
	}
	if !validIdemKey(in.IdempotencyKey) {
		return errReason(400, "invalid_input", nil, "idempotencyKey is required: 1-%d of A-Z a-z 0-9 . _ : -", labMaxIdempotencyKB)
	}
	if err := requireWorkflow(c.lab, labIntegration); err != nil {
		return err
	}
	ctx := r.Context()
	hash := labRequestHash("integrate", "", in)
	if rp, err := labIdempotent(ctx, s.DB, c.lab.ID, c.uid, in.IdempotencyKey, hash); err != nil || rp != nil {
		if err != nil {
			return err
		}
		return writeReplay(w, rp)
	}
	// Unshared revisions are visible (and integrable) only by their owner.
	rev, err := visibleLabRev(ctx, s.DB, c, in.Revision, false)
	if err != nil {
		return err
	}
	if !isChangeRevision(rev) {
		return errReason(400, "invalid_input", nil, "only a change's revisions can be integrated")
	}
	if err := s.labStage(ctx, "integrating"); err != nil {
		return err
	}
	if ctx, err = s.reverifyWriter(ctx); err != nil {
		return err
	}
	var out labIntegrateOut
	var replay *labReplay
	// Integrations serialize on the database write lock (immediate transactions); a
	// transaction that couldn't get it in time is retried, never half-applied.
	for attempt := 0; ; attempt++ {
		err = s.labTx(ctx, func(tx *sql.Tx) error {
			out, replay = labIntegrateOut{}, nil
			l, err := s.labWriter(ctx, tx, c, permWrite)
			if err != nil {
				return err
			}
			if err := requireWorkflow(l, labIntegration); err != nil {
				return err
			}
			if replay, err = labIdempotent(ctx, tx, l.ID, c.uid, in.IdempotencyKey, hash); err != nil || replay != nil {
				return err
			}
			rev, err := visibleLabRev(ctx, tx, c, in.Revision, true)
			if err != nil {
				return err
			}
			var done int64
			switch err := tx.QueryRowContext(ctx, `SELECT h.version FROM lab_integration_history h JOIN lab_revisions r ON r.id=h.source_revision
				WHERE h.lab_id=? AND r.change_id=? AND r.rowid >= (SELECT rowid FROM lab_revisions WHERE id=?) ORDER BY h.version DESC LIMIT 1`,
				l.ID, rev.ChangeID, rev.ID).Scan(&done); {
			case err == nil:
				return errReason(409, "already_integrated", map[string]any{"integrationVersion": done},
					"this revision, or a later revision of its change, was integrated at version %d", done)
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			base, err := labBaseline(ctx, tx, l.ID, rev)
			if err != nil {
				return err
			}
			cur, err := loadLabRev(ctx, tx, l.ID, l.IntegrationRevision, true)
			if err != nil {
				return err
			}
			files, conflicts := continuous.Merge3(base.Manifest, cur.Manifest, rev.Manifest)
			if len(conflicts) > 0 {
				return errIntegrationConflict(l.IntegrationVersion, base.ID, cur.ID, rev.ID, conflicts, nil)
			}
			if cs := collisionConflicts(files, nil); len(cs) > 0 {
				return errIntegrationConflict(l.IntegrationVersion, base.ID, cur.ID, rev.ID, cs, nil)
			}
			m, err := continuous.FromMap(files)
			if err != nil {
				return labManifestErr(err)
			}
			ch, err := loadLabChange(ctx, tx, l.ID, rev.ChangeID)
			if err != nil {
				return err
			}
			now := labNow()
			if rev.SharedAt == "" {
				// Only the owner gets here (see visibleLabRev): integrating shares the exact
				// checkpoint, as an explicit share would.
				if _, err := tx.ExecContext(ctx, `INSERT INTO lab_shares(revision_id, lab_id, change_id, title, description, shared_by, shared_at) VALUES(?,?,?,?,?,?,?)`,
					rev.ID, l.ID, ch.ID, ch.Title, ch.Description, c.uid, now); err != nil {
					return err
				}
				if err := labEvent(ctx, tx, l.ID, "change.shared", 0, c.uid, map[string]any{"change": ch.ID, "revision": rev.ID}); err != nil {
					return err
				}
				out.SharedNow = true
			}
			next, snap := l.IntegrationVersion+1, newLabID("lrev_")
			if err := insertLabRev(ctx, tx, labRevRow{ID: snap, LabID: l.ID, Kind: "integration", Parents: []string{cur.ID, rev.ID},
				BaseKind: "integration", BaseVersion: l.IntegrationVersion, BaseRevision: cur.ID, Manifest: m, ManifestHash: m.Hash(),
				Message: fmt.Sprintf("Integrated %s of %s", rev.ID, ch.ID), CreatedBy: c.uid, CreatedAt: now}); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `UPDATE lab_labs SET integration_version=?, integration_revision=?, integration_updated_at=? WHERE id=? AND integration_version=?`,
				next, snap, now, l.ID, l.IntegrationVersion)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return errReason(409, "stale_integration", nil, "the integration head moved")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO lab_integration_history(lab_id, version, revision_id, source_revision, change_id, author_id, integrated_by, at) VALUES(?,?,?,?,?,?,?,?)`,
				l.ID, next, snap, rev.ID, ch.ID, ch.Owner, c.uid, now); err != nil {
				return err
			}
			if err := labEvent(ctx, tx, l.ID, "integration.accepted", 0, c.uid, map[string]any{"change": ch.ID, "revision": snap}); err != nil {
				return err
			}
			out.Integration = labIntHead{Version: next, Revision: labRev(snap), UpdatedAt: now}
			if out.Entry, err = labIntEntryAt(ctx, tx, l.ID, next); err != nil {
				return err
			}
			if err := labRemember(ctx, tx, l.ID, c.uid, in.IdempotencyKey, hash, http.StatusCreated, out); err != nil {
				return err
			}
			return s.labStage(ctx, "before-commit")
		})
		if !isBusy(err) || attempt >= 20 {
			break
		}
		time.Sleep(time.Duration(5+attempt*5) * time.Millisecond)
	}
	if err != nil {
		return err
	}
	if replay != nil {
		return writeReplay(w, replay)
	}
	return writeJSON(w, http.StatusCreated, out)
}

type labResolution struct {
	Path          string  `json:"path"`
	Choice        string  `json:"choice"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 *string `json:"contentBase64,omitempty"`
	Mode          string  `json:"mode,omitempty"`
}

// rebaseLabChange moves the owner's workspace onto the current integration head: paths
// only one side changed merge, conflicting paths need an explicit resolution each. The
// result is a new private revision; development moves only when it's integrated.
func (s *Server) rebaseLabChange(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		ExpectedHead             string          `json:"expectedHead"`
		TargetIntegrationVersion *int64          `json:"targetIntegrationVersion"`
		IdempotencyKey           string          `json:"idempotencyKey"`
		Resolutions              []labResolution `json:"resolutions,omitempty"`
	}
	if err := labDecode(w, r, labMaxRequestBytes, &in); err != nil {
		return err
	}
	switch {
	case !validIdemKey(in.IdempotencyKey):
		return errReason(400, "invalid_input", nil, "idempotencyKey is required: 1-%d of A-Z a-z 0-9 . _ : -", labMaxIdempotencyKB)
	case in.TargetIntegrationVersion == nil:
		return errReason(400, "invalid_input", nil, "targetIntegrationVersion is required")
	case len(in.Resolutions) > continuous.MaxOperations:
		return errReason(400, "invalid_input", nil, "at most %d resolutions", continuous.MaxOperations)
	}
	if err := requireWorkflow(c.lab, labIntegration); err != nil {
		return err
	}
	ctx := r.Context()
	ch, err := ownLabChange(ctx, s.DB, c, r.PathValue("change"))
	if err != nil {
		return err
	}
	hash := labRequestHash("rebase", ch.ID, in)
	if rp, err := labIdempotent(ctx, s.DB, c.lab.ID, c.uid, in.IdempotencyKey, hash); err != nil || rp != nil {
		if err != nil {
			return err
		}
		return writeReplay(w, rp)
	}
	if ch.Head != in.ExpectedHead {
		return errReason(409, "stale_head", map[string]any{"currentHead": labRev(ch.Head)}, "the workspace head moved; expected %s, now %s", in.ExpectedHead, ch.Head)
	}
	target := *in.TargetIntegrationVersion
	if target != c.lab.IntegrationVersion {
		return errReason(409, "stale_integration", map[string]any{"integrationVersion": c.lab.IntegrationVersion}, "the integration head is at version %d", c.lab.IntegrationVersion)
	}
	targetRev, err := labIntegrationAt(ctx, s.DB, c.lab, target)
	if err != nil {
		return err
	}
	head, err := loadLabRev(ctx, s.DB, c.lab.ID, ch.Head, true)
	if err != nil {
		return err
	}
	base, err := labBaseline(ctx, s.DB, c.lab.ID, head)
	if err != nil {
		return err
	}
	cur, err := loadLabRev(ctx, s.DB, c.lab.ID, targetRev, true)
	if err != nil {
		return err
	}
	files, conflicts := continuous.Merge3(base.Manifest, cur.Manifest, head.Manifest)
	// Paths that merged cleanly one by one can still collide with each other (case, or a
	// file and a directory of the same name): they need a resolution too.
	conflicts = append(conflicts, collisionConflicts(files, conflicts)...)
	conflicted := map[string]bool{}
	for _, cf := range conflicts {
		conflicted[cf.Path] = true
	}
	var blobs [][]byte
	resolved := map[string]bool{}
	for i, res := range in.Resolutions {
		if !conflicted[res.Path] {
			return errReason(400, "invalid_input", nil, "resolution %d: %s doesn't conflict", i+1, res.Path)
		}
		if resolved[res.Path] {
			return errReason(400, "invalid_input", nil, "%s is resolved twice", res.Path)
		}
		resolved[res.Path] = true
		hasContent := res.Content != nil || res.ContentBase64 != nil
		if res.Choice != "custom" && (hasContent || res.Mode != "") {
			return errReason(400, "invalid_input", nil, "resolution %d: content and mode apply only to choice custom", i+1)
		}
		switch res.Choice {
		case "current":
			// The integration head's version: absent there means absent here.
			if e, ok := cur.Manifest.Get(res.Path); ok {
				files[res.Path] = e
			} else {
				delete(files, res.Path)
			}
		case "proposed":
			if e, ok := head.Manifest.Get(res.Path); ok {
				files[res.Path] = e
			} else {
				delete(files, res.Path)
			}
		case "delete":
			delete(files, res.Path)
		case "custom":
			mode := res.Mode
			if mode == "" {
				mode = continuous.ModeFile
			}
			if err := continuous.CheckMode(mode); err != nil {
				return labManifestErr(err)
			}
			var b []byte
			switch {
			case res.Content != nil && res.ContentBase64 == nil:
				b = []byte(*res.Content)
			case res.ContentBase64 != nil && res.Content == nil:
				if b, err = base64.StdEncoding.DecodeString(*res.ContentBase64); err != nil {
					return errReason(400, "invalid_input", nil, "resolution %d: contentBase64 is not valid base64", i+1)
				}
			default:
				return errReason(400, "invalid_input", nil, "resolution %d: custom needs exactly one of content or contentBase64", i+1)
			}
			if len(b) > continuous.MaxFileBytes {
				return errReason(413, "too_large", map[string]any{"paths": []string{res.Path}}, "%s is larger than %d bytes", res.Path, continuous.MaxFileBytes)
			}
			files[res.Path] = continuous.Entry{Path: res.Path, Mode: mode, Size: int64(len(b)), SHA256: continuous.Digest(b)}
			blobs = append(blobs, b)
		default:
			return errReason(400, "invalid_input", nil, "resolution %d: choice must be current, proposed, custom or delete", i+1)
		}
	}
	var unresolved []string
	for _, cf := range conflicts {
		if !resolved[cf.Path] {
			unresolved = append(unresolved, cf.Path)
		}
	}
	if len(unresolved) > 0 {
		return errIntegrationConflict(target, base.ID, cur.ID, head.ID, conflicts, unresolved)
	}
	// The chosen resolutions must together give a valid snapshot: one that still collides
	// is refused with the paths to choose differently for, and nothing is saved.
	if cs := collisionConflicts(files, nil); len(cs) > 0 {
		paths := make([]string, len(cs))
		for i, c := range cs {
			paths[i] = c.Path
		}
		return errIntegrationConflict(target, base.ID, cur.ID, head.ID, cs, paths)
	}
	m, err := continuous.FromMap(files)
	if err != nil {
		return labManifestErr(err)
	}
	if _, err := c.objs.PutAll(c.repo.TenantID, c.repo.ID, blobs); err != nil {
		return fmt.Errorf("storing lab objects: %w", err)
	}
	if err := s.labStage(ctx, "objects-stored"); err != nil {
		return err
	}
	if ctx, err = s.reverifyWriter(ctx); err != nil {
		return err
	}
	return s.labCommitRevision(ctx, w, c, ch.ID, labNewRev{kind: "rebase", message: fmt.Sprintf("Rebased onto integration version %d", target),
		expected: in.ExpectedHead, key: in.IdempotencyKey, hash: hash, parents: []string{head.ID, cur.ID}, deps: head.Deps, manifest: m,
		event: "change.rebased", rebaseTo: &labBaseRow{kind: "integration", version: target, revision: cur.ID}})
}
