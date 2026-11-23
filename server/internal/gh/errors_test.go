package gh

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/go-github/v74/github"
)

func TestClassify(t *testing.T) {
	resp := func(code int, h http.Header) *github.ErrorResponse {
		if h == nil {
			h = http.Header{}
		}
		return &github.ErrorResponse{Response: &http.Response{StatusCode: code, Header: h}, Message: "x"}
	}
	cases := []struct {
		name   string
		err    error
		retry  bool
		status int
		after  time.Duration
	}{
		{"server error", resp(502, nil), true, 502, 0},
		{"too many requests", resp(429, http.Header{"Retry-After": {"30"}}), true, 429, 30 * time.Second},
		{"primary rate limit", resp(403, http.Header{"X-Ratelimit-Remaining": {"0"}}), true, 403, 0},
		{"forbidden", resp(403, nil), false, 403, 0},
		{"not found", resp(404, nil), false, 404, 0},
		{"validation", resp(422, nil), false, 422, 0},
		{"bad credentials", resp(401, nil), false, 401, 0},
		{"network", &url.Error{Op: "Post", URL: "x", Err: errors.New("connection refused")}, true, 0, 0},
		{"timeout", context.DeadlineExceeded, true, 0, 0},
		{"graphql rate limit", &GraphQLError{Type: "RATE_LIMITED", Message: "API rate limit exceeded"}, true, 0, time.Minute},
		{"graphql not found", &GraphQLError{Type: "NOT_FOUND", Message: "Could not resolve"}, false, 404, 0},
		{"graphql 502", &HTTPError{Status: 502, Message: "bad gateway"}, true, 502, 0},
		{"oauth refusal", &OAuthError{Code: "bad_refresh_token"}, false, 401, 0},
	}
	for _, c := range cases {
		f := Classify(c.err)
		if f.Retry != c.retry || f.Status != c.status || f.After != c.after {
			t.Errorf("%s: got %+v, want retry=%v status=%d after=%s", c.name, f, c.retry, c.status, c.after)
		}
	}
	if !IsNotFound(resp(404, nil)) || IsNotFound(resp(500, nil)) {
		t.Error("IsNotFound")
	}
}

func TestMarkers(t *testing.T) {
	body := WithMarker("Looks good.\n\n```go\nx := 1\n```", "abc123def456")
	key, clean := SplitMarker(body)
	if key != "abc123def456" || clean != "Looks good.\n\n```go\nx := 1\n```" {
		t.Fatalf("round trip: %q %q", key, clean)
	}
	if key, clean := SplitMarker(WithMarker("", "abc123def456")); key != "abc123def456" || clean != "" {
		t.Fatalf("empty body: %q %q", key, clean)
	}
	if key, clean := SplitMarker("plain <!-- other --> text"); key != "" || clean != "plain <!-- other --> text" {
		t.Fatalf("unmarked body changed: %q %q", key, clean)
	}
}

func TestIsPlacementError(t *testing.T) {
	resp := func(code int, msg string, errs ...github.Error) error {
		return &github.ErrorResponse{Response: &http.Response{StatusCode: code, Header: http.Header{}}, Message: msg, Errors: errs}
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"structured line", resp(422, "Validation Failed", github.Error{Resource: "PullRequestReviewComment", Field: "line", Code: "invalid", Message: "Line could not be resolved"}), true},
		{"thread field", resp(422, "Validation Failed", github.Error{Resource: "PullRequestReviewComment", Field: "pull_request_review_thread.line", Code: "custom"}), true},
		{"string error", resp(422, "Unprocessable Entity", github.Error{Message: "Path could not be resolved"}), true},
		{"message only", resp(422, "pull_request_review_thread.line must be part of the diff"), true},
		{"generic validation", resp(422, "Validation Failed"), false},
		{"own pull request", resp(422, "Unprocessable Entity", github.Error{Message: "Can not request changes on your own pull request"}), false},
		{"commit not in PR", resp(422, "Validation Failed", github.Error{Resource: "PullRequestReview", Field: "commit_id", Code: "invalid"}), false},
		{"other resource line", resp(422, "Validation Failed", github.Error{Resource: "Issue", Field: "line", Code: "invalid"}), false},
		{"rate limit", resp(403, "API rate limit exceeded"), false},
		{"auth", resp(401, "Bad credentials"), false},
		{"server error", resp(502, "Line could not be resolved"), false},
		{"network", &url.Error{Op: "Post", URL: "x", Err: errors.New("connection reset")}, false},
	}
	for _, c := range cases {
		if got := IsPlacementError(c.err); got != c.want {
			t.Errorf("%s: IsPlacementError = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsCommitOutsidePR(t *testing.T) {
	resp := func(code int, msg string, errs ...github.Error) error {
		return &github.ErrorResponse{Response: &http.Response{StatusCode: code, Header: http.Header{}}, Message: msg, Errors: errs}
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"thread end commit", resp(422, "Validation Failed", github.Error{Resource: "PullRequestReviewComment", Field: "pull_request_review_thread.end_commit_oid", Code: "custom", Message: "pull_request_review_thread.end_commit_oid is not part of the pull request"}), true},
		{"commit id field", resp(422, "Validation Failed", github.Error{Resource: "PullRequestReviewComment", Field: "commit_id", Code: "invalid"}), true},
		{"message only", resp(422, "commit_id is not part of the pull request"), true},
		{"review resource", resp(422, "Validation Failed", github.Error{Resource: "PullRequestReview", Field: "commit_id", Code: "invalid"}), false},
		{"line placement", resp(422, "Validation Failed", github.Error{Resource: "PullRequestReviewComment", Field: "line", Code: "invalid", Message: "Line could not be resolved"}), false},
		{"generic validation", resp(422, "Validation Failed"), false},
		{"server error", resp(502, "commit_id is not part of the pull request"), false},
		{"network", &url.Error{Op: "Post", URL: "x", Err: errors.New("connection reset")}, false},
	}
	for _, c := range cases {
		if got := IsCommitOutsidePR(c.err); got != c.want {
			t.Errorf("%s: IsCommitOutsidePR = %v, want %v", c.name, got, c.want)
		}
	}
}
