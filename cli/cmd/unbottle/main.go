// Command unbottle is the CLI for Unbottle: open PRs from the current branch, attach media,
// and fetch agent-ready context. It talks to the Unbottle server over its REST API.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const usage = `unbottle — PR reviews with walkthroughs, video and diagrams

Usage:
  unbottle pr create [-title T] [-body B] [-base main] [-draft] [-no-github] [-reviewer a,b] [-label x]
  unbottle pr edit <id> [-add-reviewer a,org/team] [-remove-reviewer a] [-add-assignee a] [-remove-assignee a]
                    [-labels x,y] [-ready | -draft] [-base B]
  unbottle pr list [-state open|closed|merged|all]
  unbottle pr view <id>                         open in the browser
  unbottle pr context <id> [-since SHA] [-json] agent-ready context (markdown by default)
  unbottle pr comment <id> -body B [-file F -line N] [-reply-to C] [-pending]
  unbottle pr review <id> -approve | -request-changes | -comment [-body B] [-head SHA]
  unbottle pr status <id>                       reviews, checks and merge blockers
  unbottle pr merge <id> [-method squash|merge|rebase|fast-forward] [-head SHA] [-auto | -disable-auto]
                                                (merges exactly the head shown by pr status)
  unbottle pr propose-walkthrough <id> <file.json>  propose a reading order ({"rationale":..., "sections":[{"title","body","hunks":[ids]}]})
  unbottle media add <id> <file>... [-title T] [-group G] [-commit SHA]   upload videos, images or HTML
  unbottle media add -repo R -branch B|-github-pr N [-commit SHA] [-group G] <file>...   from CI
  unbottle diagram add <id> <steps.json>        add an animated diagram ({"title":..., "steps":[...]})
  unbottle repo add <owner/repo | url | path>
  unbottle repo create <name>                    (a repository hosted by Unbottle)
  unbottle repo push <name> [branch...]          (copy branches into it as a bundle; default: current)
  unbottle secrets list <repo>                   (secret files: names, sizes, who and when; never values)
  unbottle secrets history <repo> <path>
  unbottle secrets push <repo> [-dir D] <path>...
  unbottle secrets pull <repo> <dir> [-force] [path...]   (files readable by you only)
  unbottle secrets remove <repo> <path>...
  unbottle repo info <name>                      default branch, permission, protection, clone URL
  unbottle repo clone <name> [dir]               git clone over HTTP with this CLI as credential helper
  unbottle repo ls <name> [path] [-rev R]        list a directory at a branch, tag or commit
  unbottle repo cat <name> <path> [-rev R]       print a file
  unbottle repo log <name> [path] [-rev R] [-n N]  commit history
  unbottle auth git-credential get               Git credential helper (used by repo clone)
  unbottle auth login | logout | status         sign in through your browser (company account or GitHub)
  unbottle mcp                                  MCP server URL and client config for agents
  unbottle change <command> ...                 work on a change from a directory, without a clone (unbottle change help)
  unbottle check report|list ...                report and read what was found on an exact commit (unbottle check help)
  unbottle lab <command> ...                    experimental Continuous Lab, JSON output (unbottle lab help)

Environment:
  UNBOTTLE_URL    server address (default: saved by "auth login", else http://127.0.0.1:7420)
  UNBOTTLE_TOKEN  API token (default: saved by "auth login"); create one in Settings for CI
`

var cfg = loadConfig()
var base = strings.TrimRight(envOr("UNBOTTLE_URL", firstOf(cfg.URL, "http://127.0.0.1:7420")), "/")

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "lab" {
		if err := labMain(os.Args[2:]); err != nil {
			// Agents read the refusal as JSON on stdout; people read the message on stderr.
			var le *labError
			if errors.As(err, &le) {
				printJSON(le)
			} else {
				printJSON(map[string]string{"error": err.Error()})
			}
			fmt.Fprintln(os.Stderr, "unbottle:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "check" {
		for _, a := range os.Args[2:] {
			if a == "-json" || a == "--json" {
				chJSON = true
			}
		}
		if err := checkMain(os.Args[2:]); err != nil {
			changeFail(err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "change" {
		for _, a := range os.Args[2:] {
			if a == "-json" || a == "--json" {
				chJSON = true
			}
		}
		if err := changeMain(os.Args[2:]); err != nil {
			changeFail(err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "secrets" {
		if err := secretsMain(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "unbottle:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "mcp" {
		os.Args = append(os.Args, "")
	}
	if len(os.Args) < 3 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd := strings.TrimSpace(os.Args[1] + " " + os.Args[2])
	args := os.Args[3:]
	var err error
	switch cmd {
	case "mcp":
		err = mcpInfo()
	case "pr create":
		err = prCreate(args)
	case "pr list":
		err = prList(args)
	case "pr view":
		err = prView(args)
	case "pr context":
		err = prContext(args)
	case "pr comment":
		err = prComment(args)
	case "pr review":
		err = prReview(args)
	case "pr edit":
		err = prEdit(args)
	case "pr status":
		err = prStatus(args)
	case "pr merge":
		err = prMerge(args)
	case "pr propose-walkthrough":
		err = proposeWalkthrough(args)
	case "media add":
		err = mediaAdd(args)
	case "diagram add":
		err = diagramAdd(args)
	case "repo add":
		err = repoAdd(args)
	case "repo create":
		err = repoCreate(args)
	case "repo push":
		err = repoPush(args)
	case "auth login":
		err = authLogin(args)
	case "repo info":
		err = repoInfo(args)
	case "repo clone":
		err = repoClone(args)
	case "repo ls":
		err = repoLs(args)
	case "repo cat":
		err = repoCat(args)
	case "repo log":
		err = repoLog(args)
	case "auth git-credential":
		err = gitCredential(args)
	case "auth logout":
		err = authLogout(args)
	case "auth status":
		err = authStatus(args)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "unbottle:", err)
		os.Exit(1)
	}
}

type repo struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Native      bool   `json:"native"`
	Source      string `json:"source"`
	GitHubOwner string `json:"githubOwner"`
	GitHubRepo  string `json:"githubRepo"`
}

type pr struct {
	ID           int64  `json:"id"`
	Repo         string `json:"repo"`
	Title        string `json:"title"`
	Author       string `json:"author"`
	State        string `json:"state"`
	HeadRef      string `json:"headRef"`
	BaseRef      string `json:"baseRef"`
	GitHubNumber int    `json:"githubNumber"`
	GitHubURL    string `json:"githubUrl"`
	UpdatedAt    string `json:"updatedAt"`
}

func prCreate(args []string) error {
	fs := flag.NewFlagSet("pr create", flag.ExitOnError)
	title := fs.String("title", "", "PR title (default: last commit subject)")
	body := fs.String("body", "", "PR description (default: last commit body)")
	baseRef := fs.String("base", "", "base branch (default: origin's default branch)")
	draft := fs.Bool("draft", false, "open as draft on GitHub")
	noGH := fs.Bool("no-github", false, "create in Unbottle only")
	reviewers := fs.String("reviewer", "", "comma-separated reviewers (users or org/team)")
	labels := fs.String("label", "", "comma-separated labels")
	fs.Parse(args)

	branch, err := git("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch == "HEAD" {
		return errors.New("not on a branch")
	}
	r, remoteName, err := findRepo()
	if err != nil {
		return err
	}
	// The server reads the branch from GitHub, or from its own copy for a hosted
	// repository, so it must be pushed and up to date.
	local, _ := git("rev-parse", "HEAD")
	remote, err := git("rev-parse", "--verify", "--quiet", "refs/remotes/"+remoteName+"/"+branch)
	if (r.GitHubOwner != "" || r.Native) && (err != nil || remote != local) {
		return fmt.Errorf("branch %s isn't pushed (or is behind); run: git push -u %s %s", branch, remoteName, branch)
	}
	if *baseRef == "" {
		if b, err := git("symbolic-ref", "--short", "refs/remotes/"+remoteName+"/HEAD"); err == nil {
			*baseRef = strings.TrimPrefix(b, remoteName+"/")
		} else {
			*baseRef = "main"
		}
	}
	if *title == "" {
		*title, _ = git("log", "-1", "--format=%s")
		if *body == "" {
			*body, _ = git("log", "-1", "--format=%b")
		}
	}
	var out pr
	err = call("POST", "/api/prs", map[string]any{
		"repo": r.Name, "title": *title, "body": *body, "baseRef": *baseRef, "headRef": branch,
		"publish": !*noGH && r.GitHubOwner != "", "draft": *draft,
		"reviewers": splitList(*reviewers), "labels": splitList(*labels),
	}, &out)
	if err != nil {
		return err
	}
	fmt.Printf("Created PR %d: %s\n  %s/prs/%d\n", out.ID, out.Title, base, out.ID)
	if out.GitHubURL != "" {
		fmt.Printf("  %s\n", out.GitHubURL)
	} else if !*noGH && r.GitHubOwner != "" {
		fmt.Println("  Opening it on GitHub in the background (see the PR page for progress).")
	}
	fmt.Println("Next: add a walkthrough in the UI, or `unbottle media add` a recording.")
	return nil
}

// findRepo matches the working copy to a registered repo by remote (preferring "unbottle"
// for hosted repos, then "origin"), then by local path. Returns the matched remote name.
func findRepo() (repo, string, error) {
	var repos []repo
	if err := call("GET", "/api/repos", nil, &repos); err != nil {
		return repo{}, "", err
	}
	top, _ := git("rev-parse", "--show-toplevel")
	var lastOwner, lastName string
	for _, rname := range []string{"unbottle", "origin"} {
		remote, err := git("remote", "get-url", rname)
		if err != nil || remote == "" {
			continue
		}
		if id, ok := nativeRemoteID(remote, base); ok {
			// A clone of a repository hosted by this server (unbottle repo clone): its stable ID.
			for _, r := range repos {
				if r.ID == id && r.Native {
					return r, rname, nil
				}
			}
			return repo{}, "", fmt.Errorf("%s is repository %d on %s, which you can't see in this workspace", rname, id, base)
		}
		owner, name := parseRemote(remote)
		if owner != "" {
			lastOwner, lastName = owner, name
			for _, r := range repos {
				if strings.EqualFold(r.GitHubOwner, owner) && strings.EqualFold(r.GitHubRepo, name) {
					return r, rname, nil
				}
			}
		}
	}
	for _, r := range repos {
		if top != "" && r.Source == top {
			return r, "origin", nil
		}
	}
	hint := top
	if lastOwner != "" {
		hint = lastOwner + "/" + lastName
	}
	return repo{}, "", fmt.Errorf("this repository isn't registered in Unbottle; run: unbottle repo add %s", hint)
}

// nativeRemoteID recognises this server's Git URL for a hosted repository,
// <base>/git/<id>.git (or without .git): same scheme, host and port as the configured
// server, exactly that path, a canonical numeric ID, and no query or fragment. Any
// other host, or a look-alike path, is not matched.
func nativeRemoteID(remote, server string) (int64, bool) {
	r, err := url.Parse(strings.TrimSpace(remote))
	if err != nil || r.RawQuery != "" || r.Fragment != "" || r.Opaque != "" {
		return 0, false
	}
	b, err := url.Parse(server)
	if err != nil || b.Host == "" || !strings.EqualFold(r.Scheme, b.Scheme) || !strings.EqualFold(r.Host, b.Host) {
		return 0, false
	}
	seg, ok := strings.CutPrefix(r.Path, strings.TrimRight(b.Path, "/")+"/git/")
	if !ok {
		return 0, false
	}
	seg = strings.TrimSuffix(strings.TrimSuffix(seg, "/"), ".git")
	if seg == "" || seg[0] == '0' || len(seg) > 18 || strings.Trim(seg, "0123456789") != "" {
		return 0, false
	}
	id, err := strconv.ParseInt(seg, 10, 64)
	return id, err == nil && id > 0
}

func parseRemote(u string) (string, string) {
	u = strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(u), "/"), ".git")
	for _, p := range []string{"git@github.com:", "ssh://git@github.com/"} {
		if strings.HasPrefix(u, p) {
			if parts := strings.Split(strings.TrimPrefix(u, p), "/"); len(parts) == 2 && parts[0] != "" && parts[1] != "" {
				return parts[0], parts[1]
			}
		}
	}
	if parsed, err := url.Parse(u); err == nil && (strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "http")) && strings.EqualFold(parsed.Host, "github.com") {
		if parts := strings.Split(strings.Trim(parsed.Path, "/"), "/"); len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0], parts[1]
		}
	}
	return "", ""
}

func prList(args []string) error {
	fs := flag.NewFlagSet("pr list", flag.ExitOnError)
	state := fs.String("state", "open", "open|closed|merged|all")
	fs.Parse(args)
	var prs []pr
	if err := call("GET", "/api/prs?state="+url.QueryEscape(*state), nil, &prs); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tREPO\tTITLE\tAUTHOR\tBRANCH\tGITHUB")
	for _, p := range prs {
		gh := ""
		if p.GitHubNumber > 0 {
			gh = "#" + strconv.Itoa(p.GitHubNumber)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", p.ID, p.Repo, p.Title, p.Author, p.HeadRef, gh)
	}
	return tw.Flush()
}

func prView(args []string) error {
	id, _, err := idArg(args, "pr view")
	if err != nil {
		return err
	}
	u := base + "/prs/" + id
	fmt.Println(u)
	openBrowser(u)
	return nil
}

func prContext(args []string) error {
	id, rest, err := idArg(args, "pr context")
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("pr context", flag.ExitOnError)
	since := fs.String("since", "", "only changes after this revision")
	asJSON := fs.Bool("json", false, "structured JSON instead of markdown")
	gen := fs.Bool("generated", false, "include generated files")
	fs.Parse(rest)
	q := url.Values{}
	if !*asJSON {
		q.Set("format", "markdown")
	}
	if *since != "" {
		q.Set("since", *since)
	}
	if *gen {
		q.Set("generated", "1")
	}
	resp, err := do("GET", fmt.Sprintf("/api/prs/%s/agent-context?%s", id, q.Encode()), nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

func prComment(args []string) error {
	id, rest, err := idArg(args, "pr comment")
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("pr comment", flag.ExitOnError)
	body := fs.String("body", "", "comment text (use - to read stdin)")
	file := fs.String("file", "", "file path for a line comment")
	line := fs.Int("line", 0, "line number in the new version")
	replyTo := fs.Int64("reply-to", 0, "reply to this comment id")
	pending := fs.Bool("pending", false, "add to your review instead of posting now")
	fs.Parse(rest)
	if *body == "-" {
		b, _ := io.ReadAll(os.Stdin)
		*body = string(b)
	}
	if strings.TrimSpace(*body) == "" {
		return errors.New("-body is required")
	}
	var out struct {
		ID        int64      `json:"id"`
		GitHubURL string     `json:"githubUrl"`
		Sync      *syncState `json:"sync"`
	}
	if err := call("POST", "/api/prs/"+id+"/comments", map[string]any{"body": *body, "filePath": *file, "line": *line, "parentId": *replyTo, "pending": *pending}, &out); err != nil {
		return err
	}
	fmt.Printf("Comment %d saved%s\n", out.ID, out.Sync.describe(out.GitHubURL))
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimPrefix(strings.TrimSpace(x), "@"); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func prEdit(args []string) error {
	id, rest, err := idArg(args, "pr edit")
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("pr edit", flag.ExitOnError)
	addR := fs.String("add-reviewer", "", "request reviews (users or org/team)")
	rmR := fs.String("remove-reviewer", "", "remove review requests")
	addA := fs.String("add-assignee", "", "assign")
	rmA := fs.String("remove-assignee", "", "unassign")
	labels := fs.String("labels", "\x00", "replace labels (comma-separated; empty clears)")
	ready := fs.Bool("ready", false, "mark ready for review")
	draft := fs.Bool("draft", false, "convert to draft")
	baseRef := fs.String("base", "", "change the base branch")
	fs.Parse(rest)
	body := map[string]any{
		"addReviewers": splitList(*addR), "removeReviewers": splitList(*rmR),
		"addAssignees": splitList(*addA), "removeAssignees": splitList(*rmA), "baseRef": *baseRef,
	}
	if *labels != "\x00" {
		l := splitList(*labels)
		if l == nil {
			l = []string{}
		}
		body["labels"] = l
	}
	if *ready || *draft {
		body["draft"] = *draft
	}
	var meta struct {
		Reviewers     []string `json:"reviewers"`
		TeamReviewers []string `json:"teamReviewers"`
		Assignees     []string `json:"assignees"`
		Labels        []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Draft   bool   `json:"draft"`
		BaseRef string `json:"baseRef"`
	}
	if err := call("PATCH", "/api/prs/"+id+"/meta", body, &meta); err != nil {
		return err
	}
	var ls []string
	for _, l := range meta.Labels {
		ls = append(ls, l.Name)
	}
	fmt.Printf("Reviewers: %s\nAssignees: %s\nLabels:    %s\nDraft:     %v\nBase:      %s\n",
		strings.Join(append(meta.Reviewers, meta.TeamReviewers...), ", "), strings.Join(meta.Assignees, ", "), strings.Join(ls, ", "), meta.Draft, meta.BaseRef)
	return nil
}

func prReview(args []string) error {
	id, rest, err := idArg(args, "pr review")
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("pr review", flag.ExitOnError)
	approve := fs.Bool("approve", false, "approve")
	changes := fs.Bool("request-changes", false, "request changes")
	fs.Bool("comment", false, "comment without a verdict (default)")
	body := fs.String("body", "", "review summary (use - to read stdin)")
	head := fs.String("head", "", "commit SHA reviewed (defaults to current PR head)")
	fs.Parse(rest)
	if *body == "-" {
		b, _ := io.ReadAll(os.Stdin)
		*body = string(b)
	}
	event := "COMMENT"
	if *approve {
		event = "APPROVE"
	}
	if *changes {
		event = "REQUEST_CHANGES"
	}
	headSHA := strings.TrimSpace(*head)
	if headSHA == "" {
		var cur struct {
			HeadSHA string `json:"headSha"`
		}
		if err := call("GET", "/api/prs/"+id, nil, &cur); err != nil {
			return err
		}
		headSHA = cur.HeadSHA
	}
	payload := map[string]string{"event": event, "body": *body}
	if headSHA != "" {
		payload["headSha"] = headSHA
	}
	var out struct {
		State     string     `json:"state"`
		GitHubURL string     `json:"githubUrl"`
		Sync      *syncState `json:"sync"`
	}
	if err := call("POST", "/api/prs/"+id+"/reviews", payload, &out); err != nil {
		return err
	}
	fmt.Printf("Review submitted: %s%s\n", out.State, out.Sync.describe(out.GitHubURL))
	return nil
}

// syncState is how far a saved change has got to GitHub (see the server's SyncState).
type syncState struct {
	State string `json:"state"`
	Error string `json:"error"`
}

func (s *syncState) describe(url string) string {
	switch {
	case url != "":
		return " " + url
	case s == nil || s.State == "local":
		return " in Unbottle"
	case s.State == "blocked":
		return " in Unbottle; not copied to GitHub: " + s.Error
	case s.State == "synced":
		return " and synced to GitHub"
	}
	return " in Unbottle; copying to GitHub in the background"
}

func prStatus(args []string) error {
	id, _, err := idArg(args, "pr status")
	if err != nil {
		return err
	}
	var st struct {
		Reviewers []struct {
			User  string `json:"user"`
			State string `json:"state"`
			Stale bool   `json:"stale"`
		} `json:"reviewers"`
		Checks []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			URL        string `json:"url"`
		} `json:"checks"`
		Blockers   []string `json:"blockers"`
		CanMerge   bool     `json:"canMerge"`
		Unresolved int      `json:"unresolved"`
		HeadSHA    string   `json:"headSha"`
		Native     *struct {
			RequiredChecks []requiredCheckIn `json:"requiredChecks"`
		} `json:"native"`
	}
	if err := call("GET", "/api/prs/"+id+"/status", nil, &st); err != nil {
		return err
	}
	if st.HeadSHA != "" {
		fmt.Printf("Head: %s\n", st.HeadSHA)
	}
	fmt.Println("Reviews:")
	if len(st.Reviewers) == 0 {
		fmt.Println("  none yet")
	}
	for _, r := range st.Reviewers {
		stale := ""
		if r.Stale {
			stale = " (older push)"
		}
		fmt.Printf("  %-20s %s%s\n", r.User, strings.ToLower(strings.ReplaceAll(r.State, "_", " ")), stale)
	}
	if len(st.Checks) > 0 {
		fmt.Println("Checks:")
		for _, c := range st.Checks {
			res := c.Conclusion
			if c.Status != "completed" {
				res = c.Status
			}
			fmt.Printf("  %-30s %-12s %s\n", c.Name, res, c.URL)
		}
	}
	if st.Native != nil && len(st.Native.RequiredChecks) > 0 {
		fmt.Println("Required checks:")
		for _, c := range st.Native.RequiredChecks {
			fmt.Printf("  %s\n", requiredCheckLine(c))
		}
	}
	fmt.Printf("Unresolved threads: %d\n", st.Unresolved)
	for _, b := range st.Blockers {
		fmt.Printf("Blocker: %s\n", b)
	}
	if st.CanMerge && len(st.Blockers) == 0 {
		fmt.Println("Ready to merge.")
	}
	return nil
}

func prMerge(args []string) error {
	id, rest, err := idArg(args, "pr merge")
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("pr merge", flag.ExitOnError)
	method := fs.String("method", "squash", "squash | merge | rebase (GitHub) | fast-forward (hosted by Unbottle)")
	head := fs.String("head", "", "expected head SHA to merge (from pr status)")
	auto := fs.Bool("auto", false, "let GitHub merge once requirements pass")
	noAuto := fs.Bool("disable-auto", false, "turn auto-merge off")
	fs.Parse(rest)
	if *auto && *noAuto {
		return errors.New("pass either -auto or -disable-auto, not both")
	}
	headSHA := strings.TrimSpace(*head)
	if (*auto || !*noAuto) && headSHA == "" {
		var cur struct {
			HeadSHA string `json:"headSha"`
		}
		if err := call("GET", "/api/prs/"+id, nil, &cur); err != nil {
			return err
		}
		headSHA = cur.HeadSHA
	}
	if *auto || *noAuto {
		var am struct {
			Enabled   bool   `json:"enabled"`
			Method    string `json:"method"`
			EnabledBy string `json:"enabledBy"`
		}
		payload := map[string]any{"enabled": *auto, "method": *method}
		if *auto && headSHA != "" {
			payload["expectedHeadSha"] = headSHA
		}
		if err := call("PUT", "/api/prs/"+id+"/auto-merge", payload, &am); err != nil {
			return err
		}
		if am.Enabled {
			fmt.Printf("Auto-merge (%s) enabled; GitHub merges when reviews and checks pass\n", strings.ToLower(am.Method))
		} else {
			fmt.Println("Auto-merge disabled")
		}
		return nil
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := call("POST", "/api/prs/"+id+"/merge", map[string]string{"method": *method, "expectedHeadSha": headSHA}, &out); err != nil {
		return err
	}
	fmt.Printf("Merged as %s\n", out.SHA)
	return nil
}

func proposeWalkthrough(args []string) error {
	id, rest, err := idArg(args, "pr propose-walkthrough")
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return errors.New("usage: unbottle pr propose-walkthrough <id> <file.json>  (use - for stdin)")
	}
	var b []byte
	if rest[0] == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(rest[0])
	}
	if err != nil {
		return err
	}
	var in json.RawMessage = b
	var out struct {
		Proposal struct {
			ID int64 `json:"id"`
		} `json:"proposal"`
		Dropped    []string `json:"dropped"`
		Unassigned int      `json:"unassigned"`
	}
	if err := call("POST", "/api/prs/"+id+"/walkthrough/proposals", in, &out); err != nil {
		return err
	}
	fmt.Printf("Proposal %d saved; the author can preview and accept it at %s/prs/%s\n", out.Proposal.ID, base, id)
	if len(out.Dropped) > 0 {
		fmt.Printf("Dropped %d unknown or repeated hunk ID(s): %s\n", len(out.Dropped), strings.Join(out.Dropped, ", "))
	}
	if out.Unassigned > 0 {
		fmt.Printf("%d hunk(s) not placed in any section; they'll show under \"Other changes\".\n", out.Unassigned)
	}
	return nil
}

// mcpInfo prints the endpoint and a config snippet. The token is the one the CLI uses;
// a dedicated token from Settings → API tokens is better for long-lived agent configs.
func mcpInfo() error {
	u := base + "/mcp"
	tok := envOr("UNBOTTLE_TOKEN", cfg.tokenFor(base))
	shown := tok
	if shown == "" {
		shown = "<UNBOTTLE_API_TOKEN>"
	}
	type server struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	enc.Encode(map[string]any{
		"mcpServers": map[string]server{"unbottle": {"http", u, map[string]string{"Authorization": "Bearer " + shown}}},
	})
	cfgJSON := strings.TrimSpace(buf.String())
	fmt.Printf("MCP endpoint (Streamable HTTP): %s\n\n", u)
	fmt.Printf("Client config (Claude Code .mcp.json, Cursor, VS Code and most others accept this shape):\n\n%s\n\n", cfgJSON)
	fmt.Printf("Claude Code CLI:\n\n  claude mcp add --transport http unbottle %s --header \"Authorization: Bearer %s\"\n\n", u, shown)
	if tok == "" {
		fmt.Println("No token found: run `unbottle auth login`, or create one under Settings → API tokens.")
	} else {
		fmt.Println("This is your CLI token. For a long-lived agent, create a dedicated one under Settings → API tokens.")
	}
	return nil
}

// mediaAdd uploads to an Unbottle PR by id, or (for CI, which doesn't know the id) to the PR
// for a branch or GitHub PR number in a repository.
func mediaAdd(args []string) error {
	fs := flag.NewFlagSet("media add", flag.ExitOnError)
	title := fs.String("title", "", "title (default: file name)")
	group := fs.String("group", "", `group uploads together, e.g. "playwright run 123"`)
	commit := fs.String("commit", "", "commit the media was produced for (default: the PR head)")
	repoName := fs.String("repo", "", "Unbottle repository name (instead of a PR id)")
	branch := fs.String("branch", "", "with -repo: the PR's head branch")
	ghPR := fs.Int("github-pr", 0, "with -repo: the GitHub PR number")
	var files []string
	// Allow flags before or after the PR id and file names.
	rest := args
	for len(rest) > 0 {
		fs.Parse(rest)
		rest = fs.Args()
		if len(rest) > 0 {
			files = append(files, rest[0])
			rest = rest[1:]
		}
	}
	var path string
	q := url.Values{}
	if *repoName != "" {
		switch {
		case *ghPR > 0:
			q.Set("pr", strconv.Itoa(*ghPR))
		case *branch != "":
			q.Set("branch", *branch)
		default:
			return errors.New("-repo needs -branch or -github-pr")
		}
		path = "/api/repos/" + url.PathEscape(*repoName) + "/media"
	} else {
		if len(files) == 0 {
			return errors.New("usage: unbottle media add <id> <file>... | unbottle media add -repo R -branch B|-github-pr N <file>...")
		}
		if _, err := strconv.Atoi(files[0]); err != nil {
			return fmt.Errorf("invalid PR id %q (or pass -repo with -branch or -github-pr)", files[0])
		}
		path = "/api/prs/" + files[0] + "/media"
		files = files[1:]
	}
	if *commit != "" {
		q.Set("commit", *commit)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	if len(files) == 0 {
		return errors.New("no files to upload")
	}
	for _, f := range files {
		if err := upload(path, f, *title, *group); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
	}
	return nil
}

// upload streams the file through a pipe so large recordings never sit in memory.
func upload(path, file, title, group string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		if title != "" {
			mw.WriteField("title", title)
		}
		if group != "" {
			mw.WriteField("group", group)
		}
		part, err := mw.CreateFormFile("file", filepath.Base(file))
		if err == nil {
			_, err = io.Copy(part, f)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	resp, err := do("POST", path, pr, mw.FormDataContentType())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out []struct {
		ID     int64  `json:"id"`
		Kind   string `json:"kind"`
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("decode upload response: %w", err)
	}
	for _, m := range out {
		fmt.Printf("Uploaded %s as %s %d (%s)\n", filepath.Base(file), m.Kind, m.ID, m.Status)
	}
	return nil
}

func diagramAdd(args []string) error {
	id, rest, err := idArg(args, "diagram add")
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return errors.New("usage: unbottle diagram add <id> <steps.json>")
	}
	b, err := os.ReadFile(rest[0])
	if err != nil {
		return err
	}
	var in json.RawMessage = b
	var out struct {
		ID int64 `json:"id"`
	}
	if err := call("POST", "/api/prs/"+id+"/diagrams", in, &out); err != nil {
		return err
	}
	fmt.Printf("Diagram %d added\n", out.ID)
	return nil
}

func repoAdd(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: unbottle repo add <owner/repo | url | path>")
	}
	src := args[0]
	if st, err := os.Stat(src); err == nil && st.IsDir() {
		src, _ = filepath.Abs(src)
	}
	var out repo
	if err := call("POST", "/api/repos", map[string]string{"source": src}, &out); err != nil {
		return err
	}
	fmt.Printf("Added %s (%s)\n", out.Name, out.Source)
	return nil
}

func repoCreate(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: unbottle repo create <name>")
	}
	var out repo
	if err := call("POST", "/api/repos/native", map[string]string{"name": args[0]}, &out); err != nil {
		return err
	}
	fmt.Printf("Created %s, hosted by Unbottle. Copy branches into it with: unbottle repo push %s main <branch>\n", out.Name, out.Name)
	return nil
}

// repoPush copies branches of the current checkout into a repository hosted by Unbottle,
// as a git bundle (like a forced push of those branches).
func repoPush(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: unbottle repo push <name> [branch...]")
	}
	name, branches := args[0], args[1:]
	if len(branches) == 0 {
		b, err := git("rev-parse", "--abbrev-ref", "HEAD")
		if err != nil || b == "HEAD" {
			return errors.New("not on a branch; name the branches to push")
		}
		branches = []string{b}
	}
	dir, err := os.MkdirTemp("", "unbottle-bundle-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "push.bundle")
	cmd := exec.Command("git", append([]string{"bundle", "create", "--quiet", file}, branches...)...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git bundle create: %w", err)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	resp, err := do("POST", "/api/repos/"+url.PathEscape(name)+"/bundle", f, "application/octet-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		Branches  []string `json:"branches"`
		Refreshed int      `json:"refreshed"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	fmt.Printf("Pushed %s to %s; %d open PR(s) updated\n", strings.Join(out.Branches, ", "), name, out.Refreshed)
	return nil
}

func idArg(args []string, cmd string) (string, []string, error) {
	if len(args) < 1 {
		return "", nil, fmt.Errorf("usage: unbottle %s <id>", cmd)
	}
	if _, err := strconv.Atoi(args[0]); err != nil {
		return "", nil, fmt.Errorf("invalid PR id %q", args[0])
	}
	return args[0], args[1:], nil
}

func call(method, path string, in, out any) error {
	var body io.Reader
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	resp, err := do(method, path, body, ct)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

var cliHTTP = &http.Client{Timeout: 2 * time.Minute}

func do(method, path string, body io.Reader, ct string) (*http.Response, error) {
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
	resp, err := cliHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach Unbottle at %s (set UNBOTTLE_URL): %w", base, err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, fmt.Errorf("not signed in to %s; run: unbottle auth login", base)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var e struct {
			Error string `json:"error"`
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return nil, errors.New(e.Error)
		}
		return nil, fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	return resp, nil
}

func git(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	return strings.TrimSpace(string(out)), err
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
