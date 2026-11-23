package diff

import (
	"context"
	"testing"
)

func TestPeekReturnsOnlyWhatIsCachedAndNeverComputes(t *testing.T) {
	c := NewCache(1000)
	if d, ok := c.Peek("a", "b"); ok || d != nil {
		t.Fatalf("an empty cache returned %v", d)
	}
	want := &Diff{From: "a", To: "b"}
	if _, err := c.Get(context.Background(), "a", "b", func(context.Context) (*Diff, error) { return want, nil }); err != nil {
		t.Fatal(err)
	}
	if d, ok := c.Peek("a", "b"); !ok || d != want {
		t.Fatalf("a cached diff was not returned: %v %t", d, ok)
	}
}
