package main

import (
	"io/fs"
	"os"
)

func (d *chDir) openSubs() error {
	for _, sub := range []struct {
		name string
		root **os.Root
	}{{chWork, &d.work}, {chObjects, &d.objects}, {chKeptDir, &d.kept}, {chConflictDir, &d.conflict}} {
		info, err := d.meta.Lstat(sub.name)
		if absent(err) {
			if err := d.meta.Mkdir(sub.name, 0o700); err != nil {
				return err
			}
			info, err = d.meta.Lstat(sub.name)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || !private(info, 0o700) {
			return chFail("metadata_unsafe", map[string]any{"dir": d.Dir, "folder": sub.name}, "%s/%s/%s isn't a private directory of its own (a link isn't accepted); restore it", d.Dir, chMetaDir, sub.name)
		}
		r, err := d.meta.OpenRoot(sub.name)
		if err != nil {
			return err
		}
		if st, err := r.Stat("."); err != nil || !os.SameFile(info, st) {
			r.Close()
			return chFail("metadata_unsafe", map[string]any{"dir": d.Dir, "folder": sub.name}, "%s/%s/%s changed while being opened", d.Dir, chMetaDir, sub.name)
		}
		*sub.root = r
	}
	return d.openHandles()
}

func (d *chDir) closeSubs() {
	for _, r := range []*os.Root{d.work, d.objects, d.kept, d.conflict} {
		if r != nil {
			r.Close()
		}
	}
	d.closeHandles()
}

func clearRoot(r *os.Root) {
	des, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return
	}
	for _, de := range des {
		r.RemoveAll(de.Name())
	}
}

func exists(r *os.Root, name string) bool {
	_, err := r.Lstat(name)
	return err == nil
}
