package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/diff"
)

// The MCP endpoint exposes the same operations as the REST API to agents. It sits behind
// requireUser and runs stateless, so every HTTP request is authenticated on its own and
// tool handlers act as the caller, with the caller's GitHub permissions.

const mcpInstructions = `Unbottle is a pull-request review platform on top of GitHub. PRs are identified by their Unbottle ID (the "pr" argument), not the GitHub number; use list_prs to find them.

Start with get_pr_context: it returns the PR in walkthrough order as markdown. Every hunk is fenced as ` + "```diff id=<hunk id>" + `; that ID is how you refer to a hunk in get_diff_hunks and propose_walkthrough. IDs are content hashes, stable across pushes that don't change the hunk.

To comment on a line, call get_diff_hunks for line numbers, then add_comment with file, line and side. Use pending=true to batch comments and submit_review to post them with a verdict.

propose_walkthrough never changes the author's walkthrough; it stores a proposal the PR author can preview, accept or dismiss in Unbottle.`

const mcpMaxRequestBytes = changeMaxRequestBytes + 1<<20

func (s *Server) mcpHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "unbottle", Title: "Unbottle", Version: "0.1.0"}, &mcp.ServerOptions{Instructions: mcpInstructions})
	s.addMCPTools(srv)
	standard := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// With sign-in every request carries a token, so a rebinding page gains nothing;
		// in dev mode (no sign-in) keep the SDK's protection for loopback listeners.
		DisableLocalhostProtection: s.Auth.Enabled(),
	})
	withChanges := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, DisableLocalhostProtection: s.Auth.Enabled(), MaxRequestBodyBytes: mcpMaxRequestBytes,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.changes.Load() != nil {
			withChanges.ServeHTTP(w, r)
			return
		}
		standard.ServeHTTP(w, r)
	})
}

type prArg struct {
	PR int64 `json:"pr" jsonschema:"Unbottle PR ID (from list_prs or the Unbottle URL /prs/<id>), not the GitHub PR number"`
}

type listPRsArgs struct {
	State string `json:"state,omitempty" jsonschema:"open (default), closed, merged or all"`
	Repo  string `json:"repo,omitempty" jsonschema:"Unbottle repo name to filter by"`
}

type contextArgs struct {
	PR               int64  `json:"pr" jsonschema:"Unbottle PR ID"`
	Since            string `json:"since,omitempty" jsonschema:"only show changes after this head SHA (e.g. the head you last reviewed); default is the whole PR"`
	IncludeGenerated bool   `json:"include_generated,omitempty" jsonschema:"include hunks of generated files and lockfiles (listed by ID only by default)"`
	MaxHunkLines     int    `json:"max_hunk_lines,omitempty" jsonschema:"truncate hunks longer than this (default 300); use get_diff_hunks for the full text"`
}

type hunksArgs struct {
	PR    int64    `json:"pr" jsonschema:"Unbottle PR ID"`
	IDs   []string `json:"ids" jsonschema:"hunk IDs exactly as printed by get_pr_context in the diff fence (e.g. 3f2a9c0d1e4b5a67); at most 200"`
	Since string   `json:"since,omitempty" jsonschema:"same value passed to get_pr_context, if any"`
}

type commentArgs struct {
	PR      int64  `json:"pr" jsonschema:"Unbottle PR ID"`
	Body    string `json:"body" jsonschema:"comment text (GitHub-flavoured markdown)"`
	File    string `json:"file,omitempty" jsonschema:"file path for a line comment; omit for a comment on the whole PR"`
	Line    int    `json:"line,omitempty" jsonschema:"line number from get_diff_hunks: the NEW number for side RIGHT, the OLD number for side LEFT"`
	Side    string `json:"side,omitempty" jsonschema:"RIGHT (default; added or unchanged lines) or LEFT (deleted lines)"`
	ReplyTo int64  `json:"reply_to,omitempty" jsonschema:"comment ID to reply to (from list_comments); the reply joins that thread and file/line are ignored"`
	Pending bool   `json:"pending,omitempty" jsonschema:"add to your pending review instead of posting now; requires file and line; posted by submit_review"`
}

type reviewArgs struct {
	PR    int64  `json:"pr" jsonschema:"Unbottle PR ID"`
	Event string `json:"event" jsonschema:"APPROVE, REQUEST_CHANGES or COMMENT"`
	Body  string `json:"body,omitempty" jsonschema:"review summary; required for REQUEST_CHANGES"`
	Head  string `json:"head,omitempty" jsonschema:"the head commit you reviewed (headSha from get_pr_context or get_status); required on a PR that reviews a change, and refused if the PR moved since"`
}

type proposeArgs struct {
	PR        int64             `json:"pr" jsonschema:"Unbottle PR ID"`
	Sections  []proposalSection `json:"sections" jsonschema:"sections in the order a reviewer should read them"`
	Rationale string            `json:"rationale,omitempty" jsonschema:"why this order helps a reviewer; shown to the author"`
}

type proposalSection struct {
	Title string   `json:"title" jsonschema:"short section title"`
	Body  string   `json:"body,omitempty" jsonschema:"what the reviewer should understand in this section (markdown)"`
	Hunks []string `json:"hunks" jsonschema:"hunk IDs from get_pr_context, in reading order; each hunk at most once"`
}

type diagramArgs struct {
	PR    int64         `json:"pr" jsonschema:"Unbottle PR ID"`
	Title string        `json:"title,omitempty" jsonschema:"diagram title"`
	Steps []DiagramStep `json:"steps" jsonschema:"frames of the animation; each step is a complete Mermaid diagram (source), optionally linked to code with filePath and line"`
}

type jobArg struct {
	Job int64 `json:"job" jsonschema:"sync job ID from get_sync_status"`
}

type chaptersArgs struct {
	MediaID  int64     `json:"media_id" jsonschema:"media ID (listed as 'media <id>' in get_pr_context)"`
	Chapters []Chapter `json:"chapters" jsonschema:"chapters in time order; replaces existing chapters. Link each to code with filePath and line, or to a walkthrough section with sectionKey"`
}

type metaArgs struct {
	PR              int64    `json:"pr" jsonschema:"Unbottle PR ID"`
	AddReviewers    []string `json:"add_reviewers,omitempty" jsonschema:"GitHub logins, or org/team-slug for teams, to request reviews from"`
	RemoveReviewers []string `json:"remove_reviewers,omitempty" jsonschema:"logins or org/team-slug to remove as requested reviewers"`
	AddAssignees    []string `json:"add_assignees,omitempty" jsonschema:"GitHub logins to assign"`
	RemoveAssignees []string `json:"remove_assignees,omitempty" jsonschema:"GitHub logins to unassign"`
	Labels          []string `json:"labels,omitempty" jsonschema:"the PR's complete label set (replaces existing labels); omit to leave labels unchanged"`
	Draft           *bool    `json:"draft,omitempty" jsonschema:"true to convert to draft, false to mark ready for review"`
	Base            string   `json:"base,omitempty" jsonschema:"change the base branch"`
}

type suggestionsArgs struct {
	PR      int64           `json:"pr" jsonschema:"Unbottle PR ID"`
	Items   []suggestionRef `json:"items" jsonschema:"suggestions to apply: commentId from list_comments and index of the suggestion within that comment's suggestions list (usually 0)"`
	Message string          `json:"message,omitempty" jsonschema:"commit message (default: Apply suggestion(s) from code review)"`
}

type createPRArgs struct {
	Repo      string   `json:"repo" jsonschema:"Unbottle repo name"`
	Title     string   `json:"title" jsonschema:"PR title"`
	Body      string   `json:"body,omitempty" jsonschema:"PR description (markdown)"`
	Base      string   `json:"base,omitempty" jsonschema:"base branch (default main)"`
	Head      string   `json:"head" jsonschema:"head branch; must already be pushed"`
	Publish   bool     `json:"publish,omitempty" jsonschema:"also open the PR on GitHub"`
	Draft     bool     `json:"draft,omitempty" jsonschema:"open as a draft on GitHub (with publish)"`
	Reviewers []string `json:"reviewers,omitempty" jsonschema:"reviewers to request (logins or org/team-slug; with publish)"`
	Assignees []string `json:"assignees,omitempty" jsonschema:"logins to assign (with publish)"`
	Labels    []string `json:"labels,omitempty" jsonschema:"labels to set (with publish)"`
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// mcpPR opens a PR for the tool caller with the REST API's access rules.
func (s *Server) mcpPR(ctx context.Context, id int64, write bool) (PR, Repo, error) {
	if _, ok := auth.FromContext(ctx); !ok {
		return PR{}, Repo{}, errf(401, "not signed in")
	}
	return s.openPR(ctx, id, write)
}

func (s *Server) addMCPTools(srv *mcp.Server) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	s.addRepoMCPTools(srv)
	s.addChangeMCPTools(srv)
	s.addCheckMCPTools(srv)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_prs",
		Description: "List pull requests in Unbottle that you can read, most recently updated first. Returns each PR's Unbottle ID (use it as the pr argument of other tools), repo, title, author, branches, state and GitHub URL.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listPRsArgs) (*mcp.CallToolResult, any, error) {
		if in.State == "" {
			in.State = "open"
		}
		prs, err := s.listPRsFor(ctx, in.State, in.Repo)
		return nil, map[string]any{"prs": prs}, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_pr_context",
		Description: "Get a PR's full review context as markdown: description, review and CI status (failing checks with annotations), media, unresolved comments, and the diff grouped into walkthrough sections in reading order. " +
			"Each hunk is a fenced block whose opening line is ```diff id=<hunk id>; pass those IDs to get_diff_hunks (line numbers, untruncated text) and propose_walkthrough. " +
			"Comments appear as [comment <id>] for reply_to. Call this first.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in contextArgs) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		from, to, err := prRange(p, in.Since, "")
		if err != nil {
			return nil, nil, err
		}
		md, err := s.agentMarkdown(ctx, p, repo, from, to, contextOpts{Generated: in.IncludeGenerated, MaxHunkLines: in.MaxHunkLines})
		if err != nil {
			return nil, nil, err
		}
		return text(md), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_diff_hunks",
		Description: "Get the full text of specific hunks with line numbers, by the hunk IDs printed in get_pr_context (```diff id=<hunk id>). " +
			"Each line is shown as `OLD NEW K text`, where K is + (added), - (deleted) or space (context). To comment, use NEW with side RIGHT for added/context lines, or OLD with side LEFT for deleted lines. " +
			"Unknown IDs are listed as missing (the PR may have been pushed since; refetch get_pr_context).",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in hunksArgs) (*mcp.CallToolResult, any, error) {
		if len(in.IDs) == 0 || len(in.IDs) > 200 {
			return nil, nil, errf(400, "pass between 1 and 200 hunk IDs")
		}
		p, repo, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		from, to, err := prRange(p, in.Since, "")
		if err != nil {
			return nil, nil, err
		}
		d, err := s.diffFor(ctx, repo, from, to)
		if err != nil {
			return nil, nil, err
		}
		return text(renderHunks(d, in.IDs)), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_comments",
		Description: "List a PR's comments (plus your own pending ones), oldest first. Replies have parentId and inherit their thread's file, line and resolution. Use a comment's id as reply_to in add_comment.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in prArg) (*mcp.CallToolResult, any, error) {
		p, _, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		cs, err := s.comments(ctx, p.ID, userIDOf(ctx))
		return nil, map[string]any{"comments": cs}, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "add_comment",
		Description: "Comment on a PR as you. With file and line it is a line comment (get line numbers from get_diff_hunks); with reply_to it replies in that thread; otherwise it comments on the whole PR. " +
			"Posted comments are saved in Unbottle at once and copied to GitHub in the background (the result's sync.state shows queued, syncing, synced or blocked). With pending=true the line comment stays private until submit_review.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in commentArgs) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		side := strings.ToUpper(in.Side)
		c := commentIn{Body: in.Body, ParentID: in.ReplyTo, FilePath: in.File, Line: in.Line, Side: side, Pending: in.Pending}
		if in.File != "" && in.Line > 0 && p.HeadSHA != "" {
			if d, err := s.diffFor(ctx, repo, p.MergeBase, p.HeadSHA); err == nil {
				c.HunkID = hunkAt(d, in.File, in.Line, side)
			}
		}
		out, err := s.addComment(ctx, p, repo, c)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "submit_review",
		Description: "Submit your review: APPROVE, REQUEST_CHANGES (needs a body) or COMMENT. Publishes your pending comments with it. Saved in Unbottle at once and copied to GitHub as one review in the background. You can't approve or request changes on your own PR.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in reviewArgs) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		rv, err := s.submitReviewFor(ctx, p, repo, strings.ToUpper(in.Event), in.Body, in.Head)
		return nil, rv, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_status",
		Description: "Get a PR's merge readiness: each reviewer's latest verdict (stale if on an older push), CI checks with failure annotations, unresolved thread count, blockers and whether it can be merged.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in prArg) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		st, err := s.status(ctx, p, repo)
		return nil, st, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "propose_walkthrough",
		Description: "Propose a reading order for the PR: sections of hunks, each with a title and an explanation. Use the hunk IDs from get_pr_context (```diff id=<hunk id>, or `id=file:<path>` for files without a textual diff). " +
			"This does NOT change the PR: it is stored as a proposal that the author can preview, accept or dismiss in Unbottle. " +
			"Unknown or repeated IDs are dropped and returned in dropped; hunks you leave out are counted in unassigned and will show under \"Other changes\". Aim to place every hunk.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in proposeArgs) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		secs := make([]sectionIn, len(in.Sections))
		for i, sec := range in.Sections {
			secs[i] = sectionIn{Title: sec.Title, Body: sec.Body, Hunks: sec.Hunks}
		}
		res, err := s.proposeWalkthrough(ctx, p, repo, proposalIn{Sections: secs, Rationale: in.Rationale})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "add_diagram",
		Description: "Attach an animated diagram to a PR (needs write access). Each step is a full Mermaid diagram; the viewer morphs between steps. " +
			"Link a step to code with filePath and line (or a walkthrough sectionKey) so the diff follows along.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in diagramArgs) (*mcp.CallToolResult, any, error) {
		p, _, err := s.mcpPR(ctx, in.PR, true)
		if err != nil {
			return nil, nil, err
		}
		m, err := s.addDiagram(ctx, p, diagramIn{Title: in.Title, Steps: in.Steps})
		return nil, m, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_chapters",
		Description: "Replace a video's chapters (needs write access). Each chapter starts at startSec and can link to code (filePath, line) so the diff follows the video.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in chaptersArgs) (*mcp.CallToolResult, any, error) {
		if _, ok := auth.FromContext(ctx); !ok {
			return nil, nil, errf(401, "not signed in")
		}
		prID, err := s.mediaPRFor(ctx, in.MediaID, true)
		if err != nil {
			return nil, nil, mediaErr(err)
		}
		m, err := s.setChapters(ctx, prID, in.MediaID, in.Chapters)
		return nil, m, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "create_pr",
		Description: "Open a PR in Unbottle from a pushed branch (needs write access), optionally publishing it on GitHub. Returns the PR with its Unbottle ID. " +
			"The PR, its reviewers, assignees and labels are saved in Unbottle immediately; publishing on GitHub happens in the background (githubNumber is 0 until then; see get_sync_status).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createPRArgs) (*mcp.CallToolResult, any, error) {
		if _, ok := auth.FromContext(ctx); !ok {
			return nil, nil, errf(401, "not signed in")
		}
		p, err := s.createPRFor(ctx, createPRIn{Repo: in.Repo, Title: in.Title, Body: in.Body, BaseRef: in.Base, HeadRef: in.Head, Publish: in.Publish, Draft: in.Draft,
			Reviewers: in.Reviewers, Assignees: in.Assignees, Labels: in.Labels})
		return nil, p, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "update_pr_meta",
		Description: "Change a PR's reviewers, assignees, labels, draft state or base branch, as you (needs write access). " +
			"Only the fields you pass change. Saved in Unbottle immediately and copied to GitHub in the background; once synced, the stored metadata is what GitHub accepted. Returns the saved metadata.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in metaArgs) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, true)
		if err != nil {
			return nil, nil, err
		}
		m, err := s.updateMetaFor(ctx, p, repo, metaIn{AddReviewers: in.AddReviewers, RemoveReviewers: in.RemoveReviewers, AddAssignees: in.AddAssignees,
			RemoveAssignees: in.RemoveAssignees, Labels: in.Labels, Draft: in.Draft, BaseRef: in.Base})
		return nil, m, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "get_sync_status",
		Description: "Show how a PR's changes are syncing with GitHub: counts of queued, syncing and blocked changes, each unfinished sync job (id, kind, the object it changes, " +
			"who it acts as, error and next attempt), when a change last reached GitHub and when GitHub was last read. Everything listed is already saved in Unbottle.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in prArg) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, false)
		if err != nil {
			return nil, nil, err
		}
		st, err := s.prSync(ctx, p, repo)
		return nil, st, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "retry_sync",
		Description: "Retry a queued or blocked sync job now (job id from get_sync_status), e.g. after fixing what GitHub refused. You can retry your own jobs; other people's need write access.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in jobArg) (*mcp.CallToolResult, any, error) {
		if _, ok := auth.FromContext(ctx); !ok {
			return nil, nil, errf(401, "not signed in")
		}
		j, err := s.loadJobFor(ctx, in.Job)
		if err != nil {
			return nil, nil, err
		}
		if err := s.retryJobNow(ctx, j); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"job": j.ID, "state": "queued"}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name: "apply_suggestions",
		Description: "Commit one or more ```suggestion blocks from review comments to the PR branch as a single commit, as you (needs write access). " +
			"Find them in list_comments: comments with a suggestions array; pass commentId and the suggestion's index. Suggestions must be on the current head and must not overlap. Returns the new commit SHA.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in suggestionsArgs) (*mcp.CallToolResult, any, error) {
		p, repo, err := s.mcpPR(ctx, in.PR, true)
		if err != nil {
			return nil, nil, err
		}
		sha, err := s.applySuggestionsFor(ctx, p, repo, in.Items, in.Message)
		return nil, map[string]string{"sha": sha}, err
	})
}

func mediaErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errf(404, "media not found")
	}
	return err
}

// renderHunks prints hunks with an OLD/NEW line-number gutter so agents can comment on
// exact lines.
func renderHunks(d *diff.Diff, ids []string) string {
	var b strings.Builder
	var missing []string
	for _, id := range ids {
		h := d.Hunk(id)
		if h == nil {
			missing = append(missing, id)
			continue
		}
		fmt.Fprintf(&b, "### %s\n```text id=%s\n@@ -%d,%d +%d,%d @@ %s\n", d.HunkFile(id), id, h.OldStart, h.OldLines, h.NewStart, h.NewLines, h.Header)
		for _, l := range h.Lines {
			fmt.Fprintf(&b, "%5s %5s %s %s\n", lineNo(l.Old), lineNo(l.New), l.Kind, l.Text)
		}
		b.WriteString("```\n\n")
	}
	if len(missing) > 0 {
		fmt.Fprintf(&b, "Missing (not in this diff): %s\n", strings.Join(missing, ", "))
	}
	return b.String()
}

func lineNo(n int) string {
	if n == 0 {
		return "."
	}
	return fmt.Sprint(n)
}

// hunkAt finds the hunk containing a line, so agent comments group under it in the context.
func hunkAt(d *diff.Diff, file string, line int, side string) string {
	f := d.File(file)
	if f == nil {
		return ""
	}
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if (side == "LEFT" && l.Old == line && l.Kind != "+") || (side != "LEFT" && l.New == line && l.Kind != "-") {
				return h.ID
			}
		}
	}
	return ""
}
