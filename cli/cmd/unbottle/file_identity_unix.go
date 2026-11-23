//go:build unix

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

type fileIdentity struct {
	dev, ino     uint64
	size         int64
	mtime, ctime int64
}

func identityOf(f *os.File) (fileIdentity, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return fileIdentity{}, err
	}
	var st unix.Stat_t
	var statErr error
	if err := rc.Control(func(fd uintptr) { statErr = unix.Fstat(int(fd), &st) }); err != nil {
		return fileIdentity{}, err
	}
	if statErr != nil {
		return fileIdentity{}, statErr
	}
	return fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), size: st.Size, mtime: st.Mtim.Nano(), ctime: st.Ctim.Nano()}, nil
}
