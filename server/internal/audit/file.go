package audit

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrExists: archives are never overwritten.
var ErrExists = errors.New("refusing to overwrite an existing file")

// WriteArchiveFile runs write into a new private file and publishes it at path only once
// it is complete and on disk: the data goes to a temporary file (mode 0600) in the same
// directory, is synced, and is then hard-linked to path, which fails if anything (a file,
// a directory or a symlink, even a dangling one) already exists there. A crash or error
// leaves nothing at path. The directory must not be writable by other users unless it is
// sticky (as /tmp is), so nobody else can replace or remove the archive.
func WriteArchiveFile(path string, write func(io.Writer) error) (err error) {
	if path == "" {
		return errors.New("an archive path is required")
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w: %s", ErrExists, path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st.Mode().Perm()&0o022 != 0 && st.Mode()&fs.ModeSticky == 0 {
		return fmt.Errorf("%s is writable by other users; choose a private directory", dir)
	}
	f, err := os.CreateTemp(dir, ".unbottle-audit-*.partial")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if f != nil {
			f.Close()
		}
		os.Remove(tmp)
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if err := write(f); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		f = nil
		return err
	}
	f = nil
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %s", ErrExists, path)
		}
		return fmt.Errorf("publish archive (the directory's filesystem must support hard links): %w", err)
	}
	if err := os.Remove(tmp); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// OpenArchive opens an archive for prune or verification. It refuses a symlink, anything
// but a regular file, and a file other users can read or write (an archive holds the
// audit trail; one others can write can't be trusted to still be what was exported).
func OpenArchive(path string) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if before.Mode()&fs.ModeSymlink != 0 {
		return nil, archiveErr("%s is a symlink; give the archive's real path", path)
	}
	if !before.Mode().IsRegular() {
		return nil, archiveErr("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !os.SameFile(before, after) {
		f.Close()
		return nil, archiveErr("%s changed while it was being opened", path)
	}
	if after.Mode().Perm()&0o077 != 0 {
		f.Close()
		return nil, archiveErr("%s has mode %v; archives must be private to their owner (chmod 600)", path, after.Mode().Perm())
	}
	return f, nil
}

// VerifyFile checks an archive file on its own (no database): see ReadArchive.
func VerifyFile(path string) (Archive, error) {
	f, err := OpenArchive(path)
	if err != nil {
		return Archive{}, err
	}
	defer f.Close()
	return ReadArchive(f, nil, nil)
}
