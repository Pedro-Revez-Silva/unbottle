package api

import (
	"archive/tar"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
)

const (
	changeMaxListing      = 100000
	changeMaxExportPaths  = 100000
	changeMaxExportFile   = 64 << 20
	changeMaxExportBytes  = 8 << 30
	changeExportTimeout   = 10 * time.Minute
	changeMaxMergedText   = maxBlobText
	changeMaxMergedBudget = changeMaxReadBytes
)

type treeWalk struct {
	ctx   context.Context
	st    *changes.Store
	trees int
	out   []treeEntryOut
}

func newTreeWalk(ctx context.Context, st *changes.Store) *treeWalk {
	return &treeWalk{ctx: ctx, st: st, out: []treeEntryOut{}}
}

func (w *treeWalk) walk(oid, prefix string) (bool, error) {
	if err := w.ctx.Err(); err != nil {
		return false, err
	}
	w.trees++
	if w.trees > changeMaxListing {
		return true, nil
	}
	es, err := w.st.ReadTree(w.ctx, oid)
	if err != nil {
		return false, err
	}
	for _, e := range es {
		p := path.Join(prefix, e.Name)
		if e.IsTree() {
			truncated, err := w.walk(e.OID, p)
			if err != nil || truncated {
				return truncated, err
			}
			continue
		}
		if len(w.out) >= changeMaxListing {
			return true, nil
		}
		w.out = append(w.out, treeEntryOut{Name: e.Name, Path: p, Type: e.Kind(), Mode: e.Mode, OID: e.OID})
	}
	return false, nil
}

func exportRoots(raw []string) ([]string, []string, error) {
	seen := make(map[string]bool, len(raw))
	var all []string
	for _, r := range raw {
		p, err := cleanPath(r)
		if err != nil {
			return nil, nil, errReason(400, "invalid_path", map[string]any{"path": r}, "invalid path %q", r)
		}
		if !seen[p] {
			seen[p] = true
			all = append(all, p)
		}
	}
	sort.Strings(all)
	var roots []string
	for _, p := range all {
		if !coveredBy(p, seen) {
			roots = append(roots, p)
		}
	}
	return all, roots, nil
}

func coveredBy(p string, set map[string]bool) bool {
	if p == "" {
		return false
	}
	if set[""] {
		return true
	}
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if set[d] {
			return true
		}
	}
	return false
}

type changeExportIn struct {
	At       string   `json:"at"`
	Revision string   `json:"revision"`
	Paths    []string `json:"paths"`
}

func (s *Server) exportChange(w http.ResponseWriter, r *http.Request) error {
	_, st, ch, err := s.openChange(r, permRead)
	if err != nil {
		return err
	}
	var in changeExportIn
	if err := changeDecode(w, r, changeMaxRequestBytes, &in); err != nil {
		return err
	}
	if len(in.Paths) == 0 || len(in.Paths) > changeMaxExportPaths {
		return errReason(400, "invalid_input", nil, "give 1 to %d paths (\"\" for everything)", changeMaxExportPaths)
	}
	ctx, cancel := context.WithTimeout(r.Context(), changeExportTimeout)
	defer cancel()
	rev, err := s.changeRevision(ctx, st, ch, in.At)
	if err != nil {
		return err
	}
	if in.Revision != "" && in.Revision != rev {
		return errReason(409, "revision_moved", map[string]any{"revision": rev}, "%s is now at %.12s, not %.12s", atName(in.At), rev, in.Revision)
	}
	tree, err := st.TreeOf(ctx, rev)
	if err != nil {
		return err
	}
	all, roots, err := exportRoots(in.Paths)
	if err != nil {
		return err
	}
	var missing []string
	for i, p := range all {
		if i%1000 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := st.Lookup(ctx, tree, p); errors.Is(err, changes.ErrNotFound) {
			missing = append(missing, p)
		} else if err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		if len(missing) > 100 {
			missing = missing[:100]
		}
		return errReason(404, "path_not_found", map[string]any{"paths": missing}, "%s doesn't exist at %.12s", missing[0], rev)
	}
	walk := newTreeWalk(ctx, st)
	for _, p := range roots {
		e, err := st.Lookup(ctx, tree, p)
		if err != nil {
			return err
		}
		if e.IsTree() {
			truncated, err := walk.walk(e.OID, p)
			if err != nil {
				return err
			}
			if truncated {
				return errReason(413, "too_large", map[string]any{"limit": changeMaxListing}, "the selection holds more than %d files or directories", changeMaxListing)
			}
		} else {
			walk.out = append(walk.out, treeEntryOut{Name: path.Base(p), Path: p, Type: e.Kind(), Mode: e.Mode, OID: e.OID})
		}
		if len(walk.out) > changeMaxListing {
			return errReason(413, "too_large", map[string]any{"limit": changeMaxListing}, "the selection holds more than %d files or directories", changeMaxListing)
		}
	}
	entries := walk.out

	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Unbottle-Revision", rev)
	w.Header().Set("Unbottle-Files", strconv.Itoa(len(entries)))
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(changeExportTimeout))
	w.WriteHeader(http.StatusOK)
	tw := tar.NewWriter(w)
	budget := int64(changeMaxExportBytes)
	for _, e := range entries {
		if err := s.exportEntry(ctx, st, tw, e, &budget); err != nil {
			slog.WarnContext(ctx, "change export stopped", "change", ch.ID, "path", e.Path, "err", err)
			panic(http.ErrAbortHandler)
		}
	}
	if err := tw.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

func atName(at string) string {
	if at == "" {
		return "head"
	}
	return at
}

func (s *Server) exportEntry(ctx context.Context, st *changes.Store, tw *tar.Writer, e treeEntryOut, budget *int64) error {
	hdr := &tar.Header{Name: e.Path, Typeflag: tar.TypeReg, Mode: 0o644, Format: tar.FormatPAX,
		PAXRecords: map[string]string{"UNBOTTLE.oid": e.OID, "UNBOTTLE.mode": e.Mode}}
	skip := func(reason string) error {
		hdr.PAXRecords["UNBOTTLE.skipped"] = reason
		return tw.WriteHeader(hdr)
	}
	switch e.Type {
	case "symlink", "submodule":
		return skip(e.Type)
	}
	if e.Mode == changes.ModeExecutable {
		hdr.Mode = 0o755
	}
	info, err := st.Info(ctx, e.OID)
	if err != nil {
		return err
	}
	if info.Size > changeMaxExportFile {
		hdr.PAXRecords["UNBOTTLE.size"] = strconv.FormatInt(info.Size, 10)
		return skip("too_large")
	}
	if *budget -= info.Size; *budget < 0 {
		return errors.New("the export is larger than the per-request limit")
	}
	_, data, err := st.ReadObject(ctx, e.OID, changeMaxExportFile)
	if err != nil {
		return err
	}
	hdr.Size = int64(len(data))
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = tw.Write(data)
	return err
}

type conflictSideOut struct {
	Type string `json:"type"`
	Mode string `json:"mode"`
	OID  string `json:"oid"`
}

type conflictMergedOut struct {
	conflictSideOut
	Size      int64   `json:"size"`
	Text      *string `json:"text,omitempty"`
	Truncated bool    `json:"truncated"`
}

type changeConflictOut struct {
	Path   string             `json:"path"`
	Base   *conflictSideOut   `json:"base"`
	Head   *conflictSideOut   `json:"head"`
	Target *conflictSideOut   `json:"target"`
	Merged *conflictMergedOut `json:"merged"`
}

func (s *Server) getChangeConflicts(w http.ResponseWriter, r *http.Request) error {
	_, st, ch, err := s.openChange(r, permRead)
	if err != nil {
		return err
	}
	if ch.State != "open" {
		return errChangeClosed(ch)
	}
	ctx, cancel := context.WithTimeout(r.Context(), browseTimeout)
	defer cancel()
	tip, err := st.Tip(ctx, ch.Target)
	if errors.Is(err, changes.ErrNotFound) {
		return errReason(409, "target_not_found", nil, "branch %s doesn't exist", ch.Target)
	}
	if err != nil {
		return err
	}
	out := map[string]any{"base": ch.Base, "head": ch.Head, "tip": tip, "upToDate": tip == ch.Base, "conflicts": []changeConflictOut{}, "truncated": false}
	if tip == ch.Base {
		return ok(w, out)
	}
	res, err := st.Merge(ctx, ch.Base, tip, ch.Head, changeMaxConflicts)
	if err != nil {
		return err
	}
	if res.Clean {
		return ok(w, out)
	}
	trees := map[string]string{}
	for name, commit := range map[string]string{"base": ch.Base, "head": ch.Head, "target": tip} {
		if trees[name], err = st.TreeOf(ctx, commit); err != nil {
			return err
		}
	}
	side := func(tree, p string) (*conflictSideOut, error) {
		e, err := st.Lookup(ctx, tree, p)
		if errors.Is(err, changes.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &conflictSideOut{Type: e.Kind(), Mode: e.Mode, OID: e.OID}, nil
	}
	labels := strings.NewReplacer(
		"<<<<<<< "+tip, "<<<<<<< target "+ch.Target+" at "+tip[:12],
		"||||||| "+ch.Base, "||||||| base "+ch.Base[:12],
		">>>>>>> "+ch.Head, ">>>>>>> change "+ch.ID+" at "+ch.Head[:12],
	)
	budget := int64(changeMaxMergedBudget)
	list := make([]changeConflictOut, 0, len(res.Conflicts))
	for _, p := range res.Conflicts {
		c := changeConflictOut{Path: p}
		if c.Base, err = side(trees["base"], p); err != nil {
			return err
		}
		if c.Head, err = side(trees["head"], p); err != nil {
			return err
		}
		if c.Target, err = side(trees["target"], p); err != nil {
			return err
		}
		m, err := side(res.Tree, p)
		if err != nil {
			return err
		}
		if m != nil {
			c.Merged = &conflictMergedOut{conflictSideOut: *m}
			if m.Type == "blob" {
				if err := s.mergedText(ctx, st, c.Merged, labels, &budget); err != nil {
					return err
				}
			}
		}
		list = append(list, c)
	}
	out["conflicts"], out["truncated"] = list, res.Truncated
	return ok(w, out)
}

func (s *Server) mergedText(ctx context.Context, st *changes.Store, m *conflictMergedOut, labels *strings.Replacer, budget *int64) error {
	info, err := st.Info(ctx, m.OID)
	if err != nil {
		return err
	}
	m.Size = info.Size
	if info.Size > changeMaxMergedText || info.Size > *budget {
		m.Truncated = true
		return nil
	}
	_, data, err := st.ReadObject(ctx, m.OID, changeMaxMergedText)
	if err != nil {
		return err
	}
	*budget -= int64(len(data))
	if !isText(data) {
		return nil
	}
	lines := strings.SplitAfter(string(data), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "<<<<<<< ") || strings.HasPrefix(l, "||||||| ") || strings.HasPrefix(l, ">>>>>>> ") {
			lines[i] = labels.Replace(l)
		}
	}
	t := strings.Join(lines, "")
	m.Text = &t
	return nil
}
