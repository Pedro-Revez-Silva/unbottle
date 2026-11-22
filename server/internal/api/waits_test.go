package api

import (
	"context"
	"sync"
	"testing"
	"time"
)

const hangGuard = time.Minute

func (e *wenv) refLockWaiters(t *testing.T, repo int64) <-chan struct{} {
	t.Helper()
	waiting := make(chan struct{}, 256)
	hook := func(id int64) {
		if id == repo {
			waiting <- struct{}{}
		}
	}
	e.srv.refLock.waiting.Store(&hook)
	t.Cleanup(func() { e.srv.refLock.waiting.Store(nil) })
	return waiting
}

func (e *wenv) holdRefLock(t *testing.T, repo int64) func() {
	t.Helper()
	unlock := sync.OnceFunc(e.srv.refLock.lock(repo))
	t.Cleanup(unlock)
	return unlock
}

func (e *wenv) gitSlotWaiters(t *testing.T) <-chan struct{} {
	t.Helper()
	waiting := make(chan struct{}, 256)
	e.onGitStage(t, func(_ context.Context, stage string) {
		if stage == "slot-wait" {
			waiting <- struct{}{}
		}
	})
	return waiting
}

func (e *wenv) onGitStage(t *testing.T, hook func(ctx context.Context, stage string)) {
	t.Helper()
	e.srv.gitHook.Store(&hook)
	t.Cleanup(func() { e.srv.gitHook.Store(nil) })
}

func await(t *testing.T, ch <-chan struct{}, n int, what string) {
	t.Helper()
	guard := time.After(hangGuard)
	for i := 0; i < n; i++ {
		select {
		case <-ch:
		case <-guard:
			t.Fatalf("%d of %d %s after %s", i, n, what, hangGuard)
		}
	}
}

const sentinelEvent = `data: {"type":"sentinel"}`

func (e *wenv) heardBefore(t *testing.T, tenant string, streams ...<-chan string) [][]string {
	t.Helper()
	e.srv.Events.Publish(Event{Type: "sentinel", Tenant: e.tenant(tenant)})
	heard := make([][]string, len(streams))
	guard := time.After(hangGuard)
	for i, got := range streams {
		for done := false; !done; {
			select {
			case ev := <-got:
				if ev == sentinelEvent {
					done = true
				} else {
					heard[i] = append(heard[i], ev)
				}
			case <-guard:
				t.Fatalf("stream %d never heard the sentinel; it heard %v", i, heard[i])
			}
		}
	}
	return heard
}

func (e *wenv) until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(hangGuard)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s didn't happen within %s", what, hangGuard)
		}
		time.Sleep(time.Millisecond)
	}
}

func (e *wenv) landQueued(t *testing.T) {
	t.Helper()
	e.until(t, "a land joining the queue", func() bool {
		eng := e.srv.changes.Load()
		eng.qmu.Lock()
		defer eng.qmu.Unlock()
		for _, q := range eng.queues {
			if len(q.jobs) > 0 {
				return true
			}
		}
		return false
	})
}

func (e *wenv) branchRefreshesIdle(t *testing.T) {
	t.Helper()
	e.until(t, "the branch refreshes finishing", func() bool {
		eng := e.srv.changes.Load()
		eng.rmu.Lock()
		defer eng.rmu.Unlock()
		return len(eng.refreshing) == 0
	})
}

type expiringKey struct{}

type expiringContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
	once     sync.Once
	err      error
}

func expiringOnDemand(parent context.Context, cancel context.CancelFunc) (context.Context, context.CancelFunc) {
	c := &expiringContext{Context: parent, deadline: time.Now().Add(100 * time.Millisecond), done: make(chan struct{})}
	go func() {
		select {
		case <-parent.Done():
			c.end(parent.Err())
		case <-c.done:
		}
	}()
	return c, func() {
		cancel()
		c.end(context.Canceled)
	}
}

func (c *expiringContext) expire() {
	<-time.After(time.Until(c.deadline))
	c.end(context.DeadlineExceeded)
}

func (c *expiringContext) end(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.done)
	})
}

func (c *expiringContext) Deadline() (time.Time, bool) { return c.deadline, true }

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

func (c *expiringContext) Value(key any) any {
	if key == (expiringKey{}) {
		return c
	}
	return c.Context.Value(key)
}
