package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

const secretMaxBytes = 1 << 20

type secretMeta struct {
	Path      string `json:"path"`
	Version   int64  `json:"version"`
	Size      int64  `json:"size"`
	Deleted   bool   `json:"deleted"`
	UpdatedAt string `json:"updatedAt"`
	UpdatedBy struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	} `json:"updatedBy"`
}

func (m secretMeta) by() string {
	if m.UpdatedBy.Name != "" {
		return m.UpdatedBy.Name
	}
	if m.UpdatedBy.Login != "" {
		return m.UpdatedBy.Login
	}
	return "user " + strconv.FormatInt(m.UpdatedBy.ID, 10)
}

func secretRoute(repo, rest string, q url.Values) string {
	p := "/api/repos/" + url.PathEscape(repo) + rest
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	return p
}

func pathQuery(p string, version int64) url.Values {
	q := url.Values{"path": {p}}
	if version > 0 {
		q.Set("version", strconv.FormatInt(version, 10))
	}
	return q
}

func (a *chAPI) secretFiles(ctx context.Context, repo string) ([]secretMeta, error) {
	var out struct {
		Files []secretMeta `json:"files"`
	}
	err := a.callWith(ctx, chSecretHTTP, "GET", secretRoute(repo, "/secret-files", nil), nil, &out)
	return out.Files, err
}

func (a *chAPI) secretVersions(ctx context.Context, repo, p string) ([]secretMeta, error) {
	var out struct {
		Versions []secretMeta `json:"versions"`
	}
	err := a.callWith(ctx, chSecretHTTP, "GET", secretRoute(repo, "/secret-files/versions", url.Values{"path": {p}}), nil, &out)
	return out.Versions, err
}

func (a *chAPI) secretContent(ctx context.Context, repo, p string, version int64) ([]byte, error) {
	resp, err := a.sendWith(ctx, chSecretHTTP, "GET", secretRoute(repo, "/secret-file", pathQuery(p, version)), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, secretMaxBytes+1))
	if err != nil {
		return nil, &chNetErr{fmt.Errorf("reading %s from %s: %w", p, a.server, err)}
	}
	if len(data) > secretMaxBytes {
		return nil, chFail("too_large", map[string]any{"path": p}, "the server sent more than %d bytes for %s", secretMaxBytes, p)
	}
	if got := resp.Header.Get("X-Unbottle-Secret-Version"); version > 0 && got != strconv.FormatInt(version, 10) {
		return nil, chFail("secret_moved", map[string]any{"path": p}, "the server sent version %s of %s, not %d", got, p, version)
	}
	return data, nil
}

func (a *chAPI) putSecret(ctx context.Context, repo, p string, data []byte) (secretMeta, error) {
	var out secretMeta
	if data == nil {
		data = []byte{}
	}
	resp, err := a.sendWith(ctx, chSecretHTTP, "PUT", secretRoute(repo, "/secret-file", pathQuery(p, 0)), data, "application/octet-stream")
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	return out, json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
}

func (a *chAPI) removeSecret(ctx context.Context, repo, p string) (secretMeta, error) {
	var out secretMeta
	err := a.callWith(ctx, chSecretHTTP, "DELETE", secretRoute(repo, "/secret-file", pathQuery(p, 0)), nil, &out)
	return out, err
}

const secretsUsage = `usage:
  unbottle secrets list <repo>
  unbottle secrets history <repo> <path>
  unbottle secrets push <repo> [-dir D] <path>...
  unbottle secrets pull <repo> <dir> [-force] [path...]
  unbottle secrets remove <repo> <path>...`

func secretsMain(args []string) error {
	if len(args) < 2 {
		return errors.New(secretsUsage)
	}
	ctx := context.Background()
	api := newAPI(base)
	repo, rest := args[1], args[2:]
	switch args[0] {
	case "list":
		return secretsList(ctx, api, repo, rest)
	case "history":
		return secretsHistory(ctx, api, repo, rest)
	case "push":
		return secretsPush(ctx, api, repo, rest)
	case "pull":
		return secretsPull(ctx, api, repo, rest)
	case "remove":
		return secretsRemove(ctx, api, repo, rest)
	}
	return errors.New(secretsUsage)
}

func secretsList(ctx context.Context, api *chAPI, repo string, rest []string) error {
	if len(rest) != 0 {
		return errors.New(secretsUsage)
	}
	files, err := api.secretFiles(ctx, repo)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fmt.Printf("%s has no secret files\n", repo)
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PATH\tSIZE\tVERSION\tUPDATED\tBY")
	for _, f := range files {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\n", f.Path, f.Size, f.Version, f.UpdatedAt, f.by())
	}
	return tw.Flush()
}

func secretsHistory(ctx context.Context, api *chAPI, repo string, rest []string) error {
	if len(rest) != 1 {
		return errors.New(secretsUsage)
	}
	versions, err := api.secretVersions(ctx, repo, rest[0])
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "VERSION\tCHANGE\tSIZE\tAT\tBY")
	for _, v := range versions {
		change := "written"
		if v.Deleted {
			change = "removed"
		}
		fmt.Fprintf(tw, "%d\t%s\t%d\t%s\t%s\n", v.Version, change, v.Size, v.UpdatedAt, v.by())
	}
	return tw.Flush()
}

func secretsPush(ctx context.Context, api *chAPI, repo string, rest []string) error {
	flags, paths, err := splitFlags(rest, "dir")
	if err != nil {
		return err
	}
	dir := flags["dir"]
	if dir == "" {
		dir = "."
	}
	if len(paths) == 0 {
		return errors.New(secretsUsage)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	contents := map[string][]byte{}
	for _, p := range paths {
		clean := path.Clean(strings.TrimPrefix(p, "./"))
		if secretReserved(clean) {
			return fmt.Errorf("%s uses the change client's metadata folder name, which a secret file's path can't; nothing was pushed", p)
		}
		data, err := readNoFollow(root, clean, secretMaxBytes)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if len(data) > secretMaxBytes {
			return fmt.Errorf("%s is larger than the %d bytes a secret file can hold", p, secretMaxBytes)
		}
		contents[clean] = data
	}
	for _, p := range sortedKeys(contents) {
		m, err := api.putSecret(ctx, repo, p, contents[p])
		if err != nil {
			return fmt.Errorf("push %s: %w", p, err)
		}
		fmt.Printf("pushed %s: version %d, %d bytes\n", m.Path, m.Version, m.Size)
	}
	return nil
}

func secretsRemove(ctx context.Context, api *chAPI, repo string, rest []string) error {
	if len(rest) == 0 {
		return errors.New(secretsUsage)
	}
	for _, p := range rest {
		m, err := api.removeSecret(ctx, repo, p)
		if err != nil {
			return fmt.Errorf("remove %s: %w", p, err)
		}
		fmt.Printf("removed %s: version %d records the removal\n", m.Path, m.Version)
	}
	return nil
}

func secretReserved(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if strings.EqualFold(seg, chMetaDir) {
			return true
		}
	}
	return false
}

func isChangeDir(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, chMetaDir))
	return err == nil && info.IsDir()
}

func secretDestination(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if info, err := os.Lstat(abs); err == nil && !info.IsDir() {
		return "", fmt.Errorf("%s is %s, not a folder; secret files are never written through a link", dir, fs.FormatFileInfo(info))
	} else if err != nil && !absent(err) {
		return "", err
	}
	existing, missing := abs, []string{}
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		} else if !absent(err) {
			return "", err
		}
		missing = append([]string{filepath.Base(existing)}, missing...)
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(append([]string{resolved}, missing...)...)
	if within := changeDirAbove(dest); within != "" {
		return "", fmt.Errorf("%s is in the change directory %s, which sends what it contains to the server; pull secret files into a folder outside any change directory", dir, within)
	}
	return dest, nil
}

func changeDirAbove(dest string) string {
	for p := dest; ; p = filepath.Dir(p) {
		if isChangeDir(p) {
			return p
		}
		if filepath.Dir(p) == p {
			return ""
		}
	}
}

func checkBeforeWriting(root *os.Root, p string) error {
	opened, err := root.Stat(".")
	if err != nil {
		return err
	}
	if named, err := os.Lstat(root.Name()); err != nil || !os.SameFile(opened, named) {
		return fmt.Errorf("the destination %s moved or was replaced while the pull ran; %s was not written and the pull stopped", root.Name(), p)
	}
	if _, err := root.Lstat(chMetaDir); err == nil {
		return fmt.Errorf("%s became a change directory, which sends what it contains to the server; %s was not written and the pull stopped", root.Name(), p)
	} else if !absent(err) {
		return err
	}
	if within := changeDirAbove(root.Name()); within != "" {
		return fmt.Errorf("%s is now in the change directory %s, which sends what it contains to the server; %s was not written and the pull stopped", root.Name(), within, p)
	}
	return checkSecretFolders(root, p)
}

func checkSecretFolders(root *os.Root, p string) error {
	var folders []string
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		folders = append([]string{dir}, folders...)
	}
	for _, dir := range folders {
		info, err := root.Lstat(dir)
		if absent(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is %s, not a folder; nothing was written below it", dir, fs.FormatFileInfo(info))
		}
		if _, err := root.Lstat(path.Join(dir, chMetaDir)); err == nil {
			return fmt.Errorf("%s is a change directory, which sends what it contains to the server; nothing was written into it", dir)
		} else if !absent(err) {
			return err
		}
	}
	return nil
}

func secretsPull(ctx context.Context, api *chAPI, repo string, rest []string) error {
	force := false
	var pos []string
	for _, a := range rest {
		if a == "-force" || a == "--force" {
			force = true
		} else {
			pos = append(pos, a)
		}
	}
	if len(pos) == 0 {
		return errors.New(secretsUsage)
	}
	dir, want := pos[0], pos[1:]
	dest, err := secretDestination(dir)
	if err != nil {
		return err
	}
	files, err := api.secretFiles(ctx, repo)
	if err != nil {
		return err
	}
	byPath := map[string]secretMeta{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	selected := files
	if len(want) > 0 {
		selected = nil
		for _, p := range want {
			f, ok := byPath[p]
			if !ok {
				return fmt.Errorf("%s has no secret file %s", repo, p)
			}
			selected = append(selected, f)
		}
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range selected {
		if secretReserved(f.Path) {
			return fmt.Errorf("%s uses the change client's metadata folder name; nothing was pulled", f.Path)
		}
		if err := checkSecretFolders(root, f.Path); err != nil {
			return fmt.Errorf("%s: %w; nothing was pulled", f.Path, err)
		}
	}
	var refused []string
	for _, f := range selected {
		data, err := api.secretContent(ctx, repo, f.Path, f.Version)
		if err != nil {
			return fmt.Errorf("pull %s: %w", f.Path, err)
		}
		outcome, err := placeSecretFile(root, f.Path, data, force)
		if err != nil {
			return fmt.Errorf("pull %s: %w", f.Path, err)
		}
		if outcome == "refused" {
			refused = append(refused, f.Path+" (a different file is there; pass -force to replace it)")
			continue
		}
		fmt.Printf("%s %s: version %d, %d bytes, readable by you only\n", outcome, f.Path, f.Version, len(data))
	}
	if len(refused) > 0 {
		sort.Strings(refused)
		return fmt.Errorf("not pulled: %s", strings.Join(refused, "; "))
	}
	return nil
}

func placeSecretFile(root *os.Root, p string, data []byte, force bool) (string, error) {
	if err := checkSecretFolders(root, p); err != nil {
		return "", err
	}
	if dir := path.Dir(p); dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if err := checkSecretFolders(root, p); err != nil {
			return "", err
		}
	}
	info, err := root.Lstat(p)
	switch {
	case absent(err):
		if err := checkBeforeWriting(root, p); err != nil {
			return "", err
		}
		return "pulled", replaceFile(root, p, data, 0o600, true)
	case err != nil:
		return "", err
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is %s, not a regular file; nothing was written", p, fs.FormatFileInfo(info))
	}
	cur, err := readNoFollow(root, p, secretMaxBytes)
	if reasonOf(err) == "too_large" {
		if !force {
			return "refused", nil
		}
		if err := checkBeforeWriting(root, p); err != nil {
			return "", err
		}
		return "replaced", replaceFile(root, p, data, 0o600, false)
	}
	if err != nil {
		return "", err
	}
	if bytes.Equal(cur, data) {
		if info.Mode().Perm() != 0o600 {
			return "unchanged", root.Chmod(p, 0o600)
		}
		return "unchanged", nil
	}
	if !force {
		return "refused", nil
	}
	if err := checkBeforeWriting(root, p); err != nil {
		return "", err
	}
	return "replaced", replaceFile(root, p, data, 0o600, false)
}
