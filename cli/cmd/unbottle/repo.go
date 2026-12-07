package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
)

// Repository browsing, cloning and the Git credential helper for repositories hosted by
// Unbottle. Tokens are never put in a URL, on a command line or in a Git config file: Git
// asks `unbottle auth git-credential` for them when it needs them.

type repoDetail struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Native        bool   `json:"native"`
	Description   string `json:"description"`
	DefaultBranch string `json:"defaultBranch"`
	Empty         bool   `json:"empty"`
	ReadOnly      bool   `json:"readOnly"`
	Permission    string `json:"permission"`
	GitHubURL     string `json:"githubUrl"`
	Head          *struct {
		ID string `json:"id"`
	} `json:"head"`
	Clone struct {
		HTTP    *string `json:"http"`
		Enabled bool    `json:"enabled"`
	} `json:"clone"`
	Protections []struct {
		Pattern            string `json:"pattern"`
		RequirePullRequest bool   `json:"requirePullRequest"`
		RequiredApprovals  int    `json:"requiredApprovals"`
	} `json:"protections"`
}

// splitFlags separates "-rev R" (or -rev=R) from positional arguments in any order.
// Unknown flags and missing values return an error instead of being treated as positional args.
func splitFlags(args []string, valued ...string) (map[string]string, []string, error) {
	flags := map[string]string{}
	var pos []string
	afterDashDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDashDash {
			pos = append(pos, a)
			continue
		}
		if a == "--" {
			afterDashDash = true
			continue
		}
		matched := false
		for _, f := range valued {
			for _, p := range []string{"-" + f, "--" + f} {
				if a == p {
					if i+1 >= len(args) {
						return nil, nil, fmt.Errorf("flag %s requires a value", a)
					}
					flags[f], matched = args[i+1], true
					i++
					break
				} else if v, ok := strings.CutPrefix(a, p+"="); ok {
					flags[f], matched = v, true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			if strings.HasPrefix(a, "-") && a != "-" {
				return nil, nil, fmt.Errorf("unknown flag %s", a)
			}
			pos = append(pos, a)
		}
	}
	return flags, pos, nil
}

func repoPath(name, rest string) string { return "/api/repos/" + url.PathEscape(name) + rest }

func repoInfo(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: unbottle repo info <name>")
	}
	var d repoDetail
	if err := call("GET", repoPath(args[0], ""), nil, &d); err != nil {
		return err
	}
	fmt.Printf("%s (repository %d)\n", d.Name, d.ID)
	if d.Description != "" {
		fmt.Println(d.Description)
	}
	switch {
	case d.Native:
		fmt.Println("Hosted by Unbottle")
	case d.GitHubURL != "":
		fmt.Printf("Mirror of %s (read-only here)\n", d.GitHubURL)
	}
	head := "none yet"
	if d.Head != nil {
		head = d.Head.ID
	}
	fmt.Printf("Default branch: %s at %s\nYour permission: %s\n", d.DefaultBranch, head, d.Permission)
	if d.Clone.HTTP != nil {
		fmt.Printf("Clone: %s\n       (or: unbottle repo clone %s)\n", *d.Clone.HTTP, d.Name)
	}
	for _, p := range d.Protections {
		req := ""
		if p.RequirePullRequest {
			req = fmt.Sprintf(", pull requests with %d approval(s)", p.RequiredApprovals)
		}
		fmt.Printf("Protected: %s%s\n", p.Pattern, req)
	}
	return nil
}

// shellQuote quotes s for the POSIX shell Git runs "!" credential helpers with.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func repoClone(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New("usage: unbottle repo clone <name> [dir]")
	}
	var d repoDetail
	if err := call("GET", repoPath(args[0], ""), nil, &d); err != nil {
		return err
	}
	if d.Clone.HTTP == nil {
		if !d.Native {
			return fmt.Errorf("%s is a mirror of %s; clone it from there", d.Name, d.GitHubURL)
		}
		return errors.New("this server doesn't offer Git over HTTP")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	u, _ := url.Parse(*d.Clone.HTTP)
	scope := u.Scheme + "://" + u.Host
	helper := "!" + shellQuote(exe) + " auth git-credential"
	gitArgs := []string{"clone",
		"-c", "credential." + scope + ".helper=",
		"-c", "credential." + scope + ".helper=" + helper,
		*d.Clone.HTTP}
	if len(args) == 2 {
		gitArgs = append(gitArgs, args[1])
	} else {
		gitArgs = append(gitArgs, d.Name)
	}
	cmd := exec.Command("git", gitArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// gitCredential answers Git's credential helper protocol for this Unbottle server only:
// username "unbottle" and the saved API token as the password.
func gitCredential(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: unbottle auth git-credential get|store|erase (called by git)")
	}
	in := map[string]string{}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		l := sc.Text()
		if l == "" {
			break
		}
		if k, v, ok := strings.Cut(l, "="); ok {
			in[k] = v
		}
	}
	if args[0] != "get" {
		return nil // nothing is stored by this helper
	}
	b, err := url.Parse(base)
	if err != nil || !strings.EqualFold(in["protocol"], b.Scheme) || !strings.EqualFold(in["host"], b.Host) {
		return nil
	}
	tok := envOr("UNBOTTLE_TOKEN", cfg.tokenFor(base))
	if tok == "" {
		return nil
	}
	fmt.Printf("username=unbottle\npassword=%s\n", tok)
	return nil
}

type treeOut struct {
	Revision struct {
		ID string `json:"id"`
	} `json:"revision"`
	Entries []struct {
		Name string `json:"name"`
		Type string `json:"type"`
		Size *int64 `json:"size"`
	} `json:"entries"`
	Truncated bool `json:"truncated"`
}

func repoLs(args []string) error {
	flags, pos, err := splitFlags(args, "rev")
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: unbottle repo ls <name> [path] [-rev R]")
	}
	q := url.Values{}
	q.Set("revision", flags["rev"])
	if len(pos) == 2 {
		q.Set("path", pos[1])
	}
	var t treeOut
	if err := call("GET", repoPath(pos[0], "/tree?"+q.Encode()), nil, &t); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	for _, e := range t.Entries {
		size := ""
		if e.Size != nil {
			size = fmt.Sprint(*e.Size)
		}
		name := e.Name
		if e.Type == "tree" {
			name += "/"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", e.Type, size, name)
	}
	tw.Flush()
	if t.Truncated {
		fmt.Fprintln(os.Stderr, "(listing truncated)")
	}
	fmt.Fprintf(os.Stderr, "at %s\n", t.Revision.ID)
	return nil
}

func repoCat(args []string) error {
	flags, pos, err := splitFlags(args, "rev")
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New("usage: unbottle repo cat <name> <path> [-rev R]")
	}
	q := url.Values{}
	q.Set("revision", flags["rev"])
	q.Set("path", pos[1])
	resp, err := do("GET", repoPath(pos[0], "/raw?"+q.Encode()), nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

func repoLog(args []string) error {
	flags, pos, err := splitFlags(args, "rev", "n")
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: unbottle repo log <name> [path] [-rev R] [-n N]")
	}
	q := url.Values{}
	q.Set("revision", flags["rev"])
	if len(pos) == 2 {
		q.Set("path", pos[1])
	}
	if n := flags["n"]; n != "" {
		q.Set("limit", n)
	}
	var out struct {
		Commits []struct {
			SHA        string `json:"sha"`
			AuthorName string `json:"authorName"`
			AuthorDate string `json:"authorDate"`
			Subject    string `json:"subject"`
		} `json:"commits"`
		NextCursor *string `json:"nextCursor"`
	}
	if err := call("GET", repoPath(pos[0], "/history?"+q.Encode()), nil, &out); err != nil {
		return err
	}
	for _, c := range out.Commits {
		fmt.Printf("%.12s  %-10.10s  %-20.20s  %s\n", c.SHA, c.AuthorDate, c.AuthorName, c.Subject)
	}
	if out.NextCursor != nil {
		fmt.Fprintln(os.Stderr, "(more: use -n to show more)")
	}
	return nil
}
