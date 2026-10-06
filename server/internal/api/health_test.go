package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

type downStore struct{ storage.Store }

func (downStore) Ping(context.Context) error { return errors.New("connection refused") }

func TestHealth(t *testing.T) {
	tmp := t.TempDir()
	ts, srv := newAuthServer(t, tmp, ghfake.New(""))

	get := func(path string) (int, map[string]any) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return resp.StatusCode, out
	}
	checkStatus := func(body map[string]any, name string) string {
		c, _ := body["checks"].(map[string]any)[name].(map[string]any)
		s, _ := c["status"].(string)
		return s
	}

	// No credentials: both endpoints sit outside the auth middleware.
	if code, body := get("/healthz"); code != 200 || body["status"] != "ok" {
		t.Fatalf("healthz: %d %v", code, body)
	}

	code, body := get("/readyz")
	if code != 200 || body["status"] != "ok" || checkStatus(body, "database") != "ok" || checkStatus(body, "git") != "ok" || checkStatus(body, "storage") != "disabled" {
		t.Fatalf("readyz without storage: %d %v", code, body)
	}

	st, err := storage.NewDir(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Store = st
	if code, body := get("/readyz"); code != 200 || checkStatus(body, "storage") != "ok" {
		t.Fatalf("readyz with storage: %d %v", code, body)
	}

	srv.Store = downStore{st}
	if code, body := get("/readyz"); code != 503 || body["status"] != "fail" || checkStatus(body, "storage") != "fail" {
		t.Fatalf("readyz with unreachable storage: %d %v", code, body)
	}

	srv.Store = nil
	srv.StorageErr = errors.New("s3 minio:9000: no such host")
	if code, body := get("/readyz"); code != 503 || checkStatus(body, "storage") != "fail" {
		t.Fatalf("readyz with storage that failed at startup: %d %v", code, body)
	}
	srv.StorageErr = nil

	srv.DB.Close()
	if code, body := get("/readyz"); code != 503 || checkStatus(body, "database") != "fail" {
		t.Fatalf("readyz with closed DB: %d %v", code, body)
	}
	if code, _ := get("/healthz"); code != 200 {
		t.Fatalf("healthz must not depend on the DB: %d", code)
	}
}
