package continuous

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// Tar writes a deterministic archive of m: files only, sorted by path, mtime 0, uid/gid 0,
// mode 0644 or 0755 (USTAR, PAX headers only for paths USTAR can't hold).
func Tar(m Manifest, read Reader) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range m {
		b, err := read(e)
		if err != nil {
			return nil, err
		}
		mode := int64(0o644)
		if e.Mode == ModeExecutable {
			mode = 0o755
		}
		h := &tar.Header{Typeflag: tar.TypeReg, Name: e.Path, Mode: mode, Size: int64(len(b)), ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR}
		if len(e.Path) > 100 || !ascii(e.Path) {
			h.Format = tar.FormatPAX
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := tw.Write(b); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func ascii(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// BundleMeta describes the single commit of a Git compatibility export.
type BundleMeta struct {
	Ref     string // e.g. refs/heads/lab-release-3
	Message string
	When    time.Time
}

// Author of exported commits: a generated, no-reply identity.
const exportIdent = "Unbottle Lab <noreply@unbottle.invalid>"

// GitBundle builds a Git bundle holding one root commit with m's content, in a private
// directory under scratch that is removed afterwards. Only Git's own object writers run
// (init, fast-import, bundle) under the hardened environment of gitx: no hooks, no
// system/global configuration, no working tree, no remotes. It returns the bundle bytes
// and the commit ID; the same manifest and meta always give the same commit ID.
func GitBundle(ctx context.Context, scratch string, m Manifest, read Reader, meta BundleMeta) ([]byte, string, error) {
	if !strings.HasPrefix(meta.Ref, "refs/heads/") {
		return nil, "", fmt.Errorf("invalid export ref")
	}
	dir, err := os.MkdirTemp(scratch, "bundle-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	repo := &gitx.Mirror{Dir: filepath.Join(dir, "export.git")}
	run := func(stdin io.Reader, args ...string) ([]byte, error) {
		cmd := repo.SafeCmd(ctx, nil, args...)
		cmd.Dir = dir
		cmd.Stdin = stdin
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return nil, &gitx.ErrGit{Args: args, Stderr: strings.TrimSpace(errb.String()), Err: err}
		}
		return out.Bytes(), nil
	}
	init := exec.CommandContext(ctx, "git", "-c", "core.hooksPath="+os.DevNull, "-c", "init.templateDir=", "init", "-q", "--bare", "-b", "main", repo.Dir)
	init.Env = (&gitx.Mirror{Dir: dir}).SafeCmd(ctx, nil).Env
	init.Dir = dir
	if out, err := init.CombinedOutput(); err != nil {
		return nil, "", fmt.Errorf("git init: %v: %s", err, out)
	}

	// The fast-import stream: one blob per entry, then the commit.
	pr, pw := io.Pipe()
	go func() {
		w := bufio.NewWriter(pw)
		err := func() error {
			for i, e := range m {
				b, err := read(e)
				if err != nil {
					return err
				}
				fmt.Fprintf(w, "blob\nmark :%d\ndata %d\n", i+1, len(b))
				w.Write(b)
				w.WriteString("\n")
			}
			when := strconv.FormatInt(meta.When.Unix(), 10) + " +0000"
			fmt.Fprintf(w, "commit %s\nauthor %s %s\ncommitter %s %s\ndata %d\n%s\n", meta.Ref, exportIdent, when, exportIdent, when, len(meta.Message), meta.Message)
			for i, e := range m {
				fmt.Fprintf(w, "M %s :%d %s\n", GitMode(e.Mode), i+1, quotePath(e.Path))
			}
			w.WriteString("done\n")
			return w.Flush()
		}()
		pw.CloseWithError(err)
	}()
	if _, err := run(pr, "fast-import", "--quiet", "--done", "--date-format=raw"); err != nil {
		pr.CloseWithError(err)
		return nil, "", err
	}
	out, err := run(nil, "rev-parse", "--verify", meta.Ref+"^{commit}")
	if err != nil {
		return nil, "", err
	}
	commit := strings.TrimSpace(string(out))
	if !gitx.IsSHA(commit) {
		return nil, "", fmt.Errorf("unexpected commit ID from export")
	}
	file := filepath.Join(dir, "export.bundle")
	if _, err := run(nil, "bundle", "create", "-q", file, meta.Ref); err != nil {
		return nil, "", err
	}
	b, err := os.ReadFile(file)
	return b, commit, err
}

// quotePath is Git's C-style quoting for fast-import paths.
func quotePath(p string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
