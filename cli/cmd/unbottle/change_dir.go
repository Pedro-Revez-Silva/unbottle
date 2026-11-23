package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var chLockHeld atomic.Pointer[func()]

var chLockWait = 10 * time.Second

const (
	chMetaDir       = ".unbottle-change"
	chStateFile     = "state.json"
	chWriteJournal  = "write.json"
	chUpdateJournal = "update.json"
	chLockFile      = "lock"
	chTmpPrefix     = ".unbottle-tmp-"
	chVersion       = 1
	chRacyWindow    = 2 * time.Second
)

type chEntry struct {
	Type string `json:"type"`
	Mode string `json:"mode"`
	OID  string `json:"oid"`
}

type chLocal struct {
	Mode     string `json:"mode"`
	OID      string `json:"oid"`
	Size     int64  `json:"size"`
	MTime    int64  `json:"mtime"`
	Recorded int64  `json:"recorded"`
}

type chConflictPath struct {
	Path    string   `json:"path"`
	Form    string   `json:"form"`
	Key     string   `json:"key"`
	Base    *chEntry `json:"base"`
	Change  *chEntry `json:"change"`
	Target  *chEntry `json:"target"`
	Written string   `json:"written,omitempty"`
}

type chConflict struct {
	Tip   string           `json:"tip"`
	Base  string           `json:"base"`
	Head  string           `json:"head"`
	Paths []chConflictPath `json:"paths"`
}

type chState struct {
	Version   int                `json:"version"`
	Server    string             `json:"server"`
	Repo      string             `json:"repo"`
	Change    string             `json:"change"`
	Target    string             `json:"target"`
	Title     string             `json:"title"`
	State     string             `json:"state"`
	Base      string             `json:"base"`
	Head      string             `json:"head"`
	Partial   bool               `json:"partial"`
	Tree      map[string]chEntry `json:"tree"`
	Present   map[string]chLocal `json:"present"`
	Skipped   map[string]string  `json:"skipped"`
	Conflict  *chConflict        `json:"conflict,omitempty"`
	UpdatedAt string             `json:"updatedAt"`
}

type chDir struct {
	Dir      string
	root     *os.Root
	meta     *os.Root
	St       *chState
	applied  []*chApplyResult
	work     *os.Root
	objects  *os.Root
	kept     *os.Root
	conflict *os.Root
	h        chHandles
}

type chErr struct {
	Reason  string         `json:"reason"`
	Message string         `json:"error"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *chErr) Error() string { return e.Message }

func chFail(reason string, details map[string]any, format string, a ...any) *chErr {
	return &chErr{Reason: reason, Message: fmt.Sprintf(format, a...), Details: details}
}

func blobOID(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func localMode(info fs.FileInfo) string {
	if info.Mode().Perm()&0o100 != 0 {
		return "100755"
	}
	return "100644"
}

func filePerm(mode string) fs.FileMode {
	if mode == "100755" {
		return 0o755
	}
	return 0o644
}

func private(info fs.FileInfo, max fs.FileMode) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&^max == 0
}

func createDir(dir string) (*chDir, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(abs); err == nil {
		if !info.IsDir() {
			return nil, chFail("not_empty", map[string]any{"dir": abs}, "%s exists and isn't a directory", abs)
		}
		names, err := os.ReadDir(abs)
		if err != nil {
			return nil, err
		}
		if len(names) > 0 {
			return nil, chFail("not_empty", map[string]any{"dir": abs}, "%s isn't empty; check out into a new or empty directory", abs)
		}
	} else if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	if err := root.Mkdir(chMetaDir, 0o700); err != nil {
		root.Close()
		return nil, err
	}
	meta, err := root.OpenRoot(chMetaDir)
	if err != nil {
		root.Close()
		return nil, err
	}
	d := &chDir{Dir: abs, root: root, meta: meta}
	if err := d.openSubs(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func openDir(dir string) (*chDir, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() {
		return nil, chFail("not_a_change_dir", map[string]any{"dir": abs}, "%s isn't a directory (a symlink isn't accepted either)", abs)
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	d := &chDir{Dir: abs, root: root}
	mi, err := root.Lstat(chMetaDir)
	if err != nil || !mi.IsDir() {
		d.Close()
		return nil, chFail("not_a_change_dir", map[string]any{"dir": abs}, "%s has no %s/ folder; create one with: unbottle change checkout <repo> <change> <dir>", abs, chMetaDir)
	}
	if !private(mi, 0o700) {
		d.Close()
		return nil, chFail("metadata_unsafe", map[string]any{"dir": abs}, "%s/%s is readable or writable by others (%v); restore it to 0700", abs, chMetaDir, mi.Mode().Perm())
	}
	if d.meta, err = root.OpenRoot(chMetaDir); err != nil {
		d.Close()
		return nil, err
	}
	var st chState
	if err := d.readMeta(chStateFile, &st); err != nil {
		d.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, chFail("not_a_change_dir", map[string]any{"dir": abs}, "%s has no %s/%s", abs, chMetaDir, chStateFile)
		}
		return nil, err
	}
	if st.Version != chVersion || st.Server == "" || st.Repo == "" || st.Change == "" {
		d.Close()
		return nil, chFail("metadata_unsafe", map[string]any{"dir": abs}, "%s/%s/%s is incomplete or from another version", abs, chMetaDir, chStateFile)
	}
	if st.Tree == nil {
		st.Tree = map[string]chEntry{}
	}
	if st.Present == nil {
		st.Present = map[string]chLocal{}
	}
	if st.Skipped == nil {
		st.Skipped = map[string]string{}
	}
	d.St = &st
	if err := d.openSubs(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *chDir) shown() string {
	wd, err := os.Getwd()
	if err != nil {
		return d.Dir
	}
	rel, err := filepath.Rel(wd, d.Dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return d.Dir
	}
	return rel
}

func (d *chDir) Close() {
	d.closeSubs()
	if d.meta != nil {
		d.meta.Close()
	}
	if d.root != nil {
		d.root.Close()
	}
}

func (d *chDir) readMeta(name string, v any) error {
	info, err := d.meta.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !private(info, 0o600) {
		return chFail("metadata_unsafe", map[string]any{"file": name}, "%s/%s isn't a private regular file", chMetaDir, name)
	}
	b, err := readNoFollow(d.meta, name, 1<<30)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s/%s: %w", chMetaDir, name, err)
	}
	return nil
}

func (d *chDir) writeMeta(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeAtomic(d.meta, name, append(b, '\n'), 0o600)
}

func (d *chDir) hasMeta(name string) bool {
	_, err := d.meta.Lstat(name)
	return err == nil
}

func (d *chDir) saveState() error {
	d.St.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return d.writeMeta(chStateFile, d.St)
}

func (d *chDir) lock() error {
	deadline := time.Now().Add(chLockWait)
	for {
		f, err := d.meta.OpenFile(chLockFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		b, _ := readNoFollow(d.meta, chLockFile, 64)
		var pid int
		fmt.Sscanf(string(b), "%d", &pid)
		if pid <= 0 || !lcAlive(pid) {
			d.meta.Remove(chLockFile)
			continue
		}
		if time.Now().After(deadline) {
			return chFail("dir_busy", map[string]any{"pid": pid}, "another unbottle command (pid %d) is using %s; wait for it or stop it", pid, d.shown())
		}
		if hook := chLockHeld.Load(); hook != nil {
			(*hook)()
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (d *chDir) unlock() { d.meta.Remove(chLockFile) }

func writeAtomic(r *os.Root, name string, data []byte, perm fs.FileMode) error {
	tmp := path.Join(path.Dir(name), chTmpPrefix+randHex(8))
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = r.Chmod(tmp, perm)
	}
	if err == nil {
		err = r.Rename(tmp, name)
	}
	if err != nil {
		r.Remove(tmp)
		return err
	}
	syncDir(r, path.Dir(name))
	return nil
}

func replaceFile(r *os.Root, name string, data []byte, perm fs.FileMode, exclusive bool) error {
	tmp := path.Join(path.Dir(name), chTmpPrefix+randHex(8))
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = r.Chmod(tmp, perm)
	}
	switch {
	case err != nil:
	case exclusive:
		err = r.Link(tmp, name)
		r.Remove(tmp)
		return err
	default:
		err = r.Rename(tmp, name)
	}
	if err != nil {
		r.Remove(tmp)
	}
	return err
}

func syncDir(r *os.Root, dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if f, err := r.Open(dir); err == nil {
		f.Sync()
		f.Close()
	}
}

func randHex(n int) string { return lcRandHex(n) }

func readNoFollow(r *os.Root, name string, limit int64) ([]byte, error) {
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
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) {
		return nil, chFail("file_busy", map[string]any{"path": name}, "%s was replaced while being read; try again", name)
	}
	b, err := io.ReadAll(io.LimitReader(&firstChunkHook{r: f, name: name}, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, chFail("too_large", map[string]any{"path": name}, "%s is larger than %d bytes", name, limit)
	}
	return b, nil
}

func (d *chDir) record(p string) (chLocal, []byte, error) {
	b, err := readNoFollow(d.root, p, 1<<40)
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

func (d *chDir) unchanged(p string, rec chLocal, full bool) (bool, error) {
	if d.obstruction(p) != "" {
		return false, nil
	}
	info, err := d.root.Lstat(p)
	if absent(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || localMode(info) != rec.Mode {
		return false, nil
	}
	if !full && info.Size() == rec.Size && info.ModTime().UnixNano() == rec.MTime && !racy(rec) {
		return true, nil
	}
	cur, _, err := d.record(p)
	if err != nil {
		return false, err
	}
	return cur.OID == rec.OID, nil
}

func racy(rec chLocal) bool {
	return rec.MTime+int64(chRacyWindow) > rec.Recorded
}

func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func (d *chDir) obstruction(p string) string {
	cur := ""
	for _, seg := range strings.Split(path.Dir(p), "/") {
		if seg == "." {
			break
		}
		cur = path.Join(cur, seg)
		info, err := d.root.Lstat(cur)
		if err != nil || info.IsDir() || info.Mode().IsRegular() {
			if err != nil || info.Mode().IsRegular() {
				return ""
			}
			continue
		}
		return cur
	}
	return ""
}

func (d *chDir) reload() error {
	var st chState
	if err := d.readMeta(chStateFile, &st); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return chFail("not_a_change_dir", map[string]any{"dir": d.Dir}, "%s has no %s/%s", d.Dir, chMetaDir, chStateFile)
		}
		return err
	}
	if st.Tree == nil {
		st.Tree = map[string]chEntry{}
	}
	if st.Present == nil {
		st.Present = map[string]chLocal{}
	}
	if st.Skipped == nil {
		st.Skipped = map[string]string{}
	}
	d.St = &st
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func treeDirs(tree map[string]chEntry) map[string]bool {
	dirs := map[string]bool{}
	for p := range tree {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if dirs[d] {
				break
			}
			dirs[d] = true
		}
	}
	return dirs
}

func reserved(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return first == chMetaDir
}
