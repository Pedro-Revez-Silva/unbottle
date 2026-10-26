package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
)

// labDep pins one shared revision of another change.
type labDep struct {
	Change   string `json:"change"`
	Revision string `json:"revision"`
}

type labRevRow struct {
	ID, Kind, ChangeID string
	LabID              int64
	Parents            []string
	BaseKind           string // channel or integration: which head BaseRevision is a snapshot of
	BaseVersion        int64
	BaseRevision       string
	Deps               []labDep
	Manifest           continuous.Manifest
	ManifestHash       string
	FileCount          int
	TotalBytes         int64
	Message            string
	CreatedBy          int64
	CreatedAt          string
	// From joins: the change owner (0 for channel/candidate revisions) and share time.
	Owner    int64
	SharedAt string
}

// public reports kinds every reader of the lab may see: channel states and candidates
// (which contain only shared content).
func (r labRevRow) public() bool {
	return r.Kind == "channel" || r.Kind == "candidate" || r.Kind == "integration"
}

func (r labRevRow) visibleTo(uid int64) bool {
	return r.public() || (uid != 0 && r.Owner == uid) || r.SharedAt != ""
}

func insertLabRev(ctx context.Context, q execer, r labRevRow) error {
	if r.Parents == nil {
		r.Parents = []string{}
	}
	if r.Deps == nil {
		r.Deps = []labDep{}
	}
	if r.Manifest == nil {
		r.Manifest = continuous.Manifest{}
	}
	parents, _ := json.Marshal(r.Parents)
	deps, _ := json.Marshal(r.Deps)
	man, err := json.Marshal(r.Manifest)
	if err != nil {
		return err
	}
	if r.ManifestHash != r.Manifest.Hash() {
		return fmt.Errorf("manifest hash mismatch for %s", r.ID)
	}
	if r.BaseKind == "" {
		r.BaseKind = "channel"
	}
	_, err = q.ExecContext(ctx, `INSERT INTO lab_revisions(id, lab_id, kind, change_id, parents, base_kind, base_version, base_revision, deps, manifest, manifest_hash, file_count, total_bytes, message, created_by, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.LabID, r.Kind, r.ChangeID, string(parents), r.BaseKind, r.BaseVersion, r.BaseRevision, string(deps), string(man), r.ManifestHash,
		len(r.Manifest), r.Manifest.TotalBytes(), r.Message, r.CreatedBy, r.CreatedAt)
	return err
}

// loadLabRev loads a revision of lab by ID, without checking visibility. withManifest
// also parses the stored manifest.
func loadLabRev(ctx context.Context, q execer, lab int64, id string, withManifest bool) (labRevRow, error) {
	var r labRevRow
	var parents, deps, man string
	manCol := `'[]'`
	if withManifest {
		manCol = `r.manifest`
	}
	err := q.QueryRowContext(ctx, `SELECT r.id, r.lab_id, r.kind, r.change_id, r.parents, r.base_kind, r.base_version, r.base_revision, r.deps, `+manCol+`, r.manifest_hash,
		r.file_count, r.total_bytes, r.message, r.created_by, r.created_at, COALESCE(c.owner_id, 0), COALESCE(sh.shared_at, '')
		FROM lab_revisions r LEFT JOIN lab_changes c ON c.id=r.change_id AND r.change_id<>'' LEFT JOIN lab_shares sh ON sh.revision_id=r.id
		WHERE r.id=? AND r.lab_id=?`, id, lab).
		Scan(&r.ID, &r.LabID, &r.Kind, &r.ChangeID, &parents, &r.BaseKind, &r.BaseVersion, &r.BaseRevision, &deps, &man, &r.ManifestHash,
			&r.FileCount, &r.TotalBytes, &r.Message, &r.CreatedBy, &r.CreatedAt, &r.Owner, &r.SharedAt)
	if err != nil {
		return r, err
	}
	json.Unmarshal([]byte(parents), &r.Parents)
	json.Unmarshal([]byte(deps), &r.Deps)
	if withManifest {
		if err := json.Unmarshal([]byte(man), &r.Manifest); err != nil {
			return r, fmt.Errorf("revision %s: stored manifest: %w", id, err)
		}
		// The stored manifest must still be the one its hash names.
		if r.Manifest.Hash() != r.ManifestHash {
			return r, fmt.Errorf("revision %s: %w: manifest hash", id, continuous.ErrIntegrity)
		}
	}
	return r, nil
}

func errLabNotFound(what, id string) error {
	return errReason(404, "not_found", nil, "%s %s not found", what, id)
}

// visibleLabRev loads a revision the caller may see; any other revision (absent, private,
// another lab's) is the same 404.
func visibleLabRev(ctx context.Context, q execer, c labCtx, id string, withManifest bool) (labRevRow, error) {
	if !strings.HasPrefix(id, "lrev_") || len(id) > 64 {
		return labRevRow{}, errLabNotFound("revision", id)
	}
	r, err := loadLabRev(ctx, q, c.lab.ID, id, withManifest)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !r.visibleTo(c.uid) {
		return labRevRow{}, errLabNotFound("revision", id)
	}
	return r, err
}

// labBase is the snapshot a revision or change is based on: a release channel version
// (v1) or an integration version (v2).
type labBase struct {
	Kind               string     `json:"kind"`
	ChannelVersion     *int64     `json:"channelVersion,omitempty"`
	IntegrationVersion *int64     `json:"integrationVersion,omitempty"`
	Revision           RevisionID `json:"revision"`
}

func mkLabBase(kind string, version int64, rev string) labBase {
	b := labBase{Kind: kind, Revision: labRev(rev)}
	if kind == "integration" {
		b.IntegrationVersion = &version
	} else {
		b.Kind, b.ChannelVersion = "channel", &version
	}
	return b
}

type labDepOut struct {
	Change   string     `json:"change"`
	Revision RevisionID `json:"revision"`
}

type labRevOut struct {
	ID           RevisionID    `json:"id"`
	Kind         string        `json:"kind"`
	Change       *string       `json:"change"`
	Parents      *[]RevisionID `json:"parents,omitempty"`
	Base         *labBase      `json:"base"`
	Dependencies *[]labDepOut  `json:"dependencies,omitempty"`
	ManifestHash string        `json:"manifestHash"`
	FileCount    int           `json:"fileCount"`
	TotalBytes   int64         `json:"totalBytes"`
	Message      string        `json:"message"`
	CreatedBy    labUser       `json:"createdBy"`
	CreatedAt    string        `json:"createdAt"`
	Shared       bool          `json:"shared"`
	SharedAt     *string       `json:"sharedAt"`
}

func depsOut(ds []labDep) []labDepOut {
	out := make([]labDepOut, 0, len(ds))
	for _, d := range ds {
		out = append(out, labDepOut{Change: d.Change, Revision: labRev(d.Revision)})
	}
	return out
}

// labRevView describes r for the caller. full adds parents (only those the caller may see)
// and dependencies.
func labRevView(ctx context.Context, q execer, c labCtx, r labRevRow, full bool) labRevOut {
	out := labRevOut{ID: labRev(r.ID), Kind: r.Kind, ManifestHash: r.ManifestHash, FileCount: r.FileCount, TotalBytes: r.TotalBytes,
		Message: r.Message, CreatedBy: labUserOf(ctx, q, r.CreatedBy), CreatedAt: r.CreatedAt, Shared: r.SharedAt != ""}
	if r.ChangeID != "" {
		ch := r.ChangeID
		out.Change = &ch
	}
	if r.SharedAt != "" {
		at := r.SharedAt
		out.SharedAt = &at
	}
	if r.BaseRevision != "" {
		b := mkLabBase(r.BaseKind, r.BaseVersion, r.BaseRevision)
		out.Base = &b
	}
	if full {
		ps := []RevisionID{}
		for _, p := range r.Parents {
			if pr, err := loadLabRev(ctx, q, r.LabID, p, false); err == nil && pr.visibleTo(c.uid) {
				ps = append(ps, labRev(p))
			}
		}
		out.Parents = &ps
		d := depsOut(r.Deps)
		out.Dependencies = &d
	}
	return out
}

// labRead returns a file's verified content from the repository's object scope.
func labRead(c labCtx) continuous.Reader {
	return func(e continuous.Entry) ([]byte, error) {
		b, err := c.objs.Get(c.repo.TenantID, c.repo.ID, e.SHA256)
		if err == nil && int64(len(b)) != e.Size {
			err = fmt.Errorf("%w: %s has the wrong size", continuous.ErrIntegrity, e.Path)
		}
		return b, err
	}
}

// --- revision routes ---

func (s *Server) labRevFromPath(r *http.Request, withManifest bool) (labCtx, labRevRow, error) {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return c, labRevRow{}, err
	}
	rev, err := visibleLabRev(r.Context(), s.DB, c, r.PathValue("rev"), withManifest)
	return c, rev, err
}

func (s *Server) getLabRevision(w http.ResponseWriter, r *http.Request) error {
	c, rev, err := s.labRevFromPath(r, false)
	if err != nil {
		return err
	}
	return ok(w, labRevView(r.Context(), s.DB, c, rev, true))
}

func manifestOut(m continuous.Manifest) []map[string]any {
	out := make([]map[string]any, 0, len(m))
	for _, e := range m {
		out = append(out, map[string]any{"path": e.Path, "mode": e.Mode, "size": e.Size, "sha256": "sha256:" + e.SHA256})
	}
	return out
}

func (s *Server) getLabManifest(w http.ResponseWriter, r *http.Request) error {
	_, rev, err := s.labRevFromPath(r, true)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"revision": labRev(rev.ID), "manifestHash": rev.ManifestHash, "entries": manifestOut(rev.Manifest)})
}

func labQueryPath(r *http.Request, allowRoot bool) (string, error) {
	p := strings.TrimSuffix(r.URL.Query().Get("path"), "/")
	if p == "" && allowRoot {
		return "", nil
	}
	if err := continuous.CheckPath(p); err != nil {
		return "", errReason(400, "invalid_path", nil, "%v", err)
	}
	return p, nil
}

func (s *Server) getLabTree(w http.ResponseWriter, r *http.Request) error {
	_, rev, err := s.labRevFromPath(r, true)
	if err != nil {
		return err
	}
	dir, err := labQueryPath(r, true)
	if err != nil {
		return err
	}
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	type ent struct {
		Name   string `json:"name"`
		Path   string `json:"path"`
		Type   string `json:"type"`
		Mode   string `json:"mode,omitempty"`
		Size   *int64 `json:"size,omitempty"`
		SHA256 string `json:"sha256,omitempty"`
	}
	dirs, files := map[string]bool{}, []ent{}
	var dirList []ent
	for _, e := range rev.Manifest {
		if !strings.HasPrefix(e.Path, prefix) {
			continue
		}
		rest := e.Path[len(prefix):]
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			if name := rest[:i]; !dirs[name] {
				dirs[name] = true
				dirList = append(dirList, ent{Name: name, Path: prefix + name, Type: "dir"})
			}
			continue
		}
		size := e.Size
		files = append(files, ent{Name: rest, Path: e.Path, Type: "file", Mode: e.Mode, Size: &size, SHA256: "sha256:" + e.SHA256})
	}
	if dir != "" && len(dirList) == 0 && len(files) == 0 {
		return errReason(404, "path_not_found", nil, "%s is not a directory of this revision", dir)
	}
	sort.Slice(dirList, func(i, j int) bool { return dirList[i].Name < dirList[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return ok(w, map[string]any{"revision": labRev(rev.ID), "path": dir, "entries": append(append([]ent{}, dirList...), files...)})
}

func (s *Server) labEntry(r *http.Request) (labCtx, labRevRow, continuous.Entry, []byte, error) {
	c, rev, err := s.labRevFromPath(r, true)
	if err != nil {
		return c, rev, continuous.Entry{}, nil, err
	}
	p, err := labQueryPath(r, false)
	if err != nil {
		return c, rev, continuous.Entry{}, nil, err
	}
	e, found := rev.Manifest.Get(p)
	if !found {
		return c, rev, e, nil, errReason(404, "path_not_found", nil, "%s is not a file of this revision", p)
	}
	b, err := labRead(c)(e)
	return c, rev, e, b, err
}

func (s *Server) getLabFile(w http.ResponseWriter, r *http.Request) error {
	_, rev, e, b, err := s.labEntry(r)
	if err != nil {
		return err
	}
	out := map[string]any{"revision": labRev(rev.ID), "path": e.Path, "mode": e.Mode, "size": e.Size, "sha256": "sha256:" + e.SHA256}
	if utf8.Valid(b) && !strings.ContainsRune(string(b), 0) {
		out["encoding"], out["content"] = "utf8", string(b)
	} else {
		out["encoding"], out["content"] = "base64", b // encoding/json writes []byte as base64
	}
	return ok(w, out)
}

// getLabRaw serves a file's bytes as a download that browsers never render.
func (s *Server) getLabRaw(w http.ResponseWriter, r *http.Request) error {
	_, _, e, b, err := s.labEntry(r)
	if err != nil {
		return err
	}
	labAttachment(w, "application/octet-stream", e.Path[strings.LastIndexByte(e.Path, '/')+1:])
	w.Header().Set("X-Unbottle-SHA256", "sha256:"+e.SHA256)
	_, err = w.Write(b)
	return err
}

func labAttachment(w http.ResponseWriter, ctype, name string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", safeFilename(name)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("Cache-Control", "no-store")
}

func safeFilename(n string) string {
	var b strings.Builder
	for _, c := range n {
		if c < 0x20 || c == '"' || c == '\\' || c > 0x7e {
			b.WriteByte('_')
		} else {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "file"
	}
	return b.String()
}

func (s *Server) getLabDiff(w http.ResponseWriter, r *http.Request) error {
	c, to, err := s.labRevFromPath(r, true)
	if err != nil {
		return err
	}
	from := r.URL.Query().Get("from")
	if from == "" {
		from = to.BaseRevision
	}
	if from == "" {
		return errReason(400, "invalid_input", nil, "this revision has no base; pass from")
	}
	fr, err := visibleLabRev(r.Context(), s.DB, c, from, true)
	if err != nil {
		return err
	}
	files := []map[string]any{}
	for _, d := range continuous.Diff(fr.Manifest, to.Manifest) {
		f := map[string]any{"path": d.Path, "status": d.Status}
		if d.Old != nil {
			f["oldSha256"], f["oldMode"] = "sha256:"+d.Old.SHA256, d.Old.Mode
		}
		if d.New != nil {
			f["newSha256"], f["newMode"] = "sha256:"+d.New.SHA256, d.New.Mode
		}
		files = append(files, f)
	}
	return ok(w, map[string]any{"from": labRev(fr.ID), "to": labRev(to.ID), "files": files})
}

// --- events ---

func (s *Server) listLabEvents(w http.ResponseWriter, r *http.Request) error {
	c, err := s.labAccess(r, permRead)
	if err != nil {
		return err
	}
	var after int64
	if v := r.URL.Query().Get("after"); v != "" {
		if _, err := fmt.Sscan(v, &after); err != nil || after < 0 {
			return errReason(400, "invalid_input", nil, "after must be a cursor from a previous response")
		}
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if _, err := fmt.Sscan(v, &limit); err != nil || limit < 1 || limit > 200 {
			return errReason(400, "invalid_input", nil, "limit must be 1 to 200")
		}
	}
	ctx := r.Context()
	rows, err := s.DB.QueryContext(ctx, `SELECT id, type, actor_id, change_id, revision_id, candidate_id, release_id, validation_id, policy_version, at
		FROM lab_events WHERE lab_id=? AND id>? AND visible_to IN (0, ?) ORDER BY id LIMIT ?`, c.lab.ID, after, c.uid, limit)
	if err != nil {
		return err
	}
	type ev struct {
		cursor, actor, pv                int64
		typ, ch, rev, cand, rel, val, at string
	}
	var evs []ev
	for rows.Next() {
		var e ev
		if err := rows.Scan(&e.cursor, &e.typ, &e.actor, &e.ch, &e.rev, &e.cand, &e.rel, &e.val, &e.pv, &e.at); err != nil {
			rows.Close()
			return err
		}
		evs = append(evs, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := []map[string]any{}
	next := after
	for _, e := range evs {
		m := map[string]any{"cursor": e.cursor, "type": e.typ, "at": e.at, "actor": labUserOf(ctx, s.DB, e.actor)}
		for k, v := range map[string]string{"change": e.ch, "candidate": e.cand, "release": e.rel, "validation": e.val} {
			if v != "" {
				m[k] = v
			}
		}
		if e.rev != "" {
			m["revision"] = labRev(e.rev)
		}
		if e.pv != 0 {
			m["policyVersion"] = e.pv
		}
		out = append(out, m)
		next = e.cursor
	}
	return ok(w, map[string]any{"events": out, "next": next})
}
