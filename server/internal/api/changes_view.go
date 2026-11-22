package api

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

const (
	changeIndexLimit      = 5000
	changeIndexPaths      = 50
	changeIndexFiles      = 200
	changeIndexFileIDs    = 200
	changeIndexLanded     = 20
	changeMaxHunksPerCall = 200
	changeDiffCacheBytes  = 128 << 20
)

var (
	changeMaxDiffBytes int64 = 32 << 20
	changeMaxDiffLines       = 300_000
)

type changeIndexStatus struct {
	UpToDate       bool            `json:"upToDate"`
	Mergeable      bool            `json:"mergeable"`
	ConflictCount  int             `json:"conflictCount"`
	OverlapCount   int             `json:"overlapCount"`
	Landable       bool            `json:"landable"`
	Blockers       []string        `json:"blockers"`
	RequiredChecks []requiredCheck `json:"requiredChecks,omitempty"`
}

type changeIndexRow struct {
	ID             string            `json:"id"`
	Target         string            `json:"target"`
	Owner          labUser           `json:"owner"`
	IsOwner        bool              `json:"isOwner"`
	Title          string            `json:"title"`
	State          string            `json:"state"`
	Head           string            `json:"head"`
	Saves          int64             `json:"saves"`
	CreatedAt      string            `json:"createdAt"`
	UpdatedAt      string            `json:"updatedAt"`
	Touched        int               `json:"touched"`
	Paths          []string          `json:"paths"`
	PathsTruncated bool              `json:"pathsTruncated"`
	Status         changeIndexStatus `json:"status"`
}

type changeIndexFile struct {
	Path      string   `json:"path"`
	Count     int      `json:"count"`
	Changes   []string `json:"changes"`
	Truncated bool     `json:"truncated"`
}

type changeIndexTarget struct {
	Target string `json:"target"`
	Open   int    `json:"open"`
}

type changeIndexLandedRow struct {
	ID           string  `json:"id"`
	Title        string  `json:"title"`
	Owner        labUser `json:"owner"`
	LandedCommit string  `json:"landedCommit"`
	ClosedAt     string  `json:"closedAt"`
}

type changeIndexSummary struct {
	Target         string                 `json:"target"`
	Open           int                    `json:"open"`
	LandedLastHour int                    `json:"landedLastHour"`
	Targets        []changeIndexTarget    `json:"targets"`
	Files          []changeIndexFile      `json:"files"`
	FilesNext      *string                `json:"filesNext"`
	Landed         []changeIndexLandedRow `json:"landed"`
}

type touchedPaths struct {
	byChange map[string][]string
	byPath   map[string][]string
	overlaps map[string]int
}

func (s *Server) loadTouched(ctx context.Context, repo Repo, target string) (touchedPaths, error) {
	out := touchedPaths{byChange: map[string][]string{}, byPath: map[string][]string{}}
	rows, err := s.DB.QueryContext(ctx, `SELECT change_id, path FROM change_paths WHERE repo_id=? AND target=? ORDER BY path, change_id`, repo.ID, target)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			return out, err
		}
		out.byChange[id] = append(out.byChange[id], p)
		out.byPath[p] = append(out.byPath[p], id)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.overlaps = countOverlaps(out.byChange, out.byPath)
	return out, nil
}

func countOverlaps(byChange, byPath map[string][]string) map[string]int {
	index := make(map[string]int, len(byChange))
	ids := make([]string, 0, len(byChange))
	for id := range byChange {
		index[id] = len(ids)
		ids = append(ids, id)
	}
	groups := map[string]int{}
	pathGroup := make(map[string]int, len(byPath))
	var members [][]int
	for p, list := range byPath {
		key := strings.Join(list, "\x00")
		g, ok := groups[key]
		if !ok {
			g = len(members)
			groups[key] = g
			m := make([]int, len(list))
			for i, id := range list {
				m[i] = index[id]
			}
			members = append(members, m)
		}
		pathGroup[p] = g
	}
	seen := make([]int, len(ids))
	visited := make([]int, len(members))
	for i := range seen {
		seen[i] = -1
	}
	for i := range visited {
		visited[i] = -1
	}
	out := make(map[string]int, len(ids))
	for c, id := range ids {
		n := 0
		for _, p := range byChange[id] {
			g := pathGroup[p]
			if visited[g] == c {
				continue
			}
			visited[g] = c
			for _, m := range members[g] {
				if m != c && seen[m] != c {
					seen[m] = c
					n++
				}
			}
			if n == len(ids)-1 {
				break
			}
		}
		out[id] = n
	}
	return out
}

func (t touchedPaths) matching(q string) []string {
	q = strings.ToLower(q)
	out := []string{}
	for id, paths := range t.byChange {
		for _, p := range paths {
			if strings.Contains(strings.ToLower(p), q) {
				out = append(out, id)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

type fileCursor struct {
	count int
	path  string
}

func parseFileCursor(v string) (*fileCursor, error) {
	if v == "" {
		return nil, nil
	}
	n, p, ok := strings.Cut(v, ":")
	count, err := strconv.Atoi(n)
	if !ok || err != nil || count < 2 {
		return nil, errReason(400, "invalid_input", nil, "filesAfter must be a filesNext value from an earlier answer")
	}
	return &fileCursor{count: count, path: p}, nil
}

func (t touchedPaths) sharedFiles(search string, after *fileCursor) ([]changeIndexFile, *string) {
	out := []changeIndexFile{}
	search = strings.ToLower(search)
	for p, ids := range t.byPath {
		if len(ids) < 2 || (search != "" && !strings.Contains(strings.ToLower(p), search)) {
			continue
		}
		if after != nil && (len(ids) > after.count || (len(ids) == after.count && p <= after.path)) {
			continue
		}
		out = append(out, changeIndexFile{Path: p, Count: len(ids)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Path < out[j].Path
	})
	var next *string
	if len(out) > changeIndexFiles {
		out = out[:changeIndexFiles]
		last := out[len(out)-1]
		cursor := strconv.Itoa(last.Count) + ":" + last.Path
		next = &cursor
	}
	for i := range out {
		ids := t.byPath[out[i].Path]
		if len(ids) > changeIndexFileIDs {
			ids, out[i].Truncated = ids[:changeIndexFileIDs], true
		}
		out[i].Changes = append([]string{}, ids...)
	}
	return out, next
}

type userNames struct {
	q     execer
	names map[int64]labUser
}

func (u *userNames) of(ctx context.Context, id int64) labUser {
	if v, ok := u.names[id]; ok {
		return v
	}
	v := labUserOf(ctx, u.q, id)
	u.names[id] = v
	return v
}

type changeIndexQuery struct {
	target     string
	touching   string
	path       string
	files      string
	filesAfter *fileCursor
}

func parseIndexQuery(r *http.Request) (changeIndexQuery, error) {
	q := r.URL.Query()
	out := changeIndexQuery{target: q.Get("target"), touching: q.Get("touching"), path: q.Get("path"), files: q.Get("files")}
	if st := q.Get("state"); st != "" && st != "open" {
		return out, errReason(400, "invalid_input", nil, "view=index lists open changes only")
	}
	if out.target == "" || !validRefName(r.Context(), "refs/heads/", out.target) {
		return out, errReason(400, "invalid_input", nil, "view=index needs a valid target branch")
	}
	var err error
	out.filesAfter, err = parseFileCursor(q.Get("filesAfter"))
	return out, err
}

func (s *Server) changeIndex(w http.ResponseWriter, r *http.Request, c changeCtx, list []changeRow, next any, iq changeIndexQuery) error {
	ctx := r.Context()
	target := iq.target
	st, err := s.changeStore(ctx, c.eng, c.repo, false)
	if err != nil {
		return err
	}
	touched, err := s.loadTouched(ctx, c.repo, target)
	if err != nil {
		return err
	}
	rules, err := loadProtections(ctx, s.DB, c.repo)
	if err != nil {
		return err
	}
	tip := branchTip{}
	if st != nil {
		if tip, err = s.tipOf(ctx, st, target); err != nil {
			return err
		}
	}
	users := &userNames{q: s.DB, names: map[int64]labUser{}}
	rows := make([]changeIndexRow, 0, len(list))
	for _, ch := range list {
		row := changeIndexRow{ID: ch.ID, Target: ch.Target, Owner: users.of(ctx, ch.Owner), IsOwner: c.uid != 0 && c.uid == ch.Owner,
			Title: ch.Title, State: ch.State, Head: ch.Head, Saves: ch.Saves, CreatedAt: ch.CreatedAt, UpdatedAt: ch.UpdatedAt}
		paths := touched.byChange[ch.ID]
		row.Touched = len(paths)
		if len(paths) > changeIndexPaths {
			paths, row.PathsTruncated = paths[:changeIndexPaths], true
		}
		row.Paths = append([]string{}, paths...)
		if row.Status, err = s.indexStatus(ctx, st, c.repo, ch, tip, rules, touched); err != nil {
			return err
		}
		rows = append(rows, row)
	}
	summary, err := s.changeSummary(ctx, c.repo, target, touched, users, iq)
	if err != nil {
		return err
	}
	out := map[string]any{"changes": rows, "nextBefore": next, "summary": summary}
	if iq.touching != "" {
		out["touching"] = touched.matching(iq.touching)
	}
	if iq.path != "" {
		ids := append([]string{}, touched.byPath[iq.path]...)
		sort.Strings(ids)
		out["pathChanges"] = ids
	}
	return ok(w, out)
}

func (s *Server) indexStatus(ctx context.Context, st *changes.Store, repo Repo, ch changeRow, tip branchTip, rules []protection, touched touchedPaths) (changeIndexStatus, error) {
	out := changeIndexStatus{Blockers: []string{}, OverlapCount: touched.overlaps[ch.ID]}
	if st == nil {
		return out, nil
	}
	status, err := statusAt(ctx, st, ch, tip, rules)
	if err != nil {
		return out, err
	}
	if err := s.applyReviewBlockers(ctx, st, repo, ch, rules, status); err != nil {
		return out, err
	}
	if err := s.applyCheckBlockers(ctx, st, repo, ch, rules, status); err != nil {
		return out, err
	}
	out.UpToDate, out.Mergeable, out.ConflictCount, out.Landable, out.Blockers = status.UpToDate, status.Mergeable, len(status.Conflicts), status.Landable, status.Blockers
	out.RequiredChecks = status.RequiredChecks
	return out, nil
}

func (s *Server) changeSummary(ctx context.Context, repo Repo, target string, touched touchedPaths, users *userNames, iq changeIndexQuery) (changeIndexSummary, error) {
	out := changeIndexSummary{Target: target, Targets: []changeIndexTarget{}, Landed: []changeIndexLandedRow{}}
	out.Files, out.FilesNext = touched.sharedFiles(iq.files, iq.filesAfter)
	rows, err := s.DB.QueryContext(ctx, `SELECT target, COUNT(*) FROM changes WHERE repo_id=? AND tenant_id=? AND state='open' GROUP BY target ORDER BY target`, repo.ID, repo.TenantID)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var t changeIndexTarget
		if err := rows.Scan(&t.Target, &t.Open); err != nil {
			rows.Close()
			return out, err
		}
		if t.Target == target {
			out.Open = t.Open
		}
		out.Targets = append(out.Targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	hourAgo := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05.000Z")
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM changes WHERE repo_id=? AND tenant_id=? AND state='landed' AND target=? AND closed_at>=?`,
		repo.ID, repo.TenantID, target, hourAgo).Scan(&out.LandedLastHour); err != nil {
		return out, err
	}
	landed, err := s.DB.QueryContext(ctx, `SELECT id, title, owner_id, landed_commit, closed_at FROM changes WHERE repo_id=? AND tenant_id=? AND state='landed' AND target=?
		ORDER BY closed_at DESC, id DESC LIMIT ?`, repo.ID, repo.TenantID, target, changeIndexLanded)
	if err != nil {
		return out, err
	}
	var owners []int64
	for landed.Next() {
		var l changeIndexLandedRow
		var owner int64
		if err := landed.Scan(&l.ID, &l.Title, &owner, &l.LandedCommit, &l.ClosedAt); err != nil {
			landed.Close()
			return out, err
		}
		out.Landed, owners = append(out.Landed, l), append(owners, owner)
	}
	landed.Close()
	if err := landed.Err(); err != nil {
		return out, err
	}
	for i, owner := range owners {
		out.Landed[i].Owner = users.of(ctx, owner)
	}
	return out, nil
}

type cappedWriter struct {
	w        io.Writer
	bytes    int64
	lines    int
	exceeded bool
}

var errDiffTooLarge = errors.New("diff too large")

func (c *cappedWriter) Write(p []byte) (int, error) {
	c.bytes += int64(len(p))
	c.lines += bytes.Count(p, []byte{'\n'})
	if c.bytes > changeMaxDiffBytes || c.lines > changeMaxDiffLines {
		c.exceeded = true
		return 0, errDiffTooLarge
	}
	return c.w.Write(p)
}

type changeDiffs struct {
	mu       sync.Mutex
	ll       *list.List
	items    map[string]*list.Element
	inflight map[string]*changeDiffCall
	size     int64
}

type changeDiffEntry struct {
	key  string
	d    *diff.Diff
	size int64
}

type changeDiffCall struct {
	done chan struct{}
	d    *diff.Diff
	size int64
	err  error
}

func (c *changeDiffs) get(ctx context.Context, key string, compute func(context.Context) (*diff.Diff, int64, error)) (*diff.Diff, error) {
	c.mu.Lock()
	if c.items == nil {
		c.ll, c.items, c.inflight = list.New(), map[string]*list.Element{}, map[string]*changeDiffCall{}
	}
	if el, ok := c.items[key]; ok {
		c.ll.MoveToFront(el)
		c.mu.Unlock()
		return el.Value.(*changeDiffEntry).d, nil
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.d, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &changeDiffCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()
	call.d, call.size, call.err = compute(context.WithoutCancel(ctx))
	close(call.done)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inflight, key)
	if call.err != nil {
		return nil, call.err
	}
	c.items[key] = c.ll.PushFront(&changeDiffEntry{key: key, d: call.d, size: call.size})
	c.size += call.size
	for c.size > changeDiffCacheBytes && c.ll.Len() > 1 {
		old := c.ll.Back()
		e := old.Value.(*changeDiffEntry)
		c.ll.Remove(old)
		delete(c.items, e.key)
		c.size -= e.size
	}
	return call.d, nil
}

func diffCharge(raw int64, lines int) int64 {
	return raw + int64(lines)*int64(unsafe.Sizeof(diff.Line{})) + 4096
}

func (s *Server) changeDiff(ctx context.Context, c changeCtx, st *changes.Store, ch changeRow) (*diff.Diff, error) {
	return c.eng.diffs.get(ctx, repoCacheKey(c.repo)+":"+ch.Base+".."+ch.Head, func(ctx context.Context) (*diff.Diff, int64, error) {
		ctx, cancel := context.WithTimeout(ctx, browseTimeout)
		defer cancel()
		pr, pw := io.Pipe()
		out := &cappedWriter{w: pw}
		errc := make(chan error, 1)
		go func() {
			err := (&gitx.Mirror{Dir: st.Dir}).Diff(ctx, ch.Base, ch.Head, out)
			pw.CloseWithError(err)
			errc <- err
		}()
		d, perr := diff.Parse(pr)
		pr.Close()
		err := <-errc
		switch {
		case out.exceeded:
			return nil, 0, errReason(413, "too_large", nil, "the change's diff is larger than %d MiB or %d lines", changeMaxDiffBytes>>20, changeMaxDiffLines)
		case err != nil:
			return nil, 0, err
		case perr != nil:
			return nil, 0, perr
		}
		d.From, d.To = ch.Base, ch.Head
		return d, diffCharge(out.bytes, out.lines), nil
	})
}

func (s *Server) changeAtHead(r *http.Request) (changeCtx, *changes.Store, changeRow, error) {
	c, st, ch, err := s.openChange(r, permRead)
	if err != nil {
		return c, st, ch, err
	}
	if head := r.URL.Query().Get("head"); head != "" && head != ch.Head {
		return c, st, ch, errStaleHead(ch, head)
	}
	return c, st, ch, nil
}

func (s *Server) getChangeDiff(w http.ResponseWriter, r *http.Request) error {
	c, st, ch, err := s.changeAtHead(r)
	if err != nil {
		return err
	}
	d, err := s.changeDiff(r.Context(), c, st, ch)
	if err != nil {
		return err
	}
	return ok(w, diffManifest(d, ch.Base, ch.Head, r.URL.Query().Get("lines") == "1"))
}

func (s *Server) getChangeHunks(w http.ResponseWriter, r *http.Request) error {
	c, st, ch, err := s.changeAtHead(r)
	if err != nil {
		return err
	}
	ids := strings.Split(r.URL.Query().Get("ids"), ",")
	if len(ids) > changeMaxHunksPerCall {
		return errReason(400, "invalid_input", nil, "at most %d hunks per request", changeMaxHunksPerCall)
	}
	d, err := s.changeDiff(r.Context(), c, st, ch)
	if err != nil {
		return err
	}
	out := map[string][]diff.Line{}
	for _, id := range ids {
		if h := d.Hunk(id); h != nil {
			out[id] = h.Lines
		}
	}
	return ok(w, out)
}
