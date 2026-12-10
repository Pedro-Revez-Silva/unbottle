package api

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
)

// Inbox groups open PRs by what the caller should do next. Everything is computed from
// local state (mirrored meta, reviews, revisions), so it's one query plus in-memory work.
type InboxItem struct {
	PR
	Reason    string `json:"reason"`              // why it's in this group, in plain words
	WaitingOn string `json:"waitingOn,omitempty"` // for my PRs: reviewers | changes | checks | merge | me
	MyReview  string `json:"myReview,omitempty"`  // my latest verdict
	Updated   bool   `json:"updatedSinceReview"`  // pushed since my last review
	Approvals int    `json:"approvals"`
	Changes   int    `json:"changesRequested"`
	Open      int    `json:"openThreads"`
}

type Inbox struct {
	ReviewRequested []InboxItem `json:"reviewRequested"`
	Mine            []InboxItem `json:"mine"`
	UpdatedSince    []InboxItem `json:"updatedSinceReview"`
	Assigned        []InboxItem `json:"assigned"`
	Recent          []InboxItem `json:"recent"`
}

func (s *Server) inbox(w http.ResponseWriter, r *http.Request) error {
	// GitHub-backed PR metadata names GitHub logins, so only match those when the caller has
	// a linked GitHub account. Native Unbottle-hosted PRs match the caller's local handle.
	localMe := strings.ToLower(s.user(r))
	ghMe := ""
	if id, ok := auth.FromContext(r.Context()); ok && id.User.GitHubID != 0 {
		ghMe = localMe
	}
	uid := userIDOf(r.Context())
	readable, err := s.readableRepoIDs(r.Context())
	if err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+prCols+`, p.repo_id, r.github_owner,
		(SELECT COUNT(*) FROM comments c WHERE c.pr_id=p.id AND (c.pending=0 OR c.author_id=?)),
		(SELECT COUNT(*) FROM media m WHERE m.pr_id=p.id),
		(SELECT COUNT(*) FROM comments c WHERE c.pr_id=p.id AND c.parent_id=0 AND c.resolved=0 AND c.pending=0 AND c.file_path<>''),
		COALESCE((SELECT head_sha FROM reviews v WHERE v.pr_id=p.id AND v.user_id=?), '')
		FROM prs p JOIN repos r ON r.id=p.repo_id WHERE p.state='open' AND r.tenant_id=? ORDER BY p.updated_at DESC LIMIT 500`, uid, uid, tenantOf(r.Context()))
	if err != nil {
		return err
	}
	var items []*InboxItem
	byID := map[int64]*InboxItem{}
	var missing []statsBackfill
	for rows.Next() {
		var it InboxItem
		var repoID int64
		var ghOwner, meta, lastSeen string
		st := &PRStats{}
		if err := rows.Scan(&it.ID, &it.Repo, &it.Title, &it.Body, &it.Author, &it.BaseRef, &it.HeadRef, &it.BaseSHA, &it.HeadSHA, &it.MergeBase, &it.State, &it.Draft,
			&it.GitHubNumber, &it.GitHubURL, &it.CreatedAt, &it.UpdatedAt, &meta, &it.AuthorID, &it.TextRevision,
			&it.stored.files, &it.stored.adds, &it.stored.dels, &it.stored.sha, &repoID, &ghOwner, &st.Comments, &st.Media, &it.Open, &lastSeen); err != nil {
			rows.Close()
			return err
		}
		if !readable[repoID] {
			continue
		}
		it.GitHubLinked = ghOwner != ""
		it.Meta = parseMeta(meta)
		it.Stats = st
		it.Body = ""
		it.LastReviewed = lastSeen
		it.applyStoredStats(st)
		if it.statsMissing() {
			missing = append(missing, statsBackfill{it.PR, repoID})
		}
		items = append(items, &it)
		byID[it.ID] = &it
	}
	rows.Close()
	s.backfillPRStats(r.Context(), missing)

	// Latest verdict per (PR, reviewer); comments don't override a verdict.
	// Reviewers are told apart by local account, or by GitHub login for unowned imports.
	vrows, err := s.DB.QueryContext(r.Context(), `SELECT v.pr_id, CASE WHEN v.author_id>0 THEN 'u'||v.author_id ELSE 'gh:'||lower(v.author) END, v.state, v.commit_sha FROM pr_reviews v
		JOIN prs p ON p.id=v.pr_id WHERE p.state='open' ORDER BY v.submitted_at, v.id`)
	if err != nil {
		return err
	}
	type verdict struct{ state, sha string }
	latest := map[int64]map[string]verdict{}
	for vrows.Next() {
		var id int64
		var who, st, sha string
		vrows.Scan(&id, &who, &st, &sha)
		if byID[id] == nil {
			continue
		}
		if latest[id] == nil {
			latest[id] = map[string]verdict{}
		}
		if prev, ok := latest[id][who]; ok && st == "COMMENTED" && prev.state != "COMMENTED" {
			continue
		}
		latest[id][who] = verdict{st, sha}
	}
	vrows.Close()

	in := Inbox{ReviewRequested: []InboxItem{}, Mine: []InboxItem{}, UpdatedSince: []InboxItem{}, Assigned: []InboxItem{}, Recent: []InboxItem{}}
	for _, it := range items {
		for who, v := range latest[it.ID] {
			switch v.state {
			case "APPROVED":
				it.Approvals++
			case "CHANGES_REQUESTED":
				it.Changes++
			}
			if who == fmt.Sprintf("u%d", uid) {
				it.MyReview = v.state
			}
		}
		it.Updated = it.LastReviewed != "" && it.LastReviewed != it.HeadSHA
		mine := uid != 0 && it.AuthorID == uid
		me := localMe
		if it.GitHubLinked {
			me = ghMe
		}
		requested := me != "" && containsFold(it.Meta.Reviewers, me)
		assigned := me != "" && containsFold(it.Meta.Assignees, me)
		placed := false
		switch {
		case mine:
			it.WaitingOn, it.Reason = waitingOn(it)
			in.Mine = append(in.Mine, *it)
			placed = true
		case requested:
			it.Reason = "Your review was requested"
			if it.MyReview != "" {
				it.Reason = "Re-review requested"
			}
			in.ReviewRequested = append(in.ReviewRequested, *it)
			placed = true
		case it.MyReview != "" && it.Updated:
			it.Reason = "New pushes since your review"
			in.UpdatedSince = append(in.UpdatedSince, *it)
			placed = true
		}
		if assigned && !mine {
			it.Reason = firstNonEmpty(it.Reason, "Assigned to you")
			in.Assigned = append(in.Assigned, *it)
			placed = true
		}
		if !placed {
			in.Recent = append(in.Recent, *it)
		}
	}
	// Oldest requests first: they've waited longest.
	sort.SliceStable(in.ReviewRequested, func(i, j int) bool { return in.ReviewRequested[i].UpdatedAt < in.ReviewRequested[j].UpdatedAt })
	if len(in.Recent) > 50 {
		in.Recent = in.Recent[:50]
	}
	return ok(w, in)
}

func waitingOn(it *InboxItem) (string, string) {
	switch {
	case it.GitHubLinked && it.GitHubNumber == 0:
		return "me", "Not opened on GitHub yet"
	case it.Draft:
		return "me", "Draft"
	case it.Changes > 0:
		return "me", "Changes requested"
	case it.Open > 0:
		return "me", "Unresolved threads"
	case it.Approvals > 0:
		return "merge", "Approved"
	case len(it.Meta.Reviewers)+len(it.Meta.TeamReviewers) == 0:
		return "me", "No reviewers requested"
	default:
		return "reviewers", "Waiting for review"
	}
}

func containsFold(xs []string, v string) bool {
	for _, x := range xs {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}
