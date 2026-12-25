package readiness

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVitalProbe_HealthyFailAndRecover(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	var broken atomic.Bool
	RegisterVitalProbe("iam", 15*time.Millisecond, func(context.Context) error {
		if broken.Load() {
			return errors.New("connection refused")
		}
		return nil
	})

	if got := CheckVitalProbes(context.Background()); len(got) != 0 {
		t.Fatalf("healthy probe reported unhealthy: %v", got)
	}

	broken.Store(true)
	time.Sleep(25 * time.Millisecond)

	got := CheckVitalProbes(context.Background())
	if len(got) != 1 || !strings.Contains(got["iam"], "connection refused") {
		t.Fatalf("failing probe = %v, want iam with connection refused", got)
	}

	broken.Store(false)
	time.Sleep(25 * time.Millisecond)

	if got := CheckVitalProbes(context.Background()); len(got) != 0 {
		t.Fatalf("recovered probe still unhealthy: %v", got)
	}
}

func TestVitalProbe_TTLCachingPreventsStorm(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	var calls atomic.Int32
	RegisterVitalProbe("iam", 2*time.Second, func(context.Context) error {
		calls.Add(1)
		return nil
	})

	for range 25 {
		if got := CheckVitalProbes(context.Background()); len(got) != 0 {
			t.Fatalf("unexpected failure: %v", got)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe called %d times within TTL, want 1", got)
	}
}

func TestVitalProbe_SingleFlightCoalescesConcurrentChecks(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var startOnce sync.Once

	RegisterVitalProbe("iam", 2*time.Second, func(context.Context) error {
		calls.Add(1)
		startOnce.Do(func() { close(started) })
		<-release
		return errors.New("db unreachable")
	})

	const callers = 16
	results := make([]map[string]string, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = CheckVitalProbes(context.Background())
		}(i)
	}

	<-started
	// Let the remaining goroutines pile onto the in-flight probe.
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent checks invoked probe %d times, want 1", got)
	}
	for i, res := range results {
		if len(res) != 1 || res["iam"] != "db unreachable" {
			t.Fatalf("caller %d got %v, want map[iam:db unreachable]", i, res)
		}
	}
}

func TestVitalProbe_RedactsSecretsAndDSNs(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	RegisterVitalProbe("iam", 10*time.Millisecond, func(context.Context) error {
		return errors.New("dial postgres://iamadmin:s3cr3tPass!@sql.internal:5432/iam?password=leakme Authorization: Bearer tok_secret_999 failed")
	})

	got := CheckVitalProbes(context.Background())
	msg := got["iam"]
	if msg == "" {
		t.Fatal("expected failing probe message")
	}
	for _, leak := range []string{"iamadmin", "s3cr3tPass!", "leakme", "tok_secret_999"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("probe error leaked secret %q in %q", leak, msg)
		}
	}
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("expected redaction marker in %q", msg)
	}
}

func TestVitalProbe_BoundedTimeout(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	prevTimeout := vitalProbeTimeout
	vitalProbeTimeout = 40 * time.Millisecond
	t.Cleanup(func() { vitalProbeTimeout = prevTimeout })

	RegisterVitalProbe("iam", time.Second, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})

	start := time.Now()
	got := CheckVitalProbes(context.Background())
	elapsed := time.Since(start)
	if len(got) != 1 || !strings.Contains(got["iam"], "deadline exceeded") {
		t.Fatalf("hung probe = %v, want deadline exceeded", got)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("hung probe took %v, want bounded near %v", elapsed, vitalProbeTimeout)
	}
}

func TestVitalProbe_PanicRecoveredWithoutDeadlock(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	RegisterVitalProbe("iam", time.Second, func(context.Context) error {
		panic("boom password=topsecret")
	})

	got := CheckVitalProbes(context.Background())
	msg := got["iam"]
	if !strings.Contains(msg, "panic") {
		t.Fatalf("expected recovered panic message, got %q", msg)
	}
	if strings.Contains(msg, "topsecret") {
		t.Fatalf("panic error leaked secret: %q", msg)
	}
}

func TestVitalProbe_UnregisterAndInvalidIgnored(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	RegisterVitalProbe("", time.Second, func(context.Context) error { return errors.New("ignored") })
	RegisterVitalProbe("nilfn", time.Second, nil)
	if got := CheckVitalProbes(context.Background()); len(got) != 0 {
		t.Fatalf("invalid registrations should be ignored, got %v", got)
	}

	RegisterVitalProbe("iam", time.Second, func(context.Context) error { return errors.New("down") })
	if got := CheckVitalProbes(context.Background()); len(got) != 1 {
		t.Fatalf("expected 1 failing probe, got %v", got)
	}

	UnregisterVitalProbe("iam")
	if got := CheckVitalProbes(context.Background()); len(got) != 0 {
		t.Fatalf("unregistered probe still reported: %v", got)
	}
}

func TestVitalProbe_MultipleProbesAndSingleCheck(t *testing.T) {
	resetProbesForTest()
	t.Cleanup(resetProbesForTest)

	RegisterVitalProbe("iam", time.Second, func(context.Context) error { return errors.New("sql timeout") })
	RegisterVitalProbe("other", time.Second, func(context.Context) error { return nil })

	got := CheckVitalProbes(context.Background())
	if len(got) != 1 || got["iam"] != "sql timeout" {
		t.Fatalf("CheckVitalProbes = %v, want only iam failure", got)
	}
	if reason := CheckVitalProbe(context.Background(), "iam"); reason != "sql timeout" {
		t.Fatalf("CheckVitalProbe(iam) = %q, want sql timeout", reason)
	}
	if reason := CheckVitalProbe(context.Background(), "other"); reason != "" {
		t.Fatalf("CheckVitalProbe(other) = %q, want empty", reason)
	}
	if reason := CheckVitalProbe(context.Background(), "missing"); reason != "" {
		t.Fatalf("CheckVitalProbe(missing) = %q, want empty", reason)
	}
}

func TestVitalProbe_StalledDriverCannotTrapWaiters(t *testing.T) {
	prev := vitalProbeTimeout
	vitalProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { vitalProbeTimeout = prev })
	var calls atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	p := &vitalProbe{name: "iam", ttl: time.Minute, fn: func(context.Context) error {
		if calls.Add(1) == 1 {
			<-release
		}
		return nil
	}}
	result := make(chan string, 1)
	go func() { result <- p.check(context.Background()) }()
	select {
	case reason := <-result:
		if !strings.Contains(reason, "deadline exceeded") {
			t.Fatalf("unexpected result %q", reason)
		}
	case <-time.After(time.Second):
		t.Fatal("first waiter hung")
	}
	p.mu.Lock()
	call := p.inFlight
	p.mu.Unlock()
	if call == nil {
		t.Fatal("lost track of hung worker")
	}
	for range 8 {
		if p.check(context.Background()) == "" {
			t.Fatal("stalled dependency reported ready")
		}
	}
	if calls.Load() != 1 {
		t.Fatal("spawned duplicate workers")
	}
	unblock()
	<-call.done
	if p.check(context.Background()) == "" {
		t.Fatal("late success cached as healthy")
	}
	p.mu.Lock()
	p.checkedAt = time.Time{}
	p.mu.Unlock()
	if got := p.check(context.Background()); got != "" {
		t.Fatalf("probe failed to recover: %s", got)
	}
}
