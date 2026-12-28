// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/backoff"
	"hanzo.ai/cloud/sdk/readiness"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// Configurable failure-isolation and circuit-breaker parameters for non-required
// plugins. Package vars so tests can tune deadlines/backoffs down to milliseconds
// while production keeps conservative bounds.
var (
	// PluginInitTimeout bounds synchronous mount time for a non-required plugin
	// so a hung upstream (e.g. unreachable S3) cannot stall Cloud boot.
	PluginInitTimeout = 15 * time.Second
	// PluginRetryInitial is the initial backoff before probing a degraded plugin.
	PluginRetryInitial = 2 * time.Second
	// PluginRetryMax caps exponential backoff for degraded plugin recovery.
	PluginRetryMax = 60 * time.Second
	// PluginBreakerThreshold is the consecutive failure count that trips the
	// reconnect circuit breaker from closed to open.
	PluginBreakerThreshold = 3
)

type mountOutcome struct {
	def            *zip.App
	err            error
	compositionErr error
}

func cleanupMountApp(def *zip.App) {
	if def == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = def.ShutdownWithContext(ctx)
}

// release frees what a failed Use opened: the hooks it registered on def, then the
// app's own Shutdown, for the stores it holds outside def. Each retry opens them again,
// so what one try leaves open is lost for good. A Shutdown that cannot run on an app
// that never finished mounting is logged and costs nothing more.
func release(spec Plugin, def *zip.App) {
	cleanupMountApp(def)
	if spec.Shutdown == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			luxlog.Default().Warn("shutdown after a failed mount panicked", "name", spec.Name, "panic", r)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := spec.Shutdown(ctx); err != nil {
		luxlog.Default().Warn("shutdown after a failed mount", "name", spec.Name, "err", err)
	}
}

type mountAttempt struct {
	ch        chan mountOutcome
	abandoned atomic.Bool
}

// tryMountWithDeadline executes spec.Use and prefix confinement check within
// deadline. Composition violations (held) return compositionErr so programmer
// mistakes still fail closed; runtime/dependency failures and timeouts return err
// so the caller can degrade the plugin safely. Any partial resources registered
// via def.OnShutdown are always torn down on error, composition refusal, or late
// return after deadline expiry.
func tryMountWithDeadline(spec Plugin, deps Deps, prefixes []string, deadline time.Duration) (*zip.App, error, error) {
	def, pending, err, compErr := tryMountWithDeadlineAttempt(spec, deps, prefixes, deadline)
	if pending != nil {
		pending.abandoned.Store(true)
		select {
		case out := <-pending.ch:
			cleanupMountApp(out.def)
		default:
		}
	}
	return def, err, compErr
}

// tryMountWithDeadlineAttempt matches tryMountWithDeadline except that when
// deadline expires while spec.Use is still running, it returns the live attempt
// instead of abandoning it so a degradedSlot supervisor can wait for or adopt
// the in-flight mount without spawning a second concurrent spec.Use.
func tryMountWithDeadlineAttempt(spec Plugin, deps Deps, prefixes []string, deadline time.Duration) (*zip.App, *mountAttempt, error, error) {
	if deadline <= 0 {
		deadline = 15 * time.Second
	}
	attempt := &mountAttempt{ch: make(chan mountOutcome, 1)}
	go func() {
		planeMountEnter()
		defer planeMountLeave()
		def := zip.New(zip.Config{
			AppName:               spec.Name,
			Logger:                luxlog.Default(),
			DisableStartupMessage: true,
			MCP:                   zip.MCPConfig{Disabled: true},
			OpenAPI:               zip.OpenAPIConfig{Disabled: true},
		})
		defer func() {
			if r := recover(); r != nil {
				release(spec, def)
				attempt.ch <- mountOutcome{err: fmt.Errorf("mount %s panicked: %v", spec.Name, r)}
			}
		}()
		if err := spec.Use(def, deps); err != nil {
			release(spec, def)
			attempt.ch <- mountOutcome{err: err}
			return
		}
		if err := held(def, prefixes); err != nil {
			release(spec, def)
			attempt.ch <- mountOutcome{compositionErr: err}
			return
		}
		if attempt.abandoned.Load() {
			cleanupMountApp(def)
			return
		}
		attempt.ch <- mountOutcome{def: def}
	}()

	timer := time.NewTimer(deadline)
	defer timer.Stop()
	select {
	case out := <-attempt.ch:
		return out.def, nil, out.err, out.compositionErr
	case <-timer.C:
		return nil, attempt, fmt.Errorf("init deadline exceeded (%s)", deadline), nil
	}
}

// degradedSlot holds an atomically swappable child *zip.App for a non-required
// plugin that failed to mount at boot, plus its circuit-broken reconnect loop.
type degradedSlot struct {
	spec     Plugin
	deps     Deps
	prefixes []string
	logger   luxlog.Logger

	live     atomic.Pointer[zip.App]
	lastErr  atomic.Pointer[string]
	breaker  *Breaker
	attempts atomic.Int64

	mu       sync.Mutex
	shutdown ShutdownFunc
	pending  *mountAttempt
	cancel   context.CancelFunc
	done     chan struct{}
}

// Degrade serves spec's prefixes as unavailable, names spec in the host's absent
// list and mounts it again with backoff until it succeeds. It is for a subsystem
// mounted on the host's own app (Root) that could not finish; a Use subsystem gets
// the same by returning its error.
func Degrade(app *zip.App, spec Plugin, deps Deps, err error) {
	installDegradedSlot(app, spec, deps, UsePrefixes(spec.Name, spec.Prefixes), err, luxlog.Default())
}

func installDegradedSlot(app *zip.App, spec Plugin, deps Deps, prefixes []string, initErr error, logger luxlog.Logger) {
	installDegradedSlotWithPending(app, spec, deps, prefixes, initErr, nil, logger)
}

func installDegradedSlotWithPending(app *zip.App, spec Plugin, deps Deps, prefixes []string, initErr error, pending *mountAttempt, logger luxlog.Logger) {
	readiness.Degraded(spec.Name, initErr)

	ctx, cancel := context.WithCancel(context.Background())
	base := PluginRetryInitial
	if base <= 0 {
		base = 2 * time.Second
	}
	maxBackoff := PluginRetryMax
	if maxBackoff < base {
		maxBackoff = base
	}
	threshold := PluginBreakerThreshold
	if threshold <= 0 {
		threshold = 3
	}
	slot := &degradedSlot{
		spec:     spec,
		deps:     deps,
		prefixes: prefixes,
		logger:   logger,
		breaker: NewBreaker(BreakerConfig{
			Threshold:    threshold,
			BaseCooldown: base,
			MaxCooldown:  maxBackoff,
			JitterRatio:  0.25,
		}),
		pending: pending,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	msg := readiness.SanitizeError(initErr)
	if msg == "" {
		msg = "unavailable"
	}
	slot.lastErr.Store(&msg)
	// Record the initial boot failure against the canonical breaker.
	slot.breaker.RecordFailure()

	// Dedicated /v1/<name>/health endpoint reporting degraded state until live
	// (skip if the host already registered a generic liveness route at this path).
	healthPath := "/v1/" + spec.Name + "/health"
	if !app.Declares(http.MethodGet, healthPath) {
		app.Raw(http.MethodGet, healthPath, slot.serveHealth)
	}

	// Swappable route handlers covering every declared prefix of the plugin.
	for _, p := range prefixes {
		clean := strings.TrimRight(p, "/")
		if clean == "" {
			continue
		}
		app.Raw(zip.MethodAll, clean, slot.serve)
		app.Raw(zip.MethodAll, clean+"/*", slot.serve)
	}

	app.OnShutdown(func(sdCtx context.Context) error {
		slot.cancel()
		<-slot.done
		readiness.Clear(spec.Name)
		slot.mu.Lock()
		sd := slot.shutdown
		slot.shutdown = nil
		slot.mu.Unlock()
		var firstErr error
		if live := slot.live.Swap(nil); live != nil {
			if err := live.ShutdownWithContext(sdCtx); err != nil {
				firstErr = err
			}
		}
		if sd != nil {
			if err := sd(sdCtx); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	})

	logger.Warn("subsystem degraded at boot; starting circuit-broken reconnect supervisor",
		"name", spec.Name, "err", msg, "prefixes", prefixes)
	go slot.supervise(ctx)
}

func (s *degradedSlot) reason() string {
	if p := s.lastErr.Load(); p != nil {
		return *p
	}
	return "unavailable"
}

func (s *degradedSlot) breakerState() BreakerState {
	return s.breaker.State()
}

func (s *degradedSlot) serveHealth(c *zip.Ctx) error {
	if live := s.live.Load(); live != nil {
		if live.Declares(http.MethodGet, "/v1/"+s.spec.Name+"/health") {
			live.Fiber().Handler()(c.Fiber().RequestCtx())
			return nil
		}
		return c.JSON(http.StatusOK, map[string]any{
			"service": s.spec.Name,
			"status":  "ok",
		})
	}
	return c.JSON(http.StatusOK, map[string]any{
		"service": s.spec.Name,
		"status":  "degraded",
		"reason":  s.reason(),
		"breaker": string(s.breakerState()),
	})
}

func (s *degradedSlot) serve(c *zip.Ctx) error {
	if live := s.live.Load(); live != nil {
		live.Fiber().Handler()(c.Fiber().RequestCtx())
		return nil
	}
	return c.JSON(http.StatusServiceUnavailable, map[string]any{
		"error":     fmt.Sprintf("%s unavailable: degraded", s.spec.Name),
		"subsystem": s.spec.Name,
		"status":    "degraded",
	})
}

// supervise runs a circuit-broken (closed -> open -> half-open) reconnect loop
// backed by the canonical cloud.Breaker until the plugin recovers or ctx cancels.
func (s *degradedSlot) adopt(def *zip.App) bool {
	if buildErr := def.Build(); buildErr != nil {
		cleanupMountApp(def)
		s.breaker.RecordFailure()
		msg := readiness.SanitizeError(fmt.Errorf("build recovered app: %w", buildErr))
		if msg == "" {
			msg = "unavailable"
		}
		s.lastErr.Store(&msg)
		s.logger.Warn("degraded subsystem build failed; backing off",
			"name", s.spec.Name, "err", msg, "breaker", s.breakerState())
		return false
	}
	s.mu.Lock()
	if s.spec.Shutdown != nil {
		s.shutdown = s.spec.Shutdown
	}
	s.mu.Unlock()
	s.live.Store(def)
	flushPlaneStages()
	s.breaker.RecordSuccess()
	readiness.Clear(s.spec.Name)
	s.logger.Info("degraded subsystem recovered and hot-mounted", "name", s.spec.Name)
	return true
}

func (s *degradedSlot) recordFailure(err error, wait time.Duration) {
	s.breaker.RecordFailure()
	msg := readiness.SanitizeError(err)
	if msg == "" {
		msg = "unavailable"
	}
	s.lastErr.Store(&msg)
	s.logger.Warn("degraded subsystem reconnect failed; backing off",
		"name", s.spec.Name, "err", msg, "breaker", s.breakerState(),
		"consecutive_failures", s.breaker.Failures(), "next_backoff", wait)
}

func (s *degradedSlot) supervise(ctx context.Context) {
	defer close(s.done)

	base := PluginRetryInitial
	if base <= 0 {
		base = 2 * time.Second
	}
	maxBackoff := PluginRetryMax
	if maxBackoff < base {
		maxBackoff = base
	}

	step := backoff.NewStepper(backoff.Policy{
		Initial: base,
		Max:     maxBackoff,
		Factor:  2,
		Jitter:  0.25,
	})

	for {
		if s.pending != nil {
			p := s.pending
			select {
			case out := <-p.ch:
				s.pending = nil
				err := out.err
				if out.compositionErr != nil {
					err = out.compositionErr
				}
				if err == nil {
					if s.adopt(out.def) {
						return
					}
					continue
				}
				s.recordFailure(err, step.Next())
			case <-ctx.Done():
				p.abandoned.Store(true)
				select {
				case out := <-p.ch:
					cleanupMountApp(out.def)
				default:
				}
				return
			}
		}

		wait := step.Next()
		if ok, bw := s.breaker.Allow(); !ok && bw > wait {
			wait = bw
		}
		if err := (backoff.Policy{Initial: wait, Max: wait}).Sleep(ctx, 1); err != nil {
			return
		}
		// Admit half-open probe when the breaker cooldown has elapsed.
		_, _ = s.breaker.Allow()

		s.attempts.Add(1)
		def, pending, err, compErr := tryMountWithDeadlineAttempt(s.spec, s.deps, s.prefixes, PluginInitTimeout)
		if pending != nil {
			s.pending = pending
			s.recordFailure(err, wait)
			continue
		}
		if compErr != nil {
			err = compErr
		}
		if err != nil {
			s.recordFailure(err, wait)
			continue
		}
		if s.adopt(def) {
			return
		}
	}
}

// jitteredBackoff applies ±25% full-range jitter to prevent synchronized retry storms.
func jitteredBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Millisecond
	}
	return backoff.Policy{Initial: d, Max: d, Jitter: 0.25}.Delay(0)
}
