package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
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

var conflictSides = []string{"base", "change", "target"}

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

func (cp chConflictPath) version(side string) *chEntry {
	switch side {
	case "base":
		return cp.Base
	case "change":
		return cp.Change
	}
	return cp.Target
}

func versionFile(cp chConflictPath, side string) string {
	return cp.Key + "-" + side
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
	abort := fs.Bool("abort", false, "drop a sync that is waiting for its conflicts to be resolved")
	msg := fs.String("m", "", "a note for the save of unsaved edits that sync makes first")
	var include multiFlag
	fs.Var(&include, "include", "save this held-back or ignored path too before syncing (repeatable)")
	var take multiFlag
	fs.Var(&take, "take", "resolve a conflicting path with one version: path=base|change|target|delete (repeatable)")
	pos, err := chParse(fs, args, 1, 1, "sync <dir> [-m note] [-include path]... [-take path=base|change|target|delete]... [-allow-markers] [-abort]")
	if err != nil {
		return err
	}
	return dirCommand(ctx, pos[0], func(d *chDir, api *chAPI) error {
		switch {
		case *abort:
			return d.abortSync(ctx, api)
		case d.St.Conflict != nil:
			return d.resolveSync(ctx, api, *allow, take)
		case len(take) > 0:
			if ans := replayedSync(); ans != nil {
				if sent := ans.journaled.Take; !slices.Equal(sent, sortedTakes(take)) {
					return chFail("other_sync_sent", map[string]any{"sent": sent, "asked": sortedTakes(take), "head": ans.Change.Head},
						"a sync waiting from an earlier attempt was sent first, with -take %s; the change is now %s with those choices, not -take %s. Look at the files, then save or sync again",
						strings.Join(sent, " "), short(ans.Change.Head), strings.Join(sortedTakes(take), " "))
				}
				return emit(map[string]any{"synced": true, "change": ans.Change, "previousHead": ans.PreviousHead, "head": ans.Change.Head, "replayed": true, "applied": d.applied}, func(w io.Writer) {
					fmt.Fprintf(w, "the sync waiting from an earlier attempt went through: the change is now %s\n", short(ans.Change.Head))
					describeStatus(w, &ans.Change)
				})
			}
			return chFail("usage", nil, "-take is for a sync that is waiting for its conflicts to be resolved")
		}
		return d.startSync(ctx, api, *msg, includeSet(include))
	})
}

func replayedSync() *chWriteAnswer {
	for i := len(chReplayed) - 1; i >= 0; i-- {
		if a := chReplayed[i]; a.Synced != nil && *a.Synced && a.journaled != nil && a.journaled.Kind == "sync" {
			return a
		}
	}
	return nil
}

func sortedTakes(takes []string) []string {
	out := slices.Clone(takes)
	slices.Sort(out)
	return out
}

func (d *chDir) startSync(ctx context.Context, api *chAPI, msg string, include map[string]bool) error {
	s, saved, err := d.save(ctx, api, msg, include, false)
	if err != nil {
		return fmt.Errorf("nothing was synced: saving your edits first failed: %w", err)
	}
	if held := d.heldTracked(s); len(held) > 0 {
		return chFail("unsaved_edits", map[string]any{"paths": heldPaths(held)}, "nothing was synced, so the directory isn't updated: these edits can't be saved yet: %s", heldAdvice(held))
	}
	for attempt := 0; attempt < 3; attempt++ {
		ch, err := d.currentChange(ctx, api)
		if err != nil {
			return err
		}
		if ch.Status != nil && ch.Status.UpToDate {
			return emit(map[string]any{"synced": false, "upToDate": true, "saved": saved != nil, "change": ch}, func(w io.Writer) {
				if saved != nil {
					fmt.Fprintf(w, "saved %d edit(s) as %s\n", len(s.changed()), short(saved.Change.Head))
				}
				fmt.Fprintf(w, "already on the tip of %s (%s)\n", ch.Target, short(ch.Base))
				describeStatus(w, ch)
			})
		}
		tip := ch.Status.Tip
		key := "cli-" + randHex(12)
		body, _ := json.Marshal(map[string]any{"expectedHead": d.St.Head, "expectedTip": tip, "idempotencyKey": key})
		w := &chWrite{Kind: "sync", Key: key, Route: "sync", Body: string(body), ExpectedHead: d.St.Head, Puts: map[string]chLocal{}, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		ans, err := d.sendWrite(ctx, api, w)
		if err == nil {
			return emit(map[string]any{"synced": true, "saved": saved != nil, "change": ans.Change, "previousHead": ans.PreviousHead, "head": ans.Change.Head, "applied": d.applied}, func(w io.Writer) {
				if saved != nil {
					fmt.Fprintf(w, "saved %d edit(s) as %s\n", len(s.changed()), short(saved.Change.Head))
				}
				fmt.Fprintf(w, "synced onto %s at %s: the change is now %s and the directory is updated\n", ch.Target, short(ans.Change.Base), short(ans.Change.Head))
				printAppliedAll(w, d)
				describeStatus(w, &ans.Change)
			})
		}
		switch reasonOf(err) {
		case "target_moved":
			continue
		case "conflict":
			done, err := d.beginConflict(ctx, api, tip)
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
		if reserved(c.Path) {
			return nil, chFail("unsupported_conflict", map[string]any{"path": c.Path},
				"%s conflicts under %s, which belongs to this client; resolve it with get_change_conflicts and sync_change over MCP or REST", c.Path, chMetaDir)
		}
		if c.Base == nil && c.Head == nil && c.Target == nil {
			return nil, chFail("unsupported_conflict", map[string]any{"path": c.Path},
				"%s is a file/directory conflict that this client doesn't resolve (use get_change_conflicts and sync_change over MCP or REST)", c.Path)
		}
	}
	return &cf, nil
}

func planConflicts(cf *chConflictsAnswer) (*chConflict, map[string][]byte) {
	c := &chConflict{Tip: cf.Tip, Base: cf.Base, Head: cf.Head}
	markers := map[string][]byte{}
	sorted := append([]chConflictInfo{}, cf.Conflicts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	for i, ci := range sorted {
		cp := chConflictPath{Path: ci.Path, Key: strconv.Itoa(i + 1), Base: sideEntry(ci.Base), Change: sideEntry(ci.Head), Target: sideEntry(ci.Target), Form: "choose"}
		if ci.Merged != nil && ci.Merged.Text != nil && hasMarkers([]byte(*ci.Merged.Text)) && ci.Head != nil && ci.Target != nil {
			cp.Form = "markers"
			text := []byte(*ci.Merged.Text)
			cp.Written = blobOID(text)
			markers[ci.Path] = text
		}
		c.Paths = append(c.Paths, cp)
	}
	return c, markers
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

func (d *chDir) beginConflict(ctx context.Context, api *chAPI, expectTip string) (bool, error) {
	cf, err := d.fetchConflicts(ctx, api)
	if err != nil {
		return false, err
	}
	if len(cf.Conflicts) == 0 || cf.Tip != expectTip {
		return false, nil
	}
	c, markers := planConflicts(cf)
	if err := d.saveVersions(ctx, api, c); err != nil {
		return false, err
	}
	var steps []chStep
	for _, cp := range c.Paths {
		if cp.Form != "markers" {
			if _, present := d.St.Present[cp.Path]; !present && cp.Change != nil {
				want := *cp.Change
				steps = append(steps, chStep{Path: cp.Path, Want: &want})
			}
			continue
		}
		text := markers[cp.Path]
		if err := replaceFile(d.objects, cp.Written, text, 0o600, false); err != nil {
			return false, err
		}
		want := chEntry{Type: "blob", Mode: cp.Change.Mode, OID: cp.Written}
		st := chStep{Path: cp.Path, Want: &want}
		if rec, ok := d.St.Present[cp.Path]; ok {
			r := rec
			st.Expect = &r
		}
		steps = append(steps, st)
	}
	_, err = d.runApply(ctx, api, &chApply{Kind: "conflict", Head: d.St.Head, Base: d.St.Base, At: "head", Revision: d.St.Head, Tree: d.St.Tree, Steps: steps, Conflict: c})
	if err != nil {
		return false, err
	}
	return true, emit(map[string]any{"synced": false, "conflict": d.conflictView(), "applied": d.applied}, func(w io.Writer) {
		fmt.Fprintf(w, "%d file(s) conflict with %s at %s; nothing was synced yet\n", len(c.Paths), d.St.Target, short(c.Tip))
		printAppliedAll(w, d)
		printConflictPending(w, d)
	})
}

func (d *chDir) saveVersions(ctx context.Context, api *chAPI, c *chConflict) error {
	clearRoot(d.conflict)
	revs := map[string]string{"base": c.Base, "change": c.Head, "target": c.Tip}
	ats := map[string]string{"base": "base", "change": "head", "target": "target"}
	for _, side := range conflictSides {
		byPath := map[string]chConflictPath{}
		for _, cp := range c.Paths {
			if cp.version(side) != nil {
				byPath[cp.Path] = cp
			}
		}
		if len(byPath) == 0 {
			continue
		}
		err := api.export(ctx, d.St.Repo, d.St.Change, ats[side], revs[side], sortedKeys(byPath), func(x chExported) error {
			cp, ok := byPath[x.Path]
			if !ok {
				return nil
			}
			if x.Skipped != "" {
				return chFail("unsupported_conflict", map[string]any{"path": x.Path}, "the %s version of %s can't be downloaded (%s)", side, x.Path, x.Skipped)
			}
			return replaceFile(d.conflict, versionFile(cp, side), x.Data, 0o600, false)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

type chConflictView struct {
	Path       string            `json:"path"`
	Form       string            `json:"form"`
	Markers    bool              `json:"markersLeft"`
	Versions   map[string]string `json:"versions"`
	Resolution string            `json:"resolution"`
}

func (d *chDir) conflictView() []chConflictView {
	c := d.St.Conflict
	if c == nil {
		return nil
	}
	var out []chConflictView
	for _, cp := range c.Paths {
		v := chConflictView{Path: cp.Path, Form: cp.Form, Versions: map[string]string{}}
		for _, side := range conflictSides {
			if cp.version(side) != nil {
				v.Versions[side] = path.Join(d.shown(), chMetaDir, chConflictDir, versionFile(cp, side))
			}
		}
		info, err := d.root.Lstat(cp.Path)
		switch {
		case absent(err):
			v.Resolution = "delete"
		case err == nil && info.Mode().IsRegular():
			v.Resolution = "the file as it is"
			if b, err := readNoFollow(d.root, cp.Path, 1<<30); err == nil && hasMarkers(b) {
				v.Markers = true
				v.Resolution = "unresolved: conflict markers left"
			}
		default:
			v.Resolution = "unresolved: not a regular file"
		}
		out = append(out, v)
	}
	return out
}

func printConflictPending(w io.Writer, d *chDir) {
	c := d.St.Conflict
	if c == nil {
		return
	}
	fmt.Fprintf(w, "sync waiting for resolution against %s at %s (save and watch leave these files alone until then):\n", d.St.Target, short(c.Tip))
	for _, v := range d.conflictView() {
		how := "edit out the conflict markers (<<<<<<< target, >>>>>>> change)"
		if v.Form == "choose" {
			how = "it holds the change's version; edit or replace it, delete it, or pick one with -take " + v.Path + "=target|change|base|delete"
		}
		fmt.Fprintf(w, "  %s: %s; now sends %s\n", v.Path, how, v.Resolution)
		for _, side := range conflictSides {
			if f, ok := v.Versions[side]; ok {
				fmt.Fprintf(w, "      %s version: %s\n", side, f)
			}
		}
	}
	fmt.Fprintf(w, "then run: unbottle change sync %s   (or sync -abort)\n", d.shown())
}

func parseTakes(c *chConflict, takes []string) (map[string]string, error) {
	out := map[string]string{}
	paths := map[string]bool{}
	for _, cp := range c.Paths {
		paths[cp.Path] = true
	}
	for _, t := range takes {
		i := strings.LastIndex(t, "=")
		ok := i > 0
		p, side := t, ""
		if ok {
			p, side = t[:i], t[i+1:]
		}
		p = strings.TrimPrefix(path.Clean("/"+p), "/")
		if !ok || !paths[p] || (side != "base" && side != "change" && side != "target" && side != "delete") {
			return nil, chFail("usage", map[string]any{"take": t}, "-take wants path=base|change|target|delete for a conflicting path; got %q", t)
		}
		out[p] = side
	}
	return out, nil
}

func (d *chDir) resolveSync(ctx context.Context, api *chAPI, allow bool, takes []string) error {
	c := d.St.Conflict
	chosen, err := parseTakes(c, takes)
	if err != nil {
		return err
	}
	w := &chWrite{Kind: "sync", Route: "sync", Puts: map[string]chLocal{}, Take: sortedTakes(takes), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	var ops []chSaveOp
	var unresolved []string
	for _, cp := range c.Paths {
		if side, ok := chosen[cp.Path]; ok {
			v := cp.version(side)
			w.Force = append(w.Force, cp.Path)
			if side == "delete" || v == nil {
				ops = append(ops, chSaveOp{Op: "delete", Path: cp.Path})
				continue
			}
			data, err := readNoFollow(d.conflict, versionFile(cp, side), 1<<30)
			if err != nil {
				return err
			}
			ops = append(ops, putOp(cp.Path, data, v.Mode))
			continue
		}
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
		return chFail("unresolved", map[string]any{"paths": unresolved}, "these files still have conflict markers: %s; edit them, pick a version with -take, or pass -allow-markers if the markers are meant to stay", strings.Join(unresolved, ", "))
	}
	for attempt := 0; attempt < 3; attempt++ {
		w.Key, w.ExpectedHead = "cli-"+randHex(12), d.St.Head
		body, _ := json.Marshal(map[string]any{"expectedHead": d.St.Head, "expectedTip": c.Tip, "idempotencyKey": w.Key, "resolutions": ops})
		w.Body = string(body)
		ans, err := d.sendWrite(ctx, api, w)
		if err == nil {
			return emit(map[string]any{"synced": true, "change": ans.Change, "previousHead": ans.PreviousHead, "head": ans.Change.Head, "resolved": conflictPaths(c), "applied": d.applied}, func(w io.Writer) {
				fmt.Fprintf(w, "resolved %d file(s) and synced onto %s at %s: the change is now %s\n", len(c.Paths), d.St.Target, short(ans.Change.Base), short(ans.Change.Head))
				printAppliedAll(w, d)
				describeStatus(w, &ans.Change)
			})
		}
		switch reasonOf(err) {
		case "target_moved":
		case "conflict":
			return chFail("conflict_changed", map[string]any{"paths": conflictPaths(c)},
				"the change now conflicts in more paths than when its conflicts were written; nothing was synced. Run: unbottle change sync -abort %s, then sync again", d.shown())
		default:
			return err
		}
		cf, ferr := d.fetchConflicts(ctx, api)
		if ferr != nil {
			return ferr
		}
		if fresh, _ := planConflicts(cf); !samePlan(fresh, c) {
			return chFail("target_moved", map[string]any{"tip": cf.Tip},
				"%s moved to %s and changed the conflict while you resolved it; nothing was synced and your files are as you left them. Run: unbottle change sync -abort %s (anything you edited is kept), then sync again", d.St.Target, short(cf.Tip), d.shown())
		}
		c.Tip = cf.Tip
		if err := d.saveState(); err != nil {
			return err
		}
	}
	return chFail("target_moving", nil, "%s kept moving during three attempts; try again", d.St.Target)
}

func (d *chDir) abortSync(ctx context.Context, api *chAPI) error {
	c := d.St.Conflict
	if c == nil {
		return emit(map[string]any{"aborted": false}, func(w io.Writer) { fmt.Fprintln(w, "no sync is waiting") })
	}
	var steps []chStep
	for _, cp := range c.Paths {
		st := chStep{Path: cp.Path}
		if rec, ok := d.St.Present[cp.Path]; ok {
			r := rec
			st.Expect = &r
		}
		if e, ok := d.St.Tree[cp.Path]; ok && e.Type == "blob" {
			want := e
			st.Want = &want
		}
		steps = append(steps, st)
	}
	res, err := d.runApply(ctx, api, &chApply{Kind: "abort", Head: d.St.Head, Base: d.St.Base, At: "head", Revision: d.St.Head, Tree: d.St.Tree, Steps: steps, ClearConflict: true})
	if err != nil {
		return err
	}
	return emit(map[string]any{"aborted": true, "restored": conflictPaths(c), "kept": nzk(res.Kept), "applied": d.applied}, func(w io.Writer) {
		fmt.Fprintf(w, "dropped the waiting sync; %s are back to the change's version\n", strings.Join(conflictPaths(c), ", "))
		printAppliedAll(w, d)
	})
}
