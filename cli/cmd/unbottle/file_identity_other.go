//go:build !unix

package main

import "os"

type fileIdentity struct {
	size  int64
	mtime int64
}

func identityOf(f *os.File) (fileIdentity, error) {
	fi, err := f.Stat()
	if err != nil {
		return fileIdentity{}, err
	}
	return fileIdentity{size: fi.Size(), mtime: fi.ModTime().UnixNano()}, nil
}
