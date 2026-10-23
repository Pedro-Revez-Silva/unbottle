package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/storage"
)

// A verified rename updates the repository source. Its existing mirror must fetch
// that current source even if the old path is subsequently occupied by another repo.
func TestSecurityFetchUsesCurrentRepositorySource(t *testing.T) {
	e := newWorkOSEnv(t)
	ctx := auth.System(context.Background(), "synthetic source movement")
	if err := e.srv.fetch(ctx, e.acme); err != nil {
		t.Fatal(err)
	}
	m, err := e.srv.mirror(e.acme)
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(e.tmp, "moved-source")
	if err := os.Rename(e.src, moved); err != nil {
		t.Fatal(err)
	}
	// Put an unrelated repository at the old source path. There are no shared commits.
	if err := os.MkdirAll(e.src, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, e.src, "git", "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(e.src, "replacement.txt"), []byte("Unrelated synthetic repository\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, e.src, "git", "add", ".")
	run(t, e.src, "git", "-c", "commit.gpgsign=false", "commit", "-qm", "Replacement fixture")
	run(t, e.src, "git", "checkout", "-qb", "feat")
	if _, err := e.srv.DB.Exec(`UPDATE repos SET source=? WHERE id=?`, moved, e.acme.ID); err != nil {
		t.Fatal(err)
	}
	repo, err := e.srv.loadRepo(ctx, "id=?", e.acme.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.srv.fetch(ctx, repo); err != nil {
		t.Fatal(err)
	}
	got, err := m.ResolveRef(ctx, "feat")
	if err != nil || got != e.head {
		t.Fatalf("mirror followed old source instead of current repository: head=%q want=%q err=%v", got, e.head, err)
	}
}

func TestSecurityRepositoryPermissionNeedsConfirmedIdentity(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	var pr PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "Synthetic review", "headRef": "feat"}, &pr); code != http.StatusCreated {
		t.Fatal(code)
	}
	// A malformed metadata response still advertises permission but omits identity.
	// It cannot renew a previously valid grant to retained source and discussion.
	e.gh.ReplaceRepo("o/app", 0)
	e.srv.perms.drop(0, 0)
	if code := alice.do("GET", fmt.Sprintf("/api/prs/%d", pr.ID), nil, nil); code != http.StatusNotFound {
		t.Fatalf("repository permission accepted without a confirmed external identity: %d", code)
	}
	var grants int
	if err := e.srv.DB.QueryRow(`SELECT COUNT(*) FROM repo_grants WHERE repo_id=?`, e.acme.ID).Scan(&grants); err != nil {
		t.Fatal(err)
	}
	if grants != 0 {
		t.Fatalf("unconfirmed identity kept %d stored grants", grants)
	}
}

func TestSecurityQueuedWorkChecksFreshRepositoryIdentity(t *testing.T) {
	e := newWorkOSEnv(t)
	_, alice := e.person("user_alice", orgAcme, "alice")
	var pr PR
	if code := alice.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "Synthetic review", "headRef": "feat", "publish": true}, &pr); code != http.StatusCreated {
		t.Fatal(code)
	}
	drainAll(t, e.srv)
	// Prime both caches before the registered path is reused by another repository.
	if _, err := e.srv.verifyRepoIdentity(auth.System(context.Background(), "synthetic identity check"), e.acme); err != nil {
		t.Fatal(err)
	}
	e.gh.ReplaceRepo("o/app", 42424242)
	before := len(e.gh.IssueComments())
	if code := alice.do("POST", fmt.Sprintf("/api/prs/%d/comments", pr.ID), map[string]any{"body": "Synthetic retained discussion"}, nil); code != http.StatusCreated {
		t.Fatal(code)
	}
	drainBlocked(t, e.srv)
	if got := len(e.gh.IssueComments()); got != before {
		t.Fatalf("queued discussion copied to a replacement repository: before=%d after=%d", before, got)
	}
}

// A draft's ID must not let another repository member interact with its contents
// or change it. Reading the public comment list alone doesn't exercise these paths.
func TestSecurityPrivateDraftCannotBeUsedByAnotherMember(t *testing.T) {
	f := newSyncFixture(t)
	var draft Comment
	body := "Private review note\n\n```suggestion\nvar x = 7\n```"
	if code := f.rev.do("POST", f.base+"/comments", map[string]any{
		"body": body, "filePath": "a.go", "line": 3, "pending": true,
	}, &draft); code != http.StatusCreated {
		t.Fatalf("save private draft: %d", code)
	}
	reader := client{t, f.ts.URL, signIn(t, f.ts, "reader")}
	for _, actor := range []struct {
		name string
		c    client
	}{{"reader", reader}, {"PR author", f.author}} {
		t.Run(actor.name, func(t *testing.T) {
			for _, request := range []struct {
				name, method, path string
				body               any
			}{
				{"resolve", "PATCH", fmt.Sprintf("/api/comments/%d", draft.ID), map[string]any{"resolved": true}},
				{"edit", "PATCH", fmt.Sprintf("/api/comments/%d", draft.ID), map[string]any{"body": "Changed by another member"}},
				{"reply", "POST", f.base + "/comments", map[string]any{"body": "Reply", "parentId": draft.ID}},
				{"delete", "DELETE", fmt.Sprintf("/api/comments/%d", draft.ID), nil},
			} {
				t.Run(request.name, func(t *testing.T) {
					if code := actor.c.do(request.method, request.path, request.body, nil); code != http.StatusNotFound {
						t.Errorf("private draft must be hidden from %s: %d", actor.name, code)
					}
				})
			}
		})
	}
	// A writer must not turn another person's unsubmitted suggestion into a commit.
	if code := f.author.do("POST", f.base+"/apply-suggestions", map[string]any{
		"items": []map[string]any{{"commentId": draft.ID, "index": 0}},
	}, nil); code != http.StatusNotFound {
		t.Errorf("private suggestion must be hidden from PR author: %d", code)
	}
	var savedBody string
	var pending, resolved, deleted, replies int
	if err := f.srv.DB.QueryRow(`SELECT body, pending, resolved, deleted FROM comments WHERE id=?`, draft.ID).
		Scan(&savedBody, &pending, &resolved, &deleted); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.DB.QueryRow(`SELECT COUNT(*) FROM comments WHERE parent_id=?`, draft.ID).Scan(&replies); err != nil {
		t.Fatal(err)
	}
	if savedBody != body || pending != 1 || resolved != 0 || deleted != 0 || replies != 0 {
		t.Errorf("another member changed private draft: body=%q pending=%d resolved=%d deleted=%d replies=%d", savedBody, pending, resolved, deleted, replies)
	}
	if f.fake.Called("POST /repos/o/r/git/commits") != 0 {
		t.Error("a private suggestion reached GitHub")
	}
}

// Existing uploaded objects can retain old or inconsistent MIME metadata after an
// upgrade. Serving must confine active content regardless of filename and kind.
func TestSecurityLegacyMediaMIMEIsConfined(t *testing.T) {
	f := newSyncFixture(t)
	st, err := storage.NewDir(filepath.Join(f.tmp, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	f.srv.Store = st
	for _, ct := range []string{"text/html", "text/HTML", "Text/Html; charset=utf-8", "image/SVG+xml", "application/xhtml+xml"} {
		t.Run(ct, func(t *testing.T) {
			// The content is deliberately inert; the assertions check the response boundary.
			content := []byte("<!doctype html><title>Synthetic media</title><p>Review evidence</p>")
			key := "boundary/" + strings.ReplaceAll(ct, "/", "-") + ".png"
			if err := st.Put(t.Context(), key, bytes.NewReader(content), int64(len(content)), ct); err != nil {
				t.Fatal(err)
			}
			res, err := f.srv.DB.Exec(`INSERT INTO media(pr_id, kind, title, object_key, content_type, size, status, head_sha)
				VALUES(?, 'image', 'Synthetic legacy media', ?, ?, ?, 'ready', ?)`, f.pr.ID, key, ct, len(content), f.head)
			if err != nil {
				t.Fatal(err)
			}
			id, err := res.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest("GET", fmt.Sprintf("%s/media/%d/file", f.ts.URL, id), nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+f.author.token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("read authorized legacy media: %d", resp.StatusCode)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(got, content) {
				t.Fatalf("legacy media contents changed: %v", err)
			}
			csp := strings.ToLower(resp.Header.Get("Content-Security-Policy"))
			if !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-same-origin") {
				t.Errorf("active media must have a sandbox without origin access, MIME=%q CSP=%q", ct, csp)
			}
			if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Error("media must disable MIME sniffing")
			}
			if !strings.Contains(strings.ToLower(resp.Header.Get("Cache-Control")), "no-store") {
				t.Errorf("company media must not survive revocation in a browser cache: %q", resp.Header.Get("Cache-Control"))
			}
		})
	}
}
