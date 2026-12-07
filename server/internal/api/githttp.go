package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gitx"
)

// Git smart HTTP for repositories hosted by Unbottle (API-CONTRACT "Git smart HTTP").
//
// Only the three smart-protocol endpoints exist; there is no dumb HTTP, no file or
// object path and no archive service, so nothing in the repository directory is served
// except through upload-pack. Clients authenticate with an Unbottle API token (Bearer, or
// Basic with the token as password); cookies are ignored. The repository is addressed by
// its stable ID and must belong to the token's workspace.
//
// Fetches run git upload-pack with only HEAD, branches and tags advertised and no
// unadvertised object requests. Pushes are not handed to git receive-pack: Unbottle reads
// the commands, verifies the pack in a quarantine (index-pack --strict, connectivity), and
// applies the ref updates through applyRefChanges, the same branch-protection gate as
// every other write, which re-checks the token, membership and grant in the transaction
// that changes the refs. No repository hook or client-supplied configuration runs.

var gitRequestTimeout = 30 * time.Minute

type durationSetting struct{ nanos atomic.Int64 }

func newDurationSetting(d time.Duration) *durationSetting {
	s := &durationSetting{}
	s.nanos.Store(int64(d))
	return s
}

func (s *durationSetting) get() time.Duration { return time.Duration(s.nanos.Load()) }

func (s *durationSetting) set(d time.Duration) time.Duration {
	return time.Duration(s.nanos.Swap(int64(d)))
}

var gitSlotTimeout = newDurationSetting(15 * time.Second)

var gitRequestContext = func(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, gitRequestTimeout)
}

const (
	maxNegotiation  = 64 << 20
	maxPushCommands = 1000
	gitConcurrency  = 8
)

const receiveCaps = "report-status delete-refs side-band-64k quiet atomic ofs-delta object-format=sha1 agent=unbottle"

func (s *Server) gitHandler() http.Handler {
	s.gitSlots = make(chan struct{}, gitConcurrency)
	return gitEndpoint(s.serveGit)
}

func gitEndpoint(serve func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if err := serve(w, r); err != nil {
			var he *httpError
			if errors.As(err, &he) {
				if he.code == http.StatusUnauthorized {
					w.Header().Set("WWW-Authenticate", `Basic realm="Unbottle", charset="UTF-8"`)
				}
				http.Error(w, he.msg, he.code)
				return
			}
			if !errors.Is(err, context.Canceled) {
				slog.ErrorContext(r.Context(), "git request failed", "path", r.URL.Path, "err", err)
			}
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	})
}

// gitCredential extracts an API token: Bearer (case-insensitive per RFC 7235), or Basic with the token as the password.
func gitCredential(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if _, pass, ok := r.BasicAuth(); ok {
		return pass
	}
	return ""
}

func (s *Server) gitIdentity(r *http.Request) (*auth.Identity, error) {
	if s.Auth.CurrentMode() == auth.ModeDev {
		id, err := s.Auth.Authenticate(r)
		if err != nil {
			return nil, errf(http.StatusForbidden, "%v", err)
		}
		return id, nil
	}
	tok := gitCredential(r)
	if tok == "" {
		return nil, errf(http.StatusUnauthorized, "authentication required: use an Unbottle API token as the password")
	}
	id, err := s.Auth.AuthenticateToken(r.Context(), tok)
	switch {
	case err == nil:
		return id, nil
	case errors.Is(err, auth.ErrIdentityUnverified):
		return nil, errf(http.StatusServiceUnavailable, "%v", err)
	}
	return nil, errf(http.StatusUnauthorized, "invalid, expired or revoked token")
}

func (s *Server) serveGit(w http.ResponseWriter, r *http.Request) error {
	if s.GitHTTPDisabled || s.Auth == nil {
		return errf(404, "not found")
	}
	req, err := parseGitRequest(r, "/git/")
	if err != nil {
		return err
	}
	rid, action, write := req.repoID, req.action, req.pushes()
	id, err := s.gitIdentity(r)
	if err != nil {
		return err
	}
	ctx, cancel := gitRequestContext(auth.WithIdentity(r.Context(), id))
	defer cancel()
	repo, err := s.loadRepo(ctx, "id=? AND tenant_id=?", rid, id.Tenant.ID)
	if err != nil || !repo.Native {
		if !write && errors.Is(err, sql.ErrNoRows) {
			switch pub, store, answer := s.publicGitTarget(r.Context(), rid, id.Tenant.ID); answer {
			case servesPublicGit:
				return s.servePublicGit(w, r, pub, store, action)
			case publicGitBusy:
				return errPublicGitBusy(w)
			}
		}
		return errf(404, "repository not found")
	}
	view, p, err := s.readerView(ctx, repo)
	if err != nil || view == viewNone {
		return errf(404, "repository not found")
	}
	if write && p < permWrite {
		return errf(403, "you need write access to push to %s", repo.Name)
	}
	if _, err := s.gitStore(ctx, repo, view); err != nil {
		return err
	}
	if len(s.gitSlots) == cap(s.gitSlots) {
		s.gitStage(ctx, "slot-wait")
	}
	select {
	case s.gitSlots <- struct{}{}:
		defer func() { <-s.gitSlots }()
	case <-time.After(gitSlotTimeout.get()):
		w.Header().Set("Retry-After", "30")
		return errf(503, "the server is busy; try again shortly")
	case <-ctx.Done():
		return ctx.Err()
	}
	m, err := s.verifiedGitStore(ctx, repo, view)
	if err != nil {
		return err
	}
	if write {
		return s.serveReceivePack(ctx, w, r, repo, m, action)
	}
	return s.serveUploadPack(ctx, w, r, repo, view, m, action)
}

type gitRequest struct {
	repoID  int64
	action  string
	service string
}

func (g gitRequest) pushes() bool { return g.service == "git-receive-pack" }

func requestedGitService(r *http.Request, action string) string {
	switch {
	case action == "info/refs" && r.Method == http.MethodGet:
		return r.URL.Query().Get("service")
	case (action == "git-upload-pack" || action == "git-receive-pack") && r.Method == http.MethodPost:
		return action
	}
	return ""
}

func parseGitRequest(r *http.Request, prefix string) (gitRequest, error) {
	rest, _ := strings.CutPrefix(r.URL.Path, prefix)
	seg, action, _ := strings.Cut(rest, "/")
	req := gitRequest{action: action, service: requestedGitService(r, action)}
	rid, err := strconv.ParseInt(strings.TrimSuffix(seg, ".git"), 10, 64)
	if err != nil || rid <= 0 {
		return req, errf(404, "not found")
	}
	req.repoID = rid
	switch {
	case action == "info/refs" && r.Method == http.MethodGet:
		if req.service != "git-upload-pack" && req.service != "git-receive-pack" {
			return req, errf(404, "only the smart HTTP protocol is served")
		}
	case req.service != "":
		if r.Header.Get("Content-Type") != "application/x-"+req.service+"-request" {
			return req, errf(415, "unexpected content type")
		}
	default:
		return req, errf(404, "not found")
	}
	return req, nil
}

func (s *Server) gitStage(ctx context.Context, stage string) {
	if hook := s.gitHook.Load(); hook != nil {
		(*hook)(ctx, stage)
	}
}

type maxBytesReader struct {
	r     io.Reader
	limit int64
	read  int64
}

func (m *maxBytesReader) Read(p []byte) (int, error) {
	if m.read > m.limit {
		return 0, &http.MaxBytesError{Limit: m.limit}
	}
	rem := m.limit - m.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := m.r.Read(p)
	m.read += int64(n)
	if m.read > m.limit {
		return 0, &http.MaxBytesError{Limit: m.limit}
	}
	return n, err
}

func gitRequestBody(w http.ResponseWriter, r *http.Request, limit int64) (io.Reader, func(), error) {
	body := io.Reader(http.MaxBytesReader(w, r.Body, limit))
	if r.Header.Get("Content-Encoding") != "gzip" {
		return body, func() {}, nil
	}
	zr, err := gzip.NewReader(body)
	if err != nil {
		return nil, nil, errf(400, "invalid gzip body")
	}
	return &maxBytesReader{r: zr, limit: limit}, func() { zr.Close() }, nil
}

func (s *Server) serveUploadPack(ctx context.Context, w http.ResponseWriter, r *http.Request, repo Repo, view repoView, m *gitx.Mirror, action string) error {
	if action == "info/refs" {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		var buf bytes.Buffer
		pktLine(&buf, "# service=git-upload-pack\n")
		buf.WriteString("0000")
		var adv bytes.Buffer
		if err := m.UploadPack(ctx, true, nil, &adv); err != nil {
			return s.uploadPackFailed(repo, view, m, err)
		}
		w.Write(buf.Bytes())
		w.Write(adv.Bytes())
		return nil
	}
	s.gitStage(ctx, "body")
	body, closeBody, err := gitRequestBody(w, r, maxNegotiation)
	if err != nil {
		return err
	}
	defer closeBody()
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	out := &firstByteWriter{w: w}
	err = m.UploadPack(ctx, false, body, out)
	switch {
	case err != nil && !out.wrote:
		return s.uploadPackFailed(repo, view, m, err)
	case err != nil && ctx.Err() == nil:
		slog.WarnContext(ctx, "git upload-pack", "repo", repo.ID, "err", err)
	}
	return nil
}

func (s *Server) serveReceivePack(ctx context.Context, w http.ResponseWriter, r *http.Request, repo Repo, m *gitx.Mirror, action string) error {
	if action == "info/refs" {
		w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
		var buf bytes.Buffer
		pktLine(&buf, "# service=git-receive-pack\n")
		buf.WriteString("0000")
		if err := s.advertiseReceive(ctx, m, &buf); err != nil {
			return err
		}
		w.Write(buf.Bytes())
		return nil
	}
	body, closeBody, err := gitRequestBody(w, r, MaxBundleBytes)
	if err != nil {
		return err
	}
	defer closeBody()
	return s.receivePack(ctx, w, repo, m, body)
}

type firstByteWriter struct {
	w     io.Writer
	wrote bool
}

func (f *firstByteWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		f.wrote = true
	}
	return f.w.Write(p)
}

func (s *Server) verifiedGitStore(ctx context.Context, repo Repo, view repoView) (*gitx.Mirror, error) {
	if view != viewPublished {
		return s.mirror(repo)
	}
	m, err := s.servablePublishedStore(ctx, repo)
	if hasReason(err, reasonPublishedUnavailable) {
		return nil, errf(503, "%s: %v", reasonPublishedUnavailable, err)
	}
	return m, err
}

func (s *Server) uploadPackFailed(repo Repo, view repoView, m *gitx.Mirror, err error) error {
	slog.Error("git upload-pack failed before answering", "repo", repo.ID, "err", err)
	if _, statErr := os.Stat(filepath.Join(m.Dir, "HEAD")); view == viewPublished && statErr != nil {
		return errf(503, "%s: %v", reasonPublishedUnavailable, errPublishedUnavailable(repo))
	}
	return err
}

func (s *Server) gitStore(ctx context.Context, repo Repo, view repoView) (*gitx.Mirror, error) {
	m, err := s.storeFor(ctx, repo, view)
	switch {
	case isHTTP(err, 404):
		return nil, errf(404, "repository not found")
	case hasReason(err, reasonPublishedUnavailable):
		return nil, errf(503, "%s: %v", reasonPublishedUnavailable, err)
	}
	return m, err
}

func pktLine(w *bytes.Buffer, s string) {
	fmt.Fprintf(w, "%04x%s", len(s)+4, s)
}

// advertiseReceive lists the branches and tags a push may update.
func (s *Server) advertiseReceive(ctx context.Context, m *gitx.Mirror, w *bytes.Buffer) error {
	var refs []gitx.Ref
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		rs, err := m.Refs(ctx, prefix, 0)
		if err != nil {
			return err
		}
		refs = append(refs, rs...)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	if len(refs) == 0 {
		pktLine(w, gitx.NullOID+" capabilities^{}\x00"+receiveCaps+"\n")
	}
	for i, r := range refs {
		if i == 0 {
			pktLine(w, r.Object+" "+r.Name+"\x00"+receiveCaps+"\n")
		} else {
			pktLine(w, r.Object+" "+r.Name+"\n")
		}
	}
	w.WriteString("0000")
	return nil
}

// readPkt reads one pkt-line; flush is reported as (nil, true).
func readPkt(r *bufio.Reader) ([]byte, bool, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, false, err
	}
	var n [2]byte
	if _, err := hex.Decode(n[:], hdr[:]); err != nil {
		return nil, false, fmt.Errorf("malformed pkt-line")
	}
	size := int(n[0])<<8 | int(n[1])
	switch {
	case size == 0:
		return nil, true, nil
	case size < 4 || size > 65520:
		return nil, false, fmt.Errorf("malformed pkt-line length")
	}
	buf := make([]byte, size-4)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, false, err
	}
	return buf, false, nil
}

// receivePack applies a push: commands, then the pack, then the report.
func (s *Server) receivePack(ctx context.Context, w http.ResponseWriter, repo Repo, m *gitx.Mirror, body io.Reader) error {
	br := bufio.NewReaderSize(body, 64<<10)
	var cmds []gitx.RefUpdate
	caps := map[string]bool{}
	for {
		line, flush, err := readPkt(br)
		if errors.Is(err, io.EOF) && len(cmds) == 0 {
			break // a probe: nothing to do
		}
		if err != nil {
			return errf(400, "malformed push request: %v", err)
		}
		if flush {
			break
		}
		if len(cmds) == 0 {
			if l, c, ok := bytes.Cut(line, []byte{0}); ok {
				line = l
				for _, f := range strings.Fields(string(c)) {
					caps[f] = true
				}
			}
		}
		f := strings.Fields(strings.TrimSuffix(string(line), "\n"))
		if len(f) == 2 && f[0] == "shallow" {
			return errf(400, "pushing from a shallow clone isn't supported; fetch the full history first")
		}
		if len(f) != 3 || !gitx.IsSHA(f[0]) || !gitx.IsSHA(f[1]) {
			return errf(400, "malformed push command")
		}
		if len(cmds) == maxPushCommands {
			return errf(413, "at most %d refs per push", maxPushCommands)
		}
		cmds = append(cmds, gitx.RefUpdate{Ref: f[2], Old: f[0], New: f[1]})
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	if len(cmds) == 0 {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	sideband := caps["side-band-64k"]
	report := caps["report-status"]
	needPack := false
	var tips []string
	for _, c := range cmds {
		if c.New != gitx.NullOID {
			needPack = true
			tips = append(tips, c.New)
		}
	}
	unpack := "ok"
	results := map[string]string{}
	longMessage := map[string]bool{}
	q, err := m.NewQuarantine()
	if err != nil {
		return err
	}
	defer q.Discard()
	if needPack {
		if err := q.IndexPack(ctx, br); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				unpack = fmt.Sprintf("push larger than %d MiB", MaxBundleBytes>>20)
			} else {
				unpack = "the pushed objects are invalid"
				slog.InfoContext(ctx, "push refused: invalid pack", "repo", repo.ID, "err", err)
			}
		} else if err := q.Connected(ctx, tips); err != nil {
			unpack = "the pushed objects are incomplete"
		}
	}
	if unpack != "ok" {
		for _, c := range cmds {
			results[c.Ref] = "unpacker error"
		}
	} else {
		out, err := s.applyRefChanges(ctx, repo, m, q, cmds, refWrite{Source: "push", Atomic: caps["atomic"], AllowNonFF: true})
		if err != nil {
			msg := "push refused"
			var he *httpError
			if errors.As(err, &he) {
				msg = he.msg
			} else {
				slog.ErrorContext(ctx, "push", "repo", repo.ID, "err", err)
				msg = "internal error"
			}
			for _, c := range cmds {
				results[c.Ref] = msg
			}
		} else {
			for _, o := range out {
				if o.Reason != "" {
					results[o.Ref] = o.Msg
				}
				if o.Reason == "checks_required" {
					longMessage[o.Ref] = true
				}
			}
		}
	}
	var rep bytes.Buffer
	if report {
		pktLine(&rep, "unpack "+unpack+"\n")
		for _, c := range cmds {
			if msg, refused := results[c.Ref]; refused {
				limit := 400
				if longMessage[c.Ref] {
					limit = 4096
				}
				pktLine(&rep, "ng "+c.Ref+" "+pktSafe(msg, limit)+"\n")
			} else {
				pktLine(&rep, "ok "+c.Ref+"\n")
			}
		}
		rep.WriteString("0000")
	}
	w.WriteHeader(http.StatusOK)
	if !sideband {
		w.Write(rep.Bytes())
		return nil
	}
	var out bytes.Buffer
	data := rep.Bytes()
	for len(data) > 0 {
		n := min(len(data), 65515)
		fmt.Fprintf(&out, "%04x\x01", n+5)
		out.Write(data[:n])
		data = data[n:]
	}
	out.WriteString("0000")
	w.Write(out.Bytes())
	return nil
}

func pktSafe(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 {
			return ' '
		}
		return r
	}, s)
	if len(s) > limit {
		s = s[:limit]
	}
	return s
}
