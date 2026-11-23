package main

import (
	"bytes"
	"io"
	"os"
	"time"
)

func readToSend(r *os.Root, name string, limit int64) ([]byte, error) {
	before, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, chFail("unsupported_file", map[string]any{"path": name}, "%s isn't a regular file", name)
	}
	readHook("open", name)
	f, err := r.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, opened) {
		return nil, chFail("file_busy", map[string]any{"path": name}, "%s was replaced while being read; try again", name)
	}
	first, err := identityOf(f)
	if err != nil {
		return nil, err
	}
	read := func(src io.Reader) ([]byte, error) {
		b, err := io.ReadAll(io.LimitReader(src, limit+1))
		if err == nil && int64(len(b)) > limit {
			err = chFail("too_large", map[string]any{"path": name}, "%s is larger than %d bytes", name, limit)
		}
		return b, err
	}
	once, err := read(&firstChunkHook{r: f, name: name})
	if err != nil {
		return nil, err
	}
	readHook("between reads", name)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	again, err := read(f)
	if err != nil {
		return nil, err
	}
	last, err := identityOf(f)
	if err != nil {
		return nil, err
	}
	now, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if first != last || !os.SameFile(now, opened) || !bytes.Equal(once, again) {
		return nil, chFail("file_busy", map[string]any{"path": name}, "%s changed while being read; try again", name)
	}
	return again, nil
}

func (d *chDir) recordToSend(p string) (chLocal, []byte, error) {
	b, err := readToSend(d.root, p, 1<<40)
	if err != nil {
		return chLocal{}, nil, err
	}
	readHook("read", p)
	info, err := d.root.Lstat(p)
	if err != nil {
		return chLocal{}, nil, err
	}
	if info.Size() != int64(len(b)) {
		return chLocal{}, nil, chFail("file_busy", map[string]any{"path": p}, "%s changed while being read; try again", p)
	}
	return chLocal{Mode: localMode(info), OID: blobOID(b), Size: info.Size(), MTime: info.ModTime().UnixNano(), Recorded: time.Now().UnixNano()}, b, nil
}
