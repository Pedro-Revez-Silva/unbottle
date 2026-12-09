package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/api/ghfake"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/gh"
)

func TestNativeInboxMetadataAndCandidates(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	_, dan := e.person("user_dan", orgAcme, "")
	_, erin := e.person("user_erin", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	carol.do("PUT", fmt.Sprintf("/api/repos/notes/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "write"}, nil)

	// Open a draft native PR requesting Dan (who has no GitHub account) as reviewer.
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feat-native")
	h.commit(t, "src/app.go", "package app\n\nfunc App() int { return 2 }\n", "native feature")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat-native")

	danHandle := "Test dan"
	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{
		"repo":      "notes",
		"title":     "Native PR",
		"headRef":   "feat-native",
		"baseRef":   "main",
		"draft":     true,
		"reviewers": []string{danHandle},
	}, &pr); code != 201 {
		t.Fatalf("create native PR: %d %+v", code, pr)
	}
	if pr.GitHubLinked {
		t.Fatalf("native PR should not be githubLinked: %+v", pr)
	}
	if !pr.Draft {
		t.Fatalf("native PR should preserve draft on creation")
	}

	// Candidates on native repos return active granted workspace members (excluding author & ungranted erin).
	var cands struct {
		People []gh.Candidate `json:"people"`
		Labels []gh.Label     `json:"labels"`
	}
	if code := carol.do("GET", fmt.Sprintf("/api/prs/%d/candidates", pr.ID), nil, &cands); code != 200 {
		t.Fatalf("candidates: %d", code)
	}
	if len(cands.People) != 1 || cands.People[0].Login != danHandle {
		t.Fatalf("expected only granted reviewer %q, got %+v", danHandle, cands.People)
	}
	_ = erin

	// Carol's Inbox reports "Draft" (never "Not opened on GitHub yet").
	var cin Inbox
	carol.do("GET", "/api/inbox", nil, &cin)
	if len(cin.Mine) != 1 || cin.Mine[0].Reason != "Draft" || cin.Mine[0].WaitingOn != "me" || cin.Mine[0].GitHubLinked {
		t.Fatalf("carol draft inbox: %+v", cin.Mine)
	}

	// Dan (no GitHub account) sees the native PR in ReviewRequested.
	var din Inbox
	dan.do("GET", "/api/inbox", nil, &din)
	if len(din.ReviewRequested) != 1 || din.ReviewRequested[0].ID != pr.ID {
		t.Fatalf("dan reviewRequested: %+v", din.ReviewRequested)
	}

	// Convert to ready for review and assign Dan via PATCH /meta (no GitHub required).
	f := false
	if code := carol.do("PATCH", fmt.Sprintf("/api/prs/%d/meta", pr.ID), map[string]any{
		"draft":        &f,
		"addAssignees": []string{danHandle},
	}, nil); code != 200 {
		t.Fatalf("update meta: %d", code)
	}
	cin = Inbox{}
	carol.do("GET", "/api/inbox", nil, &cin)
	if len(cin.Mine) != 1 || cin.Mine[0].Reason != "Waiting for review" || cin.Mine[0].WaitingOn != "reviewers" {
		t.Fatalf("carol ready inbox: %+v", cin.Mine)
	}
	if strings.Contains(cin.Mine[0].Reason, "GitHub") {
		t.Fatalf("native inbox reason mentions GitHub: %q", cin.Mine[0].Reason)
	}

	// Dan approves -> Carol sees "Approved · ready to merge".
	if code := dan.do("POST", fmt.Sprintf("/api/prs/%d/reviews", pr.ID), map[string]any{"event": "APPROVE"}, nil); code != 201 {
		t.Fatalf("approve: %d", code)
	}
	cin = Inbox{}
	carol.do("GET", "/api/inbox", nil, &cin)
	if len(cin.Mine) != 1 || cin.Mine[0].WaitingOn != "merge" || !strings.Contains(cin.Mine[0].Reason, "Approved") {
		t.Fatalf("carol approved inbox: %+v", cin.Mine)
	}

	// Dan's Inbox shows Assigned once review request is cleared.
	if code := carol.do("PATCH", fmt.Sprintf("/api/prs/%d/meta", pr.ID), map[string]any{
		"removeReviewers": []string{danHandle},
	}, nil); code != 200 {
		t.Fatalf("remove reviewer: %d", code)
	}
	din = Inbox{}
	dan.do("GET", "/api/inbox", nil, &din)
	if len(din.Assigned) != 1 || din.Assigned[0].ID != pr.ID {
		t.Fatalf("dan assigned inbox: %+v", din.Assigned)
	}
}

func TestRepoImportStateLifecycle(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-qm", "init")

	fake := ghfake.New(run(t, src, "git", "rev-parse", "main"))
	ts, srv := newAuthServer(t, tmp, fake)
	res, err := srv.DB.Exec(`INSERT INTO repos(tenant_id, name, source, github_owner, github_repo, github_repo_id) VALUES(2, 'r', ?, 'o', 'r', ?)`, src, ghfake.RepoID("o/r"))
	if err != nil {
		t.Fatal(err)
	}
	repoID, _ := res.LastInsertId()
	alice := client{t, ts.URL, signIn(t, ts, "alice")}

	// Queue initial discovery task before any repo_sync row exists -> importState == "importing".
	if err := srv.noteInbound(context.Background(), fmt.Sprintf("list:%d", repoID), repoID, 0); err != nil {
		t.Fatal(err)
	}
	var repos []repoListItem
	alice.do("GET", "/api/repos", nil, &repos)
	if len(repos) != 1 || repos[0].ImportState != "importing" {
		t.Fatalf("expected importing state, got %+v", repos)
	}

	// Recording an error before first listing reports importState == "error".
	srv.noteListed(repoID, errors.New("rate limited"))
	repos = nil
	alice.do("GET", "/api/repos", nil, &repos)
	if len(repos) != 1 || repos[0].ImportState != "error" || !strings.Contains(repos[0].ImportError, "rate limited") {
		t.Fatalf("expected error state, got %+v", repos)
	}

	// Once initial listing succeeds, importState clears.
	srv.noteListed(repoID, nil)
	repos = nil
	alice.do("GET", "/api/repos", nil, &repos)
	if len(repos) != 1 || repos[0].ImportState != "" || repos[0].ImportError != "" {
		t.Fatalf("expected cleared import state, got %+v", repos)
	}
}
