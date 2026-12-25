package readiness

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// DefaultVitalProbeTTL is how long a vital dependency probe's result is cached
// before the next /readyz check re-runs it. Short enough to withdraw traffic
// quickly when a store breaks mid-flight, long enough that probe bursts never
// storm the dependency.
const DefaultVitalProbeTTL = 2 * time.Second

// DefaultVitalProbeTimeout bounds each individual vital dependency probe run so
// a hung network socket or stalled database cannot stall /readyz indefinitely.
const DefaultVitalProbeTimeout = 1500 * time.Millisecond

var (
	probeNow          = time.Now
	vitalProbeTimeout = DefaultVitalProbeTimeout

	vitalProbes struct {
		mu sync.RWMutex
		m  map[string]*vitalProbe
	}
)

type vitalProbe struct {
	name string
	ttl  time.Duration
	fn   func(context.Context) error

	mu        sync.Mutex
	checked   bool
	checkedAt time.Time
	lastErr   string
	inFlight  *probeCall
}

type probeCall struct {
	ctx    context.Context
	done   chan struct{}
	errMsg string
}

// RegisterVitalProbe registers (or replaces) a live dependency readiness probe
// for a vital subsystem. When CheckVitalProbes reports an error from any
// registered vital probe, /readyz flips to 503 "unfit" until the probe
// succeeds again; /healthz stays 200.
//
// Empty names and nil functions are ignored. Non-positive TTLs default to
// DefaultVitalProbeTTL.
func RegisterVitalProbe(name string, ttl time.Duration, fn func(context.Context) error) {
	if name == "" || fn == nil {
		return
	}
	if ttl <= 0 {
		ttl = DefaultVitalProbeTTL
	}
	vitalProbes.mu.Lock()
	defer vitalProbes.mu.Unlock()
	if vitalProbes.m == nil {
		vitalProbes.m = map[string]*vitalProbe{}
	}
	vitalProbes.m[name] = &vitalProbe{
		name: name,
		ttl:  ttl,
		fn:   fn,
	}
}

// UnregisterVitalProbe removes a previously registered vital probe.
func UnregisterVitalProbe(name string) {
	if name == "" {
		return
	}
	vitalProbes.mu.Lock()
	defer vitalProbes.mu.Unlock()
	delete(vitalProbes.m, name)
}

// CheckVitalProbe evaluates a single named vital probe using its TTL cache and
// single-flight coalescing. Returns "" if the probe is unregistered or healthy,
// or a sanitized error reason if it failed.
func CheckVitalProbe(ctx context.Context, name string) string {
	if name == "" {
		return ""
	}
	vitalProbes.mu.RLock()
	p := vitalProbes.m[name]
	vitalProbes.mu.RUnlock()
	if p == nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return p.check(ctx)
}

// CheckVitalProbes evaluates all registered vital probes (using each probe's
// TTL cache and single-flight coalescing) and returns a fresh map of
// subsystem -> sanitized error reason for every probe that failed. Returns nil
// when all vital probes succeed or none are registered.
func CheckVitalProbes(ctx context.Context) map[string]string {
	vitalProbes.mu.RLock()
	if len(vitalProbes.m) == 0 {
		vitalProbes.mu.RUnlock()
		return nil
	}
	probes := make([]*vitalProbe, 0, len(vitalProbes.m))
	for _, p := range vitalProbes.m {
		probes = append(probes, p)
	}
	vitalProbes.mu.RUnlock()

	if ctx == nil {
		ctx = context.Background()
	}

	if len(probes) == 1 {
		if reason := probes[0].check(ctx); reason != "" {
			return map[string]string{probes[0].name: reason}
		}
		return nil
	}

	reasons := make([]string, len(probes))
	var wg sync.WaitGroup
	for i, p := range probes {
		wg.Add(1)
		go func(idx int, vp *vitalProbe) {
			defer wg.Done()
			reasons[idx] = vp.check(ctx)
		}(i, p)
	}
	wg.Wait()

	var unhealthy map[string]string
	for i, reason := range reasons {
		if reason == "" {
			continue
		}
		if unhealthy == nil {
			unhealthy = map[string]string{}
		}
		unhealthy[probes[i].name] = reason
	}
	return unhealthy
}

func (p *vitalProbe) check(ctx context.Context) string {
	p.mu.Lock()
	if p.checked && probeNow().Sub(p.checkedAt) < p.ttl {
		errMsg := p.lastErr
		p.mu.Unlock()
		return errMsg
	}
	call := p.inFlight
	if call == nil {
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), vitalProbeTimeout)
		call = &probeCall{ctx: probeCtx, done: make(chan struct{})}
		p.inFlight = call
		go p.execute(call, cancel)
	}
	p.mu.Unlock()

	// A driver may ignore context cancellation. Bound every waiter, including
	// the first, and keep a single worker until the driver actually returns.
	select {
	case <-call.done:
		return call.errMsg
	case <-call.ctx.Done():
		select {
		case <-call.done:
			return call.errMsg
		default:
			return sanitizeProbeErr(call.ctx.Err())
		}
	case <-ctx.Done():
		return sanitizeProbeErr(ctx.Err())
	}
}

func (p *vitalProbe) execute(call *probeCall, cancel context.CancelFunc) {
	defer cancel()
	errMsg := runVitalProbe(call.ctx, p.fn)
	if err := call.ctx.Err(); err != nil {
		errMsg = sanitizeProbeErr(err)
	}
	call.errMsg = errMsg
	p.mu.Lock()
	p.checked = true
	p.checkedAt = probeNow()
	p.lastErr = errMsg
	if p.inFlight == call {
		p.inFlight = nil
	}
	p.mu.Unlock()
	close(call.done)
}

func runVitalProbe(ctx context.Context, fn func(context.Context) error) (errMsg string) {
	defer func() {
		if r := recover(); r != nil {
			errMsg = sanitizeProbeErr(fmt.Errorf("vital probe panic: %v", r))
		}
	}()

	if err := fn(ctx); err != nil {
		return sanitizeProbeErr(err)
	}
	return ""
}

func sanitizeProbeErr(err error) string {
	msg := SanitizeError(err)
	if msg == "" {
		return "vital probe failed"
	}
	return msg
}

// resetProbesForTest clears all registered vital probes between tests.
func resetProbesForTest() {
	vitalProbes.mu.Lock()
	defer vitalProbes.mu.Unlock()
	vitalProbes.m = nil
}
