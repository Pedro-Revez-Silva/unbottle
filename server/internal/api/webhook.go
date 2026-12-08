package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// webhook keeps Unbottle in sync with GitHub: pushes refresh PR heads, and PRs/comments
// opened on github.com flow in. Deliveries are deduplicated by GitHub's delivery ID.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) error {
	if s.WebhookSecret == "" {
		return errf(503, "webhooks disabled: UNBOTTLE_WEBHOOK_SECRET not set")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 25<<20))
	if err != nil {
		return err
	}
	if !validGitHubSignature(s.WebhookSecret, body, r.Header.Get("X-Hub-Signature-256")) {
		return errf(401, "bad signature")
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if delivery != "" {
		res, err := s.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO webhook_deliveries(id) VALUES(?)`, delivery)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ok(w, map[string]string{"status": "duplicate"})
		}
	}
	ev, err := parseGitHubWebhook(body)
	if err != nil {
		return err
	}
	// Matched by GitHub's immutable repository ID, not the (reusable) owner/name.
	repo, err := s.loadRepo(r.Context(), "github_repo_id=? AND github_repo_id>0 AND identity_conflict=''", ev.Repository.ID)
	if err != nil {
		return ok(w, map[string]string{"status": "ignored: repo not registered"})
	}
	kind := r.Header.Get("X-GitHub-Event")
	ctx := r.Context()
	// The work is recorded durably and done by the reconciler, so GitHub gets a quick answer
	// and nothing is lost if Unbottle restarts before handling it.
	switch kind {
	case "push":
		if err := s.noteInbound(ctx, fmt.Sprintf("fetch:%d", repo.ID), repo.ID, 0); err != nil {
			return err
		}
	case "pull_request", "pull_request_review_comment", "issue_comment", "pull_request_review", "pull_request_review_thread":
		n := ev.prNumber()
		if n == 0 {
			return ok(w, map[string]string{"status": "ignored"})
		}
		if kind != "pull_request" {
			// Discussion on a PR Unbottle doesn't track isn't imported by itself.
			var id int64
			if s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, n).Scan(&id) != nil {
				return ok(w, map[string]string{"status": "ignored: PR not tracked"})
			}
		}
		if err := s.noteInbound(ctx, fmt.Sprintf("pr:%d:%d", repo.ID, n), repo.ID, n); err != nil {
			return err
		}
	case "check_run", "check_suite", "status":
		s.checks.invalidate("")
		rows, err := s.DB.QueryContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			s.Events.Publish(Event{Type: "status", PR: id})
		}
	default:
		return ok(w, map[string]string{"status": "ignored", "event": kind})
	}
	return writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued", "event": kind})
}

type githubWebhookEvent struct {
	Action     string `json:"action"`
	Repository struct {
		ID    int64  `json:"id"`
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"repository"`
	PullRequest *struct {
		Number int `json:"number"`
	} `json:"pull_request"`
	Issue *struct {
		Number      int       `json:"number"`
		PullRequest *struct{} `json:"pull_request"`
	} `json:"issue"`
}

func validGitHubSignature(secret string, body []byte, header string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(header))
}

func parseGitHubWebhook(body []byte) (githubWebhookEvent, error) {
	var ev githubWebhookEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return githubWebhookEvent{}, errf(400, "invalid payload")
	}
	return ev, nil
}

func (ev githubWebhookEvent) prNumber() int {
	if ev.PullRequest != nil {
		return ev.PullRequest.Number
	}
	if ev.Issue != nil && ev.Issue.PullRequest != nil {
		return ev.Issue.Number
	}
	return 0
}
