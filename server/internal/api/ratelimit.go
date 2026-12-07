package api

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// rateLimiter is a bounded per-IP token bucket for unauthenticated auth, setup, and webhook
// entrypoints. Entries are capped and expired periodically so memory stays bounded under flood.
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	rate    float64 // tokens per second
	burst   float64
	maxKeys int
	lastGC  time.Time
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(ratePerSec, burst float64) *rateLimiter {
	return &rateLimiter{
		buckets: make(map[string]*tokenBucket),
		rate:    ratePerSec,
		burst:   burst,
		maxKeys: 4096,
	}
}

func (l *rateLimiter) allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastGC) > 5*time.Minute || len(l.buckets) >= l.maxKeys {
		cutoff := now.Add(-10 * time.Minute)
		for k, b := range l.buckets {
			if b.last.Before(cutoff) {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) >= l.maxKeys {
			// Evict oldest quarter under sustained spoofed-IP flood.
			drop := l.maxKeys / 4
			for k := range l.buckets {
				delete(l.buckets, k)
				drop--
				if drop <= 0 {
					break
				}
			}
		}
		l.lastGC = now
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	} else {
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
			b.last = now
		}
	}
	if b.tokens < 1 {
		wait := time.Duration(((1 - b.tokens) / l.rate) * float64(time.Second))
		if wait < time.Second {
			wait = time.Second
		}
		return false, wait
	}
	b.tokens--
	return true, 0
}

func clientIP(r *http.Request) string {
	// Respect X-Forwarded-For only if remote addr is loopback/private (behind local reverse proxy).
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if first, _, _ := strings.Cut(xff, ","); strings.TrimSpace(first) != "" {
				return strings.TrimSpace(first)
			}
		}
	}
	return host
}

func limitHandler(l *rateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ok, wait := l.allow(clientIP(r), time.Now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			writeErr(w, r, errf(http.StatusTooManyRequests, "too many requests; try again shortly"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func limitFunc(l *rateLimiter, fn func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	h := limitHandler(l, http.HandlerFunc(fn))
	return h.ServeHTTP
}
