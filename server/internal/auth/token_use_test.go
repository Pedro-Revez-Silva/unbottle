package auth

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

func TestTokenUseClaimsOneWritePerInterval(t *testing.T) {
	now := time.Date(2026, 11, 22, 6, 0, 30, 500_000_000, time.UTC)
	s := &Service{Now: func() time.Time { return now }}
	stale := now.Add(-2 * time.Minute)

	var claims atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, ok := s.claimTokenUse("token-a", stale); ok {
				claims.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := claims.Load(); n != 1 {
		t.Fatalf("100 concurrent stale observations claimed %d writes, want 1", n)
	}
	if _, _, ok := s.claimTokenUse("token-a", time.Time{}); ok {
		t.Fatal("a stale read after the claim queued another write")
	}

	cutoff := now.Add(-tokenUseInterval).Truncate(time.Second)
	if _, _, ok := s.claimTokenUse("token-b", cutoff); ok {
		t.Fatal("a value exactly at the cutoff second counted as stale")
	}
	if _, _, ok := s.claimTokenUse("token-b", cutoff.Add(-time.Second)); !ok {
		t.Fatal("a value one second before the cutoff was not refreshed")
	}

	if _, _, ok := s.claimTokenUse("token-c", now.Add(2*time.Hour)); ok {
		t.Fatal("a last use recorded ahead of the clock was rewritten backward")
	}

	if _, _, ok := s.claimTokenUse("token-d", stale); !ok {
		t.Fatal("a stale token-d was not refreshed")
	}
	newer := now
	now = now.Add(-time.Second)
	if _, _, ok := s.claimTokenUse("token-d", stale); ok {
		t.Fatal("an older clock sample claimed a second write after a newer one")
	}
	now = newer

	now = now.Add(tokenUseInterval + time.Second)
	if _, _, ok := s.claimTokenUse("token-a", stale); !ok {
		t.Fatal("the next interval did not record use again")
	}
}

func TestTokenUseWriteFollowsTheTokenNotItsRow(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "unbottle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	now := time.Date(2026, 11, 22, 6, 0, 0, 0, time.UTC)
	s := &Service{DB: d, Now: func() time.Time { return now }}
	for _, q := range []string{
		`INSERT INTO users(id, github_id, login) VALUES(7, 70, 'dan')`,
		`INSERT INTO api_tokens(id, user_id, name, hash, prefix, expires_at) VALUES(1, 7, 'old', 'hash-old', 'ub_o', '2027-01-01T00:00:00Z')`,
		`DELETE FROM api_tokens WHERE id=1`,
		`INSERT INTO api_tokens(id, user_id, name, hash, prefix, expires_at) VALUES(1, 7, 'new', 'hash-new', 'ub_n', '2027-01-01T00:00:00Z')`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cutoff := now.Add(-tokenUseInterval)
	if err := s.writeTokenUse(context.Background(), "hash-old", now, cutoff); err != nil {
		t.Fatal(err)
	}
	var used string
	d.QueryRow(`SELECT last_used_at FROM api_tokens WHERE id=1`).Scan(&used)
	if used != "" {
		t.Fatalf("the revoked token's use was recorded on its replacement: %q", used)
	}
	if err := s.writeTokenUse(context.Background(), "hash-new", now, cutoff); err != nil {
		t.Fatal(err)
	}
	d.QueryRow(`SELECT last_used_at FROM api_tokens WHERE id=1`).Scan(&used)
	if used != "2026-11-22T06:00:00Z" {
		t.Fatalf("the token's own use: %q", used)
	}
	earlier := now.Add(-time.Second)
	if err := s.writeTokenUse(context.Background(), "hash-new", earlier, earlier.Add(-tokenUseInterval)); err != nil {
		t.Fatal(err)
	}
	d.QueryRow(`SELECT last_used_at FROM api_tokens WHERE id=1`).Scan(&used)
	if used != "2026-11-22T06:00:00Z" {
		t.Fatalf("a delayed older write moved the last use backward to %q", used)
	}
}
