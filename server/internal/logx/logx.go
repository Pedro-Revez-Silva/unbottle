// Package logx configures Unbottle's structured logging: text or JSON output, request IDs,
// and redaction so credentials never reach the logs.
package logx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"time"
)

// New returns a logger writing text, or JSON when format is "json".
func New(w io.Writer, format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: redact}
	var h slog.Handler
	if strings.EqualFold(format, "json") {
		h = slog.NewJSONHandler(w, opts)
	} else {
		h = slog.NewTextHandler(w, opts)
	}
	return slog.New(requestIDHandler{h})
}

// ParseLevel accepts debug, info, warn and error; anything else is info.
func ParseLevel(s string) slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(s)); err != nil {
		return slog.LevelInfo
	}
	return l
}

var sensitiveKey = regexp.MustCompile(`(?i)(token|secret|password|passwd|cookie|authorization|private_?key|pem)$`)

// Tokens Unbottle, WorkOS or GitHub issue, wherever they appear in a value (error messages, URLs).
var tokenPattern = regexp.MustCompile(`\b(unbottle_[A-Za-z0-9_-]{8,}|gh[opusr]_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9_]{8,}|sk_(?:live|test)_[A-Za-z0-9_-]{8,}|whsec_[A-Za-z0-9_+/=-]{8,}|v1\.[0-9a-f]{40})|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`)

const redacted = "[REDACTED]"

func redact(groups []string, a slog.Attr) slog.Attr {
	if a.Key != "" && sensitiveKey.MatchString(a.Key) && a.Value.Kind() != slog.KindGroup {
		return slog.String(a.Key, redacted)
	}
	switch a.Value.Kind() {
	case slog.KindString:
		if s := a.Value.String(); tokenPattern.MatchString(s) {
			return slog.String(a.Key, Scrub(s))
		}
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			if s := err.Error(); tokenPattern.MatchString(s) {
				return slog.String(a.Key, Scrub(s))
			}
		}
	}
	return a
}

// Scrub replaces anything that looks like a credential in s.
func Scrub(s string) string { return tokenPattern.ReplaceAllString(s, redacted) }

type ctxKey struct{}

// RequestID returns the request ID stored in ctx by Middleware, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// requestIDHandler adds request_id to records logged with a request's context
// (slog.InfoContext and friends).
type requestIDHandler struct{ slog.Handler }

func (h requestIDHandler) Handle(ctx context.Context, r slog.Record) error {
	if id := RequestID(ctx); id != "" {
		r.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

func (h requestIDHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return requestIDHandler{h.Handler.WithAttrs(as)}
}

func (h requestIDHandler) WithGroup(name string) slog.Handler {
	return requestIDHandler{h.Handler.WithGroup(name)}
}

var validID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type statusWriter struct {
	http.ResponseWriter
	code  int
	bytes int64
	wrote bool
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.wrote = true; w.ResponseWriter.WriteHeader(c) }
func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Middleware assigns each request an ID (reusing a well-formed X-Request-Id from a proxy),
// echoes it in the response, and logs requests for which logPath returns true. Only the
// path is logged: query strings can carry OAuth codes and setup tokens, and headers
// (cookies, Authorization) are never logged.
func Middleware(next http.Handler, logPath func(string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !validID.MatchString(id) {
			id = newID()
		}
		w.Header().Set("X-Request-Id", id)
		ctx := context.WithValue(r.Context(), ctxKey{}, id)
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					if rec == http.ErrAbortHandler {
						panic(rec)
					}
					slog.ErrorContext(ctx, "http handler panic", "method", r.Method, "path", r.URL.Path, "panic", rec, "stack", Scrub(string(debug.Stack())))
					if !sw.wrote {
						sw.Header().Set("Content-Type", "application/json")
						sw.WriteHeader(http.StatusInternalServerError)
						sw.Write([]byte(`{"error":"internal server error"}`))
					}
				}
			}()
			next.ServeHTTP(sw, r.WithContext(ctx))
		}()
		if logPath == nil || logPath(r.URL.Path) {
			level := slog.LevelInfo
			if sw.code >= 500 {
				level = slog.LevelWarn
			}
			slog.Log(ctx, level, "http", "method", r.Method, "path", r.URL.Path, "status", sw.code,
				"bytes", sw.bytes, "dur", time.Since(start).Round(time.Millisecond))
		}
	})
}
