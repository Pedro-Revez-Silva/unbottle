package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type config struct {
	base, token, repo, target string
	agents, saves, files      int
	shared                    float64
	setupFiles                int
	workDir                   string
	timeout, think            time.Duration
	run                       string
}

type window struct{ first, last time.Time }

type samples struct {
	mu     sync.Mutex
	got    map[string][]time.Duration
	window map[string]window
}

func (s *samples) add(op string, start time.Time, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got[op] = append(s.got[op], d)
	w, seen := s.window[op]
	if !seen || start.Before(w.first) {
		w.first = start
	}
	if end := start.Add(d); end.After(w.last) {
		w.last = end
	}
	s.window[op] = w
}

type counters struct {
	conflicts, replays, errors, retries, stale, busy atomic.Int64
}

type loader struct {
	cfg    config
	client *http.Client
	lat    samples
	n      counters
	errMu  sync.Mutex
	errs   map[string]int
}

func main() {
	var cfg config
	flag.StringVar(&cfg.base, "url", "http://127.0.0.1:7420", "Unbottle server URL")
	flag.StringVar(&cfg.token, "token", os.Getenv("UNBOTTLE_TOKEN"), "API token (default $UNBOTTLE_TOKEN)")
	flag.StringVar(&cfg.repo, "repo", "load", "hosted repository to use")
	flag.StringVar(&cfg.target, "target", "main", "target branch")
	flag.IntVar(&cfg.agents, "agents", 100, "simulated agents, all running at once")
	flag.IntVar(&cfg.saves, "saves", 5, "saves per agent")
	flag.IntVar(&cfg.files, "files", 1, "files written per save")
	flag.Float64Var(&cfg.shared, "shared", 0.05, "share of agents that also edit one of a few shared files")
	flag.IntVar(&cfg.setupFiles, "setup", 0, "create the repository with this many files first (needs git)")
	flag.StringVar(&cfg.workDir, "work", "", "scratch directory for -setup (default: a new directory under $TMPDIR)")
	flag.DurationVar(&cfg.timeout, "timeout", 5*time.Minute, "per-request timeout")
	flag.DurationVar(&cfg.think, "think", 0, "pause of each agent before every save, status read and land (randomised ±50%)")
	cfg.run = strconv.FormatInt(time.Now().UnixNano(), 36)
	flag.Parse()
	if cfg.token == "" {
		fail(errors.New("an API token is required (-token or UNBOTTLE_TOKEN)"))
	}
	l := &loader{cfg: cfg, lat: samples{got: map[string][]time.Duration{}, window: map[string]window{}}, errs: map[string]int{},
		client: &http.Client{Timeout: cfg.timeout, Transport: &http.Transport{MaxIdleConns: cfg.agents * 2, MaxIdleConnsPerHost: cfg.agents * 2,
			DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext}}}
	ctx := context.Background()
	if cfg.setupFiles > 0 {
		if err := l.setup(ctx); err != nil {
			fail(err)
		}
	}
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < cfg.agents; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := l.agent(ctx, i); err != nil {
				l.noteError(err)
			}
		}(i)
	}
	wg.Wait()
	l.report(time.Since(start))
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "unbottle-changes-load:", err)
	os.Exit(1)
}

func (l *loader) noteError(err error) {
	l.n.errors.Add(1)
	msg := err.Error()
	if len(msg) > 120 {
		msg = msg[:120]
	}
	l.errMu.Lock()
	l.errs[msg]++
	l.errMu.Unlock()
}

type apiError struct {
	status int
	reason string
	body   string
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d %s: %s", e.status, e.reason, e.body) }

const busyAttempts = 30

func (l *loader) call(ctx context.Context, method, path string, in, out any) error {
	for attempt := 1; ; attempt++ {
		wait, err := l.callOnce(ctx, method, path, in, out)
		if wait == 0 || attempt == busyAttempts {
			return err
		}
		l.n.busy.Add(1)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

func (l *loader) callOnce(ctx context.Context, method, path string, in, out any) (time.Duration, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(l.cfg.base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+l.cfg.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Reason string `json:"reason"`
		}
		json.Unmarshal(b, &e)
		msg := string(b)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 && resp.StatusCode == http.StatusServiceUnavailable && e.Reason == "busy" {
			return time.Duration(s) * time.Second, &apiError{status: resp.StatusCode, reason: e.Reason, body: msg}
		}
		return 0, &apiError{status: resp.StatusCode, reason: e.Reason, body: msg}
	}
	if out != nil {
		return 0, json.Unmarshal(b, out)
	}
	return 0, nil
}

func (l *loader) timed(op string, fn func() error) error {
	t := time.Now()
	err := fn()
	l.lat.add(op, t, time.Since(t))
	return err
}

type change struct {
	ID     string `json:"id"`
	Head   string `json:"head"`
	Status *struct {
		Mergeable bool `json:"mergeable"`
		Overlaps  []struct {
			Change string `json:"change"`
		} `json:"overlaps"`
	} `json:"status"`
}

type writeOut struct {
	Change   change `json:"change"`
	Replayed bool   `json:"replayed"`
}

func isTransport(err error) bool {
	var ae *apiError
	return err != nil && !errors.As(err, &ae)
}

func (l *loader) agent(ctx context.Context, i int) error {
	base := "/api/repos/" + url.PathEscape(l.cfg.repo) + "/changes"
	var ch change
	if err := l.timed("create", func() error {
		return l.call(ctx, "POST", base, map[string]any{"target": l.cfg.target, "title": fmt.Sprintf("Load agent %d", i)}, &ch)
	}); err != nil {
		return fmt.Errorf("create: %w", err)
	}
	shared := float64(i) < l.cfg.shared*float64(l.cfg.agents)
	head := ch.Head
	for s := 0; s < l.cfg.saves; s++ {
		l.pause()
		var ops []map[string]any
		for k := 0; k < l.cfg.files; k++ {
			ops = append(ops, map[string]any{"op": "put", "path": fmt.Sprintf("agents/a%05d/f%02d.txt", i, k), "content": fmt.Sprintf("run %s agent %d save %d file %d\n", l.cfg.run, i, s, k)})
		}
		if shared && s == 0 {
			ops = append(ops, map[string]any{"op": "put", "path": fmt.Sprintf("shared/common-%d.txt", i%4), "content": fmt.Sprintf("run %s agent %d\n", l.cfg.run, i)})
		}
		req := map[string]any{"expectedHead": head, "idempotencyKey": fmt.Sprintf("load-%d-%d-%d", time.Now().UnixNano(), i, s), "operations": ops}
		var out writeOut
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			err = l.timed("save", func() error { return l.call(ctx, "POST", base+"/"+ch.ID+"/saves", req, &out) })
			if !isTransport(err) {
				break
			}
			l.n.retries.Add(1)
		}
		if err != nil {
			return fmt.Errorf("save: %w", err)
		}
		if out.Replayed {
			l.n.replays.Add(1)
		}
		head = out.Change.Head
	}
	l.pause()
	if err := l.timed("status", func() error { return l.call(ctx, "GET", base+"/"+ch.ID, nil, &ch) }); err != nil {
		return fmt.Errorf("status: %w", err)
	}
	l.pause()
	err := l.timed("land", func() error {
		return l.call(ctx, "POST", base+"/"+ch.ID+"/land", map[string]any{"expectedHead": head}, nil)
	})
	var ae *apiError
	switch {
	case err == nil:
	case errors.As(err, &ae) && ae.reason == "conflict":
		l.n.conflicts.Add(1)
	case errors.As(err, &ae) && ae.reason == "stale_head":
		l.n.stale.Add(1)
	default:
		return fmt.Errorf("land: %w", err)
	}
	return nil
}

func (l *loader) pause() {
	if l.cfg.think > 0 {
		time.Sleep(time.Duration(float64(l.cfg.think) * (0.5 + rand.Float64())))
	}
}

func percentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	i := int(float64(len(ds)-1) * p)
	return ds[i]
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d.Microseconds())/1000) }

func (l *loader) report(wall time.Duration) {
	fmt.Printf("agents=%d saves/agent=%d files/save=%d shared=%.2f think=%s repo=%s target=%s cpus=%d go=%s\n",
		l.cfg.agents, l.cfg.saves, l.cfg.files, l.cfg.shared, l.cfg.think, l.cfg.repo, l.cfg.target, runtime.NumCPU(), runtime.Version())
	fmt.Printf("wall %.2fs\n", wall.Seconds())
	fmt.Printf("%-7s %7s %9s %9s %9s %9s %9s %9s\n", "op", "count", "window_s", "per_s", "p50_ms", "p95_ms", "p99_ms", "max_ms")
	for _, op := range []string{"create", "save", "status", "land"} {
		ds := l.lat.got[op]
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		w := l.lat.window[op]
		span := w.last.Sub(w.first).Seconds()
		rate := 0.0
		if span > 0 {
			rate = float64(len(ds)) / span
		}
		fmt.Printf("%-7s %7d %9.2f %9.1f %9s %9s %9s %9s\n", op, len(ds), span, rate, ms(percentile(ds, .5)), ms(percentile(ds, .95)), ms(percentile(ds, .99)), ms(percentile(ds, 1)))
	}
	fmt.Printf("land conflicts %d, stale heads %d, save replays %d, transport retries %d, busy answers sent again %d, errors %d\n",
		l.n.conflicts.Load(), l.n.stale.Load(), l.n.replays.Load(), l.n.retries.Load(), l.n.busy.Load(), l.n.errors.Load())
	for msg, n := range l.errs {
		fmt.Printf("  %dx %s\n", n, msg)
	}
}

func (l *loader) setup(ctx context.Context) error {
	if err := l.call(ctx, "POST", "/api/repos/native", map[string]string{"name": l.cfg.repo}, nil); err != nil {
		return fmt.Errorf("create repository: %w", err)
	}
	var detail struct {
		Clone struct {
			HTTP *string `json:"http"`
		} `json:"clone"`
	}
	if err := l.call(ctx, "GET", "/api/repos/"+url.PathEscape(l.cfg.repo), nil, &detail); err != nil || detail.Clone.HTTP == nil {
		return fmt.Errorf("repository detail: %v", err)
	}
	dir := l.cfg.workDir
	if dir == "" {
		var err error
		if dir, err = os.MkdirTemp("", "changes-load-"); err != nil {
			return err
		}
	}
	dir = filepath.Join(dir, "seed")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	git := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		basic := base64.StdEncoding.EncodeToString([]byte("unbottle:" + l.cfg.token))
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=load", "GIT_AUTHOR_EMAIL=load@example.invalid", "GIT_COMMITTER_NAME=load",
			"GIT_COMMITTER_EMAIL=load@example.invalid", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %v: %s", args, err, out)
		}
		return nil
	}
	if err := git("init", "-q", "-b", l.cfg.target); err != nil {
		return err
	}
	for i := 0; i < l.cfg.setupFiles; i++ {
		p := filepath.Join(dir, fmt.Sprintf("src/pkg%02d/sub%02d/file%04d.go", i%50, (i/50)%10, i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(fmt.Sprintf("package pkg%02d\n\nconst File%04d = %d\n", i%50, i, i)), 0o644); err != nil {
			return err
		}
	}
	if err := git("add", "-A"); err != nil {
		return err
	}
	if err := git("commit", "-qm", fmt.Sprintf("seed %d files", l.cfg.setupFiles)); err != nil {
		return err
	}
	return git("push", "-q", *detail.Clone.HTTP, "HEAD:refs/heads/"+l.cfg.target)
}
