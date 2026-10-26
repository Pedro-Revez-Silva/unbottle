package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Plumbing for the experimental Continuous Lab commands: structured API errors, retry keys
// kept with the request, and downloads that never overwrite or follow links.

// labError is a refused lab request with the server's machine-readable reason, so agents can
// decide what to do next (refetch on stale_head, resolve on conflict) without parsing prose.
type labError struct {
	Status  int             `json:"status,omitempty"` // 0: refused locally, nothing sent
	Reason  string          `json:"reason,omitempty"`
	Message string          `json:"error"`
	Body    json.RawMessage `json:"details,omitempty"`
}

func (e *labError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	// Status 0: refused locally, before anything was sent.
	switch {
	case e.Status == 0 && e.Reason != "":
		return fmt.Sprintf("%s (%s)", msg, e.Reason)
	case e.Status == 0:
		return msg
	case e.Reason != "":
		return fmt.Sprintf("%s (%s, HTTP %d)", msg, e.Reason, e.Status)
	}
	return fmt.Sprintf("%s (HTTP %d)", msg, e.Status)
}

// labDo sends a lab request. Unlike do, refusals keep their status, reason and body.
func labDo(method, path string, in any) (*http.Response, error) {
	var body io.Reader
	var ct string
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	req, err := http.NewRequest(method, base+path, body)
	if err != nil {
		return nil, err
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if t := envOr("UNBOTTLE_TOKEN", cfg.tokenFor(base)); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach Unbottle at %s (set UNBOTTLE_URL): %w", base, err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, &labError{Status: 401, Reason: "unauthenticated", Message: "not signed in to " + base + "; run: unbottle auth login"}
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		e := &labError{Status: resp.StatusCode}
		var parsed struct {
			Error  string `json:"error"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(b, &parsed) == nil {
			e.Message, e.Reason = parsed.Error, parsed.Reason
			e.Body = b
		} else {
			e.Message = strings.TrimSpace(string(b))
			if len(e.Message) > 300 {
				e.Message = e.Message[:300]
			}
		}
		return nil, e
	}
	return resp, nil
}

// labCall decodes a JSON answer into out (a json.RawMessage keeps it verbatim).
func labCall(method, path string, in, out any) error {
	resp, err := labDo(method, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func newKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "cli-" + hex.EncodeToString(b)
}

// request is a write's JSON body together with the retry key it is sent with.
type request struct {
	Body map[string]any
	Key  string
	// Where the key came from: "flag", "file" (already in the request file), "saved" (newly
	// written into the request file) or "generated" (stdin or no file; reported for -key).
	KeySource string
}

// loadRequest reads a write's JSON object from path ("-" for stdin, "" for none) and settles
// its idempotency key. An explicit -key wins and must agree with one already in the file. A
// file without a key gets a new one written back into it before anything is sent, so running
// the same command again after a lost answer repeats the same request rather than a new one.
func loadRequest(path, flagKey string) (*request, error) {
	r := &request{Body: map[string]any{}}
	var raw []byte
	var err error
	switch path {
	case "":
	case "-":
		raw, err = io.ReadAll(io.LimitReader(os.Stdin, 64<<20))
	default:
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&r.Body); err != nil {
			return nil, fmt.Errorf("request %s isn't a JSON object: %w", firstOf(path, "input"), err)
		}
		if r.Body == nil {
			return nil, fmt.Errorf("request %s isn't a JSON object", firstOf(path, "input"))
		}
	}
	fileKey, _ := r.Body["idempotencyKey"].(string)
	switch {
	case flagKey != "" && fileKey != "" && flagKey != fileKey:
		return nil, fmt.Errorf("-key %s differs from idempotencyKey %s in %s; use one", flagKey, fileKey, path)
	case flagKey != "":
		r.Key, r.KeySource = flagKey, "flag"
	case fileKey != "":
		r.Key, r.KeySource = fileKey, "file"
	default:
		r.Key, r.KeySource = newKey(), "generated"
		if path != "" && path != "-" {
			r.Body["idempotencyKey"] = r.Key
			if err := rewriteJSON(path, r.Body); err != nil {
				return nil, fmt.Errorf("saving the retry key in %s: %w", path, err)
			}
			r.KeySource = "saved"
		}
	}
	r.Body["idempotencyKey"] = r.Key
	return r, nil
}

// rewriteJSON replaces a request file atomically, keeping its permissions.
func rewriteJSON(path string, v any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a regular file", path)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".unbottle-request-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), info.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// keyNote tells the person how to retry when the key exists nowhere but this run's output.
func keyNote(r *request) {
	if r.KeySource == "generated" {
		fmt.Fprintf(os.Stderr, "retry key: %s (repeat with -key %s if the answer is lost)\n", r.Key, r.Key)
	}
}

// writeNew saves a download at path without overwriting anything or following a link: the
// data goes to a temporary file beside it, which is then hard-linked into place (that fails
// if any entry, including a dangling symlink, already has the name).
func writeNew(path string, src io.Reader) (int64, error) {
	if path == "" || path == "-" {
		return 0, errors.New("choose an output file with -o")
	}
	if _, err := os.Lstat(path); err == nil {
		return 0, fmt.Errorf("%s already exists; choose a new name", path)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".unbottle-download-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, src)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return n, err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return n, fmt.Errorf("%s already exists; choose a new name", path)
		}
		return n, err
	}
	return n, nil
}

// printJSON writes one indented JSON document to stdout: the lab commands' output for agents.
func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
