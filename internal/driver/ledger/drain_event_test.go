package ledger

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/meter"
)

// onLocalQueue installs an in-process SQLite-backed usage_queue as the process's
// shared queue so event-driven drain tests run deterministically everywhere
// without requiring an external Postgres server.
func onLocalQueue(t *testing.T) *queue {
	t.Helper()
	resetQueue()
	t.Cleanup(resetQueue)
	db, err := locus.System(queueSubsystem, t.TempDir())
	if err != nil {
		t.Fatalf("open local usage queue: %v", err)
	}
	if err := migrateQueue(context.Background(), db); err != nil {
		_ = db.Close()
		t.Fatalf("migrate local usage queue: %v", err)
	}
	q := &queue{db: db}
	shared.mu.Lock()
	shared.q = q
	shared.mu.Unlock()
	return q
}

func disableUsageBus(t *testing.T) {
	t.Helper()
	prev := openUsageBus
	openUsageBus = nil
	t.Cleanup(func() { openUsageBus = prev })
}

func withRetryDelay(t *testing.T, fn func(uint64) time.Duration) {
	t.Helper()
	prev := retryDelay
	retryDelay = fn
	t.Cleanup(func() { retryDelay = prev })
}

func localFinance(t *testing.T) (*meter.Client, money.FinanceClient) {
	t.Helper()
	fin := finance.New(finance.Local(t.TempDir(), testMaster))
	finance.Publish(fin)
	t.Cleanup(func() { finance.Publish(nil) })
	if _, err := fin.Deposit(context.Background(), money.DepositInput{
		Org: "acme", Subject: "acme", Amount: money.FromCents(100),
	}); err != nil {
		t.Fatalf("seed deposit: %v", err)
	}
	c, err := meter.New(meter.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return c, fin
}

// flakyFinance wraps a FinanceClient and fails the first failFirst RecordUsage
// calls with a transient error. It intentionally does not implement batcher so
// settle exercises per-row retry via q.later.
type flakyFinance struct {
	money.FinanceClient
	failFirst int64
	calls     atomic.Int64
}

func (f *flakyFinance) RecordUsage(ctx context.Context, in money.UsageInput) error {
	if f.calls.Add(1) <= f.failFirst {
		return errors.New("transient ledger outage")
	}
	return f.FinanceClient.RecordUsage(ctx, in)
}

func waitUntilFast(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(time.Millisecond)
	}
}

func stopAndWait(t *testing.T, stop context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Drain did not exit cleanly on context cancel")
	}
}

// Enqueueing a row into usage_queue wakes a parked drainQueue immediately
// (sub-50ms) without waiting for any periodic ticker, even with JetStream disabled.
func TestDrainQueueWakesImmediatelyOnEnqueue(t *testing.T) {
	disableUsageBus(t)
	c, fin := localFinance(t)
	q := onLocalQueue(t)
	ctx := context.Background()

	dctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Drain(dctx, t.Logf); close(done) }()

	waitUntilFast(t, 2*time.Second, "drainQueue to park", func() bool {
		return q.parks.Load() >= 1
	})

	each, _ := money.ParseUSD("0.25")
	act := meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}.Seal()

	start := time.Now()
	if err := c.Post(ctx, act); err != nil {
		t.Fatalf("post: %v", err)
	}

	waitUntilFast(t, 50*time.Millisecond, "enqueued debit to drain sub-50ms", func() bool {
		n, err := q.depth(ctx)
		return err == nil && n == 0 && spent(t, fin).Cmp(each) == 0
	})
	elapsed := time.Since(start)
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("drainQueue took %v to wake and post, want < 50ms", elapsed)
	}

	stopAndWait(t, stop, done)
}

// An idle queue performs zero DB claim queries during a waiting window exceeding
// the old 1-second polling interval, even with the persistent JetStream consumer live.
func TestDrainQueueIdlePerformsZeroClaims(t *testing.T) {
	c, _ := onBus(t)
	q := onLocalQueue(t)

	dctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Drain(dctx, t.Logf); close(done) }()

	waitUntilFast(t, 2*time.Second, "drainQueue to park", func() bool {
		return q.parks.Load() >= 1
	})
	claimsAtPark := q.claims.Load()

	// Wait well beyond the old 1,000ms ticker interval.
	time.Sleep(1500 * time.Millisecond)

	if got := q.claims.Load(); got != claimsAtPark {
		t.Fatalf("idle drainQueue ran %d extra DB claim queries during 1.5s wait (before=%d after=%d), want 0",
			got-claimsAtPark, claimsAtPark, got)
	}

	stopAndWait(t, stop, done)
}

// Failed/retryable rows wake at their backoff deadline (not on a 1s or 5m timer),
// and context cancellation exits cleanly with zero goroutine leaks.
func TestDrainQueueRetryWakesAtBackoffDeadlineAndCancelsCleanly(t *testing.T) {
	disableUsageBus(t)
	c, realFin := localFinance(t)
	flaky := &flakyFinance{FinanceClient: realFin, failFirst: 1}
	finance.Publish(flaky)

	const backoffDur = 120 * time.Millisecond
	withRetryDelay(t, func(uint64) time.Duration { return backoffDur })

	q := onLocalQueue(t)
	ctx := context.Background()

	// Allow any background runtime goroutines to settle before measuring baseline.
	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	dctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Drain(dctx, t.Logf); close(done) }()

	waitUntilFast(t, 2*time.Second, "drainQueue to park initially", func() bool {
		return q.parks.Load() >= 1
	})

	each, _ := money.ParseUSD("0.10")
	act := meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}.Seal()

	postedAt := time.Now()
	if err := c.Post(ctx, act); err != nil {
		t.Fatalf("post: %v", err)
	}

	// Wait for the first attempt to fail and park on the backoff deadline.
	waitUntilFast(t, 500*time.Millisecond, "first attempt failure and re-park", func() bool {
		return flaky.calls.Load() == 1 && q.parks.Load() >= 2
	})
	claimsWhileDeferred := q.claims.Load()

	// Wait for the retry to wake at the 120ms backoff deadline and succeed.
	waitUntilFast(t, 800*time.Millisecond, "retry at backoff deadline", func() bool {
		n, err := q.depth(ctx)
		return err == nil && n == 0 && spent(t, realFin).Cmp(each) == 0
	})
	elapsed := time.Since(postedAt)
	if elapsed < backoffDur-20*time.Millisecond {
		t.Fatalf("retry fired too early at %v, want >= %v", elapsed, backoffDur-20*time.Millisecond)
	}
	if elapsed >= 600*time.Millisecond {
		t.Fatalf("retry took %v, expected wake near %v backoff deadline", elapsed, backoffDur)
	}
	if flaky.calls.Load() != 2 {
		t.Fatalf("RecordUsage called %d times, want 2", flaky.calls.Load())
	}
	// Should have run at most 1 retry claim (to pick up the deferred row) plus 1 empty claim before re-parking.
	if delta := q.claims.Load() - claimsWhileDeferred; delta > 2 {
		t.Fatalf("expected at most 2 claim queries for retry + re-park, got %d", delta)
	}

	// Verify immediate clean cancellation while parked on a long retry timer.
	flaky.failFirst = 100
	withRetryDelay(t, func(uint64) time.Duration { return 30 * time.Second })
	parksBeforeCancelTest := q.parks.Load()
	act2 := meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}.Seal()
	if err := c.Post(ctx, act2); err != nil {
		t.Fatalf("post act2: %v", err)
	}
	waitUntilFast(t, 500*time.Millisecond, "drainQueue to park on 30s retry timer", func() bool {
		return flaky.calls.Load() >= 3 && q.parks.Load() > parksBeforeCancelTest
	})

	cancelAt := time.Now()
	stopAndWait(t, stop, done)
	if d := time.Since(cancelAt); d >= 200*time.Millisecond {
		t.Fatalf("cancel took %v, expected immediate exit", d)
	}

	// Verify zero goroutine leaks from drainQueue / runShift.
	waitUntilFast(t, 500*time.Millisecond, "goroutines to return to baseline", func() bool {
		return runtime.NumGoroutine() <= baseGoroutines
	})
}

// A peer pod publishing "ledger:usage:wake" over the shared coord bus wakes a
// parked drainQueue immediately without waiting for any fallback timer.
func TestDrainQueueCoordWakeFromPeerPod(t *testing.T) {
	disableUsageBus(t)
	pod := coordtest.Memory(t)
	podA := pod("pod-a")
	podB := pod("pod-b")
	coordtest.Default(t, podA)

	c, fin := localFinance(t)
	q := onLocalQueue(t)
	ctx := context.Background()

	dctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Drain(dctx, t.Logf); close(done) }()

	waitUntilFast(t, 2*time.Second, "drainQueue to park", func() bool {
		return q.parks.Load() >= 1
	})

	each, _ := money.ParseUSD("0.15")
	act := meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}.Seal()
	body, err := encode(act)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate pod-b inserting directly into shared SQL (bypassing pod-a's local wake
	// channel) and publishing "ledger:usage:wake" on the shared coord bus.
	if _, err := q.db.ExecContext(ctx,
		`INSERT INTO usage_queue (ref, org, body, enqueued_at) VALUES ($1, $2, $3, $4)`,
		act.Ref, act.Org, string(body), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := podB.Publish(usageWakeSubject, nil); err != nil {
		t.Fatalf("peer publish wake: %v", err)
	}

	waitUntilFast(t, 200*time.Millisecond, "peer coord wake to drain debit", func() bool {
		n, err := q.depth(ctx)
		return err == nil && n == 0 && spent(t, fin).Cmp(each) == 0
	})
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("coord wake took %v, expected immediate wake", elapsed)
	}

	stopAndWait(t, stop, done)
}

// A debit published to this pod's JetStream USAGE stream while drainQueue is
// already parked is ingested immediately by the persistent Consume goroutine.
func TestDrainQueueJetStreamConsumePushesWhileParked(t *testing.T) {
	c, fin := onBus(t)
	q := onLocalQueue(t)
	ctx := context.Background()

	dctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Drain(dctx, t.Logf); close(done) }()

	waitUntilFast(t, 2*time.Second, "drainQueue to park", func() bool {
		return q.parks.Load() >= 1
	})

	each, _ := money.ParseUSD("0.20")
	act := meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}.Seal()
	start := time.Now()
	if err := publish(ctx, act); err != nil {
		t.Fatalf("publish to usage stream: %v", err)
	}

	waitUntilFast(t, 500*time.Millisecond, "JetStream Consume to shift and drain debit", func() bool {
		n, err := q.depth(ctx)
		return err == nil && n == 0 && pending(t) == 0 && spent(t, fin).Cmp(each) == 0
	})
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("JetStream push drain took %v, expected immediate push without 1s polling", elapsed)
	}

	stopAndWait(t, stop, done)
}

// When more than drainBatch rows are waiting, drainQueue drains every batch
// immediately in a tight loop before parking once on an empty queue.
func TestDrainQueueDrainsFullBacklogBeforeParking(t *testing.T) {
	disableUsageBus(t)
	c, fin := localFinance(t)
	q := onLocalQueue(t)
	ctx := context.Background()

	const total = drainBatch + 25
	each, _ := money.ParseUSD("0.001")
	want := money.Zero()
	for range total {
		if err := c.Post(ctx, meter.Usage{User: "acme", Org: "acme", Amount: each.Unwrap(), Model: "kai"}); err != nil {
			t.Fatalf("post: %v", err)
		}
		want = want.Add(each)
	}

	dctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Drain(dctx, t.Logf); close(done) }()

	waitUntilFast(t, 2*time.Second, "backlog to drain and park once", func() bool {
		return q.parks.Load() >= 1
	})

	if n, err := q.depth(ctx); err != nil || n != 0 {
		t.Fatalf("after first park: depth=%d err=%v, want 0", n, err)
	}
	if s := spent(t, fin); s.Cmp(want) != 0 {
		t.Fatalf("after first park: ledger moved %s, want %s", s, want)
	}
	if parks := q.parks.Load(); parks != 1 {
		t.Fatalf("expected drainQueue to drain full backlog before parking once, parks=%d", parks)
	}

	stopAndWait(t, stop, done)
}
