package api

import (
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

func FuzzParseGitRequest(f *testing.F) {
	for _, seed := range []struct{ method, path, query, ct string }{
		{"GET", "/git/1.git/info/refs", "service=git-upload-pack", ""},
		{"GET", "/git/12/info/refs", "service=git-receive-pack", ""},
		{"POST", "/git/3.git/git-upload-pack", "", "application/x-git-upload-pack-request"},
		{"POST", "/git/3.git/git-receive-pack", "", "application/x-git-receive-pack-request"},
		{"POST", "/git/3.git/git-receive-pack", "", "application/x-git-upload-pack-request"},
		{"GET", "/git/0.git/info/refs", "service=git-upload-pack", ""},
		{"GET", "/git/-1.git/info/refs", "service=git-upload-pack", ""},
		{"GET", "/git/9223372036854775808.git/info/refs", "service=git-upload-pack", ""},
		{"GET", "/git/1.git/info/refs", "service=git-upload-archive", ""},
		{"POST", "/git/1.git/info/refs", "service=git-receive-pack", ""},
		{"GET", "/git/1.git/HEAD", "", ""},
		{"GET", "/git/+1.git/info/refs", "service=git-upload-pack", ""},
		{"GET", "/git/1.git.git/info/refs", "service=git-upload-pack", ""},
		{"GET", "/public/1.git/info/refs", "service=git-upload-pack", ""},
		{"POST", "/git/1/git-receive-pack/extra", "", "application/x-git-receive-pack-request"},
	} {
		f.Add(seed.method, seed.path, seed.query, seed.ct)
	}
	f.Fuzz(func(t *testing.T, method, p, query, ct string) {
		r := &http.Request{Method: method, URL: &url.URL{Path: p, RawQuery: query}, Header: http.Header{}}
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		req, err := parseGitRequest(r, "/git/")
		if err != nil {
			var he *httpError
			if !errors.As(err, &he) || (he.code != 404 && he.code != 415) {
				t.Fatalf("parseGitRequest(%q %q?%q) failed with %v; want a 404 or 415", method, p, query, err)
			}
			return
		}
		rest, ok := strings.CutPrefix(p, "/git/")
		if !ok {
			t.Fatalf("accepted %q without the /git/ prefix", p)
		}
		seg, action, _ := strings.Cut(rest, "/")
		if req.action != action {
			t.Fatalf("action %q from %q; want %q", req.action, p, action)
		}
		digits := strings.TrimPrefix(strings.TrimSuffix(seg, ".git"), "+")
		if req.repoID <= 0 || digits == "" || strings.Trim(digits, "0123456789") != "" || strings.TrimLeft(digits, "0") != strconv.FormatInt(req.repoID, 10) {
			t.Fatalf("repository %d from segment %q", req.repoID, seg)
		}
		switch {
		case action == "info/refs" && method == http.MethodGet:
			if req.service != "git-upload-pack" && req.service != "git-receive-pack" {
				t.Fatalf("advertised an unknown service %q", req.service)
			}
		case action == "git-upload-pack" || action == "git-receive-pack":
			if method != http.MethodPost || req.service != action || r.Header.Get("Content-Type") != "application/x-"+action+"-request" {
				t.Fatalf("accepted %s %s with service %q and content type %q", method, action, req.service, r.Header.Get("Content-Type"))
			}
		default:
			t.Fatalf("accepted %s %q", method, action)
		}
		if req.pushes() != (req.service == "git-receive-pack") {
			t.Fatalf("service %q pushes=%v", req.service, req.pushes())
		}
	})
}

func FuzzGitCredential(f *testing.F) {
	basic := func(user, pass string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	for _, seed := range []string{
		"", "Bearer abc", "bearer abc", "BEARER  abc  ", "Bearer", "Bearer ", "Bearerx abc",
		basic("unbottle", "tok"), basic("", ""), "Basic !!!", "Basic " + base64.StdEncoding.EncodeToString([]byte("nocolon")),
		"Token abc", "Bearer\tabc", "\x00Bearer abc",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, h string) {
		r := &http.Request{Header: http.Header{}}
		if h != "" {
			r.Header["Authorization"] = []string{h}
		}
		got := gitCredential(r)
		if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
			if want := strings.TrimSpace(h[7:]); got != want {
				t.Fatalf("gitCredential(%q) = %q; want the bearer token %q", h, got, want)
			}
			return
		}
		_, pass, ok := r.BasicAuth()
		if !ok {
			pass = ""
		}
		if got != pass {
			t.Fatalf("gitCredential(%q) = %q; want the basic password %q", h, got, pass)
		}
		if h == "" && got != "" {
			t.Fatalf("a missing header produced the credential %q", got)
		}
	})
}

func gzipped(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(b)
	zw.Close()
	return buf.Bytes()
}

func FuzzGitRequestBody(f *testing.F) {
	f.Add([]byte("0000"), false, false, uint16(4))
	f.Add([]byte("0000"), true, true, uint16(4))
	f.Add([]byte("00000"), true, true, uint16(4))
	f.Add(bytes.Repeat([]byte{'a'}, 4096), true, true, uint16(100))
	f.Add([]byte("not gzip"), true, false, uint16(64))
	f.Add(gzipped([]byte("hello"))[:10], true, false, uint16(64))
	f.Add([]byte{}, false, false, uint16(0))
	f.Add([]byte{}, true, true, uint16(0))
	f.Fuzz(func(t *testing.T, data []byte, encoded, compress bool, limit16 uint16) {
		limit := int64(limit16)
		raw := data
		if encoded && compress {
			raw = gzipped(data)
		}
		r := httptest.NewRequest("POST", "/git/1.git/git-upload-pack", iotest.OneByteReader(bytes.NewReader(raw)))
		if encoded {
			r.Header.Set("Content-Encoding", "gzip")
		}
		w := httptest.NewRecorder()
		body, closeBody, err := gitRequestBody(w, r, limit)
		if err != nil {
			var he *httpError
			if !encoded || !errors.As(err, &he) || he.code != 400 {
				t.Fatalf("gitRequestBody failed with %v (gzip %v)", err, encoded)
			}
			return
		}
		defer closeBody()
		got, err := io.ReadAll(body)
		if int64(len(got)) > limit {
			t.Fatalf("read %d bytes past the %d-byte limit", len(got), limit)
		}
		var mbe *http.MaxBytesError
		tooLarge := errors.As(err, &mbe)
		if tooLarge && mbe.Limit != limit {
			t.Fatalf("MaxBytesError limit %d; want %d", mbe.Limit, limit)
		}
		if !encoded {
			if want := int64(len(data)) > limit; tooLarge != want {
				t.Fatalf("plain body of %d bytes under limit %d: too large %v; want %v", len(data), limit, tooLarge, want)
			}
			if !tooLarge && (err != nil || !bytes.Equal(got, data)) {
				t.Fatalf("plain body read %q, %v; want %q", got, err, data)
			}
			return
		}
		if compress && int64(len(raw)) <= limit {
			if want := int64(len(data)) > limit; tooLarge != want {
				t.Fatalf("gzip body inflating to %d bytes under limit %d: too large %v; want %v", len(data), limit, tooLarge, want)
			}
			if !tooLarge && (err != nil || !bytes.Equal(got, data)) {
				t.Fatalf("gzip body read %q, %v; want %q", got, err, data)
			}
		}
	})
}

func FuzzMaxBytesReader(f *testing.F) {
	f.Add([]byte("abcdef"), uint16(3), uint8(1))
	f.Add([]byte("abc"), uint16(3), uint8(2))
	f.Add([]byte(""), uint16(0), uint8(0))
	f.Add(bytes.Repeat([]byte{'x'}, 1000), uint16(999), uint8(7))
	f.Fuzz(func(t *testing.T, data []byte, limit16 uint16, chunk uint8) {
		limit := int64(limit16)
		mr := &maxBytesReader{r: bytes.NewReader(data), limit: limit}
		buf := make([]byte, int(chunk)+1)
		var total int64
		var err error
		for i := 0; i < len(data)+3; i++ {
			var n int
			n, err = mr.Read(buf)
			if n < 0 || n > len(buf) {
				t.Fatalf("Read returned %d for a %d-byte buffer", n, len(buf))
			}
			total += int64(n)
			if err != nil {
				break
			}
		}
		if total > limit {
			t.Fatalf("delivered %d bytes past the %d-byte limit", total, limit)
		}
		var mbe *http.MaxBytesError
		over := int64(len(data)) > limit
		if over != errors.As(err, &mbe) {
			t.Fatalf("%d bytes under limit %d ended with %v", len(data), limit, err)
		}
		if !over && (err != io.EOF || total != int64(len(data))) {
			t.Fatalf("%d bytes under limit %d: read %d, ended with %v", len(data), limit, total, err)
		}
		if over {
			if n, again := mr.Read(buf); n != 0 || !errors.As(again, &mbe) {
				t.Fatalf("a reader past its limit read %d more bytes (%v)", n, again)
			}
		}
	})
}

func FuzzFilterGitHubRepositories(f *testing.F) {
	f.Add("acme/api\nacme/web\nother/api-docs\napi/tool", "api")
	f.Add("Acme/API\nacme/api", "API")
	f.Add("noslash\n/leading\ntrailing/\na/b/c", "")
	f.Add("İstanbul/kır\nacme/K", "k")
	f.Add("x/\xff\xfe\nx/y", "\xff")
	f.Add("dup/name\ndup/name\ndup/name", "dup")
	f.Fuzz(func(t *testing.T, names, query string) {
		var repos []gh.AccessibleRepository
		for i, n := range strings.Split(names, "\n") {
			repos = append(repos, gh.AccessibleRepository{ID: int64(i + 1), FullName: n})
		}
		got := filterGitHubRepositories(repos, query)
		needle := strings.ToLower(query)
		want := 0
		for _, r := range repos {
			if strings.Contains(strings.ToLower(r.FullName), needle) {
				want++
			}
		}
		if len(got) != want {
			t.Fatalf("returned %d repositories; %d of %d match %q", len(got), want, len(repos), query)
		}
		seen := map[int64]bool{}
		prevRank, prevID := -1, int64(0)
		for _, r := range got {
			if r.ID < 1 || r.ID > int64(len(repos)) || repos[r.ID-1] != r {
				t.Fatalf("returned %+v, which isn't one of the input repositories", r)
			}
			if seen[r.ID] {
				t.Fatalf("returned %+v twice", r)
			}
			seen[r.ID] = true
			if !strings.Contains(strings.ToLower(r.FullName), needle) {
				t.Fatalf("returned %q, which doesn't contain %q", r.FullName, query)
			}
			rank := githubCatalogRank(r.FullName, needle)
			if rank < 0 || rank > 3 {
				t.Fatalf("rank %d for %q", rank, r.FullName)
			}
			if rank < prevRank {
				t.Fatalf("rank %d of %q follows rank %d", rank, r.FullName, prevRank)
			}
			if rank == prevRank && r.ID < prevID {
				t.Fatalf("equally ranked %q moved ahead of an earlier input", r.FullName)
			}
			prevRank, prevID = rank, r.ID
		}
	})
}

func FuzzGitHubCatalogRank(f *testing.F) {
	f.Add("acme/api", "api")
	f.Add("acme/api", "acme/api")
	f.Add("acme/apiary", "api")
	f.Add("api/tool", "api")
	f.Add("ACME/Api", "acme/a")
	f.Add("", "")
	f.Fuzz(func(t *testing.T, fullName, query string) {
		needle := strings.ToLower(query)
		rank := githubCatalogRank(fullName, needle)
		full := strings.ToLower(fullName)
		repo := full
		if _, name, ok := strings.Cut(full, "/"); ok {
			repo = name
		}
		var want int
		switch {
		case repo == needle || full == needle:
			want = 0
		case strings.HasPrefix(repo, needle):
			want = 1
		case strings.HasPrefix(full, needle):
			want = 2
		default:
			want = 3
		}
		if rank != want {
			t.Fatalf("githubCatalogRank(%q, %q) = %d; want %d", fullName, needle, rank, want)
		}
		if rank < 3 && !strings.Contains(full, needle) {
			t.Fatalf("%q ranks %d for %q without containing it", fullName, rank, needle)
		}
	})
}

func githubSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func FuzzGitHubWebhookSignature(f *testing.F) {
	f.Add("whsecret", []byte(`{"action":"opened"}`), "", false)
	f.Add("whsecret", []byte(`{}`), "sha256=", false)
	f.Add("whsecret", []byte(`{}`), githubSignature("whsecret", []byte(`{}`)), false)
	f.Add("whsecret", []byte(`{}`), strings.ToUpper(githubSignature("whsecret", []byte(`{}`))), false)
	f.Add("", []byte(""), githubSignature("", nil), true)
	f.Add("s", []byte("x"), "sha1=00", true)
	f.Fuzz(func(t *testing.T, secret string, body []byte, header string, useValid bool) {
		valid := githubSignature(secret, body)
		if useValid {
			header = valid
		}
		got := validGitHubSignature(secret, body, header)
		if got != (header == valid) {
			t.Fatalf("validGitHubSignature(%q, %q, %q) = %v; the valid signature is %q", secret, body, header, got, valid)
		}
		if !validGitHubSignature(secret, body, valid) {
			t.Fatal("the correct signature was refused")
		}
		if len(body) > 0 {
			tampered := append([]byte{}, body...)
			tampered[0] ^= 1
			if validGitHubSignature(secret, tampered, valid) {
				t.Fatal("a signature verified a different body")
			}
		}
		if validGitHubSignature(secret+"x", body, valid) {
			t.Fatal("a signature verified under a different secret")
		}
	})
}

func FuzzParseGitHubWebhook(f *testing.F) {
	for _, seed := range []string{
		`{"action":"opened","repository":{"id":7,"name":"api","owner":{"login":"acme"}},"pull_request":{"number":3}}`,
		`{"issue":{"number":4,"pull_request":{}}}`,
		`{"issue":{"number":5}}`,
		`{"pull_request":null,"issue":{"number":6,"pull_request":null}}`,
		`{"repository":{"id":"7"}}`,
		`{"pull_request":{"number":1e40}}`,
		`[]`, `null`, ``, `{`, `{"action":"\ud800"}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		ev, err := parseGitHubWebhook(body)
		if err != nil {
			var he *httpError
			if !errors.As(err, &he) || he.code != 400 {
				t.Fatalf("parseGitHubWebhook(%q) failed with %v; want a 400", body, err)
			}
			if ev != (githubWebhookEvent{}) {
				t.Fatalf("a refused payload produced %+v", ev)
			}
			return
		}
		n := ev.prNumber()
		switch {
		case ev.PullRequest != nil:
			if n != ev.PullRequest.Number {
				t.Fatalf("PR number %d; the pull_request says %d", n, ev.PullRequest.Number)
			}
		case ev.Issue != nil && ev.Issue.PullRequest != nil:
			if n != ev.Issue.Number {
				t.Fatalf("PR number %d; the issue says %d", n, ev.Issue.Number)
			}
		default:
			if n != 0 {
				t.Fatalf("PR number %d from a payload with no PR", n)
			}
		}
	})
}

func FuzzMediaTypes(f *testing.F) {
	for _, seed := range []struct {
		ct, name string
		head     []byte
	}{
		{"image/png", "a.png", []byte("\x89PNG\r\n\x1a\n")},
		{"IMAGE/PNG; charset=binary", "a.png", []byte("<html>")},
		{"image/svg+xml", "a.svg", []byte(`<?xml version="1.0"?><svg/>`)},
		{"", "clip.mp4", []byte("\x00\x00\x00\x18ftypmp42")},
		{"application/octet-stream", "page.HTML", []byte("<!doctype html>")},
		{"text/html", "x", nil},
		{"text/javascript", "x.js", []byte("alert(1)")},
		{";;;", "../../etc/passwd", nil},
		{" video/webm ", "a.webm", []byte("\x1aE\xdf\xa3")},
		{"image/png;=", "\xff\xfe.png", nil},
	} {
		f.Add(seed.ct, seed.name, seed.head)
	}
	kinds := map[string]bool{"": true, "image": true, "video": true, "html": true}
	f.Fuzz(func(t *testing.T, ct, name string, head []byte) {
		c := canonicalType(ct)
		if c != "" {
			if c != strings.ToLower(c) || strings.ContainsAny(c, "; \t") {
				t.Fatalf("canonicalType(%q) = %q; want a bare lower-case type", ct, c)
			}
			if again := canonicalType(c); again != c {
				t.Fatalf("canonicalType is not idempotent: %q then %q", c, again)
			}
		}
		kind := kindFor(ct, name)
		if !kinds[kind] {
			t.Fatalf("kindFor(%q, %q) = %q", ct, name, kind)
		}
		if kind != "" && c != "" && c != "application/octet-stream" && inlineTypes[c] != kind {
			t.Fatalf("kindFor(%q, %q) = %q; the declared type %q is %q", ct, name, kind, c, inlineTypes[c])
		}
		if c != "" && c != "application/octet-stream" && inlineTypes[c] == "" && kind != "" {
			t.Fatalf("declared type %q fell back to the extension of %q", c, name)
		}
		if len(head) > 512 {
			head = head[:512]
		}
		if sniffAgrees("", c, head) {
			t.Fatal("an upload without a kind passed the content sniff")
		}
		got := canonicalType(http.DetectContentType(head))
		if kind == "image" && c != "image/svg+xml" && sniffAgrees(kind, c, head) && !strings.HasPrefix(got, "image/") {
			t.Fatalf("contents sniffed as %q passed as an image", got)
		}
		if kind == "video" && sniffAgrees(kind, c, head) && !strings.HasPrefix(got, "video/") && got != "application/octet-stream" {
			t.Fatalf("contents sniffed as %q passed as a video", got)
		}
	})
}

func FuzzSafeName(f *testing.F) {
	for _, seed := range []string{"a.png", "../../x", "", "..", "/", "a/b\\c", "名前.png", "\xff\xfe", "a\x00b", "CON", ".hidden"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		base := path.Base(name)
		got := safeName(base)
		for _, r := range got {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
				t.Fatalf("safeName(%q) = %q keeps %q", base, got, r)
			}
		}
		if utf8.RuneCountInString(got) != utf8.RuneCountInString(base) {
			t.Fatalf("safeName(%q) = %q changed the length", base, got)
		}
		key := "prs/1/1-" + got
		if strings.Count(key, "/") != 2 || path.Dir(key) != "prs/1" {
			t.Fatalf("object key %q for upload name %q escapes its prefix", key, name)
		}
	})
}

func FuzzDiagramFiles(f *testing.F) {
	for _, seed := range []string{
		`{"steps":[{"filePath":"a.go"},{"filePath":""},{"filePath":"b/c.go"}]}`,
		`{"steps":null}`, `{"steps":[null]}`, `{"steps":{}}`, `[]`, `"x"`, `{`, ``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		for _, p := range diagramFiles(raw) {
			if p == "" {
				t.Fatalf("diagramFiles(%q) returned an empty path", raw)
			}
		}
	})
}
