//go:build !unix

package main

import (
	"io/fs"
	"os"
	"path"
	"strings"
)

type chParent struct {
	d    *chDir
	full string
	name string
}

type chHandles struct{}

func (d *chDir) openHandles() error { return nil }

func (d *chDir) closeHandles() {}

func (d *chDir) workToKept(aside, name string) error {
	return d.meta.Rename(chWork+"/"+aside, chKeptDir+"/"+name)
}

func metaStat(fi fs.FileInfo) chStat {
	return chStat{dir: fi.IsDir(), reg: fi.Mode().IsRegular(), perm: fi.Mode().Perm(), size: fi.Size(), mtime: fi.ModTime().UnixNano(), fi: fi}
}

func sameObject(a, b chStat) bool { return a.fi != nil && b.fi != nil && os.SameFile(a.fi, b.fi) }

func (d *chDir) openParent(p string, create bool) (*chParent, string, bool, error) {
	cur := ""
	for _, seg := range strings.Split(path.Dir(p), "/") {
		if seg == "." {
			break
		}
		cur = path.Join(cur, seg)
		info, err := d.root.Lstat(cur)
		switch {
		case absent(err) && create:
			if err := d.root.Mkdir(cur, 0o755); err != nil && !os.IsExist(err) {
				return nil, "", false, err
			}
		case absent(err):
			return nil, "", true, nil
		case err != nil:
			return nil, "", false, err
		case !info.IsDir():
			return nil, cur, false, nil
		}
	}
	return &chParent{d: d, full: p, name: path.Base(p)}, "", false, nil
}

func (par *chParent) close() {}

func (par *chParent) lstat() (chStat, bool, error) {
	fi, err := par.d.root.Lstat(par.full)
	if absent(err) {
		return chStat{}, false, nil
	}
	if err != nil {
		return chStat{}, false, err
	}
	return metaStat(fi), true, nil
}

func (par *chParent) toWork(name string) error {
	err := par.d.root.Rename(par.full, metaPath(chWork+"/"+name))
	if absent(err) {
		return nil
	}
	return err
}

func (par *chParent) fromWork(name string) error {
	err := par.d.root.Link(metaPath(chWork+"/"+name), par.full)
	if os.IsExist(err) {
		return fs.ErrExist
	}
	return err
}

func (par *chParent) read() ([]byte, chStat, error) {
	b, err := readNoFollow(par.d.root, par.full, 1<<40)
	if err != nil {
		return nil, chStat{}, err
	}
	fi, err := par.d.root.Lstat(par.full)
	if err != nil {
		return nil, chStat{}, err
	}
	return b, metaStat(fi), nil
}

func (par *chParent) prune() { par.d.prune(par.full) }
