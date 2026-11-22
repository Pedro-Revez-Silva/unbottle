package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type reportCheckArgs struct {
	Repo        string               `json:"repo" jsonschema:"Unbottle repository name"`
	Commit      string               `json:"commit" jsonschema:"the full 40-character commit ID that was examined"`
	Name        string               `json:"name" jsonschema:"stable key for this check, e.g. tests, gate, review/gpt, qa/login-flow"`
	Status      string               `json:"status" jsonschema:"running, passed, failed, neutral or skipped"`
	Summary     string               `json:"summary,omitempty" jsonschema:"one line"`
	Details     string               `json:"details,omitempty" jsonschema:"Markdown, up to 16 KiB"`
	URL         string               `json:"url,omitempty" jsonschema:"http(s) link to the full result"`
	StartedAt   string               `json:"startedAt,omitempty" jsonschema:"RFC 3339; defaults to now for running"`
	FinishedAt  string               `json:"finishedAt,omitempty" jsonschema:"RFC 3339; defaults to now for a finished status"`
	Agent       string               `json:"agent,omitempty" jsonschema:"free-text label for the agent or tool that produced it, e.g. a model's name"`
	Annotations []mcpCheckAnnotation `json:"annotations,omitempty" jsonschema:"findings at places in the code"`
}

type mcpCheckAnnotation struct {
	Path      string `json:"path" jsonschema:"repository-relative path"`
	StartLine int    `json:"startLine" jsonschema:"first line, from 1"`
	EndLine   int    `json:"endLine,omitempty" jsonschema:"last line; defaults to startLine"`
	Side      string `json:"side,omitempty" jsonschema:"right (the new version, the default) or left (the old version)"`
	Level     string `json:"level" jsonschema:"notice, warning or failure"`
	Title     string `json:"title,omitempty" jsonschema:"one line"`
	Message   string `json:"message" jsonschema:"the finding"`
}

type commitChecksArgs struct {
	Repo   string `json:"repo" jsonschema:"Unbottle repository name"`
	Commit string `json:"commit" jsonschema:"full 40-character commit ID"`
}

type checkHistoryArgs struct {
	Repo   string `json:"repo" jsonschema:"Unbottle repository name"`
	Commit string `json:"commit" jsonschema:"full 40-character commit ID"`
	Name   string `json:"name" jsonschema:"the check's name"`
}

type prChecksArgs struct {
	PR int64 `json:"pr" jsonschema:"Unbottle PR id"`
}

func (s *Server) mcpRESTCall(ctx context.Context, method string, fn func(http.ResponseWriter, *http.Request) error, values map[string]string, q url.Values, body any) (any, error) {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "/api/mcp?"+q.Encode(), &buf)
	if err != nil {
		return nil, err
	}
	for k, v := range values {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	if err := withReason(fn(rec, req)); err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) restTool(ctx context.Context, method string, fn func(http.ResponseWriter, *http.Request) error, values map[string]string, q url.Values, body any) (*mcp.CallToolResult, any, error) {
	out, err := s.mcpRESTCall(ctx, method, fn, values, q, body)
	return changeToolResult(ctx, out, err)
}

func (s *Server) addCheckMCPTools(srv *mcp.Server) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "report_check",
		Description: "Report the result of examining an exact commit of a repository: a named check with a status, a one-line summary, optional Markdown details, a link " +
			"and findings at specific lines. Reporting the same name on the same commit again replaces the current result and keeps the earlier one in its history; " +
			"report running when you start and the result when you finish. Needs write access.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in reportCheckArgs) (*mcp.CallToolResult, any, error) {
		anns := make([]checkAnnotation, len(in.Annotations))
		for i, a := range in.Annotations {
			anns[i] = checkAnnotation(a)
		}
		body := checkIn{Commit: in.Commit, Name: in.Name, Status: in.Status, Summary: in.Summary, Details: in.Details, URL: in.URL,
			StartedAt: in.StartedAt, FinishedAt: in.FinishedAt, Agent: in.Agent, Annotations: anns}
		return s.restTool(ctx, http.MethodPost, s.reportCheck, map[string]string{"repo": in.Repo}, nil, body)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_checks",
		Description: "List the current result of every check reported on an exact commit of a repository, with annotations.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in commitChecksArgs) (*mcp.CallToolResult, any, error) {
		return s.restTool(ctx, http.MethodGet, s.listCommitChecks, map[string]string{"repo": in.Repo}, url.Values{"commit": {in.Commit}}, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_check",
		Description: "Get one check on a commit: its current result and the earlier reports of the same name on that commit, newest first.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in checkHistoryArgs) (*mcp.CallToolResult, any, error) {
		return s.restTool(ctx, http.MethodGet, s.getCheckHistory, map[string]string{"repo": in.Repo}, url.Values{"commit": {in.Commit}, "name": {in.Name}}, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_pr_checks",
		Description: "List the checks of a PR per revision: the current head first, then earlier revisions that have results, each with how many revisions ago it was.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in prChecksArgs) (*mcp.CallToolResult, any, error) {
		return s.restTool(ctx, http.MethodGet, s.listPRChecks, map[string]string{"id": strconv.FormatInt(in.PR, 10)}, nil, nil)
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_change_checks",
		Description: "List the checks of a change per head: its current head first, then earlier heads (before later saves) that have results, each with how many heads ago it was.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in changeArgs) (*mcp.CallToolResult, any, error) {
		if s.changes.Load() == nil {
			return changeToolResult(ctx, nil, errChangesDisabled())
		}
		return s.restTool(ctx, http.MethodGet, s.listChangeChecks, map[string]string{"repo": in.Repo, "change": in.Change}, nil, nil)
	})
}
