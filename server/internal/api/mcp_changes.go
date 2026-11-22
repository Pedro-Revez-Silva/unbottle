package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/logx"
)

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type changeRepoArgs struct {
	Repo   string `json:"repo" jsonschema:"Unbottle repository name (a repository hosted by Unbottle)"`
	State  string `json:"state,omitempty" jsonschema:"open (default), landed, abandoned or all"`
	Target string `json:"target,omitempty" jsonschema:"only changes targeting this branch"`
	Mine   bool   `json:"mine,omitempty" jsonschema:"only your own changes"`
	Before string `json:"before,omitempty" jsonschema:"nextBefore from the previous page"`
	Limit  int    `json:"limit,omitempty" jsonschema:"changes per page, 1 to 200 (default 50)"`
}

type createChangeArgs struct {
	Repo        string `json:"repo" jsonschema:"Unbottle repository name"`
	Target      string `json:"target,omitempty" jsonschema:"branch the change will land on; default: the repository's default branch"`
	Title       string `json:"title" jsonschema:"one-line title; becomes the landed commit's subject"`
	Description string `json:"description,omitempty" jsonschema:"longer description; becomes the landed commit's body"`
}

type changeArgs struct {
	Repo   string `json:"repo" jsonschema:"Unbottle repository name"`
	Change string `json:"change" jsonschema:"change ID (ch_...)"`
}

type changeTreeArgs struct {
	Repo      string `json:"repo" jsonschema:"Unbottle repository name"`
	Change    string `json:"change" jsonschema:"change ID (ch_...)"`
	Path      string `json:"path,omitempty" jsonschema:"directory, e.g. src; empty for the root"`
	At        string `json:"at,omitempty" jsonschema:"head (default: the change's content), base (what it started from) or target (the target branch now)"`
	Recursive bool   `json:"recursive,omitempty" jsonschema:"list every file below path instead of one directory (up to 100000 entries)"`
}

type changeFilesArgs struct {
	Repo   string   `json:"repo" jsonschema:"Unbottle repository name"`
	Change string   `json:"change" jsonschema:"change ID (ch_...)"`
	Paths  []string `json:"paths" jsonschema:"file paths to read, at most 100"`
	At     string   `json:"at,omitempty" jsonschema:"head (default), base or target"`
}

type changeOpArg struct {
	Op            string  `json:"op" jsonschema:"put or delete"`
	Path          string  `json:"path" jsonschema:"repository-relative file path"`
	Mode          string  `json:"mode,omitempty" jsonschema:"put only: file or executable; default keeps an existing file's mode (file for new files)"`
	Content       *string `json:"content,omitempty" jsonschema:"put only: UTF-8 text content"`
	ContentBase64 *string `json:"contentBase64,omitempty" jsonschema:"put only: content as base64, for binary files"`
}

type saveChangeArgs struct {
	Repo           string        `json:"repo" jsonschema:"Unbottle repository name"`
	Change         string        `json:"change" jsonschema:"change ID (ch_...)"`
	ExpectedHead   string        `json:"expectedHead" jsonschema:"the change's head you edited (from the last answer); a different head answers stale_head"`
	IdempotencyKey string        `json:"idempotencyKey" jsonschema:"unique key for this save; retrying with the same key returns the first answer"`
	Message        string        `json:"message,omitempty" jsonschema:"short note for this save"`
	Operations     []changeOpArg `json:"operations" jsonschema:"file operations applied atomically: all or none"`
}

type syncChangeArgs struct {
	Repo           string        `json:"repo" jsonschema:"Unbottle repository name"`
	Change         string        `json:"change" jsonschema:"change ID (ch_...)"`
	ExpectedHead   string        `json:"expectedHead" jsonschema:"the change's current head"`
	IdempotencyKey string        `json:"idempotencyKey" jsonschema:"unique key for this sync"`
	ExpectedTip    string        `json:"expectedTip,omitempty" jsonschema:"the target tip your resolutions were written against (from get_change_conflicts); a different tip answers target_moved"`
	Resolutions    []changeOpArg `json:"resolutions,omitempty" jsonschema:"when the merge conflicts: a put or delete for every conflicting path"`
}

type reviewChangeArgs struct {
	Repo         string `json:"repo" jsonschema:"Unbottle repository name"`
	Change       string `json:"change" jsonschema:"change ID (ch_...)"`
	ExpectedHead string `json:"expectedHead" jsonschema:"the head you mean to put up for review"`
}

type landChangeArgs struct {
	Repo         string `json:"repo" jsonschema:"Unbottle repository name"`
	Change       string `json:"change" jsonschema:"change ID (ch_...)"`
	ExpectedHead string `json:"expectedHead" jsonschema:"the head you mean to land"`
}

func (s *Server) mcpChangeCall(ctx context.Context, method string, fn func(http.ResponseWriter, *http.Request) error, repo, change string, q url.Values, body any) (any, error) {
	var buf bytes.Buffer
	switch b := body.(type) {
	case nil:
	case json.RawMessage:
		buf.Write(b)
	default:
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "/api/repos/x/changes?"+q.Encode(), &buf)
	if err != nil {
		return nil, err
	}
	req.SetPathValue("repo", repo)
	req.SetPathValue("change", change)
	rec := httptest.NewRecorder()
	if s.changes.Load() == nil {
		return nil, errChangesDisabled()
	}
	if err := withReason(fn(rec, req)); err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func changeToolResult(ctx context.Context, out any, err error) (*mcp.CallToolResult, any, error) {
	var he *httpError
	switch {
	case err == nil:
		return nil, out, nil
	case errors.Is(err, context.Canceled):
		return nil, nil, err
	case !errors.As(withReason(err), &he) || he.reason == "":
		slog.ErrorContext(ctx, "MCP change tool failed", "err", err)
		msg := "internal error"
		if rid := logx.RequestID(ctx); rid != "" {
			msg += " (request " + rid + ")"
		}
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: `{"error":` + strconvQuote(msg) + `,"reason":"internal","status":500}`}}}, nil, nil
	}
	body := map[string]any{}
	for k, v := range he.extra {
		body[k] = v
	}
	body["error"], body["reason"], body["status"] = he.msg, he.reason, he.code
	b, merr := json.Marshal(body)
	if merr != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
}

func (s *Server) changeTool(ctx context.Context, method string, fn func(http.ResponseWriter, *http.Request) error, repo, change string, q url.Values, body any) (*mcp.CallToolResult, any, error) {
	out, err := s.mcpChangeCall(ctx, method, fn, repo, change, q, body)
	return changeToolResult(ctx, out, err)
}

func changeOps(in []changeOpArg) []labOp {
	out := make([]labOp, 0, len(in))
	for _, o := range in {
		out = append(out, labOp{Op: o.Op, Path: o.Path, Mode: o.Mode, Content: o.Content, ContentBase64: o.ContentBase64})
	}
	return out
}

func (s *Server) addChangeMCPTools(srv *mcp.Server) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_changes",
		Description: "List changes of a repository hosted by Unbottle, newest first, each open one with its status.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeRepoArgs) (*mcp.CallToolResult, any, error) {
		q := url.Values{"state": {in.State}, "target": {in.Target}, "before": {in.Before}}
		if in.Mine {
			q.Set("owner", "me")
		}
		if in.Limit > 0 {
			q.Set("limit", itoa(int64(in.Limit)))
		}
		return s.changeTool(ctx, http.MethodGet, s.listChanges, in.Repo, "", q, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "create_change",
		Description: "Start a change on a branch of a repository hosted by Unbottle. You edit it with save_change and read it with read_change_files, without a clone. " +
			"The answer's head is the expectedHead of your first save.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createChangeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodPost, retryable(s.createChange), in.Repo, "", nil, map[string]any{"target": in.Target, "title": in.Title, "description": in.Description})
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_change",
		Description: "Get a change with its status computed now: whether it merges cleanly onto the target branch's tip (with the conflicting paths when not), " +
			"which other open changes touched the same paths, and whether it can land, with each check the target branch requires and its state.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodGet, s.getChange, in.Repo, in.Change, nil, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_change_tree",
		Description: "List a directory of a change (or, with recursive, every file below it) at its head, at its base, or on the target branch now.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeTreeArgs) (*mcp.CallToolResult, any, error) {
		q := url.Values{"path": {in.Path}, "at": {in.At}}
		if in.Recursive {
			q.Set("recursive", "true")
		}
		return s.changeTool(ctx, http.MethodGet, s.getChangeTree, in.Repo, in.Change, q, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_change_conflicts",
		Description: "For each path where the change conflicts with the target branch's tip: the base, change and target versions (mode and blob ID), " +
			"and the merge Git produced, with conflict markers labelled target and change when it could merge the text (up to 1 MiB each, 8 MiB in all).",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodGet, s.getChangeConflicts, in.Repo, in.Change, nil, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "read_change_files",
		Description: "Read up to 100 files of a change in one call, at its head (default), its base or the target branch now. Text comes as text, binary as contentBase64, up to 1 MiB each and 8 MiB in all.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeFilesArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodGet, s.getChangeFiles, in.Repo, in.Change, url.Values{"path": in.Paths, "at": {in.At}}, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_changed_paths",
		Description: "List the paths a change added, modified or deleted relative to its base.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodGet, s.getChangeChanged, in.Repo, in.Change, nil, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "save_change",
		Description: "Save file operations to your change atomically (all or none). Pass the head you edited as expectedHead; a different head answers stale_head with currentHead. " +
			"The answer carries the new head and the change's status (mergeable, conflicts, overlaps with other open changes). Deletes apply before puts, so a file can become a directory in one save.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in saveChangeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodPost, retryable(s.saveChange), in.Repo, in.Change, nil, req.Params.Arguments)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "sync_change",
		Description: "Bring your change onto the target branch's current tip. A clean merge moves the base to the tip. A conflicting one answers the conflicting paths and changes nothing, " +
			"unless resolutions give a put or delete for every conflicting path.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in syncChangeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodPost, retryable(s.syncChange), in.Repo, in.Change, nil, req.Params.Arguments)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "land_change",
		Description: "Land a change on its target branch as one commit whose parent is the branch tip. Lands on a branch run one at a time on the server; you never retry. " +
			"A conflict answers the paths and leaves the change open; sync it and land again. " +
			"A branch whose protection requires checks answers checks_required with each required check and its state for the change's head (missing, running, failed, neutral, skipped, passed_earlier): " +
			"run each one that is not passed on that head (or on its review's revision when it has one), report its real result with report_check, and land again once every one has passed.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in landChangeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodPost, s.landChange, in.Repo, in.Change, nil, map[string]any{"expectedHead": in.ExpectedHead})
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "request_change_review",
		Description: "Put a change you own up for review, or show reviewers its newer state. The review is a pull request that shows exactly the change as it is at expectedHead, " +
			"as one commit on its base; later saves don't reach it until you call this again. Answers the PR's ID: use the PR review tools on it. " +
			"On a branch whose protection needs a pull request or approvals, a change lands only with an open review whose approvals count at its current revision and whose content still matches the change.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in reviewChangeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodPost, s.requestChangeReview, in.Repo, in.Change, nil, map[string]any{"expectedHead": in.ExpectedHead})
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "abandon_change",
		Description: "Abandon a change you own (administrators can abandon anyone's). It stays readable and stops counting as an overlap.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeArgs) (*mcp.CallToolResult, any, error) {
		return s.changeTool(ctx, http.MethodPost, s.abandonChange, in.Repo, in.Change, nil, nil)
	})
}
