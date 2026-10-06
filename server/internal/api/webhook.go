package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
)

// webhook keeps Unbottle in sync with GitHub: pushes refresh PR heads, and PRs/comments
// opened on github.com flow in. Deliveries are deduplicated by GitHub's delivery ID.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 25<<20))
	if err != nil {
		return err
	}
	if s.WebhookSecret == "" {
		return errf(503, "webhooks disabled: UNBOTTLE_WEBHOOK_SECRET not set")
	}
	mac := hmac.New(sha256.New, []byte(s.WebhookSecret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(r.Header.Get("X-Hub-Signature-256"))) {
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
	var ev struct {
		Action     string `json:"action"`
		Repository struct {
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
	if err := json.Unmarshal(body, &ev); err != nil {
		return errf(400, "invalid payload")
	}
	repo, err := s.loadRepo(r.Context(), "github_owner=? COLLATE NOCASE AND github_repo=? COLLATE NOCASE", ev.Repository.Owner.Login, ev.Repository.Name)
	if err != nil {
		return ok(w, map[string]string{"status": "ignored: repo not registered"})
	}
	kind := r.Header.Get("X-GitHub-Event")
	// Respond quickly; GitHub times out after 10s and fetches can take longer.
	go s.handleEvent(context.Background(), repo, kind, ev.PullRequest, ev.Issue)
	return writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued", "event": kind})
}

func (s *Server) handleEvent(ctx context.Context, repo Repo, kind string, pr *struct {
	Number int `json:"number"`
}, issue *struct {
	Number      int       `json:"number"`
	PullRequest *struct{} `json:"pull_request"`
}) {
	log := slog.With("repo", repo.Name, "event", kind)
	switch kind {
	case "push":
		if err := s.fetch(ctx, repo); err != nil {
			log.Error("fetch", "err", err)
			return
		}
		rows, err := s.DB.QueryContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
		if err != nil {
			return
		}
		var ids []int64
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			if _, err := s.refresh(ctx, id, false); err != nil {
				log.Warn("refresh", "pr", id, "err", err)
			}
		}
	case "pull_request":
		if pr == nil || !s.hasGH(ctx, repo) {
			return
		}
		gp, err := s.ghc(ctx, repo).GetPR(ctx, repo.GitHubOwner, repo.GitHubRepo, pr.Number)
		if err != nil {
			log.Error("get PR", "err", err)
			return
		}
		if err := s.fetch(ctx, repo); err != nil {
			log.Error("fetch", "err", err)
			return
		}
		id, _, err := s.upsertGitHubPR(ctx, repo, gp)
		if err != nil {
			log.Error("upsert PR", "err", err)
			return
		}
		s.refresh(ctx, id, false)
		s.Events.Publish(Event{Type: "pr", PR: id})
	case "check_run", "check_suite", "status":
		s.checks.invalidate("")
		rows, err := s.DB.QueryContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND state='open'`, repo.ID)
		if err != nil {
			return
		}
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			s.Events.Publish(Event{Type: "status", PR: id})
		}
		rows.Close()
	case "pull_request_review_comment", "issue_comment", "pull_request_review", "pull_request_review_thread":
		n := 0
		if pr != nil {
			n = pr.Number
		} else if issue != nil && issue.PullRequest != nil {
			n = issue.Number
		}
		if n == 0 {
			return
		}
		var id int64
		if err := s.DB.QueryRowContext(ctx, `SELECT id FROM prs WHERE repo_id=? AND github_number=?`, repo.ID, n).Scan(&id); err != nil {
			return
		}
		p, _, err := s.loadPR(ctx, id)
		if err != nil {
			return
		}
		if _, err := s.pullComments(ctx, p, repo); err != nil {
			log.Error("pull comments", "err", err)
		}
		if kind == "pull_request_review" {
			if _, err := s.pullReviews(ctx, p, repo); err != nil {
				log.Error("pull reviews", "err", err)
			}
		}
	}
}
