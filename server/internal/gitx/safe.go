package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Git commands that read repository content for users, or that serve and apply pushes,
// run with a fixed environment: no system or global configuration (so no operator or
// user helpers, hooks paths, pack-objects hooks or aliases apply), hooks disabled, no
// transports (nothing here talks to a remote), literal pathspecs and no replace refs.
// The repository's own config is written only by the server.

// NullOID is Git's all-zero object ID (a ref that doesn't exist).
const NullOID = "0000000000000000000000000000000000000000"

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// IsSHA reports whether s is a full, lower-case SHA-1 object ID.
func IsSHA(s string) bool { return fullSHA.MatchString(s) }

func safeEnv(extra ...string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.DevNull,
		"LANG=C", "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GIT_ALLOW_PROTOCOL=none",
		"GIT_PROTOCOL_FROM_USER=0",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_OPTIONAL_LOCKS=0",
	}
	return append(env, extra...)
}

// safeArgs prefixes every invocation: hooks off, no external diff/filters, no automatic
// maintenance.
func (m *Mirror) safeArgs(args ...string) []string {
	prefix := append([]string{"-C", m.Dir, "-c", "core.hooksPath=" + os.DevNull}, noBackgroundMaintenance...)
	prefix = append(prefix, "-c", "core.fsmonitor=false", "-c", "protocol.allow=never")
	return append(prefix, args...)
}

var noBackgroundMaintenance = []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}

// SafeCmd builds a git command in this repository with the fixed environment.
func (m *Mirror) SafeCmd(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", m.safeArgs(args...)...)
	cmd.Env = safeEnv(env...)
	cmd.Dir = m.Dir
	return cmd
}

// ErrGit wraps a failed git command; its message names the subcommand and git's stderr.
type ErrGit struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *ErrGit) Error() string {
	return fmt.Sprintf("git %s: %v: %s", e.Args[0], e.Err, e.Stderr)
}

func (e *ErrGit) Unwrap() error { return e.Err }

// ExitCode is git's exit status (-1 when it didn't exit normally).
func (e *ErrGit) ExitCode() int {
	var ee *exec.ExitError
	if errors.As(e.Err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func (m *Mirror) safe(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := m.SafeCmd(ctx, env, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdin = stdin
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &ErrGit{Args: args, Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return stdout.Bytes(), nil
}

// execSafe runs a git command that needs no repository.
func execSafe(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = safeEnv()
	cmd.Dir = os.TempDir()
	return cmd
}
