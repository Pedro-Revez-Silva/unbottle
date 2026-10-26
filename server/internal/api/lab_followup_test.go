package api

import (
	"sort"
	"strings"
	"testing"
)

// Review follow-ups (2026-10-26): path collisions reported by integration can be resolved
// explicitly by rebase, and JSON number equality is exact.

func conflictPaths(body map[string]any, field string) []string {
	var out []string
	for _, v := range body[field].([]any) {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case map[string]any:
			out = append(out, x["path"].(string))
		}
	}
	sort.Strings(out)
	return out
}

func TestLabFollowupRebaseResolvesPathCollisions(t *testing.T) {
	for _, paths := range [][2]string{{"pkg", "pkg/file.go"}, {"Readme.md", "README.md"}} {
		t.Run(paths[1], func(t *testing.T) {
			f := newLabFixtureWith(t, labIntegration)
			a := f.newIntChange(f.carol, "first")
			b := f.newIntChange(f.dan, "second")
			ar := f.save(f.carol, a.ID, a.Head.ID, put(paths[0], "first"))
			br := f.save(f.dan, b.ID, b.Head.ID, put(paths[1], "second"), put("other.txt", "kept"))
			f.mustIntegrate(f.carol, ar)
			code, body := f.integrate(f.dan, br, "fu-int")
			want := []string{paths[0], paths[1]}
			sort.Strings(want)
			if code != 409 || body["reason"] != "integration_conflict" || strings.Join(conflictPaths(body, "conflicts"), ",") != strings.Join(want, ",") {
				t.Fatalf("integrate: %d %v", code, body)
			}
			target := f.intVersion()
			rebase := func(key string, res ...map[string]any) (int, map[string]any) {
				return f.dan.raw("POST", f.base+"/changes/"+b.ID+"/rebase", map[string]any{"expectedHead": br, "targetIntegrationVersion": target, "idempotencyKey": key, "resolutions": res})
			}
			// Without resolutions: both colliding paths are reported as unresolved.
			code, body = rebase("fu-none")
			if code != 409 || body["reason"] != "integration_conflict" || strings.Join(conflictPaths(body, "unresolved"), ",") != strings.Join(want, ",") {
				t.Fatalf("unresolved: %d %v", code, body)
			}
			// Incomplete, extra and still-colliding resolutions are refused; nothing is saved.
			if code, body := rebase("fu-half", map[string]any{"path": paths[0], "choice": "current"}); code != 409 || len(conflictPaths(body, "unresolved")) != 1 {
				t.Fatalf("incomplete: %d %v", code, body)
			}
			if code, _ := rebase("fu-extra", map[string]any{"path": paths[0], "choice": "current"}, map[string]any{"path": paths[1], "choice": "current"},
				map[string]any{"path": "other.txt", "choice": "current"}); code != 400 {
				t.Fatalf("extra resolution: %d", code)
			}
			code, body = rebase("fu-both", map[string]any{"path": paths[0], "choice": "current"}, map[string]any{"path": paths[1], "choice": "proposed"})
			if code != 409 || body["reason"] != "integration_conflict" || len(conflictPaths(body, "unresolved")) != 2 {
				t.Fatalf("resolutions that still collide: %d %v", code, body)
			}
			if f.head(f.dan, b.ID) != br {
				t.Fatal("a refused rebase moved the head")
			}
			// Keep the winner: the second path is explicitly dropped, other files merge.
			code, body = rebase("fu-current", map[string]any{"path": paths[0], "choice": "current"}, map[string]any{"path": paths[1], "choice": "current"})
			if code != 201 {
				t.Fatalf("explicit current: %d %v", code, body)
			}
			r2 := revID(body["revision"])
			if code, _ := f.file(f.dan, r2, paths[1]); code != 404 {
				t.Fatal("resolved revision kept the dropped path")
			}
			if _, c := f.file(f.dan, r2, "other.txt"); c != "kept" {
				t.Fatal("clean file lost")
			}
			f.mustIntegrate(f.dan, r2)
			if _, c := f.file(f.erin, f.intHead(), paths[0]); c != "first" {
				t.Fatal("winner lost")
			}
			// The original proposal is retained unchanged.
			if _, c := f.file(f.dan, br, paths[1]); c != "second" {
				t.Fatal("original proposal changed")
			}
		})
	}
}

// Instead of dropping a colliding file, its owner can move it with ordinary file
// operations and rebase cleanly; a stale target is still refused.
func TestLabFollowupCollisionRenamedBeforeRebase(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	a := f.newIntChange(f.carol, "file pkg")
	b := f.newIntChange(f.dan, "dir pkg")
	f.mustIntegrate(f.carol, f.save(f.carol, a.ID, a.Head.ID, put("pkg", "a file")))
	br := f.save(f.dan, b.ID, b.Head.ID, put("pkg/file.go", "package pkg"))
	if code, _ := f.integrate(f.dan, br, "rn-1"); code != 409 {
		t.Fatalf("expected collision: %d", code)
	}
	moved := f.save(f.dan, b.ID, br, map[string]any{"op": "delete", "path": "pkg/file.go"}, put("pkgx/file.go", "package pkg"))
	code, body := f.dan.raw("POST", f.base+"/changes/"+b.ID+"/rebase", map[string]any{"expectedHead": moved, "targetIntegrationVersion": f.intVersion(), "idempotencyKey": "rn-rebase"})
	if code != 201 {
		t.Fatalf("rebase after rename: %d %v", code, body)
	}
	r := revID(body["revision"])
	f.mustIntegrate(f.dan, r)
	if _, c := f.file(f.erin, f.intHead(), "pkgx/file.go"); c != "package pkg" {
		t.Fatal("renamed file missing")
	}
	if _, c := f.file(f.erin, f.intHead(), "pkg"); c != "a file" {
		t.Fatal("winner lost")
	}
	if _, c := f.file(f.dan, br, "pkg/file.go"); c != "package pkg" {
		t.Fatal("original revision changed")
	}
	// A rebase against a version that is no longer current is refused.
	o := f.newIntChange(f.carol, "more")
	f.mustIntegrate(f.carol, f.save(f.carol, o.ID, o.Head.ID, put("more.txt", "m")))
	c2 := f.newIntChange(f.dan, "late")
	h := f.save(f.dan, c2.ID, c2.Head.ID, put("late.txt", "l"))
	if code, body := f.dan.raw("POST", f.base+"/changes/"+c2.ID+"/rebase", map[string]any{"expectedHead": h, "targetIntegrationVersion": f.intVersion() - 1, "idempotencyKey": "rn-stale"}); code != 409 || body["reason"] != "stale_integration" {
		t.Fatalf("stale target: %d %v", code, body)
	}
}

// json_pointer_equal compares numbers exactly: integers beyond float64 precision that
// differ fail, and promotion is refused; equal values in other notations pass.
func TestLabFollowupJSONNumbersExactPromotionGate(t *testing.T) {
	f := newLabFixtureWith(t, labIntegration)
	ch := f.newIntChange(f.carol, "versions")
	rev := f.save(f.carol, ch.ID, ch.Head.ID,
		put("api.json", `{"version":9007199254740992,"same":1.0,"huge":1e1000000000,"str":"1"}`),
		put("client.json", `{"version":9007199254740993,"same":1,"huge":10e999999999,"str":1}`))
	f.mustIntegrate(f.carol, rev)
	rule := func(id, ptr string) map[string]any {
		return map[string]any{"id": id, "kind": "json_pointer_equal", "left": map[string]any{"path": "api.json", "pointer": ptr}, "right": map[string]any{"path": "client.json", "pointer": ptr}}
	}
	validate := func() (string, map[string]string) {
		t.Helper()
		code, cand := f.carol.raw("POST", f.base+"/candidates", map[string]any{"baseChannelVersion": f.channel(), "integrationVersion": f.intVersion()})
		if code != 201 {
			t.Fatalf("candidate: %d %v", code, cand)
		}
		code, v := f.carol.raw("POST", f.base+"/candidates/"+cand["id"].(string)+"/validate", nil)
		if code != 201 {
			t.Fatalf("validate: %d %v", code, v)
		}
		got := map[string]string{}
		for _, r := range v["results"].([]any) {
			m := r.(map[string]any)
			got[m["rule"].(string)] = m["status"].(string)
		}
		if v["status"] == "failed" {
			if code, body := f.carol.raw("POST", f.base+"/candidates/"+cand["id"].(string)+"/promote", map[string]any{"expectedChannelVersion": f.channel()}); code != 409 || body["reason"] != "validation_failed" {
				t.Fatalf("failed candidate promoted: %d %v", code, body)
			}
		}
		return v["status"].(string), got
	}
	f.setPolicy(rule("version", "/version"), rule("same", "/same"), rule("huge", "/huge"), rule("str", "/str"),
		map[string]any{"id": "valid", "kind": "json_valid", "path": "api.json"})
	status, got := validate()
	if status != "failed" || got["version"] != "failed" || got["same"] != "passed" || got["huge"] != "passed" || got["str"] != "failed" || got["valid"] != "passed" {
		t.Fatalf("exact comparison: %s %v", status, got)
	}
	// Equal values only: passes and promotes.
	f.setPolicy(rule("same", "/same"), rule("huge", "/huge"))
	if status, got := validate(); status != "passed" {
		t.Fatalf("equal values: %s %v", status, got)
	}
}
