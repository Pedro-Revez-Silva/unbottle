package logx

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestJSONLogsWithRequestIDAndRedaction(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(New(&buf, "json", slog.LevelInfo))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slog.ErrorContext(r.Context(), "request failed",
			"err", errors.New("GET https://api.github.com/user: bad credentials for ghp_abcdefghijklmnop"),
			"client_secret", "s3cr3t", "token", "unbottle_abcdefghijkl")
		w.WriteHeader(502)
	}), func(string) bool { return true })

	req := httptest.NewRequest("GET", "/api/me?code=oauth-code&state=xyz", nil)
	req.Header.Set("Authorization", "Bearer unbottle_abcdefghijkl")
	req.Header.Set("Cookie", "unbottle_session=supersecret")
	req.Header.Set("X-Request-Id", "edge-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-Id") != "edge-123" {
		t.Fatalf("request id not echoed: %q", rec.Header().Get("X-Request-Id"))
	}

	out := buf.String()
	for _, secret := range []string{"ghp_abcdefghijklmnop", "s3cr3t", "unbottle_abcdefghijkl", "supersecret", "oauth-code", "xyz"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log leaks %q:\n%s", secret, out)
		}
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 log lines, got:\n%s", out)
	}
	for _, l := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("not JSON: %s", l)
		}
		if rec["request_id"] != "edge-123" {
			t.Fatalf("missing request_id: %s", l)
		}
	}
	var access map[string]any
	json.Unmarshal([]byte(lines[1]), &access)
	if access["path"] != "/api/me" || access["status"] != float64(502) {
		t.Fatalf("access log: %v", access)
	}

	// A malformed incoming ID is replaced rather than echoed into logs.
	req = httptest.NewRequest("GET", "/healthz", nil)
	req.Header.Set("X-Request-Id", "bad id\nwith newline")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if id := rec.Header().Get("X-Request-Id"); len(id) != 16 {
		t.Fatalf("generated id %q", id)
	}
}

func TestScrubPrivateKey(t *testing.T) {
	s := Scrub("key: -----BEGIN RSA PRIVATE KEY-----\nMIIabc\n-----END RSA PRIVATE KEY----- done")
	if strings.Contains(s, "MIIabc") || !strings.HasSuffix(s, " done") {
		t.Fatal(s)
	}
	s2 := Scrub("workos sk_live_0123456789abcdef and sk_test_abcdefgh12345678 and whsec_aBcDeFgHiJkLmNoPqR==")
	for _, secret := range []string{"sk_live_0123456789abcdef", "sk_test_abcdefgh12345678", "whsec_aBcDeFgHiJkLmNoPqR"} {
		if strings.Contains(s2, secret) {
			t.Fatalf("Scrub leaked %q: %s", secret, s2)
		}
	}
}

func TestMiddlewareRecoversPanicWithRequestID(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(New(&buf, "json", slog.LevelInfo))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom with unbottle_secret12345678")
	}), func(string) bool { return true })

	req := httptest.NewRequest("GET", "/api/boom", nil)
	req.Header.Set("X-Request-Id", "panic-req-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	out := buf.String()
	if strings.Contains(out, "unbottle_secret12345678") {
		t.Fatalf("panic log leaked secret: %s", out)
	}
	if !strings.Contains(out, "panic-req-1") || !strings.Contains(out, "http handler panic") {
		t.Fatalf("panic log missing correlation: %s", out)
	}
}
