package api

import (
	"testing"
	"time"
)

func TestRateLimiterEnforcesBurstAndRefills(t *testing.T) {
	l := newRateLimiter(2, 3)
	now := time.Now()
	for i := 0; i < 3; i++ {
		if ok, _ := l.allow("1.2.3.4", now); !ok {
			t.Fatalf("call %d should be allowed", i)
		}
	}
	if ok, wait := l.allow("1.2.3.4", now); ok || wait <= 0 {
		t.Fatalf("4th call should be limited, got ok=%v wait=%v", ok, wait)
	}
	// Different IP stays independent.
	if ok, _ := l.allow("5.6.7.8", now); !ok {
		t.Fatal("other IP should be allowed")
	}
	// After 1 second at 2/s, 2 tokens are refilled.
	if ok, _ := l.allow("1.2.3.4", now.Add(time.Second)); !ok {
		t.Fatal("should refill after 1s")
	}
}
