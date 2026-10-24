package api

import (
	"fmt"
	"testing"
)

func TestPRDetailReportsViewerPermissionWithoutChangingMutationGates(t *testing.T) {
	e, author, _ := proxyConnection(t)
	var p PR
	if code := author.do("POST", "/api/prs", map[string]any{"repo": "app", "title": "Viewer controls", "baseRef": "main", "headRef": "feat"}, &p); code != 201 {
		t.Fatal(code)
	}
	e.member("reader", orgAcme, "member")
	reader := e.newBrowser()
	reader.signIn("reader", "")
	if reader.linkGitHub("reader") != 302 {
		t.Fatal("link reader")
	}
	e.gh.SetPermission("o/app", "reader", "pull")
	base := fmt.Sprintf("/api/prs/%d", p.ID)
	var got PR
	if code := reader.do("GET", base, nil, &got); code != 200 || got.Permission != "read" {
		t.Fatalf("reader detail: %d permission=%q", code, got.Permission)
	}
	if code := reader.do("PATCH", base, map[string]any{"title": "forbidden"}, nil); code != 403 {
		t.Fatalf("a UI permission field changed authorization: %d", code)
	}
	if code := author.do("GET", base, nil, &got); code != 200 || got.Permission != "write" || got.Title != "Viewer controls" {
		t.Fatalf("writer detail: %d permission=%q title=%q", code, got.Permission, got.Title)
	}
	proxySQL(t, e, `UPDATE repos SET authority='local' WHERE id=?`, e.acme.ID)
	proxySQL(t, e, `DELETE FROM repo_grants WHERE repo_id=? AND source='github'`, e.acme.ID)
	proxySQL(t, e, `INSERT INTO repo_grants(tenant_id,user_id,repo_id,perm,source,verified_at) VALUES(?,?,?,?, 'local',?)`, e.acme.TenantID, userID(t, e.srv, "reader"), e.acme.ID, int(permAdmin), nowMS())
	if code := reader.do("GET", base, nil, &got); code != 200 || got.Permission != "admin" {
		t.Fatalf("local authority detail: %d permission=%q", code, got.Permission)
	}
}
