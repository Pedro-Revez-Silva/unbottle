package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

type chAPI struct {
	server   string
	token    string
	requests atomic.Int64
}

type chAPIError struct {
	Status  int
	Reason  string
	Message string
	Body    map[string]any
}

func (e *chAPIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("the server answered %d", e.Status)
}

type chNetErr struct{ err error }

func (e *chNetErr) Error() string { return e.err.Error() }
func (e *chNetErr) Unwrap() error { return e.err }

var chHTTP = &http.Client{}

var chSecretHTTP = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
	return fmt.Errorf("the server redirected to %s; secret files are never sent or fetched across a redirect", req.URL.Redacted())
}}

func newAPI(server string) *chAPI {
	server = strings.TrimRight(server, "/")
	token := cfg.tokenFor(server)
	if env := os.Getenv("UNBOTTLE_TOKEN"); env != "" && server == strings.TrimRight(base, "/") {
		token = env
	}
	return &chAPI{server: server, token: token}
}

func (a *chAPI) repoPath(repo string, rest ...string) string {
	p := "/api/repos/" + url.PathEscape(repo) + "/changes"
	for _, r := range rest {
		p += "/" + r
	}
	return p
}

func (a *chAPI) send(ctx context.Context, method, p string, body []byte) (*http.Response, error) {
	return a.sendWith(ctx, chHTTP, method, p, body, "application/json")
}

func (a *chAPI) sendWith(ctx context.Context, client *http.Client, method, p string, body []byte, contentType string) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.server+p, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	a.requests.Add(1)
	resp, err := client.Do(req)
	if err != nil {
		return nil, &chNetErr{fmt.Errorf("can't reach Unbottle at %s: %w", a.server, err)}
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return nil, &chNetErr{fmt.Errorf("reading the answer from %s: %w", a.server, err)}
		}
		e := &chAPIError{Status: resp.StatusCode, Body: map[string]any{}}
		json.Unmarshal(raw, &e.Body)
		e.Reason, _ = e.Body["reason"].(string)
		e.Message, _ = e.Body["error"].(string)
		if resp.StatusCode == http.StatusUnauthorized {
			e.Reason, e.Message = "not_signed_in", fmt.Sprintf("not signed in to %s; run: unbottle auth login, or set UNBOTTLE_URL=%s with UNBOTTLE_TOKEN (the token is only sent to the server UNBOTTLE_URL names)", a.server, a.server)
		}
		if e.Message == "" {
			e.Message = fmt.Sprintf("%s %s: %s", method, p, resp.Status)
		}
		return nil, e
	}
	return resp, nil
}

const (
	chBusyAttempts = 5
	chBusyMaxWait  = 5 * time.Second
)

func busyWait(err error) (time.Duration, bool) {
	var ae *chAPIError
	if !errors.As(err, &ae) || ae.Status != http.StatusServiceUnavailable || ae.Reason != "busy" {
		return 0, false
	}
	s, ok := ae.Body["retryAfter"].(float64)
	if !ok || s <= 0 {
		return 0, false
	}
	return min(time.Duration(s*float64(time.Second)), chBusyMaxWait), true
}

func (a *chAPI) sendWhileBusy(ctx context.Context, client *http.Client, method, p string, body []byte) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := a.sendWith(ctx, client, method, p, body, "application/json")
		wait, busy := busyWait(err)
		if !busy || attempt == chBusyAttempts {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

func (a *chAPI) call(ctx context.Context, method, p string, in, out any) error {
	return a.callWith(ctx, chHTTP, method, p, in, out)
}

func (a *chAPI) callWith(ctx context.Context, client *http.Client, method, p string, in, out any) error {
	var body []byte
	switch b := in.(type) {
	case nil:
	case []byte:
		body = b
	default:
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := a.sendWhileBusy(ctx, client, method, p, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return &chNetErr{fmt.Errorf("reading the answer from %s: %w", a.server, err)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func reasonOf(err error) string {
	var ae *chAPIError
	if errors.As(err, &ae) {
		return ae.Reason
	}
	var ce *chErr
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return ""
}

func serverTransient(err error) bool {
	var ae *chAPIError
	var ne *chNetErr
	return errors.As(err, &ae) && ae.Status >= 500 || errors.As(err, &ne)
}

func directoryChurn(err error) bool {
	return reasonOf(err) == "file_busy" || absent(err)
}

func startupTemporary(err error) bool {
	return serverTransient(err) || directoryChurn(err)
}

func definite(err error) bool {
	var ae *chAPIError
	return errors.As(err, &ae) && ae.Status < 500
}

type chOwner struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type chOverlap struct {
	Change         string   `json:"change"`
	Title          string   `json:"title"`
	Owner          chOwner  `json:"owner"`
	Paths          []string `json:"paths"`
	PathsTruncated bool     `json:"pathsTruncated"`
}

type chStatus struct {
	Tip                string            `json:"tip"`
	TargetExists       bool              `json:"targetExists"`
	UpToDate           bool              `json:"upToDate"`
	Mergeable          bool              `json:"mergeable"`
	Conflicts          []string          `json:"conflicts"`
	ConflictsTruncated bool              `json:"conflictsTruncated"`
	Overlaps           []chOverlap       `json:"overlaps"`
	OverlapsTruncated  bool              `json:"overlapsTruncated"`
	Landable           bool              `json:"landable"`
	Blockers           []string          `json:"blockers"`
	RequiredChecks     []requiredCheckIn `json:"requiredChecks"`
}

type requiredCheckIn struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Commit string `json:"commit"`
}

func refusedChecks(err error) []requiredCheckIn {
	var ae *chAPIError
	if !errors.As(err, &ae) || ae.Body["requiredChecks"] == nil {
		return nil
	}
	raw, _ := json.Marshal(ae.Body["requiredChecks"])
	var all []requiredCheckIn
	if json.Unmarshal(raw, &all) != nil {
		return nil
	}
	var unmet []requiredCheckIn
	for _, c := range all {
		if c.State != "passed" {
			unmet = append(unmet, c)
		}
	}
	return unmet
}

func requiredCheckLine(c requiredCheckIn) string {
	switch c.State {
	case "missing":
		return c.Name + ": no passing result"
	}
	return c.Name + ": " + c.State
}

type chChange struct {
	ID           string    `json:"id"`
	Repo         string    `json:"repo"`
	Target       string    `json:"target"`
	Owner        chOwner   `json:"owner"`
	IsOwner      bool      `json:"isOwner"`
	Title        string    `json:"title"`
	Description  string    `json:"description"`
	State        string    `json:"state"`
	Base         string    `json:"base"`
	Head         string    `json:"head"`
	Saves        int64     `json:"saves"`
	LandedCommit string    `json:"landedCommit,omitempty"`
	Status       *chStatus `json:"status,omitempty"`
}

type chWriteAnswer struct {
	Change       chChange `json:"change"`
	PreviousHead string   `json:"previousHead"`
	Synced       *bool    `json:"synced,omitempty"`
	Replayed     bool     `json:"replayed"`
	Commit       string   `json:"commit,omitempty"`
	Recorded     *bool    `json:"recorded,omitempty"`
	journaled    *chWrite
}

type chListEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	Mode string `json:"mode"`
	OID  string `json:"oid"`
}

type chListing struct {
	Revision  string        `json:"revision"`
	Path      string        `json:"path"`
	Entries   []chListEntry `json:"entries"`
	Truncated bool          `json:"truncated"`
	Status    *chStatus     `json:"status"`
}

func (a *chAPI) getChange(ctx context.Context, repo, id string) (*chChange, error) {
	var ch chChange
	if err := a.call(ctx, "GET", a.repoPath(repo, url.PathEscape(id)), nil, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

func (a *chAPI) listing(ctx context.Context, repo, id, at, p string, recursive bool) (*chListing, error) {
	q := url.Values{"at": {at}, "path": {p}}
	if recursive {
		q.Set("recursive", "true")
	}
	var l chListing
	if err := a.call(ctx, "GET", a.repoPath(repo, url.PathEscape(id), "tree")+"?"+q.Encode(), nil, &l); err != nil {
		return nil, err
	}
	if recursive && l.Truncated {
		return nil, chFail("too_large", map[string]any{"limit": len(l.Entries)}, "the change holds more than %d files, more than this client lists", len(l.Entries))
	}
	return &l, nil
}

func (a *chAPI) tree(ctx context.Context, repo, id, at string) (map[string]chEntry, string, error) {
	l, err := a.listing(ctx, repo, id, at, "", true)
	if err != nil {
		return nil, "", err
	}
	tree := make(map[string]chEntry, len(l.Entries))
	for _, e := range l.Entries {
		tree[e.Path] = chEntry{Type: e.Type, Mode: e.Mode, OID: e.OID}
	}
	return tree, l.Revision, nil
}

type chExported struct {
	Path    string
	Mode    string
	OID     string
	Skipped string
	Data    []byte
}

func (a *chAPI) export(ctx context.Context, repo, id, at, revision string, paths []string, each func(chExported) error) error {
	body, _ := json.Marshal(map[string]any{"at": at, "revision": revision, "paths": paths})
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	resp, err := a.send(ctx, "POST", a.repoPath(repo, url.PathEscape(id), "export"), body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tr := tar.NewReader(resp.Body)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return &chNetErr{fmt.Errorf("the download from %s stopped: %w", a.server, err)}
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return &chNetErr{fmt.Errorf("the download from %s stopped: %w", a.server, err)}
		}
		x := chExported{Path: hdr.Name, Mode: hdr.PAXRecords["UNBOTTLE.mode"], OID: hdr.PAXRecords["UNBOTTLE.oid"], Skipped: hdr.PAXRecords["UNBOTTLE.skipped"], Data: data}
		if x.Skipped == "" && blobOID(data) != x.OID {
			return chFail("corrupt_download", map[string]any{"path": x.Path}, "%s arrived with content that doesn't hash to %s", x.Path, x.OID)
		}
		if err := each(x); err != nil {
			return err
		}
	}
}
