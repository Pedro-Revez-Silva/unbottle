package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

const checkUsage = `unbottle check — report and read what was found on an exact commit (add -json for JSON output)

  unbottle check report -name N -status running|passed|failed|neutral|skipped
                        [-repo R -commit SHA | -dir D] [-summary S] [-details T | -details-file F]
                        [-url U] [-agent A] [-annotations F.json] [-started T] [-finished T]
  unbottle check list   [-repo R -commit SHA | -repo R -pr N | -dir D]

Inside a change directory (or with -dir) the repository, the server and the commit default to
that directory's change and the head it reflects.
`

type checkTarget struct {
	api     *chAPI
	repo    string
	commit  string
	change  string
	dirHead string
}

func checkMain(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" {
		fmt.Fprint(os.Stderr, checkUsage)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "report":
		return checkReportCmd(ctx, args[1:])
	case "list":
		return checkListCmd(ctx, args[1:])
	}
	fmt.Fprint(os.Stderr, checkUsage)
	return fmt.Errorf("unknown command %q", args[0])
}

func enclosingChangeDir() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	for dir := wd; ; {
		if fi, err := os.Lstat(filepath.Join(dir, chMetaDir)); err == nil && fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func resolveCheckTarget(dir, repo, commit string) (*checkTarget, error) {
	t := &checkTarget{repo: repo, commit: commit}
	explicit := dir != ""
	if !explicit {
		dir = enclosingChangeDir()
	}
	if dir != "" {
		d, err := openDir(dir)
		if err != nil {
			return nil, err
		}
		defer d.Close()
		if explicit && t.repo != "" && t.repo != d.St.Repo {
			return nil, chFail("usage", nil, "-repo %s is not the repository of %s (%s); drop -repo or -dir", t.repo, dir, d.St.Repo)
		}
		if explicit || t.repo == "" || t.repo == d.St.Repo {
			t.api = newAPI(d.St.Server)
			t.repo = d.St.Repo
			if t.commit == "" {
				t.commit = d.St.Head
			}
			t.dirHead = d.St.Head
			t.change = d.St.Change
			return t, nil
		}
	}
	if t.repo == "" {
		return nil, chFail("usage", nil, "name the repository with -repo (or run inside a change directory)")
	}
	t.api = newAPI(base)
	return t, nil
}

func (t *checkTarget) path(rest string) string {
	return "/api/repos/" + url.PathEscape(t.repo) + "/checks" + rest
}

type checkOut struct {
	ID          int64  `json:"id"`
	Commit      string `json:"commit"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Summary     string `json:"summary"`
	Agent       string `json:"agent"`
	ReportedAt  string `json:"reportedAt"`
	Annotations []struct {
		Path      string `json:"path"`
		StartLine int    `json:"startLine"`
		EndLine   int    `json:"endLine"`
		Level     string `json:"level"`
		Title     string `json:"title"`
		Message   string `json:"message"`
	} `json:"annotations"`
	Reporter struct {
		Name string `json:"name"`
	} `json:"reporter"`
}

func checkLine(c checkOut) string {
	who := c.Reporter.Name
	if c.Agent != "" {
		who += " (" + c.Agent + ")"
	}
	line := fmt.Sprintf("%-8s %-20s %s", c.Status, c.Name, c.Summary)
	if who != "" {
		line += "  · " + who
	}
	return strings.TrimRight(line, " ")
}

func checkReportCmd(ctx context.Context, args []string) error {
	fs := chFlags("check report")
	dir := fs.String("dir", "", "a change directory: defaults the repository, server and commit to its change and head")
	repo := fs.String("repo", "", "repository")
	commit := fs.String("commit", "", "the full commit ID that was examined")
	name := fs.String("name", "", "stable key for the check, e.g. tests, gate, review/gpt")
	status := fs.String("status", "", "running, passed, failed, neutral or skipped")
	summary := fs.String("summary", "", "one line")
	details := fs.String("details", "", "Markdown details")
	detailsFile := fs.String("details-file", "", "read the Markdown details from this file")
	link := fs.String("url", "", "link to the full result")
	agent := fs.String("agent", "", "label for the agent or tool that produced the result, e.g. a model's name")
	annFile := fs.String("annotations", "", "JSON file with a list of annotations: path, startLine, endLine, side, level, title, message")
	started := fs.String("started", "", "RFC 3339 start time")
	finished := fs.String("finished", "", "RFC 3339 finish time")
	if _, err := chParse(fs, args, 0, 0, "check report -name N -status S [-repo R -commit SHA | -dir D] ..."); err != nil {
		return err
	}
	t, err := resolveCheckTarget(*dir, *repo, *commit)
	if err != nil {
		return err
	}
	if t.commit == "" {
		return chFail("usage", nil, "name the commit with -commit (or run inside a change directory)")
	}
	body := map[string]any{"commit": t.commit, "name": *name, "status": *status, "summary": *summary, "details": *details, "url": *link,
		"agent": *agent, "startedAt": *started, "finishedAt": *finished}
	if *detailsFile != "" {
		b, err := os.ReadFile(*detailsFile)
		if err != nil {
			return err
		}
		body["details"] = string(b)
	}
	if *annFile != "" {
		b, err := os.ReadFile(*annFile)
		if err != nil {
			return err
		}
		var anns []map[string]any
		if err := json.Unmarshal(b, &anns); err != nil {
			return chFail("usage", nil, "%s must hold a JSON list of annotations: %v", *annFile, err)
		}
		body["annotations"] = anns
	}
	var raw json.RawMessage
	if err := t.api.call(ctx, "POST", t.path(""), body, &raw); err != nil {
		return err
	}
	var out checkOut
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	return emit(raw, func(w io.Writer) {
		fmt.Fprintf(w, "reported %s on %s: %s\n", out.Name, short(out.Commit), out.Status)
		for _, a := range out.Annotations {
			fmt.Fprintf(w, "  %s %s:%d %s\n", a.Level, a.Path, a.StartLine, firstOf(a.Title, a.Message))
		}
	})
}

type checkSetOut struct {
	Commit  string     `json:"commit"`
	Current bool       `json:"current"`
	Ago     int        `json:"ago"`
	Checks  []checkOut `json:"checks"`
}

func printSets(w io.Writer, sets []checkSetOut, unit string) {
	for _, s := range sets {
		label := "current " + unit
		if !s.Current {
			label = fmt.Sprintf("earlier %s, %d %ss ago", unit, s.Ago, unit)
		}
		fmt.Fprintf(w, "%s %s:\n", short(s.Commit), label)
		if len(s.Checks) == 0 {
			fmt.Fprintln(w, "  no checks")
		}
		for _, c := range s.Checks {
			fmt.Fprintln(w, "  "+checkLine(c))
		}
	}
}

func checkListCmd(ctx context.Context, args []string) error {
	fs := chFlags("check list")
	dir := fs.String("dir", "", "a change directory: lists its change's checks per head")
	repo := fs.String("repo", "", "repository")
	commit := fs.String("commit", "", "list the checks on this commit")
	pr := fs.Int64("pr", 0, "list a PR's checks per revision")
	if _, err := chParse(fs, args, 0, 0, "check list [-repo R -commit SHA | -pr N | -dir D]"); err != nil {
		return err
	}
	if *pr > 0 {
		api := newAPI(base)
		var raw json.RawMessage
		if err := api.call(ctx, "GET", fmt.Sprintf("/api/prs/%d/checks", *pr), nil, &raw); err != nil {
			return err
		}
		var out struct {
			HeadSHA   string        `json:"headSha"`
			Revisions []checkSetOut `json:"revisions"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		return emit(raw, func(w io.Writer) { printSets(w, out.Revisions, "revision") })
	}
	t, err := resolveCheckTarget(*dir, *repo, *commit)
	if err != nil {
		return err
	}
	if *commit == "" && t.change != "" {
		var raw json.RawMessage
		if err := t.api.call(ctx, "GET", "/api/repos/"+url.PathEscape(t.repo)+"/changes/"+url.PathEscape(t.change)+"/checks", nil, &raw); err != nil {
			return err
		}
		var out struct {
			Head  string        `json:"head"`
			Heads []checkSetOut `json:"heads"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		var withDir map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&withDir); err != nil {
			return err
		}
		withDir["directoryHead"] = t.dirHead
		return emit(withDir, func(w io.Writer) {
			if out.Head != t.dirHead {
				fmt.Fprintf(w, "this directory reflects %s; the change is now at %s\n", short(t.dirHead), short(out.Head))
			}
			printSets(w, out.Heads, "head")
		})
	}
	if t.commit == "" {
		return chFail("usage", nil, "name the commit with -commit, a PR with -pr, or run inside a change directory")
	}
	var raw json.RawMessage
	if err := t.api.call(ctx, "GET", t.path("?commit="+url.QueryEscape(t.commit)), nil, &raw); err != nil {
		return err
	}
	var out struct {
		Commit    string     `json:"commit"`
		Checks    []checkOut `json:"checks"`
		Truncated bool       `json:"truncated"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	return emit(raw, func(w io.Writer) {
		printSets(w, []checkSetOut{{Commit: out.Commit, Current: true, Checks: out.Checks}}, "commit")
	})
}
