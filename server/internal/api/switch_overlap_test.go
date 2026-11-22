package api

import (
	"path/filepath"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

func TestASwitchWithoutAPreviewKeepsItsOutcomeWhenAnotherLandsFirst(t *testing.T) {
	for _, c := range []struct {
		start, request, landed string
		code                   int
		final                  string
	}{
		{"private", "public", "workspace", 409, "workspace"},
		{"workspace", "private", "public", 204, "private"},
	} {
		t.Run(c.start+"-to-"+c.request+"-after-"+c.landed, func(t *testing.T) {
			e, w := newWorkspaceRepo(t)
			public, err := db.OpenReadOnly(filepath.Join(e.tmp, "unbottle.db"), PublicDBConnections)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { public.Close() })
			e.srv.PublicRepos, e.srv.PublicDB = true, public
			if c.start == "private" {
				if code, body := w.carol.raw("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": "private", "confirm": "notes"}); code != 204 {
					t.Fatalf("make notes private: %d %v", code, body)
				}
			}
			repo := mustRepo(t, e, "notes")
			waiters := e.refLockWaiters(t, repo.ID)
			unlock := e.holdRefLock(t, repo.ID)
			done := make(chan int, 1)
			go func() {
				code, _ := w.carol.send("PUT", "/api/repos/notes/access/visibility", map[string]string{"visibility": c.request, "confirm": "notes"})
				done <- code
			}()
			await(t, waiters, 1, "switch waiting for the repository's lock")
			if _, err := e.srv.DB.Exec(`UPDATE repos SET visibility=? WHERE id=?`, c.landed, repo.ID); err != nil {
				t.Fatal(err)
			}
			unlock()
			if code := <-done; code != c.code {
				t.Fatalf("the request that read %s before %s landed: %d, want %d", c.start, c.landed, code, c.code)
			}
			var final string
			e.srv.DB.QueryRow(`SELECT visibility FROM repos WHERE id=?`, repo.ID).Scan(&final)
			if final != c.final {
				t.Fatalf("visibility afterwards: %s, want %s", final, c.final)
			}
		})
	}
}
