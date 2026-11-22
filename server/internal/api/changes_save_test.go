package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func changeCount(t *testing.T, e *wenv, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.srv.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestChangeSaveSemantics(t *testing.T) {
	f := newChangeFixture(t)
	ch := f.create(f.dan, "Semantics")
	first := f.mustSave(f.dan, ch.ID, ch.Head, put("a.txt", "1\n"))

	code, body := f.save(f.dan, ch.ID, ch.Head, put("a.txt", "2\n"))
	if code != 409 || body["reason"] != "stale_head" || body["currentHead"] != first.Head {
		t.Fatalf("stale head: %d %v", code, body)
	}

	req := map[string]any{"expectedHead": first.Head, "idempotencyKey": "replay-1", "operations": []any{put("b.txt", "b\n")}}
	code, a := f.dan.raw("POST", f.base+"/"+ch.ID+"/saves", req)
	if code != 201 || a["replayed"] != false {
		t.Fatalf("keyed save: %d %v", code, a)
	}
	code, b := f.dan.raw("POST", f.base+"/"+ch.ID+"/saves", req)
	aChange, bChange := a["change"].(map[string]any), b["change"].(map[string]any)
	if code != 201 || b["replayed"] != true || aChange["head"] != bChange["head"] || f.get(f.dan, ch.ID).Saves != 2 {
		t.Fatalf("replay: %d %v", code, b)
	}
	req["operations"] = []any{put("b.txt", "different\n")}
	if code, body := f.dan.raw("POST", f.base+"/"+ch.ID+"/saves", req); code != 409 || body["reason"] != "idempotency_mismatch" {
		t.Fatalf("same key, other body: %d %v", code, body)
	}
	req["expectedHead"] = bChange["head"]
	if code, body := f.dan.raw("POST", f.base+"/"+ch.ID+"/saves", req); code != 409 || body["reason"] != "idempotency_mismatch" {
		t.Fatalf("same key, other body, current head: %d %v", code, body)
	}
	if got := f.get(f.dan, ch.ID); got.Head != bChange["head"] || got.Saves != 2 {
		t.Fatalf("a reused key moved the head: %+v", got)
	}

	head := f.get(f.dan, ch.ID).Head
	paths := changeCount(t, f.e, `SELECT COUNT(*) FROM change_paths WHERE change_id=?`, ch.ID)
	refused := []struct {
		name   string
		ops    []map[string]any
		code   int
		reason string
	}{
		{"missing delete", []map[string]any{put("new/x.txt", "x\n"), del("nope.txt")}, 400, "not_found"},
		{"file as directory", []map[string]any{put("a.txt/inner", "x\n")}, 400, "path_collision"},
		{"directory as file", []map[string]any{put("src", "x\n")}, 400, "path_collision"},
		{"delete a directory", []map[string]any{del("src")}, 400, "not_a_file"},
		{"duplicate path", []map[string]any{put("c.txt", "1"), put("c.txt", "2")}, 400, "invalid_input"},
		{"git dir", []map[string]any{put(".git/config", "x")}, 400, "invalid_path"},
		{"nested git dir", []map[string]any{put("src/.GIT/hooks/pre-commit", "x")}, 400, "invalid_path"},
		{"short git dir", []map[string]any{put("GIT~1/x", "x")}, 400, "invalid_path"},
		{"traversal", []map[string]any{put("src/../x", "x")}, 400, "invalid_path"},
		{"dot segment", []map[string]any{put("./x", "x")}, 400, "invalid_path"},
		{"empty segment", []map[string]any{put("src//x", "x")}, 400, "invalid_path"},
		{"absolute", []map[string]any{put("/etc/x", "x")}, 400, "invalid_path"},
		{"trailing slash", []map[string]any{put("src/", "x")}, 400, "invalid_path"},
		{"empty path", []map[string]any{put("", "x")}, 400, "invalid_path"},
		{"backslash", []map[string]any{put(`src\x`, "x")}, 400, "invalid_path"},
		{"control character", []map[string]any{put("a\nb", "x")}, 400, "invalid_path"},
		{"long segment", []map[string]any{put(strings.Repeat("s", 256), "x")}, 400, "invalid_path"},
		{"long path", []map[string]any{put(strings.Repeat("d/", 2048)+"x", "x")}, 400, "invalid_path"},
		{"mode", []map[string]any{putMode("x.sh", "x", "symlink")}, 400, "unsupported_mode"},
		{"both contents", []map[string]any{{"op": "put", "path": "x", "content": "a", "contentBase64": "YQ=="}}, 400, "invalid_input"},
		{"bad base64", []map[string]any{{"op": "put", "path": "x", "contentBase64": "!!"}}, 400, "invalid_input"},
		{"delete with content", []map[string]any{{"op": "delete", "path": "a.txt", "content": "x"}}, 400, "invalid_input"},
		{"unknown op", []map[string]any{{"op": "rename", "path": "a.txt"}}, 400, "invalid_input"},
		{"no operations", []map[string]any{}, 400, "invalid_input"},
		{"file too large", []map[string]any{put("big.bin", strings.Repeat("x", changeMaxFileBytes+1))}, 413, "too_large"},
	}
	for _, c := range refused {
		code, body := f.save(f.dan, ch.ID, head, c.ops...)
		if code != c.code || body["reason"] != c.reason {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, body["reason"], c.code, c.reason)
		}
	}
	tooMany := make([]map[string]any, changeMaxOps+1)
	for i := range tooMany {
		tooMany[i] = put("many/"+strings.Repeat("f", 1+i%50)+string(rune('a'+i%26))+itoa(int64(i)), "x")
	}
	if code, body := f.save(f.dan, ch.ID, head, tooMany...); code != 400 || body["reason"] != "invalid_input" {
		t.Errorf("too many operations: %d %v", code, body)
	}
	big := bytes.Repeat([]byte("x"), changeMaxRequestBytes+1)
	req2, _ := http.NewRequest("POST", f.dan.base+f.base+"/"+ch.ID+"/saves", io.MultiReader(strings.NewReader(`{"expectedHead":"`+head+`","idempotencyKey":"k","operations":[{"op":"put","path":"x","content":"`), bytes.NewReader(big), strings.NewReader(`"}]}`)))
	req2.Header.Set("Authorization", "Bearer "+f.dan.token)
	resp, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var tooLarge map[string]any
	json.NewDecoder(resp.Body).Decode(&tooLarge)
	resp.Body.Close()
	if resp.StatusCode != 413 || tooLarge["reason"] != "too_large" {
		t.Errorf("oversized request: %d %v", resp.StatusCode, tooLarge)
	}
	after := f.get(f.dan, ch.ID)
	if after.Head != head || after.Saves != 2 || changeCount(t, f.e, `SELECT COUNT(*) FROM change_paths WHERE change_id=?`, ch.ID) != paths ||
		changeCount(t, f.e, `SELECT COUNT(*) FROM change_idempotency`) != 2 {
		t.Fatalf("a refused save left something behind: %+v", after)
	}

	f.hook(func(_ context.Context, stage string) error {
		if stage == "before-commit" {
			return errInjected
		}
		return nil
	})
	if code, _ := f.save(f.dan, ch.ID, head, put("late.txt", "x")); code != 500 {
		t.Fatalf("failed commit: %d", code)
	}
	if after := f.get(f.dan, ch.ID); after.Head != head || after.Saves != 2 {
		t.Fatalf("a failed transaction moved the head: %+v", after)
	}
}
