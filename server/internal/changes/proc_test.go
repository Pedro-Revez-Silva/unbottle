package changes

import (
	"context"
	"errors"
	"testing"
)

func TestAReadWhoseRequestEndsMidwayReportsTheRequestEndingNotAGitFailure(t *testing.T) {
	st := newTestStore(t)
	oid, err := st.Write("blob", []byte("content\n"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err = st.cat.with(ctx, func(pr *proc) error {
		cancel()
		_, err := pr.out.ReadString('\n')
		return err
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrProcess) {
		t.Fatalf("a read whose request was cancelled midway: %v, want %v", err, context.Canceled)
	}
	if _, data, err := st.ReadObject(context.Background(), oid, 1<<20); err != nil || string(data) != "content\n" {
		t.Fatalf("the next read: %q, %v", data, err)
	}
}
