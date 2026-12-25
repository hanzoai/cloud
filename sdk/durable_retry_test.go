package cloud

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetriedUntilItOpensOrStops(t *testing.T) {
	prevFirst, prevMax := durableRetryFirst, durableRetryMax
	durableRetryFirst, durableRetryMax = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { durableRetryFirst, durableRetryMax = prevFirst, prevMax })

	calls := 0
	if !retried(context.Background(), "cloud", "test", func() error {
		if calls++; calls < 3 {
			return errors.New("read-only")
		}
		return nil
	}) || calls != 3 {
		t.Fatalf("calls = %d, want it to open on the third", calls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if retried(ctx, "cloud", "test", func() error { return errors.New("read-only") }) {
		t.Fatal("reported open after the context ended")
	}
}
