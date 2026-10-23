package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/media"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

type part struct {
	field, file, ct string
	data            []byte
}

// upload posts a multipart body and decodes a 2xx JSON response into out.
func (c client) upload(path string, parts []part, out any) int {
	c.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		if p.file == "" {
			mw.WriteField(p.field, string(p.data))
			continue
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, p.field, p.file))
		if p.ct != "" {
			h.Set("Content-Type", p.ct)
		}
		w, _ := mw.CreatePart(h)
		w.Write(p.data)
	}
	mw.Close()
	req, _ := http.NewRequest("POST", c.base+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 300 && out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			c.t.Fatalf("decode %s: %v", b, err)
		}
	} else if resp.StatusCode >= 300 {
		c.t.Logf("POST %s -> %d %s", path, resp.StatusCode, b)
	}
	return resp.StatusCode
}

func (c client) get(path string) (int, string, string) {
	c.t.Helper()
	req, _ := http.NewRequest("GET", c.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
}

var png1 = []byte("\x89PNG\r\n\x1a\nbefore")
var png2 = []byte("\x89PNG\r\n\x1a\nafter")

func TestCIMedia(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")
	baseSHA := run(t, src, "git", "rev-parse", "HEAD")
	run(t, src, "git", "checkout", "-qb", "feat")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n\nvar x = 1\n"), 0o644)
	run(t, src, "git", "commit", "-qam", "one")
	c1 := run(t, src, "git", "rev-parse", "HEAD")
	os.WriteFile(filepath.Join(src, "b.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "two")
	c2 := run(t, src, "git", "rev-parse", "HEAD")
	run(t, src, "git", "checkout", "-qb", "other", "main")
	os.WriteFile(filepath.Join(src, "c.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "unrelated")
	other := run(t, src, "git", "rev-parse", "HEAD")

	fake := ghfake.New(c2)
	fake.SetPermission("o/r", "outsider", "")
	fake.SetPermission("o/r", "reader", "pull")
	ts, srv := newAuthServer(t, tmp, fake)
	st, err := storage.NewDir(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Store = st
	srv.Media = media.NewProcessor(srv.DB, st, tmp)
	srv.Media.OnDone = srv.OnMediaDone
	script, _ := filepath.Abs("../media/testdata/fake-transcribe.sh")
	srv.Media.TranscribeCmd = script + " {in} {out}"
	srv.Media.Start(t.Context(), 1)

	owner := client{t, ts.URL, signIn(t, ts, "owner")}
	reader := client{t, ts.URL, signIn(t, ts, "reader")}
	outsider := client{t, ts.URL, signIn(t, ts, "outsider")}
	if _, err := srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r")); err != nil {
		t.Fatal(err)
	}
	var pr PR
	if code := owner.do("POST", "/api/prs", map[string]any{"repo": "r", "title": "Feat", "baseRef": "main", "headRef": "feat", "publish": true}, &pr); code != 201 {
		t.Fatalf("create PR: %d", code)
	}
	drainAll(t, srv) // published on GitHub as #1
	base := fmt.Sprintf("/api/prs/%d", pr.ID)
	img := func(name string, data []byte) part { return part{"file", name, "image/png", data} }

	// Commit validation: the SHA must belong to the PR (abbreviations are expanded).
	var ms []Media
	if code := owner.upload(base+"/media", []part{{field: "commit", data: []byte(c1[:10])}, img("shot.png", png1)}, &ms); code != 201 {
		t.Fatalf("upload with commit: %d", code)
	}
	if ms[0].HeadSHA != c1 {
		t.Fatalf("head_sha = %q, want %s", ms[0].HeadSHA, c1)
	}
	var list []Media
	owner.do("GET", base+"/media", nil, &list)
	if !list[0].Stale || strings.Join(list[0].StaleFiles, ",") != "b.go" {
		t.Fatalf("media for an older commit should be stale relative to it: %+v", list[0])
	}
	for sha, want := range map[string]int{other: 422, baseSHA: 422, "deadbeefdeadbeef": 422, "not-a-sha": 400} {
		if code := owner.upload(base+"/media", []part{img("x.png", png1), {field: "commit", data: []byte(sha)}}, nil); code != want {
			t.Fatalf("commit %s: %d, want %d", sha, code, want)
		}
	}
	var n int
	srv.DB.QueryRow(`SELECT COUNT(*) FROM media`).Scan(&n)
	if n != 1 {
		t.Fatalf("rejected uploads left %d media rows", n)
	}

	// CI upload by branch, grouped, by a user with read access only.
	var grouped []Media
	q := fmt.Sprintf("/api/repos/r/media?branch=feat&commit=%s", c2)
	if code := reader.upload(q, []part{{field: "group", data: []byte("playwright run 7")}, img("a.png", png1), img("b.png", png2)}, &grouped); code != 201 {
		t.Fatalf("CI upload by branch: %d", code)
	}
	if len(grouped) != 2 || grouped[0].Group != "playwright run 7" || grouped[1].HeadSHA != c2 || grouped[0].Stale {
		t.Fatalf("grouped upload: %+v", grouped)
	}
	if code := reader.upload("/api/repos/r/media?pr=1&group=g2", []part{img("c.png", png1)}, &ms); code != 201 || ms[0].Group != "g2" {
		t.Fatalf("CI upload by GitHub PR number: %d %+v", code, ms)
	}
	for path, want := range map[string]int{
		"/api/repos/r/media?pr=99":          404,
		"/api/repos/r/media?branch=nope":    404,
		"/api/repos/r/media":                400,
		"/api/repos/nope/media?branch=feat": 404,
	} {
		if code := reader.upload(path, []part{img("x.png", png1)}, nil); code != want {
			t.Fatalf("%s: %d, want %d", path, code, want)
		}
	}
	if code := outsider.upload("/api/repos/r/media?branch=feat", []part{img("x.png", png1)}, nil); code != 404 {
		t.Fatalf("outsider CI upload: %d", code)
	}
	if code := outsider.upload(base+"/media", []part{img("x.png", png1)}, nil); code != 404 {
		t.Fatalf("outsider upload: %d", code)
	}

	// A PR opened on github.com is imported when CI first uploads to it.
	run(t, src, "git", "checkout", "-qb", "gh-only", "main")
	os.WriteFile(filepath.Join(src, "d.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "gh")
	ghHead := run(t, src, "git", "rev-parse", "HEAD")
	num := fake.AddPR("gh-only", "main", ghHead, "owner")
	run(t, src, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", num), ghHead)
	if code := reader.upload(fmt.Sprintf("/api/repos/r/media?pr=%d&commit=%s", num, ghHead), []part{img("gh.png", png1)}, &ms); code != 201 {
		t.Fatalf("upload to un-imported GitHub PR: %d", code)
	}
	var imported int64
	srv.DB.QueryRow(`SELECT pr_id FROM media WHERE id=?`, ms[0].ID).Scan(&imported)
	if imported == pr.ID || imported == 0 {
		t.Fatalf("media attached to PR %d", imported)
	}

	// Before/after comparisons, from attached images or from two files.
	var cmp Media
	if code := owner.do("POST", base+"/compare", map[string]any{"before": grouped[0].ID, "after": grouped[1].ID, "title": "Header"}, &cmp); code != 201 {
		t.Fatalf("compare from ids: %d", code)
	}
	if cmp.Kind != "compare" || cmp.BeforeURL == "" || cmp.URL == "" || cmp.HeadSHA != c2 {
		t.Fatalf("compare: %+v", cmp)
	}
	if code, ct, body := reader.get(cmp.BeforeURL); code != 200 || body != string(png1) || ct != "image/png" {
		t.Fatalf("before image: %d %s %q", code, ct, body)
	}
	if code, _, body := reader.get(cmp.URL); code != 200 || body != string(png2) {
		t.Fatalf("after image: %d %q", code, body)
	}
	if code := owner.upload(base+"/compare", []part{{"before", "old.png", "image/png", png1}, {"after", "new.png", "image/png", png2}, {field: "group", data: []byte("visual")}}, &cmp); code != 201 || cmp.Group != "visual" {
		t.Fatalf("compare from files: %d %+v", code, cmp)
	}
	if code := owner.do("POST", base+"/compare", map[string]any{"before": grouped[0].ID, "after": 9999}, nil); code != 400 {
		t.Fatalf("compare with foreign media: %d", code)
	}
	if code := owner.upload(base+"/compare", []part{{"before", "old.png", "image/png", png1}}, nil); code != 400 {
		t.Fatalf("compare with one image: %d", code)
	}
	if code, _, _ := owner.get(fmt.Sprintf("/media/%d/captions.vtt", grouped[0].ID)); code != 404 {
		t.Fatalf("captions for an image: %d", code)
	}

	// Videos are transcribed; captions, search and agent context use the transcript.
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed; skipping transcription")
	}
	video := filepath.Join(tmp, "demo.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3", "-shortest", "-pix_fmt", "yuv420p", video).CombinedOutput(); err != nil {
		t.Fatalf("make video: %v %s", err, out)
	}
	vb, _ := os.ReadFile(video)
	if code := owner.upload(fmt.Sprintf("/api/repos/r/media?branch=feat&commit=%s&title=Login+demo", c2), []part{{"file", "demo.mp4", "video/mp4", vb}}, &ms); code != 201 {
		t.Fatalf("video upload: %d", code)
	}
	vid := ms[0].ID
	deadline := time.Now().Add(60 * time.Second)
	var v Media
	for {
		owner.do("GET", base+"/media", nil, &list)
		for _, m := range list {
			if m.ID == vid {
				v = m
			}
		}
		if v.Status != "processing" && v.Transcript != "processing" || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if v.Status != "ready" || v.Transcript != "ready" || v.CaptionsURL == "" || v.Title != "Login demo" {
		t.Fatalf("video after processing: %+v", v)
	}
	code, ct, vtt := reader.get(v.CaptionsURL)
	if code != 200 || !strings.HasPrefix(ct, "text/vtt") || !strings.Contains(vtt, "00:00:01.200 --> 00:00:02.500\nClicking submit validates the password.") {
		t.Fatalf("captions: %d %s\n%s", code, ct, vtt)
	}
	if code, _, _ := outsider.get(v.CaptionsURL); code != 404 {
		t.Fatalf("outsider captions: %d", code)
	}
	var hits []TranscriptHit
	reader.do("GET", base+"/media/search?q=valid+PASS", nil, &hits)
	if len(hits) != 1 || hits[0].MediaID != vid || hits[0].Start != 1.2 || hits[0].End != 2.5 {
		t.Fatalf("search hits: %+v", hits)
	}
	reader.do("GET", base+"/media/search?q="+url.QueryEscape(`"login" ^(*`), nil, &hits)
	if len(hits) != 1 || !strings.Contains(hits[0].Text, "login") {
		t.Fatalf("FTS syntax in the query should be treated as words: %+v", hits)
	}
	reader.do("GET", fmt.Sprintf("/api/prs/%d/media/search?q=login", imported), nil, &hits)
	if len(hits) != 0 {
		t.Fatalf("search leaked another PR's transcript: %+v", hits)
	}
	if code := outsider.do("GET", base+"/media/search?q=login", nil, nil); code != 404 {
		t.Fatalf("outsider search: %d", code)
	}
	_, _, md := owner.get(base + "/agent-context?format=markdown")
	if !strings.Contains(md, "### Transcript: Login demo\n[0:00] Here is the login flow.\n[0:01] Clicking submit validates the password.\n") {
		t.Fatalf("agent context lacks transcript:\n%s", md)
	}
}

func TestTranscriptBudget(t *testing.T) {
	tmp := t.TempDir()
	_, srv := newAuthServer(t, tmp, ghfake.New(""))
	srv.DB.Exec(`INSERT INTO repos(id, tenant_id, name, source) VALUES(1, 2, 'r', '/x')`)
	srv.DB.Exec(`INSERT INTO prs(id, repo_id, title, base_ref, head_ref) VALUES(1, 1, 't', 'main', 'feat')`)
	srv.DB.Exec(`INSERT INTO media(id, pr_id, kind, title) VALUES(1, 1, 'video', 'long')`)
	var segs []media.Segment
	for i := range 2000 {
		segs = append(segs, media.Segment{Start: float64(i), End: float64(i + 1), Text: strings.Repeat("word ", 10)})
	}
	if err := media.StoreTranscript(t.Context(), srv.DB, 1, segs, "ready", ""); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	srv.writeTranscripts(t.Context(), &b, []Media{{ID: 1, Title: "long", Transcript: "ready"}})
	out := b.String()
	if len(out) > transcriptBudget+200 || !strings.Contains(out, "more lines (GET /api/media/1/transcript)") {
		t.Fatalf("transcript not truncated: %d bytes", len(out))
	}
}
