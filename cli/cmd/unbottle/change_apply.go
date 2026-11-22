package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	chApplyJournal = "apply.json"
	chObjects      = "objects"
	chWork         = "work"
	chKeptDir      = "kept"
	chConflictDir  = "conflict"
)

type chStep struct {
	Path   string   `json:"path"`
	Want   *chEntry `json:"want,omitempty"`
	Expect *chLocal `json:"expect,omitempty"`
	Skip   string   `json:"skip,omitempty"`
}

type chApply struct {
	Kind          string             `json:"kind"`
	Head          string             `json:"head"`
	Base          string             `json:"base"`
	At            string             `json:"at"`
	Revision      string             `json:"revision"`
	Tree          map[string]chEntry `json:"tree"`
	Steps         []chStep           `json:"steps"`
	Conflict      *chConflict        `json:"conflict,omitempty"`
	ClearConflict bool               `json:"clearConflict,omitempty"`
	Staged        bool               `json:"staged"`
}

type chKept struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

type chApplyResult struct {
	Resumed bool              `json:"resumed"`
	Written []string          `json:"written"`
	Removed []string          `json:"removed"`
	Kept    []chKept          `json:"kept"`
	Blocked []chHeld          `json:"blocked"`
	Skipped map[string]string `json:"skipped"`
}

var chApplyHook func(stage string, i int) error

func applyHook(stage string, i int) error {
	if chApplyHook == nil {
		return nil
	}
	return chApplyHook(stage, i)
}

func metaPath(name string) string { return chMetaDir + "/" + name }

func (d *chDir) metaExists(name string) bool {
	_, err := d.meta.Lstat(name)
	return err == nil
}

func (d *chDir) resumeApply(ctx context.Context, api *chAPI) (*chApplyResult, error) {
	if !d.hasMeta(chApplyJournal) {
		return nil, nil
	}
	var a chApply
	if err := d.readMeta(chApplyJournal, &a); err != nil {
		return nil, err
	}
	res, err := d.runApply(ctx, api, &a)
	if res != nil {
		res.Resumed = true
	}
	return res, err
}

func (d *chDir) runApply(ctx context.Context, api *chAPI, a *chApply) (*chApplyResult, error) {
	for _, sub := range []string{chObjects, chWork, chKeptDir} {
		if err := d.meta.Mkdir(sub, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	if err := d.writeMeta(chApplyJournal, a); err != nil {
		return nil, err
	}
	if !a.Staged {
		if err := d.stage(ctx, api, a); err != nil {
			return nil, err
		}
		a.Staged = true
		if err := d.writeMeta(chApplyJournal, a); err != nil {
			return nil, err
		}
	}
	if err := applyHook("staged", -1); err != nil {
		return nil, err
	}
	res := &chApplyResult{Skipped: map[string]string{}}
	for _, i := range stepOrder(a.Steps) {
		if err := d.applyStep(a, i, res); err != nil {
			return nil, err
		}
	}
	if err := applyHook("applied", -1); err != nil {
		return nil, err
	}
	d.St.Tree, d.St.Head, d.St.Base = a.Tree, a.Head, a.Base
	for _, st := range a.Steps {
		if st.Skip != "" {
			d.St.Skipped[st.Path] = st.Skip
			res.Skipped[st.Path] = st.Skip
		}
	}
	for _, p := range res.Written {
		delete(d.St.Skipped, p)
	}
	for _, b := range res.Blocked {
		d.St.Skipped[b.Path] = "blocked"
		res.Skipped[b.Path] = "blocked"
	}
	for p := range d.St.Skipped {
		if _, ok := a.Tree[p]; !ok {
			delete(d.St.Skipped, p)
		}
	}
	if a.Conflict != nil {
		d.St.Conflict = a.Conflict
	}
	if a.ClearConflict {
		d.St.Conflict = nil
	}
	if err := d.saveState(); err != nil {
		return nil, err
	}
	if a.ClearConflict {
		d.meta.RemoveAll(chConflictDir)
	}
	d.meta.Remove(chApplyJournal)
	d.meta.RemoveAll(chObjects)
	d.meta.RemoveAll(chWork)
	d.applied = append(d.applied, res)
	return res, nil
}

func stepOrder(steps []chStep) []int {
	var removes, writes []int
	for i, st := range steps {
		if st.Want == nil {
			removes = append(removes, i)
		} else {
			writes = append(writes, i)
		}
	}
	sort.Slice(removes, func(x, y int) bool { return steps[removes[x]].Path > steps[removes[y]].Path })
	sort.Slice(writes, func(x, y int) bool { return steps[writes[x]].Path < steps[writes[y]].Path })
	return append(removes, writes...)
}

func objectName(oid string) string { return chObjects + "/" + oid }

func (d *chDir) stage(ctx context.Context, api *chAPI, a *chApply) error {
	need := map[string]int{}
	for i, st := range a.Steps {
		if st.Want != nil && !d.metaExists(objectName(st.Want.OID)) {
			need[st.Path] = i
		}
	}
	if len(need) == 0 {
		return nil
	}
	blobs := 0
	for _, e := range a.Tree {
		if e.Type == "blob" {
			blobs++
		}
	}
	paths := sortedKeys(need)
	if len(need) == blobs {
		paths = []string{""}
	}
	err := api.export(ctx, d.St.Repo, d.St.Change, a.At, a.Revision, paths, func(x chExported) error {
		i, ok := need[x.Path]
		if !ok {
			return nil
		}
		delete(need, x.Path)
		st := &a.Steps[i]
		if x.Skipped != "" {
			st.Want, st.Skip = nil, x.Skipped
			return nil
		}
		if x.OID != st.Want.OID {
			return chFail("revision_moved", map[string]any{"path": x.Path}, "%s arrived as %s, not %s; the change moved on the server meanwhile", x.Path, short(x.OID), short(st.Want.OID))
		}
		return replaceFile(d.meta, objectName(x.OID), x.Data, 0o600, false)
	})
	if reasonOf(err) == "revision_moved" {
		return chFail("revision_moved", map[string]any{"revision": a.Revision}, "the change moved on the server while this directory was being updated to %s; another writer is saving it", short(a.Revision))
	}
	if err != nil {
		return err
	}
	if len(need) > 0 {
		return chFail("incomplete_download", map[string]any{"paths": sortedKeys(need)}, "the server didn't send %d file(s); run the command again to resume", len(need))
	}
	return nil
}

type chStat struct {
	dir, reg bool
	perm     fs.FileMode
	size     int64
	mtime    int64
	dev, ino uint64
	fi       fs.FileInfo
}

func (s chStat) mode() string {
	if s.perm&0o100 != 0 {
		return "100755"
	}
	return "100644"
}

type chDone struct {
	Written bool     `json:"written,omitempty"`
	Removed bool     `json:"removed,omitempty"`
	Rec     *chLocal `json:"rec,omitempty"`
	Blocked string   `json:"blocked,omitempty"`
}

func (d *chDir) markDone(name string, done chDone) error {
	b, _ := json.Marshal(done)
	return replaceFile(d.meta, name, b, 0o600, false)
}

func (d *chDir) replayDone(st chStep, name string, res *chApplyResult) error {
	b, err := readNoFollow(d.meta, name, 1<<16)
	if err != nil {
		return err
	}
	var done chDone
	if err := json.Unmarshal(b, &done); err != nil {
		return err
	}
	switch {
	case done.Blocked != "":
		delete(d.St.Present, st.Path)
		res.Blocked = append(res.Blocked, chHeld{Path: st.Path, Reason: "blocked", Detail: done.Blocked})
	case done.Written && done.Rec != nil:
		d.St.Present[st.Path] = *done.Rec
		res.Written = append(res.Written, st.Path)
	case done.Removed:
		delete(d.St.Present, st.Path)
		res.Removed = append(res.Removed, st.Path)
	default:
		delete(d.St.Present, st.Path)
	}
	return nil
}

func (d *chDir) blockStep(st chStep, doneName, detail string, res *chApplyResult) error {
	delete(d.St.Present, st.Path)
	res.Blocked = append(res.Blocked, chHeld{Path: st.Path, Reason: "blocked", Detail: detail})
	return d.markDone(doneName, chDone{Blocked: detail})
}

func (d *chDir) applyStep(a *chApply, i int, res *chApplyResult) error {
	st := a.Steps[i]
	p := st.Path
	n := strconv.Itoa(i)
	aside, place, doneName := chWork+"/aside-"+n, chWork+"/place-"+n, chWork+"/done-"+n
	if d.metaExists(doneName) {
		return d.replayDone(st, doneName, res)
	}
	if reserved(p) {
		return d.blockStep(st, doneName, chMetaDir+" belongs to this client, so nothing is written there", res)
	}
	if err := d.settleAside(aside, st, res, false); err != nil {
		return err
	}
	par, blocked, missing, err := d.openParent(p, st.Want != nil)
	if err != nil {
		return err
	}
	if blocked != "" {
		d.meta.Remove(place)
		return d.blockStep(st, doneName, blocked+" isn't a directory (a link, a file or a special file), so nothing below it was touched", res)
	}
	if missing {
		delete(d.St.Present, p)
		return d.markDone(doneName, chDone{})
	}
	defer par.close()
	if st.Want != nil {
		if pi, err := d.meta.Lstat(place); err == nil {
			if ts, ok, err := par.lstat(); err == nil && ok && sameObject(metaStat(pi), ts) {
				return d.finishPlaced(par, st, place, doneName, res)
			}
		} else {
			data, err := readNoFollow(d.meta, objectName(st.Want.OID), 1<<40)
			if err != nil || blobOID(data) != st.Want.OID {
				d.meta.Remove(objectName(st.Want.OID))
				a.Staged = false
				if werr := d.writeMeta(chApplyJournal, a); werr != nil {
					return werr
				}
				return chFail("corrupt_staging", map[string]any{"path": p}, "the staged copy of %s is missing or damaged; nothing in the directory was touched for it; run the command again to download it", p)
			}
			if err := replaceFile(d.meta, place, data, filePerm(st.Want.Mode), false); err != nil {
				return err
			}
		}
		if b, s, err := par.read(); err == nil && s.mode() == st.Want.Mode && blobOID(b) == st.Want.OID {
			return d.finishPlaced(par, st, place, doneName, res)
		}
	}
	if err := applyHook("aside", i); err != nil {
		return err
	}
	if err := par.toMeta(aside); err != nil {
		return err
	}
	if err := applyHook("settle", i); err != nil {
		return err
	}
	if err := d.settleAside(aside, st, res, false); err != nil {
		return err
	}
	if st.Want == nil {
		if err := applyHook("emptied", i); err != nil {
			return err
		}
		if err := par.toMeta(aside); err != nil {
			return err
		}
		if err := d.settleAside(aside, st, res, true); err != nil {
			return err
		}
		delete(d.St.Present, p)
		par.prune()
		res.Removed = append(res.Removed, p)
		return d.markDone(doneName, chDone{Removed: true})
	}
	if err := applyHook("place", i); err != nil {
		return err
	}
	for try := 0; ; try++ {
		err := par.fromMeta(place)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) || try >= 3 {
			return err
		}
		if err := par.toMeta(aside); err != nil {
			return err
		}
		if err := d.settleAside(aside, st, res, true); err != nil {
			return err
		}
	}
	if err := applyHook("linked", i); err != nil {
		return err
	}
	return d.finishPlaced(par, st, place, doneName, res)
}

func (d *chDir) finishPlaced(par *chParent, st chStep, place, doneName string, res *chApplyResult) error {
	d.meta.Remove(place)
	b, s, err := par.read()
	if err != nil {
		return err
	}
	rec := chLocal{Mode: st.Want.Mode, OID: st.Want.OID, Size: s.size, MTime: s.mtime, Recorded: time.Now().UnixNano()}
	if blobOID(b) != st.Want.OID || s.mode() != st.Want.Mode {
		rec.Size = -1
	}
	d.St.Present[st.Path] = rec
	res.Written = append(res.Written, st.Path)
	return d.markDone(doneName, chDone{Written: true, Rec: &rec})
}

func (d *chDir) settleAside(aside string, st chStep, res *chApplyResult, appeared bool) error {
	info, err := d.meta.Lstat(aside)
	if absent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	reason := "appeared"
	switch {
	case appeared:
	case !info.Mode().IsRegular():
		reason = "replaced"
	case st.Expect != nil:
		data, err := readNoFollow(d.meta, aside, 1<<40)
		if err != nil {
			return err
		}
		if blobOID(data) == st.Expect.OID && localMode(info) == st.Expect.Mode {
			return d.meta.Remove(aside)
		}
		reason = "edited"
	}
	k := chKept{Path: st.Path, Name: randHex(12), Reason: reason, At: time.Now().UTC().Format(time.RFC3339)}
	b, _ := json.Marshal(k)
	if err := writeAtomic(d.meta, chKeptDir+"/"+k.Name+".json", b, 0o600); err != nil {
		return err
	}
	if err := d.meta.Rename(aside, chKeptDir+"/"+k.Name); err != nil {
		return err
	}
	res.Kept = append(res.Kept, k)
	return nil
}

func (d *chDir) prune(p string) {
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		info, err := d.root.Lstat(dir)
		if err != nil || !info.IsDir() || d.root.Remove(dir) != nil {
			return
		}
	}
}

func (d *chDir) keptEntries() []chKept {
	des, err := fs.ReadDir(d.meta.FS(), chKeptDir)
	if err != nil {
		return nil
	}
	var out []chKept
	for _, de := range des {
		name, ok := strings.CutSuffix(de.Name(), ".json")
		if !ok {
			continue
		}
		if !d.metaExists(chKeptDir + "/" + name) {
			d.meta.Remove(chKeptDir + "/" + de.Name())
			continue
		}
		var k chKept
		if b, err := readNoFollow(d.meta, chKeptDir+"/"+de.Name(), 1<<16); err == nil && json.Unmarshal(b, &k) == nil {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At+out[i].Path < out[j].At+out[j].Path })
	return out
}

func keptLine(d *chDir, k chKept) string {
	what := map[string]string{"edited": "edited here before it was replaced", "appeared": "appeared where a file of the change was going", "replaced": "was in the way"}[k.Reason]
	return fmt.Sprintf("%s %s; its content is in %s/%s/%s (delete that file when you no longer need it)", k.Path, what, d.shown(), chMetaDir, chKeptDir+"/"+k.Name)
}

func followSteps(d *chDir, tree map[string]chEntry, force ...string) []chStep {
	forced := map[string]bool{}
	for _, p := range force {
		forced[p] = true
	}
	var steps []chStep
	for _, p := range sortedKeys(d.St.Present) {
		rec := d.St.Present[p]
		e, ok := tree[p]
		switch {
		case !ok || e.Type != "blob":
			r := rec
			steps = append(steps, chStep{Path: p, Expect: &r})
		case e.OID != rec.OID || e.Mode != rec.Mode || forced[p]:
			r, want := rec, e
			steps = append(steps, chStep{Path: p, Want: &want, Expect: &r})
		}
	}
	seen := map[string]bool{}
	add := func(p string) {
		e := tree[p]
		if _, present := d.St.Present[p]; present || seen[p] || e.Type != "blob" || reserved(p) {
			return
		}
		seen[p] = true
		want := e
		steps = append(steps, chStep{Path: p, Want: &want})
	}
	if !d.St.Partial {
		for _, p := range sortedKeys(tree) {
			add(p)
		}
		return steps
	}
	for p := range d.St.Present {
		if _, ok := tree[p]; !ok {
			continue
		}
		for _, g := range ignoreFilesFor(p) {
			if _, ok := tree[g]; ok {
				add(g)
			}
		}
	}
	return steps
}
