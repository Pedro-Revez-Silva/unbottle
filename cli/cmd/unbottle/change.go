package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const changeUsage = `unbottle change — work on a change from an ordinary directory (add -json to any command for JSON output)

  unbottle change create <repo> -title T [-description D] [-target B]
  unbottle change ls <repo> <change> [path] [-at head|base|target] [-r]
  unbottle change cat <repo> <change> <path> [-at head|base|target]
  unbottle change checkout <repo> <change> <dir> [paths or globs...]
  unbottle change add-paths <dir> <paths or globs...>
  unbottle change status <dir> [-full]
  unbottle change save <dir> [-m message] [-include path]... [-full]
  unbottle change watch <dir> [-interval 1s] [-settle 2s] [-poll 3s] [-include path]...
  unbottle change sync <dir> [-allow-markers] [-abort]
  unbottle change land <dir>
  unbottle change abandon <dir>
`

var chJSON bool
var chOut io.Writer = os.Stdout

func changeMain(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" {
		fmt.Fprint(os.Stderr, changeUsage)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmds := map[string]func(context.Context, []string) error{
		"create": chCreate, "ls": chLs, "cat": chCat, "checkout": chCheckout, "add-paths": chAddPaths,
		"status": chStatusCmd, "save": chSaveCmd, "watch": chWatchCmd, "sync": chSyncCmd, "land": chLandCmd, "abandon": chAbandonCmd,
	}
	fn := cmds[args[0]]
	if fn == nil {
		fmt.Fprint(os.Stderr, changeUsage)
		return fmt.Errorf("unknown command %q", args[0])
	}
	return fn(ctx, args[1:])
}

func changeFail(err error) {
	if chJSON {
		out := map[string]any{"error": err.Error()}
		var ae *chAPIError
		var ce *chErr
		switch {
		case errors.As(err, &ae):
			for k, v := range ae.Body {
				out[k] = v
			}
			out["error"], out["reason"], out["status"] = ae.Message, ae.Reason, ae.Status
		case errors.As(err, &ce):
			out["reason"] = ce.Reason
			for k, v := range ce.Details {
				out[k] = v
			}
		}
		b, _ := json.Marshal(out)
		fmt.Fprintln(chOut, string(b))
	}
	fmt.Fprintln(os.Stderr, "unbottle:", err)
	os.Exit(1)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func chFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("change "+name, flag.ContinueOnError)
	fs.BoolVar(&chJSON, "json", chJSON, "JSON output")
	fs.SetOutput(os.Stderr)
	return fs
}

func chParse(fs *flag.FlagSet, args []string, min, max int, use string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos, args = append(pos, args[0]), args[1:]
	}
	if len(pos) < min || (max >= 0 && len(pos) > max) {
		return nil, chFail("usage", nil, "usage: unbottle change %s", use)
	}
	return pos, nil
}

func emit(v any, human func(w io.Writer)) error {
	if chJSON {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(chOut, string(b))
		return err
	}
	human(chOut)
	return nil
}

func short(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

func describeStatus(w io.Writer, ch *chChange) {
	if ch.State != "open" || ch.Status == nil {
		fmt.Fprintf(w, "server: %s", ch.State)
		if ch.LandedCommit != "" {
			fmt.Fprintf(w, " as %s", short(ch.LandedCommit))
		}
		fmt.Fprintln(w)
		return
	}
	s := ch.Status
	var parts []string
	switch {
	case !s.TargetExists:
		parts = append(parts, "target "+ch.Target+" doesn't exist")
	case s.Mergeable:
		parts = append(parts, "merges cleanly onto "+ch.Target)
	default:
		parts = append(parts, fmt.Sprintf("CONFLICTS with %s in %s", ch.Target, strings.Join(s.Conflicts, ", ")))
	}
	if !s.UpToDate {
		parts = append(parts, ch.Target+" moved to "+short(s.Tip))
	}
	if s.Landable {
		parts = append(parts, "landable")
	} else {
		parts = append(parts, "not landable ("+strings.Join(s.Blockers, ", ")+")")
	}
	fmt.Fprintf(w, "server: %s\n", strings.Join(parts, "; "))
	for _, o := range s.Overlaps {
		fmt.Fprintf(w, "  overlaps %s %q by %s on %s\n", o.Change, o.Title, o.Owner.Name, strings.Join(o.Paths, ", "))
	}
}

func chCreate(ctx context.Context, args []string) error {
	fs := chFlags("create")
	title := fs.String("title", "", "title")
	desc := fs.String("description", "", "description")
	target := fs.String("target", "", "target branch (default: the repository's default branch)")
	pos, err := chParse(fs, args, 1, 1, "create <repo> -title T [-description D] [-target B]")
	if err != nil {
		return err
	}
	if *title == "" {
		return chFail("usage", nil, "-title is required")
	}
	api := newAPI(base)
	var ch chChange
	if err := api.call(ctx, "POST", api.repoPath(pos[0]), map[string]any{"title": *title, "description": *desc, "target": *target}, &ch); err != nil {
		return err
	}
	return emit(ch, func(w io.Writer) {
		fmt.Fprintf(w, "%s %q on %s at %s\n", ch.ID, ch.Title, ch.Target, short(ch.Head))
		fmt.Fprintf(w, "next: unbottle change checkout %s %s <dir>\n", pos[0], ch.ID)
	})
}

func chLs(ctx context.Context, args []string) error {
	fs := chFlags("ls")
	at := fs.String("at", "head", "head, base or target")
	rec := fs.Bool("r", false, "every file below the path")
	pos, err := chParse(fs, args, 2, 3, "ls <repo> <change> [path] [-at head|base|target] [-r]")
	if err != nil {
		return err
	}
	p := ""
	if len(pos) == 3 {
		p = pos[2]
	}
	api := newAPI(base)
	l, err := api.listing(ctx, pos[0], pos[1], *at, p, *rec)
	if err != nil {
		return err
	}
	return emit(l, func(w io.Writer) {
		for _, e := range l.Entries {
			name := e.Path
			if e.Type == "tree" {
				name += "/"
			}
			note := ""
			if e.Type == "symlink" || e.Type == "submodule" {
				note = "  (" + e.Type + ", listed but never checked out)"
			}
			fmt.Fprintf(w, "%s %-9s %s  %s%s\n", e.Mode, e.Type, short(e.OID), name, note)
		}
	})
}

func chCat(ctx context.Context, args []string) error {
	fs := chFlags("cat")
	at := fs.String("at", "head", "head, base or target")
	pos, err := chParse(fs, args, 3, 3, "cat <repo> <change> <path> [-at head|base|target]")
	if err != nil {
		return err
	}
	api := newAPI(base)
	found := false
	err = api.export(ctx, pos[0], pos[1], *at, "", []string{pos[2]}, func(x chExported) error {
		if x.Skipped != "" {
			return chFail("not_a_file", map[string]any{"path": x.Path, "kind": x.Skipped}, "%s is a %s, which cat doesn't print", x.Path, x.Skipped)
		}
		if x.Path != strings.Trim(path.Clean(pos[2]), "/") {
			return chFail("not_a_file", map[string]any{"path": pos[2]}, "%s is a directory; list it with: unbottle change ls", pos[2])
		}
		found = true
		if chJSON {
			out := map[string]any{"path": x.Path, "mode": x.Mode, "oid": x.OID, "size": len(x.Data)}
			if utf8.Valid(x.Data) {
				out["text"] = string(x.Data)
			} else {
				out["contentBase64"] = base64.StdEncoding.EncodeToString(x.Data)
			}
			return emit(out, nil)
		}
		_, err := chOut.Write(x.Data)
		return err
	})
	if err == nil && !found {
		err = chFail("not_a_file", map[string]any{"path": pos[2]}, "%s is a directory; list it with: unbottle change ls", pos[2])
	}
	return err
}

func selectPaths(tree map[string]chEntry, patterns []string) (map[string]bool, []string, error) {
	sel := map[string]bool{}
	var unmatched []string
	for _, raw := range patterns {
		pat := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(raw)), "/")
		if pat == "" {
			for p := range tree {
				sel[p] = true
			}
			continue
		}
		var re *regexp.Regexp
		if strings.ContainsAny(pat, "*?") {
			re = regexp.MustCompile("^" + globRegexp(pat) + "$")
		} else if strings.ContainsAny(pat, "[]\\") {
			return nil, nil, chFail("usage", map[string]any{"pattern": raw}, "%q: only *, ? and ** are supported in path patterns", raw)
		}
		n := 0
		for p := range tree {
			if matchSelection(p, pat, re) {
				sel[p] = true
				n++
			}
		}
		if n == 0 {
			unmatched = append(unmatched, raw)
		}
	}
	return sel, unmatched, nil
}

func matchSelection(p, pat string, re *regexp.Regexp) bool {
	for cand := p; cand != "."; cand = path.Dir(cand) {
		if re != nil && re.MatchString(byteRunes(cand)) || re == nil && cand == pat {
			return true
		}
	}
	return false
}

type chUpdateOp struct {
	Path   string   `json:"path"`
	Want   *chEntry `json:"want,omitempty"`
	Expect *chLocal `json:"expect,omitempty"`
}

type chUpdate struct {
	Head     string             `json:"head"`
	Base     string             `json:"base"`
	Revision string             `json:"revision"`
	Tree     map[string]chEntry `json:"tree"`
	Ops      []chUpdateOp       `json:"ops"`
}

type chUpdateResult struct {
	Written []string          `json:"written"`
	Deleted []string          `json:"deleted"`
	Removed []string          `json:"removed"`
	Skipped map[string]string `json:"skipped"`
}

func (d *chDir) checkLocal(op chUpdateOp, full bool) (bool, error) {
	if op.Want != nil {
		if info, err := d.root.Lstat(op.Path); err == nil && info.Mode().IsRegular() && localMode(info) == op.Want.Mode {
			if cur, _, err := d.record(op.Path); err == nil && cur.OID == op.Want.OID {
				return true, nil
			}
		}
	}
	if op.Expect == nil {
		_, err := d.root.Lstat(op.Path)
		if absent(err) {
			return false, nil
		}
		return false, chFail("dirty", map[string]any{"paths": []string{op.Path}}, "%s exists in the directory but was never brought down; move it away first", op.Path)
	}
	if _, err := d.root.Lstat(op.Path); absent(err) && op.Want != nil && d.obstruction(op.Path) == "" {
		return false, nil
	}
	same, err := d.unchanged(op.Path, *op.Expect, full)
	if err != nil {
		return false, err
	}
	if !same {
		return false, chFail("dirty", map[string]any{"paths": []string{op.Path}}, "%s has unsaved local edits; save them or move them away first", op.Path)
	}
	return false, nil
}

func (d *chDir) precheck(ops []chUpdateOp) error {
	var dirty []string
	for _, op := range ops {
		if _, err := d.checkLocal(op, false); err != nil {
			if reasonOf(err) != "dirty" {
				return err
			}
			dirty = append(dirty, op.Path)
		}
	}
	if len(dirty) > 0 {
		sort.Strings(dirty)
		return chFail("dirty", map[string]any{"paths": dirty}, "nothing was changed: these files have unsaved local edits (or are in the way) and would be overwritten: %s", strings.Join(dirty, ", "))
	}
	return nil
}

func (d *chDir) runUpdate(ctx context.Context, api *chAPI, u *chUpdate) (*chUpdateResult, error) {
	if err := d.writeMeta(chUpdateJournal, u); err != nil {
		return nil, err
	}
	for _, op := range u.Ops {
		if err := d.restoreHeld(op.Path); err != nil {
			return nil, err
		}
	}
	res := &chUpdateResult{Skipped: map[string]string{}}
	present := d.St.Present
	sort.Slice(u.Ops, func(i, j int) bool { return u.Ops[i].Path < u.Ops[j].Path })
	for _, op := range u.Ops {
		if op.Want != nil {
			continue
		}
		if _, err := d.root.Lstat(op.Path); absent(err) {
			delete(present, op.Path)
			continue
		}
		if err := d.takeAway(op.Path, *op.Expect); err != nil {
			return nil, err
		}
		delete(present, op.Path)
		res.Deleted = append(res.Deleted, op.Path)
	}
	need := map[string]chUpdateOp{}
	for _, op := range u.Ops {
		if op.Want == nil {
			continue
		}
		done, err := d.checkLocal(op, false)
		if err != nil {
			return nil, err
		}
		if done {
			rec, _, err := d.record(op.Path)
			if err != nil {
				return nil, err
			}
			present[op.Path] = rec
			continue
		}
		need[op.Path] = op
	}
	if len(need) > 0 {
		paths := sortedKeys(need)
		blobs := 0
		for _, e := range u.Tree {
			if e.Type == "blob" {
				blobs++
			}
		}
		if len(need) == blobs {
			paths = []string{""}
		}
		err := api.export(ctx, d.St.Repo, d.St.Change, "head", u.Revision, paths, func(x chExported) error {
			op, ok := need[x.Path]
			if !ok {
				return nil
			}
			delete(need, x.Path)
			done, err := d.checkLocal(op, true)
			if err != nil {
				return err
			}
			if x.Skipped != "" {
				res.Skipped[x.Path] = x.Skipped
				if op.Expect != nil {
					if err := d.takeAway(x.Path, *op.Expect); err != nil {
						return err
					}
					delete(present, x.Path)
					res.Removed = append(res.Removed, x.Path)
				}
				return nil
			}
			if done {
				rec, _, err := d.record(x.Path)
				present[x.Path] = rec
				return err
			}
			var rec chLocal
			if op.Expect != nil {
				rec, err = d.swapIn(x.Path, x.Data, op.Want.Mode, *op.Expect)
			} else {
				rec, err = d.writeFile(x.Path, x.Data, op.Want.Mode, true)
			}
			if err != nil {
				return err
			}
			present[x.Path] = rec
			res.Written = append(res.Written, x.Path)
			return nil
		})
		if reasonOf(err) == "revision_moved" {
			err = chFail("revision_moved", map[string]any{"revision": u.Revision}, "the change moved on the server while this directory was being updated to %s; another writer is saving it", short(u.Revision))
		}
		if err != nil {
			d.saveState()
			return nil, err
		}
		if len(need) > 0 {
			d.saveState()
			return nil, chFail("incomplete_download", map[string]any{"paths": sortedKeys(need)}, "the server didn't send %d file(s); run the command again to resume", len(need))
		}
	}
	d.St.Tree, d.St.Head, d.St.Base = u.Tree, u.Head, u.Base
	for p, why := range res.Skipped {
		d.St.Skipped[p] = why
	}
	for p := range d.St.Skipped {
		if _, ok := u.Tree[p]; !ok {
			delete(d.St.Skipped, p)
		}
	}
	if err := d.saveState(); err != nil {
		return nil, err
	}
	d.meta.Remove(chUpdateJournal)
	return res, nil
}

func (d *chDir) resumeUpdate(ctx context.Context, api *chAPI) (bool, error) {
	if !d.hasMeta(chUpdateJournal) {
		return false, nil
	}
	var u chUpdate
	if err := d.readMeta(chUpdateJournal, &u); err != nil {
		return false, err
	}
	_, err := d.runUpdate(ctx, api, &u)
	return true, err
}

func planUpdate(d *chDir, newTree map[string]chEntry, partial bool) []chUpdateOp {
	var ops []chUpdateOp
	old := d.St.Tree
	for _, p := range sortedKeys(d.St.Present) {
		rec := d.St.Present[p]
		e, ok := newTree[p]
		switch {
		case !ok || e.Type != "blob":
			r := rec
			ops = append(ops, chUpdateOp{Path: p, Expect: &r})
		case e.OID != old[p].OID || e.Mode != old[p].Mode || e.OID != rec.OID || e.Mode != rec.Mode:
			r, want := rec, e
			ops = append(ops, chUpdateOp{Path: p, Want: &want, Expect: &r})
		}
	}
	add := func(p string) {
		e := newTree[p]
		if _, present := d.St.Present[p]; present || e.Type != "blob" || reserved(p) {
			return
		}
		want := e
		ops = append(ops, chUpdateOp{Path: p, Want: &want})
	}
	if !partial {
		for p := range newTree {
			add(p)
		}
	} else {
		seen := map[string]bool{}
		for p := range d.St.Present {
			if _, ok := newTree[p]; !ok {
				continue
			}
			for _, g := range ignoreFilesFor(p) {
				if _, ok := newTree[g]; ok && !seen[g] {
					seen[g] = true
					add(g)
				}
			}
		}
	}
	return ops
}

func (d *chDir) settle(ctx context.Context, api *chAPI) error {
	if _, err := d.replayWrite(ctx, api); err != nil {
		return err
	}
	_, err := d.resumeUpdate(ctx, api)
	return err
}

func dirCommand(ctx context.Context, dir string, fn func(d *chDir, api *chAPI) error) error {
	d, err := openDir(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.lock(); err != nil {
		return err
	}
	defer d.unlock()
	if err := d.reload(); err != nil {
		return err
	}
	api := newAPI(d.St.Server)
	if err := d.settle(ctx, api); err != nil {
		return err
	}
	return fn(d, api)
}

func chCheckout(ctx context.Context, args []string) error {
	fs := chFlags("checkout")
	pos, err := chParse(fs, args, 3, -1, "checkout <repo> <change> <dir> [paths or globs...]")
	if err != nil {
		return err
	}
	api := newAPI(base)
	start := time.Now()
	ch, err := api.getChange(ctx, pos[0], pos[1])
	if err != nil {
		return err
	}
	tree, rev, err := api.tree(ctx, pos[0], ch.ID, "head")
	if err != nil {
		return err
	}
	patterns := pos[3:]
	sel := map[string]bool{}
	for p := range tree {
		sel[p] = true
	}
	if len(patterns) > 0 {
		var unmatched []string
		if sel, unmatched, err = selectPaths(tree, patterns); err != nil {
			return err
		}
		if len(unmatched) > 0 {
			return chFail("no_match", map[string]any{"patterns": unmatched}, "nothing in %s matches %s", ch.ID, strings.Join(unmatched, ", "))
		}
		for p := range sel {
			for _, g := range ignoreFilesFor(p) {
				if e, ok := tree[g]; ok && e.Type == "blob" {
					sel[g] = true
				}
			}
		}
	}
	d, err := createDir(pos[2])
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.lock(); err != nil {
		return err
	}
	defer d.unlock()
	d.St = &chState{Version: chVersion, Server: api.server, Repo: pos[0], Change: ch.ID, Target: ch.Target, Title: ch.Title, State: ch.State,
		Base: ch.Base, Head: rev, Partial: len(patterns) > 0, Tree: tree, Present: map[string]chLocal{}, Skipped: map[string]string{}}
	var ops []chUpdateOp
	for _, p := range sortedKeys(sel) {
		e := tree[p]
		switch {
		case reserved(p):
			d.St.Skipped[p] = "reserved"
		case e.Type != "blob":
			d.St.Skipped[p] = e.Type
		default:
			want := e
			ops = append(ops, chUpdateOp{Path: p, Want: &want})
		}
	}
	if err := d.saveState(); err != nil {
		return err
	}
	res, err := d.runUpdate(ctx, api, &chUpdate{Head: rev, Base: ch.Base, Revision: rev, Tree: tree, Ops: ops})
	if err != nil {
		return err
	}
	out := map[string]any{"dir": d.Dir, "change": ch, "head": rev, "files": len(d.St.Present), "treeFiles": len(tree), "partial": d.St.Partial,
		"skipped": d.St.Skipped, "requests": api.requests.Load(), "seconds": time.Since(start).Seconds()}
	return emit(out, func(w io.Writer) {
		fmt.Fprintf(w, "checked out %s %q into %s at %s: %d of %d files\n", ch.ID, ch.Title, d.shown(), short(rev), len(d.St.Present), len(tree))
		printSkipped(w, d.St.Skipped, res)
		describeStatus(w, ch)
	})
}

func printSkipped(w io.Writer, skipped map[string]string, res *chUpdateResult) {
	if res != nil {
		for _, p := range res.Removed {
			fmt.Fprintf(w, "  removed %s: its new version is larger than the server sends (64 MiB), so the old copy here was taken away\n", p)
		}
	}
	for _, p := range sortedKeys(skipped) {
		why := skipped[p]
		switch why {
		case "symlink", "submodule":
			why = why + " in the change; listed by ls, not checked out"
		case "too_large":
			why = "larger than the server sends (64 MiB)"
		case "reserved":
			why = "uses this client's metadata folder name"
		}
		fmt.Fprintf(w, "  skipped %s: %s\n", p, why)
	}
}

func chAddPaths(ctx context.Context, args []string) error {
	fs := chFlags("add-paths")
	pos, err := chParse(fs, args, 2, -1, "add-paths <dir> <paths or globs...>")
	if err != nil {
		return err
	}
	return dirCommand(ctx, pos[0], func(d *chDir, api *chAPI) error {
		if err := d.checkServerHead(ctx, api); err != nil {
			return err
		}
		sel, unmatched, err := selectPaths(d.St.Tree, pos[1:])
		if err != nil {
			return err
		}
		if len(unmatched) > 0 {
			return chFail("no_match", map[string]any{"patterns": unmatched}, "nothing in %s matches %s", d.St.Change, strings.Join(unmatched, ", "))
		}
		for p := range sel {
			for _, g := range ignoreFilesFor(p) {
				if e, ok := d.St.Tree[g]; ok && e.Type == "blob" {
					sel[g] = true
				}
			}
		}
		var ops []chUpdateOp
		for _, p := range sortedKeys(sel) {
			e := d.St.Tree[p]
			if _, present := d.St.Present[p]; present {
				continue
			}
			switch {
			case reserved(p):
				d.St.Skipped[p] = "reserved"
			case e.Type != "blob":
				d.St.Skipped[p] = e.Type
			default:
				want := e
				ops = append(ops, chUpdateOp{Path: p, Want: &want})
			}
		}
		if err := d.precheck(ops); err != nil {
			return err
		}
		res, err := d.runUpdate(ctx, api, &chUpdate{Head: d.St.Head, Base: d.St.Base, Revision: d.St.Head, Tree: d.St.Tree, Ops: ops})
		if err != nil {
			return err
		}
		out := map[string]any{"dir": d.Dir, "added": res.Written, "skipped": res.Skipped, "files": len(d.St.Present), "treeFiles": len(d.St.Tree)}
		return emit(out, func(w io.Writer) {
			fmt.Fprintf(w, "brought down %d file(s); %d of %d files present\n", len(res.Written), len(d.St.Present), len(d.St.Tree))
			printSkipped(w, res.Skipped, res)
		})
	})
}

func (d *chDir) checkServerHead(ctx context.Context, api *chAPI) error {
	ch, err := api.getChange(ctx, d.St.Repo, d.St.Change)
	if err != nil {
		return err
	}
	d.St.State = ch.State
	if ch.Head != d.St.Head {
		return chFail("head_moved", map[string]any{"head": ch.Head, "dirHead": d.St.Head},
			"the change is at %s on the server but this directory reflects %s; someone else saved it (one writer per change)", short(ch.Head), short(d.St.Head))
	}
	return nil
}

func (d *chDir) fetchIgnoreFiles(ctx context.Context, api *chAPI, s *chScan) (bool, error) {
	var cands []string
	cands = append(cands, s.Added...)
	cands = append(cands, s.Ignored...)
	for _, h := range s.Held {
		cands = append(cands, h.Path)
	}
	missing := d.missingIgnoreFiles(cands)
	if len(missing) == 0 {
		return false, nil
	}
	var ops []chUpdateOp
	for _, g := range missing {
		want := d.St.Tree[g]
		ops = append(ops, chUpdateOp{Path: g, Want: &want})
	}
	if _, err := d.runUpdate(ctx, api, &chUpdate{Head: d.St.Head, Base: d.St.Base, Revision: d.St.Head, Tree: d.St.Tree, Ops: ops}); err != nil {
		return false, err
	}
	return true, nil
}

func (d *chDir) scanFresh(ctx context.Context, api *chAPI, full bool, include map[string]bool) (*chScan, error) {
	s, err := d.scan(full, include)
	if err != nil {
		return nil, err
	}
	fetched, err := d.fetchIgnoreFiles(ctx, api, s)
	if err != nil || !fetched {
		return s, err
	}
	return d.scan(full, include)
}

func (d *chDir) refresh(s *chScan) {
	var kept []string
	for _, k := range d.St.Kept {
		if _, err := d.root.Lstat(k); !absent(err) {
			kept = append(kept, k)
		}
	}
	if len(s.refresh) == 0 && len(kept) == len(d.St.Kept) {
		return
	}
	d.St.Kept = kept
	for _, r := range s.refresh {
		d.St.Present[r.Path] = r.Rec
	}
	d.saveState()
}

func localView(d *chDir, s *chScan) map[string]any {
	return map[string]any{"modified": nz(s.Modified), "added": nz(s.Added), "deleted": nz(s.Deleted), "held": nzh(s.Held),
		"unsupported": nzh(s.Unsupported), "ignored": len(s.Ignored), "dirty": s.dirty()}
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nzh(s []chHeld) []chHeld {
	if s == nil {
		return []chHeld{}
	}
	return s
}

func printLocal(w io.Writer, s *chScan) {
	if !s.dirty() {
		fmt.Fprintln(w, "local: no unsaved edits")
	} else {
		fmt.Fprintln(w, "local edits not saved:")
		for _, p := range s.Modified {
			fmt.Fprintln(w, "  M "+p)
		}
		for _, p := range s.Added {
			fmt.Fprintln(w, "  A "+p)
		}
		for _, p := range s.Deleted {
			fmt.Fprintln(w, "  D "+p)
		}
	}
	for _, h := range s.Held {
		fmt.Fprintf(w, "  held back %s (%s): %s\n", h.Path, h.Reason, h.Detail)
	}
	for _, h := range s.Unsupported {
		fmt.Fprintf(w, "  not saved %s: %s (only regular files are saved)\n", h.Path, h.Reason)
	}
}

func chStatusCmd(ctx context.Context, args []string) error {
	fs := chFlags("status")
	full := fs.Bool("full", false, "hash every file instead of trusting size and modification time")
	pos, err := chParse(fs, args, 1, 1, "status <dir> [-full]")
	if err != nil {
		return err
	}
	return dirCommand(ctx, pos[0], func(d *chDir, api *chAPI) error {
		s, err := d.scanFresh(ctx, api, *full, nil)
		if err != nil {
			return err
		}
		d.refresh(s)
		ch, err := api.getChange(ctx, d.St.Repo, d.St.Change)
		if err != nil {
			return err
		}
		d.St.State = ch.State
		out := map[string]any{"dir": d.Dir, "change": ch, "dirHead": d.St.Head, "headMoved": ch.Head != d.St.Head, "local": localView(d, s),
			"files": len(d.St.Present), "treeFiles": len(d.St.Tree), "partial": d.St.Partial, "conflict": d.St.Conflict, "requests": api.requests.Load()}
		return emit(out, func(w io.Writer) {
			fmt.Fprintf(w, "%s %q on %s, directory at %s (%d of %d files present)\n", ch.ID, ch.Title, ch.Target, short(d.St.Head), len(d.St.Present), len(d.St.Tree))
			if ch.Head != d.St.Head {
				fmt.Fprintf(w, "the change is at %s on the server: someone else saved it\n", short(ch.Head))
			}
			printConflictPending(w, d)
			printLocal(w, s)
			describeStatus(w, ch)
		})
	})
}

type chWrite struct {
	Kind         string             `json:"kind"`
	Key          string             `json:"idempotencyKey"`
	Route        string             `json:"route"`
	Body         string             `json:"body"`
	ExpectedHead string             `json:"expectedHead"`
	Puts         map[string]chLocal `json:"puts"`
	Deletes      []string           `json:"deletes"`
	CreatedAt    string             `json:"createdAt"`
}

type chSaveOp struct {
	Op            string  `json:"op"`
	Path          string  `json:"path"`
	Mode          string  `json:"mode,omitempty"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 *string `json:"contentBase64,omitempty"`
}

func putOp(p string, data []byte, mode string) chSaveOp {
	op := chSaveOp{Op: "put", Path: p, Mode: "file"}
	if mode == "100755" {
		op.Mode = "executable"
	}
	if utf8.Valid(data) && !strings.ContainsRune(string(data), 0) {
		s := string(data)
		op.Content = &s
	} else {
		s := base64.StdEncoding.EncodeToString(data)
		op.ContentBase64 = &s
	}
	return op
}

const (
	chMaxOps  = 1000
	chMaxBody = 32 << 20
)

func (d *chDir) buildSave(s *chScan, msg string) (*chWrite, error) {
	w := &chWrite{Kind: "save", Key: "cli-" + randHex(12), Route: "saves", ExpectedHead: d.St.Head, Puts: map[string]chLocal{}, Deletes: append([]string{}, s.Deleted...),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	ops := []chSaveOp{}
	for _, p := range s.Deleted {
		ops = append(ops, chSaveOp{Op: "delete", Path: p})
	}
	for _, put := range s.puts {
		rec, data, err := d.record(put.Path)
		if err != nil {
			return nil, err
		}
		if rec.Size > chMaxPut {
			return nil, chFail("too_large", map[string]any{"path": put.Path}, "%s is larger than the 8 MiB a save can carry", put.Path)
		}
		w.Puts[put.Path] = rec
		ops = append(ops, putOp(put.Path, data, rec.Mode))
	}
	if len(ops) > chMaxOps {
		return nil, chFail("too_large", map[string]any{"operations": len(ops), "limit": chMaxOps}, "%d edits are more than one save can carry (%d); save part of them by moving the rest aside", len(ops), chMaxOps)
	}
	body := map[string]any{"expectedHead": d.St.Head, "idempotencyKey": w.Key, "operations": ops}
	if msg != "" {
		body["message"] = msg
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if len(b) > chMaxBody {
		return nil, chFail("too_large", map[string]any{"bytes": len(b), "limit": chMaxBody}, "these edits make a %d-byte save, more than the server's %d", len(b), chMaxBody)
	}
	w.Body = string(b)
	return w, nil
}

var chTestHookAfterJournal func()

func (d *chDir) sendWrite(ctx context.Context, api *chAPI, w *chWrite) (*chWriteAnswer, error) {
	if err := d.writeMeta(chWriteJournal, w); err != nil {
		return nil, err
	}
	if chTestHookAfterJournal != nil {
		chTestHookAfterJournal()
	}
	return d.deliver(ctx, api, w)
}

func (d *chDir) deliver(ctx context.Context, api *chAPI, w *chWrite) (*chWriteAnswer, error) {
	var ans chWriteAnswer
	err := api.call(ctx, "POST", api.repoPath(d.St.Repo, url.PathEscape(d.St.Change), w.Route), []byte(w.Body), &ans)
	if err != nil {
		if definite(err) {
			d.meta.Remove(chWriteJournal)
		}
		return nil, err
	}
	if err := d.applyWrite(ctx, api, w, &ans); err != nil {
		return nil, err
	}
	return &ans, nil
}

func (d *chDir) applyWrite(ctx context.Context, api *chAPI, w *chWrite, ans *chWriteAnswer) error {
	st := d.St
	switch w.Kind {
	case "save":
		for _, p := range w.Deletes {
			delete(st.Tree, p)
			delete(st.Present, p)
		}
		for p, rec := range w.Puts {
			st.Tree[p] = chEntry{Type: "blob", Mode: rec.Mode, OID: rec.OID}
			st.Present[p] = rec
		}
		st.Head = ans.Change.Head
		st.State = ans.Change.State
		if err := d.saveState(); err != nil {
			return err
		}
		d.meta.Remove(chWriteJournal)
		return nil
	case "sync":
		for p, rec := range w.Puts {
			st.Present[p] = rec
		}
		for _, p := range w.Deletes {
			delete(st.Present, p)
		}
		d.dropSides()
		st.Conflict = nil
		if err := d.saveState(); err != nil {
			return err
		}
		if err := d.followHead(ctx, api, ans.Change.Head, ans.Change.Base); err != nil {
			return fmt.Errorf("the sync was accepted as %s but the directory isn't updated yet; the next command finishes it: %w", short(ans.Change.Head), err)
		}
		d.meta.Remove(chWriteJournal)
		return nil
	}
	return fmt.Errorf("unknown journaled write %q", w.Kind)
}

func (d *chDir) replayWrite(ctx context.Context, api *chAPI) (*chWriteAnswer, error) {
	if !d.hasMeta(chWriteJournal) {
		return nil, nil
	}
	var w chWrite
	if err := d.readMeta(chWriteJournal, &w); err != nil {
		return nil, err
	}
	ans, err := d.deliver(ctx, api, &w)
	if err != nil {
		if definite(err) {
			return nil, fmt.Errorf("a %s journaled at %s was refused when sent again, so nothing from it was applied: %w", w.Kind, w.CreatedAt, err)
		}
		return nil, fmt.Errorf("a %s journaled at %s is still waiting to reach the server (it is sent again by the next command): %w", w.Kind, w.CreatedAt, err)
	}
	chReplayed = append(chReplayed, ans)
	return ans, nil
}

var chReplayed []*chWriteAnswer

func (d *chDir) followHead(ctx context.Context, api *chAPI, head, base string) error {
	tree, rev, err := api.tree(ctx, d.St.Repo, d.St.Change, "head")
	if err != nil {
		return err
	}
	if rev != head {
		return chFail("head_moved", map[string]any{"head": rev}, "the change moved to %s on the server, past %s; someone else saved it", short(rev), short(head))
	}
	ops := planUpdate(d, tree, d.St.Partial)
	_, err = d.runUpdate(ctx, api, &chUpdate{Head: head, Base: base, Revision: head, Tree: tree, Ops: ops})
	return err
}

func (d *chDir) save(ctx context.Context, api *chAPI, msg string, include map[string]bool, full bool) (*chScan, *chWriteAnswer, error) {
	if d.St.State != "" && d.St.State != "open" {
		return nil, nil, chFail("change_closed", map[string]any{"state": d.St.State}, "the change is %s", d.St.State)
	}
	if d.St.Conflict != nil {
		return nil, nil, chFail("sync_pending", map[string]any{"paths": conflictPaths(d.St.Conflict)},
			"a sync is waiting for its conflicts to be resolved (%s); edit those files and run: unbottle change sync %s", strings.Join(conflictPaths(d.St.Conflict), ", "), d.shown())
	}
	s, err := d.scanFresh(ctx, api, full, include)
	if err != nil {
		return nil, nil, err
	}
	d.refresh(s)
	if !s.dirty() {
		return s, nil, nil
	}
	w, err := d.buildSave(s, msg)
	if err != nil {
		return s, nil, err
	}
	ans, err := d.sendWrite(ctx, api, w)
	if reasonOf(err) == "stale_head" {
		err = fmt.Errorf("the change moved on the server (someone else saved it); this directory reflects %s: %w", short(d.St.Head), err)
	}
	return s, ans, err
}

func chSaveCmd(ctx context.Context, args []string) error {
	fs := chFlags("save")
	msg := fs.String("m", "", "a short note for this save")
	full := fs.Bool("full", false, "hash every file instead of trusting size and modification time")
	var include multiFlag
	fs.Var(&include, "include", "send this held-back or ignored path too (repeatable)")
	pos, err := chParse(fs, args, 1, 1, "save <dir> [-m message] [-include path]... [-full]")
	if err != nil {
		return err
	}
	inc := map[string]bool{}
	for _, p := range include {
		inc[strings.TrimPrefix(path.Clean("/"+p), "/")] = true
	}
	return dirCommand(ctx, pos[0], func(d *chDir, api *chAPI) error {
		s, ans, err := d.save(ctx, api, *msg, inc, *full)
		if err != nil {
			return err
		}
		if ans == nil {
			ch, err := api.getChange(ctx, d.St.Repo, d.St.Change)
			if err != nil {
				return err
			}
			out := map[string]any{"saved": false, "change": ch, "local": localView(d, s), "replayed": chReplayed}
			return emit(out, func(w io.Writer) {
				printReplayed(w)
				fmt.Fprintln(w, "nothing to save")
				printLocal(w, s)
				describeStatus(w, ch)
			})
		}
		out := map[string]any{"saved": true, "change": ans.Change, "previousHead": ans.PreviousHead, "head": ans.Change.Head, "replayed": ans.Replayed,
			"modified": nz(s.Modified), "added": nz(s.Added), "deleted": nz(s.Deleted), "held": nzh(s.Held), "unsupported": nzh(s.Unsupported)}
		return emit(out, func(w io.Writer) {
			printReplayed(w)
			fmt.Fprintf(w, "saved %d edit(s) as %s\n", len(s.changed()), short(ans.Change.Head))
			for _, h := range s.Held {
				fmt.Fprintf(w, "  held back %s (%s): %s\n", h.Path, h.Reason, h.Detail)
			}
			describeStatus(w, &ans.Change)
		})
	})
}

func printReplayed(w io.Writer) {
	for _, a := range chReplayed {
		fmt.Fprintf(w, "sent again a save interrupted earlier: the server had it as %s (replayed: %v)\n", short(a.Change.Head), a.Replayed)
	}
}

func chLandCmd(ctx context.Context, args []string) error {
	fs := chFlags("land")
	pos, err := chParse(fs, args, 1, 1, "land <dir>")
	if err != nil {
		return err
	}
	return dirCommand(ctx, pos[0], func(d *chDir, api *chAPI) error {
		if d.St.Conflict != nil {
			return chFail("sync_pending", map[string]any{"paths": conflictPaths(d.St.Conflict)}, "finish the sync first: resolve %s and run: unbottle change sync %s", strings.Join(conflictPaths(d.St.Conflict), ", "), d.shown())
		}
		s, err := d.scanFresh(ctx, api, false, nil)
		if err != nil {
			return err
		}
		if s.dirty() {
			return chFail("unsaved_edits", map[string]any{"paths": s.changed()}, "these edits aren't saved and wouldn't land: %s; run: unbottle change save %s", strings.Join(s.changed(), ", "), d.shown())
		}
		var ans chWriteAnswer
		if err := api.call(ctx, "POST", api.repoPath(d.St.Repo, url.PathEscape(d.St.Change), "land"), map[string]any{"expectedHead": d.St.Head}, &ans); err != nil {
			if reasonOf(err) == "conflict" {
				return fmt.Errorf("%w; run: unbottle change sync %s", err, d.shown())
			}
			return err
		}
		d.St.State = ans.Change.State
		d.saveState()
		return emit(ans, func(w io.Writer) {
			fmt.Fprintf(w, "landed %s on %s as %s\n", d.St.Change, d.St.Target, short(ans.Commit))
		})
	})
}

func chAbandonCmd(ctx context.Context, args []string) error {
	fs := chFlags("abandon")
	pos, err := chParse(fs, args, 1, 1, "abandon <dir>")
	if err != nil {
		return err
	}
	return dirCommand(ctx, pos[0], func(d *chDir, api *chAPI) error {
		var ch chChange
		if err := api.call(ctx, "POST", api.repoPath(d.St.Repo, url.PathEscape(d.St.Change), "abandon"), nil, &ch); err != nil {
			return err
		}
		d.St.State = ch.State
		d.saveState()
		return emit(ch, func(w io.Writer) { fmt.Fprintf(w, "abandoned %s; the directory is left as it is\n", ch.ID) })
	})
}
