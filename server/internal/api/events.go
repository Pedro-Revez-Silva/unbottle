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
	subs map[chan []byte]string // channel -> user
	// User resolves the subscriber identity, so private events (draft comments) reach only their author.
	User func(*http.Request) string
}

func NewHub() *Hub { return &Hub{subs: map[chan []byte]string{}} }

type Event struct {
	Type string `json:"type"` // pr | comments | media | walkthrough | repos
	PR   int64  `json:"pr,omitempty"`
}

func (h *Hub) Publish(e Event) {
	b, _ := json.Marshal(e)
	h.send(b, "")
}

func (h *Hub) PublishTo(user string, e Event) {
	b, _ := json.Marshal(e)
	h.send(b, user)
}

func (h *Hub) send(b []byte, user string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch, u := range h.subs {
		if user != "" && u != user {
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
	h.mu.Lock()
	user := ""
	if h.User != nil {
		user = h.User(r)
	}
	h.subs[ch] = user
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
