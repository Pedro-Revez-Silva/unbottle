package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP tools for reading repositories. Each runs the REST handler of the same read, with
// the caller's identity, so access checks, pinning and limits are identical.

type repoArgs struct {
	Repo string `json:"repo" jsonschema:"Unbottle repository name (from list_prs or the Unbottle URL)"`
}

type repoPathArgs struct {
	Repo     string `json:"repo" jsonschema:"Unbottle repository name"`
	Path     string `json:"path,omitempty" jsonschema:"repository-relative path, e.g. src/main.go; empty for the root"`
	Revision string `json:"revision,omitempty" jsonschema:"branch, tag or full 40-hex commit SHA; default: the default branch. Pass the revision.id of an earlier answer to read the same state"`
}

type repoHistoryArgs struct {
	Repo     string `json:"repo" jsonschema:"Unbottle repository name"`
	Path     string `json:"path,omitempty" jsonschema:"only commits touching this file or directory"`
	Revision string `json:"revision,omitempty" jsonschema:"branch, tag or full commit SHA; default: the default branch"`
	Cursor   string `json:"cursor,omitempty" jsonschema:"nextCursor from the previous page"`
	Limit    int    `json:"limit,omitempty" jsonschema:"commits per page, 1 to 100 (default 30)"`
}

func (s *Server) mcpRepoRead(ctx context.Context, fn func(http.ResponseWriter, *http.Request) error, repo string, q url.Values) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/api/repos/x?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.SetPathValue("repo", repo)
	rec := httptest.NewRecorder()
	if err := withReason(fn(rec, req)); err != nil {
		if hasReason(err, reasonPublishedUnavailable) {
			return nil, fmt.Errorf("%s: %w", reasonPublishedUnavailable, err)
		}
		return nil, err
	}
	var out any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) addRepoMCPTools(srv *mcp.Server) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_repo",
		Description: "Describe a repository you can read: default branch and its head revision, your permission, whether it is hosted by Unbottle or a read-only GitHub mirror, branch protection and the Git clone URL.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoArgs) (*mcp.CallToolResult, any, error) {
		out, err := s.mcpRepoRead(ctx, s.memberBrowse(s.getRepo), in.Repo, url.Values{})
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_repo_refs",
		Description: "List a repository's branches and tags with their revisions, the default branch and which branches are protected.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoArgs) (*mcp.CallToolResult, any, error) {
		out, err := s.mcpRepoRead(ctx, s.memberBrowse(s.getRefs), in.Repo, url.Values{})
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_repo_tree",
		Description: "List a directory of a repository at a revision. The answer's revision.id pins the state; pass it as revision to later reads.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoPathArgs) (*mcp.CallToolResult, any, error) {
		out, err := s.mcpRepoRead(ctx, s.memberBrowse(s.getTree), in.Repo, url.Values{"path": {in.Path}, "revision": {in.Revision}})
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "read_repo_file",
		Description: "Read a file of a repository at a revision. Text files return up to 1 MiB of text (truncated is set beyond); binary files return only their metadata; symlinks return their target and are never followed.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoPathArgs) (*mcp.CallToolResult, any, error) {
		out, err := s.mcpRepoRead(ctx, s.memberBrowse(s.getBlob), in.Repo, url.Values{"path": {in.Path}, "revision": {in.Revision}})
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "repo_history",
		Description: "Commit history of a repository, or of one path, newest first, paginated with nextCursor (pages stay on the first page's revision).",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoHistoryArgs) (*mcp.CallToolResult, any, error) {
		q := url.Values{"path": {in.Path}, "revision": {in.Revision}, "cursor": {in.Cursor}}
		if in.Limit > 0 {
			q.Set("limit", itoa(int64(in.Limit)))
		}
		out, err := s.mcpRepoRead(ctx, s.memberBrowse(s.getHistory), in.Repo, q)
		return nil, out, err
	})
}
