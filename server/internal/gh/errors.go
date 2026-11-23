package gh

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v74/github"
)

// HTTPError is a non-2xx answer from an endpoint go-github doesn't wrap (GraphQL).
type HTTPError struct {
	Status     int
	Message    string
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return "github: " + strconv.Itoa(e.Status) + ": " + e.Message }

// GraphQLError is an error GitHub reported inside a 200 GraphQL response.
type GraphQLError struct {
	Type    string
	Message string
}

func (e *GraphQLError) Error() string { return "graphql: " + e.Message }

// OAuthError is a definitive refusal from GitHub's token endpoint (e.g. a revoked or
// expired refresh token), as opposed to not reaching it.
type OAuthError struct {
	Code        string
	Description string
}

func (e *OAuthError) Error() string { return "github oauth: " + e.Code + ": " + e.Description }

// Failure says how a failed GitHub call should be treated.
type Failure struct {
	Status int           // HTTP status; 0 when GitHub wasn't reached or answered in GraphQL
	Retry  bool          // transient: outage, 5xx, timeout or rate limit
	After  time.Duration // delay GitHub asked for, if any
}

// Classify sorts an error from this package into transient (retry later) or definitive.
// Unknown errors count as transient: a request that may not have been answered must not be
// treated as a rejection.
func Classify(err error) Failure {
	if err == nil {
		return Failure{}
	}
	var rl *github.RateLimitError
	if errors.As(err, &rl) {
		return Failure{Status: 403, Retry: true, After: time.Until(rl.Rate.Reset.Time)}
	}
	var ab *github.AbuseRateLimitError
	if errors.As(err, &ab) {
		f := Failure{Status: 403, Retry: true, After: time.Minute}
		if ab.RetryAfter != nil {
			f.After = *ab.RetryAfter
		}
		return f
	}
	var er *github.ErrorResponse
	if errors.As(err, &er) && er.Response != nil {
		return statusFailure(er.Response.StatusCode, er.Message, er.Response.Header)
	}
	var he *HTTPError
	if errors.As(err, &he) {
		f := statusFailure(he.Status, he.Message, nil)
		if he.RetryAfter > f.After {
			f.After = he.RetryAfter
		}
		return f
	}
	var ge *GraphQLError
	if errors.As(err, &ge) {
		m := strings.ToLower(ge.Message)
		switch {
		case ge.Type == "RATE_LIMITED" || strings.Contains(m, "rate limit"):
			return Failure{Retry: true, After: time.Minute}
		case strings.Contains(m, "something went wrong") || strings.Contains(m, "timeout") || strings.Contains(m, "timed out"):
			return Failure{Retry: true}
		case ge.Type == "NOT_FOUND":
			return Failure{Status: 404}
		case ge.Type == "FORBIDDEN":
			return Failure{Status: 403}
		}
		return Failure{Status: 422}
	}
	var oe *OAuthError
	if errors.As(err, &oe) {
		return Failure{Status: 401}
	}
	var ue *url.Error
	var ne net.Error
	if errors.As(err, &ue) || errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return Failure{Retry: true}
	}
	return Failure{Retry: true}
}

func statusFailure(code int, msg string, h http.Header) Failure {
	f := Failure{Status: code}
	if ra := h.Get("Retry-After"); ra != "" {
		if n, err := strconv.Atoi(ra); err == nil {
			f.After = time.Duration(n) * time.Second
		}
	}
	switch {
	case code == 429 || code >= 500:
		f.Retry = true
	case code == 403 && (h.Get("X-RateLimit-Remaining") == "0" || strings.Contains(strings.ToLower(msg), "rate limit")):
		f.Retry = true
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && f.After == 0 {
			f.After = time.Until(time.Unix(reset, 0))
		}
	}
	if f.Retry && f.After < 0 {
		f.After = 0
	}
	return f
}

// Describe renders a GitHub error for people: status and GitHub's message, without the
// request URL.
func Describe(err error) string {
	var er *github.ErrorResponse
	if errors.As(err, &er) && er.Response != nil {
		msg := er.Message
		if msg == "" {
			msg = http.StatusText(er.Response.StatusCode)
		}
		return strconv.Itoa(er.Response.StatusCode) + " " + msg
	}
	var he *HTTPError
	if errors.As(err, &he) {
		return strconv.Itoa(he.Status) + " " + he.Message
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		if errors.Is(ue.Err, context.DeadlineExceeded) || ue.Timeout() {
			return "GitHub didn't answer in time"
		}
		return "can't reach GitHub: " + ue.Err.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "GitHub didn't answer in time"
	}
	return err.Error()
}

// placementFields are the inputs that anchor a review comment to GitHub's diff.
var placementFields = map[string]bool{"line": true, "start_line": true, "side": true, "start_side": true, "path": true, "position": true, "diff_hunk": true}

// IsPlacementError reports a 422 in which GitHub refused a review comment's position in its
// diff (line or path not part of the diff), as opposed to the review or comment itself:
// authorship rules, a commit that isn't in the PR, or validation without detail. Only
// these may be retried without the inline anchors.
func IsPlacementError(err error) bool {
	var er *github.ErrorResponse
	if !errors.As(err, &er) || er.Response == nil || er.Response.StatusCode != 422 {
		return false
	}
	texts := []string{er.Message}
	for _, e := range er.Errors {
		field := e.Field
		if i := strings.LastIndex(field, "."); i >= 0 {
			field = field[i+1:]
		}
		resource := strings.ToLower(e.Resource)
		if placementFields[field] && (resource == "" || strings.Contains(resource, "pullrequestreview")) {
			return true
		}
		texts = append(texts, e.Message)
	}
	for _, t := range texts {
		t = strings.ToLower(t)
		for _, p := range []string{"line could not be resolved", "path could not be resolved", "position could not be resolved", "must be part of the diff", "pull_request_review_thread.line", "pull_request_review_thread.path", "pull_request_review_thread.start_line", "pull_request_review_thread.diff_hunk"} {
			if strings.Contains(t, p) {
				return true
			}
		}
	}
	return false
}

func IsCommitOutsidePR(err error) bool {
	var er *github.ErrorResponse
	if !errors.As(err, &er) || er.Response == nil || er.Response.StatusCode != 422 {
		return false
	}
	texts := []string{er.Message}
	for _, e := range er.Errors {
		field := e.Field
		if i := strings.LastIndex(field, "."); i >= 0 {
			field = field[i+1:]
		}
		if (field == "commit_id" || field == "end_commit_oid" || field == "start_commit_oid") && strings.Contains(strings.ToLower(e.Resource), "pullrequestreviewcomment") {
			return true
		}
		texts = append(texts, e.Message)
	}
	for _, t := range texts {
		t = strings.ToLower(t)
		if strings.Contains(t, "not part of the pull request") && (strings.Contains(t, "commit_id") || strings.Contains(t, "commit_oid")) {
			return true
		}
	}
	return false
}

// IsNotFound reports a definitive 404 (or GraphQL NOT_FOUND).
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	f := Classify(err)
	return !f.Retry && f.Status == 404
}

// Hidden markers tie a GitHub copy to the Unbottle object it mirrors, so an operation
// whose outcome was unknown (timeout, crash) is found instead of posted twice.
const markerPrefix = "<!-- unbottle:ref="

var markerRe = regexp.MustCompile(`\s*<!-- unbottle:ref=([A-Za-z0-9_-]{8,64}) -->`)

// WithMarker appends the hidden marker for key to body.
func WithMarker(body, key string) string {
	if key == "" {
		return body
	}
	return body + "\n\n" + markerPrefix + key + " -->"
}

// SplitMarker removes Unbottle markers from body and returns the first key found.
func SplitMarker(body string) (key, clean string) {
	if !strings.Contains(body, markerPrefix) {
		return "", body
	}
	if m := markerRe.FindStringSubmatch(body); m != nil {
		key = m[1]
	}
	return key, markerRe.ReplaceAllString(body, "")
}
