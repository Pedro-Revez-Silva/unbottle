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
	mu   sync.Mutex
	subs map[chan []byte]*sub
	// User resolves the subscriber identity, so private events (draft comments) reach only their author.
	User func(*http.Request) string
	// CanSee reports whether the subscriber may learn about a PR; events for PRs in repos
	// they can't read are dropped. Nil allows everything.
	CanSee func(r *http.Request) func(prID int64) bool
}

type sub struct {
	user string
	see  func(int64) bool
}

func NewHub() *Hub { return &Hub{subs: map[chan []byte]*sub{}} }

type Event struct {
	Type string `json:"type"` // pr | comments | media | walkthrough | repos
	PR   int64  `json:"pr,omitempty"`
}

func (h *Hub) Publish(e Event) {
	h.send(e, "")
}

func (h *Hub) PublishTo(user string, e Event) {
	h.send(e, user)
}

func (h *Hub) send(e Event, user string) {
	b, _ := json.Marshal(e)
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch, sb := range h.subs {
		if user != "" && sb.user != user {
			continue
		}
		if e.PR != 0 && sb.see != nil && !sb.see(e.PR) {
			continue
		}
		select {
		case ch <- b:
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
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ch := make(chan []byte, 32)
	sb := &sub{}
	if h.User != nil {
		sb.user = h.User(r)
	}
	if h.CanSee != nil {
		sb.see = h.CanSee(r)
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
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}
