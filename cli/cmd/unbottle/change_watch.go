package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
)

type chEvent map[string]any

type chWatcher struct {
	d        *chDir
	api      *chAPI
	last     *chChange
	held     map[string]string
	pending  bool
	lastSig  string
	sigSince time.Time
}

func (wt *chWatcher) emit(ev chEvent, human string) {
	ev["time"] = time.Now().UTC().Format(time.RFC3339)
	if wt.d != nil {
		ev["change"] = wt.d.St.Change
	}
	if chJSON {
		b, _ := json.Marshal(ev)
		fmt.Fprintln(chOut, string(b))
		return
	}
	fmt.Fprintf(chOut, "%s %-16s %s\n", time.Now().Format("15:04:05"), ev["event"], human)
}

func chWatchCmd(ctx context.Context, args []string) error {
	fs := chFlags("watch")
	interval := fs.Duration("interval", time.Second, "how often to look at the directory")
	settle := fs.Duration("settle", 2*time.Second, "how long edits must stay unchanged before they are saved")
	poll := fs.Duration("poll", 3*time.Second, "how often to ask the server for the change's answer")
	var include multiFlag
	fs.Var(&include, "include", "send this held-back or ignored path too (repeatable)")
	pos, err := chParse(fs, args, 1, 1, "watch <dir> [-interval 1s] [-settle 2s] [-poll 3s] [-include path]...")
	if err != nil {
		return err
	}
	if *interval <= 0 || *poll <= 0 || *settle < 0 {
		return chFail("usage", nil, "-interval and -poll must be positive and -settle not negative")
	}
	inc := map[string]bool{}
	for _, p := range include {
		inc[strings.TrimPrefix(path.Clean("/"+p), "/")] = true
	}
	wt := &chWatcher{held: map[string]string{}}
	for wt.d == nil {
		d, err := openDir(pos[0])
		if err == nil {
			wt.d, wt.api = d, newAPI(d.St.Server)
			break
		}
		if !(startupTemporary(err) && wt.transient(err)) {
			return err
		}
		select {
		case <-ctx.Done():
			wt.emit(chEvent{"event": "stopped"}, "watch stopped")
			return nil
		case <-time.After(*interval):
		}
	}
	defer wt.d.Close()
	if err := wt.step(ctx, inc, *settle); err != nil && !(startupTemporary(err) && wt.transient(err)) {
		return err
	}
	if err := wt.pollServer(ctx); err != nil && !(serverTransient(err) && wt.transient(err)) {
		return err
	}
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	polls := time.NewTicker(*poll)
	defer polls.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			wt.emit(chEvent{"event": "stopped"}, "watch stopped")
			return nil
		case <-tick.C:
			err = wt.step(ctx, inc, *settle)
		case <-polls.C:
			err = wt.pollServer(ctx)
		}
		if err != nil && ctx.Err() == nil && !wt.transient(err) {
			return err
		}
		if wt.last != nil && wt.last.State != "open" {
			return nil
		}
	}
}

func (wt *chWatcher) transient(err error) bool {
	ok := !definite(err) && reasonOf(err) != "head_moved" && reasonOf(err) != "change_closed" && reasonOf(err) != "metadata_unsafe"
	wt.emit(chEvent{"event": "error", "reason": reasonOf(err), "error": err.Error(), "retrying": ok}, err.Error())
	return ok
}

func (wt *chWatcher) step(ctx context.Context, include map[string]bool, settle time.Duration) error {
	d := wt.d
	if err := d.lock(); err != nil {
		if reasonOf(err) == "dir_busy" {
			return nil
		}
		return err
	}
	defer d.unlock()
	if err := d.reload(); err != nil {
		return err
	}
	before := len(chReplayed)
	if err := d.settle(ctx, wt.api); err != nil {
		return err
	}
	for _, a := range chReplayed[before:] {
		wt.emit(chEvent{"event": "saved", "head": a.Change.Head, "replayed": true}, "sent again a save interrupted earlier, now "+short(a.Change.Head))
		wt.observe(&a.Change)
	}
	if d.St.Conflict != nil && !wt.pending {
		wt.pending = true
		wt.emit(chEvent{"event": "sync_pending", "paths": conflictPaths(d.St.Conflict)},
			"a sync waits for "+strings.Join(conflictPaths(d.St.Conflict), ", ")+"; those files are not saved until it is resolved with unbottle change sync "+d.shown())
	}
	if d.St.Conflict == nil {
		wt.pending = false
	}
	s, err := d.scanFresh(ctx, wt.api, false, include)
	if err != nil {
		return err
	}
	d.refresh(s)
	for _, h := range s.Held {
		if wt.held[h.Path] != h.Reason {
			wt.held[h.Path] = h.Reason
			wt.emit(chEvent{"event": "held", "path": h.Path, "reason": h.Reason, "detail": h.Detail}, h.Path+" held back ("+h.Reason+"): "+h.Detail)
		}
	}
	for _, h := range s.Unsupported {
		if wt.held[h.Path] != h.Reason {
			wt.held[h.Path] = h.Reason
			wt.emit(chEvent{"event": "not_saved", "path": h.Path, "kind": h.Reason}, h.Path+" is a "+h.Reason+"; only regular files are saved")
		}
	}
	if s.sig != wt.lastSig {
		wt.lastSig, wt.sigSince = s.sig, time.Now()
		return nil
	}
	if !s.dirty() || time.Since(wt.sigSince) < settle {
		return nil
	}
	w, err := d.buildSave(s, "")
	if err != nil {
		return err
	}
	ans, err := d.sendWrite(ctx, wt.api, w)
	if err != nil {
		return err
	}
	paths := s.changed()
	wt.emit(chEvent{"event": "saved", "head": ans.Change.Head, "paths": paths, "modified": nz(s.Modified), "added": nz(s.Added), "deleted": nz(s.Deleted)},
		fmt.Sprintf("%d edit(s) as %s: %s", len(paths), short(ans.Change.Head), strings.Join(paths, ", ")))
	wt.observe(&ans.Change)
	wt.lastSig = ""
	return nil
}

func (wt *chWatcher) pollServer(ctx context.Context) error {
	ch, err := wt.api.getChange(ctx, wt.d.St.Repo, wt.d.St.Change)
	if err != nil {
		return err
	}
	if ch.State == "open" && ch.Head != wt.d.St.Head && !wt.d.hasMeta(chWriteJournal) {
		if err := wt.d.lock(); err == nil {
			wt.d.reload()
			wt.d.unlock()
		}
		if ch.Head != wt.d.St.Head {
			wt.emit(chEvent{"event": "head_moved", "head": ch.Head, "dirHead": wt.d.St.Head}, "the change moved to "+short(ch.Head)+" on the server: someone else saved it; watch stops")
			return chFail("head_moved", map[string]any{"head": ch.Head}, "the change moved on the server; one writer per change")
		}
	}
	wt.observe(ch)
	return nil
}

func overlapKey(o chOverlap) string {
	p := append([]string{}, o.Paths...)
	sort.Strings(p)
	return strings.Join(p, "\x00")
}

func (wt *chWatcher) observe(ch *chChange) {
	prev := wt.last
	wt.last = ch
	if prev == nil {
		wt.emit(chEvent{"event": "watching", "dir": wt.d.Dir, "head": ch.Head, "state": ch.State, "status": ch.Status},
			fmt.Sprintf("%s %q in %s at %s; %s", ch.ID, ch.Title, wt.d.shown(), short(ch.Head), statusLine(ch)))
		for _, o := range overlapsOf(ch) {
			wt.emitOverlap(o)
		}
		if s := ch.Status; s != nil && !s.Mergeable {
			wt.emit(chEvent{"event": "conflict", "paths": s.Conflicts, "tip": s.Tip}, conflictLine(ch))
		}
		return
	}
	if ch.State != prev.State {
		wt.emit(chEvent{"event": "closed", "state": ch.State, "landedCommit": ch.LandedCommit}, "the change is "+ch.State+"; watch stops")
		return
	}
	ps, cs := prev.Status, ch.Status
	if ps == nil || cs == nil {
		return
	}
	if cs.Tip != ps.Tip {
		wt.emit(chEvent{"event": "target_moved", "tip": cs.Tip, "previousTip": ps.Tip, "upToDate": cs.UpToDate},
			fmt.Sprintf("%s moved from %s to %s", ch.Target, short(ps.Tip), short(cs.Tip)))
	}
	if !cs.Mergeable && (ps.Mergeable || strings.Join(cs.Conflicts, "\x00") != strings.Join(ps.Conflicts, "\x00")) {
		wt.emit(chEvent{"event": "conflict", "paths": cs.Conflicts, "tip": cs.Tip}, conflictLine(ch))
	}
	if cs.Mergeable && !ps.Mergeable {
		wt.emit(chEvent{"event": "conflict_cleared", "tip": cs.Tip}, "merges cleanly onto "+ch.Target+" again")
	}
	before := map[string]string{}
	for _, o := range ps.Overlaps {
		before[o.Change] = overlapKey(o)
	}
	now := map[string]bool{}
	for _, o := range cs.Overlaps {
		now[o.Change] = true
		if before[o.Change] != overlapKey(o) {
			wt.emitOverlap(o)
		}
	}
	for _, o := range ps.Overlaps {
		if !now[o.Change] {
			wt.emit(chEvent{"event": "overlap_cleared", "with": o.Change, "title": o.Title}, fmt.Sprintf("no longer overlaps %s %q", o.Change, o.Title))
		}
	}
	if cs.Landable != ps.Landable || strings.Join(cs.Blockers, ",") != strings.Join(ps.Blockers, ",") {
		ev := "landable"
		human := "landable"
		if !cs.Landable {
			ev, human = "not_landable", "not landable: "+strings.Join(cs.Blockers, ", ")
		}
		wt.emit(chEvent{"event": ev, "blockers": cs.Blockers}, human)
	}
}

func overlapsOf(ch *chChange) []chOverlap {
	if ch.Status == nil {
		return nil
	}
	return ch.Status.Overlaps
}

func (wt *chWatcher) emitOverlap(o chOverlap) {
	wt.emit(chEvent{"event": "overlap", "with": o.Change, "title": o.Title, "owner": o.Owner.Name, "paths": o.Paths},
		fmt.Sprintf("%s %q by %s also changes %s", o.Change, o.Title, o.Owner.Name, strings.Join(o.Paths, ", ")))
}

func conflictLine(ch *chChange) string {
	return fmt.Sprintf("conflicts with %s at %s in %s; run: unbottle change sync <dir>", ch.Target, short(ch.Status.Tip), strings.Join(ch.Status.Conflicts, ", "))
}

func statusLine(ch *chChange) string {
	if ch.Status == nil {
		return ch.State
	}
	s := ch.Status
	var parts []string
	if s.Mergeable {
		parts = append(parts, "merges cleanly")
	} else {
		parts = append(parts, "conflicts in "+strings.Join(s.Conflicts, ", "))
	}
	if s.Landable {
		parts = append(parts, "landable")
	} else {
		parts = append(parts, "not landable ("+strings.Join(s.Blockers, ", ")+")")
	}
	return strings.Join(parts, "; ")
}
