package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type fakeSecrets struct {
	mu      sync.Mutex
	files   map[string]string
	version map[string]int64
	reads   []string
	onRead  func(string)
}

func newFakeSecrets(t *testing.T, files map[string]string) (*fakeSecrets, *chAPI) {
	t.Helper()
	f := &fakeSecrets{files: files, version: map[string]int64{}}
	for p := range files {
		f.version[p] = 1
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer unbottle_synthetic_test" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/api/repos/r/secret-files":
			var list []map[string]any
			for _, p := range sortedKeys(f.files) {
				list = append(list, map[string]any{"path": p, "version": f.version[p], "size": len(f.files[p])})
			}
			json.NewEncoder(w).Encode(map[string]any{"files": list})
		case "/api/repos/r/secret-file":
			p := r.URL.Query().Get("path")
			content, ok := f.files[p]
			if !ok || r.URL.Query().Get("version") != strconv.FormatInt(f.version[p], 10) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			f.reads = append(f.reads, p)
			if f.onRead != nil {
				f.onRead(p)
			}
			w.Header().Set("X-Unbottle-Secret-Version", strconv.FormatInt(f.version[p], 10))
			fmt.Fprint(w, content)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return f, &chAPI{server: ts.URL, token: "unbottle_synthetic_test"}
}

func TestSecretsPullNeverOverwritesADifferentFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if got, err := placeSecretFile(root, "config/.env", []byte("SYNTHETIC=1\n"), false); got != "pulled" || err != nil {
		t.Fatalf("first pull: %s %v", got, err)
	}
	if info, _ := os.Stat(filepath.Join(dir, "config/.env")); info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions %v", info.Mode().Perm())
	}
	if got, _ := placeSecretFile(root, "config/.env", []byte("SYNTHETIC=1\n"), false); got != "unchanged" {
		t.Fatalf("same content: %s", got)
	}
	os.WriteFile(filepath.Join(dir, "config/.env"), []byte("LOCAL=edit\n"), 0o600)
	if got, _ := placeSecretFile(root, "config/.env", []byte("SYNTHETIC=2\n"), false); got != "refused" {
		t.Fatalf("a different file: %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config/.env")); string(b) != "LOCAL=edit\n" {
		t.Fatalf("a refused pull changed the file: %q", b)
	}
	if got, err := placeSecretFile(root, "config/.env", []byte("SYNTHETIC=2\n"), true); got != "replaced" || err != nil {
		t.Fatalf("forced: %s %v", got, err)
	}
	os.WriteFile(filepath.Join(dir, "elsewhere"), []byte("untouched\n"), 0o644)
	os.Symlink("elsewhere", filepath.Join(dir, "linked.env"))
	if _, err := placeSecretFile(root, "linked.env", []byte("SYNTHETIC=3\n"), true); err == nil {
		t.Fatal("a pull replaced a link")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "elsewhere")); string(b) != "untouched\n" {
		t.Fatalf("a pull wrote through a link: %q", b)
	}
}

func TestSecretRequestsNeverFollowARedirect(t *testing.T) {
	var elsewhere []string
	var mu sync.Mutex
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		elsewhere = append(elsewhere, r.Method+" "+r.URL.Path+" "+string(b))
		mu.Unlock()
		if strings.Contains(r.URL.Path, "/changes/") {
			json.NewEncoder(w).Encode(map[string]any{"id": "ch_x", "title": "followed"})
		}
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	api := &chAPI{server: srv.URL, token: "unbottle_synthetic_test"}
	repo := "secret-file-app"
	if _, err := api.putSecret(context.Background(), repo, "config/.env", []byte("SYNTHETIC=sv-redirect\n")); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("a redirected push: %v", err)
	}
	if _, err := api.secretContent(context.Background(), repo, "config/.env", 1); err == nil {
		t.Fatal("a redirected read succeeded")
	}
	if _, err := api.secretFiles(context.Background(), repo); err == nil {
		t.Fatal("a redirected list succeeded")
	}
	if _, err := api.removeSecret(context.Background(), repo, "config/.env"); err == nil {
		t.Fatal("a redirected removal succeeded")
	}
	mu.Lock()
	if len(elsewhere) != 0 {
		t.Fatalf("a secret request reached another server: %v", elsewhere)
	}
	mu.Unlock()
	ch, err := api.getChange(context.Background(), repo, "ch_x")
	if err != nil || ch.Title != "followed" {
		t.Fatalf("an ordinary change request to a repository named %s no longer follows a redirect: %+v %v", repo, ch, err)
	}
}

func TestSecretsPullRefusesALinkedFolderAndForcesOverALargeFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	os.MkdirAll(filepath.Join(dir, "real"), 0o755)
	os.Symlink("real", filepath.Join(dir, "config"))
	if _, err := placeSecretFile(root, "config/.env", []byte("SYNTHETIC=1\n"), true); err == nil {
		t.Fatal("a pull wrote below a linked folder")
	}
	if _, err := os.Lstat(filepath.Join(dir, "real", ".env")); err == nil {
		t.Fatal("the file went through the link")
	}
	big := make([]byte, secretMaxBytes+10)
	os.WriteFile(filepath.Join(dir, "big.env"), big, 0o600)
	if got, _ := placeSecretFile(root, "big.env", []byte("SYNTHETIC=2\n"), false); got != "refused" {
		t.Fatalf("over a large file without -force: %s", got)
	}
	if got, err := placeSecretFile(root, "big.env", []byte("SYNTHETIC=2\n"), true); got != "replaced" || err != nil {
		t.Fatalf("over a large file with -force: %s %v", got, err)
	}
}

func TestSecretsPullRefusesALinkedDestination(t *testing.T) {
	_, api := newFakeSecrets(t, map[string]string{".env": "SYNTHETIC=1\n"})
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "secrets")
	os.Symlink(real, link)
	if err := secretsPull(context.Background(), api, "r", []string{link}); err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("a pull into a linked folder: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(real, ".env")); err == nil {
		t.Fatal("the pull wrote through the link")
	}
}

func changeDirFixture(t *testing.T, dir string) {
	t.Helper()
	d, err := createDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
}

func assertNothingIn(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if err == nil && !de.IsDir() && strings.HasSuffix(p, ".env") {
			t.Fatalf("a secret file was written at %s", p)
		}
		return nil
	})
}

func TestSecretsPullNeverWritesIntoAChangeDirectory(t *testing.T) {
	_, api := newFakeSecrets(t, map[string]string{".env": "SYNTHETIC=1\n", "work/app.env": "SYNTHETIC=2\n"})
	base := t.TempDir()
	checkout := filepath.Join(base, "checkout")
	changeDirFixture(t, checkout)
	os.MkdirAll(filepath.Join(checkout, "src"), 0o755)
	os.Symlink(filepath.Join(checkout, "src"), filepath.Join(base, "link-to-src"))
	for _, dest := range []string{checkout, filepath.Join(checkout, "src"), filepath.Join(checkout, "new", "deeper"), filepath.Join(base, "link-to-src"), filepath.Join(base, "link-to-src", "below")} {
		err := secretsPull(context.Background(), api, "r", []string{dest})
		if err == nil || !strings.Contains(err.Error(), "change directory") && !(dest == filepath.Join(base, "link-to-src") && strings.Contains(err.Error(), "never written through a link")) {
			t.Fatalf("a pull into %s: %v", dest, err)
		}
	}
	parent := filepath.Join(base, "parent")
	changeDirFixture(t, filepath.Join(parent, "work"))
	err := secretsPull(context.Background(), api, "r", []string{parent})
	if err == nil || !strings.Contains(err.Error(), "work is a change directory") || !strings.Contains(err.Error(), "nothing was pulled") {
		t.Fatalf("a stored path that descends into a change directory: %v", err)
	}
	assertNothingIn(t, base)
	if err := secretsPull(context.Background(), api, "r", []string{parent, ".env"}); err != nil {
		t.Fatalf("a path that doesn't enter the change directory: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(parent, ".env")); string(b) != "SYNTHETIC=1\n" {
		t.Fatalf("pulled %q", b)
	}
}

func TestSecretsPullRefusesTheClientFolderInAnyCase(t *testing.T) {
	for _, reserved := range []string{".Unbottle-Change/x.env", "config/.UNBOTTLE-CHANGE/x.env"} {
		_, api := newFakeSecrets(t, map[string]string{reserved: "SYNTHETIC=1\n", "ok.env": "SYNTHETIC=2\n"})
		dest := t.TempDir()
		if err := secretsPull(context.Background(), api, "r", []string{dest}); err == nil || !strings.Contains(err.Error(), "metadata folder") {
			t.Fatalf("a pull of %s: %v", reserved, err)
		}
		assertNothingIn(t, dest)
		if entries, _ := os.ReadDir(dest); len(entries) != 0 {
			t.Fatalf("a refused pull left %v behind", entries)
		}
	}
}

func TestSecretsPullStopsWhenTheDestinationBecomesAChangeDirectory(t *testing.T) {
	for _, stored := range []string{"a.env", "config/b.env"} {
		f, api := newFakeSecrets(t, map[string]string{stored: "SYNTHETIC=1\n"})
		dest := filepath.Join(t.TempDir(), "secrets")
		f.onRead = func(string) {
			os.MkdirAll(filepath.Join(dest, chMetaDir), 0o700)
		}
		err := secretsPull(context.Background(), api, "r", []string{dest})
		if err == nil || !strings.Contains(err.Error(), "became a change directory") || !strings.Contains(err.Error(), "pull stopped") {
			t.Fatalf("%s: %v", stored, err)
		}
		assertNothingIn(t, dest)
	}
	f, api := newFakeSecrets(t, map[string]string{"a.env": "SYNTHETIC=1\n"})
	outer := t.TempDir()
	dest := filepath.Join(outer, "inner")
	f.onRead = func(string) {
		os.MkdirAll(filepath.Join(outer, chMetaDir), 0o700)
	}
	if err := secretsPull(context.Background(), api, "r", []string{dest}); err == nil || !strings.Contains(err.Error(), "is now in the change directory") {
		t.Fatalf("an ancestor that became a change directory: %v", err)
	}
	assertNothingIn(t, outer)
}

func TestSecretsPullStopsWhenTheDestinationMovesIntoAChangeDirectory(t *testing.T) {
	f, api := newFakeSecrets(t, map[string]string{"a.env": "SYNTHETIC=1\n"})
	base := t.TempDir()
	dest := filepath.Join(base, "secrets")
	checkout := filepath.Join(base, "checkout")
	changeDirFixture(t, checkout)
	f.onRead = func(string) {
		if err := os.Rename(dest, filepath.Join(checkout, "moved")); err != nil {
			t.Error(err)
		}
	}
	err := secretsPull(context.Background(), api, "r", []string{dest})
	if err == nil || !strings.Contains(err.Error(), "moved or was replaced") {
		t.Fatalf("a destination moved into a change directory mid-pull: %v", err)
	}
	assertNothingIn(t, base)
}

func TestSecretsPushRefusesTheClientFolderName(t *testing.T) {
	_, api := newFakeSecrets(t, map[string]string{})
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "config", ".Unbottle-Change"), 0o700)
	os.WriteFile(filepath.Join(dir, "config", ".Unbottle-Change", "x.env"), []byte("SYNTHETIC=1\n"), 0o600)
	if err := secretsPush(context.Background(), api, "r", []string{"-dir", dir, "config/.Unbottle-Change/x.env"}); err == nil || !strings.Contains(err.Error(), "metadata folder") {
		t.Fatalf("a push of a reserved path: %v", err)
	}
}
