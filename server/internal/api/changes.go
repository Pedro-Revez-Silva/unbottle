package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
)

const (
	changeMaxFileBytes    = 8 << 20
	changeMaxOps          = 1000
	changeMaxRequestBytes = 32 << 20
	changeMaxReadPaths    = 100
	changeMaxReadBytes    = 8 << 20
	changeMaxOverlaps     = 50
	changeMaxSharedPaths  = 20
	changeMaxOverlapRows  = 5000
	changeMaxConflicts    = 500
	changeMaxAltered      = 5000
	changeListLimit       = 200
	changeLandAttempts    = 5
	changeMaxQueued       = 10000
	changeStoreDir        = "change-stores"
)

type changeEngine struct {
	mu     sync.Mutex
	stores map[int64]*changes.Store

	qmu    sync.Mutex
	queues map[string]*landQueue

	rmu         sync.Mutex
	refreshing  map[string]*branchRefresh
	refreshRuns atomic.Int64

	diffs changeDiffs

	moved     map[string]landMove
	work      sync.WaitGroup
	afterFunc func(time.Duration, func()) landTimer

	stop chan struct{}
}

func (s *Server) EnableChanges(ctx context.Context) error {
	if err := changes.CheckGit(ctx, filepath.Join(s.MirrorRoot, changeStoreDir, "check")); err != nil {
		return err
	}
	eng := newChangeEngine()
	s.changes.Store(eng)
	if err := s.recoverLandings(ctx, eng); err != nil {
		if s.changes.CompareAndSwap(eng, nil) {
			s.stopEngine(eng)
		}
		return err
	}
	go eng.reapIdle()
	return nil
}

func newChangeEngine() *changeEngine {
	return &changeEngine{stores: map[int64]*changes.Store{}, queues: map[string]*landQueue{}, refreshing: map[string]*branchRefresh{},
		moved: map[string]landMove{}, stop: make(chan struct{})}
}

func (s *Server) DisableChanges() {
	if eng := s.changes.Swap(nil); eng != nil {
		s.stopEngine(eng)
	}
}

func (eng *changeEngine) reapIdle() {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-eng.stop:
			return
		case <-tick.C:
		}
		eng.mu.Lock()
		stores := make([]*changes.Store, 0, len(eng.stores))
		for _, st := range eng.stores {
			stores = append(stores, st)
		}
		eng.mu.Unlock()
		for _, st := range stores {
			st.Reap()
		}
	}
}

func (s *Server) changeStage(ctx context.Context, stage string) error {
	if h := s.changeHook.Load(); h != nil {
		return (*h)(ctx, stage)
	}
	return nil
}

func errChangesDisabled() error {
	return errReason(404, "changes_disabled", nil, "changes are not enabled on this server")
}

func errChangeNotFound(id string) error {
	return errReason(404, "change_not_found", nil, "change %q not found", id)
}

type changeCtx struct {
	repo Repo
	perm perm
	uid  int64
	eng  *changeEngine
}

func (s *Server) changeAccess(r *http.Request, need perm) (changeCtx, error) {
	eng := s.changes.Load()
	if eng == nil {
		return changeCtx{}, errChangesDisabled()
	}
	repo, p, err := s.accessRepo(r)
	if err != nil {
		return changeCtx{}, withReason(err)
	}
	c := changeCtx{repo: repo, perm: p, uid: userIDOf(r.Context()), eng: eng}
	if !labEligible(repo) {
		return c, errReason(409, "read_only_mirror", nil, "%s mirrors %s; changes are only for repositories hosted by Unbottle", repo.Name, repoLabel(repo))
	}
	if p < need {
		return c, errReason(403, "forbidden", nil, "you need %s access to %s", need, repo.Name)
	}
	return c, nil
}

func (s *Server) changeStore(ctx context.Context, eng *changeEngine, repo Repo, create bool) (*changes.Store, error) {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if st, ok := eng.stores[repo.ID]; ok {
		return st, nil
	}
	m, err := s.mirror(repo)
	if err != nil {
		return nil, err
	}
	var rel string
	err = s.DB.QueryRowContext(ctx, `SELECT path FROM change_stores WHERE repo_id=?`, repo.ID).Scan(&rel)
	switch {
	case errors.Is(err, sql.ErrNoRows) && !create:
		return nil, nil
	case errors.Is(err, sql.ErrNoRows):
		rel = changeStoreDir + "/" + newSyncKey() + ".git"
		abs := filepath.Join(s.MirrorRoot, filepath.FromSlash(rel))
		if err := changes.Create(ctx, m.Dir, abs); err != nil {
			os.RemoveAll(abs)
			return nil, err
		}
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO change_stores(repo_id, path, created_at) VALUES(?,?,?)`, repo.ID, rel, labNow()); err != nil {
			os.RemoveAll(abs)
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	st, err := changes.Open(ctx, m.Dir, filepath.Join(s.MirrorRoot, filepath.FromSlash(rel)))
	if errors.Is(err, changes.ErrObjectFormat) {
		return nil, errReason(409, "unsupported_object_format", nil, "%s uses SHA-256 objects; changes support SHA-1 repositories only", repo.Name)
	}
	if err != nil {
		return nil, err
	}
	st.SetHook(func(stage string) error { return s.changeStage(context.Background(), stage) })
	eng.stores[repo.ID] = st
	return st, nil
}

type changeRow struct {
	ID                      string
	TenantID, RepoID, Owner int64
	Target, Title           string
	Description, State      string
	Base, Head              string
	Saves                   int64
	Landing, LandedCommit   string
	CreatedAt, UpdatedAt    string
	ClosedAt                string
}

const changeCols = `id, tenant_id, repo_id, owner_id, target, title, description, state, base, head, saves, landing, landed_commit, created_at, updated_at, closed_at`

func scanChange(sc interface{ Scan(...any) error }) (changeRow, error) {
	var c changeRow
	err := sc.Scan(&c.ID, &c.TenantID, &c.RepoID, &c.Owner, &c.Target, &c.Title, &c.Description, &c.State, &c.Base, &c.Head, &c.Saves,
		&c.Landing, &c.LandedCommit, &c.CreatedAt, &c.UpdatedAt, &c.ClosedAt)
	return c, err
}

func loadChange(ctx context.Context, q execer, repo Repo, id string) (changeRow, error) {
	c, err := scanChange(q.QueryRowContext(ctx, `SELECT `+changeCols+` FROM changes WHERE id=? AND repo_id=? AND tenant_id=?`, id, repo.ID, repo.TenantID))
	if errors.Is(err, sql.ErrNoRows) {
		return c, errChangeNotFound(id)
	}
	return c, err
}

type changeOverlap struct {
	Change         string   `json:"change"`
	Title          string   `json:"title"`
	Owner          labUser  `json:"owner"`
	Paths          []string `json:"paths"`
	PathsTruncated bool     `json:"pathsTruncated"`
}

type changeStatus struct {
	Tip                string          `json:"tip"`
	TargetExists       bool            `json:"targetExists"`
	UpToDate           bool            `json:"upToDate"`
	Mergeable          bool            `json:"mergeable"`
	Conflicts          []string        `json:"conflicts"`
	ConflictsTruncated bool            `json:"conflictsTruncated"`
	Overlaps           []changeOverlap `json:"overlaps"`
	OverlapsTruncated  bool            `json:"overlapsTruncated"`
	Landable           bool            `json:"landable"`
	Blockers           []string        `json:"blockers"`
	RequiredChecks     []requiredCheck `json:"requiredChecks,omitempty"`
}

type changeOut struct {
	ID           string           `json:"id"`
	Repo         string           `json:"repo"`
	Target       string           `json:"target"`
	Owner        labUser          `json:"owner"`
	IsOwner      bool             `json:"isOwner"`
	Title        string           `json:"title"`
	Description  string           `json:"description"`
	State        string           `json:"state"`
	Base         string           `json:"base"`
	Head         string           `json:"head"`
	Saves        int64            `json:"saves"`
	LandedCommit string           `json:"landedCommit,omitempty"`
	CreatedAt    string           `json:"createdAt"`
	UpdatedAt    string           `json:"updatedAt"`
	ClosedAt     string           `json:"closedAt,omitempty"`
	Status       *changeStatus    `json:"status,omitempty"`
	Review       *changeReviewOut `json:"review"`
}

func changeView(ctx context.Context, q execer, repo Repo, uid int64, ch changeRow) changeOut {
	out := changeOut{ID: ch.ID, Repo: repo.Name, Target: ch.Target, Owner: labUserOf(ctx, q, ch.Owner), IsOwner: uid != 0 && uid == ch.Owner,
		Title: ch.Title, Description: ch.Description, State: ch.State, Base: ch.Base, Head: ch.Head, Saves: ch.Saves,
		LandedCommit: ch.LandedCommit, CreatedAt: ch.CreatedAt, UpdatedAt: ch.UpdatedAt, ClosedAt: ch.ClosedAt}
	if r, found, err := loadChangeReview(ctx, q, ch.ID); err == nil && found {
		out.Review = describeReview(r, ch)
	}
	return out
}

func landBlocker(rules []protection, target string) (string, *protection) {
	rule := matchProtection(rules, target)
	if rule != nil && (rule.RequirePullRequest || rule.RequiredApprovals > 0) {
		return "protected_branch", rule
	}
	return "", nil
}

const overlapQuery = `SELECT o.change_id, o.path, c.title, c.owner_id, COALESCE(u.login, ''), COALESCE(u.name, '')
		FROM change_paths mine CROSS JOIN change_paths o ON o.repo_id=mine.repo_id AND o.target=mine.target AND o.path=mine.path AND o.change_id<>mine.change_id
		JOIN changes c ON c.id=o.change_id LEFT JOIN users u ON u.id=c.owner_id
		WHERE mine.change_id=?
		ORDER BY o.change_id, o.path LIMIT ?`

func (s *Server) changeOverlaps(ctx context.Context, q execer, repo Repo, ch changeRow) ([]changeOverlap, bool, error) {
	rows, err := q.QueryContext(ctx, overlapQuery, ch.ID, changeMaxOverlapRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []changeOverlap
	index := map[string]int{}
	truncated, scanned := false, 0
	for rows.Next() {
		var id, p, title, login, name string
		var owner int64
		if err := rows.Scan(&id, &p, &title, &owner, &login, &name); err != nil {
			return nil, false, err
		}
		if scanned++; scanned > changeMaxOverlapRows {
			truncated = true
			break
		}
		i, seen := index[id]
		if !seen {
			if len(out) >= changeMaxOverlaps {
				truncated = true
				continue
			}
			i = len(out)
			index[id] = i
			out = append(out, changeOverlap{Change: id, Title: title, Owner: labUser{ID: owner, Name: displayHandle(auth.User{ID: owner, Login: login, Name: name})}, Paths: []string{}})
		}
		if len(out[i].Paths) < changeMaxSharedPaths {
			out[i].Paths = append(out[i].Paths, p)
		} else {
			out[i].PathsTruncated = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if out == nil {
		out = []changeOverlap{}
	}
	return out, truncated, nil
}

type branchTip struct {
	oid    string
	exists bool
}

func (s *Server) mergeStatus(ctx context.Context, st *changes.Store, repo Repo, ch changeRow) (*changeStatus, error) {
	tip, err := s.tipOf(ctx, st, ch.Target)
	if err != nil {
		return nil, err
	}
	rules, err := loadProtections(ctx, s.DB, repo)
	if err != nil {
		return nil, err
	}
	out, err := statusAt(ctx, st, ch, tip, rules)
	if err != nil {
		return nil, err
	}
	if err := s.applyReviewBlockers(ctx, st, repo, ch, rules, out); err != nil {
		return nil, err
	}
	return out, s.applyCheckBlockers(ctx, st, repo, ch, rules, out)
}

func (s *Server) tipOf(ctx context.Context, st *changes.Store, target string) (branchTip, error) {
	tip, err := st.Tip(ctx, target)
	switch {
	case errors.Is(err, changes.ErrNotFound):
		return branchTip{}, nil
	case err != nil:
		return branchTip{}, err
	}
	return branchTip{oid: tip, exists: true}, nil
}

func statusAt(ctx context.Context, st *changes.Store, ch changeRow, tip branchTip, rules []protection) (*changeStatus, error) {
	out := &changeStatus{Conflicts: []string{}, Overlaps: []changeOverlap{}, Blockers: []string{}}
	if !tip.exists {
		out.Blockers = append(out.Blockers, "target_not_found")
	} else {
		out.Tip, out.TargetExists, out.UpToDate = tip.oid, true, tip.oid == ch.Base
		v, err := st.Verdict(ctx, ch.Base, tip.oid, ch.Head, changeMaxConflicts)
		if err != nil {
			return nil, err
		}
		out.Mergeable, out.Conflicts, out.ConflictsTruncated = v.Clean, v.Conflicts, v.Truncated
		switch {
		case !out.Mergeable:
			out.Blockers = append(out.Blockers, "conflict")
		case v.NothingToLand:
			out.Blockers = append(out.Blockers, "nothing_to_land")
		}
	}
	if b, _ := landBlocker(rules, ch.Target); b != "" {
		out.Blockers = append(out.Blockers, b)
	}
	out.Landable = len(out.Blockers) == 0
	return out, nil
}

func (s *Server) computeStatus(ctx context.Context, st *changes.Store, repo Repo, ch changeRow) (*changeStatus, error) {
	out, err := s.mergeStatus(ctx, st, repo, ch)
	if err != nil {
		return nil, err
	}
	if out.Overlaps, out.OverlapsTruncated, err = s.changeOverlaps(ctx, s.DB, repo, ch); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) changeWithStatus(ctx context.Context, st *changes.Store, c changeCtx, ch changeRow) (changeOut, error) {
	out := changeView(ctx, s.DB, c.repo, c.uid, ch)
	if ch.State != "open" {
		return out, nil
	}
	status, err := s.computeStatus(ctx, st, c.repo, ch)
	if err != nil {
		return out, err
	}
	out.Status = status
	return out, nil
}

func (s *Server) openChange(r *http.Request, need perm) (changeCtx, *changes.Store, changeRow, error) {
	c, err := s.changeAccess(r, need)
	if err != nil {
		return c, nil, changeRow{}, err
	}
	ctx := r.Context()
	ch, err := loadChange(ctx, s.DB, c.repo, r.PathValue("change"))
	if err != nil {
		return c, nil, ch, err
	}
	st, err := s.changeStore(ctx, c.eng, c.repo, false)
	if err == nil && st == nil {
		err = errChangeNotFound(ch.ID)
	}
	return c, st, ch, err
}

func (s *Server) changesCapabilities(w http.ResponseWriter, r *http.Request) error {
	if s.changes.Load() == nil {
		return ok(w, map[string]any{"enabled": false})
	}
	return ok(w, map[string]any{"enabled": true, "limits": map[string]any{
		"maxFileBytes": changeMaxFileBytes, "maxOperations": changeMaxOps, "maxRequestBytes": changeMaxRequestBytes,
		"maxPathBytes": changes.MaxPathBytes, "maxReadPaths": changeMaxReadPaths, "maxReadBytes": changeMaxReadBytes,
		"maxTreeEntries": maxTreeEntries, "maxChangedPaths": changeMaxAltered, "maxConflicts": changeMaxConflicts,
		"maxOverlaps": changeMaxOverlaps, "maxSharedPaths": changeMaxSharedPaths, "maxTitle": labMaxTitle,
		"maxDescription": labMaxDescription, "maxMessage": labMaxMessage, "listLimit": changeListLimit,
		"maxListingEntries": changeMaxListing, "maxExportPaths": changeMaxExportPaths, "maxExportFileBytes": changeMaxExportFile,
	}})
}

func (s *Server) listChanges(w http.ResponseWriter, r *http.Request) error {
	c, err := s.changeAccess(r, permRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	q := r.URL.Query()
	where, args := `repo_id=? AND tenant_id=?`, []any{c.repo.ID, c.repo.TenantID}
	switch st := q.Get("state"); st {
	case "", "open", "landed", "abandoned":
		if st == "" {
			st = "open"
		}
		where, args = where+` AND state=?`, append(args, st)
	case "all":
	default:
		return errReason(400, "invalid_input", nil, "state must be open, landed, abandoned or all")
	}
	if t := q.Get("target"); t != "" {
		where, args = where+` AND target=?`, append(args, t)
	}
	if q.Get("owner") == "me" {
		where, args = where+` AND owner_id=?`, append(args, c.uid)
	}
	if before := q.Get("before"); before != "" {
		where, args = where+` AND (created_at, id) < (SELECT created_at, id FROM changes WHERE id=? AND repo_id=?)`, append(args, before, c.repo.ID)
	}
	limit, maxLimit := 50, changeListLimit
	index := q.Get("view") == "index"
	var iq changeIndexQuery
	if index {
		if iq, err = parseIndexQuery(r); err != nil {
			return err
		}
		limit, maxLimit = changeIndexLimit, changeIndexLimit
	}
	if l := q.Get("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 1 || limit > maxLimit {
			return errReason(400, "invalid_input", nil, "limit must be 1 to %d", maxLimit)
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+changeCols+` FROM changes WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return err
	}
	var list []changeRow
	for rows.Next() {
		ch, err := scanChange(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, ch)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var next any
	if len(list) > limit {
		list = list[:limit]
		next = list[limit-1].ID
	}
	if index {
		return s.changeIndex(w, r, c, list, next, iq)
	}
	out := make([]changeOut, 0, len(list))
	if len(list) > 0 {
		st, err := s.changeStore(ctx, c.eng, c.repo, false)
		if err != nil {
			return err
		}
		for _, ch := range list {
			v, err := s.changeWithStatus(ctx, st, c, ch)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
	}
	return ok(w, map[string]any{"changes": out, "nextBefore": next})
}

func (s *Server) getChange(w http.ResponseWriter, r *http.Request) error {
	c, st, ch, err := s.openChange(r, permRead)
	if err != nil {
		return err
	}
	out, err := s.changeWithStatus(r.Context(), st, c, ch)
	if err != nil {
		return err
	}
	return ok(w, out)
}

func (s *Server) changeRevision(ctx context.Context, st *changes.Store, ch changeRow, at string) (string, error) {
	switch at {
	case "", "head":
		return ch.Head, nil
	case "base":
		return ch.Base, nil
	case "target":
		tip, err := st.Tip(ctx, ch.Target)
		if errors.Is(err, changes.ErrNotFound) {
			return "", errReason(404, "target_not_found", nil, "branch %s doesn't exist", ch.Target)
		}
		return tip, err
	}
	return "", errReason(400, "invalid_input", nil, "at must be head, base or target")
}

type changeRead struct {
	st     *changes.Store
	rev    string
	tree   string
	status *changeStatus
}

func (s *Server) changeTreeAt(r *http.Request) (changeRead, error) {
	c, st, ch, err := s.openChange(r, permRead)
	if err != nil {
		return changeRead{}, err
	}
	rev, err := s.changeRevision(r.Context(), st, ch, r.URL.Query().Get("at"))
	if err != nil {
		return changeRead{}, err
	}
	tree, err := st.TreeOf(r.Context(), rev)
	if err != nil {
		return changeRead{}, err
	}
	v, err := s.changeWithStatus(r.Context(), st, c, ch)
	return changeRead{st: st, rev: rev, tree: tree, status: v.Status}, err
}

func (s *Server) getChangeTree(w http.ResponseWriter, r *http.Request) error {
	cr, err := s.changeTreeAt(r)
	if err != nil {
		return err
	}
	st, rev, tree := cr.st, cr.rev, cr.tree
	ctx, cancel := context.WithTimeout(r.Context(), browseTimeout)
	defer cancel()
	p, err := cleanPath(r.URL.Query().Get("path"))
	if err != nil {
		return err
	}
	e, err := st.Lookup(ctx, tree, p)
	if errors.Is(err, changes.ErrNotFound) {
		return errReason(404, "path_not_found", nil, "%s doesn't exist at %.12s", p, rev)
	}
	if err != nil {
		return err
	}
	if !e.IsTree() {
		return errReason(409, "not_a_tree", nil, "%s is not a directory", p)
	}
	if r.URL.Query().Get("recursive") == "true" {
		walk := newTreeWalk(ctx, st)
		truncated, err := walk.walk(e.OID, p)
		if err != nil {
			return err
		}
		return ok(w, map[string]any{"revision": rev, "path": p, "recursive": true, "entries": walk.out, "truncated": truncated, "status": cr.status})
	}
	entries, err := st.ReadTree(ctx, e.OID)
	if err != nil {
		return err
	}
	out := make([]treeEntryOut, 0, len(entries))
	for _, x := range entries {
		out = append(out, treeEntryOut{Name: x.Name, Path: path.Join(p, x.Name), Type: x.Kind(), Mode: x.Mode, OID: x.OID})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Type == "tree") != (out[j].Type == "tree") {
			return out[i].Type == "tree"
		}
		return out[i].Name < out[j].Name
	})
	truncated := len(out) > maxTreeEntries
	if truncated {
		out = out[:maxTreeEntries]
	}
	return ok(w, map[string]any{"revision": rev, "path": p, "entries": out, "truncated": truncated, "status": cr.status})
}

type changeFileOut struct {
	Path          string  `json:"path"`
	Kind          string  `json:"kind,omitempty"`
	Mode          string  `json:"mode,omitempty"`
	OID           string  `json:"oid,omitempty"`
	Size          *int64  `json:"size,omitempty"`
	Text          *string `json:"text,omitempty"`
	ContentBase64 *string `json:"contentBase64,omitempty"`
	Target        *string `json:"target,omitempty"`
	Truncated     bool    `json:"truncated"`
	Error         string  `json:"error,omitempty"`
}

func (s *Server) getChangeFiles(w http.ResponseWriter, r *http.Request) error {
	cr, err := s.changeTreeAt(r)
	if err != nil {
		return err
	}
	st, rev, tree := cr.st, cr.rev, cr.tree
	ctx, cancel := context.WithTimeout(r.Context(), browseTimeout)
	defer cancel()
	paths := r.URL.Query()["path"]
	if len(paths) == 0 || len(paths) > changeMaxReadPaths {
		return errReason(400, "invalid_input", nil, "give 1 to %d path parameters", changeMaxReadPaths)
	}
	budget := int64(changeMaxReadBytes)
	files := make([]changeFileOut, 0, len(paths))
	for _, raw := range paths {
		p, err := cleanPath(raw)
		if err != nil || p == "" {
			files = append(files, changeFileOut{Path: raw, Error: "invalid_path"})
			continue
		}
		f, err := s.readChangeFile(ctx, st, tree, p, &budget)
		if err != nil {
			return err
		}
		files = append(files, f)
	}
	return ok(w, map[string]any{"revision": rev, "files": files, "status": cr.status})
}

func (s *Server) readChangeFile(ctx context.Context, st *changes.Store, tree, p string, budget *int64) (changeFileOut, error) {
	f := changeFileOut{Path: p}
	e, err := st.Lookup(ctx, tree, p)
	if errors.Is(err, changes.ErrNotFound) {
		f.Error = "path_not_found"
		return f, nil
	}
	if err != nil {
		return f, err
	}
	f.Kind, f.Mode, f.OID = e.Kind(), e.Mode, e.OID
	switch f.Kind {
	case "tree":
		f.Error = "not_a_blob"
		return f, nil
	case "submodule":
		return f, nil
	}
	info, err := st.Info(ctx, e.OID)
	if err != nil {
		return f, err
	}
	size := info.Size
	f.Size = &size
	limit := int64(maxBlobText)
	if f.Kind == "symlink" {
		limit = 4096
	}
	if size > limit || size > *budget {
		f.Truncated = true
		return f, nil
	}
	_, data, err := st.ReadObject(ctx, e.OID, limit)
	if err != nil {
		return f, err
	}
	*budget -= int64(len(data))
	switch {
	case f.Kind == "symlink":
		t := string(validUTF8Prefix(data))
		f.Target = &t
	case isText(data):
		t := string(data)
		f.Kind, f.Text = "text", &t
	default:
		b := base64.StdEncoding.EncodeToString(data)
		f.Kind, f.ContentBase64 = "binary", &b
	}
	return f, nil
}

func (s *Server) getChangeChanged(w http.ResponseWriter, r *http.Request) error {
	c, st, ch, err := s.openChange(r, permRead)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), browseTimeout)
	defer cancel()
	v, err := s.changeWithStatus(ctx, st, c, ch)
	if err != nil {
		return err
	}
	from, err := st.TreeOf(ctx, ch.Base)
	if err != nil {
		return err
	}
	to, err := st.TreeOf(ctx, ch.Head)
	if err != nil {
		return err
	}
	list, truncated, err := st.Diff(ctx, from, to, changeMaxAltered)
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"base": ch.Base, "head": ch.Head, "paths": list, "truncated": truncated, "status": v.Status})
}

func (s *Server) changeRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("GET /api/changes", s.changesCapabilities)
	c := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error {
			if s.changes.Load() == nil {
				return errChangesDisabled()
			}
			return withReason(fn(w, r))
		})
	}
	const p = "/api/repos/{repo}/changes"
	c("GET "+p, s.listChanges)
	c("POST "+p, retryable(s.createChange))
	c("GET "+p+"/{change}", s.getChange)
	c("GET "+p+"/{change}/tree", s.getChangeTree)
	c("GET "+p+"/{change}/files", s.getChangeFiles)
	c("GET "+p+"/{change}/changed", s.getChangeChanged)
	c("GET "+p+"/{change}/diff", s.getChangeDiff)
	c("GET "+p+"/{change}/hunks", s.getChangeHunks)
	c("POST "+p+"/{change}/export", s.exportChange)
	c("GET "+p+"/{change}/checks", s.listChangeChecks)
	c("GET "+p+"/{change}/conflicts", s.getChangeConflicts)
	c("POST "+p+"/{change}/saves", retryable(s.saveChange))
	c("POST "+p+"/{change}/sync", retryable(s.syncChange))
	c("POST "+p+"/{change}/land", s.landChange)
	c("POST "+p+"/{change}/abandon", s.abandonChange)
	c("POST "+p+"/{change}/review", s.requestChangeReview)
}

func changeAuditTarget(repo Repo) string { return fmt.Sprintf("repo:%d", repo.ID) }
