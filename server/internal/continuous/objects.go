package continuous

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Objects is the lab's immutable, content-addressed object store on the local
// filesystem: <root>/objects/t<tenant>/r<repo>/sha256/<2 hex>/<62 hex>. Objects are scoped to
// one tenant and repository; knowing a digest never reads another repository's object.
//
// Put is durable when it returns, whoever wrote the object first: new content is written
// to a temporary file in the destination directory, fsynced, verified and renamed into
// place; then, on every Put (also when the object or a directory already existed, perhaps
// written by a concurrent Put that hasn't reached its own barriers yet), the object file,
// its directory and each ancestor directory up to the store root are fsynced. A Put never
// relies on another operation's later fsync. Callers reference an object in the database
// only after Put returns. An object is never rewritten; a failed transaction can leave an
// unreferenced object (no GC in the POC).
//
// This assumes a local POSIX filesystem whose fsync is honoured (no claim is made about
// hardware that acknowledges writes it hasn't persisted).
type Objects struct {
	root string
	// Fault, when set (tests), is called before each Put and fails it on error.
	Fault func(digest string) error
	// synced, when set (tests), observes every fsync the store performs.
	synced func(path string)
}

// ErrIntegrity: an object's content no longer matches its digest.
var ErrIntegrity = errors.New("object integrity check failed")

// ErrNotFound: no such object in this scope.
var ErrNotFound = errors.New("object not found")

// OpenObjects prepares the store under root (created 0700 if missing) and checks it's
// writable.
func OpenObjects(root string) (*Objects, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, "objects"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, "scratch"), 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(filepath.Join(abs, "objects"), ".probe-*")
	if err != nil {
		return nil, fmt.Errorf("continuous object store %s is not writable: %w", abs, err)
	}
	f.Close()
	os.Remove(f.Name())
	o := &Objects{root: abs}
	if err := o.syncChain(filepath.Join(abs, "objects")); err != nil {
		return nil, err
	}
	return o, nil
}

// Root is the store's directory.
func (o *Objects) Root() string { return o.root }

// Scratch is a private directory for temporary exports.
func (o *Objects) Scratch() string { return filepath.Join(o.root, "scratch") }

// Digest is the lower-case hex SHA-256 of b.
func Digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (o *Objects) path(tenant, repo int64, digest string) (dir, file string, err error) {
	if !validHex(digest) || tenant <= 0 || repo <= 0 {
		return "", "", fmt.Errorf("invalid object reference")
	}
	dir = filepath.Join(o.root, "objects", fmt.Sprintf("t%d", tenant), fmt.Sprintf("r%d", repo), "sha256", digest[:2])
	return dir, filepath.Join(dir, digest[2:]), nil
}

// Put stores b durably and returns its digest.
func (o *Objects) Put(tenant, repo int64, b []byte) (string, error) {
	ds, err := o.PutAll(tenant, repo, [][]byte{b})
	if err != nil {
		return "", err
	}
	return ds[0], nil
}

// PutAll stores several objects durably (one directory barrier pass for all of them) and
// returns their digests in order.
func (o *Objects) PutAll(tenant, repo int64, blobs [][]byte) ([]string, error) {
	digests := make([]string, len(blobs))
	dirs := map[string]bool{}
	for i, b := range blobs {
		d, dir, err := o.write(tenant, repo, b)
		if err != nil {
			return nil, err
		}
		digests[i] = d
		dirs[dir] = true
	}
	// Directory barriers, every time: the leaf directories, then their ancestors up to the
	// root (each syncs the entry of the directory below it).
	done := map[string]bool{}
	for dir := range dirs {
		for d := dir; ; d = filepath.Dir(d) {
			if done[d] {
				break
			}
			if err := o.syncDir(d); err != nil {
				return nil, err
			}
			done[d] = true
			if d == o.root {
				break
			}
		}
	}
	return digests, nil
}

// write puts one object's file in place and fsyncs the file itself (new or existing). The
// caller syncs the directories.
func (o *Objects) write(tenant, repo int64, b []byte) (digest, dir string, err error) {
	digest = Digest(b)
	if o.Fault != nil {
		if err := o.Fault(digest); err != nil {
			return "", "", err
		}
	}
	dir, file, err := o.path(tenant, repo, digest)
	if err != nil {
		return "", "", err
	}
	if fi, err := os.Stat(file); err == nil {
		// Present already, possibly renamed into place by a concurrent Put that hasn't
		// synced it yet: check it and make it durable ourselves.
		have, rerr := os.ReadFile(file)
		if !fi.Mode().IsRegular() || rerr != nil || Digest(have) != digest {
			return "", "", fmt.Errorf("%w: stored object %s is damaged", ErrIntegrity, digest)
		}
		if err := o.syncFile(file); err != nil {
			return "", "", err
		}
		return digest, dir, nil
	}
	if err := o.mkdirs(dir); err != nil {
		return "", "", err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", "", err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		f.Close()
		return "", "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", "", err
	}
	o.saw(tmp)
	if err := f.Close(); err != nil {
		return "", "", err
	}
	// Verify what reached the file before it becomes visible under its digest.
	if have, err := os.ReadFile(tmp); err != nil || Digest(have) != digest {
		return "", "", fmt.Errorf("%w: written object %s didn't read back", ErrIntegrity, digest)
	}
	if err := os.Chmod(tmp, 0o400); err != nil {
		return "", "", err
	}
	if err := os.Rename(tmp, file); err != nil {
		return "", "", err
	}
	ok = true
	return digest, dir, nil
}

// mkdirs creates dir and any missing ancestors below the store root. Durability of the new
// entries comes from the ancestor barrier pass in PutAll, which runs whether or not this
// call created them.
func (o *Objects) mkdirs(dir string) error {
	rel, err := filepath.Rel(o.root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("object directory outside the store")
	}
	return os.MkdirAll(dir, 0o700)
}

// syncChain fsyncs dir and each ancestor up to the root.
func (o *Objects) syncChain(dir string) error {
	for d := dir; ; d = filepath.Dir(d) {
		if err := o.syncDir(d); err != nil {
			return err
		}
		if d == o.root || d == filepath.Dir(d) {
			return nil
		}
	}
}

func (o *Objects) saw(p string) {
	if o.synced != nil {
		o.synced(p)
	}
}

func (o *Objects) syncFile(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return err
	}
	o.saw(p)
	return nil
}

func (o *Objects) syncDir(dir string) error { return o.syncFile(dir) }

// Get reads an object of this tenant and repository and verifies its digest.
func (o *Objects) Get(tenant, repo int64, digest string) ([]byte, error) {
	_, file, err := o.path(tenant, repo, digest)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, digest)
	}
	if err != nil {
		return nil, err
	}
	if Digest(b) != digest {
		return nil, fmt.Errorf("%w: %s", ErrIntegrity, digest)
	}
	return b, nil
}
