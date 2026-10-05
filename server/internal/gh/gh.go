package gh

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/go-github/v74/github"
)

// Client wraps the GitHub REST API. The PoC uses a user token; a GitHub App with
// user-to-server tokens slots in here later without changing callers.
type Client struct {
	c     *github.Client
	Login string
}

func New(ctx context.Context, token string) (*Client, error) {
	c := github.NewClient(nil).WithAuthToken(token)
	u, _, err := c.Users.Get(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("github auth: %w", err)
	}
	return &Client{c: c, Login: u.GetLogin()}, nil
}

type PR struct {
	Number  int
	URL     string
	Title   string
	Body    string
	Author  string
	BaseRef string
	HeadRef string
	HeadSHA string
	State   string
}

func toPR(p *github.PullRequest) PR {
	state := p.GetState()
	if p.GetMerged() || p.MergedAt != nil {
		state = "merged"
	}
	return PR{
		Number: p.GetNumber(), URL: p.GetHTMLURL(), Title: p.GetTitle(), Body: p.GetBody(),
		Author: p.GetUser().GetLogin(), BaseRef: p.GetBase().GetRef(), HeadRef: p.GetHead().GetRef(),
		HeadSHA: p.GetHead().GetSHA(), State: state,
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
	ID     int64
	URL    string
	Author string
	Body   string
	Path   string
	Line   int
	Side   string
	Commit string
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
	return Comment{ID: rc.GetID(), URL: rc.GetHTMLURL()}, nil
}

func (c *Client) IssueComment(ctx context.Context, owner, repo string, number int, body string) (Comment, error) {
	ic, _, err := c.c.Issues.CreateComment(ctx, owner, repo, number, &github.IssueComment{Body: &body})
	if err != nil {
		return Comment{}, err
	}
	return Comment{ID: ic.GetID(), URL: ic.GetHTMLURL()}, nil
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
			out = append(out, Comment{
				ID: rc.GetID(), URL: rc.GetHTMLURL(), Author: rc.GetUser().GetLogin(), Body: rc.GetBody(),
				Path: rc.GetPath(), Line: rc.GetLine(), Side: rc.GetSide(), Commit: rc.GetCommitID(),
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
			out = append(out, Comment{ID: ic.GetID(), URL: ic.GetHTMLURL(), Author: ic.GetUser().GetLogin(), Body: ic.GetBody()})
		}
		if resp.NextPage == 0 {
			break
		}
		iopt.Page = resp.NextPage
	}
	return out, nil
}

const (
	MarkerStart   = "<!-- lens:start -->"
	MarkerEnd     = "<!-- lens:end -->"
	MarkerComment = "<!-- lens:comment -->"
)

// MergeBody replaces the Lens-managed block in a PR body and keeps anything a human wrote outside it.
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
