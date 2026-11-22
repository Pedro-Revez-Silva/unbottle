//go:build unix

package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

type chParent struct {
	fds  []int
	segs []string
	work int
	name string
}

type chHandles struct {
	root, meta, work, kept int
	open                   bool
}

func fdMatches(fd int, fi fs.FileInfo) bool {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return false
	}
	sys, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(sys.Dev) == uint64(st.Dev) && uint64(sys.Ino) == uint64(st.Ino)
}

func (d *chDir) openHandles() error {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	var h chHandles
	var err error
	closeAll := func() {
		for _, fd := range []int{h.root, h.meta, h.work, h.kept} {
			if fd > 0 {
				unix.Close(fd)
			}
		}
	}
	unsafe := func(what string) error {
		closeAll()
		return chFail("metadata_unsafe", map[string]any{"dir": d.Dir}, "%s changed while it was being opened (or is a link); run the command again", what)
	}
	if h.root, err = unix.Open(d.Dir, flags, 0); err != nil {
		return unsafe(d.Dir)
	}
	if fi, err := d.root.Stat("."); err != nil || !fdMatches(h.root, fi) {
		return unsafe(d.Dir)
	}
	if h.meta, err = unix.Openat(h.root, chMetaDir, flags, 0); err != nil {
		return unsafe(chMetaDir)
	}
	if fi, err := d.meta.Stat("."); err != nil || !fdMatches(h.meta, fi) {
		return unsafe(chMetaDir)
	}
	for _, sub := range []struct {
		name string
		fd   *int
		root *os.Root
	}{{chWork, &h.work, d.work}, {chKeptDir, &h.kept, d.kept}} {
		if *sub.fd, err = unix.Openat(h.meta, sub.name, flags, 0); err != nil {
			return unsafe(chMetaDir + "/" + sub.name)
		}
		if fi, err := sub.root.Stat("."); err != nil || !fdMatches(*sub.fd, fi) {
			return unsafe(chMetaDir + "/" + sub.name)
		}
	}
	h.open = true
	d.h = h
	return nil
}

func (d *chDir) closeHandles() {
	if !d.h.open {
		return
	}
	for _, fd := range []int{d.h.root, d.h.meta, d.h.work, d.h.kept} {
		unix.Close(fd)
	}
	d.h = chHandles{}
}

func (d *chDir) workToKept(aside, name string) error {
	return unix.Renameat(d.h.work, aside, d.h.kept, name)
}

func statOf(st *unix.Stat_t) chStat {
	return chStat{dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, reg: st.Mode&unix.S_IFMT == unix.S_IFREG, perm: fs.FileMode(st.Mode & 0o777),
		size: st.Size, mtime: st.Mtim.Nano(), dev: uint64(st.Dev), ino: uint64(st.Ino)}
}

func metaStat(fi fs.FileInfo) chStat {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return chStat{}
	}
	return chStat{dir: fi.IsDir(), reg: fi.Mode().IsRegular(), perm: fi.Mode().Perm(), size: fi.Size(), mtime: fi.ModTime().UnixNano(), dev: uint64(st.Dev), ino: uint64(st.Ino)}
}

func sameObject(a, b chStat) bool { return a.ino != 0 && a.dev == b.dev && a.ino == b.ino }

func (d *chDir) openParent(p string, create bool) (*chParent, string, bool, error) {
	if !d.h.open {
		return nil, "", false, chFail("metadata_unsafe", nil, "the directory's handles aren't open")
	}
	par := &chParent{fds: []int{d.h.root}, work: d.h.work, name: path.Base(p)}
	dir := path.Dir(p)
	if dir == "." {
		return par, "", false, nil
	}
	for _, seg := range strings.Split(dir, "/") {
		cur := par.fds[len(par.fds)-1]
		fd, err := unix.Openat(cur, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) && create {
			if merr := unix.Mkdirat(cur, seg, 0o755); merr != nil && !errors.Is(merr, unix.EEXIST) {
				par.close()
				return nil, "", false, merr
			}
			fd, err = unix.Openat(cur, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		switch {
		case errors.Is(err, unix.ENOENT):
			par.close()
			return nil, "", true, nil
		case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
			blocked := path.Join(append(append([]string{}, par.segs...), seg)...)
			par.close()
			return nil, blocked, false, nil
		case err != nil:
			par.close()
			return nil, "", false, err
		}
		par.fds = append(par.fds, fd)
		par.segs = append(par.segs, seg)
	}
	return par, "", false, nil
}

func (par *chParent) dir() int { return par.fds[len(par.fds)-1] }

func (par *chParent) close() {
	for _, fd := range par.fds[1:] {
		unix.Close(fd)
	}
}

func (par *chParent) lstat() (chStat, bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(par.dir(), par.name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return chStat{}, false, nil
	}
	if err != nil {
		return chStat{}, false, err
	}
	return statOf(&st), true, nil
}

func (par *chParent) toWork(name string) error {
	err := unix.Renameat(par.dir(), par.name, par.work, name)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

func (par *chParent) fromWork(name string) error {
	err := unix.Linkat(par.work, name, par.dir(), par.name, 0)
	if errors.Is(err, unix.EEXIST) {
		return fs.ErrExist
	}
	return err
}

func (par *chParent) read() ([]byte, chStat, error) {
	fd, err := unix.Openat(par.dir(), par.name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, chStat{}, err
	}
	f := os.NewFile(uintptr(fd), par.name)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, chStat{}, err
	}
	s := statOf(&st)
	if !s.reg {
		return nil, s, chFail("unsupported_file", nil, "%s isn't a regular file", par.name)
	}
	b, err := io.ReadAll(f)
	return b, s, err
}

func (par *chParent) prune() {
	for k := len(par.segs) - 1; k >= 0; k-- {
		if unix.Unlinkat(par.fds[k], par.segs[k], unix.AT_REMOVEDIR) != nil {
			return
		}
	}
}
