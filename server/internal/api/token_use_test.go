package api

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestTokenUseIsRecordedOncePerInterval(t *testing.T) {
	e := newWorkOSEnv(t)
	b, dan := e.person("user_dan", orgAcme, "")
	db := e.srv.DB
	for _, q := range []string{
		`CREATE TABLE token_use_writes(at TEXT)`,
		`CREATE TRIGGER count_token_use AFTER UPDATE OF last_used_at ON api_tokens BEGIN INSERT INTO token_use_writes VALUES(new.last_used_at); END`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	writes := func() int {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM token_use_writes`).Scan(&n)
		return n
	}
	lastUsed := func() string {
		var at string
		db.QueryRow(`SELECT last_used_at FROM api_tokens WHERE user_id=?`, e.uid("user_dan")).Scan(&at)
		return at
	}
	settle := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for writes() < want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	burst := func(n int) {
		t.Helper()
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if code, _, err := reqJSON(context.Background(), dan, "GET", "/api/me", nil, nil); err != nil || code != 200 {
					t.Errorf("request: %d %v", code, err)
				}
			}()
		}
		wg.Wait()
	}

	burst(200)
	settle(1)
	burst(50)
	if n := writes(); n != 1 {
		t.Fatalf("250 requests in one interval wrote last_used_at %d times, want 1", n)
	}
	first := lastUsed()
	if first == "" {
		t.Fatal("token use was not recorded")
	}

	e.advance(2 * time.Minute)
	burst(100)
	settle(2)
	burst(20)
	if n := writes(); n != 2 {
		t.Fatalf("after the interval passed there were %d writes, want 2", n)
	}
	if second := lastUsed(); second <= first {
		t.Fatalf("last_used_at did not advance: %s then %s", first, second)
	}

	var tokens []struct {
		ID int64 `json:"id"`
	}
	if code := b.do("GET", "/api/tokens", nil, &tokens); code != 200 || len(tokens) != 1 {
		t.Fatalf("tokens: %d %+v", code, tokens)
	}
	if code := b.do("DELETE", fmt.Sprintf("/api/tokens/%d", tokens[0].ID), nil, nil); code != http.StatusNoContent {
		t.Fatalf("revoke: %d", code)
	}
	if code, _, _ := reqJSON(context.Background(), dan, "GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("a revoked token's next request: %d, want 401", code)
	}

	_, erin := e.person("user_erin", orgAcme, "")
	burst2 := func() int {
		code, _, _ := reqJSON(context.Background(), erin, "GET", "/api/me", nil, nil)
		return code
	}
	if code := burst2(); code != 200 {
		t.Fatalf("erin: %d", code)
	}
	if _, err := db.Exec(`UPDATE api_tokens SET expires_at=? WHERE user_id=?`, e.clock().Add(-time.Second).UTC().Format(time.RFC3339), e.uid("user_erin")); err != nil {
		t.Fatal(err)
	}
	if code := burst2(); code != 401 {
		t.Fatalf("an expired token's next request: %d, want 401", code)
	}
}
