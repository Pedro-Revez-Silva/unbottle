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
	meta int
	name string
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
	root, err := unix.Open(d.Dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", false, err
	}
	meta, err := unix.Openat(root, chMetaDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		unix.Close(root)
		return nil, "", false, err
	}
	par := &chParent{fds: []int{root}, meta: meta, name: path.Base(p)}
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
	for _, fd := range par.fds {
		unix.Close(fd)
	}
	unix.Close(par.meta)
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

func (par *chParent) toMeta(metaRel string) error {
	err := unix.Renameat(par.dir(), par.name, par.meta, metaRel)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

func (par *chParent) fromMeta(metaRel string) error {
	err := unix.Linkat(par.meta, metaRel, par.dir(), par.name, 0)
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
