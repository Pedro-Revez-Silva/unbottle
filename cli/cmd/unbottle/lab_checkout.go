package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Local checkouts of a Continuous Lab change: the change's private workspace head as plain
// files in a new directory, so agents can use ordinary file tools. "sync" sends every local
// difference from the last acknowledged revision as one atomic save; "pull" brings the
// server's head into the directory; "watch" repeats sync; "restore" copies files from an
// exact revision back in as new local edits.
//
// Safety rules: a checkout is only ever created in a new or empty directory, and only
// directories with this client's metadata are scanned or written. Nothing follows a symlink;
// symlinks and other special files are refused. Every server path is checked here too,
// before anything is written. Metadata (.unbottle/, 0700/0600) records the server, change,
// owner and tenant (never a token) and every command checks them against the signed-in user
// first. A save request is written to .unbottle/pending.json, with its key and exact body,
// before it is sent; until the server answers, every retry sends that same request. A pull
// stages and verifies every file under .unbottle/staging, journals the plan in
// .unbottle/pull.json and then applies it file by file: an interrupted pull resumes on the
// next command, but readers can see a mix of old and new files while it runs (it is not an
// atomic multi-file switch).

const lcUsage = `checkout <repo> <change> <new-dir>        your change's head as plain files in a new (or empty) directory
sync [<dir>] [-m MSG]                     save every local add/edit/delete/rename/mode change as one revision
pull [<dir>]                              bring your workspace head into the directory (keeps unrelated local edits)
watch [<dir>] [-interval 2s] [-m MSG]     sync whenever files settle; Ctrl-C stops, unsent edits stay on disk
restore [-C DIR] <revision> <path>... | -all   copy files from an exact revision in as new local edits
local status [<dir>]                      offline: acknowledged head, pending request, local changes`

func init() {
	registerLabCommand("checkout", labExtension{Usage: lcUsageLine("checkout"), Run: labCheckout})
	registerLabCommand("sync", labExtension{Usage: lcUsageLine("sync"), Run: labSync})
	registerLabCommand("pull", labExtension{Usage: lcUsageLine("pull"), Run: labPull})
	registerLabCommand("watch", labExtension{Usage: lcUsageLine("watch"), Run: labWatch})
	registerLabCommand("restore", labExtension{Usage: lcUsageLine("restore"), Run: labRestore})
	registerLabCommand("local status", labExtension{Usage: lcUsageLine("local status") + `
  (local checkouts: new files are added on sync unless ignored by .unbottleignore or the
   local-only .unbottle/ignore; .git and .unbottle are never synced; symlinks are refused)`, Run: labLocalStatus})
}

func lcUsageLine(name string) string {
	for _, l := range strings.Split(lcUsage, "\n") {
		if strings.HasPrefix(l, name+" ") {
			return l
		}
	}
	return name
}

const (
	lcMetaDir      = ".unbottle"
	lcStateFile    = "checkout.json"
	lcPendingFile  = "pending.json"
	lcPullFile     = "pull.json"
	lcIgnoreFile   = "ignore"
	lcStagingDir   = "staging"
	lcRefusedDir   = "refused"
	lcLockFile     = "lock"
	lcSharedIgnore = ".unbottleignore"

	lcVersion       = 1
	lcMaxFiles      = 1000
	lcMaxFileBytes  = 1 << 20
	lcMaxTotalBytes = 16 << 20
	lcMaxOps        = 1000
	lcMaxPathBytes  = 1024
	lcMaxSegment    = 255
	lcMaxWalk       = 50000 // entries visited per scan, ignored ones included
)

const lcDefaultIgnore = `# Local-only ignore rules for this checkout (never synced). A tracked .unbottleignore at
# the top of the checkout uses the same syntax and is shared with everyone.
# One pattern per line: "name" matches a file or folder name anywhere, "dir/" only folders,
# "a/b/*.txt" (with a slash) a path from the top. Wildcards: * ? [...]. No "!" or "**".
# Files that are already in the revision stay tracked even when a pattern matches them.
.DS_Store
Thumbs.db
*.swp
*.swo
*~
.#*
node_modules/
__pycache__/
.cache/
`

// --- metadata ---

type lcEntry struct {
	Mode   string `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"` // lower-case hex, no prefix
}

type lcUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login,omitempty"`
}

type lcState struct {
	Version      int                `json:"version"`
	Server       string             `json:"server"`
	Repo         string             `json:"repo"`
	Change       string             `json:"change"`
	Owner        lcUser             `json:"owner"`
	Tenant       string             `json:"tenant"`
	Head         string             `json:"head"` // last revision the server acknowledged ("" before the first pull)
	ManifestHash string             `json:"manifestHash"`
	Files        map[string]lcEntry `json:"files"`
	CreatedAt    string             `json:"createdAt"`
	UpdatedAt    string             `json:"updatedAt"`
}

// lcPending is a save that was journaled before it was sent. Body is the exact request; Files
// is the snapshot the server will hold once it accepts it.
type lcPending struct {
	Version      int                `json:"version"`
	Key          string             `json:"idempotencyKey"`
	Method       string             `json:"method"`
	Route        string             `json:"route"`
	Body         string             `json:"body"` // the exact JSON text sent, byte for byte
	BodySHA256   string             `json:"bodySha256"`
	ExpectedHead string             `json:"expectedHead"`
	Files        map[string]lcEntry `json:"files"`
	ManifestHash string             `json:"manifestHash"`
	Changes      lcChanges          `json:"changes"`
	CreatedAt    string             `json:"createdAt"`
	// A definite refusal (the server applied nothing). Kept until the next sync or pull.
	Refusal *labError `json:"refusal,omitempty"`
}

type lcChanges struct {
	Added       []string `json:"added"`
	Modified    []string `json:"modified"`
	Deleted     []string `json:"deleted"`
	ModeChanged []string `json:"modeChanged"`
}

func (c lcChanges) count() int {
	return len(c.Added) + len(c.Modified) + len(c.Deleted) + len(c.ModeChanged)
}

// lcOp is one step of a pull or restore. Old is what the path must hold before it is changed
// (nil: absent), New what it holds after (nil: deleted). Staged names the verified bytes.
type lcOp struct {
	Path   string   `json:"path"`
	Old    *lcEntry `json:"old,omitempty"`
	New    *lcEntry `json:"new,omitempty"`
	Staged string   `json:"staged,omitempty"`
}

type lcPullPlan struct {
	Version      int                `json:"version"`
	Kind         string             `json:"kind"` // checkout or pull
	From         string             `json:"from"`
	To           string             `json:"to"`
	ManifestHash string             `json:"manifestHash"`
	Files        map[string]lcEntry `json:"files"`
	Ops          []lcOp             `json:"ops"`
	CreatedAt    string             `json:"createdAt"`
}

func lcNow() string { return time.Now().UTC().Format(time.RFC3339) }

// lcErr is a local refusal in the same machine-readable shape as a server refusal. Status 0
// means nothing was sent (or the server's answer isn't the problem).
func lcErr(reason string, details map[string]any, format string, a ...any) *labError {
	e := &labError{Reason: reason, Message: fmt.Sprintf(format, a...)}
	if details == nil {
		details = map[string]any{}
	}
	details["local"] = true
	e.Body, _ = json.Marshal(details)
	return e
}

// lcWithDetails adds local facts (pending key, unsent paths) to a server refusal.
func lcWithDetails(le *labError, extra map[string]any) *labError {
	out := *le
	merged := map[string]any{}
	if len(le.Body) > 0 {
		var srv map[string]any
		if json.Unmarshal(le.Body, &srv) == nil {
			merged = srv
		}
	}
	for k, v := range extra {
		merged[k] = v
	}
	out.Body, _ = json.Marshal(merged)
	return &out
}

// --- paths ---

// lcCheckPath applies the lab's path rules locally, so nothing a server (or a local file
// name) says is used before it is known to be a plain relative path.
func lcCheckPath(p string) error {
	bad := func(why string) error {
		return lcErr("invalid_path", map[string]any{"path": p}, "%q: %s", p, why)
	}
	switch {
	case p == "":
		return bad("empty path")
	case len(p) > lcMaxPathBytes:
		return bad(fmt.Sprintf("longer than %d bytes", lcMaxPathBytes))
	case !utf8.ValidString(p):
		return bad("not valid UTF-8")
	case strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/"):
		return bad("must be relative, without a leading or trailing /")
	case strings.ContainsRune(p, '\\'):
		return bad(`contains \`)
	case filepath.IsAbs(p) || filepath.VolumeName(p) != "":
		return bad("absolute path")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || (r == ':' && runtime.GOOS == "windows") {
			return bad("contains a control or reserved character")
		}
	}
	for i, s := range strings.Split(p, "/") {
		switch {
		case s == "" || s == "." || s == "..":
			return bad("empty, . or .. segment")
		case len(s) > lcMaxSegment:
			return bad(fmt.Sprintf("a segment is longer than %d bytes", lcMaxSegment))
		case strings.HasSuffix(s, ".") || strings.HasSuffix(s, " "):
			return bad("a segment ends in a dot or space")
		case lcIsGit(s):
			return bad(".git is reserved")
		case i == 0 && lcIsMeta(s):
			return bad(".unbottle/ is reserved for checkout metadata")
		}
	}
	return nil
}

func lcIsGit(s string) bool {
	t := strings.ToLower(strings.TrimRight(s, ". "))
	return t == ".git" || t == "git~1"
}

func lcIsMeta(s string) bool {
	t := strings.ToLower(strings.TrimRight(s, ". "))
	return t == lcMetaDir || t == "unbott~1"
}

// lcCheckManifest checks a whole snapshot: every path, mode and digest, limits, and that no
// two paths collide by case or as file and folder.
func lcCheckManifest(files map[string]lcEntry) error {
	if len(files) > lcMaxFiles {
		return lcErr("too_large", map[string]any{"files": len(files)}, "%d files; a revision holds at most %d", len(files), lcMaxFiles)
	}
	var total int64
	folded := map[string]string{}
	for p, e := range files {
		if err := lcCheckPath(p); err != nil {
			return err
		}
		if e.Mode != "file" && e.Mode != "executable" {
			return lcErr("unsupported_mode", map[string]any{"path": p, "mode": e.Mode}, "%s: mode %q isn't file or executable", p, e.Mode)
		}
		if b, err := hex.DecodeString(e.SHA256); err != nil || len(b) != sha256.Size || e.Size < 0 {
			return lcErr("invalid_input", map[string]any{"path": p}, "%s: invalid digest or size", p)
		}
		if e.Size > lcMaxFileBytes {
			return lcErr("too_large", map[string]any{"path": p, "size": e.Size}, "%s is larger than %d bytes", p, lcMaxFileBytes)
		}
		total += e.Size
		f := strings.ToLower(p)
		if o, dup := folded[f]; dup {
			return lcErr("path_collision", map[string]any{"paths": []string{o, p}}, "%s and %s differ only in case", o, p)
		}
		folded[f] = p
	}
	if total > lcMaxTotalBytes {
		return lcErr("too_large", map[string]any{"totalBytes": total}, "%d bytes; a revision holds at most %d", total, lcMaxTotalBytes)
	}
	for f, p := range folded {
		for dir := path.Dir(f); dir != "."; dir = path.Dir(dir) {
			if o, clash := folded[dir]; clash {
				return lcErr("path_collision", map[string]any{"paths": []string{o, p}}, "%s is both a file and a folder of %s", o, p)
			}
		}
	}
	return nil
}

func lcManifestHash(files map[string]lcEntry) string {
	paths := lcSorted(files)
	h := sha256.New()
	h.Write([]byte("unbottle-lab-manifest-v1\n"))
	for _, p := range paths {
		e := files[p]
		mode := "100644"
		if e.Mode == "executable" {
			mode = "100755"
		}
		fmt.Fprintf(h, "%s %s %d %s\n", mode, e.SHA256, e.Size, p)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func lcSorted[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- the checkout directory ---

type lcTree struct {
	Dir   string
	root  *os.Root // the checkout
	meta  *os.Root // .unbottle inside it
	State *lcState
}

func (t *lcTree) Close() {
	if t.meta != nil {
		t.meta.Close()
	}
	if t.root != nil {
		t.root.Close()
	}
}

// lcOpenTree opens an existing checkout. Only a directory that already holds this client's
// metadata is accepted; nothing above or around it is looked at.
func lcOpenTree(dir string) (*lcTree, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() {
		return nil, lcErr("not_a_checkout", map[string]any{"dir": abs}, "%s isn't a directory (a symlink isn't accepted either)", abs)
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	t := &lcTree{Dir: abs, root: root}
	mi, err := root.Lstat(lcMetaDir)
	if err != nil || !mi.IsDir() {
		t.Close()
		return nil, lcErr("not_a_checkout", map[string]any{"dir": abs}, "%s isn't a lab checkout (no %s/ folder); create one with: unbottle lab checkout <repo> <change> <new-dir>", abs, lcMetaDir)
	}
	if !lcPrivate(mi, 0o700) {
		t.Close()
		return nil, lcErr("metadata_unsafe", map[string]any{"dir": abs}, "%s/%s is readable or writable by others (%v); restore it to 0700", abs, lcMetaDir, mi.Mode().Perm())
	}
	if t.meta, err = root.OpenRoot(lcMetaDir); err != nil {
		t.Close()
		return nil, err
	}
	if st, err := t.meta.Stat("."); err != nil || !os.SameFile(mi, st) {
		t.Close()
		return nil, lcErr("metadata_unsafe", map[string]any{"dir": abs}, "%s/%s changed while being opened", abs, lcMetaDir)
	}
	var st lcState
	if err := t.readMeta(lcStateFile, &st); err != nil {
		t.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, lcErr("not_a_checkout", map[string]any{"dir": abs}, "%s has no %s/%s", abs, lcMetaDir, lcStateFile)
		}
		return nil, err
	}
	if st.Version != lcVersion || st.Server == "" || st.Repo == "" || st.Change == "" || st.Owner.ID == 0 {
		t.Close()
		return nil, lcErr("metadata_unsafe", map[string]any{"dir": abs}, "%s/%s/%s is incomplete or from another version", abs, lcMetaDir, lcStateFile)
	}
	if st.Files == nil {
		st.Files = map[string]lcEntry{}
	}
	if err := lcCheckManifest(st.Files); err != nil {
		t.Close()
		return nil, fmt.Errorf("checkout metadata: %w", err)
	}
	t.State = &st
	return t, nil
}

// lcPrivate reports whether info's permissions are no broader than max (not checked on
// Windows, where they don't describe access).
func lcPrivate(info fs.FileInfo, max fs.FileMode) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&^max == 0
}

// readMeta decodes one metadata file: a regular, private file (no links).
func (t *lcTree) readMeta(name string, v any) error {
	info, err := t.meta.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return lcErr("metadata_unsafe", map[string]any{"file": name}, "%s/%s isn't a regular file", lcMetaDir, name)
	}
	if !lcPrivate(info, 0o600) {
		return lcErr("metadata_unsafe", map[string]any{"file": name}, "%s/%s is readable or writable by others (%v)", lcMetaDir, name, info.Mode().Perm())
	}
	b, err := lcReadNoFollow(t.meta, name, 64<<20)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s/%s: %w", lcMetaDir, name, err)
	}
	return nil
}

func (t *lcTree) writeMeta(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return lcWriteAtomic(t.meta, name, append(b, '\n'), 0o600)
}

func (t *lcTree) hasMeta(name string) bool {
	_, err := t.meta.Lstat(name)
	return err == nil
}

// lock makes this process the checkout's only writer until unlock: sync, pull, restore and
// each watch step take it, so two commands never build or send requests at the same time.
// A lock left by a process that no longer runs is taken over.
func (t *lcTree) lock() error {
	for attempt := 0; attempt < 2; attempt++ {
		f, err := t.meta.OpenFile(lcLockFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		b, _ := lcReadNoFollow(t.meta, lcLockFile, 64)
		var pid int
		fmt.Sscanf(string(b), "%d", &pid)
		if pid > 0 && lcAlive(pid) {
			return lcErr("checkout_busy", map[string]any{"pid": pid}, "another unbottle command (pid %d) is using this checkout; wait for it, or stop it (remove %s/%s only if that process is gone)", pid, lcMetaDir, lcLockFile)
		}
		t.meta.Remove(lcLockFile)
	}
	return lcErr("checkout_busy", nil, "couldn't take %s/%s", lcMetaDir, lcLockFile)
}

func (t *lcTree) unlock() { t.meta.Remove(lcLockFile) }

func lcAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (t *lcTree) saveState() error {
	t.State.UpdatedAt = lcNow()
	return t.writeMeta(lcStateFile, t.State)
}

// lcWriteAtomic replaces name in r: temporary file, fsync, rename, directory fsync.
func lcWriteAtomic(r *os.Root, name string, data []byte, perm fs.FileMode) error {
	tmp := ".tmp-" + lcRandHex(8)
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
	lcSyncDir(r, path.Dir(name))
	return nil
}

func lcSyncDir(r *os.Root, dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := r.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

func lcRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// lcReadNoFollow reads a regular file inside r, refusing links (checked before and after
// opening, so a swap in between is noticed) and anything larger than limit.
func lcReadNoFollow(r *os.Root, name string, limit int64) ([]byte, error) {
	before, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, lcErr("unsupported_file", map[string]any{"path": name}, "%s isn't a regular file (symlinks and special files aren't supported)", name)
	}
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
		return nil, lcErr("file_busy", map[string]any{"path": name}, "%s was replaced while being read; try again", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, lcErr("too_large", map[string]any{"path": name}, "%s is larger than %d bytes", name, limit)
	}
	return b, nil
}

// --- ignore rules ---

type lcRule struct {
	pat      string
	dirOnly  bool
	anchored bool
}

type lcIgnore struct{ rules []lcRule }

func lcParseIgnore(src string) []lcRule {
	var out []lcRule
	for _, l := range strings.Split(src, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "!") {
			continue
		}
		r := lcRule{}
		if strings.HasSuffix(l, "/") {
			r.dirOnly, l = true, strings.TrimRight(l, "/")
		}
		if strings.HasPrefix(l, "/") {
			r.anchored, l = true, strings.TrimLeft(l, "/")
		}
		if strings.Contains(l, "/") {
			r.anchored = true
		}
		if l == "" {
			continue
		}
		if _, err := path.Match(l, ""); err != nil {
			continue
		}
		r.pat = l
		out = append(out, r)
	}
	return out
}

// lcLoadIgnore reads the local .unbottle/ignore and a shared .unbottleignore (both optional,
// both regular files only).
func (t *lcTree) loadIgnore() *lcIgnore {
	ig := &lcIgnore{}
	if b, err := lcReadNoFollow(t.meta, lcIgnoreFile, 1<<20); err == nil {
		ig.rules = append(ig.rules, lcParseIgnore(string(b))...)
	}
	if b, err := lcReadNoFollow(t.root, lcSharedIgnore, 1<<20); err == nil {
		ig.rules = append(ig.rules, lcParseIgnore(string(b))...)
	}
	return ig
}

// match reports whether rel (a file, or a folder when isDir) or any folder above it is ignored.
func (ig *lcIgnore) match(rel string, isDir bool) bool {
	segs := strings.Split(rel, "/")
	for i := range segs {
		prefix := strings.Join(segs[:i+1], "/")
		dir := i < len(segs)-1 || isDir
		for _, r := range ig.rules {
			if r.dirOnly && !dir {
				continue
			}
			subject := segs[i]
			if r.anchored {
				subject = prefix
			}
			if ok, _ := path.Match(r.pat, subject); ok {
				return true
			}
		}
	}
	return false
}

// --- scanning ---

type lcFile struct {
	lcEntry
	data []byte
}

type lcScan struct {
	Files   map[string]lcFile
	Ignored int
}

// scan reads every file of the checkout that isn't ignored. Tracked files are read even
// inside ignored folders. .git and the checkout's .unbottle/ are never read.
func (t *lcTree) scan() (*lcScan, error) {
	ig := t.loadIgnore()
	trackedDirs := map[string]bool{}
	for p := range t.State.Files {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			trackedDirs[d] = true
		}
	}
	out := &lcScan{Files: map[string]lcFile{}}
	var total int64
	visited := 0
	err := fs.WalkDir(t.root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // removed while being listed: it's simply gone
		}
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if visited++; visited > lcMaxWalk {
			return lcErr("too_large", nil, "more than %d entries in the checkout; ignore caches and build output in %s/%s", lcMaxWalk, lcMetaDir, lcIgnoreFile)
		}
		name := d.Name()
		if lcIsGit(name) || (rel == name && lcIsMeta(name)) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		_, tracked := t.State.Files[rel]
		if !tracked && !d.IsDir() && strings.HasPrefix(name, lcTmpPrefix) {
			return nil // an unfinished write by this client
		}
		if d.IsDir() {
			if !trackedDirs[rel] && ig.match(rel, true) {
				out.Ignored++
				return fs.SkipDir
			}
			return nil
		}
		if !tracked && ig.match(rel, false) {
			out.Ignored++
			return nil
		}
		if !d.Type().IsRegular() {
			kind := "special file"
			if d.Type()&fs.ModeSymlink != 0 {
				kind = "symlink"
			}
			return lcErr("unsupported_file", map[string]any{"path": rel, "kind": kind}, "%s is a %s; only regular files can be synced (remove it or list it in %s/%s)", rel, kind, lcMetaDir, lcIgnoreFile)
		}
		if err := lcCheckPath(rel); err != nil {
			return err
		}
		b, info, err := t.readAt(rel, lcMaxFileBytes)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil // removed while being listed
		}
		var se *lcShapeErr
		if errors.As(err, &se) {
			return lcErr("file_busy", map[string]any{"path": rel}, "%s changed while being read (%v); try again", rel, err)
		}
		if err != nil {
			return err
		}
		total += int64(len(b))
		if total > lcMaxTotalBytes {
			return lcErr("too_large", nil, "the checkout holds more than %d bytes of files", lcMaxTotalBytes)
		}
		sum := sha256.Sum256(b)
		e := lcEntry{Mode: lcModeOf(info, t.State.Files[rel].Mode), Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}
		out.Files[rel] = lcFile{lcEntry: e, data: b}
		return nil
	})
	if err != nil {
		return nil, err
	}
	entries := make(map[string]lcEntry, len(out.Files))
	for p, f := range out.Files {
		entries[p] = f.lcEntry
	}
	if err := lcCheckManifest(entries); err != nil {
		return nil, err
	}
	return out, nil
}

func lcModeOf(info fs.FileInfo, tracked string) string {
	if runtime.GOOS == "windows" {
		if tracked == "" {
			return "file"
		}
		return tracked
	}
	if info.Mode().Perm()&0o100 != 0 {
		return "executable"
	}
	return "file"
}

// lcDiff lists what changed from old to new.
func lcDiff(old map[string]lcEntry, cur map[string]lcEntry) lcChanges {
	c := lcChanges{Added: []string{}, Modified: []string{}, Deleted: []string{}, ModeChanged: []string{}}
	for _, p := range lcSorted(cur) {
		o, had := old[p]
		n := cur[p]
		switch {
		case !had:
			c.Added = append(c.Added, p)
		case o.SHA256 != n.SHA256 || o.Size != n.Size:
			c.Modified = append(c.Modified, p)
		case o.Mode != n.Mode:
			c.ModeChanged = append(c.ModeChanged, p)
		}
	}
	for _, p := range lcSorted(old) {
		if _, still := cur[p]; !still {
			c.Deleted = append(c.Deleted, p)
		}
	}
	return c
}

func (s *lcScan) entries() map[string]lcEntry {
	out := make(map[string]lcEntry, len(s.Files))
	for p, f := range s.Files {
		out[p] = f.lcEntry
	}
	return out
}

// --- HTTP ---

var lcClient = &http.Client{Timeout: 2 * time.Minute}

// lcNetErr: no usable answer arrived (the request may or may not have been applied).
type lcNetErr struct{ err error }

func (e *lcNetErr) Error() string { return e.err.Error() }
func (e *lcNetErr) Unwrap() error { return e.err }

// lcDo is labDo with a context and an exact request body, so a journaled request is resent
// byte for byte and Ctrl-C can stop a request in flight.
func lcDo(ctx context.Context, method, p string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+p, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok := envOr("UNBOTTLE_TOKEN", cfg.tokenFor(base)); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := lcClient.Do(req)
	if err != nil {
		return nil, &lcNetErr{fmt.Errorf("can't reach Unbottle at %s: %w", base, err)}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, &labError{Status: 401, Reason: "unauthenticated", Message: "not signed in to " + base + "; run: unbottle auth login"}
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		e := &labError{Status: resp.StatusCode}
		var parsed struct {
			Error  string `json:"error"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(b, &parsed) == nil {
			e.Message, e.Reason, e.Body = parsed.Error, parsed.Reason, b
		} else {
			e.Message = strings.TrimSpace(string(b))
			if len(e.Message) > 300 {
				e.Message = e.Message[:300]
			}
		}
		return nil, e
	}
	return resp, nil
}

func lcGet(ctx context.Context, p string, out any) error {
	resp, err := lcDo(ctx, "GET", p, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return &lcNetErr{fmt.Errorf("reading the answer to %s: %w", p, err)}
	}
	return nil
}

// lcTransient: the request may succeed if repeated unchanged (network, sign-in, overload,
// server errors). Everything else is a definite refusal.
func lcTransient(err error) bool {
	var ne *lcNetErr
	if errors.As(err, &ne) {
		return !errors.Is(err, context.Canceled)
	}
	var le *labError
	if !errors.As(err, &le) {
		return false
	}
	if le.Status == 0 {
		return le.Reason == "unreachable" || le.Reason == "file_busy" || le.Reason == "checkout_busy"
	}
	switch le.Status {
	case 401, 403, 404, 408, 425, 429:
		return true
	}
	return le.Status >= 500
}

func lcNormServer(u string) string {
	pu, err := url.Parse(strings.TrimRight(u, "/"))
	if err != nil || pu.Host == "" {
		return strings.TrimRight(u, "/")
	}
	return strings.ToLower(pu.Scheme) + "://" + strings.ToLower(pu.Host) + strings.TrimRight(pu.Path, "/")
}

type lcMe struct {
	User   string `json:"user"`
	UserID int64  `json:"userId"`
	Tenant struct {
		Slug string `json:"slug"`
	} `json:"tenant"`
}

func lcWhoAmI(ctx context.Context) (*lcMe, error) {
	var me lcMe
	if err := lcGet(ctx, "/api/me", &me); err != nil {
		return nil, err
	}
	if me.UserID == 0 {
		return nil, lcErr("identity_unknown", nil, "the server didn't say who is signed in")
	}
	return &me, nil
}

// verify checks that this command talks to the checkout's server, as its owner, in its
// tenant, before anything is read or written.
func (t *lcTree) verify(ctx context.Context) error {
	if lcNormServer(base) != lcNormServer(t.State.Server) {
		return lcErr("server_mismatch", map[string]any{"checkout": t.State.Server, "configured": base},
			"this checkout belongs to %s but the CLI is configured for %s; set UNBOTTLE_URL=%s", t.State.Server, base, t.State.Server)
	}
	me, err := lcWhoAmI(ctx)
	if err != nil {
		return err
	}
	if me.UserID != t.State.Owner.ID || me.Tenant.Slug != t.State.Tenant {
		return lcErr("identity_mismatch", map[string]any{
			"checkout": map[string]any{"userId": t.State.Owner.ID, "user": t.State.Owner.Login, "tenant": t.State.Tenant},
			"signedIn": map[string]any{"userId": me.UserID, "user": me.User, "tenant": me.Tenant.Slug}},
			"this checkout belongs to %s (user %d, workspace %q), not the signed-in %s (user %d, workspace %q)",
			firstOf(t.State.Owner.Login, "its owner"), t.State.Owner.ID, t.State.Tenant, firstOf(me.User, "user"), me.UserID, me.Tenant.Slug)
	}
	return nil
}

func (t *lcTree) changePath(rest string) string {
	return labPath(t.State.Repo, "/changes/"+url.PathEscape(t.State.Change)+rest)
}

type lcChangeView struct {
	ID      string `json:"id"`
	IsOwner bool   `json:"isOwner"`
	Owner   lcUser `json:"owner"`
	Head    *struct {
		ID string `json:"id"`
	} `json:"head"`
}

type lcManifest struct {
	ManifestHash string `json:"manifestHash"`
	Entries      []struct {
		Path   string `json:"path"`
		Mode   string `json:"mode"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	} `json:"entries"`
}

// lcFetchManifest reads and checks an exact revision's file list.
func lcFetchManifest(ctx context.Context, repo, rev string) (map[string]lcEntry, string, error) {
	var m lcManifest
	if err := lcGet(ctx, revPath(repo, rev, "/manifest"), &m); err != nil {
		return nil, "", err
	}
	files := make(map[string]lcEntry, len(m.Entries))
	for _, e := range m.Entries {
		if _, dup := files[e.Path]; dup {
			return nil, "", lcErr("path_collision", map[string]any{"paths": []string{e.Path}}, "the server listed %s twice", e.Path)
		}
		files[e.Path] = lcEntry{Mode: e.Mode, Size: e.Size, SHA256: strings.ToLower(strings.TrimPrefix(e.SHA256, "sha256:"))}
	}
	if err := lcCheckManifest(files); err != nil {
		return nil, "", fmt.Errorf("revision %s can't be written here: %w", rev, err)
	}
	if got := lcManifestHash(files); m.ManifestHash != "" && got != m.ManifestHash {
		return nil, "", lcErr("manifest_mismatch", map[string]any{"revision": rev}, "revision %s's file list doesn't match its manifest hash", rev)
	}
	return files, lcManifestHash(files), nil
}

// --- applying files (pull, checkout, restore) ---
//
// Every read, delete, mode change and write inside the checkout goes through a handle on the
// path's folder, opened one real folder at a time from the checkout root: each level is
// Lstat'ed, must be a folder (not a link), and the opened handle must be that same folder.
// The last step (unlinkat, renameat, fchmod on an opened file) is relative to that handle and
// never follows a link. So a link anywhere on the path, for example src -> .git, stops the
// operation instead of reaching through it. What remains assumed: no other process swaps
// files under the checkout in the instant between a check and the operation on the same
// handle (a content change there can be lost; a link can't be followed), and no bind mounts
// or other non-link redirections inside the checkout.

// lcShapeErr: something other than a regular file where a file is expected (Self), or a
// non-folder above it (At names that ancestor).
type lcShapeErr struct {
	Path string
	At   string
	Kind string // folder, file, link, special
	Self bool
}

func (e *lcShapeErr) Error() string {
	if e.Self {
		return fmt.Sprintf("%s exists locally as a %s", e.Path, e.Kind)
	}
	return fmt.Sprintf("%s: %s above it is a %s, not a folder", e.Path, e.At, e.Kind)
}

func lcKind(m fs.FileMode) string {
	switch {
	case m.IsDir():
		return "folder"
	case m.IsRegular():
		return "file"
	case m&fs.ModeSymlink != 0:
		return "link"
	}
	return "special file"
}

// lcConflict turns a shape problem into the usual local_conflict refusal.
func lcConflict(p string, err error) error {
	var se *lcShapeErr
	if errors.As(err, &se) {
		return lcErr("local_conflict", map[string]any{"paths": []string{p}, "at": firstOf(se.At, se.Path), "kind": se.Kind}, "%v; nothing there was changed", err)
	}
	return err
}

// openParent returns a handle on p's folder and p's last segment. A missing folder is
// fs.ErrNotExist (or created, with create); a non-folder or link on the way is *lcShapeErr.
func (t *lcTree) openParent(p string, create bool) (*os.Root, string, error) {
	segs := strings.Split(p, "/")
	cur, err := t.root.OpenRoot(".")
	if err != nil {
		return nil, "", err
	}
	for i, s := range segs[:len(segs)-1] {
		at := strings.Join(segs[:i+1], "/")
		info, err := cur.Lstat(s)
		if errors.Is(err, fs.ErrNotExist) && create {
			if err = cur.Mkdir(s, 0o755); err == nil || errors.Is(err, fs.ErrExist) {
				info, err = cur.Lstat(s)
			}
		}
		if err != nil {
			cur.Close()
			return nil, "", err
		}
		if !info.IsDir() {
			cur.Close()
			return nil, "", &lcShapeErr{Path: p, At: at, Kind: lcKind(info.Mode())}
		}
		next, err := cur.OpenRoot(s)
		cur.Close()
		if err != nil {
			return nil, "", err
		}
		if st, err := next.Stat("."); err != nil || !os.SameFile(info, st) {
			next.Close()
			return nil, "", lcErr("file_busy", map[string]any{"path": at}, "%s changed while being opened; try again", at)
		}
		cur = next
	}
	return cur, segs[len(segs)-1], nil
}

// readAt reads the regular file p (no link anywhere on the path) with its Lstat info.
func (t *lcTree) readAt(p string, limit int64) ([]byte, fs.FileInfo, error) {
	dir, name, err := t.openParent(p, false)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, &lcShapeErr{Path: p, Kind: lcKind(info.Mode()), Self: true}
	}
	b, err := lcReadNoFollow(dir, name, limit)
	return b, info, err
}

// current describes what p holds now: nil when it (or a folder above it) is absent, an
// *lcShapeErr when it or a folder above it isn't what a file path needs.
func (t *lcTree) current(p string) (*lcEntry, error) {
	b, info, err := t.readAt(p, lcMaxFileBytes)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return &lcEntry{Mode: lcModeOf(info, t.State.Files[p].Mode), Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}, nil
}

func lcSame(a, b *lcEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.SHA256 == b.SHA256 && a.Size == b.Size && a.Mode == b.Mode
}

// lcPlan indexes a plan's ops by path.
type lcPlan struct {
	ops     []lcOp
	writes  map[string]*lcEntry // path -> New, for ops that leave a file
	deletes map[string]bool
}

func lcIndex(ops []lcOp) *lcPlan {
	pl := &lcPlan{ops: ops, writes: map[string]*lcEntry{}, deletes: map[string]bool{}}
	for _, op := range ops {
		if op.New == nil {
			pl.deletes[op.Path] = true
		} else {
			pl.writes[op.Path] = op.New
		}
	}
	return pl
}

// writesUnder reports whether the plan leaves a file below dir.
func (pl *lcPlan) writesUnder(dir string) bool {
	for p := range pl.writes {
		if strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

// precheck refuses a plan that would replace anything it didn't expect: each path must hold
// its Old (or already its New), every folder above a new file must be a real folder or absent
// (or a file this plan deletes), and a folder may only become a file when it holds nothing
// but files this plan deletes.
func (t *lcTree) precheck(ops []lcOp) error {
	pl := lcIndex(ops)
	var conflicts []string
	for _, op := range ops {
		cur, err := t.current(op.Path)
		var se *lcShapeErr
		switch {
		case errors.As(err, &se):
			if t.shapeDone(pl, op, se) || t.shapeAllowed(pl, op, se) {
				continue
			}
			conflicts = append(conflicts, op.Path)
			continue
		case err != nil:
			return err
		}
		if !lcSame(cur, op.Old) && !lcSame(cur, op.New) {
			conflicts = append(conflicts, op.Path)
		}
	}
	if len(conflicts) > 0 {
		return lcErr("local_conflict", map[string]any{"paths": conflicts},
			"local files are in the way of %d path(s): %s; nothing was changed (sync or move them first, or check out into a new directory)", len(conflicts), strings.Join(lcFirst(conflicts, 10), ", "))
	}
	return nil
}

// shapeAllowed: before applying, a file -> folder or folder -> file change is in the way
// only of things the plan itself removes.
func (t *lcTree) shapeAllowed(pl *lcPlan, op lcOp, se *lcShapeErr) bool {
	if !se.Self && se.Kind == "file" && pl.deletes[se.At] {
		return true // a file this plan deletes stands where a folder will be
	}
	return se.Self && se.Kind == "folder" && op.Old == nil && op.New != nil && t.emptiedBy(op.Path, pl)
}

// shapeDone: after an interruption, the tree already has the plan's new shape here. A
// deleted file whose path is now a real folder the plan fills, or lies below a file the plan
// wrote (already holding its New), is done.
func (t *lcTree) shapeDone(pl *lcPlan, op lcOp, se *lcShapeErr) bool {
	if op.New != nil {
		return false
	}
	if se.Self {
		return se.Kind == "folder" && pl.writesUnder(op.Path)
	}
	nw, ok := pl.writes[se.At]
	if !ok || se.Kind != "file" {
		return false
	}
	cur, err := t.current(se.At)
	return err == nil && lcSame(cur, nw)
}

// emptiedBy reports whether dir is a real folder holding only files the plan deletes (and
// folders of them).
func (t *lcTree) emptiedBy(dir string, pl *lcPlan) bool {
	parent, name, err := t.openParent(dir, false)
	if err != nil {
		return false
	}
	defer parent.Close()
	info, err := parent.Lstat(name)
	if err != nil || !info.IsDir() {
		return false
	}
	d, err := parent.OpenRoot(name)
	if err != nil {
		return false
	}
	defer d.Close()
	if st, err := d.Stat("."); err != nil || !os.SameFile(info, st) {
		return false
	}
	ok := true
	n := 0
	fs.WalkDir(d.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		if n++; err != nil || n > lcMaxWalk {
			ok = false
			return fs.SkipAll
		}
		if e.IsDir() {
			return nil
		}
		if !e.Type().IsRegular() || !pl.deletes[dir+"/"+p] {
			ok = false
			return fs.SkipAll
		}
		return nil
	})
	return ok
}

func lcFirst(s []string, n int) []string {
	if len(s) > n {
		return append(append([]string{}, s[:n]...), "…")
	}
	return s
}

// stage downloads the bytes of every op that needs them into .unbottle/staging, verifying
// size and digest. Ops whose path already holds the bytes need nothing.
func (t *lcTree) stage(ctx context.Context, repo, rev string, ops []lcOp) error {
	if err := t.meta.Mkdir(lcStagingDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if info, err := t.meta.Lstat(lcStagingDir); err != nil || !info.IsDir() {
		return lcErr("metadata_unsafe", nil, "%s/%s isn't a folder", lcMetaDir, lcStagingDir)
	}
	for i := range ops {
		op := &ops[i]
		if op.New == nil {
			continue
		}
		if op.Old != nil && op.Old.SHA256 == op.New.SHA256 {
			continue // mode change only
		}
		name := lcStagingDir + "/" + fmt.Sprintf("%04d-%s", i, op.New.SHA256[:16])
		if err := lcDownload(ctx, t.meta, name, repo, rev, op.Path, op.New); err != nil {
			return err
		}
		op.Staged = name
	}
	lcSyncDir(t.meta, lcStagingDir)
	return nil
}

func lcDownload(ctx context.Context, meta *os.Root, name, repo, rev, p string, want *lcEntry) error {
	resp, err := lcDo(ctx, "GET", revPath(repo, rev, "/raw?"+url.Values{"path": {p}}.Encode()), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	meta.Remove(name)
	f, err := meta.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, lcMaxFileBytes+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	hdr := strings.ToLower(strings.TrimPrefix(resp.Header.Get("X-Unbottle-SHA256"), "sha256:"))
	if err == nil && (n != want.Size || hex.EncodeToString(h.Sum(nil)) != want.SHA256 || hdr != "" && hdr != want.SHA256) {
		err = lcErr("download_mismatch", map[string]any{"path": p, "revision": rev}, "%s from %s doesn't match its manifest entry; nothing was changed", p, rev)
	}
	if err != nil {
		meta.Remove(name)
	}
	return err
}

// apply carries out a staged plan one path at a time. It is safe to run again after an
// interruption: a path that already holds its New is skipped, a file -> folder or folder ->
// file change that already happened is recognised, and a path holding anything else stops
// the plan with that path kept as it is.
func (t *lcTree) apply(ops []lcOp) error {
	pl := lcIndex(ops)
	changed := func(p string) error {
		return lcErr("local_conflict", map[string]any{"paths": []string{p}}, "%s changed locally during the update; it was kept", p)
	}
	for _, op := range ops { // deletions first, so a file can become a folder
		if op.New != nil {
			continue
		}
		cur, err := t.current(op.Path)
		var se *lcShapeErr
		switch {
		case errors.As(err, &se):
			if !t.shapeDone(pl, op, se) {
				return lcConflict(op.Path, err)
			}
		case err != nil:
			return err
		case cur == nil:
		case !lcSame(cur, op.Old):
			return changed(op.Path)
		default:
			if err := t.removeFile(op.Path, cur); err != nil {
				return err
			}
		}
		t.pruneEmpty(path.Dir(op.Path))
	}
	for _, op := range ops {
		if op.New == nil {
			continue
		}
		cur, err := t.current(op.Path)
		if err != nil {
			return lcConflict(op.Path, err)
		}
		switch {
		case lcSame(cur, op.New):
			continue
		case !lcSame(cur, op.Old):
			return changed(op.Path)
		case op.Staged == "": // same bytes, new mode
			if err := t.chmodFile(op.Path, cur, lcPerm(op.New.Mode)); err != nil {
				return err
			}
			continue
		}
		if err := t.writeFile(op.Path, op.Staged, op.New); err != nil {
			return lcConflict(op.Path, err)
		}
	}
	return nil
}

// removeFile unlinks p relative to its folder's handle, if it is still the file described.
func (t *lcTree) removeFile(p string, want *lcEntry) error {
	dir, name, err := t.openParent(p, false)
	if err != nil {
		return lcConflict(p, err)
	}
	defer dir.Close()
	b, err := lcReadNoFollow(dir, name, lcMaxFileBytes)
	if err != nil {
		return lcConflict(p, err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != want.SHA256 {
		return lcErr("local_conflict", map[string]any{"paths": []string{p}}, "%s changed locally during the update; it was kept", p)
	}
	if err := dir.Remove(name); err != nil {
		return err
	}
	lcSyncDir(dir, ".")
	return nil
}

// pruneEmpty removes now-empty folders from dir upwards; only real, empty folders go.
func (t *lcTree) pruneEmpty(dir string) {
	for ; dir != "." && dir != ""; dir = path.Dir(dir) {
		parent, name, err := t.openParent(dir, false)
		if err != nil {
			return
		}
		info, err := parent.Lstat(name)
		if err == nil && info.IsDir() {
			err = parent.Remove(name) // rmdir: fails unless empty
		} else if err == nil {
			err = errors.New("not a folder")
		}
		parent.Close()
		if err != nil {
			return
		}
	}
}

// chmodFile changes the mode of the opened file itself (never a link).
func (t *lcTree) chmodFile(p string, want *lcEntry, perm fs.FileMode) error {
	dir, name, err := t.openParent(p, false)
	if err != nil {
		return lcConflict(p, err)
	}
	defer dir.Close()
	before, err := dir.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return lcErr("local_conflict", map[string]any{"paths": []string{p}}, "%s changed locally during the update; it was kept", p)
	}
	f, err := dir.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if after, err := f.Stat(); err != nil || !os.SameFile(before, after) {
		return lcErr("file_busy", map[string]any{"path": p}, "%s was replaced while being changed; try again", p)
	}
	return f.Chmod(perm)
}

// writeFile copies verified staged bytes into a new temporary file in p's folder (created
// level by level as real folders) and renames it over p within that folder.
func (t *lcTree) writeFile(p, staged string, want *lcEntry) error {
	b, err := lcReadNoFollow(t.meta, staged, lcMaxFileBytes)
	if err != nil {
		return fmt.Errorf("staged copy of %s is missing (%w); start again with a new checkout", p, err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != want.SHA256 || int64(len(b)) != want.Size {
		return lcErr("metadata_unsafe", map[string]any{"path": p}, "the staged copy of %s doesn't match the plan", p)
	}
	dir, name, err := t.openParent(p, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if info, err := dir.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return &lcShapeErr{Path: p, Kind: lcKind(info.Mode()), Self: true}
	}
	tmp := lcTmpPrefix + lcRandHex(8)
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(lcPerm(want.Mode))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = dir.Rename(tmp, name) // replaces a file (or a link itself), never a folder
	}
	if err != nil {
		dir.Remove(tmp)
		return err
	}
	lcSyncDir(dir, ".")
	return nil
}

// lcTmpPrefix names a write in progress; scans never sync such names.
const lcTmpPrefix = ".unbottle-tmp-"

func lcPerm(mode string) fs.FileMode {
	if mode == "executable" {
		return 0o755
	}
	return 0o644
}

// clearStaging deletes the staged downloads one by one (regular files only), then the folder.
func (t *lcTree) clearStaging() {
	info, err := t.meta.Lstat(lcStagingDir)
	if err != nil || !info.IsDir() {
		return
	}
	d, err := t.meta.OpenRoot(lcStagingDir)
	if err != nil {
		return
	}
	if st, err := d.Stat("."); err == nil && os.SameFile(info, st) {
		if ents, err := fs.ReadDir(d.FS(), "."); err == nil {
			for _, e := range ents {
				if e.Type().IsRegular() {
					d.Remove(e.Name())
				}
			}
		}
	}
	d.Close()
	t.meta.Remove(lcStagingDir)
}

// --- pull ---

// finishPull applies a journaled pull (new or interrupted) and records its head.
func (t *lcTree) finishPull(plan *lcPullPlan) error {
	if err := t.apply(plan.Ops); err != nil {
		var le *labError
		if errors.As(err, &le) {
			return lcWithDetails(le, map[string]any{"pull": map[string]any{"from": plan.From, "to": plan.To, "journal": lcMetaDir + "/" + lcPullFile},
				"next": "the update stopped part-way and kept your file; move it aside and run unbottle lab pull again, or check out into a new directory"})
		}
		return err
	}
	t.State.Head, t.State.ManifestHash, t.State.Files = plan.To, plan.ManifestHash, plan.Files
	if err := t.saveState(); err != nil {
		return err
	}
	t.meta.Remove(lcPullFile)
	lcSyncDir(t.meta, ".")
	t.clearStaging()
	return nil
}

// resumePull finishes an interrupted pull, if there is one.
func (t *lcTree) resumePull() (bool, error) {
	if !t.hasMeta(lcPullFile) {
		return false, nil
	}
	var plan lcPullPlan
	if err := t.readMeta(lcPullFile, &plan); err != nil {
		return false, err
	}
	if plan.From != t.State.Head && plan.To != t.State.Head {
		return false, lcErr("metadata_unsafe", nil, "%s/%s doesn't continue from this checkout's head", lcMetaDir, lcPullFile)
	}
	if err := lcCheckManifest(plan.Files); err != nil {
		return false, err
	}
	for _, op := range plan.Ops {
		if err := lcCheckPath(op.Path); err != nil {
			return false, err
		}
		if op.Staged != "" && (!strings.HasPrefix(op.Staged, lcStagingDir+"/") || strings.Contains(op.Staged[len(lcStagingDir)+1:], "/") || strings.Contains(op.Staged, "..")) {
			return false, lcErr("metadata_unsafe", nil, "%s/%s names a file outside staging", lcMetaDir, lcPullFile)
		}
	}
	return true, t.finishPull(&plan)
}

type lcPullResult struct {
	Status   string        `json:"status"` // updated, up_to_date
	From     string        `json:"from,omitempty"`
	Head     string        `json:"head"`
	Applied  lcChanges     `json:"applied"`
	Kept     lcChanges     `json:"keptLocalChanges"`
	Resumed  bool          `json:"resumedInterruptedPull,omitempty"`
	Archived string        `json:"archivedRefusedRequest,omitempty"`
	Sent     *lcSyncResult `json:"sentJournaledRequest,omitempty"`
}

// pullTo moves the checkout to rev. Local edits survive when they touch other paths than
// the update; any overlap refuses the whole pull before a file changes.
func (t *lcTree) pullTo(ctx context.Context, rev, kind string) (*lcPullResult, error) {
	res := &lcPullResult{From: t.State.Head, Head: rev}
	target, hash, err := lcFetchManifest(ctx, t.State.Repo, rev)
	if err != nil {
		return nil, err
	}
	sc, err := t.scan()
	if err != nil {
		return nil, err
	}
	local := sc.entries()
	remote := lcDiff(t.State.Files, target)
	mine := lcDiff(t.State.Files, local)
	res.Applied, res.Kept = remote, mine
	touchedLocally := map[string]bool{}
	for _, l := range [][]string{mine.Added, mine.Modified, mine.Deleted, mine.ModeChanged} {
		for _, p := range l {
			touchedLocally[p] = true
		}
	}
	var ops []lcOp
	var conflicts []string
	for _, l := range [][]string{remote.Added, remote.Modified, remote.Deleted, remote.ModeChanged} {
		for _, p := range l {
			var old, nw *lcEntry
			if e, ok := t.State.Files[p]; ok {
				old = &e
			}
			if e, ok := target[p]; ok {
				nw = &e
			}
			if touchedLocally[p] {
				var cur *lcEntry
				if e, ok := local[p]; ok {
					cur = &e
				}
				if lcSame(cur, nw) {
					continue // the same edit on both sides
				}
				conflicts = append(conflicts, p)
				continue
			}
			ops = append(ops, lcOp{Path: p, Old: old, New: nw})
		}
	}
	sort.Strings(conflicts)
	if len(conflicts) > 0 {
		return nil, lcErr("local_conflict", map[string]any{"paths": conflicts, "head": rev, "acknowledged": t.State.Head},
			"your unsent edits overlap the server's changes in %d path(s): %s; nothing was changed. Sync is refused while the head moved; copy your edits aside, or check out the new head into a new directory and merge there", len(conflicts), strings.Join(lcFirst(conflicts, 10), ", "))
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].Path < ops[j].Path })
	if err := t.precheck(ops); err != nil {
		return nil, err
	}
	t.clearStaging()
	if err := t.stage(ctx, t.State.Repo, rev, ops); err != nil {
		t.clearStaging()
		return nil, err
	}
	plan := &lcPullPlan{Version: lcVersion, Kind: kind, From: t.State.Head, To: rev, ManifestHash: hash, Files: target, Ops: ops, CreatedAt: lcNow()}
	if err := t.writeMeta(lcPullFile, plan); err != nil {
		t.clearStaging()
		return nil, err
	}
	if lcTestHookAfterPullJournal != nil {
		if err := lcTestHookAfterPullJournal(t); err != nil {
			return nil, err
		}
	}
	if err := t.finishPull(plan); err != nil {
		return nil, err
	}
	res.Status = "updated"
	return res, nil
}

// lcTestHookAfterPullJournal lets tests interrupt a pull between journaling and applying.
var lcTestHookAfterPullJournal func(t *lcTree) error

// --- sync ---

type lcSyncResult struct {
	Status         string    `json:"status"` // saved, replayed, clean
	Revision       string    `json:"revision,omitempty"`
	ExpectedHead   string    `json:"expectedHead,omitempty"`
	IdempotencyKey string    `json:"idempotencyKey,omitempty"`
	Changes        lcChanges `json:"changes"`
	FromJournal    bool      `json:"fromJournal,omitempty"`
	Archived       string    `json:"archived,omitempty"`
}

type lcSaveOp struct {
	Op            string  `json:"op"`
	Path          string  `json:"path"`
	Mode          string  `json:"mode,omitempty"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 *string `json:"contentBase64,omitempty"`
}

type lcSaveBody struct {
	ExpectedHead   string     `json:"expectedHead"`
	IdempotencyKey string     `json:"idempotencyKey"`
	Message        string     `json:"message"`
	Operations     []lcSaveOp `json:"operations"`
}

// buildPending turns the scan's differences from the acknowledged snapshot into one save
// request, journaled on disk before anything is sent.
func (t *lcTree) buildPending(sc *lcScan, msg string) (*lcPending, error) {
	cur := sc.entries()
	ch := lcDiff(t.State.Files, cur)
	if ch.count() == 0 {
		return nil, nil
	}
	if ch.count() > lcMaxOps {
		return nil, lcErr("too_large", map[string]any{"operations": ch.count()}, "%d changed paths; a save holds at most %d operations (sync more often)", ch.count(), lcMaxOps)
	}
	var ops []lcSaveOp
	for _, l := range [][]string{ch.Added, ch.Modified, ch.ModeChanged} {
		for _, p := range l {
			f := sc.Files[p]
			op := lcSaveOp{Op: "put", Path: p, Mode: f.Mode}
			if utf8.Valid(f.data) && !bytes.ContainsRune(f.data, 0) {
				s := string(f.data)
				op.Content = &s
			} else {
				s := base64.StdEncoding.EncodeToString(f.data)
				op.ContentBase64 = &s
			}
			ops = append(ops, op)
		}
	}
	for _, p := range ch.Deleted {
		ops = append(ops, lcSaveOp{Op: "delete", Path: p})
	}
	sort.SliceStable(ops, func(i, j int) bool { return ops[i].Path < ops[j].Path })
	key := "lcsync-" + lcRandHex(16)
	body, err := json.Marshal(lcSaveBody{ExpectedHead: t.State.Head, IdempotencyKey: key, Message: msg, Operations: ops})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	p := &lcPending{Version: lcVersion, Key: key, Method: "POST", Route: t.changePath("/saves"), Body: string(body), BodySHA256: hex.EncodeToString(sum[:]),
		ExpectedHead: t.State.Head, Files: cur, ManifestHash: lcManifestHash(cur), Changes: ch, CreatedAt: lcNow()}
	if err := t.writeMeta(lcPendingFile, p); err != nil {
		return nil, fmt.Errorf("journaling the save before sending: %w", err)
	}
	return p, nil
}

func (t *lcTree) loadPending() (*lcPending, error) {
	if !t.hasMeta(lcPendingFile) {
		return nil, nil
	}
	var p lcPending
	if err := t.readMeta(lcPendingFile, &p); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(p.Body))
	if hex.EncodeToString(sum[:]) != p.BodySHA256 || p.Route != t.changePath("/saves") || p.Method != "POST" {
		return nil, lcErr("metadata_unsafe", nil, "%s/%s was altered; move it aside to continue", lcMetaDir, lcPendingFile)
	}
	if err := lcCheckManifest(p.Files); err != nil {
		return nil, err
	}
	return &p, nil
}

// archivePending moves a refused request out of the way, keeping it for inspection.
func (t *lcTree) archivePending(p *lcPending) (string, error) {
	if err := t.meta.Mkdir(lcRefusedDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	name := lcRefusedDir + "/" + p.Key + ".json"
	if err := t.meta.Rename(lcPendingFile, name); err != nil {
		return "", err
	}
	lcSyncDir(t.meta, ".")
	return lcMetaDir + "/" + name, nil
}

// send delivers a journaled request. Accepted (or replayed): the acknowledged snapshot moves
// and the journal goes. Refused: the journal stays with the refusal. Unanswered: it stays as
// it was, to be sent again unchanged.
func (t *lcTree) send(ctx context.Context, p *lcPending) (*lcSyncResult, error) {
	resp, err := lcDo(ctx, p.Method, p.Route, []byte(p.Body))
	if lcTestHookAfterSend != nil {
		lcTestHookAfterSend()
	}
	if err != nil {
		details := map[string]any{"pending": map[string]any{"idempotencyKey": p.Key, "journal": lcMetaDir + "/" + lcPendingFile, "expectedHead": p.ExpectedHead}}
		var le *labError
		if !errors.As(err, &le) {
			return nil, lcErr("unreachable", details, "%v; the request is journaled and will be resent unchanged by the next sync", err)
		}
		if !lcTransient(err) {
			p.Refusal = le
			if werr := t.writeMeta(lcPendingFile, p); werr != nil {
				return nil, werr
			}
			details["localFilesKept"] = true
			switch le.Reason {
			case "stale_head":
				details["next"] = "your workspace head moved on the server; run unbottle lab pull (unsent edits are kept when they don't overlap), then sync"
			case "idempotency_mismatch":
				details["next"] = "the server holds a different request under this key; the next sync sends a new one"
			default:
				details["next"] = "fix the files named here; the next sync sends a new request"
			}
		} else {
			details["next"] = "the request is journaled; the next sync resends it unchanged"
		}
		return nil, lcWithDetails(le, details)
	}
	defer resp.Body.Close()
	var out struct {
		Revision struct {
			ID struct {
				ID string `json:"id"`
			} `json:"id"`
			ManifestHash string `json:"manifestHash"`
		} `json:"revision"`
		Replayed bool `json:"replayed"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&out); err != nil || out.Revision.ID.ID == "" {
		return nil, lcErr("unreachable", map[string]any{"pending": p.Key}, "the server's answer couldn't be read; the request stays journaled and the next sync resends it")
	}
	files, hash := p.Files, p.ManifestHash
	if out.Revision.ManifestHash != "" && out.Revision.ManifestHash != hash {
		// Trust the server's snapshot; whatever differs locally shows up as unsent edits.
		if files, hash, err = lcFetchManifest(ctx, t.State.Repo, out.Revision.ID.ID); err != nil {
			return nil, err
		}
	}
	t.State.Head, t.State.Files, t.State.ManifestHash = out.Revision.ID.ID, files, hash
	if err := t.saveState(); err != nil {
		return nil, err
	}
	if err := t.meta.Remove(lcPendingFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	lcSyncDir(t.meta, ".")
	st := "saved"
	if out.Replayed {
		st = "replayed"
	}
	return &lcSyncResult{Status: st, Revision: out.Revision.ID.ID, ExpectedHead: p.ExpectedHead, IdempotencyKey: p.Key, Changes: p.Changes}, nil
}

// lcTestHookAfterSend runs after each save attempt returns (tests edit files "in flight").
var lcTestHookAfterSend func()

// settlePending resends a journaled request, or clears one the server definitely refused.
// It returns the result of a resend, if one happened.
func (t *lcTree) settlePending(ctx context.Context, forPull bool) (*lcSyncResult, string, error) {
	p, err := t.loadPending()
	if err != nil || p == nil {
		return nil, "", err
	}
	if p.Refusal != nil {
		if p.Refusal.Reason == "stale_head" && !forPull {
			return nil, "", lcWithDetails(p.Refusal, map[string]any{"pending": p.Key, "localFilesKept": true,
				"next": "your workspace head moved on the server; run unbottle lab pull, then sync"})
		}
		archived, err := t.archivePending(p)
		return nil, archived, err
	}
	res, err := t.send(ctx, p)
	if res != nil {
		res.FromJournal = true
	}
	return res, "", err
}

// syncOnce settles a journaled request, then saves whatever else differs.
func (t *lcTree) syncOnce(ctx context.Context, msg string) ([]*lcSyncResult, error) {
	if t.hasMeta(lcPullFile) {
		return nil, lcErr("pull_incomplete", nil, "an update was interrupted; run unbottle lab pull to finish it first")
	}
	var results []*lcSyncResult
	res, archived, err := t.settlePending(ctx, false)
	if err != nil {
		return nil, err
	}
	if res != nil {
		results = append(results, res)
	}
	if archived != "" {
		results = append(results, &lcSyncResult{Status: "refused_request_archived", Archived: archived, Changes: lcDiff(nil, nil)})
	}
	sc, err := t.scan()
	if err != nil {
		return results, err
	}
	p, err := t.buildPending(sc, msg)
	if err != nil {
		return results, err
	}
	if p == nil {
		if len(results) == 0 {
			results = append(results, &lcSyncResult{Status: "clean", Changes: lcDiff(nil, nil)})
		}
		return results, nil
	}
	res, err = t.send(ctx, p)
	if err != nil {
		return results, err
	}
	return append(results, res), nil
}

// --- commands ---

// lcDirArgs parses "[<dir>]" plus flags; -C also names the directory.
func lcDirArgs(name string, args []string, define func(fs *flag.FlagSet)) (string, []string, error) {
	var dir string
	pos, err := labFlags(name, args, func(fs *flag.FlagSet) {
		fs.StringVar(&dir, "C", "", "checkout directory (default: current directory)")
		if define != nil {
			define(fs)
		}
	})
	if err != nil {
		return "", nil, err
	}
	return dir, pos, nil
}

func lcOneDir(name, use string, args []string, define func(fs *flag.FlagSet)) (string, error) {
	dir, pos, err := lcDirArgs(name, args, define)
	if err != nil {
		return "", err
	}
	switch {
	case len(pos) > 1 || len(pos) == 1 && dir != "":
		return "", errors.New("usage: unbottle lab " + use)
	case len(pos) == 1:
		dir = pos[0]
	case dir == "":
		dir = "."
	}
	return dir, nil
}

// labCheckout: unbottle lab checkout <repo> <change> <new-dir>
func labCheckout(args []string) error {
	pos, err := labFlags("lab checkout", args, func(*flag.FlagSet) {})
	if err != nil {
		return err
	}
	if len(pos) != 3 {
		return errors.New("usage: unbottle lab " + lcUsageLine("checkout"))
	}
	out, err := lcCheckout(context.Background(), pos[0], pos[1], pos[2])
	if err != nil {
		return err
	}
	return printJSON(out)
}

func lcCheckout(ctx context.Context, repo, change, dir string) (map[string]any, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	// Refuse an occupied directory before asking the server anything.
	created := false
	if info, err := os.Lstat(abs); err == nil {
		if !info.IsDir() {
			return nil, lcErr("dir_exists", map[string]any{"dir": abs}, "%s exists and isn't a directory; choose a new directory", abs)
		}
		ents, err := os.ReadDir(abs)
		if err != nil {
			return nil, err
		}
		if len(ents) > 0 {
			return nil, lcErr("dir_not_empty", map[string]any{"dir": abs}, "%s isn't empty; checkouts go into a new or empty directory and never overwrite files", abs)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	} else {
		created = true
	}
	// Who is signed in, and is this their change? Checked before any file is downloaded.
	me, err := lcWhoAmI(ctx)
	if err != nil {
		return nil, err
	}
	var ch lcChangeView
	if err := lcGet(ctx, labPath(repo, "/changes/"+url.PathEscape(change)), &ch); err != nil {
		return nil, err
	}
	if !ch.IsOwner || ch.Head == nil || ch.Head.ID == "" || ch.Owner.ID != me.UserID {
		return nil, lcErr("not_owner", map[string]any{"change": change}, "%s isn't your change: only its owner can check out and save its workspace (use unbottle lab cat/ls for shared revisions)", change)
	}
	// Every path is checked before the directory exists.
	if _, _, err := lcFetchManifest(ctx, repo, ch.Head.ID); err != nil {
		return nil, err
	}
	if created {
		if err := os.Mkdir(abs, 0o700); err != nil {
			return nil, lcErr("dir_exists", map[string]any{"dir": abs}, "can't create %s: %v", abs, err)
		}
	} else if err := os.Chmod(abs, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	if err := root.Mkdir(lcMetaDir, 0o700); err != nil {
		root.Close()
		return nil, err
	}
	root.Chmod(lcMetaDir, 0o700)
	meta, err := root.OpenRoot(lcMetaDir)
	if err != nil {
		root.Close()
		return nil, err
	}
	t := &lcTree{Dir: abs, root: root, meta: meta, State: &lcState{Version: lcVersion, Server: base, Repo: repo, Change: change,
		Owner: lcUser{ID: me.UserID, Login: me.User}, Tenant: me.Tenant.Slug, Files: map[string]lcEntry{}, CreatedAt: lcNow()}}
	defer t.Close()
	for name, body := range map[string]string{lcIgnoreFile: lcDefaultIgnore, ".gitignore": "*\n"} {
		if err := lcWriteAtomic(meta, name, []byte(body), 0o600); err != nil {
			return nil, err
		}
	}
	if err := t.saveState(); err != nil {
		return nil, err
	}
	if err := t.lock(); err != nil {
		return nil, err
	}
	defer t.unlock()
	res, err := t.pullTo(ctx, ch.Head.ID, "checkout")
	if err != nil {
		var le *labError
		if errors.As(err, &le) {
			return nil, lcWithDetails(le, map[string]any{"dir": abs, "next": "the checkout is incomplete: run unbottle lab pull " + abs + " to finish it, or delete the directory"})
		}
		return nil, fmt.Errorf("%w (the checkout in %s is incomplete: run unbottle lab pull %s to finish it, or delete the directory)", err, abs, abs)
	}
	return map[string]any{"status": "checked_out", "dir": abs, "repo": repo, "change": change, "head": res.Head,
		"files": len(t.State.Files), "manifestHash": t.State.ManifestHash,
		"next": "edit files with any tool, then: unbottle lab sync " + abs}, nil
}

// labSync: unbottle lab sync [<dir>] [-m MSG]
func labSync(args []string) error {
	var msg string
	dir, err := lcOneDir("lab sync", lcUsageLine("sync"), args, func(fs *flag.FlagSet) {
		fs.StringVar(&msg, "m", "Sync from a local checkout", "revision message")
	})
	if err != nil {
		return err
	}
	t, err := lcOpenTree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	ctx := context.Background()
	if err := t.verify(ctx); err != nil {
		return err
	}
	if err := t.lock(); err != nil {
		return err
	}
	defer t.unlock()
	results, err := t.syncOnce(ctx, msg)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"dir": t.Dir, "change": t.State.Change, "head": t.State.Head, "results": results})
}

// labPull: unbottle lab pull [<dir>]
func labPull(args []string) error {
	dir, err := lcOneDir("lab pull", lcUsageLine("pull"), args, nil)
	if err != nil {
		return err
	}
	t, err := lcOpenTree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	res, err := t.pull(context.Background())
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"dir": t.Dir, "change": t.State.Change, "result": res})
}

func (t *lcTree) pull(ctx context.Context) (*lcPullResult, error) {
	if err := t.verify(ctx); err != nil {
		return nil, err
	}
	if err := t.lock(); err != nil {
		return nil, err
	}
	defer t.unlock()
	resumed, err := t.resumePull()
	if err != nil {
		return nil, err
	}
	sent, archived, err := t.settlePending(ctx, true)
	if err != nil {
		var le *labError
		if errors.As(err, &le) && le.Reason == "stale_head" {
			// Definitely not applied: keep it for reference and bring in the new head.
			p, perr := t.loadPending()
			if perr != nil || p == nil {
				return nil, err
			}
			if archived, perr = t.archivePending(p); perr != nil {
				return nil, perr
			}
		} else {
			return nil, err
		}
	}
	var ch lcChangeView
	if err := lcGet(ctx, t.changePath(""), &ch); err != nil {
		return nil, err
	}
	if ch.Head == nil || ch.Head.ID == "" || !ch.IsOwner {
		return nil, lcErr("not_owner", nil, "the server no longer shows this change's workspace to you")
	}
	var res *lcPullResult
	if ch.Head.ID == t.State.Head {
		sc, err := t.scan()
		if err != nil {
			return nil, err
		}
		res = &lcPullResult{Status: "up_to_date", Head: t.State.Head, Applied: lcDiff(nil, nil), Kept: lcDiff(t.State.Files, sc.entries())}
	} else if res, err = t.pullTo(ctx, ch.Head.ID, "pull"); err != nil {
		return nil, err
	}
	res.Resumed, res.Archived, res.Sent = resumed, archived, sent
	return res, nil
}

// labRestore: unbottle lab restore [-C DIR] <revision> <path>... | -all
func labRestore(args []string) error {
	var all bool
	dir, pos, err := lcDirArgs("lab restore", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&all, "all", false, "the whole snapshot: every file of the revision, and delete files it doesn't have")
	})
	if err != nil {
		return err
	}
	if dir == "" {
		dir = "."
	}
	if len(pos) < 1 || all == (len(pos) > 1) {
		return errors.New("usage: unbottle lab " + lcUsageLine("restore"))
	}
	t, err := lcOpenTree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	out, err := t.restore(context.Background(), pos[0], pos[1:], all)
	if err != nil {
		return err
	}
	return printJSON(out)
}

func (t *lcTree) restore(ctx context.Context, rev string, paths []string, all bool) (map[string]any, error) {
	if err := t.verify(ctx); err != nil {
		return nil, err
	}
	if err := t.lock(); err != nil {
		return nil, err
	}
	defer t.unlock()
	if t.hasMeta(lcPullFile) {
		return nil, lcErr("pull_incomplete", nil, "an update was interrupted; run unbottle lab pull to finish it first")
	}
	files, _, err := lcFetchManifest(ctx, t.State.Repo, rev)
	if err != nil {
		return nil, err
	}
	sc, err := t.scan()
	if err != nil {
		return nil, err
	}
	local := sc.entries()
	dirty := lcDiff(t.State.Files, local)
	want := map[string]lcEntry{}
	if all {
		if dirty.count() > 0 {
			return nil, lcErr("local_changes", map[string]any{"changes": dirty}, "restoring a whole snapshot needs a checkout without unsent edits; sync first")
		}
		want = files
	} else {
		for _, p := range paths {
			p = strings.TrimSuffix(p, "/")
			if err := lcCheckPath(p); err != nil {
				return nil, err
			}
			n := 0
			for fp, e := range files {
				if fp == p || strings.HasPrefix(fp, p+"/") {
					want[fp] = e
					n++
				}
			}
			if n == 0 {
				return nil, lcErr("not_found", map[string]any{"path": p, "revision": rev}, "%s isn't in revision %s", p, rev)
			}
		}
	}
	isDirty := map[string]bool{}
	for _, l := range [][]string{dirty.Added, dirty.Modified, dirty.Deleted, dirty.ModeChanged} {
		for _, p := range l {
			isDirty[p] = true
		}
	}
	var ops []lcOp
	var refused []string
	for _, p := range lcSorted(want) {
		nw := want[p]
		var cur *lcEntry
		if e, ok := local[p]; ok {
			cur = &e
		}
		if lcSame(cur, &nw) {
			continue
		}
		if isDirty[p] && cur != nil {
			refused = append(refused, p) // an unsent edit would be lost
			continue
		}
		ops = append(ops, lcOp{Path: p, Old: cur, New: &nw})
	}
	if all {
		for _, p := range lcSorted(local) {
			if _, keep := files[p]; !keep {
				e := local[p]
				ops = append(ops, lcOp{Path: p, Old: &e})
			}
		}
	}
	if len(refused) > 0 {
		return nil, lcErr("local_changes", map[string]any{"paths": refused}, "unsent local edits in %s would be replaced; sync or move them first", strings.Join(lcFirst(refused, 10), ", "))
	}
	if err := t.precheck(ops); err != nil {
		return nil, err
	}
	t.clearStaging()
	defer t.clearStaging()
	if err := t.stage(ctx, t.State.Repo, rev, ops); err != nil {
		return nil, err
	}
	if err := t.apply(ops); err != nil {
		return nil, err
	}
	restored, removed := []string{}, []string{}
	for _, op := range ops {
		if op.New == nil {
			removed = append(removed, op.Path)
		} else {
			restored = append(restored, op.Path)
		}
	}
	return map[string]any{"status": "restored", "dir": t.Dir, "from": rev, "restored": restored, "deleted": removed,
		"next": "these are local edits now; run unbottle lab sync to save them as a new revision (history is unchanged)"}, nil
}

// labLocalStatus: unbottle lab local status [<dir>] (offline)
func labLocalStatus(args []string) error {
	dir, err := lcOneDir("lab local status", lcUsageLine("local status"), args, nil)
	if err != nil {
		return err
	}
	t, err := lcOpenTree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	out := map[string]any{"dir": t.Dir, "server": t.State.Server, "repo": t.State.Repo, "change": t.State.Change,
		"owner": t.State.Owner, "tenant": t.State.Tenant, "head": t.State.Head, "files": len(t.State.Files),
		"pullIncomplete": t.hasMeta(lcPullFile)}
	if p, err := t.loadPending(); err != nil {
		return err
	} else if p != nil {
		out["pending"] = map[string]any{"idempotencyKey": p.Key, "expectedHead": p.ExpectedHead, "changes": p.Changes, "createdAt": p.CreatedAt, "refusal": p.Refusal}
	}
	if !t.hasMeta(lcPullFile) {
		sc, err := t.scan()
		if err != nil {
			out["scanError"] = lcErrJSON(err)
		} else {
			out["changes"] = lcDiff(t.State.Files, sc.entries())
			out["ignored"] = sc.Ignored
		}
	}
	return printJSON(out)
}

// lcErrJSON is err as it would be printed on exit: a refusal's fields, or its message.
func lcErrJSON(err error) any {
	var le *labError
	if errors.As(err, &le) {
		return le
	}
	return map[string]string{"error": err.Error()}
}

// --- watch ---

type lcWatchOpts struct {
	Interval   time.Duration
	MaxBackoff time.Duration
	Message    string
	Settle     bool
}

// labWatch: unbottle lab watch [<dir>] [-interval 2s] [-m MSG]
func labWatch(args []string) error {
	o := lcWatchOpts{}
	dir, err := lcOneDir("lab watch", lcUsageLine("watch"), args, func(fs *flag.FlagSet) {
		fs.DurationVar(&o.Interval, "interval", 2*time.Second, "how often to look for changes (at least 250ms)")
		fs.DurationVar(&o.MaxBackoff, "max-backoff", time.Minute, "longest wait between retries while the server is unreachable")
		fs.StringVar(&o.Message, "m", "Sync from a local checkout (watch)", "revision message")
		fs.BoolVar(&o.Settle, "settle", true, "wait until two looks in a row see the same changes before saving")
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return lcWatch(ctx, dir, o, os.Stdout)
}

// lcWatch polls one checkout and syncs, one request at a time. It prints one JSON object per
// line. Network trouble backs off and retries the journaled request; a stale head, a
// conflict, an identity change or a refused request stops it. Cancelling stops it at once:
// unsent files stay on disk and a request in flight stays journaled.
func lcWatch(ctx context.Context, dir string, o lcWatchOpts, w io.Writer) error {
	if o.Interval < 250*time.Millisecond {
		o.Interval = 250 * time.Millisecond
	}
	if o.MaxBackoff < o.Interval {
		o.MaxBackoff = o.Interval
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	emit := func(ev string, fields map[string]any) {
		m := map[string]any{"event": ev, "at": lcNow()}
		for k, v := range fields {
			m[k] = v
		}
		enc.Encode(m)
	}
	t, err := lcOpenTree(dir)
	if err != nil {
		return err
	}
	defer t.Close()
	stopped := func(reason string, err error) error {
		f := map[string]any{"reason": reason, "head": t.State.Head}
		if p, _ := t.loadPending(); p != nil {
			f["pending"] = p.Key
		}
		if err != nil {
			f["error"] = lcErrJSON(err)
		}
		emit("stopped", f)
		return err
	}
	if err := t.verify(ctx); err != nil {
		return stopped("identity", err)
	}
	emit("started", map[string]any{"dir": t.Dir, "change": t.State.Change, "head": t.State.Head, "interval": o.Interval.String()})
	wait := o.Interval
	lastSig := ""
	for {
		select {
		case <-ctx.Done():
			return stopped("interrupted", nil)
		case <-time.After(wait):
		}
		step, err := t.watchStep(ctx, o, &lastSig)
		if ctx.Err() != nil {
			return stopped("interrupted", nil)
		}
		if err != nil {
			if lcTransient(err) {
				wait = min(wait*2, o.MaxBackoff)
				emit("retrying", map[string]any{"error": lcErrJSON(err), "inSeconds": wait.Seconds()})
				continue
			}
			var le *labError
			reason := "error"
			if errors.As(err, &le) && le.Reason != "" {
				reason = le.Reason
			}
			return stopped(reason, err)
		}
		wait = o.Interval
		for _, r := range step {
			emit(r.Status, map[string]any{"revision": r.Revision, "idempotencyKey": r.IdempotencyKey, "changes": r.Changes, "fromJournal": r.FromJournal})
		}
	}
}

// watchStep resends a journaled request, or saves the current changes once they have held
// still for one interval (unless o.Settle is off).
func (t *lcTree) watchStep(ctx context.Context, o lcWatchOpts, lastSig *string) ([]*lcSyncResult, error) {
	if err := t.lock(); err != nil {
		return nil, err
	}
	defer t.unlock()
	if t.hasMeta(lcPullFile) {
		return nil, lcErr("pull_incomplete", nil, "an update was interrupted; run unbottle lab pull to finish it")
	}
	if t.hasMeta(lcPendingFile) {
		if err := t.verify(ctx); err != nil {
			return nil, err
		}
		res, _, err := t.settlePending(ctx, false)
		if err != nil || res == nil {
			return nil, err
		}
		return []*lcSyncResult{res}, nil
	}
	sc, err := t.scan()
	if err != nil {
		return nil, err
	}
	cur := sc.entries()
	ch := lcDiff(t.State.Files, cur)
	if ch.count() == 0 {
		*lastSig = ""
		return nil, nil
	}
	sig := lcManifestHash(cur)
	if o.Settle && sig != *lastSig {
		*lastSig = sig
		return nil, nil
	}
	*lastSig = ""
	if err := t.verify(ctx); err != nil {
		return nil, err
	}
	p, err := t.buildPending(sc, o.Message)
	if err != nil || p == nil {
		return nil, err
	}
	res, err := t.send(ctx, p)
	if err != nil {
		return nil, err
	}
	return []*lcSyncResult{res}, nil
}
