package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"sort"
	"strings"
	"time"
)

type chConflictSide struct {
	Type string `json:"type"`
	Mode string `json:"mode"`
	OID  string `json:"oid"`
}

type chConflictInfo struct {
	Path   string          `json:"path"`
	Base   *chConflictSide `json:"base"`
	Head   *chConflictSide `json:"head"`
	Target *chConflictSide `json:"target"`
	Merged *struct {
		chConflictSide
		Size      int64   `json:"size"`
		Text      *string `json:"text"`
		Truncated bool    `json:"truncated"`
	} `json:"merged"`
}

type chConflictsAnswer struct {
	Base      string           `json:"base"`
	Head      string           `json:"head"`
	Tip       string           `json:"tip"`
	UpToDate  bool             `json:"upToDate"`
	Conflicts []chConflictInfo `json:"conflicts"`
	Truncated bool             `json:"truncated"`
}

func sideEntry(s *chConflictSide) *chEntry {
	if s == nil {
		return nil
	}
	return &chEntry{Type: s.Type, Mode: s.Mode, OID: s.OID}
}

func sameEntry(a, b *chEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func conflictPaths(c *chConflict) []string {
	var out []string
	for _, p := range c.Paths {
		out = append(out, p.Path)
	}
	return out
}

func hasMarkers(data []byte) bool {
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, "<<<<<<< ") || strings.HasPrefix(l, ">>>>>>> ") {
			return true
		}
	}
	return false
}

func (d *chDir) currentChange(ctx context.Context, api *chAPI) (*chChange, error) {
	ch, err := api.getChange(ctx, d.St.Repo, d.St.Change)
	if err != nil {
		return nil, err
	}
	d.St.State = ch.State
	if ch.State != "open" {
		return nil, chFail("change_closed", map[string]any{"state": ch.State}, "the change is %s", ch.State)
	}
	if ch.Head != d.St.Head {
		return nil, chFail("head_moved", map[string]any{"head": ch.Head, "dirHead": d.St.Head},
			"the change is at %s on the server but this directory reflects %s; someone else saved it (one writer per change)", short(ch.Head), short(d.St.Head))
	}
	return ch, nil
}

func chSyncCmd(ctx context.Context, args []string) error {
	fs := chFlags("sync")
	allow := fs.Bool("allow-markers", false, "send resolved files even if they still contain conflict-marker lines")
	abort := fs.Bool("abort", false, "drop a sync that is waiting for conflicts to be resolved")
	pos, err := chParse(fs, args, 1, 1, "sync <dir> [-allow-markers] [-abort]")
	if err != nil {
		return err
	}
	return dirCommand(ctx, pos[0], func(d *chDir, api *chAPI) error {
		switch {
		case *abort:
			return d.abortSync(ctx, api)
		case d.St.Conflict != nil && d.St.Conflict.Writing:
			return d.finishConflicts(ctx, api)
		case d.St.Conflict != nil:
			return d.resolveSync(ctx, api, *allow)
		}
		return d.startSync(ctx, api)
	})
}

func (d *chDir) targetChanges(base, tip map[string]chEntry) []string {
	var out []string
	for p, e := range tip {
		if b, ok := base[p]; !ok || b != e {
			out = append(out, p)
		}
	}
	for p := range base {
		if _, ok := tip[p]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func dirtyOverlap(dirty []string, head, tip map[string]chEntry, changed []string) []string {
	set := map[string]bool{}
	for _, q := range changed {
		h, hok := head[q]
		t, tok := tip[q]
		if hok == tok && h == t {
			continue
		}
		set[q] = true
	}
	var out []string
	for _, p := range dirty {
		hit := set[p]
		for q := range set {
			if hit {
				break
			}
			hit = strings.HasPrefix(q, p+"/") || strings.HasPrefix(p, q+"/")
		}
		if hit {
			out = append(out, p)
		}
	}
	return out
}

func (d *chDir) startSync(ctx context.Context, api *chAPI) error {
	for attempt := 0; attempt < 3; attempt++ {
		ch, err := d.currentChange(ctx, api)
		if err != nil {
			return err
		}
		if ch.Status != nil && ch.Status.UpToDate {
			return emit(map[string]any{"synced": false, "upToDate": true, "change": ch}, func(w io.Writer) {
				fmt.Fprintf(w, "already on the tip of %s (%s)\n", ch.Target, short(ch.Base))
				describeStatus(w, ch)
			})
		}
		s, err := d.scanFresh(ctx, api, false, nil)
		if err != nil {
			return err
		}
		baseTree, _, err := api.tree(ctx, d.St.Repo, d.St.Change, "base")
		if err != nil {
			return err
		}
		tipTree, tip, err := api.tree(ctx, d.St.Repo, d.St.Change, "target")
		if err != nil {
			return err
		}
		local := s.changed()
		for _, h := range s.Held {
			local = append(local, h.Path)
		}
		for _, p := range s.Ignored {
			local = append(local, strings.TrimSuffix(p, "/"))
		}
		if overlap := dirtyOverlap(local, d.St.Tree, tipTree, d.targetChanges(baseTree, tipTree)); len(overlap) > 0 {
			return chFail("dirty", map[string]any{"paths": overlap},
				"nothing was changed: %s changed these paths and this directory has unsaved local files there: %s; save them first (or move them aside)", ch.Target, strings.Join(overlap, ", "))
		}
		key := "cli-" + randHex(12)
		body, _ := json.Marshal(map[string]any{"expectedHead": d.St.Head, "expectedTip": tip, "idempotencyKey": key})
		w := &chWrite{Kind: "sync", Key: key, Route: "sync", Body: string(body), ExpectedHead: d.St.Head, Puts: map[string]chLocal{}, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		ans, err := d.sendWrite(ctx, api, w)
		if err == nil {
			return emit(map[string]any{"synced": true, "change": ans.Change, "previousHead": ans.PreviousHead, "head": ans.Change.Head}, func(w io.Writer) {
				fmt.Fprintf(w, "synced onto %s at %s: the change is now %s and the directory is updated\n", ch.Target, short(ans.Change.Base), short(ans.Change.Head))
				describeStatus(w, &ans.Change)
			})
		}
		switch reasonOf(err) {
		case "target_moved":
			continue
		case "conflict":
			done, err := d.writeConflicts(ctx, api, tip)
			if err != nil || done {
				return err
			}
			continue
		}
		return err
	}
	return chFail("target_moving", nil, "%s kept moving during three attempts; try again", d.St.Target)
}

func (d *chDir) fetchConflicts(ctx context.Context, api *chAPI) (*chConflictsAnswer, error) {
	var cf chConflictsAnswer
	if err := api.call(ctx, "GET", api.repoPath(d.St.Repo, url.PathEscape(d.St.Change), "conflicts"), nil, &cf); err != nil {
		return nil, err
	}
	if cf.Head != d.St.Head {
		return nil, chFail("head_moved", map[string]any{"head": cf.Head}, "the change moved to %s on the server; someone else saved it", short(cf.Head))
	}
	if cf.Truncated {
		return nil, chFail("too_many_conflicts", nil, "more conflicting paths than one answer lists; resolve this sync over the REST API or MCP")
	}
	for _, c := range cf.Conflicts {
		for _, s := range []*chConflictSide{c.Base, c.Head, c.Target} {
			if s != nil && s.Type != "blob" {
				return nil, chFail("unsupported_conflict", map[string]any{"path": c.Path, "type": s.Type},
					"%s conflicts as a %s on one side; this client only resolves conflicts between files (use get_change_conflicts and sync_change over MCP or REST)", c.Path, s.Type)
			}
		}
		if c.Base == nil && c.Head == nil && c.Target == nil {
			return nil, chFail("unsupported_conflict", map[string]any{"path": c.Path},
				"%s is a file/directory conflict that this client doesn't resolve (use get_change_conflicts and sync_change over MCP or REST)", c.Path)
		}
	}
	return &cf, nil
}

var conflictSides = []string{"base", "change", "target"}

func planConflicts(cf *chConflictsAnswer) *chConflict {
	c := &chConflict{Tip: cf.Tip, Base: cf.Base, Head: cf.Head}
	for _, ci := range cf.Conflicts {
		cp := chConflictPath{Path: ci.Path, Base: sideEntry(ci.Base), Change: sideEntry(ci.Head), Target: sideEntry(ci.Target)}
		if ci.Merged != nil && ci.Merged.Text != nil && hasMarkers([]byte(*ci.Merged.Text)) && ci.Head != nil && ci.Target != nil {
			cp.Form = "markers"
		} else {
			cp.Form = "sides"
			for _, side := range conflictSides {
				if cp.version(side) != nil {
					cp.Sides = append(cp.Sides, ci.Path+"~"+side)
				}
			}
		}
		c.Paths = append(c.Paths, cp)
	}
	sort.Slice(c.Paths, func(i, j int) bool { return c.Paths[i].Path < c.Paths[j].Path })
	return c
}

func (cp chConflictPath) version(side string) *chEntry {
	switch side {
	case "base":
		return cp.Base
	case "change":
		return cp.Change
	}
	return cp.Target
}

func (d *chDir) writeConflicts(ctx context.Context, api *chAPI, expectTip string) (bool, error) {
	cf, err := d.fetchConflicts(ctx, api)
	if err != nil {
		return false, err
	}
	if len(cf.Conflicts) == 0 || cf.Tip != expectTip {
		return false, nil
	}
	c := planConflicts(cf)
	if err := d.checkConflictPaths(c); err != nil {
		return false, err
	}
	c.Writing = true
	d.St.Conflict = c
	if err := d.saveState(); err != nil {
		return false, err
	}
	if err := d.materialize(ctx, api, cf, c); err != nil {
		return false, fmt.Errorf("%w; run unbottle change sync %s again to finish writing the conflict files, or sync -abort", err, d.shown())
	}
	return true, d.emitConflicts(nil)
}

func (d *chDir) emitConflicts(kept []string) error {
	c := d.St.Conflict
	return emit(map[string]any{"synced": false, "conflict": c, "kept": nz(kept)}, func(w io.Writer) {
		fmt.Fprintf(w, "%d file(s) conflict with %s at %s; nothing was synced yet\n", len(c.Paths), d.St.Target, short(c.Tip))
		for _, k := range kept {
			fmt.Fprintf(w, "  kept your edit as %s\n", k)
		}
		printConflictPending(w, d)
	})
}

func (d *chDir) checkConflictPaths(c *chConflict) error {
	var dirty []string
	for _, cp := range c.Paths {
		if rec, ok := d.St.Present[cp.Path]; ok {
			if same, err := d.unchanged(cp.Path, rec, false); err != nil || !same {
				dirty = append(dirty, cp.Path)
			}
		} else if _, err := d.root.Lstat(cp.Path); !absent(err) {
			dirty = append(dirty, cp.Path)
		}
		for _, name := range cp.Sides {
			if _, inTree := d.St.Tree[name]; inTree {
				return chFail("path_collision", map[string]any{"path": name}, "%s exists in the change, so a version of %s can't be written beside it", name, cp.Path)
			}
			if _, err := d.root.Lstat(name); !absent(err) {
				return chFail("path_collision", map[string]any{"path": name}, "%s is in the way of a version of %s; move it aside", name, cp.Path)
			}
		}
	}
	if len(dirty) > 0 {
		return chFail("dirty", map[string]any{"paths": dirty}, "nothing was written: these conflicting files have unsaved local edits: %s", strings.Join(dirty, ", "))
	}
	return nil
}

func (d *chDir) materialize(ctx context.Context, api *chAPI, cf *chConflictsAnswer, c *chConflict) error {
	merged := map[string]string{}
	for _, ci := range cf.Conflicts {
		if ci.Merged != nil && ci.Merged.Text != nil {
			merged[ci.Path] = *ci.Merged.Text
		}
	}
	revs := map[string]string{"base": c.Base, "change": c.Head, "target": c.Tip}
	ats := map[string]string{"base": "base", "change": "head", "target": "target"}
	need := map[string][]string{}
	for i, cp := range c.Paths {
		for _, side := range conflictSides {
			if v := cp.version(side); v != nil {
				if err := d.keepIfEdited(cp.Path+"~"+side, v.OID); err != nil {
					return err
				}
			}
		}
		if cp.Form == "markers" {
			text := []byte(merged[cp.Path])
			if err := d.keepIfEdited(cp.Path, blobOID(text), d.St.Present[cp.Path].OID); err != nil {
				return err
			}
			if _, err := d.writeFile(cp.Path, text, cp.Change.Mode, false); err != nil {
				return err
			}
			c.Paths[i].Written = blobOID(text)
			if err := d.saveState(); err != nil {
				return err
			}
			continue
		}
		if err := d.keepIfEdited(cp.Path, cp.versionOID("change"), d.St.Present[cp.Path].OID); err != nil {
			return err
		}
		for _, side := range conflictSides {
			if cp.version(side) != nil {
				need[side] = append(need[side], cp.Path)
			}
		}
		if cp.Change == nil {
			if err := d.removeFile(cp.Path); err != nil {
				return err
			}
		}
	}
	for _, side := range conflictSides {
		if len(need[side]) == 0 {
			continue
		}
		err := api.export(ctx, d.St.Repo, d.St.Change, ats[side], revs[side], need[side], func(x chExported) error {
			if x.Skipped != "" {
				return chFail("unsupported_conflict", map[string]any{"path": x.Path}, "the %s version of %s can't be downloaded (%s)", side, x.Path, x.Skipped)
			}
			if _, err := d.writeFile(x.Path+"~"+side, x.Data, x.Mode, false); err != nil {
				return err
			}
			if side == "change" {
				_, err := d.writeFile(x.Path, x.Data, x.Mode, false)
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	c.Writing = false
	return d.saveState()
}

func (cp chConflictPath) versionOID(side string) string {
	if v := cp.version(side); v != nil {
		return v.OID
	}
	return ""
}

func (d *chDir) keepIfEdited(p string, oids ...string) error {
	info, err := d.root.Lstat(p)
	if absent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return chFail("path_collision", map[string]any{"path": p}, "%s is in the way and isn't a regular file; move it aside", p)
	}
	cur, _, err := d.record(p)
	if err != nil {
		return err
	}
	for _, o := range oids {
		if o != "" && cur.OID == o {
			return nil
		}
	}
	name, err := d.backup(p)
	if err != nil {
		return err
	}
	d.kept = append(d.kept, name)
	return nil
}

func (d *chDir) finishConflicts(ctx context.Context, api *chAPI) error {
	c := d.St.Conflict
	cf, err := d.fetchConflicts(ctx, api)
	if err != nil {
		return err
	}
	if cf.Tip != c.Tip || !samePlan(planConflicts(cf), c) {
		return chFail("target_moved", map[string]any{"tip": cf.Tip},
			"%s moved before the conflict files were all written; run: unbottle change sync -abort %s (it keeps anything you edited), then sync again", d.St.Target, d.shown())
	}
	if err := d.materialize(ctx, api, cf, c); err != nil {
		return err
	}
	return d.emitConflicts(d.kept)
}

func samePlan(a, b *chConflict) bool {
	if len(a.Paths) != len(b.Paths) {
		return false
	}
	for i := range a.Paths {
		x, y := a.Paths[i], b.Paths[i]
		if x.Path != y.Path || x.Form != y.Form || !sameEntry(x.Base, y.Base) || !sameEntry(x.Change, y.Change) || !sameEntry(x.Target, y.Target) {
			return false
		}
	}
	return true
}

func printConflictPending(w io.Writer, d *chDir) {
	c := d.St.Conflict
	if c == nil {
		return
	}
	if c.Writing {
		fmt.Fprintf(w, "the conflict files against %s at %s aren't all written yet; run: unbottle change sync %s (or sync -abort)\n", d.St.Target, short(c.Tip), d.shown())
		return
	}
	fmt.Fprintf(w, "sync waiting for resolution against %s at %s:\n", d.St.Target, short(c.Tip))
	for _, p := range c.Paths {
		if p.Form == "markers" {
			fmt.Fprintf(w, "  %s: edit out the conflict markers (<<<<<<< target, >>>>>>> change)\n", p.Path)
		} else {
			fmt.Fprintf(w, "  %s: write the result there; the versions are beside it as %s (delete %s to resolve as a deletion)\n", p.Path, strings.Join(p.Sides, ", "), p.Path)
		}
	}
	fmt.Fprintf(w, "then run: unbottle change sync %s   (or sync -abort)\n", d.shown())
}

func (d *chDir) dropSides() {
	c := d.St.Conflict
	if c == nil {
		return
	}
	for _, p := range c.Paths {
		for _, side := range conflictSides {
			if v := p.version(side); v != nil {
				if d.keepIfEdited(p.Path+"~"+side, v.OID) == nil {
					d.removeFile(p.Path + "~" + side)
				}
			}
		}
	}
}

func (d *chDir) resolveSync(ctx context.Context, api *chAPI, allow bool) error {
	c := d.St.Conflict
	key := "cli-" + randHex(12)
	w := &chWrite{Kind: "sync", Key: key, Route: "sync", ExpectedHead: c.Head, Puts: map[string]chLocal{}, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	var ops []chSaveOp
	var unresolved []string
	for _, cp := range c.Paths {
		info, err := d.root.Lstat(cp.Path)
		if absent(err) {
			ops = append(ops, chSaveOp{Op: "delete", Path: cp.Path})
			w.Deletes = append(w.Deletes, cp.Path)
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return chFail("unsupported_file", map[string]any{"path": cp.Path}, "%s must be a regular file (or deleted) to resolve the conflict", cp.Path)
		}
		rec, data, err := d.record(cp.Path)
		if err != nil {
			return err
		}
		if cp.Form == "markers" && hasMarkers(data) && !allow {
			unresolved = append(unresolved, cp.Path)
			continue
		}
		if rec.Size > chMaxPut {
			return chFail("too_large", map[string]any{"path": cp.Path}, "%s is larger than the 8 MiB a sync can carry", cp.Path)
		}
		w.Puts[cp.Path] = rec
		ops = append(ops, putOp(cp.Path, data, rec.Mode))
	}
	if len(unresolved) > 0 {
		return chFail("unresolved", map[string]any{"paths": unresolved}, "these files still have conflict markers: %s; edit them (or pass -allow-markers if the markers are meant to stay)", strings.Join(unresolved, ", "))
	}
	for attempt := 0; attempt < 3; attempt++ {
		body, _ := json.Marshal(map[string]any{"expectedHead": c.Head, "expectedTip": c.Tip, "idempotencyKey": w.Key, "resolutions": ops})
		w.Body = string(body)
		ans, err := d.sendWrite(ctx, api, w)
		if err == nil {
			return emit(map[string]any{"synced": true, "change": ans.Change, "previousHead": ans.PreviousHead, "head": ans.Change.Head, "resolved": conflictPaths(c)}, func(w io.Writer) {
				fmt.Fprintf(w, "resolved %d file(s) and synced onto %s at %s: the change is now %s\n", len(c.Paths), d.St.Target, short(ans.Change.Base), short(ans.Change.Head))
				describeStatus(w, &ans.Change)
			})
		}
		if reasonOf(err) != "target_moved" {
			return err
		}
		cf, ferr := d.fetchConflicts(ctx, api)
		if ferr != nil {
			return ferr
		}
		if !samePlan(planConflicts(cf), c) {
			return chFail("target_moved", map[string]any{"tip": cf.Tip},
				"%s moved to %s and changed the conflict while you resolved it; nothing was synced and your files are as you left them. Run: unbottle change sync -abort %s (it keeps your edited files as <path>~resolved), then sync again", d.St.Target, short(cf.Tip), d.shown())
		}
		c.Tip = cf.Tip
		w.Key = "cli-" + randHex(12)
		if err := d.saveState(); err != nil {
			return err
		}
	}
	return chFail("target_moving", nil, "%s kept moving during three attempts; try again", d.St.Target)
}

func (d *chDir) backup(p string) (string, error) {
	data, err := readNoFollow(d.root, p, 1<<40)
	if err != nil {
		return "", err
	}
	info, err := d.root.Lstat(p)
	if err != nil {
		return "", err
	}
	for i := 0; i < 100; i++ {
		name := p + "~resolved"
		if i > 0 {
			name = fmt.Sprintf("%s~resolved.%d", p, i)
		}
		if _, inTree := d.St.Tree[name]; inTree {
			continue
		}
		err := replaceFile(d.root, name, data, info.Mode().Perm(), true)
		if err == nil {
			d.St.Kept = append(d.St.Kept, name)
			return name, d.saveState()
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", chFail("path_collision", map[string]any{"path": p}, "no free name to keep %s beside it", p)
}

func (d *chDir) restoreConflictPaths(ctx context.Context, api *chAPI, c *chConflict) error {
	for _, cp := range c.Paths {
		for _, side := range conflictSides {
			if v := cp.version(side); v != nil {
				if err := d.keepIfEdited(cp.Path+"~"+side, v.OID); err != nil {
					return err
				}
				d.removeFile(cp.Path + "~" + side)
			}
		}
		rec, hasRec := d.St.Present[cp.Path]
		if err := d.keepIfEdited(cp.Path, rec.OID, cp.Written); err != nil {
			return err
		}
		e, ok := d.St.Tree[cp.Path]
		if !ok || e.Type != "blob" || !hasRec {
			d.removeFile(cp.Path)
			delete(d.St.Present, cp.Path)
			continue
		}
		if same, _ := d.unchanged(cp.Path, rec, true); same {
			continue
		}
		var data []byte
		if err := api.export(ctx, d.St.Repo, d.St.Change, "head", d.St.Head, []string{cp.Path}, func(x chExported) error { data = x.Data; return nil }); err != nil {
			return err
		}
		fresh, err := d.writeFile(cp.Path, data, e.Mode, false)
		if err != nil {
			return err
		}
		d.St.Present[cp.Path] = fresh
	}
	d.St.Conflict = nil
	if err := d.saveState(); err != nil {
		return err
	}
	kept := d.kept
	return emit(map[string]any{"aborted": true, "restored": conflictPaths(c), "kept": nz(kept)}, func(w io.Writer) {
		fmt.Fprintf(w, "dropped the waiting sync; %s are back to the change's version\n", strings.Join(conflictPaths(c), ", "))
		for _, k := range kept {
			fmt.Fprintf(w, "  kept your edit as %s; it is held back from saves until you delete it or name it with -include\n", k)
		}
	})
}

func (d *chDir) abortSync(ctx context.Context, api *chAPI) error {
	c := d.St.Conflict
	if c == nil {
		return emit(map[string]any{"aborted": false}, func(w io.Writer) { fmt.Fprintln(w, "no sync is waiting") })
	}
	return d.restoreConflictPaths(ctx, api, c)
}
