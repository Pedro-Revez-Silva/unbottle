package main

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const chMaxPut = 8 << 20

type chHeld struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

type chPut struct {
	Path string
	Rec  chLocal
	New  bool
}

type chScan struct {
	Modified    []string `json:"modified"`
	Added       []string `json:"added"`
	Deleted     []string `json:"deleted"`
	Held        []chHeld `json:"held"`
	Unsupported []chHeld `json:"unsupported"`
	Ignored     []string `json:"ignored"`
	puts        []chPut
	refresh     []chPut
	sig         string
}

func (s *chScan) dirty() bool {
	return len(s.Modified)+len(s.Added)+len(s.Deleted) > 0
}

func (s *chScan) changed() []string {
	out := append(append(append([]string{}, s.Modified...), s.Added...), s.Deleted...)
	sort.Strings(out)
	return out
}

type chLocalFile struct {
	size  int64
	mtime int64
	mode  string
}

func (d *chDir) sideFiles() map[string]bool {
	out := map[string]bool{}
	if c := d.St.Conflict; c != nil {
		for _, p := range c.Paths {
			out[p.Path] = true
			for _, s := range p.Sides {
				out[s] = true
			}
		}
	}
	return out
}

func (d *chDir) scan(full bool, include map[string]bool) (*chScan, error) {
	st := d.St
	sides := d.sideFiles()
	dirs := treeDirs(st.Tree)
	presentDirs := map[string]bool{}
	for p := range st.Present {
		for dd := path.Dir(p); dd != "."; dd = path.Dir(dd) {
			presentDirs[dd] = true
		}
	}
	files := map[string]chLocalFile{}
	ign := &ignoreSet{files: map[string]*ignoreFile{}}
	s := &chScan{}
	var sig strings.Builder
	err := filepath.WalkDir(d.Dir, func(abs string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(d.Dir, abs)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		name := de.Name()
		if de.IsDir() {
			if rel == chMetaDir || name == ".git" {
				return filepath.SkipDir
			}
			if !dirs[rel] && !presentDirs[rel] && !includesUnder(include, rel) && ign.dirIgnored(rel) {
				s.Ignored = append(s.Ignored, rel+"/")
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, chTmpPrefix) || sides[rel] {
			return nil
		}
		info, err := de.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			kind := "special file"
			if info.Mode()&fs.ModeSymlink != 0 {
				kind = "symlink"
			}
			s.Unsupported = append(s.Unsupported, chHeld{Path: rel, Reason: kind})
			return nil
		}
		files[rel] = chLocalFile{size: info.Size(), mtime: info.ModTime().UnixNano(), mode: localMode(info)}
		if name == ".gitignore" {
			dir := path.Dir(rel)
			if dir == "." {
				dir = ""
			}
			b, err := readNoFollow(d.root, rel, chMaxIgnoreFile)
			if err != nil {
				ign.files[dir] = &ignoreFile{dir: dir, unsupported: []ignoreRule{{source: rel, text: "couldn't be read: " + err.Error()}}}
			} else {
				ign.files[dir] = parseIgnoreFile(dir, rel, string(b))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, p := range sortedKeys(st.Present) {
		if sides[p] {
			delete(files, p)
			continue
		}
		rec := st.Present[p]
		f, ok := files[p]
		if !ok {
			if obs := d.obstruction(p); obs != "" {
				s.Held = append(s.Held, chHeld{Path: p, Reason: "obstructed", Detail: obs + " is a symlink or special file now; the files of the change below it are left alone"})
				continue
			}
			if info, err := d.root.Lstat(p); err == nil && !info.Mode().IsRegular() && !info.IsDir() {
				continue
			}
			s.Deleted = append(s.Deleted, p)
			sig.WriteString("D " + p + "\n")
			continue
		}
		delete(files, p)
		if !full && f.size == rec.Size && f.mtime == rec.MTime && f.mode == rec.Mode && !racy(rec) {
			continue
		}
		cur, _, err := d.record(p)
		if err != nil {
			return nil, err
		}
		if cur.OID == rec.OID && cur.Mode == rec.Mode {
			s.refresh = append(s.refresh, chPut{Path: p, Rec: cur})
			continue
		}
		if cur.Size > chMaxPut {
			s.Held = append(s.Held, chHeld{Path: p, Reason: "too_large", Detail: "larger than the 8 MiB a save can carry"})
			continue
		}
		if pat := likelySecret(p); pat != "" && !include[p] {
			s.Held = append(s.Held, chHeld{Path: p, Reason: "likely_secret", Detail: "an edit of a file named like a credential (" + pat + ") is never saved automatically; name it with -include to send it"})
			continue
		}
		s.Modified = append(s.Modified, p)
		s.puts = append(s.puts, chPut{Path: p, Rec: cur})
		sig.WriteString("M " + p + " " + cur.OID + cur.Mode + "\n")
	}
	deleted := map[string]bool{}
	for _, p := range s.Deleted {
		deleted[p] = true
	}
	for _, p := range sortedKeys(files) {
		if reason, detail := d.holdNew(p, deleted, ign); reason != "" {
			overridable := reason == "ignored" || reason == "likely_secret" || reason == "unsupported_ignore_rule" || reason == "kept_copy"
			switch {
			case include[p] && overridable:
			case reason == "ignored":
				s.Ignored = append(s.Ignored, p)
				continue
			default:
				s.Held = append(s.Held, chHeld{Path: p, Reason: reason, Detail: detail})
				continue
			}
		}
		cur, _, err := d.record(p)
		if err != nil {
			return nil, err
		}
		if cur.Size > chMaxPut {
			s.Held = append(s.Held, chHeld{Path: p, Reason: "too_large", Detail: "larger than the 8 MiB a save can carry"})
			continue
		}
		s.Added = append(s.Added, p)
		s.puts = append(s.puts, chPut{Path: p, Rec: cur, New: true})
		sig.WriteString("A " + p + " " + cur.OID + cur.Mode + "\n")
	}
	sort.Slice(s.Held, func(i, j int) bool { return s.Held[i].Path < s.Held[j].Path })
	sort.Slice(s.Unsupported, func(i, j int) bool { return s.Unsupported[i].Path < s.Unsupported[j].Path })
	s.sig = sig.String()
	return s, nil
}

const chMaxIgnoreFile = 16 << 20

func includesUnder(include map[string]bool, dir string) bool {
	for p := range include {
		if strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

func (d *chDir) holdNew(p string, deleted map[string]bool, ign *ignoreSet) (string, string) {
	st := d.St
	if e, ok := st.Tree[p]; ok {
		if e.Type == "symlink" || e.Type == "submodule" {
			return "path_collision", "the change has a " + e.Type + " here, which this client doesn't check out"
		}
		return "not_checked_out", "the change has this file but this directory never brought it down; run: unbottle change add-paths " + d.shown() + " " + p
	}
	for dd := path.Dir(p); dd != "."; dd = path.Dir(dd) {
		if _, ok := st.Tree[dd]; ok && !deleted[dd] {
			return "path_collision", dd + " is a file in the change; delete it first to make it a directory"
		}
	}
	prefix := p + "/"
	for q := range st.Tree {
		if strings.HasPrefix(q, prefix) {
			if _, present := st.Present[q]; !present || !deleted[q] {
				return "path_collision", p + " is a directory in the change with files this save wouldn't delete"
			}
		}
	}
	for _, k := range st.Kept {
		if k == p {
			return "kept_copy", "a copy this client kept of your edit so nothing was lost; delete it when you no longer need it, or name it with -include to save it"
		}
	}
	if v := ign.check(p); v.Unsupported != "" {
		return "unsupported_ignore_rule", "an ignore rule this client can't evaluate governs it (" + v.Unsupported + "); name it with -include to send it"
	} else if v.Ignored {
		return "ignored", v.Rule
	}
	if pat := likelySecret(p); pat != "" {
		return "likely_secret", "a new file named like a credential (" + pat + ") is never saved automatically; name it with -include to send it"
	}
	return "", ""
}

func (d *chDir) missingIgnoreFiles(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		for _, g := range ignoreFilesFor(p) {
			if seen[g] {
				continue
			}
			seen[g] = true
			e, ok := d.St.Tree[g]
			if !ok || e.Type != "blob" {
				continue
			}
			if _, present := d.St.Present[g]; present {
				continue
			}
			if _, err := d.root.Lstat(g); err == nil {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			out = append(out, g)
		}
	}
	sort.Strings(out)
	return out
}
