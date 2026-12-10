package gitx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Mirror is a bare clone kept in sync with its source. Unbottle-owned refs live under
// refs/unbottle/ so `fetch --prune` never removes the revisions a review depends on.
type Mirror struct {
	Dir    string
	Source string
	mu     sync.Mutex
}

func Open(root, name, source string) (*Mirror, error) {
	dir := filepath.Join(root, name+".git")
	m := &Mirror{Dir: dir, Source: source}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return m, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	steps := [][]string{
		{"init", "--bare", "-q"},
		{"remote", "add", "origin", source},
		{"config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/heads/*"},
		{"config", "--add", "remote.origin.fetch", "+refs/pull/*/head:refs/pull/*/head"},
		{"config", "gc.auto", "0"},
	}
	if source == "" {
		// Hosted by Unbottle: no remote; content arrives by Git push or bundle upload,
		// through a quarantine (see ingest.go).
		steps = [][]string{{"init", "--bare", "-q"}, {"config", "gc.auto", "0"}, {"symbolic-ref", "HEAD", "refs/heads/main"}}
	}
	for _, s := range steps {
		if _, err := m.run(context.Background(), s...); err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
	}
	return m, nil
}

// Fetch updates the mirror. env carries runtime-only git config (e.g. an auth header) so
// credentials never land in the mirror's config file.
func (m *Mirror) Fetch(ctx context.Context, env []string) error {
	return m.FetchFrom(ctx, m.Source, env)
}

// FetchFrom uses the repository's current, verified source. The mirror's persisted
// origin can refer to a former name that has since been reused by another repo.
// Explicit refspecs keep Unbottle's pinned review history outside pruning.
func (m *Mirror) FetchFrom(ctx context.Context, source string, env []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.runEnv(ctx, env, "fetch", "--prune", "--quiet", source,
		"+refs/heads/*:refs/heads/*", "+refs/pull/*/head:refs/pull/*/head")
	return err
}

func (m *Mirror) ResolveRef(ctx context.Context, ref string) (string, error) {
	for _, cand := range []string{ref, "refs/heads/" + ref} {
		out, err := m.run(ctx, "rev-parse", "--verify", "--quiet", cand+"^{commit}")
		if err == nil {
			return strings.TrimSpace(string(out)), nil
		}
	}
	return "", fmt.Errorf("ref %q not found", ref)
}

func (m *Mirror) MergeBase(ctx context.Context, a, b string) (string, error) {
	out, err := m.run(ctx, "merge-base", a, b)
	return strings.TrimSpace(string(out)), err
}

// Pin keeps a commit reachable after force-pushes so older revisions stay diffable.
func (m *Mirror) Pin(ctx context.Context, prID int64, sha string) error {
	_, err := m.run(ctx, "update-ref", fmt.Sprintf("refs/unbottle/pr/%d/%s", prID, sha), sha)
	return err
}

func (m *Mirror) HasCommit(ctx context.Context, sha string) bool {
	_, err := m.run(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

func (m *Mirror) IsAncestor(ctx context.Context, a, b string) bool {
	_, err := m.run(ctx, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// Diff streams `git diff from to` to w. Rename detection is on; colour and external tools are off.
func (m *Mirror) Diff(ctx context.Context, from, to string, w io.Writer) error {
	cmd := exec.CommandContext(ctx, "git", "-C", m.Dir, "-c", "core.quotepath=off", "diff",
		"--no-color", "--no-ext-diff", "--find-renames", "--unified=3", "--full-index", from, to)
	var stderr bytes.Buffer
	cmd.Stdout = w
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git diff: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// FileLines returns lines [start, end] (1-based, inclusive) of path at rev, for context expansion.
func (m *Mirror) FileLines(ctx context.Context, rev, path string, start, end int) ([]string, error) {
	out, err := m.run(ctx, "show", rev+":"+path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if start < 1 {
		start = 1
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start > end {
		return nil, nil
	}
	return lines[start-1 : end], nil
}

type Commit struct {
	SHA     string `json:"sha"`
	Author  string `json:"author"`
	Date    string `json:"date"`
	Subject string `json:"subject"`
}

func (m *Mirror) Log(ctx context.Context, from, to string) ([]Commit, error) {
	out, err := m.run(ctx, "log", "--format=%H%x1f%an%x1f%aI%x1f%s", from+".."+to)
	if err != nil {
		return nil, err
	}
	var res []Commit
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		p := strings.Split(l, "\x1f")
		if len(p) == 4 {
			res = append(res, Commit{p[0], p[1], p[2], p[3]})
		}
	}
	return res, nil
}

func (m *Mirror) run(ctx context.Context, args ...string) ([]byte, error) {
	return m.runEnv(ctx, nil, args...)
}

func (m *Mirror) runEnv(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{"-C", m.Dir}, noBackgroundMaintenance...), args...)...)
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (m *Mirror) Branches(ctx context.Context) ([]string, error) {
	out, err := m.run(ctx, "for-each-ref", "--sort=-committerdate", "--format=%(refname:short)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	var res []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" {
			res = append(res, l)
		}
	}
	return res, nil
}

// ChangedFiles lists paths that differ between two commits; used to flag media whose code moved on.
func (m *Mirror) ChangedFiles(ctx context.Context, from, to string) ([]string, error) {
	out, err := m.run(ctx, "diff", "--name-only", "-z", "--no-renames", from, to)
	if err != nil {
		return nil, err
	}
	var res []string
	for _, l := range strings.Split(string(out), "\x00") {
		if l != "" {
			res = append(res, l)
		}
	}
	return res, nil
}

func (m *Mirror) DiffNumstat(ctx context.Context, from, to string) (files, adds, dels int, err error) {
	out, err := m.run(ctx, "diff", "--no-color", "--no-ext-diff", "--find-renames", "--numstat", "-z", from, to)
	if err != nil {
		return 0, 0, 0, err
	}
	return parseNumstat(out)
}

func parseNumstat(out []byte) (files, adds, dels int, err error) {
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(fields) == 1 && fields[0] == "" {
		return 0, 0, 0, nil
	}
	for i := 0; i < len(fields); i++ {
		parts := strings.SplitN(fields[i], "\t", 3)
		if len(parts) != 3 {
			return 0, 0, 0, fmt.Errorf("git diff --numstat: unexpected entry %q", fields[i])
		}
		if parts[2] == "" {
			if i+2 >= len(fields) {
				return 0, 0, 0, fmt.Errorf("git diff --numstat: incomplete rename %q", fields[i:])
			}
			i += 2
		}
		files++
		if parts[0] == "-" && parts[1] == "-" {
			continue
		}
		a, err := strconv.Atoi(parts[0])
		if err != nil {
			return 0, 0, 0, fmt.Errorf("git diff --numstat: added lines: %w", err)
		}
		d, err := strconv.Atoi(parts[1])
		if err != nil {
			return 0, 0, 0, fmt.Errorf("git diff --numstat: deleted lines: %w", err)
		}
		adds += a
		dels += d
	}
	return files, adds, dels, nil
}
