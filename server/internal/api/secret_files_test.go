package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
)

type secretFixture struct {
	e                       *wenv
	carol, walt, rita, dan  client
	bob                     client
	carolB, waltB, ritaB    *browser
	danB, bobB              *browser
	notes, plain            *hosted
	envValue, keyValue      string
	envPath, keyPath, fresh string
}

func newSecretFixture(t *testing.T) *secretFixture {
	t.Helper()
	e := newWorkOSEnv(t)
	e.srv.SecretFiles = true
	e.srv.RepoVisibility = true
	f := &secretFixture{e: e, envValue: "SYNTHETIC_API_KEY=sv-7f3e9a1c-not-a-real-key\n", keyValue: "-----SYNTHETIC KEY bq82kx0-not-real-----\n",
		envPath: "config/.env", keyPath: "deploy/app.key", fresh: "config/new.env"}
	f.carolB, f.carol = e.person("user_carol", orgAcme, "")
	f.waltB, f.walt = e.person("user_walt", orgAcme, "")
	f.ritaB, f.rita = e.person("user_rita", orgAcme, "")
	f.danB, f.dan = e.person("user_dan", orgAcme, "")
	f.bobB, f.bob = e.person("user_bob", orgBeta, "")
	f.notes = newHosted(t, e, f.carol, "notes")
	f.plain = newHosted(t, e, f.carol, "plain")
	for _, repo := range []string{"notes", "plain"} {
		for wid, p := range map[string]string{"user_walt": "write", "user_rita": "read"} {
			if code := f.carol.do("PUT", fmt.Sprintf("/api/repos/%s/access/grants/%d", repo, e.uid(wid)), map[string]string{"permission": p}, nil); code != 204 {
				t.Fatalf("grant %s %s on %s: %d", wid, p, repo, code)
			}
		}
	}
	return f
}

type secretAnswer struct {
	code   int
	body   string
	header http.Header
}

func secretURL(repo, route, p string, version int64) string {
	q := url.Values{}
	if p != "" {
		q.Set("path", p)
	}
	if version > 0 {
		q.Set("version", fmt.Sprint(version))
	}
	u := "/api/repos/" + repo + route
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (c client) secretDo(method, u string, body []byte) secretAnswer {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+u, bytes.NewReader(body))
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return sendSecret(c.t, http.DefaultClient, req)
}

func (b *browser) secretDo(method, u string, body []byte) secretAnswer {
	b.e.t.Helper()
	req, _ := http.NewRequest(method, b.e.ts.URL+u, bytes.NewReader(body))
	if method != "GET" {
		req.Header.Set("X-CSRF-Token", b.csrf)
	}
	return sendSecret(b.e.t, b.c, req)
}

func sendSecret(t *testing.T, hc *http.Client, req *http.Request) secretAnswer {
	t.Helper()
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return secretAnswer{code: resp.StatusCode, body: string(b), header: resp.Header}
}

func (f *secretFixture) push(c client, repo, p, value string) secretFileMeta {
	f.e.t.Helper()
	a := c.secretDo("PUT", secretURL(repo, "/secret-file", p, 0), []byte(value))
	if a.code != 201 && a.code != 200 {
		f.e.t.Fatalf("push %s to %s: %d %s", p, repo, a.code, a.body)
	}
	var m secretFileMeta
	json.Unmarshal([]byte(a.body), &m)
	return m
}

func (f *secretFixture) seed() {
	f.e.t.Helper()
	f.push(f.walt, "notes", f.envPath, f.envValue)
	f.push(f.walt, "notes", f.keyPath, f.keyValue)
}

func (f *secretFixture) liveRows(repo string) int {
	var n int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM secret_files f JOIN repos r ON r.id=f.repo_id WHERE r.name=?`, repo).Scan(&n)
	return n
}

func TestSecretFilesRoundTripVersionsAndRemoval(t *testing.T) {
	f := newSecretFixture(t)
	first := f.push(f.walt, "notes", f.envPath, f.envValue)
	if first.Version != 1 || first.Size != int64(len(f.envValue)) || first.UpdatedBy.ID != f.e.uid("user_walt") || first.Deleted {
		t.Fatalf("first version: %+v", first)
	}
	got := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 0), nil)
	if got.code != 200 || got.body != f.envValue || got.header.Get("X-Unbottle-Secret-Version") != "1" || got.header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("read: %d %q %v", got.code, got.body, got.header)
	}
	binary := string([]byte{0, 1, 2, 0xff, 0xfe, '\n'})
	second := f.push(f.carol, "notes", f.envPath, binary)
	if second.Version != 2 {
		t.Fatalf("second version: %+v", second)
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 0), nil); a.body != binary {
		t.Fatalf("latest: %q", a.body)
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 1), nil); a.code != 200 || a.body != f.envValue {
		t.Fatalf("version 1: %d %q", a.code, a.body)
	}
	empty := f.push(f.walt, "notes", f.keyPath, "")
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.keyPath, 0), nil); a.code != 200 || a.body != "" || empty.Size != 0 {
		t.Fatalf("empty file: %d %q %+v", a.code, a.body, empty)
	}
	var list struct {
		Files  []secretFileMeta `json:"files"`
		Limits secretFileLimits `json:"limits"`
	}
	a := f.walt.secretDo("GET", secretURL("notes", "/secret-files", "", 0), nil)
	json.Unmarshal([]byte(a.body), &list)
	if a.code != 200 || len(list.Files) != 2 || list.Files[0].Path != f.envPath || list.Files[0].Version != 2 || list.Files[1].Path != f.keyPath || list.Limits != secretFileLimitsInEffect {
		t.Fatalf("list: %d %s", a.code, a.body)
	}
	if strings.Contains(a.body, "SYNTHETIC") {
		t.Fatalf("the list carries a value: %s", a.body)
	}
	if a := f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", f.envPath, 0), nil); a.code != 200 || !strings.Contains(a.body, `"deleted":true`) || !strings.Contains(a.body, `"version":3`) {
		t.Fatalf("remove: %d %s", a.code, a.body)
	}
	for _, v := range []int64{0, 3} {
		if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, v), nil); a.code != 404 || !strings.Contains(a.body, "secret_file_not_found") {
			t.Fatalf("read removed (version %d): %d %s", v, a.code, a.body)
		}
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 2), nil); a.code != 200 || a.body != binary {
		t.Fatalf("an earlier version after removal: %d %q", a.code, a.body)
	}
	if a := f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", f.envPath, 0), nil); a.code != 404 {
		t.Fatalf("remove twice: %d %s", a.code, a.body)
	}
	var hist struct {
		Versions []secretFileMeta `json:"versions"`
	}
	a = f.walt.secretDo("GET", secretURL("notes", "/secret-files/versions", f.envPath, 0), nil)
	json.Unmarshal([]byte(a.body), &hist)
	if len(hist.Versions) != 3 || !hist.Versions[0].Deleted || hist.Versions[1].UpdatedBy.ID != f.e.uid("user_carol") || hist.Versions[2].UpdatedBy.ID != f.e.uid("user_walt") {
		t.Fatalf("history: %s", a.body)
	}
	if again := f.push(f.walt, "notes", f.envPath, f.envValue); again.Version != 4 {
		t.Fatalf("a new version after removal: %+v", again)
	}
	if a := f.walt.secretDo("GET", secretURL("plain", "/secret-files", "", 0), nil); a.code != 200 || a.body != `{"files":[],"limits":{"maxFileBytes":1048576,"maxFiles":200,"versionsKept":20}}`+"\n" {
		t.Fatalf("another repository: %d %q", a.code, a.body)
	}
}

func filesContaining(t *testing.T, root string, needles ...string) []string {
	t.Helper()
	var hits []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for _, n := range needles {
			if bytes.Contains(b, []byte(n)) {
				hits = append(hits, p)
			}
		}
		return nil
	})
	return hits
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func slogDefaultTo(w io.Writer) func() {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return func() { slog.SetDefault(prev) }
}

func TestSecretFilesAreEncryptedAtRest(t *testing.T) {
	f := newSecretFixture(t)
	var logs lockedBuffer
	prev := slogDefaultTo(&logs)
	defer prev()
	f.seed()
	f.push(f.walt, "notes", f.envPath, f.envValue+"SECOND=sv-second-synthetic\n")
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 1), nil); a.body != f.envValue {
		t.Fatalf("read: %q", a.body)
	}
	f.e.srv.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	needles := []string{"sv-7f3e9a1c", "bq82kx0", "sv-second-synthetic"}
	if hits := filesContaining(t, f.e.tmp, needles...); len(hits) > 0 {
		t.Fatalf("a pushed value is stored in the clear in %v", hits)
	}
	var sealed []byte
	f.e.srv.DB.QueryRow(`SELECT sealed FROM secret_files WHERE path=? AND version=1`, f.envPath).Scan(&sealed)
	if len(sealed) < len(f.envValue)+28 || bytes.Contains(sealed, []byte(f.envValue)) {
		t.Fatalf("sealed copy: %d bytes", len(sealed))
	}
	for _, n := range needles {
		if strings.Contains(logs.String(), n) {
			t.Fatalf("a value reached the log: %s", logs.String())
		}
	}

	var repoID, tenant int64
	f.e.srv.DB.QueryRow(`SELECT id, tenant_id FROM repos WHERE name='notes'`).Scan(&repoID, &tenant)
	other, err := auth.New(f.e.srv.DB, "a-different-synthetic-server-secret-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := other.Sealer(secretFilesPurpose).Seal([]byte(f.keyValue), secretFileContext(Repo{ID: repoID, TenantID: tenant}, f.keyPath, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.srv.DB.Exec(`UPDATE secret_files SET sealed=? WHERE path=? AND version=1`, foreign, f.keyPath); err != nil {
		t.Fatal(err)
	}
	before := audited(t, f.e.srv, secretFileReadMeta)
	a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.keyPath, 0), nil)
	if a.code != 500 || !strings.Contains(a.body, "secret_file_undecryptable") || !strings.Contains(a.body, "UNBOTTLE_SECRET") || strings.Contains(a.body, "bq82kx0") {
		t.Fatalf("a value sealed under another secret: %d %s", a.code, a.body)
	}
	if audited(t, f.e.srv, secretFileReadMeta) != before {
		t.Fatal("a read that returned nothing was audited as a read")
	}
	if _, err := f.e.srv.DB.Exec(`UPDATE secret_files SET path='deploy/moved.key' WHERE path=?`, f.keyPath); err != nil {
		t.Fatal(err)
	}
	f.push(f.walt, "notes", f.keyPath, f.keyValue)
	var row []byte
	f.e.srv.DB.QueryRow(`SELECT sealed FROM secret_files WHERE path=? AND version=1`, f.keyPath).Scan(&row)
	f.e.srv.DB.Exec(`UPDATE secret_files SET sealed=? WHERE path='deploy/moved.key'`, row)
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", "deploy/moved.key", 0), nil); a.code != 500 || strings.Contains(a.body, "bq82kx0") {
		t.Fatalf("a sealed copy moved to another path decrypted: %d %s", a.code, a.body)
	}
}

func TestSecretFileContentNeedsAnAPIToken(t *testing.T) {
	f := newSecretFixture(t)
	f.seed()
	var content, metadata []string
	for _, p := range f.e.srv.routePatterns {
		switch {
		case strings.HasSuffix(p, "/secret-file"):
			content = append(content, p)
		case strings.Contains(p, "secret-file"):
			metadata = append(metadata, p)
		}
	}
	if len(content) != 3 || len(metadata) != 2 {
		t.Fatalf("secret file routes: content %v, metadata %v", content, metadata)
	}
	for _, p := range content {
		method, route, _ := strings.Cut(p, " ")
		u := strings.Replace(route, "{repo}", "notes", 1) + "?path=" + url.QueryEscape(f.envPath)
		for _, b := range []*browser{f.waltB, f.carolB} {
			a := b.secretDo(method, u, []byte("SYNTHETIC_FROM_A_BROWSER=1\n"))
			if a.code != 403 || !strings.Contains(a.body, `"reason":"token_required"`) || strings.Contains(a.body, "sv-7f3e9a1c") {
				t.Errorf("%s with a session cookie: %d %s", p, a.code, a.body)
			}
		}
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 0), nil); a.code != 200 || a.body != f.envValue {
		t.Fatalf("the same read with a token: %d %q", a.code, a.body)
	}
	req, _ := http.NewRequest("GET", f.e.ts.URL+secretURL("notes", "/secret-file", f.envPath, 0), nil)
	req.Header.Set("Authorization", "Bearer "+f.walt.token)
	if a := sendSecret(t, f.waltB.c, req); a.code != 200 || a.body != f.envValue {
		t.Fatalf("a token sent beside a session cookie: %d %q", a.code, a.body)
	}
	if v := f.liveRows("notes"); v != 2 {
		t.Fatalf("a browser session changed secret files: %d rows", v)
	}
	for _, p := range metadata {
		_, route, _ := strings.Cut(p, " ")
		u := strings.Replace(route, "{repo}", "notes", 1) + "?path=" + url.QueryEscape(f.envPath)
		for _, b := range []*browser{f.waltB} {
			a := b.secretDo("GET", u, nil)
			if a.code != 200 || !strings.Contains(a.body, f.envPath) || strings.Contains(a.body, "sv-7f3e9a1c") {
				t.Errorf("%s with a session cookie: %d %s", p, a.code, a.body)
			}
		}
		if a := f.walt.secretDo("GET", u, nil); a.code != 200 {
			t.Errorf("%s with a token: %d %s", p, a.code, a.body)
		}
	}
}

type secretProbe struct {
	method, route, path string
	version             int64
	body                []byte
}

func (f *secretFixture) probes() []secretProbe {
	return []secretProbe{
		{"GET", "/secret-files", "", 0, nil},
		{"GET", "/secret-files/versions", f.envPath, 0, nil},
		{"GET", "/secret-files/versions", f.fresh, 0, nil},
		{"GET", "/secret-file", f.envPath, 0, nil},
		{"GET", "/secret-file", f.envPath, 1, nil},
		{"GET", "/secret-file", f.fresh, 0, nil},
		{"GET", "/secret-file", "../escape", 0, nil},
		{"PUT", "/secret-file", f.envPath, 0, []byte("SYNTHETIC_OVERWRITE=1\n")},
		{"PUT", "/secret-file", f.fresh, 0, []byte("SYNTHETIC_NEW=1\n")},
		{"PUT", "/secret-file", f.fresh, 0, bytes.Repeat([]byte("x"), secretFileMaxBytes+1)},
		{"DELETE", "/secret-file", f.envPath, 0, nil},
		{"DELETE", "/secret-file", f.fresh, 0, nil},
	}
}

type secretCaller struct {
	name  string
	send  func(method, u string, body []byte) secretAnswer
	sees  bool
	token bool
}

func normalized(a secretAnswer, repo string) string {
	return fmt.Sprintf("%d %s", a.code, strings.ReplaceAll(a.body, repo, "<repo>"))
}

func (f *secretFixture) callers(anonymous client) []secretCaller {
	return []secretCaller{
		{"administrator", f.carol.secretDo, true, true},
		{"writer", f.walt.secretDo, true, true},
		{"reader", f.rita.secretDo, false, true},
		{"reader's browser", f.ritaB.secretDo, false, false},
		{"member without a grant", f.dan.secretDo, false, true},
		{"member without a grant, browser", f.danB.secretDo, false, false},
		{"another workspace", f.bob.secretDo, false, true},
		{"another workspace, browser", f.bobB.secretDo, false, false},
		{"anonymous", anonymous.secretDo, false, false},
		{"revoked token", client{f.e.t, f.e.ts.URL, "unbottle_synthetic_revoked"}.secretDo, false, false},
	}
}

func (f *secretFixture) sweep(t *testing.T, stage string, want func(c secretCaller) bool) {
	t.Helper()
	anonymous := client{t, f.e.ts.URL, ""}
	for _, c := range f.callers(anonymous) {
		for _, p := range f.probes() {
			label := fmt.Sprintf("%s: %s %s %s path=%q v=%d", stage, c.name, p.method, p.route, p.path, p.version)
			before := f.liveRows("notes")
			hidden := c.send(p.method, secretURL("notes", p.route, p.path, p.version), p.body)
			after := f.liveRows("notes")
			if want(c) {
				if hidden.code >= 500 {
					t.Errorf("%s: %d %s", label, hidden.code, hidden.body)
				}
				if after != before {
					f.restore(t)
				}
				continue
			}
			if after != before {
				t.Errorf("%s changed the repository's secret files", label)
			}
			if strings.Contains(hidden.body, "SYNTHETIC") || strings.Contains(hidden.body, f.envPath) || strings.Contains(hidden.body, f.keyPath) {
				t.Errorf("%s mentions a secret file: %s", label, hidden.body)
			}
			empty := c.send(p.method, secretURL("plain", p.route, p.path, p.version), p.body)
			missing := c.send(p.method, secretURL("absent", p.route, p.path, p.version), p.body)
			if normalized(hidden, "notes") != normalized(empty, "plain") || normalized(hidden, "notes") != normalized(missing, "absent") {
				t.Errorf("%s:\n  with secret files %s\n  with none         %s\n  no repository     %s", label, normalized(hidden, "notes"), normalized(empty, "plain"), normalized(missing, "absent"))
			}
			if f.liveRows("plain") != 0 {
				t.Fatalf("%s created a secret file in a repository it can't write", label)
			}
		}
	}
}

func (f *secretFixture) restore(t *testing.T) {
	t.Helper()
	f.e.srv.DB.Exec(`DELETE FROM secret_files`)
	f.seed()
}

func TestSecretFilesAuthorizationMatrix(t *testing.T) {
	f := newSecretFixture(t)
	f.seed()
	f.sweep(t, "private", func(c secretCaller) bool { return c.sees && c.token })
	for _, repo := range []string{"notes", "plain"} {
		if code, body := f.carol.raw("PUT", "/api/repos/"+repo+"/access/visibility", map[string]string{"visibility": "workspace", "confirm": repo}); code != 204 {
			t.Fatalf("make %s readable by the workspace: %d %v", repo, code, body)
		}
	}
	f.sweep(t, "workspace-readable", func(c secretCaller) bool { return c.sees && c.token })
	if a := f.dan.secretDo("GET", "/api/repos/notes", nil); a.code != 200 || !strings.Contains(a.body, `"view":"published"`) {
		t.Fatalf("the member without a grant should be on the published view: %d %s", a.code, a.body)
	}
	f.e.srv.SecretFiles = false
	f.sweep(t, "switched off", func(secretCaller) bool { return false })
	for _, p := range f.probes() {
		a := f.walt.secretDo(p.method, secretURL("notes", p.route, p.path, p.version), p.body)
		if a.code != 404 || !strings.Contains(a.body, `"reason":"secret_files_disabled"`) {
			t.Errorf("switched off, the writer's %s %s: %d %s", p.method, p.route, a.code, a.body)
		}
	}
	if f.liveRows("notes") != 2 {
		t.Fatal("switching the feature off lost secret files")
	}
	f.e.srv.SecretFiles = true
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 0), nil); a.body != f.envValue {
		t.Fatalf("after switching back on: %d %q", a.code, a.body)
	}
	if code := f.carol.do("DELETE", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid("user_walt")), nil, nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 0), nil); a.code != 404 || strings.Contains(a.body, "SYNTHETIC") {
		t.Fatalf("a revoked writer: %d %s", a.code, a.body)
	}
	_, gina := f.e.person("user_gina", orgAcme, "")
	f.e.addRepo("acme", "mirror", "o", "app")
	if a := gina.secretDo("GET", secretURL("mirror", "/secret-files", "", 0), nil); a.code != 404 {
		t.Fatalf("a GitHub repository the caller can't write: %d %s", a.code, a.body)
	}
}

func TestSecretFilesAreMentionedNowhereElse(t *testing.T) {
	f := newSecretFixture(t)
	if err := f.e.srv.EnableChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.e.srv.DisableChanges)
	if code, body := f.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "workspace", "confirm": "notes"}); code != 204 {
		t.Fatalf("visibility: %d %v", code, body)
	}
	names := []string{"writer", "reader", "member", "administrator"}
	var streams []<-chan string
	for _, c := range []client{f.walt, f.rita, f.dan, f.carol} {
		got, stop := readEvents(t, c)
		defer stop()
		streams = append(streams, got)
	}
	f.seed()
	f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", f.keyPath, 0), nil)
	for i, heard := range f.e.heardBefore(t, "acme", streams...) {
		if len(heard) > 0 {
			t.Errorf("the %s's event stream heard %v while secret files were written", names[i], heard)
		}
	}
	var ch changeT
	if code := f.walt.do("POST", "/api/repos/notes/changes", map[string]any{"title": "work"}, &ch); code != 201 {
		t.Fatalf("change: %d", code)
	}
	reads := []string{"/api/repos", "/api/repos/notes", "/api/repos/notes/refs", "/api/repos/notes/tree?revision=main&path=",
		"/api/repos/notes/tree?revision=main&path=config", "/api/repos/notes/history?revision=main",
		"/api/repos/notes/changes", "/api/repos/notes/changes/" + ch.ID, "/api/repos/notes/changes/" + ch.ID + "/tree",
		"/api/repos/notes/changes/" + ch.ID + "/files", "/api/repos/notes/access", "/api/changes", "/api/me", "/api/prs", "/api/inbox", "/api/admin/repos"}
	head := mustGit(t, f.notes.clone, "", "rev-parse", "HEAD")
	reads = append(reads, "/api/repos/notes/checks?commit="+head, "/api/repos/notes/checks/history?commit="+head+"&name=tests",
		"/api/repos/notes/changes/"+ch.ID+"/checks")
	needles := []string{f.envPath, f.keyPath, "secret-file", "secret_file", "SYNTHETIC"}
	for name, c := range map[string]client{"writer": f.walt, "reader": f.rita, "member": f.dan, "administrator": f.carol, "another workspace": f.bob} {
		for _, p := range reads {
			code, body := c.send("GET", p, nil)
			for _, n := range needles {
				if strings.Contains(strings.ToLower(body), strings.ToLower(n)) {
					t.Errorf("%s GET %s (%d) mentions %q: %.300s", name, p, code, n, body)
				}
			}
		}
		for _, route := range []string{"/raw?revision=main&path=", "/blob?revision=main&path=", "/tree?revision=main&path="} {
			for _, pair := range [][2]string{{f.envPath, "config/never.env"}, {f.keyPath, "deploy/never.key"}} {
				hc, hb := c.send("GET", "/api/repos/notes"+route+url.QueryEscape(pair[0]), nil)
				mc, mb := c.send("GET", "/api/repos/notes"+route+url.QueryEscape(pair[1]), nil)
				if hc != mc || strings.ReplaceAll(hb, pair[0], "<p>") != strings.ReplaceAll(mb, pair[1], "<p>") {
					t.Errorf("%s GET %s%s answers %d %s; a path never used answers %d %s", name, route, pair[0], hc, hb, mc, mb)
				}
			}
		}
		for _, method := range []string{"tools/list"} {
			body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method})
			req, _ := http.NewRequest("POST", f.e.ts.URL+"/mcp", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+c.token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(strings.ToLower(string(raw)), "secret") || !strings.Contains(string(raw), "list_repo_tree") {
				t.Errorf("%s MCP %s: %.300s", name, method, raw)
			}
		}
		for _, call := range []struct {
			tool string
			args map[string]any
		}{
			{"get_repo", map[string]any{"repo": "notes"}},
			{"list_repo_tree", map[string]any{"repo": "notes"}},
			{"list_repo_tree", map[string]any{"repo": "notes", "path": "config"}},
			{"list_repo_refs", map[string]any{"repo": "notes"}},
			{"list_changes", map[string]any{"repo": "notes"}},
			{"list_checks", map[string]any{"repo": "notes", "commit": head}},
			{"list_change_checks", map[string]any{"repo": "notes", "change": ch.ID}},
			{"list_change_tree", map[string]any{"repo": "notes", "change": ch.ID}},
		} {
			text := strings.ToLower(mcpText(mcpTool(t, f.e, c, call.tool, call.args)))
			for _, n := range needles {
				if strings.Contains(text, strings.ToLower(n)) {
					t.Errorf("%s MCP %s %v mentions %q: %.300s", name, call.tool, call.args, n, text)
				}
			}
		}
	}
}

func TestSecretFileAuditEntries(t *testing.T) {
	f := newSecretFixture(t)
	f.push(f.walt, "notes", f.envPath, f.envValue)
	f.push(f.walt, "notes", f.envPath, f.envValue+"MORE=sv-more-synthetic\n")
	f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 1), nil)
	f.walt.secretDo("GET", secretURL("notes", "/secret-files", "", 0), nil)
	f.walt.secretDo("GET", secretURL("notes", "/secret-files/versions", f.envPath, 0), nil)
	f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", f.envPath, 0), nil)
	f.rita.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 1), nil)
	var tokenID, repoID int64
	f.e.srv.DB.QueryRow(`SELECT t.id FROM api_tokens t WHERE t.user_id=?`, f.e.uid("user_walt")).Scan(&tokenID)
	f.e.srv.DB.QueryRow(`SELECT id FROM repos WHERE name='notes'`).Scan(&repoID)
	rows, err := f.e.srv.DB.Query(`SELECT actor_id, actor_kind, action, target, detail FROM audit_log WHERE action LIKE 'secret_file.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var actor int64
		var kind, action, target, detail string
		rows.Scan(&actor, &kind, &action, &target, &detail)
		got = append(got, fmt.Sprintf("%d %s %s %s %s", actor, kind, action, target, detail))
	}
	rows.Close()
	walt := f.e.uid("user_walt")
	want := []string{
		fmt.Sprintf(`%d user secret_file.written repo:%d {"path":"config/.env","token":%d,"version":1}`, walt, repoID, tokenID),
		fmt.Sprintf(`%d user secret_file.written repo:%d {"path":"config/.env","token":%d,"version":2}`, walt, repoID, tokenID),
		fmt.Sprintf(`%d user secret_file.read repo:%d {"path":"config/.env","token":%d,"version":1}`, walt, repoID, tokenID),
		fmt.Sprintf(`%d user secret_file.deleted repo:%d {"path":"config/.env","token":%d,"version":3}`, walt, repoID, tokenID),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || tokenID == 0 {
		t.Fatalf("audit:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	f.push(f.walt, "notes", f.keyPath, f.keyValue)
	if _, err := f.e.srv.DB.Exec(`CREATE TRIGGER secret_audit_down BEFORE INSERT ON audit_log WHEN NEW.action LIKE 'secret_file.%' BEGIN SELECT RAISE(ABORT, 'synthetic audit outage'); END`); err != nil {
		t.Fatal(err)
	}
	before := f.liveRows("notes")
	for _, p := range []secretProbe{
		{"PUT", "/secret-file", f.keyPath, 0, []byte(f.keyValue)},
		{"PUT", "/secret-file", f.fresh, 0, []byte(f.envValue)},
		{"GET", "/secret-file", f.envPath, 2, nil},
		{"GET", "/secret-file", f.keyPath, 0, nil},
		{"DELETE", "/secret-file", f.keyPath, 0, nil},
	} {
		a := f.walt.secretDo(p.method, secretURL("notes", p.route, p.path, p.version), p.body)
		if a.code != 503 || !strings.Contains(a.body, "audit_unavailable") || strings.Contains(a.body, "SYNTHETIC") {
			t.Errorf("%s %s with the audit log failing: %d %s", p.method, p.path, a.code, a.body)
		}
	}
	if f.liveRows("notes") != before {
		t.Fatal("an operation whose audit entry failed stored a version")
	}
	f.e.srv.DB.Exec(`DROP TRIGGER secret_audit_down`)
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 2), nil); a.code != 200 {
		t.Fatalf("after the audit log recovers: %d %s", a.code, a.body)
	}
	var leaked int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%SYNTHETIC%' OR detail LIKE '%sv-%'`).Scan(&leaked)
	if leaked != 0 {
		t.Fatal("an audit entry holds content")
	}
}

func TestSecretFileLimitsAndPaths(t *testing.T) {
	f := newSecretFixture(t)
	for _, p := range []string{"", ".git/config", "a/.git/x", "../x", "a/../b", "/abs", "a//b", "a/", "a\\b", "a\x00b", "GIT~1/x", strings.Repeat("a", 5000), ".unbottle-change/state.json", ".Unbottle-Change/x", "config/.unbottle-change/x", "a/.UNBOTTLE-CHANGE"} {
		a := f.walt.secretDo("PUT", secretURL("notes", "/secret-file", p, 0), []byte("X=1\n"))
		if a.code != 400 || !strings.Contains(a.body, "invalid_path") {
			t.Errorf("path %q: %d %s", p, a.code, a.body)
		}
	}
	f.push(f.walt, "notes", "config/.env", "X=1\n")
	for _, p := range []string{"config", "config/.env/inner"} {
		if a := f.walt.secretDo("PUT", secretURL("notes", "/secret-file", p, 0), []byte("X=2\n")); a.code != 409 || !strings.Contains(a.body, `"conflictsWith":"config/.env"`) {
			t.Errorf("%s beside config/.env: %d %s", p, a.code, a.body)
		}
	}
	f.push(f.walt, "notes", "config/.env2", "X=3\n")
	f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", "config/.env", 0), nil)
	f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", "config/.env2", 0), nil)
	if a := f.walt.secretDo("PUT", secretURL("notes", "/secret-file", "config", 0), []byte("X=4\n")); a.code != 201 {
		t.Errorf("a path whose conflicting secret files were removed: %d %s", a.code, a.body)
	}
	f.e.srv.DB.Exec(`DELETE FROM secret_files`)
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", "x.env", 0)+"&version=-1", nil); a.code != 400 {
		t.Errorf("negative version: %d %s", a.code, a.body)
	}
	exact := bytes.Repeat([]byte("s"), secretFileMaxBytes)
	if a := f.walt.secretDo("PUT", secretURL("notes", "/secret-file", "big.bin", 0), exact); a.code != 201 {
		t.Fatalf("a file of exactly the limit: %d %s", a.code, a.body)
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", "big.bin", 0), nil); !bytes.Equal([]byte(a.body), exact) {
		t.Fatal("a file of exactly the limit didn't come back whole")
	}
	if a := f.walt.secretDo("PUT", secretURL("notes", "/secret-file", "bigger.bin", 0), append(exact, 's')); a.code != 413 || !strings.Contains(a.body, "too_large") {
		t.Fatalf("one byte over: %d %s", a.code, a.body)
	}
	pr, pw := io.Pipe()
	go func() {
		pw.Write(exact)
		pw.Write([]byte("over"))
		pw.Close()
	}()
	req, _ := http.NewRequest("PUT", f.e.ts.URL+secretURL("notes", "/secret-file", "streamed.bin", 0), pr)
	req.Header.Set("Authorization", "Bearer "+f.walt.token)
	if a := sendSecret(t, http.DefaultClient, req); a.code != 413 {
		t.Fatalf("an over-long body without a length: %d %s", a.code, a.body)
	}
	for i := 0; i < secretFileVersions+5; i++ {
		f.push(f.walt, "notes", "rotating.env", fmt.Sprintf("V=%d\n", i))
	}
	var hist struct {
		Versions []secretFileMeta `json:"versions"`
	}
	a := f.walt.secretDo("GET", secretURL("notes", "/secret-files/versions", "rotating.env", 0), nil)
	json.Unmarshal([]byte(a.body), &hist)
	if len(hist.Versions) != secretFileVersions || hist.Versions[0].Version != secretFileVersions+5 || hist.Versions[len(hist.Versions)-1].Version != 6 {
		t.Fatalf("versions kept: %d, newest %d", len(hist.Versions), hist.Versions[0].Version)
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", "rotating.env", 5), nil); a.code != 404 {
		t.Fatalf("a version beyond the bound: %d %s", a.code, a.body)
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-file", "rotating.env", 6), nil); a.code != 200 || a.body != "V=5\n" {
		t.Fatalf("the oldest kept version: %d %q", a.code, a.body)
	}
	f.e.srv.DB.Exec(`DELETE FROM secret_files`)
	for i := 0; i < secretFilesPerRepo; i++ {
		f.push(f.walt, "notes", fmt.Sprintf("many/%03d.env", i), "")
	}
	if a := f.walt.secretDo("PUT", secretURL("notes", "/secret-file", "many/one-more.env", 0), nil); a.code != 409 || !strings.Contains(a.body, "too_many_secret_files") {
		t.Fatalf("one file over the limit: %d %s", a.code, a.body)
	}
	if m := f.push(f.walt, "notes", "many/000.env", "X=2\n"); m.Version != 2 {
		t.Fatalf("a new version of an existing file at the limit: %+v", m)
	}
	f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", "many/000.env", 0), nil)
	if a := f.walt.secretDo("PUT", secretURL("notes", "/secret-file", "many/one-more.env", 0), nil); a.code != 201 {
		t.Fatalf("after removing one: %d %s", a.code, a.body)
	}
}

func TestSecretFileWritesAndReadsRecheckTheGrant(t *testing.T) {
	f := newSecretFixture(t)
	f.seed()
	pr, pw := io.Pipe()
	done := make(chan secretAnswer, 1)
	afterContinue := &http.Client{Transport: &http.Transport{ExpectContinueTimeout: hangGuard}}
	defer afterContinue.CloseIdleConnections()
	reading := make(chan struct{})
	trace := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { close(reading) }})
	go func() {
		req, _ := http.NewRequestWithContext(trace, "PUT", f.e.ts.URL+secretURL("notes", "/secret-file", f.envPath, 0), pr)
		req.Header.Set("Authorization", "Bearer "+f.walt.token)
		req.Header.Set("Expect", "100-continue")
		done <- sendSecret(t, afterContinue, req)
	}()
	if _, err := pw.Write([]byte("SYNTHETIC_LATE=sv-")); err != nil {
		t.Fatalf("the server answered before it read the upload: %v %+v", err, <-done)
	}
	select {
	case <-reading:
	default:
		t.Fatal("the upload was sent without the server's 100 Continue, so the handler may not have been reading it")
	}
	if code := f.carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", f.e.uid("user_walt")), map[string]string{"permission": "read"}, nil); code != 204 {
		t.Fatalf("demote: %d", code)
	}
	pw.Write([]byte("written-after-revocation\n"))
	pw.Close()
	a := <-done
	if a.code != 404 || !strings.Contains(a.body, "repo_not_found") {
		t.Fatalf("a write whose grant was revoked while it uploaded: %d %s", a.code, a.body)
	}
	var latest int64
	f.e.srv.DB.QueryRow(`SELECT MAX(version) FROM secret_files WHERE path=?`, f.envPath).Scan(&latest)
	if latest != 1 {
		t.Fatalf("a write after revocation stored version %d", latest)
	}
}

func TestSecretFileAuditEntriesAreReadByWorkspaceAdministrators(t *testing.T) {
	f := newSecretFixture(t)
	adaB, _ := f.e.personAs("user_ada", orgAcme, "admin", "")
	f.seed()
	f.walt.secretDo("GET", secretURL("notes", "/secret-file", f.envPath, 0), nil)
	list := adaB.secretDo("GET", "/api/audit?limit=500", nil)
	export := adaB.secretDo("GET", "/api/audit/export", nil)
	for _, a := range []secretAnswer{list, export} {
		if a.code != 200 || strings.Count(a.body, `"secret_file.`) != 3 || !strings.Contains(a.body, f.envPath) || strings.Contains(a.body, "SYNTHETIC") {
			t.Fatalf("a workspace administrator's audit log: %d %.600s", a.code, a.body)
		}
	}
	if a := f.dan.secretDo("GET", "/api/audit", nil); a.code != 403 || strings.Contains(a.body, f.envPath) {
		t.Fatalf("a member's audit log: %d %s", a.code, a.body)
	}
}

func TestSecretFileMetadataRechecksTheGrantInItsTransaction(t *testing.T) {
	f := newSecretFixture(t)
	f.seed()
	ctx := context.Background()
	hold, err := f.e.srv.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.Exec(`DELETE FROM repo_grants WHERE user_id=? AND source='local'`, f.e.uid("user_walt")); err != nil {
		t.Fatal(err)
	}
	done := make(chan secretAnswer, 2)
	go func() { done <- f.walt.secretDo("GET", secretURL("notes", "/secret-files", "", 0), nil) }()
	go func() {
		done <- f.walt.secretDo("GET", secretURL("notes", "/secret-files/versions", "config/later.env", 0), nil)
	}()
	time.Sleep(300 * time.Millisecond)
	var repoID, tenant int64
	hold.QueryRow(`SELECT id, tenant_id FROM repos WHERE name='notes'`).Scan(&repoID, &tenant)
	if _, err := hold.Exec(`INSERT INTO secret_files(repo_id, tenant_id, path, version, size, sealed, created_by, created_at) VALUES(?,?, 'config/later.env', 1, 1, x'00', ?, 1)`,
		repoID, tenant, f.e.uid("user_carol")); err != nil {
		t.Fatal(err)
	}
	if err := hold.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		a := <-done
		if a.code != 404 || strings.Contains(a.body, "later.env") || strings.Contains(a.body, f.envPath) {
			t.Errorf("metadata read across a revocation: %d %s", a.code, a.body)
		}
	}
}

func TestSecretFileHistoryOfRemovedPathsIsBounded(t *testing.T) {
	f := newSecretFixture(t)
	for i := 0; i < secretFilesPerRepo+5; i++ {
		p := fmt.Sprintf("old/%03d.env", i)
		f.push(f.walt, "notes", p, "X=1\n")
		if a := f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", p, 0), nil); a.code != 200 {
			t.Fatalf("remove %s: %d %s", p, a.code, a.body)
		}
	}
	f.e.srv.DB.Exec(`UPDATE secret_files SET created_at=1`)
	f.push(f.walt, "notes", "aaa.env", "X=1\n")
	f.walt.secretDo("DELETE", secretURL("notes", "/secret-file", "aaa.env", 0), nil)
	var oldest, newest int
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM secret_files WHERE path='old/005.env'`).Scan(&oldest)
	f.e.srv.DB.QueryRow(`SELECT COUNT(*) FROM secret_files WHERE path='aaa.env'`).Scan(&newest)
	if oldest != 1 || newest != 2 {
		t.Fatalf("removals in the same millisecond weren't evicted in the order they happened: old/005.env keeps %d rows, aaa.env %d", oldest, newest)
	}
	var full int
	f.e.srv.DB.QueryRow(`SELECT COUNT(DISTINCT path) FROM secret_files WHERE deleted=0`).Scan(&full)
	if full != secretFilesPerRepo {
		t.Fatalf("%d removed paths kept their history, want %d", full, secretFilesPerRepo)
	}
	for _, p := range []string{"old/000.env", "old/004.env"} {
		var hist struct {
			Versions []secretFileMeta `json:"versions"`
		}
		a := f.walt.secretDo("GET", secretURL("notes", "/secret-files/versions", p, 0), nil)
		json.Unmarshal([]byte(a.body), &hist)
		if a.code != 200 || len(hist.Versions) != 1 || !hist.Versions[0].Deleted || hist.Versions[0].Version != 2 {
			t.Fatalf("the oldest removed path %s should keep only its removal: %d %s", p, a.code, a.body)
		}
		if m := f.push(f.walt, "notes", p, "X=2\n"); m.Version != 3 {
			t.Fatalf("%s written again starts at version %d, not 3", p, m.Version)
		}
	}
	if a := f.walt.secretDo("GET", secretURL("notes", "/secret-files/versions", "old/204.env", 0), nil); a.code != 200 {
		t.Fatalf("the newest removed path lost its history: %d", a.code)
	}
}

func TestAChecksPathRevealsNothingAboutSecretFiles(t *testing.T) {
	f := newSecretFixture(t)
	f.seed()
	head := mustGit(t, f.notes.clone, "", "rev-parse", "HEAD")
	report := func(name, path string) {
		body := map[string]any{"commit": head, "name": name, "status": "failed", "summary": "one finding",
			"startedAt": "2026-11-22T10:00:00Z", "finishedAt": "2026-11-22T10:01:00Z",
			"annotations": []map[string]any{{"path": path, "startLine": 1, "level": "failure", "message": "look here"}}}
		if code, out := f.walt.raw("POST", "/api/repos/notes/checks", body); code != 201 {
			t.Fatalf("report %s: %d %v", name, code, out)
		}
	}
	report("about-a-secret", f.envPath)
	report("about-nothing", "config/never.env")
	for name, c := range map[string]client{"reader": f.rita, "member": f.dan, "writer": f.walt} {
		code, body := c.send("GET", "/api/repos/notes/checks?commit="+head, nil)
		var out struct {
			Checks []map[string]any `json:"checks"`
		}
		json.Unmarshal([]byte(body), &out)
		normalized := map[string]string{}
		for _, ck := range out.Checks {
			for _, k := range []string{"id", "createdAt", "updatedAt", "reportedAt"} {
				delete(ck, k)
			}
			b, _ := json.Marshal(ck)
			text := strings.ReplaceAll(strings.ReplaceAll(string(b), f.envPath, "<path>"), "config/never.env", "<path>")
			normalized[ck["name"].(string)] = strings.ReplaceAll(strings.ReplaceAll(text, "about-a-secret", "<name>"), "about-nothing", "<name>")
		}
		if name == "member" {
			if code != 404 {
				t.Fatalf("a member without a grant read checks: %d %s", code, body)
			}
			continue
		}
		if code != 200 || len(normalized) != 2 || normalized["about-a-secret"] != normalized["about-nothing"] {
			t.Fatalf("%s: a check at a secret file's path differs from one at a path never used: %d\n%s", name, code, body)
		}
		if strings.Contains(body, "SYNTHETIC") || strings.Contains(body, "secret_file") {
			t.Fatalf("%s: %s", name, body)
		}
	}
}
