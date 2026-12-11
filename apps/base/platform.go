// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	luxlog "github.com/luxfi/log"
	baseapp "hanzo.ai/base"
	"hanzo.ai/cloud/sdk/readiness"
	"zap-proto.io/zip"
)

// waitlistReadinessKey scopes waitlist degradation in sdk/readiness so /healthz
// and /readyz surface waitlist storage outages without marking the entire "base"
// subsystem (or its plane RPCs) degraded.
const waitlistReadinessKey = "base/waitlist"

var (
	// platformBootTimeout bounds the startup and lazy-recovery open attempts for
	// the platform waitlist Base app so an unreachable or hung object store never
	// stalls host boot or blocks request goroutines indefinitely.
	platformBootTimeout = 5 * time.Second

	// platformRetryInitial and platformRetryMax bound the exponential backoff
	// used by the background recovery loop when boot initialization fails.
	platformRetryInitial = 1 * time.Second
	platformRetryMax     = 30 * time.Second

	// platformRequestRetryCooldown throttles request-triggered lazy recovery
	// attempts while storage is still unavailable (aligned with Retry-After: 5).
	platformRequestRetryCooldown = 5 * time.Second

	// openPlatformApp constructs the platform waitlist Base app; overridable in tests.
	openPlatformApp = newPlatformApp
)

// platformWaitlist owns the lazily-recoverable platform Base app serving
// /v1/waitlist/*. If storage (for example S3 bucket creation) is unreachable at
// boot, Cloud still starts cleanly: requests answer 503 with Retry-After while
// background and request-triggered retries recover the app once storage returns,
// without restarting Cloud.
type platformWaitlist struct {
	ctx context.Context
	dir string
	log luxlog.Logger

	// serveMu guards the live handler/app against Shutdown teardown.
	// Lock order invariant: always acquire serveMu before mu.
	serveMu sync.RWMutex

	mu        sync.Mutex
	app       *baseapp.Base
	handler   zip.Handler
	opening   *opening
	lastErr   error
	lastTry   time.Time
	closed    bool
	recovered chan struct{}
	retryDone chan struct{}
}

func newPlatformWaitlist(ctx context.Context, dir string, log luxlog.Logger) *platformWaitlist {
	return &platformWaitlist{
		ctx:       ctx,
		dir:       dir,
		log:       log,
		recovered: make(chan struct{}),
	}
}

// serve dispatches one /v1/waitlist* request. When the platform app is ready it
// relays verbatim; while degraded it attempts a single-flighted, cooldown-gated
// lazy open and answers 503 with Retry-After until storage recovers.
func (pw *platformWaitlist) serve(c *zip.Ctx) error {
	pw.serveMu.RLock()
	pw.mu.Lock()
	h := pw.handler
	closed := pw.closed
	pw.mu.Unlock()
	if h != nil && !closed {
		defer pw.serveMu.RUnlock()
		return h(c)
	}
	pw.serveMu.RUnlock()
	if closed {
		c.SetHeader("Retry-After", "5")
		return zip.Errorf(http.StatusServiceUnavailable, "waitlist unavailable")
	}

	reqCtx := c.Context()
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	tryCtx, cancel := context.WithTimeout(reqCtx, platformBootTimeout)
	stopCancel := context.AfterFunc(pw.ctx, cancel)
	err := pw.ensure(tryCtx, false)
	stopCancel()
	cancel()

	if err == nil {
		pw.serveMu.RLock()
		pw.mu.Lock()
		h = pw.handler
		closed = pw.closed
		pw.mu.Unlock()
		if h != nil && !closed {
			defer pw.serveMu.RUnlock()
			return h(c)
		}
		pw.serveMu.RUnlock()
	}

	c.SetHeader("Retry-After", "5")
	return zip.Errorf(http.StatusServiceUnavailable, "waitlist unavailable")
}

// ensure initializes the platform waitlist app if not yet open. Concurrent
// callers single-flight on pw.opening. When force is false (request-triggered
// retry), attempts within platformRequestRetryCooldown of the previous failure
// return the cached error immediately.
func (pw *platformWaitlist) ensure(ctx context.Context, force bool) error {
	for {
		pw.mu.Lock()
		if pw.closed {
			pw.mu.Unlock()
			return errors.New("base: platform waitlist closed")
		}
		if pw.handler != nil {
			pw.mu.Unlock()
			return nil
		}
		if w := pw.opening; w != nil {
			pw.mu.Unlock()
			select {
			case <-w.done:
				if w.err != nil {
					return w.err
				}
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !force && pw.lastErr != nil && time.Since(pw.lastTry) < platformRequestRetryCooldown {
			err := pw.lastErr
			pw.mu.Unlock()
			return err
		}
		o := &opening{done: make(chan struct{})}
		pw.opening = o
		pw.mu.Unlock()

		bapp, h, err := openPlatformApp(ctx, pw.log, pw.dir)

		pw.mu.Lock()
		pw.opening = nil
		if pw.closed {
			o.err = errors.New("base: platform waitlist closed")
			close(o.done)
			pw.mu.Unlock()
			if bapp != nil {
				_ = bapp.ResetBootstrapState()
			}
			return o.err
		}
		pw.lastTry = time.Now()
		if err != nil {
			pw.lastErr = err
			o.err = err
			close(o.done)
			pw.mu.Unlock()
			readiness.Degraded(waitlistReadinessKey, err)
			return err
		}
		hadErr := pw.lastErr != nil
		pw.app = bapp
		pw.handler = h
		pw.lastErr = nil
		close(pw.recovered)
		o.err = nil
		close(o.done)
		pw.mu.Unlock()

		readiness.Clear(waitlistReadinessKey)
		if hadErr {
			pw.log.Info("base: platform waitlist app recovered; /v1/waitlist/* ready")
		}
		return nil
	}
}

// startRetry launches a single bounded background recovery loop that exits as
// soon as the platform app opens (via background or request-triggered retry) or
// ctx is cancelled.
func (pw *platformWaitlist) startRetry(ctx context.Context) {
	done := make(chan struct{})
	pw.mu.Lock()
	if pw.closed || pw.handler != nil || pw.retryDone != nil {
		pw.mu.Unlock()
		return
	}
	pw.retryDone = done
	pw.mu.Unlock()

	go func() {
		defer close(done)
		delay := platformRetryInitial
		if delay <= 0 {
			delay = time.Second
		}
		maxDelay := platformRetryMax
		if maxDelay < delay {
			maxDelay = delay
		}
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-pw.recovered:
				timer.Stop()
				return
			case <-timer.C:
			}
			tryCtx, cancel := context.WithTimeout(ctx, platformBootTimeout)
			err := pw.ensure(tryCtx, true)
			cancel()
			if err == nil || ctx.Err() != nil {
				return
			}
			next := min(delay*2, maxDelay)
			pw.log.Warn("base: platform waitlist retry failed; will retry", "retry_in", next, "err", err)
			delay = next
		}
	}()
}

// degraded reports whether the platform waitlist app failed to open and is not
// yet serving.
func (pw *platformWaitlist) degraded() bool {
	if pw == nil {
		return false
	}
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return pw.lastErr != nil && pw.handler == nil
}

// close stops recovery, waits for any in-flight open and active requests, and
// tears down the underlying Base app. Idempotent.
func (pw *platformWaitlist) close() error {
	if pw == nil {
		return nil
	}
	pw.mu.Lock()
	if pw.closed {
		pw.mu.Unlock()
		return nil
	}
	pw.closed = true
	inflight := pw.opening
	retryDone := pw.retryDone
	pw.mu.Unlock()

	if retryDone != nil {
		<-retryDone
	}
	if inflight != nil {
		<-inflight.done
	}

	pw.serveMu.Lock()
	pw.mu.Lock()
	app := pw.app
	pw.app = nil
	pw.handler = nil
	pw.mu.Unlock()
	pw.serveMu.Unlock()

	readiness.Clear(waitlistReadinessKey)
	if app != nil {
		return app.ResetBootstrapState()
	}
	return nil
}
