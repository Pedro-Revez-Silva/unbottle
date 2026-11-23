package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// Repository browsing (API-CONTRACT "Repository detail" to "History"). Every read pins
// one immutable revision of the repository named in the URL, in the caller's tenant,
// after the caller's read permission was checked. Revisions are commits reachable from a
// ref of that repository; paths are walked through Git trees, never the filesystem.

// RevisionID is the backend-qualified identity of a revision. Git is the only backend.
type RevisionID struct {
	Backend string `json:"backend"`
	ID      string `json:"id"`
}

func gitRevision(sha string) *RevisionID {
	if sha == "" {
		return nil
	}
	return &RevisionID{Backend: "git", ID: sha}
}

const (
	browseTimeout   = 30 * time.Second
	maxTreeEntries  = 5000
	maxBlobText     = 1 << 20
	maxRawBytes     = 20 << 20
	maxRefsListed   = 1000
	maxHistoryLimit = 100
	maxPathBytes    = 4096
)

// withReason gives an error from a repository route a machine-readable reason.
func withReason(err error) error {
	var he *httpError
	if err == nil || !errors.As(err, &he) || he.reason != "" {
		return err
	}
	reason := map[int]string{400: "invalid_input", 401: "signed_out", 403: "forbidden", 404: "not_found", 409: "conflict",
		413: "too_large", 422: "invalid_input", 502: "unavailable", 503: "unavailable"}[he.code]
	if he.code == 404 && strings.HasPrefix(he.msg, "repo") {
		reason = "repo_not_found"
	}
	if reason == "" {
		return err
	}
	return &httpError{code: he.code, msg: he.msg, reason: reason, extra: he.extra}
}

// resolved is a pinned revision: the commit and, when it was named, the ref.
type resolved struct {
	SHA  string
	Ref  string // "" when the revision was given as a SHA
	Kind string // branch | tag | commit
}

func (v resolved) ref() any {
	if v.Ref == "" {
		return nil
	}
	return v.Ref
}

// reachCache remembers commits known reachable in a repository (keyed by tenant and
// repository ID), so pinned reads don't repeat the reachability walk.
type reachCache struct {
	mu sync.Mutex
	m  map[string]bool
}

func (c *reachCache) known(k string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[k]
}

func (c *reachCache) add(k string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) > 20000 {
		c.m = map[string]bool{}
	}
	c.m[k] = true
}

// validRefName reports whether a branch or tag short name is safe and well-formed: no
// revision syntax, no option-like or hidden components, and Git's ref-format rules.
func validRefName(ctx context.Context, prefix, name string) bool {
	if name == "" || len(name) > 255 || name == "HEAD" || strings.HasPrefix(name, "refs/") || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
		strings.ContainsAny(name, " ~^:?*[\\\x7f") || strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.Contains(name, "//") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if r < 0x20 {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return gitx.CheckRefFormat(ctx, prefix+name)
}

// resolveRevision pins the revision query parameter (see API-CONTRACT "revision").
func (s *Server) resolveRevision(ctx context.Context, repo Repo, m *gitx.Mirror, rev string) (resolved, error) {
	switch {
	case rev == "":
		def := s.defaultBranch(ctx, repo, m)
		sha, err := m.Peel(ctx, "refs/heads/"+def)
		if err != nil {
			if refs, _ := m.Refs(ctx, "refs/heads/", 1); len(refs) == 0 {
				return resolved{}, errReason(404, "empty_repository", nil, "%s has no branches yet", repo.Name)
			}
			return resolved{}, errReason(404, "revision_not_found", nil, "the default branch %q doesn't exist", def)
		}
		return resolved{SHA: sha, Ref: "refs/heads/" + def, Kind: "branch"}, nil
	case gitx.IsSHA(rev):
		key := repoCacheKey(repo) + "@" + rev
		published := s.isPublishedStore(m)
		if published || !s.reach.known(key) {
			if !m.CommitReachable(ctx, rev) {
				return resolved{}, errReason(404, "revision_not_found", nil, "revision %s isn't in %s", rev, repo.Name)
			}
			if !published {
				s.reach.add(key)
			}
		}
		return resolved{SHA: rev, Kind: "commit"}, nil
	}
	var cands []resolved
	switch {
	case strings.HasPrefix(rev, "refs/heads/"):
		cands = []resolved{{Ref: rev, Kind: "branch"}}
	case strings.HasPrefix(rev, "refs/tags/"):
		cands = []resolved{{Ref: rev, Kind: "tag"}}
	case strings.HasPrefix(rev, "refs/"):
		return resolved{}, errReason(400, "invalid_revision", nil, "only branches (refs/heads/) and tags (refs/tags/) can be named")
	default:
		cands = []resolved{{Ref: "refs/heads/" + rev, Kind: "branch"}, {Ref: "refs/tags/" + rev, Kind: "tag"}}
	}
	for i, c := range cands {
		short := strings.TrimPrefix(strings.TrimPrefix(c.Ref, "refs/heads/"), "refs/tags/")
		prefix := strings.TrimSuffix(c.Ref, short)
		if !validRefName(ctx, prefix, short) {
			if i == 0 {
				return resolved{}, errReason(400, "invalid_revision", nil, "invalid revision %q: give a branch, tag or full commit SHA", rev)
			}
			continue
		}
		if sha, err := m.Peel(ctx, c.Ref); err == nil {
			c.SHA = sha
			return c, nil
		}
	}
	return resolved{}, errReason(404, "revision_not_found", nil, "no branch or tag %q in %s", rev, repo.Name)
}

// cleanPath validates a repository-relative path (see API-CONTRACT "path").
func cleanPath(p string) (string, error) {
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return "", nil
	}
	bad := func() (string, error) {
		return "", errReason(400, "invalid_path", nil, "invalid path: use a repository-relative path like src/main.go")
	}
	if len(p) > maxPathBytes || strings.HasPrefix(p, "/") || !utf8.ValidString(p) {
		return bad()
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return bad()
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return bad()
		}
	}
	return p, nil
}

// defaultBranch is the branch a repository opens on. Native repositories use their HEAD;
// for GitHub mirrors (whose HEAD Unbottle doesn't track) it is a best guess.
func (s *Server) defaultBranch(ctx context.Context, repo Repo, m *gitx.Mirror) string {
	target := strings.TrimPrefix(m.HEADTarget(ctx), "refs/heads/")
	if repo.Native && target != "" {
		if _, err := m.Peel(ctx, "refs/heads/"+target); err == nil {
			return target
		}
	}
	refs, _ := m.Refs(ctx, "refs/heads/", 0)
	if len(refs) == 0 {
		if repo.Native && target != "" {
			return target
		}
		return "main"
	}
	has := map[string]bool{}
	for _, r := range refs {
		has[strings.TrimPrefix(r.Name, "refs/heads/")] = true
	}
	for _, c := range []string{"main", "master"} {
		if has[c] {
			return c
		}
	}
	return strings.TrimPrefix(refs[0].Name, "refs/heads/")
}

// browseRepo loads the URL's repository for a reader, with its mirror.
func (s *Server) browseRepo(r *http.Request) (Repo, repoView, perm, *gitx.Mirror, error) {
	repo, view, p, err := s.viewedRepo(r)
	if err != nil {
		return repo, view, p, nil, err
	}
	m, err := s.storeFor(r.Context(), repo, view)
	return repo, view, p, m, err
}

type browsed struct {
	repo Repo
	view repoView
	perm perm
	m    *gitx.Mirror
	base string
}

type browseFunc func(ctx context.Context, w http.ResponseWriter, r *http.Request, b browsed) error

func (s *Server) memberBrowse(fn browseFunc) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		repo, view, p, m, err := s.browseRepo(r)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(r.Context(), browseTimeout)
		defer cancel()
		return fn(ctx, w, r, browsed{repo: repo, view: view, perm: p, m: m, base: "/api/repos/" + url.PathEscape(repo.Name)})
	}
}

func (s *Server) cloneURL(repo Repo) string { return s.gitAddress(repo, "/git/") }

func (s *Server) publicCloneURL(repo Repo) string { return s.gitAddress(repo, publicGitPrefix) }

func (s *Server) gitAddress(repo Repo, prefix string) string {
	if !repo.Native || s.GitHTTPDisabled || s.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.PublicURL, "/") + prefix + strconv.FormatInt(repo.ID, 10) + ".git"
}

func (s *Server) githubWebURL(repo Repo) string {
	if repo.GitHubOwner == "" || repo.GitHubRepo == "" {
		return ""
	}
	base := "https://github.com"
	if s.Auth != nil && s.Auth.OAuth != nil && s.Auth.OAuth.WebURL != "" {
		base = strings.TrimRight(s.Auth.OAuth.WebURL, "/")
	}
	return base + "/" + url.PathEscape(repo.GitHubOwner) + "/" + url.PathEscape(repo.GitHubRepo)
}

type repoDetail struct {
	Repo
	View          repoView     `json:"view"`
	InEffect      string       `json:"visibilityInEffect"`
	Backend       string       `json:"backend"`
	DefaultBranch string       `json:"defaultBranch"`
	Head          *RevisionID  `json:"head"`
	Empty         bool         `json:"empty"`
	ReadOnly      bool         `json:"readOnly"`
	Permission    string       `json:"permission"`
	CanWrite      bool         `json:"canWrite"`
	CanAdmin      bool         `json:"canAdmin"`
	GitHubURL     string       `json:"githubUrl,omitempty"`
	Clone         cloneInfo    `json:"clone"`
	Protections   []protection `json:"protections"`
}

type cloneInfo struct {
	HTTP       *string `json:"http"`
	Enabled    bool    `json:"enabled"`
	PublicHTTP *string `json:"publicHttp,omitempty"`
}

func (s *Server) repoDetailFor(ctx context.Context, repo Repo, p perm, m *gitx.Mirror) (repoDetail, error) {
	d := repoDetail{Repo: repo, View: viewFull, InEffect: s.visibilityInEffect(repo), Backend: "git", ReadOnly: !repo.Native, Permission: p.String(),
		CanWrite: p >= permWrite, CanAdmin: p >= permAdmin, GitHubURL: s.githubWebURL(repo)}
	d.DefaultBranch = s.defaultBranch(ctx, repo, m)
	if sha, err := m.Peel(ctx, "refs/heads/"+d.DefaultBranch); err == nil {
		d.Head = gitRevision(sha)
	}
	d.Empty = d.Head == nil
	if u := s.cloneURL(repo); u != "" {
		d.Clone = cloneInfo{HTTP: &u, Enabled: true}
	}
	if u := s.publicCloneURL(repo); u != "" && d.InEffect == visibilityPublic {
		d.Clone.PublicHTTP = &u
	}
	var err error
	d.Protections, err = s.protections(ctx, repo)
	return d, err
}

func (s *Server) getRepo(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	if rb.view == viewPublished {
		return ok(w, s.publishedDetailFor(ctx, rb.repo, rb.m))
	}
	repo, p, m := rb.repo, rb.perm, rb.m
	d, err := s.repoDetailFor(ctx, repo, p, m)
	if err != nil {
		return err
	}
	return ok(w, d)
}

type branchInfo struct {
	Name         string             `json:"name"`
	Ref          string             `json:"ref"`
	Revision     *RevisionID        `json:"revision"`
	Default      bool               `json:"default"`
	Protected    bool               `json:"protected"`
	ProtectionID *int64             `json:"protectionId"`
	Published    bool               `json:"published"`
	Publication  *branchPublication `json:"publication"`
	UpdatedAt    string             `json:"updatedAt"`
}

type tagInfo struct {
	Name     string      `json:"name"`
	Ref      string      `json:"ref"`
	Revision *RevisionID `json:"revision"`
	Object   string      `json:"object"`
}

func (s *Server) getRefs(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	repo, m := rb.repo, rb.m
	if rb.view == viewPublished {
		out, err := s.publishedRefs(ctx, repo, m)
		if err != nil {
			return err
		}
		return ok(w, out)
	}
	rules, err := s.protections(ctx, repo)
	if err != nil {
		return err
	}
	pubs, err := s.currentPublications(ctx, repo.ID)
	if err != nil {
		return err
	}
	published := pubs.byName()
	def := s.defaultBranch(ctx, repo, m)
	heads, err := m.Refs(ctx, "refs/heads/", maxRefsListed+1)
	if err != nil {
		return err
	}
	tags, err := m.Refs(ctx, "refs/tags/", maxRefsListed+1)
	if err != nil {
		return err
	}
	out := map[string]any{"defaultBranch": def, "head": nil, "branches": []branchInfo{}, "tags": []tagInfo{},
		"truncated": len(heads) > maxRefsListed || len(tags) > maxRefsListed}
	branches := []branchInfo{}
	for i, h := range heads {
		if i == maxRefsListed {
			break
		}
		name := strings.TrimPrefix(h.Name, "refs/heads/")
		b := branchInfo{Name: name, Ref: h.Name, Revision: gitRevision(h.Commit), Default: name == def, UpdatedAt: h.Date}
		if p, ok := published[name]; ok {
			d := describePublication(p, h.Object)
			b.Published, b.Publication = true, &d
			delete(published, name)
		}
		if rule := matchProtection(rules, name); rule != nil {
			b.Protected, b.ProtectionID = true, &rule.ID
		}
		if b.Default {
			out["head"] = b.Revision
		}
		branches = append(branches, b)
	}
	ts := []tagInfo{}
	for i, t := range tags {
		if i == maxRefsListed {
			break
		}
		ts = append(ts, tagInfo{Name: strings.TrimPrefix(t.Name, "refs/tags/"), Ref: t.Name, Revision: gitRevision(t.Commit), Object: t.Object})
	}
	out["branches"], out["tags"] = branches, ts
	unbranched := []unbranchedPublication{}
	for _, p := range pubs.rows {
		if _, listed := published[p.Name]; !listed {
			continue
		}
		if tip, err := m.RefValue(ctx, "refs/heads/"+p.Name); err != nil || tip == gitx.NullOID {
			unbranched = append(unbranched, unbranchedPublication{Name: p.Name, Ref: "refs/heads/" + p.Name, Publication: describePublication(p, "")})
		}
	}
	out["publishedWithoutBranch"] = unbranched
	return ok(w, out)
}

func (s *Server) resolveRev(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	repo, m := rb.repo, rb.m
	v, err := s.resolveRevision(ctx, repo, m, r.URL.Query().Get("revision"))
	if err != nil {
		return err
	}
	return ok(w, map[string]any{"revision": gitRevision(v.SHA), "ref": v.ref(), "kind": v.Kind})
}

// pinnedEntry resolves the revision and path of a content request; root is true for the
// repository's root directory (empty path).
func (s *Server) pinnedEntry(ctx context.Context, r *http.Request, repo Repo, m *gitx.Mirror) (resolved, string, gitx.TreeEntry, error) {
	q := r.URL.Query()
	if len(q["revision"]) > 1 || len(q["path"]) > 1 {
		return resolved{}, "", gitx.TreeEntry{}, errReason(400, "invalid_input", nil, "give revision and path at most once")
	}
	p, err := cleanPath(q.Get("path"))
	if err != nil {
		return resolved{}, "", gitx.TreeEntry{}, err
	}
	v, err := s.resolveRevision(ctx, repo, m, q.Get("revision"))
	if err != nil {
		return v, p, gitx.TreeEntry{}, err
	}
	if p == "" {
		return v, p, gitx.TreeEntry{Type: "tree", OID: v.SHA, Mode: "040000", Size: -1}, nil
	}
	e, err := m.Entry(ctx, v.SHA, p)
	if errors.Is(err, gitx.ErrNotFound) {
		return v, p, e, errReason(404, "path_not_found", nil, "%s doesn't exist at %.12s", p, v.SHA)
	}
	return v, p, e, err
}

type treeEntryOut struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	Mode string `json:"mode"`
	OID  string `json:"oid"`
	Size *int64 `json:"size,omitempty"`
}

func entryType(e gitx.TreeEntry) string {
	switch {
	case e.Type == "tree":
		return "tree"
	case e.Type == "commit":
		return "submodule"
	case e.Mode == "120000":
		return "symlink"
	}
	return "blob"
}

func (s *Server) getTree(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	repo, m := rb.repo, rb.m
	v, p, e, err := s.pinnedEntry(ctx, r, repo, m)
	if err != nil {
		return err
	}
	if e.Type != "tree" {
		return errReason(409, "not_a_tree", nil, "%s is not a directory", p)
	}
	entries, err := m.ListTree(ctx, e.OID)
	if err != nil {
		return err
	}
	out := make([]treeEntryOut, 0, len(entries))
	for _, x := range entries {
		o := treeEntryOut{Name: x.Path, Path: path.Join(p, x.Path), Type: entryType(x), Mode: x.Mode, OID: x.OID}
		if x.Size >= 0 {
			size := x.Size
			o.Size = &size
		}
		out = append(out, o)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Type == "tree") != (out[j].Type == "tree") {
			return out[i].Type == "tree"
		}
		return out[i].Name < out[j].Name
	})
	truncated := len(out) > maxTreeEntries
	if truncated {
		out = out[:maxTreeEntries]
	}
	return ok(w, map[string]any{"revision": gitRevision(v.SHA), "ref": v.ref(), "path": p, "entries": out, "truncated": truncated})
}

// isText: valid UTF-8 without NUL bytes in the first 8 KiB.
func isText(b []byte) bool {
	head := b
	if len(head) > 8<<10 {
		head = head[:8<<10]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	// A cut at the limit may split a character.
	for i := 0; i < 4 && len(b) > 0 && !utf8.Valid(b); i++ {
		b = b[:len(b)-1]
	}
	return utf8.Valid(b)
}

func validUTF8Prefix(b []byte) []byte {
	for i := 0; i < 4 && len(b) > 0 && !utf8.Valid(b); i++ {
		b = b[:len(b)-1]
	}
	return b
}

func (s *Server) getBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	repo, m := rb.repo, rb.m
	v, p, e, err := s.pinnedEntry(ctx, r, repo, m)
	if err != nil {
		return err
	}
	if e.Type == "tree" {
		return errReason(409, "not_a_blob", nil, "%s is a directory", p)
	}
	out := map[string]any{"revision": gitRevision(v.SHA), "ref": v.ref(), "path": p, "name": path.Base(p), "oid": e.OID,
		"mode": e.Mode, "size": e.Size, "kind": entryType(e), "truncated": false,
		"rawUrl": rb.base + "/raw?revision=" + v.SHA + "&path=" + url.QueryEscape(p)}
	switch entryType(e) {
	case "submodule":
		out["kind"], out["size"] = "submodule", nil
		delete(out, "rawUrl")
		return ok(w, out)
	case "symlink":
		var b bytes.Buffer
		if _, err := m.Blob(ctx, e.OID, 4096, &b); err != nil {
			return err
		}
		out["target"] = string(validUTF8Prefix(b.Bytes()))
		return ok(w, out)
	}
	var b bytes.Buffer
	more, err := m.Blob(ctx, e.OID, maxBlobText, &b)
	if err != nil {
		return err
	}
	if !isText(b.Bytes()) {
		out["kind"] = "binary"
		return ok(w, out)
	}
	out["kind"], out["text"], out["truncated"] = "text", string(validUTF8Prefix(b.Bytes())), more
	return ok(w, out)
}

// imageType recognises raster images that browsers can't execute.
func imageType(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && bytes.HasPrefix(b, []byte("RIFF")) && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// getRaw serves a blob's bytes as a download (or, for raster images with inline=1, as an
// image). Nothing from a repository is ever served as an active document.
func (s *Server) getRaw(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	repo, m := rb.repo, rb.m
	_, p, e, err := s.pinnedEntry(ctx, r, repo, m)
	if err != nil {
		return err
	}
	if e.Type != "blob" {
		return errReason(409, "not_a_blob", nil, "%s is not a file", p)
	}
	if e.Size > maxRawBytes {
		return errReason(413, "too_large", map[string]any{"limit": maxRawBytes}, "%s is larger than %d MiB", p, maxRawBytes>>20)
	}
	var b bytes.Buffer
	if _, err := m.Blob(ctx, e.OID, maxRawBytes, &b); err != nil {
		return err
	}
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")
	name := strings.Map(func(r rune) rune {
		if r < 0x20 || r == '"' || r == '\\' || r == 0x7f {
			return '_'
		}
		return r
	}, path.Base(p))
	ct := "application/octet-stream"
	disposition := "attachment"
	if it := imageType(b.Bytes()); it != "" && r.URL.Query().Get("inline") == "1" {
		ct, disposition = it, "inline"
	}
	h.Set("Content-Type", ct)
	h.Set("Content-Disposition", fmt.Sprintf("%s; filename=\"%s\"; filename*=UTF-8''%s", disposition, name, url.PathEscape(path.Base(p))))
	h.Set("Content-Length", strconv.Itoa(b.Len()))
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(b.Bytes())
	return err
}

type historyCommit struct {
	SHA           string      `json:"sha"`
	Revision      *RevisionID `json:"revision"`
	Parents       []string    `json:"parents"`
	AuthorName    string      `json:"authorName"`
	AuthorDate    string      `json:"authorDate"`
	CommitterName string      `json:"committerName"`
	CommitterDate string      `json:"committerDate"`
	Subject       string      `json:"subject"`
}

func encodeCursor(sha string, offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("v1:%s:%d", sha, offset)))
}

func decodeCursor(c string) (string, int, bool) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return "", 0, false
	}
	parts := strings.Split(string(b), ":")
	if len(parts) != 3 || parts[0] != "v1" || !gitx.IsSHA(parts[1]) {
		return "", 0, false
	}
	n, err := strconv.Atoi(parts[2])
	if err != nil || n < 0 || n > 10_000_000 {
		return "", 0, false
	}
	return parts[1], n, true
}

func (s *Server) getHistory(ctx context.Context, w http.ResponseWriter, r *http.Request, rb browsed) error {
	repo, m := rb.repo, rb.m
	q := r.URL.Query()
	p, err := cleanPath(q.Get("path"))
	if err != nil {
		return err
	}
	limit := 30
	if l := q.Get("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 1 || limit > maxHistoryLimit {
			return errReason(400, "invalid_input", nil, "limit must be 1 to %d", maxHistoryLimit)
		}
	}
	rev, offset := q.Get("revision"), 0
	if c := q.Get("cursor"); c != "" {
		sha, n, valid := decodeCursor(c)
		if !valid {
			return errReason(400, "invalid_input", nil, "invalid cursor")
		}
		rev, offset = sha, n
	}
	v, err := s.resolveRevision(ctx, repo, m, rev)
	if err != nil {
		return err
	}
	if q.Get("cursor") != "" {
		v.Ref, v.Kind = "", "commit"
	}
	log, err := m.History(ctx, v.SHA, p, offset, limit+1)
	if err != nil {
		return err
	}
	var next any
	if len(log) > limit {
		log = log[:limit]
		next = encodeCursor(v.SHA, offset+limit)
	}
	commits := make([]historyCommit, 0, len(log))
	for _, c := range log {
		commits = append(commits, historyCommit{SHA: c.SHA, Revision: gitRevision(c.SHA), Parents: c.Parents, AuthorName: c.AuthorName,
			AuthorDate: c.AuthorDate, CommitterName: c.CommitterName, CommitterDate: c.CommitterDate, Subject: c.Subject})
	}
	return ok(w, map[string]any{"revision": gitRevision(v.SHA), "ref": v.ref(), "path": p, "commits": commits, "nextCursor": next})
}

// callerID is the caller's identity, or nil outside a request.
func callerID(ctx context.Context) *auth.Identity {
	id, _ := auth.FromContext(ctx)
	return id
}
