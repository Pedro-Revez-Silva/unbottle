package changes

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

var (
	ErrNotFound    = errors.New("object not found")
	ErrTooLarge    = errors.New("object too large")
	ErrProcess     = errors.New("git process failed")
	processTimeout = 30 * time.Second
	idleLifetime   = 90 * time.Second
)

type stderrTail struct {
	mu  sync.Mutex
	buf []byte
}

func (s *stderrTail) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	if len(s.buf) > 4096 {
		s.buf = append([]byte(nil), s.buf[len(s.buf)-4096:]...)
	}
	return len(p), nil
}

func (s *stderrTail) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(string(s.buf))
}

type proc struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	stderr *stderrTail
	used   time.Time
	broken bool
}

func startProc(dir string, args ...string) (*proc, error) {
	cmd := (&gitx.Mirror{Dir: dir}).SafeCmd(context.Background(), nil, args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	tail := &stderrTail{}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &proc{cmd: cmd, in: in, out: bufio.NewReaderSize(out, 64<<10), stderr: tail, used: time.Now()}, nil
}

func (p *proc) close() {
	p.in.Close()
	if p.cmd.Process != nil {
		p.cmd.Process.Kill()
	}
	p.cmd.Wait()
}

func (p *proc) fail(err error) error {
	p.broken = true
	if msg := p.stderr.String(); msg != "" {
		return fmt.Errorf("%w: %v: %s", ErrProcess, err, msg)
	}
	return fmt.Errorf("%w: %v", ErrProcess, err)
}

func (p *proc) guard(ctx context.Context, fn func() error) error {
	var mu sync.Mutex
	done := false
	killed := false
	kill := func() {
		mu.Lock()
		if !done && !killed {
			killed = true
			if p.cmd.Process != nil {
				p.cmd.Process.Kill()
			}
		}
		mu.Unlock()
	}
	timer := time.AfterFunc(processTimeout, kill)
	defer timer.Stop()
	stop := context.AfterFunc(ctx, kill)
	defer stop()
	err := fn()
	mu.Lock()
	done = true
	wasKilled := killed
	mu.Unlock()
	if wasKilled {
		p.broken = true
	}
	if ctx.Err() != nil {
		p.broken = true
		return ctx.Err()
	}
	if err != nil && !p.broken && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrTooLarge) {
		return p.fail(err)
	}
	return err
}

type pool struct {
	dir  string
	args []string
	sem  chan struct{}
	mu   sync.Mutex
	idle []*proc
}

func newPool(dir string, size int, args ...string) *pool {
	return &pool{dir: dir, args: args, sem: make(chan struct{}, size)}
}

func (p *pool) get(ctx context.Context) (*proc, error) {
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	p.mu.Lock()
	if n := len(p.idle); n > 0 {
		pr := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return pr, nil
	}
	p.mu.Unlock()
	pr, err := startProc(p.dir, p.args...)
	if err != nil {
		<-p.sem
		return nil, err
	}
	return pr, nil
}

func (p *pool) put(pr *proc) {
	if pr.broken {
		pr.close()
	} else {
		pr.used = time.Now()
		p.mu.Lock()
		p.idle = append(p.idle, pr)
		p.mu.Unlock()
	}
	<-p.sem
}

func (p *pool) with(ctx context.Context, fn func(*proc) error) error {
	return p.run(ctx, 1, fn)
}

func (p *pool) once(ctx context.Context, fn func(*proc) error) error {
	return p.run(ctx, 0, fn)
}

func (p *pool) run(ctx context.Context, retries int, fn func(*proc) error) error {
	for attempt := 0; ; attempt++ {
		pr, err := p.get(ctx)
		if err != nil {
			return err
		}
		err = pr.guard(ctx, func() error { return fn(pr) })
		broken := pr.broken
		p.put(pr)
		if !broken || attempt >= retries || ctx.Err() != nil || errors.Is(err, ErrTooLarge) {
			return err
		}
	}
}

func (p *pool) reap(older time.Duration) {
	cutoff := time.Now().Add(-older)
	p.mu.Lock()
	var keep, drop []*proc
	for _, pr := range p.idle {
		if pr.used.Before(cutoff) {
			drop = append(drop, pr)
		} else {
			keep = append(keep, pr)
		}
	}
	p.idle = keep
	p.mu.Unlock()
	for _, pr := range drop {
		pr.close()
	}
}

type objectInfo struct {
	OID  string
	Type string
	Size int64
}

func readHeader(pr *proc, name string) (objectInfo, error) {
	line, err := pr.out.ReadString('\n')
	if err != nil {
		return objectInfo{}, err
	}
	f := strings.Fields(line)
	if len(f) == 2 && (f[1] == "missing" || f[1] == "ambiguous") {
		return objectInfo{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if len(f) != 3 {
		return objectInfo{}, fmt.Errorf("unexpected cat-file header %q", strings.TrimSpace(line))
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil || size < 0 {
		return objectInfo{}, fmt.Errorf("unexpected cat-file header %q", strings.TrimSpace(line))
	}
	return objectInfo{OID: f[0], Type: f[1], Size: size}, nil
}

func batchInfo(pr *proc, name string) (objectInfo, error) {
	if _, err := io.WriteString(pr.in, "info "+name+"\n"); err != nil {
		return objectInfo{}, err
	}
	return readHeader(pr, name)
}

func batchContents(pr *proc, name string, max int64) (objectInfo, []byte, error) {
	if _, err := io.WriteString(pr.in, "contents "+name+"\n"); err != nil {
		return objectInfo{}, nil, err
	}
	info, err := readHeader(pr, name)
	if err != nil {
		return info, nil, err
	}
	if info.Size > max {
		pr.broken = true
		return info, nil, fmt.Errorf("%w: %s is %d bytes", ErrTooLarge, name, info.Size)
	}
	data := make([]byte, info.Size+1)
	if _, err := io.ReadFull(pr.out, data); err != nil {
		return info, nil, err
	}
	if data[info.Size] != '\n' {
		return info, nil, errors.New("cat-file output out of sync")
	}
	return info, data[:info.Size], nil
}

type mergeResult struct {
	Tree      string
	Clean     bool
	Conflicts []string
	Truncated bool
}

const maxMergeOutput = 16 << 20

func mergeOnce(pr *proc, base, ours, theirs string, maxConflicts int) (mergeResult, error) {
	if _, err := fmt.Fprintf(pr.in, "%s -- %s %s\n", base, ours, theirs); err != nil {
		return mergeResult{}, err
	}
	read := 0
	field := func() (string, error) {
		s, err := pr.out.ReadString(0)
		if err != nil {
			return "", err
		}
		read += len(s)
		if read > maxMergeOutput {
			pr.broken = true
			return "", errors.New("merge-tree output too large")
		}
		return strings.TrimSuffix(s, "\x00"), nil
	}
	status, err := field()
	if err != nil {
		return mergeResult{}, err
	}
	tree, err := field()
	if err != nil {
		return mergeResult{}, err
	}
	if !IsOID(tree) || (status != "0" && status != "1") {
		return mergeResult{}, fmt.Errorf("unexpected merge-tree output %q %q", status, tree)
	}
	res := mergeResult{Tree: tree, Clean: status == "1"}
	seen := map[string]bool{}
	for {
		p, err := field()
		if err != nil {
			return mergeResult{}, err
		}
		if p == "" {
			break
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		if len(res.Conflicts) < maxConflicts {
			res.Conflicts = append(res.Conflicts, p)
		} else {
			res.Truncated = true
		}
	}
	return res, nil
}

var ErrStale = errors.New("ref changed meanwhile")

func casOnce(pr *proc, ref, newOID, oldOID string) error {
	if _, err := fmt.Fprintf(pr.in, "start\nupdate %s %s %s\nprepare\n", ref, newOID, oldOID); err != nil {
		return err
	}
	for _, want := range []string{"start: ok", "prepare: ok"} {
		line, err := pr.out.ReadString('\n')
		if err != nil {
			return err
		}
		if strings.TrimSpace(line) != want {
			return fmt.Errorf("update-ref answered %q", strings.TrimSpace(line))
		}
	}
	if _, err := io.WriteString(pr.in, "commit\n"); err != nil {
		return err
	}
	line, err := pr.out.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(line) != "commit: ok" {
		return fmt.Errorf("update-ref answered %q", strings.TrimSpace(line))
	}
	return nil
}
