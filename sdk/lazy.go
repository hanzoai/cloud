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

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/readiness"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

var (
	lazySlotsMu sync.RWMutex
	lazySlots   = map[string]*lazySlot{}
)

func init() {
	plane.SetLazyWake(WakeLazy)
}

// lazySlot defers an embedded Tier B plugin's spec.Use + def.Build() + plane op
// hot-include until the first HTTP request matching one of its declared prefixes
// or the first internal plane wake (HostStart / plane.Call).
//
// While cold, /v1/<name>/health answers 200 {"service": name, "status": "ok"}
// without waking the plugin (unless spec.OwnsHealth is true, in which case the
// health probe wakes and delegates to the subsystem's own fail-closed handler).
type lazySlot struct {
	root     *zip.App // the app serving this slot, whose rule it runs under
	spec     Plugin
	deps     Deps
	prefixes []string
	logger   luxlog.Logger

	live     atomic.Pointer[zip.App]
	wakeOnce sync.Once
	wakeErr  error

	mu       sync.Mutex
	closed   bool
	shutdown ShutdownFunc
}

func installLazySlot(app *zip.App, spec Plugin, deps Deps, prefixes []string, logger luxlog.Logger) *lazySlot {
	if logger == nil {
		logger = luxlog.Default()
	}
	slot := &lazySlot{
		root:     app,
		spec:     spec,
		deps:     deps,
		prefixes: append([]string(nil), prefixes...),
		logger:   logger,
	}

	lazySlotsMu.Lock()
	lazySlots[spec.Name] = slot
	lazySlotsMu.Unlock()

	// Lightweight liveness route (manifest.Health) returning 200 ok without
	// waking when the subsystem does not own a custom fail-closed health probe
	// and the host has not already registered the path.
	healthPath := manifest.Health(spec.Name)
	if !spec.OwnsHealth && !app.Declares(http.MethodGet, healthPath) {
		app.Raw(http.MethodGet, healthPath, slot.serveHealth)
	}

	// Lightweight prefix/wildcard routes that single-flight wake on first hit
	// and atomically dispatch to the live *zip.App thereafter.
	for _, p := range prefixes {
		clean := strings.TrimRight(p, "/")
		if clean == "" {
			continue
		}
		app.Raw(zip.MethodAll, clean, slot.serve)
		app.Raw(zip.MethodAll, clean+"/*", slot.serve)
	}

	app.OnShutdown(func(sdCtx context.Context) error {
		lazySlotsMu.Lock()
		if lazySlots[spec.Name] == slot {
			delete(lazySlots, spec.Name)
		}
		lazySlotsMu.Unlock()

		readiness.Clear(spec.Name)

		slot.mu.Lock()
		slot.closed = true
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

	return slot
}

// carried names the request value holding the context the outer app established.
// A request value is the server's alone: no client can state one.
type carried struct{}

// redispatch serves c's request with live, an app of its own. A second app resets
// the request's context, which holds who the outer boundary said is calling, so
// the context is handed over for carry and put back for the middleware still to
// unwind.
func redispatch(live *zip.App, c *zip.Ctx) {
	rc, ctx := c.Fiber().RequestCtx(), c.Context()
	rc.SetUserValue(carried{}, ctx)
	defer func() {
		rc.RemoveUserValue(carried{})
		c.SetContext(ctx)
	}()
	live.Fiber().Handler()(rc)
}

// carrier is def as redispatch serves it: behind carry, composed. An app with no
// routes is served as it is, since middleware over nothing is no program.
func carrier(def *zip.App) (*zip.App, error) {
	if len(def.Declaration().Routes) == 0 {
		return def, def.Build()
	}
	app := zip.New(zip.Config{
		AppName:               def.Declaration().Name,
		Logger:                luxlog.Default(),
		DisableStartupMessage: true,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})
	app.Use(zip.H(carry))
	app.Use(def)
	return app, app.Build()
}

// carry is the first middleware of an app served by redispatch: it takes up the
// outer app's context as it stands. Identity is not read again from the request.
// Only [Request] and the status a typed op writes move to this app's own Ctx,
// whose route and parameters are the ones being served.
func carry(c *zip.Ctx) error {
	ctx, ok := c.Fiber().RequestCtx().UserValue(carried{}).(context.Context)
	if !ok {
		return c.Continue()
	}
	var b *bound
	if outer, ok := ctx.Value(boundKey{}).(*bound); ok && outer != nil {
		b = &bound{req: c}
		ctx = context.WithValue(ctx, boundKey{}, b)
	}
	c.SetContext(ctx)
	err := c.Continue()
	if err == nil && b != nil && b.status != 0 {
		c.Status(b.status)
	}
	return err
}

func (s *lazySlot) serveHealth(c *zip.Ctx) error {
	if live := s.live.Load(); live != nil {
		if live.Declares(http.MethodGet, manifest.Health(s.spec.Name)) {
			redispatch(live, c)
			return nil
		}
	}
	return c.JSON(http.StatusOK, map[string]string{
		"service": s.spec.Name,
		"status":  "ok",
	})
}

func (s *lazySlot) serve(c *zip.Ctx) error {
	live, err := s.wake(c.Context())
	if err != nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]any{
			"error":     fmt.Sprintf("%s unavailable: %s", s.spec.Name, readiness.SanitizeError(err)),
			"subsystem": s.spec.Name,
			"status":    "degraded",
		})
	}
	redispatch(live, c)
	return nil
}

func (s *lazySlot) wake(_ context.Context) (*zip.App, error) {
	if live := s.live.Load(); live != nil {
		return live, nil
	}
	s.wakeOnce.Do(func() {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			s.wakeErr = fmt.Errorf("lazy subsystem %s shutting down", s.spec.Name)
			return
		}

		t0 := time.Now()
		def, err := s.mountOnce()
		if err != nil {
			s.wakeErr = err
			readiness.Degraded(s.spec.Name, err)
			s.logger.Warn("lazy subsystem wake failed",
				"name", s.spec.Name, "err", readiness.SanitizeError(err))
			return
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			cleanupMountApp(def)
			s.wakeErr = fmt.Errorf("lazy subsystem %s shutting down", s.spec.Name)
			return
		}
		if s.spec.Shutdown != nil {
			s.shutdown = s.spec.Shutdown
		}
		s.live.Store(def)
		s.mu.Unlock()

		readiness.Clear(s.spec.Name)
		s.logger.Info("lazy subsystem woken",
			"name", s.spec.Name, "took_ms", time.Since(t0).Milliseconds())
	})
	if live := s.live.Load(); live != nil {
		return live, nil
	}
	if s.wakeErr != nil {
		return nil, s.wakeErr
	}
	return nil, fmt.Errorf("lazy subsystem %s unavailable", s.spec.Name)
}

func (s *lazySlot) mountOnce() (*zip.App, error) {
	planeMountEnter()
	defer planeMountLeave()

	def := zip.New(zip.Config{
		AppName:               s.spec.Name,
		Logger:                luxlog.Default(),
		DisableStartupMessage: true,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})

	govern(s.root, def)
	var (
		live *zip.App
		err  error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("lazy mount %s panicked: %v", s.spec.Name, r)
			}
		}()
		if uerr := s.spec.Use(def, s.deps); uerr != nil {
			err = uerr
			return
		}
		if herr := held(def, s.prefixes); herr != nil {
			err = herr
			return
		}
		var berr error
		if live, berr = carrier(def); berr != nil {
			err = fmt.Errorf("build lazy app %s: %w", s.spec.Name, berr)
			return
		}
	}()
	if err != nil {
		cleanupMountApp(def)
		return nil, err
	}
	return live, nil
}

// WakeLazy triggers single-flight initialization for a lazy-embedded subsystem
// by name. It is a fast no-op returning nil when name is not registered as a
// lazySlot or is already awake.
func WakeLazy(ctx context.Context, name string) error {
	_, err := WakeLazyApp(ctx, name)
	return err
}

// WakeLazyApp wakes a lazy-embedded subsystem by name and returns its live
// *zip.App. Returns (nil, nil) when name is not registered as a lazySlot.
func WakeLazyApp(ctx context.Context, name string) (*zip.App, error) {
	lazySlotsMu.RLock()
	slot := lazySlots[name]
	lazySlotsMu.RUnlock()
	if slot == nil {
		return nil, nil
	}
	return slot.wake(ctx)
}

// IsLazy reports whether name is currently registered as a lazySlot (whether
// still cold or already awake).
func IsLazy(name string) bool {
	lazySlotsMu.RLock()
	_, ok := lazySlots[name]
	lazySlotsMu.RUnlock()
	return ok
}
