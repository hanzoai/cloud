package projects

import (
	"context"
	"iter"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/object"
)

type countingStore struct {
	object.Store
	listCalls *atomic.Int32
}

func (c *countingStore) List(ctx context.Context, bucket string, o object.List) iter.Seq2[object.Info, error] {
	c.listCalls.Add(1)
	return c.Store.List(ctx, bucket, o)
}

func TestRefreshCooldownSkipsRepeatedS3Listings(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		f := startFakeS3(t)
		var listCalls atomic.Int32
		cs := &countingStore{Store: f, listCalls: &listCalls}
		was := objects
		objects = func() object.Store { return cs }
		t.Cleanup(func() { objects = was })

		_ = mountSites(t, nil, "")
		f.seed(mounted.State.blob.bucket, "acme/site/index.html", "hi")

		now := time.Unix(1_700_000_000, 0)
		h := newHoldings(t.Context())
		h.now = func() time.Time { return now }
		mounted.State.held = h
		t.Cleanup(h.wait)

		// First refresh performs one List scan.
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("first refresh List calls = %d, want 1", got)
		}

		// Subsequent refresh within cooldown skips S3 List.
		now = now.Add(2 * time.Minute)
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("within cooldown List calls = %d, want 1", got)
		}

		// After cooldown elapses, refresh scans again.
		now = now.Add(minRefreshInterval)
		refresh(mounted, "acme")
		h.wg.Wait()
		if got := listCalls.Load(); got != 2 {
			t.Fatalf("after cooldown List calls = %d, want 2", got)
		}
	})
}
