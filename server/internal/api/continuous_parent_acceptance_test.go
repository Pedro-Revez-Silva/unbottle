package api

// Parent-written acceptance scenarios against the checkpoint and integration contracts. Only ordinary
// authenticated HTTP requests set up content. The DB failure trigger is a test-only
// fault, not an alternate application write path.

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/continuous"
)

type parentLab struct {
	t             *testing.T
	e             *wenv
	admin, writer client
	path          string
}

func TestParentContinuousAccountClaimKeepsPrivateWorkspace(t *testing.T) {
	p := newParentLabWorkflow(t, "integration")
	change := p.intChange(p.admin, "Private work before account claim", 1)
	id := change["id"].(string)
	head, _ := p.save(p.admin, id, parentLabRevision(t, change["head"]), "parent-claim-save", parentLabPut("private.txt", "retained private source"))
	uid := p.e.uid("user_carol")
	const githubID = 8811223344
	res, err := p.e.srv.DB.Exec(`INSERT INTO users(github_id, login) VALUES(?, 'parent-legacy')`, githubID)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	// This is the supported operator claim entry point, after ownership confirmation.
	if err := p.e.srv.Auth.ClaimLegacyAccount(context.Background(), legacy, uid, githubID, "user_carol", "operator", map[string]any{"confirmation": "owned synthetic fixture"}); err != nil {
		t.Fatal(err)
	}
	got := p.req(p.admin, "GET", "/changes/"+id, nil, 200)
	if got["isOwner"] != true || parentLabRevision(t, got["head"]) != head {
		t.Fatalf("account claim lost private ownership or head: %v", got)
	}
	p.req(p.admin, "GET", "/revisions/"+head+"/file?path=private.txt", nil, 200)
}

func parentEnableLab(t *testing.T, e *wenv) {
	t.Helper()
	o, err := continuous.OpenObjects(filepath.Join(e.tmp, "parent-lab-objects"))
	if err != nil {
		t.Fatal(err)
	}
	e.srv.SetContinuousLab(o)
}

func parentLabMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected JSON object, got %T", v)
	}
	return m
}

func parentLabRevision(t *testing.T, v any) string {
	t.Helper()
	m := parentLabMap(t, v)
	if id, ok := m["id"].(string); ok {
		return id
	}
	return parentLabRevision(t, m["id"])
}

func (p *parentLab) req(c client, method, suffix string, body any, want int) map[string]any {
	p.t.Helper()
	code, out := c.raw(method, p.path+suffix, body)
	if code != want {
		p.t.Fatalf("%s %s: status %d, want %d: %v", method, suffix, code, want, out)
	}
	return out
}

func (p *parentLab) refused(c client, method, suffix string, body any, reason string) map[string]any {
	p.t.Helper()
	out := p.req(c, method, suffix, body, http.StatusConflict)
	if out["reason"] != reason {
		p.t.Fatalf("%s: reason %v, want %s", suffix, out["reason"], reason)
	}
	return out
}

func (p *parentLab) change(c client, title string, version int) map[string]any {
	p.t.Helper()
	return p.req(c, "POST", "/changes", map[string]any{"title": title, "baseChannelVersion": version}, 201)
}

func parentLabPut(path, content string) map[string]any {
	return map[string]any{"op": "put", "path": path, "mode": "file", "content": content}
}

func (p *parentLab) save(c client, change, head, key string, operations ...map[string]any) (string, map[string]any) {
	p.t.Helper()
	body := map[string]any{"expectedHead": head, "idempotencyKey": key, "operations": operations}
	out := p.req(c, "POST", "/changes/"+change+"/saves", body, 201)
	return parentLabRevision(p.t, out["revision"]), body
}

func (p *parentLab) share(c client, change, revision string) {
	p.t.Helper()
	p.req(c, "POST", "/changes/"+change+"/shares", map[string]any{"revision": revision}, 201)
}

func (p *parentLab) candidate(version int, revisions ...string) map[string]any {
	p.t.Helper()
	return p.req(p.admin, "POST", "/candidates", map[string]any{"baseChannelVersion": version, "inputs": revisions}, 201)
}

func (p *parentLab) file(c client, revision, path string) string {
	p.t.Helper()
	out := p.req(c, "GET", "/revisions/"+revision+"/file?path="+url.QueryEscape(path), nil, 200)
	if out["encoding"] != "utf8" {
		p.t.Fatalf("%s: expected UTF-8, got %v", path, out["encoding"])
	}
	return out["content"].(string)
}

func parentLabRules() []map[string]any {
	return []map[string]any{
		{"id": "api-json", "kind": "json_valid", "path": "api.json"},
		{"id": "client-json", "kind": "json_valid", "path": "client.json"},
		{"id": "compatible", "kind": "json_pointer_equal", "left": map[string]string{"path": "api.json", "pointer": "/version"}, "right": map[string]string{"path": "client.json", "pointer": "/version"}},
	}
}

// newParentLab is wired to the implementation's public constructor once available.
// The normal WorkOS fixture supplies authenticated identities and repository grants.
func newParentLab(t *testing.T) *parentLab {
	return newParentLabWorkflow(t, "checkpoints")
}

func newParentLabWorkflow(t *testing.T, workflow string) *parentLab {
	t.Helper()
	e := newWorkOSEnv(t)
	parentEnableLab(t, e)
	_, admin := e.person("user_carol", orgAcme, "")
	_, writer := e.person("user_dan", orgAcme, "")
	e.nativeRepo(admin, "parent-lab")
	if code := admin.do("PUT", fmt.Sprintf("/api/repos/parent-lab/access/grants/%d", e.uid("user_dan")), map[string]string{"permission": "write"}, nil); code != 200 && code != 204 {
		t.Fatalf("writer grant: %d", code)
	}
	p := &parentLab{t: t, e: e, admin: admin, writer: writer, path: "/api/repos/parent-lab/lab"}
	// V2 makes workflow separation explicit. The original assertions below exercise
	// the v1 checkpoint flow; integration scenarios choose the other workflow.
	p.req(admin, "POST", "", map[string]any{"workflow": workflow}, 201)
	return p
}

func TestParentContinuousCheckpointPrivacyAndRetry(t *testing.T) {
	p := newParentLab(t)
	a := p.change(p.admin, "Private original title", 1)
	id := a["id"].(string)
	head := parentLabRevision(t, a["head"])
	r1, original := p.save(p.admin, id, head, "parent-private-one", parentLabPut("note.txt", "earlier private text"))
	r2, _ := p.save(p.admin, id, r1, "parent-public-two", parentLabPut("note.txt", "shared checkpoint"))
	p.share(p.admin, id, r2)
	r3, _ := p.save(p.admin, id, r2, "parent-private-three", parentLabPut("note.txt", "later private text"))
	p.req(p.admin, "PATCH", "/changes/"+id, map[string]string{"title": "Later private title"}, 200)
	shared := p.req(p.writer, "GET", "/changes/"+id, nil, 200)
	if _, exists := shared["head"]; exists || shared["title"] != "Private original title" {
		t.Fatalf("shared checkpoint followed private state: %v", shared)
	}
	if got := p.file(p.writer, r2, "note.txt"); got != "shared checkpoint" {
		t.Fatalf("shared file: %q", got)
	}
	publicRevision := p.req(p.writer, "GET", "/revisions/"+r2, nil, 200)
	publicJSON, _ := json.Marshal(publicRevision)
	for _, private := range []string{head, r1, r3} {
		if bytes.Contains(publicJSON, []byte(private)) {
			t.Fatalf("shared revision metadata includes private ancestor %s", private)
		}
	}
	for _, private := range []string{head, r1, r3} {
		p.req(p.writer, "GET", "/revisions/"+private, nil, 404)
		p.req(p.writer, "GET", "/revisions/"+private+"/file?path=note.txt", nil, 404)
	}
	encoded, _ := json.Marshal(shared)
	for _, private := range []string{head, r1, r3, "later private text", "Later private title"} {
		if bytes.Contains(encoded, []byte(private)) {
			t.Fatalf("shared response includes private value %q", private)
		}
	}
	events := p.req(p.writer, "GET", "/events?after=0", nil, 200)
	encoded, _ = json.Marshal(events)
	for _, private := range []string{head, r1, r3} {
		if bytes.Contains(encoded, []byte(private)) {
			t.Fatalf("shared event includes private revision %s", private)
		}
	}
	// A lost response retry must return the original write even after later saves.
	replay := p.req(p.admin, "POST", "/changes/"+id+"/saves", original, 201)
	if replay["replayed"] != true || parentLabRevision(t, replay["revision"]) != r1 {
		t.Fatalf("retry changed its result: %v", replay)
	}
	current := p.req(p.admin, "GET", "/changes/"+id, nil, 200)
	if parentLabRevision(t, current["head"]) != r3 {
		t.Fatal("retry rolled back a newer head")
	}
	original["operations"] = []map[string]any{parentLabPut("note.txt", "different body")}
	p.refused(p.admin, "POST", "/changes/"+id+"/saves", original, "idempotency_mismatch")
	// The same display repository name in another tenant is a distinct visibility scope.
	_, outsider := p.e.person("user_eve", orgBeta, "")
	p.e.nativeRepo(outsider, "parent-lab")
	p.req(outsider, "POST", "", map[string]any{}, 201)
	p.req(outsider, "GET", "/revisions/"+r2, nil, 404)
	// Repository revocation must also precede cached idempotency and revision reads.
	if code := p.admin.do("DELETE", fmt.Sprintf("/api/repos/parent-lab/access/grants/%d", p.e.uid("user_dan")), nil, nil); code != 200 && code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	p.req(p.writer, "GET", "/revisions/"+r2, nil, 404)
}

func TestParentContinuousCombinationPinningAndPolicy(t *testing.T) {
	p := newParentLab(t)
	rules := parentLabRules()
	p.req(p.admin, "PUT", "/policy", map[string]any{"expectedVersion": 0, "rules": rules}, 200)
	a := p.change(p.admin, "API", 1)
	b := p.change(p.writer, "Client", 1)
	ai, bi := a["id"].(string), b["id"].(string)
	ar, _ := p.save(p.admin, ai, parentLabRevision(t, a["head"]), "parent-api", parentLabPut("api.json", `{"version":1}`))
	br, _ := p.save(p.writer, bi, parentLabRevision(t, b["head"]), "parent-client-bad", parentLabPut("client.json", `{"version":2}`))
	p.share(p.admin, ai, ar)
	p.share(p.writer, bi, br)
	bad := p.candidate(1, ar, br)
	badID := bad["id"].(string)
	v := p.req(p.writer, "POST", "/candidates/"+badID+"/validate", map[string]any{}, 201)
	if v["status"] != "failed" {
		t.Fatalf("combined incompatible documents passed: %v", v)
	}
	results := map[string]string{}
	for _, result := range v["results"].([]any) {
		r := parentLabMap(t, result)
		results[r["rule"].(string)] = r["status"].(string)
	}
	if results["api-json"] != "passed" || results["client-json"] != "passed" || results["compatible"] != "failed" {
		t.Fatalf("expected the combined compatibility rule to fail: %v", results)
	}
	// Unknown fields may be refused or ignored; they must never create a trusted pass.
	code, spoof := p.writer.raw("POST", p.path+"/candidates/"+badID+"/validate", map[string]any{"status": "passed"})
	if code == 201 && spoof["status"] != "failed" || code != 201 && code != 400 {
		t.Fatalf("a writer-supplied status changed validation: %d %v", code, spoof)
	}
	p.refused(p.admin, "POST", "/candidates/"+badID+"/promote", map[string]int{"expectedChannelVersion": 1}, "validation_failed")
	p.req(p.writer, "POST", "/candidates/"+badID+"/promote", map[string]int{"expectedChannelVersion": 1}, 403)
	p.req(p.writer, "PUT", "/policy", map[string]any{"expectedVersion": 1, "rules": rules}, 403)
	br2, _ := p.save(p.writer, bi, br, "parent-client-fixed", parentLabPut("client.json", `{"version":1}`))
	p.share(p.writer, bi, br2)
	good := p.candidate(1, ar, br2)
	goodID := good["id"].(string)
	goodRev := parentLabRevision(t, good["revision"])
	v = p.req(p.writer, "POST", "/candidates/"+goodID+"/validate", map[string]any{}, 201)
	if v["status"] != "passed" {
		t.Fatalf("compatible candidate: %v", v)
	}
	// New private edits cannot alter the checked candidate's content or evidence.
	_, _ = p.save(p.writer, bi, br2, "parent-new-private", parentLabPut("client.json", `{"version":3}`))
	if got := p.file(p.admin, goodRev, "client.json"); got != `{"version":1}` {
		t.Fatalf("candidate followed a later edit: %q", got)
	}
	again := p.req(p.admin, "GET", "/candidates/"+goodID, nil, 200)
	if again["manifestHash"] != good["manifestHash"] {
		t.Fatal("candidate manifest changed")
	}
	release := p.req(p.admin, "POST", "/candidates/"+goodID+"/promote", map[string]int{"expectedChannelVersion": 1}, 201)
	if parentLabMap(t, release["channel"])["version"] != float64(2) {
		t.Fatalf("wrong promoted channel: %v", release)
	}
	p.checkArtifact(release, map[string]string{"api.json": `{"version":1}`, "client.json": `{"version":1}`})
	// Changing policy invalidates promotion even when its rule bytes stay the same.
	next := p.change(p.admin, "Next", 2)
	nr, _ := p.save(p.admin, next["id"].(string), parentLabRevision(t, next["head"]), "parent-next", parentLabPut("next.txt", "next"))
	p.share(p.admin, next["id"].(string), nr)
	nc := p.candidate(2, nr)
	nid := nc["id"].(string)
	v = p.req(p.admin, "POST", "/candidates/"+nid+"/validate", map[string]any{}, 201)
	if v["status"] != "passed" {
		t.Fatal(v)
	}
	p.req(p.admin, "PUT", "/policy", map[string]any{"expectedVersion": 1, "rules": rules}, 200)
	p.refused(p.admin, "POST", "/candidates/"+nid+"/promote", map[string]int{"expectedChannelVersion": 2}, "policy_stale")
	channel := parentLabMap(t, p.req(p.admin, "GET", "/channel", nil, 200)["channel"])
	if channel["version"] != float64(2) {
		t.Fatal("refused promotion advanced the channel")
	}
}

func (p *parentLab) checkArtifact(release map[string]any, want map[string]string) {
	p.t.Helper()
	req, err := http.NewRequest("GET", p.admin.base+p.path+"/releases/"+release["id"].(string)+"/artifact", nil)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.admin.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		p.t.Fatalf("artifact status/cache: %d %s", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	digest := sha256.Sum256(b)
	got := "sha256:" + hex.EncodeToString(digest[:])
	if got != parentLabMap(p.t, release["artifact"])["sha256"] || got != resp.Header.Get("X-Unbottle-Artifact-SHA256") {
		p.t.Fatal("downloaded artifact differs from the promoted artifact identity")
	}
	tr := tar.NewReader(bytes.NewReader(b))
	seen := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			p.t.Fatal(err)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			p.t.Fatal(err)
		}
		seen[h.Name] = string(content)
	}
	if len(seen) != len(want) {
		p.t.Fatalf("unexpected artifact files: %v", seen)
	}
	for path, content := range want {
		if seen[path] != content {
			p.t.Fatalf("artifact %s: %q, want %q", path, seen[path], content)
		}
	}
}

func TestParentContinuousConcurrentSaveAndRollback(t *testing.T) {
	p := newParentLab(t)
	c := p.change(p.admin, "Concurrent editing", 1)
	id, head := c["id"].(string), parentLabRevision(t, c["head"])
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = p.admin.raw("POST", p.path+"/changes/"+id+"/saves", map[string]any{"expectedHead": head, "idempotencyKey": fmt.Sprintf("parent-race-%d", i), "operations": []map[string]any{parentLabPut("winner.txt", fmt.Sprintf("writer-%d", i))}})
		}(i)
	}
	wg.Wait()
	if !(codes[0] == 201 && codes[1] == 409 || codes[1] == 201 && codes[0] == 409) {
		t.Fatalf("stale CAS had wrong winners: %v", codes)
	}
	before := p.req(p.admin, "GET", "/changes/"+id, nil, 200)
	current := parentLabRevision(t, before["head"])
	if _, err := p.e.srv.DB.Exec(`CREATE TRIGGER parent_lab_revision_failure BEFORE INSERT ON lab_revisions WHEN NEW.message='parent-fault' BEGIN SELECT RAISE(ABORT,'fixture write failure'); END`); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"expectedHead": current, "idempotencyKey": "parent-rollback", "message": "parent-fault", "operations": []map[string]any{parentLabPut("one.txt", "one"), parentLabPut("two.txt", "two")}}
	code, _ := p.admin.raw("POST", p.path+"/changes/"+id+"/saves", body)
	if code < 500 {
		t.Fatalf("faulted save status %d", code)
	}
	after := p.req(p.admin, "GET", "/changes/"+id, nil, 200)
	if parentLabRevision(t, after["head"]) != current {
		t.Fatal("failed multi-file save changed the head")
	}
	p.req(p.admin, "GET", "/revisions/"+current+"/file?path=one.txt", nil, 404)
	if _, err := p.e.srv.DB.Exec(`DROP TRIGGER parent_lab_revision_failure`); err != nil {
		t.Fatal(err)
	}
	// The refused save didn't consume its key; retry can commit the complete batch.
	out := p.req(p.admin, "POST", "/changes/"+id+"/saves", body, 201)
	r := parentLabRevision(t, out["revision"])
	if p.file(p.admin, r, "one.txt") != "one" || p.file(p.admin, r, "two.txt") != "two" {
		t.Fatal("retry did not apply both files")
	}
}

func TestParentContinuousPinnedDependencyAndConflict(t *testing.T) {
	p := newParentLab(t)
	a := p.change(p.admin, "Dependency", 1)
	b := p.change(p.writer, "Dependent", 1)
	ai, bi := a["id"].(string), b["id"].(string)
	ar, _ := p.save(p.admin, ai, parentLabRevision(t, a["head"]), "parent-dep-a", parentLabPut("api.txt", "v1"))
	p.share(p.admin, ai, ar)
	br, _ := p.save(p.writer, bi, parentLabRevision(t, b["head"]), "parent-dep-b", parentLabPut("client.txt", "v1"))
	adopt := p.req(p.writer, "POST", "/changes/"+bi+"/adopt", map[string]string{"revision": ar, "expectedHead": br, "idempotencyKey": "parent-adopt"}, 201)
	adopted := parentLabRevision(t, adopt["revision"])
	p.share(p.writer, bi, adopted)
	p.refused(p.admin, "POST", "/candidates", map[string]any{"baseChannelVersion": 1, "inputs": []string{adopted}}, "dependency_missing")
	// A new revision with identical bytes still cannot replace an explicitly pinned ID.
	ar2, _ := p.save(p.admin, ai, ar, "parent-dep-a2", parentLabPut("api.txt", "v1"))
	p.share(p.admin, ai, ar2)
	p.refused(p.admin, "POST", "/candidates", map[string]any{"baseChannelVersion": 1, "inputs": []string{ar2, adopted}}, "dependency_mismatch")
	good := p.candidate(1, ar, adopted)
	if p.file(p.admin, parentLabRevision(t, good["revision"]), "api.txt") != "v1" {
		t.Fatal("dependency was replaced with a newer shared revision")
	}
	other := p.change(p.writer, "Conflicting edit", 1)
	oi := other["id"].(string)
	or, _ := p.save(p.writer, oi, parentLabRevision(t, other["head"]), "parent-conflict", parentLabPut("api.txt", "other"))
	p.share(p.writer, oi, or)
	p.refused(p.admin, "POST", "/candidates", map[string]any{"baseChannelVersion": 1, "inputs": []string{ar, or}}, "conflict")
	if p.file(p.admin, ar, "api.txt") != "v1" || p.file(p.writer, or, "api.txt") != "other" {
		t.Fatal("a conflict modified one of its saved inputs")
	}
}

func TestParentContinuousConcurrentPromotionUsesOneExactCandidate(t *testing.T) {
	p := newParentLab(t)
	p.req(p.admin, "PUT", "/policy", map[string]any{"expectedVersion": 0, "rules": []map[string]any{{"id": "source", "kind": "required_path", "path": "source.txt"}}}, 200)
	var candidates []map[string]any
	for i := 0; i < 2; i++ {
		ch := p.change(p.admin, fmt.Sprintf("Candidate %d", i), 1)
		id := ch["id"].(string)
		r, _ := p.save(p.admin, id, parentLabRevision(t, ch["head"]), fmt.Sprintf("parent-promotion-%d", i), parentLabPut("source.txt", fmt.Sprintf("source-%d", i)))
		p.share(p.admin, id, r)
		c := p.candidate(1, r)
		v := p.req(p.admin, "POST", "/candidates/"+c["id"].(string)+"/validate", map[string]any{}, 201)
		if v["status"] != "passed" {
			t.Fatal(v)
		}
		candidates = append(candidates, c)
	}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = p.admin.raw("POST", p.path+"/candidates/"+candidates[i]["id"].(string)+"/promote", map[string]int{"expectedChannelVersion": 1})
		}(i)
	}
	wg.Wait()
	if !(codes[0] == 201 && codes[1] == 409 || codes[1] == 201 && codes[0] == 409) {
		t.Fatalf("channel CAS had wrong winners: %v", codes)
	}
	winner := 0
	if codes[1] == 201 {
		winner = 1
	}
	channel := parentLabMap(t, p.req(p.admin, "GET", "/channel", nil, 200)["channel"])
	if channel["version"] != float64(2) || parentLabRevision(t, channel["revision"]) != parentLabRevision(t, candidates[winner]["revision"]) {
		t.Fatalf("channel differs from the winning candidate: %v", channel)
	}
	if p.file(p.admin, parentLabRevision(t, channel["revision"]), "source.txt") != fmt.Sprintf("source-%d", winner) {
		t.Fatal("promoted content differs from the winner")
	}
	p.refused(p.admin, "POST", "/candidates/"+candidates[1-winner]["id"].(string)+"/promote", map[string]int{"expectedChannelVersion": 2}, "stale_channel")
}

func TestParentContinuousMissingContentCannotValidate(t *testing.T) {
	p := newParentLab(t)
	p.req(p.admin, "PUT", "/policy", map[string]any{"expectedVersion": 0, "rules": []map[string]any{{"id": "source", "kind": "required_path", "path": "source.txt"}}}, 200)
	ch := p.change(p.admin, "Source integrity", 1)
	id := ch["id"].(string)
	r, _ := p.save(p.admin, id, parentLabRevision(t, ch["head"]), "parent-integrity", parentLabPut("source.txt", "original"))
	p.share(p.admin, id, r)
	c := p.candidate(1, r)
	manifest := p.req(p.admin, "GET", "/revisions/"+r+"/manifest", nil, 200)
	entry := parentLabMap(t, manifest["entries"].([]any)[0])
	digest := strings.TrimPrefix(entry["sha256"].(string), "sha256:")
	repo := mustRepo(t, p.e, "parent-lab")
	object := filepath.Join(p.e.srv.ContinuousLab().Root(), "objects", fmt.Sprintf("t%d", repo.TenantID), fmt.Sprintf("r%d", repo.ID), "sha256", digest[:2], digest[2:])
	// Benign fixture fault: the metadata still exists, but its promised source object is
	// absent. A presence-only policy must not turn missing source into a trusted pass.
	if err := os.Rename(object, object+".fixture-fault"); err != nil {
		t.Fatal(err)
	}
	v := p.req(p.admin, "POST", "/candidates/"+c["id"].(string)+"/validate", map[string]any{}, 201)
	if v["status"] != "error" {
		t.Fatalf("missing candidate content validated as %v: %v", v["status"], v)
	}
}

func (p *parentLab) intChange(c client, title string, version int) map[string]any {
	p.t.Helper()
	return p.req(c, "POST", "/changes", map[string]any{"title": title, "baseIntegrationVersion": version}, 201)
}

func (p *parentLab) integrate(c client, revision, key string) map[string]any {
	p.t.Helper()
	return p.req(c, "POST", "/integrate", map[string]string{"revision": revision, "idempotencyKey": key}, 201)
}

func parentLabIntVersion(t *testing.T, response map[string]any) int {
	t.Helper()
	return int(parentLabMap(t, response["integration"])["version"].(float64))
}

func TestParentContinuousFirstAcceptedFunctionWinsAndResolutionKeepsBoth(t *testing.T) {
	p := newParentLabWorkflow(t, "integration")
	a := p.intChange(p.admin, "Agent A", 1)
	b := p.intChange(p.writer, "Agent B", 1)
	ai, bi := a["id"].(string), b["id"].(string)
	first := "package app\nfunc Price() int { return 10 }\n"
	second := "package app\nfunc Price() int { return 20 }\n"
	resolved := "package app\nfunc Price() int { return 30 }\n"
	ar, _ := p.save(p.admin, ai, parentLabRevision(t, a["head"]), "parent-function-a", parentLabPut("app.go", first))
	br, _ := p.save(p.writer, bi, parentLabRevision(t, b["head"]), "parent-function-b", parentLabPut("app.go", second))
	i2 := p.integrate(p.admin, ar, "parent-integrate-first")
	if parentLabIntVersion(t, i2) != 2 {
		t.Fatal(i2)
	}
	conflict := p.refused(p.writer, "POST", "/integrate", map[string]string{"revision": br, "idempotencyKey": "parent-integrate-loser"}, "integration_conflict")
	if conflict["integrationVersion"] != float64(2) || parentLabRevision(t, conflict["proposed"]) != br {
		t.Fatalf("wrong conflict identities: %v", conflict)
	}
	current := parentLabRevision(t, conflict["current"])
	if p.file(p.writer, current, "app.go") != first || p.file(p.writer, br, "app.go") != second {
		t.Fatal("the first accepted function or the losing proposal was overwritten")
	}
	p.req(p.admin, "GET", "/revisions/"+br, nil, 404) // refused integration did not share it
	p.refused(p.writer, "POST", "/changes/"+bi+"/rebase", map[string]any{"expectedHead": br, "targetIntegrationVersion": 2, "idempotencyKey": "parent-no-resolution"}, "integration_conflict")
	// A third agent moves another file before B resolves. A resolution prepared against
	// integration v2 must not be applied silently to v3.
	c := p.intChange(p.admin, "Agent C", 2)
	cr, _ := p.save(p.admin, c["id"].(string), parentLabRevision(t, c["head"]), "parent-extra-file", parentLabPut("other.txt", "retained"))
	p.integrate(p.admin, cr, "parent-integrate-extra")
	resolve := map[string]any{"expectedHead": br, "targetIntegrationVersion": 2, "idempotencyKey": "parent-resolution", "resolutions": []map[string]string{{"path": "app.go", "choice": "custom", "content": resolved}}}
	p.refused(p.writer, "POST", "/changes/"+bi+"/rebase", resolve, "stale_integration")
	resolve["targetIntegrationVersion"] = 3
	out := p.req(p.writer, "POST", "/changes/"+bi+"/rebase", resolve, 201)
	r := parentLabRevision(t, out["revision"])
	accepted := p.integrate(p.writer, r, "parent-integrate-resolution")
	head := parentLabRevision(t, parentLabMap(t, accepted["integration"])["revision"])
	if parentLabIntVersion(t, accepted) != 4 || p.file(p.admin, head, "app.go") != resolved || p.file(p.admin, head, "other.txt") != "retained" {
		t.Fatal("explicit resolution lost another agent's accepted content")
	}
	if p.file(p.admin, ar, "app.go") != first || p.file(p.writer, br, "app.go") != second {
		t.Fatal("resolving a conflict rewrote original revisions")
	}
	public := p.req(p.admin, "GET", "/revisions/"+r, nil, 200)
	encoded, _ := json.Marshal(public)
	if bytes.Contains(encoded, []byte(br)) {
		t.Fatal("integrated resolution exposed its private ancestor")
	}
}

func TestParentContinuousIntegrationNeverRollsBackNewPrivateHead(t *testing.T) {
	p := newParentLabWorkflow(t, "integration")
	ch := p.intChange(p.writer, "Agent continues one change", 1)
	id := ch["id"].(string)
	r1, _ := p.save(p.writer, id, parentLabRevision(t, ch["head"]), "parent-own-first", parentLabPut("app.txt", "first"))
	p.integrate(p.writer, r1, "parent-own-integrate-first")
	r2, _ := p.save(p.writer, id, r1, "parent-own-second", parentLabPut("app.txt", "second"))
	entered, resume := make(chan struct{}), make(chan struct{})
	var once, resumeOnce sync.Once
	hook := func(_ context.Context, stage string) error {
		if stage == "integrating" {
			once.Do(func() { close(entered); <-resume })
		}
		return nil
	}
	p.e.srv.labHook.Store(&hook)
	defer p.e.srv.labHook.Store(nil)
	defer resumeOnce.Do(func() { close(resume) })
	type answer struct {
		code int
		body map[string]any
	}
	done := make(chan answer, 1)
	go func() {
		code, body := p.writer.raw("POST", p.path+"/integrate", map[string]string{"revision": r2, "idempotencyKey": "parent-own-integrate-second"})
		done <- answer{code, body}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("integration did not reach the staged boundary")
	}
	r3, _ := p.save(p.writer, id, r2, "parent-own-third", parentLabPut("app.txt", "third private"))
	resumeOnce.Do(func() { close(resume) })
	var got answer
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("integration did not finish")
	}
	if got.code != 201 {
		t.Fatalf("a later integration conflicted with its own accepted ancestor: %d %v", got.code, got.body)
	}
	current := p.req(p.writer, "GET", "/changes/"+id, nil, 200)
	if parentLabRevision(t, current["head"]) != r3 || p.file(p.writer, r3, "app.txt") != "third private" {
		t.Fatal("integrating an older checkpoint rolled back newer private work")
	}
	p.e.srv.labHook.Store(nil)
	i4 := p.integrate(p.writer, r3, "parent-own-integrate-third")
	if parentLabIntVersion(t, i4) != 4 || p.file(p.writer, parentLabRevision(t, parentLabMap(t, i4["integration"])["revision"]), "app.txt") != "third private" {
		t.Fatal("repeated own integration lost its latest version")
	}
}

func TestParentContinuousTwelveAgentsConsolidateWhileReleaseIsFrozen(t *testing.T) {
	p := newParentLabWorkflow(t, "integration")
	const agents = 12
	revisions := make([]string, agents)
	actors := make([]client, agents)
	for i := range revisions {
		actors[i] = p.admin
		if i%2 != 0 {
			actors[i] = p.writer
		}
		ch := p.intChange(actors[i], fmt.Sprintf("Agent %d", i), 1)
		revisions[i], _ = p.save(actors[i], ch["id"].(string), parentLabRevision(t, ch["head"]), fmt.Sprintf("parent-agent-save-%d", i), parentLabPut(fmt.Sprintf("agents/%02d.txt", i), fmt.Sprintf("agent-%d", i)))
	}
	codes, versions := make([]int, agents), make([]int, agents)
	var wg sync.WaitGroup
	for i := range revisions {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var out map[string]any
			codes[i], out = actors[i].raw("POST", p.path+"/integrate", map[string]string{"revision": revisions[i], "idempotencyKey": fmt.Sprintf("parent-agent-integrate-%d", i)})
			if codes[i] == 201 {
				versions[i] = int(out["integration"].(map[string]any)["version"].(float64))
			}
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, status := range codes {
		if status != 201 || versions[i] < 2 || versions[i] > agents+1 || seen[versions[i]] {
			t.Fatalf("independent agents did not all integrate exactly once: statuses=%v versions=%v", codes, versions)
		}
		seen[versions[i]] = true
	}
	head := p.req(p.admin, "GET", "/integration", nil, 200)
	if parentLabIntVersion(t, head) != agents+1 {
		t.Fatal(head)
	}
	h := parentLabRevision(t, parentLabMap(t, head["integration"])["revision"])
	for i := range revisions {
		if p.file(p.admin, h, fmt.Sprintf("agents/%02d.txt", i)) != fmt.Sprintf("agent-%d", i) {
			t.Fatalf("agent %d was lost", i)
		}
	}
	// An accepted operation retries to its original server sequence, not a new integration.
	replay := p.req(actors[0], "POST", "/integrate", map[string]string{"revision": revisions[0], "idempotencyKey": "parent-agent-integrate-0"}, 201)
	if replay["replayed"] != true || parentLabIntVersion(t, replay) != versions[0] {
		t.Fatal(replay)
	}
	p.req(p.admin, "PUT", "/policy", map[string]any{"expectedVersion": 0, "rules": []map[string]any{{"id": "source", "kind": "required_path", "path": "agents/00.txt"}}}, 200)
	candidate := p.req(p.admin, "POST", "/candidates", map[string]int{"baseChannelVersion": 1, "integrationVersion": agents + 1}, 201)
	cid := candidate["id"].(string)
	entered, resume := make(chan struct{}), make(chan struct{})
	var once, resumeOnce sync.Once
	hook := func(_ context.Context, stage string) error {
		if stage == "validating" {
			once.Do(func() { close(entered); <-resume })
		}
		return nil
	}
	p.e.srv.labHook.Store(&hook)
	defer p.e.srv.labHook.Store(nil)
	defer resumeOnce.Do(func() { close(resume) })
	type answer struct {
		code int
		body map[string]any
	}
	done := make(chan answer, 1)
	go func() {
		code, body := p.admin.raw("POST", p.path+"/candidates/"+cid+"/validate", map[string]any{})
		done <- answer{code, body}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("validation did not reach boundary")
	}
	later := p.intChange(p.writer, "Later work", agents+1)
	lr, _ := p.save(p.writer, later["id"].(string), parentLabRevision(t, later["head"]), "parent-later-save", parentLabPut("later.txt", "not in this release"))
	p.integrate(p.writer, lr, "parent-later-integrate")
	resumeOnce.Do(func() { close(resume) })
	select {
	case got := <-done:
		if got.code != 201 || got.body["status"] != "passed" {
			t.Fatalf("validation changed with live work: %d %v", got.code, got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("validation did not finish")
	}
	p.e.srv.labHook.Store(nil)
	p.req(p.admin, "POST", "/candidates/"+cid+"/promote", map[string]int{"expectedChannelVersion": 1}, 201)
	final := p.req(p.admin, "GET", "", nil, 200)
	if parentLabMap(t, final["channel"])["version"] != float64(2) || parentLabIntVersion(t, final) != agents+2 {
		t.Fatal(final)
	}
	cr := parentLabRevision(t, candidate["revision"])
	p.req(p.admin, "GET", "/revisions/"+cr+"/file?path=later.txt", nil, 404)
	if p.file(p.writer, lr, "later.txt") != "not in this release" {
		t.Fatal("later work was lost")
	}
}

func TestParentContinuousWorkflowMixingIsDenied(t *testing.T) {
	for _, workflow := range []string{"checkpoints", "integration"} {
		t.Run(workflow, func(t *testing.T) {
			p := newParentLabWorkflow(t, workflow)
			ch := p.change(p.admin, "Mode boundary", 1)
			r, _ := p.save(p.admin, ch["id"].(string), parentLabRevision(t, ch["head"]), "parent-mode-save", parentLabPut("a.txt", "retained"))
			p.share(p.admin, ch["id"].(string), r)
			if workflow == "checkpoints" {
				p.refused(p.admin, "POST", "/integrate", map[string]string{"revision": r, "idempotencyKey": "parent-wrong-mode"}, "workflow_mismatch")
				p.refused(p.admin, "POST", "/candidates", map[string]int{"baseChannelVersion": 1, "integrationVersion": 1}, "workflow_mismatch")
			} else {
				p.refused(p.admin, "POST", "/candidates", map[string]any{"baseChannelVersion": 1, "inputs": []string{r}}, "workflow_mismatch")
			}
		})
	}
}

func TestParentContinuousSimultaneousFunctionEditsHaveOneWinner(t *testing.T) {
	p := newParentLabWorkflow(t, "integration")
	actors := []client{p.admin, p.writer}
	revisions := make([]string, 2)
	contents := []string{"func Calculate() int { return 10 }\n", "func Calculate() int { return 20 }\n"}
	for i := range actors {
		ch := p.intChange(actors[i], fmt.Sprintf("Same function agent %d", i), 1)
		revisions[i], _ = p.save(actors[i], ch["id"].(string), parentLabRevision(t, ch["head"]), fmt.Sprintf("parent-same-function-save-%d", i), parentLabPut("calc.go", contents[i]))
	}
	codes := make([]int, 2)
	answers := make([]map[string]any, 2)
	var wg sync.WaitGroup
	for i := range actors {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], answers[i] = actors[i].raw("POST", p.path+"/integrate", map[string]string{"revision": revisions[i], "idempotencyKey": fmt.Sprintf("parent-same-function-integrate-%d", i)})
		}(i)
	}
	wg.Wait()
	if !(codes[0] == 201 && codes[1] == 409 || codes[1] == 201 && codes[0] == 409) {
		t.Fatalf("overlapping simultaneous integrations: %v", codes)
	}
	winner := 0
	if codes[1] == 201 {
		winner = 1
	}
	loser := 1 - winner
	if answers[loser]["reason"] != "integration_conflict" {
		t.Fatal(answers[loser])
	}
	state := p.req(p.admin, "GET", "/integration", nil, 200)
	head := parentLabRevision(t, parentLabMap(t, state["integration"])["revision"])
	if parentLabIntVersion(t, state) != 2 || p.file(actors[winner], head, "calc.go") != contents[winner] {
		t.Fatal("winner's accepted content was replaced")
	}
	if p.file(actors[loser], revisions[loser], "calc.go") != contents[loser] {
		t.Fatal("losing function edit was lost")
	}
	p.req(actors[winner], "GET", "/revisions/"+revisions[loser], nil, 404)
	channel := parentLabMap(t, p.req(p.admin, "GET", "/channel", nil, 200)["channel"])
	if channel["version"] != float64(1) {
		t.Fatal("accepting development work promoted an unvalidated release")
	}
}
