package api

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type changeRole struct {
	name string
	c    client
}

func TestChangeAuthorizationMatrix(t *testing.T) {
	f := newChangeFixture(t)
	_, gina := f.e.person("user_gina", orgAcme, "")
	f.grant("user_gina", "write")
	ch := f.create(f.dan, "Matrix")
	ch = f.mustSave(f.dan, ch.ID, ch.Head, put("m.txt", "m\n"))
	roles := []changeRole{{"no grant", f.frank}, {"read-only", f.erin}, {"writer", gina}, {"owner", f.dan}, {"administrator", f.carol}, {"other workspace", f.bob}}
	p := f.base + "/" + ch.ID
	stale := map[string]any{"expectedHead": "stale", "idempotencyKey": "matrix"}
	routes := []struct {
		method, path string
		body         any
		want         [6]int
	}{
		{"GET", f.base, nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p, nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p + "/tree?path=src", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p + "/files?path=m.txt&at=head", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p + "/changed", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p + "/diff", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p + "/hunks?ids=x", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", f.base + "?view=index&target=main", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p + "/tree?recursive=true", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"POST", p + "/export", map[string]any{"paths": []string{""}}, [6]int{404, 200, 200, 200, 200, 404}},
		{"GET", p + "/conflicts", nil, [6]int{404, 200, 200, 200, 200, 404}},
		{"POST", f.base, map[string]any{"title": "new"}, [6]int{404, 403, 201, 201, 201, 404}},
		{"POST", p + "/saves", map[string]any{"expectedHead": "stale", "idempotencyKey": "matrix", "operations": []any{put("x", "x")}}, [6]int{404, 403, 403, 409, 403, 404}},
		{"POST", p + "/sync", stale, [6]int{404, 403, 403, 409, 403, 404}},
		{"POST", p + "/land", map[string]any{"expectedHead": "stale"}, [6]int{404, 403, 409, 409, 409, 404}},
		{"POST", p + "/abandon", nil, [6]int{404, 403, 403, -1, -1, 404}},
	}
	var notFound string
	for _, rt := range routes {
		for i, role := range roles {
			if rt.want[i] < 0 {
				continue
			}
			code, body := role.c.raw(rt.method, rt.path, rt.body)
			if code != rt.want[i] {
				t.Errorf("%s %s as %s: %d %v, want %d", rt.method, rt.path, role.name, code, body, rt.want[i])
			}
			if code == 404 {
				got := body["error"].(string) + "/" + body["reason"].(string)
				if notFound == "" {
					notFound = got
				}
				if got != notFound || got != "repo not found/repo_not_found" {
					t.Errorf("%s %s as %s: 404 body %v differs", rt.method, rt.path, role.name, body)
				}
			}
		}
	}
	if got := f.get(f.dan, ch.ID); got.State != "open" || got.Head != ch.Head {
		t.Fatalf("the matrix changed the change: %+v", got)
	}
	if code := f.carol.do("POST", p+"/abandon", nil, nil); code != 200 || f.get(f.dan, ch.ID).State != "abandoned" {
		t.Fatalf("administrator abandon: %d", code)
	}
	own := f.create(f.dan, "Mine")
	if code := f.dan.do("POST", f.base+"/"+own.ID+"/abandon", nil, nil); code != 200 {
		t.Fatalf("owner abandon: %d", code)
	}
	if audited(t, f.e.srv, "change.abandoned") != 2 {
		t.Fatal("abandons not audited")
	}

	live := f.create(f.dan, "MCP")
	live = f.mustSave(f.dan, live.ID, live.Head, put("n.txt", "n\n"))
	sessions := map[string]*mcp.ClientSession{}
	for _, role := range roles {
		cs, err := mcpSession(t, f.e.ts.URL, role.c.token)
		if err != nil {
			t.Fatal(err)
		}
		sessions[role.name] = cs
	}
	base := map[string]any{"repo": "notes", "change": live.ID}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	const ok, nf, rw, owner, head = "", "repo not found", "you need write access", "only the owner", "head moved"
	tools := []struct {
		name string
		args map[string]any
		want [6]string
	}{
		{"list_changes", map[string]any{"repo": "notes"}, [6]string{nf, ok, ok, ok, ok, nf}},
		{"get_change", base, [6]string{nf, ok, ok, ok, ok, nf}},
		{"list_change_tree", with(map[string]any{"path": "src"}), [6]string{nf, ok, ok, ok, ok, nf}},
		{"read_change_files", with(map[string]any{"paths": []string{"n.txt"}}), [6]string{nf, ok, ok, ok, ok, nf}},
		{"list_changed_paths", base, [6]string{nf, ok, ok, ok, ok, nf}},
		{"list_change_tree", with(map[string]any{"recursive": true}), [6]string{nf, ok, ok, ok, ok, nf}},
		{"get_change_conflicts", base, [6]string{nf, ok, ok, ok, ok, nf}},
		{"create_change", map[string]any{"repo": "notes", "title": "via MCP"}, [6]string{nf, rw, ok, ok, ok, nf}},
		{"save_change", with(map[string]any{"expectedHead": "stale", "idempotencyKey": "mcp", "operations": []any{put("x", "x")}}), [6]string{nf, rw, owner, head, owner, nf}},
		{"sync_change", with(map[string]any{"expectedHead": "stale", "idempotencyKey": "mcp-sync"}), [6]string{nf, rw, owner, head, owner, nf}},
		{"land_change", with(map[string]any{"expectedHead": "stale"}), [6]string{nf, rw, head, head, head, nf}},
		{"abandon_change", base, [6]string{nf, rw, owner, "-", "-", nf}},
	}
	for _, tool := range tools {
		for i, role := range roles {
			want := tool.want[i]
			if want == "-" {
				continue
			}
			res := callTool(t, sessions[role.name], tool.name, tool.args)
			text := resultText(res)
			switch {
			case want == ok && res.IsError:
				t.Errorf("%s as %s: %s", tool.name, role.name, text)
			case want != ok && (!res.IsError || !strings.Contains(text, want)):
				t.Errorf("%s as %s: error=%v %s, want %q", tool.name, role.name, res.IsError, text, want)
			}
		}
	}
	res := callTool(t, sessions["owner"], "save_change", with(map[string]any{"expectedHead": live.Head, "idempotencyKey": "mcp-ok", "operations": []any{put("n.txt", "n2\n")}}))
	if res.IsError || !strings.Contains(resultText(res), `"mergeable":true`) {
		t.Fatalf("save through MCP: %s", resultText(res))
	}
	saved := f.get(f.dan, live.ID)
	if res := callTool(t, sessions["owner"], "land_change", with(map[string]any{"expectedHead": saved.Head})); res.IsError || f.get(f.dan, live.ID).State != "landed" {
		t.Fatalf("land through MCP: %s", resultText(res))
	}

	f.e.srv.DisableChanges()
	for _, rt := range routes {
		for _, role := range roles {
			if code, body := role.c.raw(rt.method, rt.path, rt.body); code != 404 || body["reason"] != "changes_disabled" {
				t.Errorf("switch off: %s %s as %s: %d %v", rt.method, rt.path, role.name, code, body)
			}
		}
	}
	for _, tool := range tools {
		if res := callTool(t, sessions["owner"], tool.name, tool.args); !res.IsError || !strings.Contains(resultText(res), "not enabled") {
			t.Errorf("switch off: %s: %s", tool.name, resultText(res))
		}
	}
	var caps map[string]any
	if code := f.dan.do("GET", "/api/changes", nil, &caps); code != 200 || caps["enabled"] != false {
		t.Fatalf("capabilities while off: %d %v", code, caps)
	}
}
