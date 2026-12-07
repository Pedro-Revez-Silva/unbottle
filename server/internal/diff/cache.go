package diff

import (
	"container/list"
	"context"
	"fmt"
	"sync"
)

// Cache holds parsed diffs keyed by (from, to). Commit SHAs are immutable, so
// entries never go stale; eviction is purely by total line count.
type Cache struct {
	mu       sync.Mutex
	maxLines int
	lines    int
	ll       *list.List
	items    map[string]*list.Element
	inflight map[string]*call
}

type entry struct {
	key   string
	d     *Diff
	lines int
}

type call struct {
	done chan struct{}
	d    *Diff
	err  error
}

func NewCache(maxLines int) *Cache {
	return &Cache{maxLines: maxLines, ll: list.New(), items: map[string]*list.Element{}, inflight: map[string]*call{}}
}

func (c *Cache) Peek(from, to string) (*Diff, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[from+".."+to]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*entry).d, true
}

// Get returns the cached diff or computes it once, even under concurrent requests.
func (c *Cache) Get(ctx context.Context, from, to string, compute func(context.Context) (*Diff, error)) (*Diff, error) {
	key := from + ".." + to
	c.mu.Lock()
	if el, ok := c.items[key]; ok {
		c.ll.MoveToFront(el)
		c.mu.Unlock()
		return el.Value.(*entry).d, nil
	}
	if cl, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-cl.done:
			return cl.d, cl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	cl := &call{done: make(chan struct{})}
	c.inflight[key] = cl
	c.mu.Unlock()

	// Detach from the request context so one cancelled client doesn't fail others waiting on it.
	// Always release inflight waiters even if compute panics.
	done := false
	defer func() {
		if !done {
			if rec := recover(); rec != nil {
				cl.err = fmt.Errorf("diff compute panicked: %v", rec)
				c.mu.Lock()
				delete(c.inflight, key)
				c.mu.Unlock()
				close(cl.done)
				panic(rec)
			}
			c.mu.Lock()
			delete(c.inflight, key)
			c.mu.Unlock()
			close(cl.done)
		}
	}()
	cl.d, cl.err = compute(context.WithoutCancel(ctx))
	c.mu.Lock()
	delete(c.inflight, key)
	if cl.err == nil {
		n := 0
		for _, f := range cl.d.Files {
			for _, h := range f.Hunks {
				n += len(h.Lines)
			}
		}
		c.items[key] = c.ll.PushFront(&entry{key, cl.d, n})
		c.lines += n
		for c.lines > c.maxLines && c.ll.Len() > 1 {
			old := c.ll.Back()
			e := old.Value.(*entry)
			c.ll.Remove(old)
			delete(c.items, e.key)
			c.lines -= e.lines
		}
	}
	c.mu.Unlock()
	done = true
	close(cl.done)
	return cl.d, cl.err
}
