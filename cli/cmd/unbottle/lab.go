package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The experimental Continuous Lab, for agents and scripts: every command prints one JSON
// document. Writes that create revisions or candidates carry an idempotency key, kept in the
// request file (or given with -key) so a retry after a lost answer repeats the same request.
// Nothing here runs repository code or watches the filesystem.

const labUsage = `unbottle lab — experimental Continuous Lab (separate history; Git branches are unchanged)

Usage (every command prints JSON):
  unbottle lab status <repo>                        capability, lab, channel, policy, changes, candidates
  unbottle lab init <repo> [-workflow integration|checkpoints]
                                                    create the lab from an empty snapshot (admin);
                                                    the workflow is fixed: integration (default) or
                                                    checkpoints (candidates from selected revisions)
  unbottle lab change create <repo> -title T [-description D] [-base-version N | -base-integration N|current]
  unbottle lab change show <repo> <change>          your head and revisions, or what was shared with you
  unbottle lab ls <repo> <revision> [-path DIR]     files of an exact revision (-path: one folder)
  unbottle lab cat <repo> <revision> <path> [-o FILE]  print a file (with -o: save its bytes to a new file)
  unbottle lab diff <repo> <revision> [-from REV]   changed paths (default: against the change's base)
  unbottle lab save <repo> <change> <request.json|-> [-key K] [-expected-head REV|current]
  unbottle lab share <repo> <change> <revision>     share exactly this revision
  unbottle lab adopt <repo> <change> (<request.json> | -revision REV -expected-head REV|current) [-key K]
  unbottle lab candidate create <repo> (<request.json> | -base-version N (-input REV[,REV]... | -integration N|current)) [-key K]
  unbottle lab candidate show <repo> <candidate>
  unbottle lab candidate list <repo>
  unbottle lab validate <repo> <candidate>          run the configured checks on the server
  unbottle lab promote <repo> <candidate> -expected-version N   (admin; moves the lab channel only)
  unbottle lab releases <repo>
  unbottle lab export <repo> <release> -o FILE [-format tar|git-bundle]
  unbottle lab policy get <repo> [-version N]
  unbottle lab policy set <repo> <rules.json|-> -expected-version N   (admin)
  unbottle lab events <repo> [-after CURSOR] [-limit N]

Development integration (shared development state; the server's order decides who is first):
  unbottle lab integration <repo> [-before VERSION]   head and history, newest first
  unbottle lab integrate <repo> (<request.json> | -revision REV) [-key K]
                                                    add one exact revision; disjoint files combine,
                                                    the same file changed since its base is refused
                                                    (reason integration_conflict: base/current/proposed)
  unbottle lab rebase <repo> <change> <request.json|-> [-key K] [-expected-head REV|current] [-target N|current]
                                                    move your workspace onto development version N,
                                                    with one resolution per conflicting file

Save request (all operations apply atomically to expectedHead, or none do):
  {"expectedHead": "lrev_…", "message": "Bump the API version",
   "operations": [
     {"op": "put", "path": "api/schema.json", "content": "{\"version\": 2}\n"},
     {"op": "put", "path": "bin/run", "mode": "executable", "file": "./run.sh"},
     {"op": "put", "path": "logo.png", "contentBase64": "iVBORw0…"},
     {"op": "delete", "path": "old.txt"}]}
  "file" reads a local file into content (base64 when it isn't UTF-8 text).

Retries: without -key, a request file that has no "idempotencyKey" gets one written into it
before anything is sent. Run the same command again after a lost answer: the server replays
the first result ("replayed": true) instead of saving twice. A request read from stdin gets a
key reported on stderr; pass it with -key to retry. Change the body and the key must change.

Rebase request:
  {"expectedHead": "lrev_…", "targetIntegrationVersion": 7,
   "resolutions": [{"path": "api/schema.json", "choice": "current"},      // development's version
                   {"path": "web/client.json", "choice": "proposed"},     // yours
                   {"path": "README.md", "choice": "custom", "file": "./merged.md"},
                   {"path": "old.txt", "choice": "delete"}]}

Exit status 1 prints {"status", "reason", "error", "details"}: for example reason
"stale_head" (details.currentHead) means the workspace moved; reread it and decide.
`

// labExtension is a lab subcommand defined in another file (for example local checkout and
// sync), registered from that file's init with registerLabCommand. lab.go keeps dispatch and
// usage; extensions don't edit them.
type labExtension struct {
	// One or more usage lines, shown under "More commands" in unbottle lab help.
	Usage string
	Run   func(args []string) error
}

var labExtensions = map[string]labExtension{}

// registerLabCommand adds "unbottle lab <name> ..."; name may be two words ("sync push").
// Built-in commands can't be replaced.
func registerLabCommand(name string, ext labExtension) {
	if _, dup := labExtensions[name]; dup {
		panic("lab command registered twice: " + name)
	}
	labExtensions[name] = ext
}

func labHelp() string {
	if len(labExtensions) == 0 {
		return labUsage
	}
	names := make([]string, 0, len(labExtensions))
	for n := range labExtensions {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(labUsage)
	b.WriteString("\nMore commands:\n")
	for _, n := range names {
		for _, l := range strings.Split(strings.TrimRight(labExtensions[n].Usage, "\n"), "\n") {
			b.WriteString("  " + l + "\n")
		}
	}
	return b.String()
}

func labMain(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(labHelp())
		return nil
	}
	if len(args) > 1 {
		if ext, ok := labExtensions[args[0]+" "+args[1]]; ok {
			return ext.Run(args[2:])
		}
	}
	sub, rest := args[0], args[1:]
	if (sub == "change" || sub == "candidate" || sub == "policy") && len(rest) > 0 {
		sub, rest = sub+" "+rest[0], rest[1:]
	}
	switch sub {
	case "status":
		return labStatus(rest)
	case "init":
		return labInit(rest)
	case "change create":
		return labChangeCreate(rest)
	case "change show":
		return labGet(rest, 2, "unbottle lab change show <repo> <change>", func(p []string) string { return labPath(p[0], "/changes/"+url.PathEscape(p[1])) })
	case "ls":
		return labLs(rest)
	case "cat":
		return labCat(rest)
	case "diff":
		return labDiff(rest)
	case "save":
		return labSave(rest)
	case "share":
		return labShare(rest)
	case "adopt":
		return labAdopt(rest)
	case "candidate create":
		return labCandidateCreate(rest)
	case "candidate show":
		return labGet(rest, 2, "unbottle lab candidate show <repo> <candidate>", func(p []string) string { return labPath(p[0], "/candidates/"+url.PathEscape(p[1])) })
	case "candidate list":
		return labGet(rest, 1, "unbottle lab candidate list <repo>", func(p []string) string { return labPath(p[0], "/candidates") })
	case "validate":
		return labValidate(rest)
	case "promote":
		return labPromote(rest)
	case "releases":
		return labGet(rest, 1, "unbottle lab releases <repo>", func(p []string) string { return labPath(p[0], "/releases") })
	case "export":
		return labExport(rest)
	case "policy get":
		return labPolicyGet(rest)
	case "policy set":
		return labPolicySet(rest)
	case "events":
		return labEvents(rest)
	case "integration":
		return labIntegration(rest)
	case "integrate":
		return labIntegrate(rest)
	case "rebase":
		return labRebase(rest)
	}
	if ext, ok := labExtensions[args[0]]; ok {
		return ext.Run(args[1:])
	}
	fmt.Fprint(os.Stderr, labHelp())
	return fmt.Errorf("unknown lab command %q", strings.Join(args, " "))
}

func labPath(repo, rest string) string { return "/api/repos/" + url.PathEscape(repo) + "/lab" + rest }
func revPath(repo, rev, rest string) string {
	return labPath(repo, "/revisions/"+url.PathEscape(rev)+rest)
}

// labFlags parses flags given before, between or after positional arguments.
func labFlags(name string, args []string, define func(fs *flag.FlagSet)) ([]string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	define(fs)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func labGet(args []string, n int, use string, path func([]string) string) error {
	if len(args) != n {
		return errors.New("usage: " + use)
	}
	var out json.RawMessage
	if err := labCall("GET", path(args), nil, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labStatus(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: unbottle lab status <repo>")
	}
	repo := args[0]
	out := map[string]any{"repo": repo}
	var capability json.RawMessage
	if err := labCall("GET", "/api/continuous", nil, &capability); err != nil {
		return err
	}
	out["capability"] = capability
	var lab json.RawMessage
	if err := labCall("GET", labPath(repo, ""), nil, &lab); err != nil {
		var le *labError
		if errors.As(err, &le) && (le.Reason == "lab_not_found" || le.Reason == "continuous_disabled") {
			out["lab"] = nil
			out["labError"] = le
			return printJSON(out)
		}
		return err
	}
	out["lab"] = lab
	for key, path := range map[string]string{"changes": "/changes", "candidates": "/candidates", "policy": "/policy"} {
		var v json.RawMessage
		if err := labCall("GET", labPath(repo, path), nil, &v); err != nil {
			return err
		}
		out[key] = v
	}
	return printJSON(out)
}

func labInit(args []string) error {
	var workflow string
	pos, err := labFlags("lab init", args, func(fs *flag.FlagSet) {
		fs.StringVar(&workflow, "workflow", "", "integration (default) or checkpoints; can't be changed later")
	})
	if err != nil {
		return err
	}
	if len(pos) != 1 || (workflow != "" && workflow != "integration" && workflow != "checkpoints") {
		return errors.New("usage: unbottle lab init <repo> [-workflow integration|checkpoints]")
	}
	body := map[string]any{}
	if workflow != "" {
		body["workflow"] = workflow
	}
	var out json.RawMessage
	if err := labCall("POST", labPath(pos[0], ""), body, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labChangeCreate(args []string) error {
	var title, desc, baseIntegration string
	baseVersion := -1
	pos, err := labFlags("lab change create", args, func(fs *flag.FlagSet) {
		fs.StringVar(&title, "title", "", "change title")
		fs.StringVar(&desc, "description", "", "description")
		fs.IntVar(&baseVersion, "base-version", -1, "channel version the change must start from (refused if the channel moved)")
		fs.StringVar(&baseIntegration, "base-integration", "", `development version to start from ("current" reads it now)`)
	})
	if err != nil {
		return err
	}
	if len(pos) != 1 || strings.TrimSpace(title) == "" || (baseVersion >= 0 && baseIntegration != "") {
		return errors.New("usage: unbottle lab change create <repo> -title T [-description D] [-base-version N | -base-integration N|current]")
	}
	body := map[string]any{"title": title, "description": desc}
	if baseVersion >= 0 {
		body["baseChannelVersion"] = baseVersion
	}
	if baseIntegration != "" {
		v, err := integrationVersion(pos[0], baseIntegration)
		if err != nil {
			return err
		}
		body["baseIntegrationVersion"] = v
	}
	var out json.RawMessage
	if err := labCall("POST", labPath(pos[0], "/changes"), body, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labLs(args []string) error {
	var dir string
	pos, err := labFlags("lab ls", args, func(fs *flag.FlagSet) { fs.StringVar(&dir, "path", "", "one folder instead of the whole manifest") })
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New("usage: unbottle lab ls <repo> <revision> [-path DIR]")
	}
	path := revPath(pos[0], pos[1], "/manifest")
	if dir != "" {
		path = revPath(pos[0], pos[1], "/tree?"+url.Values{"path": {dir}}.Encode())
	}
	var out json.RawMessage
	if err := labCall("GET", path, nil, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labCat(args []string) error {
	var outFile string
	pos, err := labFlags("lab cat", args, func(fs *flag.FlagSet) { fs.StringVar(&outFile, "o", "", "save the raw bytes to this new file") })
	if err != nil {
		return err
	}
	if len(pos) != 3 {
		return errors.New("usage: unbottle lab cat <repo> <revision> <path> [-o FILE]")
	}
	q := url.Values{"path": {pos[2]}}.Encode()
	if outFile == "" {
		var out json.RawMessage
		if err := labCall("GET", revPath(pos[0], pos[1], "/file?"+q), nil, &out); err != nil {
			return err
		}
		return printJSON(out)
	}
	resp, err := labDo("GET", revPath(pos[0], pos[1], "/raw?"+q), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	h := sha256.New()
	n, err := writeNew(outFile, io.TeeReader(resp.Body, h))
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"path": pos[2], "revision": pos[1], "savedTo": outFile, "size": n, "sha256": "sha256:" + hex.EncodeToString(h.Sum(nil))})
}

func labDiff(args []string) error {
	var from string
	pos, err := labFlags("lab diff", args, func(fs *flag.FlagSet) { fs.StringVar(&from, "from", "", "compare against this revision") })
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New("usage: unbottle lab diff <repo> <revision> [-from REV]")
	}
	q := ""
	if from != "" {
		q = "?" + url.Values{"from": {from}}.Encode()
	}
	var out json.RawMessage
	if err := labCall("GET", revPath(pos[0], pos[1], "/diff"+q), nil, &out); err != nil {
		return err
	}
	return printJSON(out)
}

// currentHead reads a change's head now (owner only).
func currentHead(repo, change string) (string, error) {
	var c struct {
		Head *struct {
			ID string `json:"id"`
		} `json:"head"`
	}
	if err := labCall("GET", labPath(repo, "/changes/"+url.PathEscape(change)), nil, &c); err != nil {
		return "", err
	}
	if c.Head == nil {
		return "", errors.New("no workspace head: only the change's owner can save to it")
	}
	return c.Head.ID, nil
}

// settleHead fills expectedHead from -expected-head. "current" reads the head now and, for a
// request file, writes it into the file with the key so a retry sends the identical body.
func settleHead(r *request, path, flagHead, repo, change string) error {
	have, _ := r.Body["expectedHead"].(string)
	if flagHead == "" {
		if have == "" {
			return errors.New(`expectedHead is required: put it in the request, or pass -expected-head REV (or "current")`)
		}
		return nil
	}
	if have != "" {
		if flagHead != have && flagHead != "current" {
			return fmt.Errorf("-expected-head %s differs from expectedHead %s in the request", flagHead, have)
		}
		return nil // already settled by an earlier run
	}
	head := flagHead
	if head == "current" {
		var err error
		if head, err = currentHead(repo, change); err != nil {
			return err
		}
	}
	r.Body["expectedHead"] = head
	if path != "" && path != "-" {
		return rewriteJSON(path, r.Body)
	}
	return nil
}

// resolveFiles turns {"file": "./local"} operations into content, without changing the request
// file (the key stays bound to what the file says; edit the local file and the body changes).
func resolveFiles(body map[string]any) (map[string]any, error) {
	ops, ok := body["operations"].([]any)
	if !ok {
		return nil, errors.New(`the request needs "operations": [...]`)
	}
	out := make(map[string]any, len(body))
	for k, v := range body {
		out[k] = v
	}
	resolved := make([]any, len(ops))
	for i, raw := range ops {
		op, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("operation %d isn't an object", i+1)
		}
		local, has := op["file"].(string)
		if !has {
			resolved[i] = op
			continue
		}
		cp := map[string]any{}
		for k, v := range op {
			if k != "file" {
				cp[k] = v
			}
		}
		if _, dup := op["content"]; dup {
			return nil, fmt.Errorf(`operation %d has both "file" and "content"`, i+1)
		}
		info, err := os.Stat(local)
		if err != nil {
			return nil, fmt.Errorf("operation %d: %w", i+1, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("operation %d: %s isn't a regular file", i+1, local)
		}
		b, err := os.ReadFile(local)
		if err != nil {
			return nil, fmt.Errorf("operation %d: %w", i+1, err)
		}
		if utf8.Valid(b) && !strings.ContainsRune(string(b), 0) {
			cp["content"] = string(b)
		} else {
			cp["contentBase64"] = base64.StdEncoding.EncodeToString(b)
		}
		resolved[i] = cp
	}
	out["operations"] = resolved
	return out, nil
}

func labSave(args []string) error {
	var key, head string
	pos, err := labFlags("lab save", args, func(fs *flag.FlagSet) {
		fs.StringVar(&key, "key", "", "idempotency key (default: kept in the request file)")
		fs.StringVar(&head, "expected-head", "", `head the operations apply to ("current" reads it now)`)
	})
	if err != nil {
		return err
	}
	if len(pos) != 3 {
		return errors.New("usage: unbottle lab save <repo> <change> <request.json|-> [-key K] [-expected-head REV|current]")
	}
	repo, change, file := pos[0], pos[1], pos[2]
	r, err := loadRequest(file, key)
	if err != nil {
		return err
	}
	if err := settleHead(r, file, head, repo, change); err != nil {
		return err
	}
	body, err := resolveFiles(r.Body)
	if err != nil {
		return err
	}
	keyNote(r)
	return labWrite("POST", labPath(repo, "/changes/"+url.PathEscape(change)+"/saves"), body, r)
}

// labWrite sends a keyed write and prints the answer with the key that was used.
func labWrite(method, path string, body map[string]any, r *request) error {
	var out map[string]any
	if err := labCall(method, path, body, &out); err != nil {
		var le *labError
		if errors.As(err, &le) && r != nil {
			fmt.Fprintf(os.Stderr, "request key: %s\n", r.Key)
		}
		return err
	}
	if out == nil {
		out = map[string]any{}
	}
	if r != nil {
		out["idempotencyKey"] = r.Key
		out["keySource"] = r.KeySource
	}
	return printJSON(out)
}

func labShare(args []string) error {
	if len(args) != 3 {
		return errors.New("usage: unbottle lab share <repo> <change> <revision>")
	}
	var out json.RawMessage
	if err := labCall("POST", labPath(args[0], "/changes/"+url.PathEscape(args[1])+"/shares"), map[string]string{"revision": args[2]}, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labAdopt(args []string) error {
	var key, head, revision string
	pos, err := labFlags("lab adopt", args, func(fs *flag.FlagSet) {
		fs.StringVar(&key, "key", "", "idempotency key")
		fs.StringVar(&head, "expected-head", "", `your head ("current" reads it now)`)
		fs.StringVar(&revision, "revision", "", "the other change's shared revision")
	})
	if err != nil {
		return err
	}
	if len(pos) < 2 || len(pos) > 3 || (len(pos) == 2 && revision == "") {
		return errors.New("usage: unbottle lab adopt <repo> <change> (<request.json> | -revision REV -expected-head REV|current) [-key K]")
	}
	file := ""
	if len(pos) == 3 {
		file = pos[2]
	}
	r, err := loadRequest(file, key)
	if err != nil {
		return err
	}
	if revision != "" {
		if have, _ := r.Body["revision"].(string); have != "" && have != revision {
			return fmt.Errorf("-revision %s differs from revision %s in the request", revision, have)
		}
		r.Body["revision"] = revision
	}
	if err := settleHead(r, file, head, pos[0], pos[1]); err != nil {
		return err
	}
	keyNote(r)
	return labWrite("POST", labPath(pos[0], "/changes/"+url.PathEscape(pos[1])+"/adopt"), r.Body, r)
}

func labCandidateCreate(args []string) error {
	var key, inputs, integration string
	baseVersion := -1
	pos, err := labFlags("lab candidate create", args, func(fs *flag.FlagSet) {
		fs.StringVar(&key, "key", "", "idempotency key")
		fs.StringVar(&integration, "integration", "", `freeze this development version ("current" reads it now) instead of -input`)
		fs.IntVar(&baseVersion, "base-version", -1, "channel version to compose on")
		fs.Func("input", "shared revision to include (repeat, or comma-separated)", func(v string) error {
			inputs = strings.Trim(inputs+","+v, ",")
			return nil
		})
	})
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: unbottle lab candidate create <repo> (<request.json> | -base-version N -input REV[,REV]...) [-key K]")
	}
	file := ""
	if len(pos) == 2 {
		file = pos[1]
	} else if baseVersion < 0 || (inputs == "") == (integration == "") {
		return errors.New("give a request file, or -base-version N with either -input REV... or -integration N")
	}
	r, err := loadRequest(file, key)
	if err != nil {
		return err
	}
	if baseVersion >= 0 {
		r.Body["baseChannelVersion"] = baseVersion
	}
	if integration != "" {
		v, err := integrationVersion(pos[0], integration)
		if err != nil {
			return err
		}
		r.Body["integrationVersion"] = v
		if file != "" {
			if err := rewriteJSON(file, r.Body); err != nil {
				return err
			}
		}
	}
	if inputs != "" {
		list := []any{}
		for _, s := range splitList(inputs) {
			list = append(list, s)
		}
		r.Body["inputs"] = list
	}
	keyNote(r)
	return labWrite("POST", labPath(pos[0], "/candidates"), r.Body, r)
}

func labValidate(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: unbottle lab validate <repo> <candidate>")
	}
	var out json.RawMessage
	if err := labCall("POST", labPath(args[0], "/candidates/"+url.PathEscape(args[1])+"/validate"), map[string]any{}, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labPromote(args []string) error {
	expected := -1
	pos, err := labFlags("lab promote", args, func(fs *flag.FlagSet) {
		fs.IntVar(&expected, "expected-version", -1, "the channel version you checked (refused if it moved)")
	})
	if err != nil {
		return err
	}
	if len(pos) != 2 || expected < 0 {
		return errors.New("usage: unbottle lab promote <repo> <candidate> -expected-version N")
	}
	repo, cand := pos[0], pos[1]
	var out map[string]any
	err = labCall("POST", labPath(repo, "/candidates/"+url.PathEscape(cand)+"/promote"), map[string]int{"expectedChannelVersion": expected}, &out)
	if err == nil {
		return printJSON(out)
	}
	// A retry after a lost answer finds the candidate already promoted: report that release
	// rather than a bare refusal. Anything else stays an error.
	var le *labError
	if !errors.As(err, &le) || le.Status != 409 {
		return err
	}
	var c struct {
		Status  string `json:"status"`
		Release string `json:"release"`
	}
	if labCall("GET", labPath(repo, "/candidates/"+url.PathEscape(cand)), nil, &c) != nil || c.Status != "promoted" || c.Release == "" {
		return err
	}
	var rel map[string]any
	if labCall("GET", labPath(repo, "/releases/"+url.PathEscape(c.Release)), nil, &rel) != nil {
		return err
	}
	return printJSON(map[string]any{"alreadyPromoted": true, "release": rel, "refusal": le})
}

func labExport(args []string) error {
	var outFile, format string
	pos, err := labFlags("lab export", args, func(fs *flag.FlagSet) {
		fs.StringVar(&outFile, "o", "", "new file to write (never overwritten)")
		fs.StringVar(&format, "format", "tar", "tar (source archive) or git-bundle")
	})
	if err != nil {
		return err
	}
	if len(pos) != 2 || outFile == "" {
		return errors.New("usage: unbottle lab export <repo> <release> -o FILE [-format tar|git-bundle]")
	}
	var path string
	switch format {
	case "tar":
		path = "/artifact"
	case "git-bundle", "bundle":
		path, format = "/git-bundle", "git-bundle"
	default:
		return fmt.Errorf("unknown -format %q: use tar or git-bundle", format)
	}
	resp, err := labDo("GET", labPath(pos[0], "/releases/"+url.PathEscape(pos[1])+path), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	h := sha256.New()
	n, err := writeNew(outFile, io.TeeReader(resp.Body, h))
	if err != nil {
		return err
	}
	sum := "sha256:" + hex.EncodeToString(h.Sum(nil))
	out := map[string]any{"release": pos[1], "format": format, "savedTo": outFile, "size": n, "sha256": sum}
	if want := resp.Header.Get("X-Unbottle-Artifact-SHA256"); want != "" {
		if !strings.EqualFold(strings.TrimPrefix(want, "sha256:"), strings.TrimPrefix(sum, "sha256:")) {
			os.Remove(outFile)
			return fmt.Errorf("downloaded archive doesn't match the server's checksum (%s, got %s); removed %s", want, sum, outFile)
		}
		out["verified"] = true
	}
	if c := resp.Header.Get("X-Unbottle-Git-Commit"); c != "" {
		out["gitCommit"] = c
	}
	return printJSON(out)
}

func labPolicyGet(args []string) error {
	version := -1
	pos, err := labFlags("lab policy get", args, func(fs *flag.FlagSet) { fs.IntVar(&version, "version", -1, "an earlier version") })
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: unbottle lab policy get <repo> [-version N]")
	}
	q := ""
	if version >= 0 {
		q = "?" + url.Values{"version": {strconv.Itoa(version)}}.Encode()
	}
	var out json.RawMessage
	if err := labCall("GET", labPath(pos[0], "/policy"+q), nil, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labPolicySet(args []string) error {
	expected := -1
	pos, err := labFlags("lab policy set", args, func(fs *flag.FlagSet) {
		fs.IntVar(&expected, "expected-version", -1, "the policy version you are replacing")
	})
	if err != nil {
		return err
	}
	if len(pos) != 2 || expected < 0 {
		return errors.New("usage: unbottle lab policy set <repo> <rules.json|-> -expected-version N")
	}
	var raw []byte
	if pos[1] == "-" {
		raw, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	} else {
		raw, err = os.ReadFile(pos[1])
	}
	if err != nil {
		return err
	}
	// Either a bare list of rules or {"rules": [...]}.
	var rules json.RawMessage
	var wrapped struct {
		Rules json.RawMessage `json:"rules"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && len(wrapped.Rules) > 0 {
		rules = wrapped.Rules
	} else if json.Valid(raw) {
		rules = raw
	} else {
		return errors.New("rules must be JSON: a list of rules or {\"rules\": [...]}")
	}
	var out json.RawMessage
	if err := labCall("PUT", labPath(pos[0], "/policy"), map[string]any{"expectedVersion": expected, "rules": rules}, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labEvents(args []string) error {
	var after, limit string
	pos, err := labFlags("lab events", args, func(fs *flag.FlagSet) {
		fs.StringVar(&after, "after", "", "cursor from a previous answer's next")
		fs.StringVar(&limit, "limit", "", "1..200")
	})
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: unbottle lab events <repo> [-after CURSOR] [-limit N]")
	}
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit != "" {
		q.Set("limit", limit)
	}
	path := labPath(pos[0], "/events")
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out json.RawMessage
	if err := labCall("GET", path, nil, &out); err != nil {
		return err
	}
	return printJSON(out)
}

// integrationVersion parses N, or reads the current development version for "current".
func integrationVersion(repo, v string) (int64, error) {
	if v != "current" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("development version %q: use a number or current", v)
		}
		return n, nil
	}
	var out struct {
		Integration *struct {
			Version int64 `json:"version"`
		} `json:"integration"`
	}
	if err := labCall("GET", labPath(repo, "/integration"), nil, &out); err != nil {
		return 0, err
	}
	if out.Integration == nil {
		return 0, errors.New("this server has no development integration")
	}
	return out.Integration.Version, nil
}

func labIntegration(args []string) error {
	var before string
	pos, err := labFlags("lab integration", args, func(fs *flag.FlagSet) { fs.StringVar(&before, "before", "", "older entries, below this version") })
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: unbottle lab integration <repo> [-before VERSION]")
	}
	q := ""
	if before != "" {
		q = "?" + url.Values{"before": {before}}.Encode()
	}
	var out json.RawMessage
	if err := labCall("GET", labPath(pos[0], "/integration"+q), nil, &out); err != nil {
		return err
	}
	return printJSON(out)
}

func labIntegrate(args []string) error {
	var key, revision string
	pos, err := labFlags("lab integrate", args, func(fs *flag.FlagSet) {
		fs.StringVar(&key, "key", "", "idempotency key")
		fs.StringVar(&revision, "revision", "", "the exact revision to integrate")
	})
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 || (len(pos) == 1) == (revision == "") {
		return errors.New("usage: unbottle lab integrate <repo> (<request.json> | -revision REV) [-key K]")
	}
	file := ""
	if len(pos) == 2 {
		file = pos[1]
	}
	r, err := loadRequest(file, key)
	if err != nil {
		return err
	}
	if revision != "" {
		r.Body["revision"] = revision
	}
	if s, _ := r.Body["revision"].(string); s == "" {
		return errors.New(`the request needs "revision"`)
	}
	keyNote(r)
	return labWrite("POST", labPath(pos[0], "/integrate"), r.Body, r)
}

func labRebase(args []string) error {
	var key, head, target string
	pos, err := labFlags("lab rebase", args, func(fs *flag.FlagSet) {
		fs.StringVar(&key, "key", "", "idempotency key (default: kept in the request file)")
		fs.StringVar(&head, "expected-head", "", `your workspace head ("current" reads it now)`)
		fs.StringVar(&target, "target", "", `development version to rebase onto ("current" reads it now)`)
	})
	if err != nil {
		return err
	}
	if len(pos) != 3 {
		return errors.New("usage: unbottle lab rebase <repo> <change> <request.json|-> [-key K] [-expected-head REV|current] [-target N|current]")
	}
	repo, change, file := pos[0], pos[1], pos[2]
	r, err := loadRequest(file, key)
	if err != nil {
		return err
	}
	if target != "" {
		if _, have := r.Body["targetIntegrationVersion"]; !have {
			v, err := integrationVersion(repo, target)
			if err != nil {
				return err
			}
			r.Body["targetIntegrationVersion"] = v
			if file != "-" {
				if err := rewriteJSON(file, r.Body); err != nil {
					return err
				}
			}
		}
	}
	if _, have := r.Body["targetIntegrationVersion"]; !have {
		return errors.New(`targetIntegrationVersion is required: put it in the request, or pass -target N (or "current")`)
	}
	if err := settleHead(r, file, head, repo, change); err != nil {
		return err
	}
	body, err := resolveResolutionFiles(r.Body)
	if err != nil {
		return err
	}
	keyNote(r)
	return labWrite("POST", labPath(repo, "/changes/"+url.PathEscape(change)+"/rebase"), body, r)
}

// resolveResolutionFiles turns {"choice": "custom", "file": path} into content, like
// resolveFiles does for save operations.
func resolveResolutionFiles(body map[string]any) (map[string]any, error) {
	raw, ok := body["resolutions"]
	if !ok {
		return body, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errors.New(`"resolutions" must be a list`)
	}
	tmp := map[string]any{"operations": list}
	out, err := resolveFiles(tmp)
	if err != nil {
		return nil, err
	}
	cp := make(map[string]any, len(body))
	for k, v := range body {
		cp[k] = v
	}
	cp["resolutions"] = out["operations"]
	return cp, nil
}
