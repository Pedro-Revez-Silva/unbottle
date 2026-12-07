package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Hub fans out server events to browsers over SSE so views refresh when pushes,
// comments or media processing land.
type Hub struct {
	mu        sync.Mutex
	subs      map[chan []byte]*sub
	done      chan struct{}
	closeOnce sync.Once
	// User resolves the subscriber's stable user key, so private events (draft comments)
	// reach only their author. Tenant resolves the subscriber's tenant.
	User   func(*http.Request) string
	Tenant func(*http.Request) int64
	// CanSee reports whether the subscriber may learn about a PR; events for PRs they can't
	// read are dropped. It is evaluated per event, so revoked access stops events at once.
	CanSee     func(r *http.Request) func(prID int64) bool
	CanSeeRepo func(r *http.Request) func(repoID int64) bool
	// Alive re-authenticates a long-lived stream; when it fails the stream ends, so a
	// revoked session or membership can't keep listening.
	Alive func(*http.Request) bool
	// Recheck is how often Alive runs (default 30s).
	Recheck time.Duration
}

type sub struct {
	user    string
	tenant  int64
	see     func(int64) bool
	seeRepo func(int64) bool
}

func NewHub() *Hub { return &Hub{subs: map[chan []byte]*sub{}, done: make(chan struct{})} }

// Close terminates all open SSE streams so http.Server.Shutdown does not stall waiting on them.
func (h *Hub) Close() {
	h.closeOnce.Do(func() {
		if h.done != nil {
			close(h.done)
		}
	})
}

type Event struct {
	Type   string `json:"type"` // pr | comments | media | walkthrough | repos | sync
	PR     int64  `json:"pr,omitempty"`
	Tenant int64  `json:"-"` // for events without a PR: only this tenant's subscribers
	Repo   int64  `json:"-"`
}

func (h *Hub) Publish(e Event) {
	h.send(e, "")
}

// PublishTo sends e to one user's streams only (user is a stable user key, see userKey).
func (h *Hub) PublishTo(user string, e Event) {
	if user == "" {
		return
	}
	h.send(e, user)
}

func (h *Hub) send(e Event, user string) {
	b, _ := json.Marshal(e)
	type target struct {
		ch chan []byte
		sb *sub
	}
	// Snapshot candidate subscribers under the lock, then run DB visibility checks outside
	// h.mu so broadcasts never block SSE connects, disconnects, or other publishes.
	h.mu.Lock()
	targets := make([]target, 0, len(h.subs))
	for ch, sb := range h.subs {
		if user != "" && sb.user != user {
			continue
		}
		if e.Tenant != 0 && sb.tenant != e.Tenant {
			continue
		}
		if e.PR == 0 && e.Tenant == 0 && h.CanSee != nil {
			// An event that names neither a PR nor a tenant could leak across tenants.
			continue
		}
		targets = append(targets, target{ch: ch, sb: sb})
	}
	h.mu.Unlock()

	for _, t := range targets {
		if e.PR != 0 && t.sb.see != nil && !t.sb.see(e.PR) {
			continue
		}
		if e.Repo != 0 && (t.sb.seeRepo == nil || !t.sb.seeRepo(e.Repo)) {
			continue
		}
		select {
		case t.ch <- b:
		default: // slow client; it will catch up on the next refetch
		}
	}
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ch := make(chan []byte, 32)
	sb := &sub{}
	if h.User != nil {
		sb.user = h.User(r)
	}
	if h.Tenant != nil {
		sb.tenant = h.Tenant(r)
	}
	if h.CanSee != nil {
		sb.see = h.CanSee(r)
	}
	if h.CanSeeRepo != nil {
		sb.seeRepo = h.CanSeeRepo(r)
	}
	h.mu.Lock()
	h.subs[ch] = sb
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}()
	fmt.Fprint(w, ": connected\n\n")
	fl.Flush()
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	every := h.Recheck
	if every <= 0 {
		every = 30 * time.Second
	}
	recheck := time.NewTicker(every)
	defer recheck.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-r.Context().Done():
			return
		case b := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		case <-recheck.C:
			if h.Alive != nil && !h.Alive(r) {
				fmt.Fprint(w, "event: signed-out\ndata: {}\n\n")
				fl.Flush()
				return
			}
		}
	}
}
