package platform

import (
	"fmt"
	"testing"
	"time"
)

func TestSandboxBuilderPruneBoundsCompletedOnly(t *testing.T) {
	sb := newSandboxBuilderWith("zap+pq://127.0.0.1:9182", nil, nil)
	now := time.Now()

	active := &sandboxBuildRecord{sandboxID: "sb-active", buildID: "b-active", startedAt: now.Add(-2 * time.Hour), finished: make(chan struct{})}
	sb.byJob[active.sandboxID] = active
	sb.byBuild[active.buildID] = active

	// Insert expired completed record plus more than sandboxMaxCompletedRecords fresh completed ones.
	expired := &sandboxBuildRecord{
		sandboxID:   "sb-expired",
		buildID:     "b-expired",
		done:        true,
		completedAt: now.Add(-sandboxCompletedTTL - time.Second),
		logs:        "old",
		finished:    make(chan struct{}),
	}
	sb.byJob[expired.sandboxID] = expired
	sb.byBuild[expired.buildID] = expired

	total := sandboxMaxCompletedRecords + 10
	for i := range total {
		rec := &sandboxBuildRecord{
			sandboxID:   fmt.Sprintf("sb-%03d", i),
			buildID:     fmt.Sprintf("b-%03d", i),
			done:        true,
			completedAt: now.Add(time.Duration(i) * time.Millisecond),
			logs:        "done",
			finished:    make(chan struct{}),
		}
		sb.byJob[rec.sandboxID] = rec
		sb.byBuild[rec.buildID] = rec
	}

	sb.mu.Lock()
	sb.pruneLocked(now.Add(time.Second))
	sb.mu.Unlock()

	if _, ok := sb.byJob[active.sandboxID]; !ok {
		t.Fatal("active build record must not be evicted")
	}
	if _, ok := sb.byJob[expired.sandboxID]; ok {
		t.Fatal("expired completed record should be evicted")
	}
	if got := len(sb.byJob) - 1; got != sandboxMaxCompletedRecords {
		t.Fatalf("completed records = %d, want %d", got, sandboxMaxCompletedRecords)
	}
	if len(sb.byBuild) != len(sb.byJob) {
		t.Fatalf("byBuild (%d) and byJob (%d) out of sync", len(sb.byBuild), len(sb.byJob))
	}
	// Oldest 10 fresh completed records (0..9) should be evicted; newest should stay.
	if _, ok := sb.byJob["sb-000"]; ok {
		t.Fatal("oldest completed record sb-000 should be evicted")
	}
	if _, ok := sb.byJob[fmt.Sprintf("sb-%03d", total-1)]; !ok {
		t.Fatal("newest completed record should remain")
	}
}

func TestFirstRefusalBounded(t *testing.T) {
	refusals.Lock()
	clear(refusals.seen)
	refusals.Unlock()

	for i := range maxRefusals + 25 {
		if !firstRefusal("org", fmt.Sprintf("owner-%d", i)) {
			t.Fatalf("expected first refusal for owner-%d", i)
		}
	}
	refusals.Lock()
	n := len(refusals.seen)
	clear(refusals.seen)
	refusals.Unlock()
	if n > maxRefusals {
		t.Fatalf("refusals cache grew to %d (> %d)", n, maxRefusals)
	}
}

func TestInventoryCacheFreshReleasesExpired(t *testing.T) {
	c := &inventoryCache{
		inv: &inventoryRead{},
		at:  time.Now().Add(-inventoryTTL - time.Second),
	}
	if _, ok := c.fresh(); ok {
		t.Fatal("expired inventory should miss")
	}
	if c.inv != nil {
		t.Fatal("expired inventory snapshot should be cleared for GC")
	}
}
