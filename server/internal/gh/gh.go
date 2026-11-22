package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v74/github"
)

// Client wraps the GitHub REST API. The PoC uses a user token; a GitHub App with
// user-to-server tokens slots in here later without changing callers.
type Client struct {
	c          *github.Client
	graphqlURL string
	token      string
	Login      string
}

// requestTimeout bounds every GitHub call, so an unresponsive GitHub can't hold a request
// or a sync worker indefinitely.
const requestTimeout = 30 * time.Second

func newRaw(token string) *github.Client {
	return github.NewClient(&http.Client{Timeout: requestTimeout}).WithAuthToken(token)
}

// New connects with token and resolves the user it belongs to. apiURL selects
// GitHub Enterprise (e.g. https://ghe.example.com/api/v3/) or a test fake.
func New(ctx context.Context, token, apiURL string) (*Client, error) {
	c, err := NewWithToken(token, apiURL)
	if err != nil {
		return nil, err
	}
	u, _, err := c.c.Users.Get(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("github auth: %w", err)
	}
	c.Login = u.GetLogin()
	return c, nil
}

// Token is the credential this client acts with; git fetches reuse it.
func (c *Client) Token() string { return c.token }

type PR struct {
	Number int
	URL    string
	Title  string
	Body   string
	Author string
	// AuthorID is the author's numeric GitHub account ID: stable across login renames.
	AuthorID int64
	BaseRef  string
	HeadRef  string
	HeadSHA  string
	State    string
	Draft    bool
	Meta     Meta
}

func toPR(p *github.PullRequest) PR {
	state := p.GetState()
	if p.GetMerged() || p.MergedAt != nil {
		state = "merged"
	}
	return PR{
		Number: p.GetNumber(), URL: p.GetHTMLURL(), Title: p.GetTitle(), Body: p.GetBody(),
		Author: p.GetUser().GetLogin(), AuthorID: p.GetUser().GetID(), BaseRef: p.GetBase().GetRef(), HeadRef: p.GetHead().GetRef(),
		HeadSHA: p.GetHead().GetSHA(), State: state, Draft: p.GetDraft(), Meta: metaOf(p),
	}
}

func (c *Client) CreatePR(ctx context.Context, owner, repo, title, body, base, head string, draft bool) (PR, error) {
	p, _, err := c.c.PullRequests.Create(ctx, owner, repo, &github.NewPullRequest{
		Title: &title, Body: &body, Base: &base, Head: &head, Draft: &draft,
	})
	if err != nil {
		return PR{}, err
	}
	return toPR(p), nil
}

func (c *Client) UpdateBody(ctx context.Context, owner, repo string, number int, body string) error {
	_, _, err := c.c.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{Body: &body})
	return err
}

// EditPR changes the title and/or body; nil leaves a field as it is.
func (c *Client) EditPR(ctx context.Context, owner, repo string, number int, title, body *string) error {
	_, _, err := c.c.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{Title: title, Body: body})
	return err
}

func (c *Client) GetPR(ctx context.Context, owner, repo string, number int) (PR, error) {
	p, _, err := c.c.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return PR{}, err
	}
	return toPR(p), nil
}

func (c *Client) ListOpenPRs(ctx context.Context, owner, repo string) ([]PR, error) {
	var out []PR
	opt := &github.PullRequestListOptions{State: "open", ListOptions: github.ListOptions{PerPage: 100}}
	for {
		ps, resp, err := c.c.PullRequests.List(ctx, owner, repo, opt)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			out = append(out, toPR(p))
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opt.Page = resp.NextPage
	}
}

type Comment struct {
	ID        int64
	URL       string
	Author    string
	AuthorID  int64 // numeric GitHub account ID
	Body      string
	Path      string
	Line      int
	Side      string
	Commit    string
	InReplyTo int64
	Kind      string // review (line comment) | issue (conversation)
	ReviewID  int64
	Created   time.Time
	Updated   time.Time
}

// ReviewComment posts on a diff line. GitHub only accepts lines inside its own diff,
// so callers fall back to IssueComment with a deep link when this fails.
func (c *Client) ReviewComment(ctx context.Context, owner, repo string, number int, commit, path string, line int, side, body string) (Comment, error) {
	rc, _, err := c.c.PullRequests.CreateComment(ctx, owner, repo, number, &github.PullRequestComment{
		Body: &body, CommitID: &commit, Path: &path, Line: &line, Side: &side,
	})
	if err != nil {
		return Comment{}, err
	}
	return Comment{ID: rc.GetID(), URL: rc.GetHTMLURL(), Kind: "review"}, nil
}

func (c *Client) IssueComment(ctx context.Context, owner, repo string, number int, body string) (Comment, error) {
	ic, _, err := c.c.Issues.CreateComment(ctx, owner, repo, number, &github.IssueComment{Body: &body})
	if err != nil {
		return Comment{}, err
	}
	return Comment{ID: ic.GetID(), URL: ic.GetHTMLURL(), Kind: "issue"}, nil
}

// ListComments returns review (line) comments and conversation comments.
func (c *Client) ListComments(ctx context.Context, owner, repo string, number int) ([]Comment, error) {
	var out []Comment
	ropt := &github.PullRequestListCommentsOptions{ListOptions: github.ListOptions{PerPage: 100}}
	for {
		rcs, resp, err := c.c.PullRequests.ListComments(ctx, owner, repo, number, ropt)
		if err != nil {
			return nil, err
		}
		for _, rc := range rcs {
			line := rc.GetLine()
			if line == 0 {
				line = rc.GetOriginalLine() // outdated comments lose their current line
			}
			out = append(out, Comment{
				ID: rc.GetID(), URL: rc.GetHTMLURL(), Author: rc.GetUser().GetLogin(), AuthorID: rc.GetUser().GetID(), Body: rc.GetBody(),
				Path: rc.GetPath(), Line: line, Side: rc.GetSide(), Commit: rc.GetCommitID(),
				InReplyTo: rc.GetInReplyTo(), Kind: "review", ReviewID: rc.GetPullRequestReviewID(), Created: rc.GetCreatedAt().Time, Updated: rc.GetUpdatedAt().Time,
			})
		}
		if resp.NextPage == 0 {
			break
		}
		ropt.Page = resp.NextPage
	}
	iopt := &github.IssueListCommentsOptions{ListOptions: github.ListOptions{PerPage: 100}}
	for {
		ics, resp, err := c.c.Issues.ListComments(ctx, owner, repo, number, iopt)
		if err != nil {
			return nil, err
		}
		for _, ic := range ics {
			out = append(out, Comment{ID: ic.GetID(), URL: ic.GetHTMLURL(), Author: ic.GetUser().GetLogin(), AuthorID: ic.GetUser().GetID(), Body: ic.GetBody(), Kind: "issue", Created: ic.GetCreatedAt().Time, Updated: ic.GetUpdatedAt().Time})
		}
		if resp.NextPage == 0 {
			break
		}
		iopt.Page = resp.NextPage
	}
	return out, nil
}

const (
	MarkerStart   = "<!-- unbottle:start -->"
	MarkerEnd     = "<!-- unbottle:end -->"
	MarkerComment = "<!-- unbottle:comment -->"
)

// MergeBody replaces the Unbottle-managed block in a PR body and keeps anything a human wrote outside it.
func MergeBody(existing, block string) string {
	managed := MarkerStart + "\n" + block + "\n" + MarkerEnd
	i := strings.Index(existing, MarkerStart)
	j := strings.Index(existing, MarkerEnd)
	if i >= 0 && j > i {
		return existing[:i] + managed + existing[j+len(MarkerEnd):]
	}
	if strings.TrimSpace(existing) == "" {
		return managed
	}
	return managed + "\n\n" + existing
}

// ParseRemote extracts owner/repo from common GitHub remote URL forms.
func ParseRemote(u string) (string, string, bool) {
	u = strings.TrimSuffix(strings.TrimSpace(u), ".git")
	for _, p := range []string{"git@github.com:", "ssh://git@github.com/", "https://github.com/", "http://github.com/"} {
		if strings.HasPrefix(u, p) {
			parts := strings.Split(strings.TrimPrefix(u, p), "/")
			if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
				return parts[0], parts[1], true
			}
		}
	}
	return "", "", false
}

type Review struct {
	ID          int64
	URL         string
	Author      string
	AuthorID    int64  // numeric GitHub account ID
	State       string // APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED | PENDING
	Body        string
	Commit      string
	SubmittedAt time.Time
}

type DraftComment struct {
	Path string
	Line int
	Side string
	Body string
}

// SubmitReview posts a review with its batched line comments in one call, so reviewers
// get a single notification. Event is APPROVE, REQUEST_CHANGES or COMMENT.
func (c *Client) SubmitReview(ctx context.Context, owner, repo string, number int, commit, event, body string, comments []DraftComment) (Review, error) {
	req := &github.PullRequestReviewRequest{CommitID: &commit, Event: &event}
	if body != "" {
		req.Body = &body
	}
	for _, dc := range comments {
		dc := dc
		req.Comments = append(req.Comments, &github.DraftReviewComment{Path: &dc.Path, Line: &dc.Line, Side: &dc.Side, Body: &dc.Body})
	}
	r, _, err := c.c.PullRequests.CreateReview(ctx, owner, repo, number, req)
	if err != nil {
		return Review{}, err
	}
	return toReview(r), nil
}

func toReview(r *github.PullRequestReview) Review {
	return Review{
		ID: r.GetID(), URL: r.GetHTMLURL(), Author: r.GetUser().GetLogin(), AuthorID: r.GetUser().GetID(), State: r.GetState(),
		Body: r.GetBody(), Commit: r.GetCommitID(), SubmittedAt: r.GetSubmittedAt().Time,
	}
}

func (c *Client) ListReviews(ctx context.Context, owner, repo string, number int) ([]Review, error) {
	var out []Review
	opt := &github.ListOptions{PerPage: 100}
	for {
		rs, resp, err := c.c.PullRequests.ListReviews(ctx, owner, repo, number, opt)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			out = append(out, toReview(r))
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opt.Page = resp.NextPage
	}
}

// ListReviewComments returns line comments created by a review, used to map batched
// draft comments back to their GitHub IDs after submission.
func (c *Client) ListReviewComments(ctx context.Context, owner, repo string, number int, reviewID int64) ([]Comment, error) {
	cs, _, err := c.c.PullRequests.ListReviewComments(ctx, owner, repo, number, reviewID, &github.ListOptions{PerPage: 100})
	if err != nil {
		return nil, err
	}
	var out []Comment
	for _, rc := range cs {
		out = append(out, Comment{ID: rc.GetID(), URL: rc.GetHTMLURL(), Author: rc.GetUser().GetLogin(), AuthorID: rc.GetUser().GetID(), Body: rc.GetBody(),
			Path: rc.GetPath(), Line: rc.GetLine(), Side: rc.GetSide(), Commit: rc.GetCommitID(), Kind: "review", ReviewID: reviewID})
	}
	return out, nil
}

func (c *Client) Reply(ctx context.Context, owner, repo string, number int, parentID int64, body string) (Comment, error) {
	rc, _, err := c.c.PullRequests.CreateCommentInReplyTo(ctx, owner, repo, number, body, parentID)
	if err != nil {
		return Comment{}, err
	}
	return Comment{ID: rc.GetID(), URL: rc.GetHTMLURL(), Kind: "review"}, nil
}

type Thread struct {
	ID         string // GraphQL node ID
	Resolved   bool
	Outdated   bool
	CommentIDs []int64 // REST database IDs
}

// Threads reads review thread state. Resolution only exists in GitHub's GraphQL API.
func (c *Client) Threads(ctx context.Context, owner, repo string, number int) ([]Thread, error) {
	const q = `query($o:String!,$r:String!,$n:Int!,$after:String){repository(owner:$o,name:$r){pullRequest(number:$n){
	  reviewThreads(first:100,after:$after){pageInfo{hasNextPage endCursor}
	    nodes{id isResolved isOutdated comments(first:100){nodes{databaseId}}}}}}}`
	var out []Thread
	var after *string
	for {
		var res struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct {
							ID         string
							IsResolved bool
							IsOutdated bool
							Comments   struct {
								Nodes []struct{ DatabaseID int64 }
							}
						}
					}
				}
			}
		}
		if err := c.graphql(ctx, q, map[string]any{"o": owner, "r": repo, "n": number, "after": after}, &res); err != nil {
			return nil, err
		}
		rt := res.Repository.PullRequest.ReviewThreads
		for _, n := range rt.Nodes {
			t := Thread{ID: n.ID, Resolved: n.IsResolved, Outdated: n.IsOutdated}
			for _, cm := range n.Comments.Nodes {
				t.CommentIDs = append(t.CommentIDs, cm.DatabaseID)
			}
			out = append(out, t)
		}
		if !rt.PageInfo.HasNextPage {
			return out, nil
		}
		cur := rt.PageInfo.EndCursor
		after = &cur
	}
}

func (c *Client) ResolveThread(ctx context.Context, threadID string, resolved bool) error {
	m := "resolveReviewThread"
	if !resolved {
		m = "unresolveReviewThread"
	}
	return c.graphql(ctx, `mutation($id:ID!){`+m+`(input:{threadId:$id}){thread{id}}}`, map[string]any{"id": threadID}, nil)
}

func (c *Client) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequestWithContext(ctx, "POST", c.graphqlURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.c.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		he := &HTTPError{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
		if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			he.RetryAfter = time.Duration(n) * time.Second
		}
		if resp.StatusCode == 403 && resp.Header.Get("X-RateLimit-Remaining") == "0" {
			he.Message = "rate limit exceeded: " + he.Message
		}
		return he
	}
	var res struct {
		Data   json.RawMessage
		Errors []struct{ Type, Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return fmt.Errorf("graphql: %s: %w", resp.Status, err)
	}
	if len(res.Errors) > 0 {
		return &GraphQLError{Type: res.Errors[0].Type, Message: res.Errors[0].Message}
	}
	if out != nil {
		return json.Unmarshal(res.Data, out)
	}
	return nil
}

type Annotation struct {
	Path      string `json:"path"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Level     string `json:"level"` // notice | warning | failure
	Title     string `json:"title,omitempty"`
	Message   string `json:"message"`
	Side      string `json:"side,omitempty"`
}

type Check struct {
	Name        string       `json:"name"`
	Status      string       `json:"status"`     // queued | in_progress | completed
	Conclusion  string       `json:"conclusion"` // success | failure | neutral | cancelled | skipped | timed_out | action_required
	URL         string       `json:"url"`
	Summary     string       `json:"summary,omitempty"`
	StartedAt   string       `json:"startedAt,omitempty"`
	CompletedAt string       `json:"completedAt,omitempty"`
	Annotations []Annotation `json:"annotations,omitempty"`

	Source          string `json:"source,omitempty"`
	CommitSHA       string `json:"commitSha,omitempty"`
	RevisionsAgo    int    `json:"revisionsAgo,omitempty"`
	AnnotationCount int    `json:"annotationCount,omitempty"`
	Reporter        string `json:"reporter,omitempty"`
	Agent           string `json:"agent,omitempty"`
	Details         string `json:"details,omitempty"`
}

// Checks merges check runs (Actions and Apps) with legacy commit statuses, and fetches
// annotations for runs that have them so failures can be shown on the exact lines.
func (c *Client) Checks(ctx context.Context, owner, repo, sha string) ([]Check, error) {
	var out []Check
	opt := &github.ListCheckRunsOptions{ListOptions: github.ListOptions{PerPage: 100}}
	for {
		res, resp, err := c.c.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opt)
		if err != nil {
			return nil, err
		}
		for _, r := range res.CheckRuns {
			ch := Check{Name: r.GetName(), Status: r.GetStatus(), Conclusion: r.GetConclusion(), URL: r.GetHTMLURL(),
				Summary: r.GetOutput().GetTitle()}
			if r.StartedAt != nil {
				ch.StartedAt = r.StartedAt.Format(time.RFC3339)
			}
			if r.CompletedAt != nil {
				ch.CompletedAt = r.CompletedAt.Format(time.RFC3339)
			}
			if r.GetOutput().GetAnnotationsCount() > 0 {
				anns, _, err := c.c.Checks.ListCheckRunAnnotations(ctx, owner, repo, r.GetID(), &github.ListOptions{PerPage: 100})
				if err == nil {
					for _, a := range anns {
						ch.Annotations = append(ch.Annotations, Annotation{Path: a.GetPath(), StartLine: a.GetStartLine(), EndLine: a.GetEndLine(),
							Level: a.GetAnnotationLevel(), Title: a.GetTitle(), Message: a.GetMessage()})
					}
				}
			}
			out = append(out, ch)
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	st, _, err := c.c.Repositories.GetCombinedStatus(ctx, owner, repo, sha, &github.ListOptions{PerPage: 100})
	if err == nil {
		for _, s := range st.Statuses {
			ch := Check{Name: s.GetContext(), URL: s.GetTargetURL(), Summary: s.GetDescription(), Status: "completed"}
			switch s.GetState() {
			case "pending":
				ch.Status, ch.Conclusion = "in_progress", ""
			case "error":
				ch.Conclusion = "failure"
			default:
				ch.Conclusion = s.GetState()
			}
			out = append(out, ch)
		}
	}
	return out, nil
}

type MergeInfo struct {
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeableState"` // clean | blocked | behind | dirty | unstable | draft | unknown
	Draft          bool   `json:"draft"`
	Merged         bool   `json:"merged"`
	State          string `json:"state"`
	HeadSHA        string `json:"headSha"`
}

func (c *Client) MergeInfo(ctx context.Context, owner, repo string, number int) (MergeInfo, error) {
	p, _, err := c.c.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return MergeInfo{}, err
	}
	return MergeInfo{Mergeable: p.Mergeable, MergeableState: p.GetMergeableState(), Draft: p.GetDraft(), Merged: p.GetMerged(),
		State: p.GetState(), HeadSHA: p.GetHead().GetSHA()}, nil
}

// Merge pins the expected head SHA so nothing pushed after review is merged unseen.
func (c *Client) Merge(ctx context.Context, owner, repo string, number int, method, title, message, sha string) (string, error) {
	res, _, err := c.c.PullRequests.Merge(ctx, owner, repo, number, message, &github.PullRequestOptions{MergeMethod: method, CommitTitle: title, SHA: sha})
	if err != nil {
		return "", err
	}
	return res.GetSHA(), nil
}

func (c *Client) UpdateBranch(ctx context.Context, owner, repo string, number int, headSHA string) error {
	_, _, err := c.c.PullRequests.UpdateBranch(ctx, owner, repo, number, &github.PullRequestBranchUpdateOptions{ExpectedHeadSHA: &headSHA})
	var accepted *github.AcceptedError
	if errors.As(err, &accepted) {
		return nil
	}
	return err
}

func (c *Client) SetState(ctx context.Context, owner, repo string, number int, state string) error {
	_, _, err := c.c.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{State: &state})
	return err
}

// RepoPermission returns the authenticated user's highest permission on a repository
// (admin, maintain, write, triage, read). A 404 means the user can't see it.
func (c *Client) RepoPermission(ctx context.Context, owner, repo string) (string, error) {
	m, err := c.Repo(ctx, owner, repo)
	return m.Permission, err
}

// RepoMeta is what GitHub says is at owner/repo for this client: the repository's
// immutable ID, its current full name (differs after a rename GitHub redirects) and the
// client's permission on it.
type RepoMeta struct {
	ID         int64
	FullName   string
	Permission string
}

func (c *Client) Repo(ctx context.Context, owner, repo string) (RepoMeta, error) {
	r, _, err := c.c.Repositories.Get(ctx, owner, repo)
	if err != nil {
		return RepoMeta{}, err
	}
	m := RepoMeta{ID: r.GetID(), FullName: r.GetFullName()}
	p := r.GetPermissions()
	for _, level := range []string{"admin", "maintain", "push", "triage", "pull"} {
		if p[level] {
			m.Permission = level
			return m, nil
		}
	}
	if !r.GetPrivate() {
		m.Permission = "pull"
	}
	return m, nil
}

// Meta is the people-and-labels side of a PR that Unbottle mirrors locally.
type Meta struct {
	Reviewers     []string `json:"reviewers"`     // requested users (pending review)
	TeamReviewers []string `json:"teamReviewers"` // requested team slugs
	Assignees     []string `json:"assignees"`
	Labels        []Label  `json:"labels"`
	Draft         bool     `json:"draft"`
	BaseRef       string   `json:"baseRef"`
}

type Label struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

func (c *Client) Meta(ctx context.Context, owner, repo string, number int) (Meta, error) {
	p, _, err := c.c.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return Meta{}, err
	}
	return metaOf(p), nil
}

func metaOf(p *github.PullRequest) Meta {
	m := Meta{Reviewers: []string{}, TeamReviewers: []string{}, Assignees: []string{}, Labels: []Label{}, Draft: p.GetDraft(), BaseRef: p.GetBase().GetRef()}
	for _, u := range p.RequestedReviewers {
		m.Reviewers = append(m.Reviewers, u.GetLogin())
	}
	for _, t := range p.RequestedTeams {
		m.TeamReviewers = append(m.TeamReviewers, t.GetSlug())
	}
	for _, u := range p.Assignees {
		m.Assignees = append(m.Assignees, u.GetLogin())
	}
	for _, l := range p.Labels {
		m.Labels = append(m.Labels, Label{l.GetName(), l.GetColor()})
	}
	return m
}

func (c *Client) RequestReviewers(ctx context.Context, owner, repo string, number int, users, teams []string) error {
	_, _, err := c.c.PullRequests.RequestReviewers(ctx, owner, repo, number, github.ReviewersRequest{Reviewers: users, TeamReviewers: teams})
	return err
}

func (c *Client) RemoveReviewers(ctx context.Context, owner, repo string, number int, users, teams []string) error {
	_, err := c.c.PullRequests.RemoveReviewers(ctx, owner, repo, number, github.ReviewersRequest{Reviewers: users, TeamReviewers: teams})
	return err
}

func (c *Client) AddAssignees(ctx context.Context, owner, repo string, number int, users []string) error {
	_, _, err := c.c.Issues.AddAssignees(ctx, owner, repo, number, users)
	return err
}

func (c *Client) RemoveAssignees(ctx context.Context, owner, repo string, number int, users []string) error {
	_, _, err := c.c.Issues.RemoveAssignees(ctx, owner, repo, number, users)
	return err
}

func (c *Client) SetLabels(ctx context.Context, owner, repo string, number int, labels []string) error {
	if labels == nil {
		labels = []string{}
	}
	_, _, err := c.c.Issues.ReplaceLabelsForIssue(ctx, owner, repo, number, labels)
	return err
}

func (c *Client) SetBase(ctx context.Context, owner, repo string, number int, base string) error {
	_, _, err := c.c.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{Base: &github.PullRequestBranch{Ref: &base}})
	return err
}

// SetDraft converts between draft and ready for review. GitHub only exposes this through
// GraphQL mutations keyed by the PR's node ID.
func (c *Client) SetDraft(ctx context.Context, owner, repo string, number int, draft bool) error {
	p, _, err := c.c.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return err
	}
	m := "markPullRequestReadyForReview"
	if draft {
		m = "convertPullRequestToDraft"
	}
	return c.graphql(ctx, `mutation($id:ID!){`+m+`(input:{pullRequestId:$id}){pullRequest{isDraft}}}`, map[string]any{"id": p.GetNodeID()}, nil)
}

type Candidate struct {
	Login     string `json:"login"`
	AvatarURL string `json:"avatarUrl,omitempty"`
	Team      bool   `json:"team,omitempty"`
	Name      string `json:"name,omitempty"`
}

// Candidates lists people and teams who can be asked to review, and the repo's labels.
func (c *Client) Candidates(ctx context.Context, owner, repo string) ([]Candidate, []Label, error) {
	var people []Candidate
	opt := &github.ListOptions{PerPage: 100}
	for {
		us, resp, err := c.c.Issues.ListAssignees(ctx, owner, repo, opt)
		if err != nil {
			return nil, nil, err
		}
		for _, u := range us {
			people = append(people, Candidate{Login: u.GetLogin(), AvatarURL: u.GetAvatarURL()})
		}
		if resp.NextPage == 0 || len(people) >= 500 {
			break
		}
		opt.Page = resp.NextPage
	}
	if ts, _, err := c.c.Repositories.ListTeams(ctx, owner, repo, &github.ListOptions{PerPage: 100}); err == nil {
		for _, t := range ts {
			people = append(people, Candidate{Login: t.GetSlug(), Name: t.GetName(), Team: true})
		}
	}
	var labels []Label
	lopt := &github.ListOptions{PerPage: 100}
	for {
		ls, resp, err := c.c.Issues.ListLabels(ctx, owner, repo, lopt)
		if err != nil {
			return people, labels, nil
		}
		for _, l := range ls {
			labels = append(labels, Label{l.GetName(), l.GetColor()})
		}
		if resp.NextPage == 0 {
			break
		}
		lopt.Page = resp.NextPage
	}
	return people, labels, nil
}

func (c *Client) EditComment(ctx context.Context, owner, repo, kind string, id int64, body string) error {
	if kind == "issue" {
		_, _, err := c.c.Issues.EditComment(ctx, owner, repo, id, &github.IssueComment{Body: &body})
		return err
	}
	_, _, err := c.c.PullRequests.EditComment(ctx, owner, repo, id, &github.PullRequestComment{Body: &body})
	return err
}

func (c *Client) DeleteComment(ctx context.Context, owner, repo, kind string, id int64) error {
	var err error
	if kind == "issue" {
		_, err = c.c.Issues.DeleteComment(ctx, owner, repo, id)
	} else {
		_, err = c.c.PullRequests.DeleteComment(ctx, owner, repo, id)
	}
	return err
}

// FileChange replaces a file's content in a commit.
type FileChange struct {
	Path    string
	Content string
	Mode    string // git file mode, e.g. 100644
}

// CommitFiles creates one commit on branch with the given file contents, parented on
// expectedHead. It refuses (409-like error) if the branch moved, so nothing is overwritten.
func (c *Client) CommitFiles(ctx context.Context, owner, repo, branch, expectedHead, message string, files []FileChange) (string, error) {
	ref, _, err := c.c.Git.GetRef(ctx, owner, repo, "heads/"+branch)
	if err != nil {
		return "", err
	}
	if ref.GetObject().GetSHA() != expectedHead {
		return "", fmt.Errorf("branch %s moved to %.7s; refresh and try again", branch, ref.GetObject().GetSHA())
	}
	parent, _, err := c.c.Git.GetCommit(ctx, owner, repo, expectedHead)
	if err != nil {
		return "", err
	}
	var entries []*github.TreeEntry
	for _, f := range files {
		f := f
		enc := "utf-8"
		blob, _, err := c.c.Git.CreateBlob(ctx, owner, repo, &github.Blob{Content: &f.Content, Encoding: &enc})
		if err != nil {
			return "", fmt.Errorf("blob %s: %w", f.Path, err)
		}
		mode := f.Mode
		if mode == "" {
			mode = "100644"
		}
		typ := "blob"
		entries = append(entries, &github.TreeEntry{Path: &f.Path, Mode: &mode, Type: &typ, SHA: blob.SHA})
	}
	tree, _, err := c.c.Git.CreateTree(ctx, owner, repo, parent.GetTree().GetSHA(), entries)
	if err != nil {
		return "", err
	}
	commit, _, err := c.c.Git.CreateCommit(ctx, owner, repo, &github.Commit{
		Message: &message, Tree: tree, Parents: []*github.Commit{{SHA: &expectedHead}},
	}, nil)
	if err != nil {
		return "", err
	}
	sha := commit.GetSHA()
	ref.Object.SHA = &sha
	if _, _, err := c.c.Git.UpdateRef(ctx, owner, repo, ref, false); err != nil {
		return "", err
	}
	return sha, nil
}

type AutoMerge struct {
	Enabled     bool   `json:"enabled"`
	Method      string `json:"method,omitempty"` // MERGE | SQUASH | REBASE
	EnabledBy   string `json:"enabledBy,omitempty"`
	CommitTitle string `json:"commitTitle,omitempty"`
}

func (c *Client) prNode(ctx context.Context, owner, repo string, number int) (string, error) {
	p, _, err := c.c.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return "", err
	}
	return p.GetNodeID(), nil
}

func (c *Client) AutoMergeState(ctx context.Context, owner, repo string, number int) (AutoMerge, error) {
	var res struct {
		Repository struct {
			PullRequest struct {
				AutoMergeRequest *struct {
					MergeMethod    string
					CommitHeadline string
					EnabledBy      struct{ Login string }
				}
			}
		}
	}
	err := c.graphql(ctx, `query($o:String!,$r:String!,$n:Int!){repository(owner:$o,name:$r){pullRequest(number:$n){
	  autoMergeRequest{mergeMethod commitHeadline enabledBy{login}}}}}`, map[string]any{"o": owner, "r": repo, "n": number}, &res)
	if err != nil {
		return AutoMerge{}, err
	}
	a := res.Repository.PullRequest.AutoMergeRequest
	if a == nil {
		return AutoMerge{}, nil
	}
	return AutoMerge{Enabled: true, Method: a.MergeMethod, EnabledBy: a.EnabledBy.Login, CommitTitle: a.CommitHeadline}, nil
}

// EnableAutoMerge asks GitHub to merge once requirements pass. expectedHead pins the
// reviewed commit, like Merge does.
func (c *Client) EnableAutoMerge(ctx context.Context, owner, repo string, number int, method, title, expectedHead string) error {
	id, err := c.prNode(ctx, owner, repo, number)
	if err != nil {
		return err
	}
	vars := map[string]any{"id": id, "m": strings.ToUpper(method), "h": expectedHead}
	q := `mutation($id:ID!,$m:PullRequestMergeMethod!,$h:GitObjectID){enablePullRequestAutoMerge(input:{pullRequestId:$id,mergeMethod:$m,expectedHeadOid:$h}){clientMutationId}}`
	if title != "" {
		vars["t"] = title
		q = `mutation($id:ID!,$m:PullRequestMergeMethod!,$h:GitObjectID,$t:String){enablePullRequestAutoMerge(input:{pullRequestId:$id,mergeMethod:$m,expectedHeadOid:$h,commitHeadline:$t}){clientMutationId}}`
	}
	return c.graphql(ctx, q, vars, nil)
}

func (c *Client) DisableAutoMerge(ctx context.Context, owner, repo string, number int) error {
	id, err := c.prNode(ctx, owner, repo, number)
	if err != nil {
		return err
	}
	return c.graphql(ctx, `mutation($id:ID!){disablePullRequestAutoMerge(input:{pullRequestId:$id}){clientMutationId}}`, map[string]any{"id": id}, nil)
}

// ViewedFiles returns the files the authenticated user marked viewed on GitHub.
// GitHub resets a file to unviewed when it changes, so this is per current head.
func (c *Client) ViewedFiles(ctx context.Context, owner, repo string, number int) (map[string]bool, error) {
	out := map[string]bool{}
	var after *string
	for {
		var res struct {
			Repository struct {
				PullRequest struct {
					Files struct {
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct {
							Path              string
							ViewerViewedState string
						}
					}
				}
			}
		}
		err := c.graphql(ctx, `query($o:String!,$r:String!,$n:Int!,$after:String){repository(owner:$o,name:$r){pullRequest(number:$n){
		  files(first:100,after:$after){pageInfo{hasNextPage endCursor} nodes{path viewerViewedState}}}}}`,
			map[string]any{"o": owner, "r": repo, "n": number, "after": after}, &res)
		if err != nil {
			return nil, err
		}
		f := res.Repository.PullRequest.Files
		for _, n := range f.Nodes {
			if n.ViewerViewedState == "VIEWED" {
				out[n.Path] = true
			}
		}
		if !f.PageInfo.HasNextPage {
			return out, nil
		}
		cur := f.PageInfo.EndCursor
		after = &cur
	}
}

func (c *Client) SetFileViewed(ctx context.Context, owner, repo string, number int, path string, viewed bool) error {
	id, err := c.prNode(ctx, owner, repo, number)
	if err != nil {
		return err
	}
	m := "markFileAsViewed"
	if !viewed {
		m = "unmarkFileAsViewed"
	}
	return c.graphql(ctx, `mutation($id:ID!,$p:String!){`+m+`(input:{pullRequestId:$id,path:$p}){clientMutationId}}`, map[string]any{"id": id, "p": path}, nil)
}
