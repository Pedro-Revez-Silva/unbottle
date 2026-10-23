package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/audit"
)

// exportVia calls the audit export handler behind the same authentication wrapper as every
// /api route, as the browser b (cookies) or with an API token.
func (e *wenv) exportVia(b *browser, token, query string) *httptest.ResponseRecorder {
	e.t.Helper()
	h := e.srv.requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := e.srv.auditExport(w, r); err != nil {
			writeErr(w, r, err)
		}
	}))
	req := httptest.NewRequest("GET", e.ts.URL+"/api/audit/export"+query, nil)
	if b != nil {
		u, _ := url.Parse(e.ts.URL)
		for _, c := range b.c.Jar.Cookies(u) {
			req.AddCookie(c)
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func readExport(t *testing.T, body []byte) (audit.Archive, []audit.Item) {
	t.Helper()
	var items []audit.Item
	a, err := audit.ReadArchive(bytes.NewReader(body), nil, func(it audit.Item, _ []byte) error { items = append(items, it); return nil })
	if err != nil {
		t.Fatalf("export isn't a valid archive: %v\n%s", err, body)
	}
	return a, items
}

// Workspace administrators download their own workspace's audit trail, and nothing else.
func TestAuditExportIsTenantScoped(t *testing.T) {
	e := newWorkOSEnv(t)
	acme, beta := e.tenant("acme"), e.tenant("beta")
	const marker = "beta-only-marker"
	ctx := context.Background()
	audit.Record(ctx, e.srv.DB, audit.Entry{TenantID: beta, ActorKind: audit.KindOperator, Action: "beta.event", Detail: map[string]any{"note": marker}})
	audit.Record(ctx, e.srv.DB, audit.Entry{TenantID: 0, ActorKind: audit.KindSystem, Action: "system.event"})
	for i := 0; i < 5; i++ {
		audit.Record(ctx, e.srv.DB, audit.Entry{TenantID: acme, ActorKind: audit.KindOperator, Action: "acme.event", Target: fmt.Sprint(i)})
	}
	e.member("user_carol", orgAcme, "admin")
	carol := e.newBrowser()
	if resp := carol.signIn("user_carol", "?tenant=acme"); resp.StatusCode != 302 {
		t.Fatalf("carol: %d", resp.StatusCode)
	}
	e.member("user_dave", orgBeta, "admin")
	dave := e.newBrowser()
	if resp := dave.signIn("user_dave", "?tenant=beta"); resp.StatusCode != 302 {
		t.Fatalf("dave: %d", resp.StatusCode)
	}
	aliceB, alice := e.person("user_alice", orgAcme, "alice")

	rec := e.exportVia(carol, "", "")
	if rec.Code != 200 {
		t.Fatalf("admin export: %d %s", rec.Code, rec.Body)
	}
	h := rec.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(h.Get("Content-Type"), "application/x-ndjson") {
		t.Fatalf("headers: %v", h)
	}
	a, items := readExport(t, rec.Body.Bytes())
	if cd := h.Get("Content-Disposition"); cd != fmt.Sprintf(`attachment; filename="unbottle-audit-acme-0-%d.jsonl"`, a.ThroughID) {
		t.Fatalf("Content-Disposition %q", cd)
	}
	if a.Source != audit.SourceAPI || a.AllTenants || a.TenantID != acme || a.Tenant != "acme" || !a.Trailer.Complete {
		t.Fatalf("header %+v %+v", a.Header, a.Trailer)
	}
	acmeEvents := 0
	for _, it := range items {
		if it.TenantID != acme {
			t.Fatalf("entry %d of tenant %d in acme's export", it.ID, it.TenantID)
		}
		if it.Action == "acme.event" {
			acmeEvents++
		}
	}
	body := rec.Body.String()
	if acmeEvents != 5 || strings.Contains(body, marker) || strings.Contains(body, "system.event") {
		t.Fatalf("acme export: %d acme events\n%s", acmeEvents, body)
	}
	if strings.Contains(body, alice.token) || strings.Contains(body, "tok-") {
		t.Fatal("export contains a secret")
	}

	// No way to name another workspace, and malformed bounds are refused.
	for _, q := range []string{"?tenant=beta", fmt.Sprintf("?tenantId=%d", beta), "?all=1", "?scope=all", "?x=1", "?after=-1", "?since=yesterday", "?since=2026-02-01&until=2026-01-01"} {
		if rec := e.exportVia(carol, "", q); rec.Code != 400 || strings.Contains(rec.Body.String(), marker) {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
	}
	// Beta's administrator sees beta's trail only.
	rec = e.exportVia(dave, "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), marker) || strings.Contains(rec.Body.String(), "acme.event") {
		t.Fatalf("beta export: %d %s", rec.Code, rec.Body)
	}
	// Members (browser or token) and signed-out callers can't export.
	if rec := e.exportVia(aliceB, "", ""); rec.Code != 403 {
		t.Fatalf("member export: %d", rec.Code)
	}
	if rec := e.exportVia(nil, alice.token, ""); rec.Code != 403 {
		t.Fatalf("member token export: %d", rec.Code)
	}
	if rec := e.exportVia(nil, "", ""); rec.Code != 401 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("signed-out export: %d", rec.Code)
	}

	// Bounded pages: continuing from nextAfter with the same bound gives exactly the rest.
	var got []int64
	through := a.ThroughID
	q := fmt.Sprintf("?limit=2&through=%d", through)
	for i := 0; ; i++ {
		rec := e.exportVia(carol, "", q)
		pa, pi := readExport(t, rec.Body.Bytes())
		for _, it := range pi {
			got = append(got, it.ID)
		}
		if pa.Trailer.Complete {
			break
		}
		if i > 20 || pa.ThroughID != through || len(pi) != 2 {
			t.Fatalf("page %d: %+v", i, pa.Trailer)
		}
		q = fmt.Sprintf("?limit=2&through=%d&after=%d", through, pa.Trailer.NextAfter)
	}
	var want []int64
	for _, it := range items {
		want = append(want, it.ID)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("pages %v, want %v", got, want)
	}

	// Each download is in the workspace's own trail, attributed, without content.
	var n int
	var detail string
	e.srv.DB.QueryRow(`SELECT COUNT(*), MAX(detail) FROM audit_log WHERE action='audit.exported' AND tenant_id=? AND actor_id=? AND actor_kind='user'`,
		acme, userIDByWorkOS(t, e, "user_carol")).Scan(&n, &detail)
	if n < 2 || strings.Contains(detail, marker) || !strings.Contains(detail, `"via":"api"`) {
		t.Fatalf("exports audited %d times: %s", n, detail)
	}
	e.srv.DB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action='audit.exported' AND tenant_id=?`, beta).Scan(&n)
	if n != 1 {
		t.Fatalf("beta has %d export records", n)
	}
}

// The export is served at GET /api/audit/export (registered in Routes).
func TestAuditExportRouteRegistered(t *testing.T) {
	e := newWorkOSEnv(t)
	e.member("user_carol", orgAcme, "admin")
	carol := e.newBrowser()
	carol.signIn("user_carol", "?tenant=acme")
	resp, err := carol.c.Get(e.ts.URL + "/api/audit/export")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /api/audit/export: %d %v", resp.StatusCode, resp.Header)
	}
}
