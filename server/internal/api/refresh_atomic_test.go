package api

import (
	"context"
	"fmt"
	"testing"
)

func TestRefreshRecordsHeadAndRevisionTogether(t *testing.T) {
	e := newWorkOSEnv(t)
	_, carol := e.person("user_carol", orgAcme, "")
	h := newHosted(t, e, carol, "notes")
	mustGit(t, h.clone, "", "checkout", "-q", "-b", "feat")
	first := h.commit(t, "feat.txt", "one\n", "feat one")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	var pr PR
	if code := carol.do("POST", "/api/prs", map[string]any{"repo": "notes", "title": "Feat", "headRef": "feat", "baseRef": "main"}, &pr); code != 201 || pr.HeadSHA != first {
		t.Fatalf("PR: %d %+v", code, pr)
	}
	state := func() (head string, revisions int) {
		e.srv.DB.QueryRow(`SELECT head_sha FROM prs WHERE id=?`, pr.ID).Scan(&head)
		e.srv.DB.QueryRow(`SELECT COUNT(*) FROM revisions WHERE pr_id=? AND head_sha=?`, pr.ID, head).Scan(&revisions)
		return
	}
	if _, err := e.srv.DB.Exec(`CREATE TRIGGER refuse_revision BEFORE INSERT ON revisions BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	second := h.commit(t, "feat.txt", "two\n", "feat two")
	mustGit(t, h.clone, carol.token, "push", "-q", "origin", "feat")
	if head, n := state(); head != first || n != 1 {
		t.Fatalf("after a refused revision the PR points at %s with %d revision rows; want %s with its revision", head, n, first)
	}
	if _, err := e.srv.DB.Exec(`DROP TRIGGER refuse_revision`); err != nil {
		t.Fatal(err)
	}
	if code := carol.do("POST", fmt.Sprintf("/api/prs/%d/refresh", pr.ID), nil, nil); code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	if head, n := state(); head != second || n != 1 {
		t.Fatalf("after the retry the PR points at %s with %d revision rows; want %s with its revision", head, n, second)
	}
	if pins := mustGit(t, h.work, "", "-C", e.srv.MirrorRoot+"/"+mustMirror(t, e, "notes"), "for-each-ref", fmt.Sprintf("refs/unbottle/pr/%d/%s", pr.ID, second)); pins == "" {
		t.Fatal("the recorded head has no pin ref")
	}
}

func mustMirror(t *testing.T, e *wenv, name string) string {
	t.Helper()
	repo, err := e.srv.loadRepo(context.Background(), "name=?", name)
	if err != nil {
		t.Fatal(err)
	}
	return repo.mirrorName() + ".git"
}
