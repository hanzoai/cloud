package cloud

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/locus"

	luxlog "lux.network/log"

	"zap-proto.io/zip"
)

// UseFunc is a subsystem's mount contract: register your routes on app, using
// deps for everything shared. Every subsystem in the fleet exports exactly this
// signature, so Wire references each one directly and the compiler checks it.
//
// app is the subsystem's grant: a group at each prefix it declared and nothing
// above them, so what it registers and what it gates are the same subtrees. A
// subsystem that must cover every route declares [Plugin.Root].
//
// THIS IS THE CONTRACT'S ONLY ENFORCEMENT, AND IT IS THE COMPILER. There is no
// second entry-point field to launder a divergent shape through, so an app whose
// Mount takes *zip.App, or a differently-aliased Router, cannot be assigned here
// and cannot reach a composition root. A doc comment stating the signature is
// what let five apps diverge from it unnoticed; a type is what checks it.
//
// A subsystem whose routes are registered by a module that spells its own whole
// addresses declares them on a definition and composes it with [Router.Use],
// which refuses any address outside the grant.
type UseFunc func(app Router, deps Deps) error

// ShutdownFunc releases a subsystem's process-lifetime resources (background
// goroutines, open DB handles) on graceful shutdown. It must be idempotent and
// bounded — Serve calls it within the shutdown deadline. ctx carries that
// deadline so a slow teardown is cut off rather than hanging SIGTERM.
type ShutdownFunc func(ctx context.Context) error

// CtxShutdown adapts a subsystem's zero-arg Shutdown() error to ShutdownFunc.
// Several subsystems expose the simpler form (their teardown ignores the
// deadline); this bridges the impedance mismatch in ONE place so the Wire
// entries stay declarative — no inline closures.
//
// It lives beside ShutdownFunc rather than in package apps because a Wire entry
// is copied verbatim into plugin/<app>/main.go by plugin/gen-app-cmds: an apps-local
// helper is unreachable from a standalone main, so that app falls back to the
// fat stub that links EVERY subsystem. Package-qualified here, it is nameable
// from anywhere and the per-app binary stays lean.
func CtxShutdown(f func() error) ShutdownFunc {
	return func(context.Context) error { return f() }
}

// App describes one subsystem to mount. There is NO Order field: the slice
// position in apps.Wire() IS the mount order — the composition root lists
// subsystems in the exact sequence they mount (and, reversed, tear down), so order
// is data read top-to-bottom in one file, not ints scattered across the tree.
type Plugin struct {
	Name     string
	Use      UseFunc
	Shutdown ShutdownFunc // optional; nil means the subsystem has nothing to tear down.

	// Price is what ONE request to this subsystem's surface costs at the edge gate —
	// Free, Metered, or a positive number of cents (see price.go). It is REQUIRED:
	// the zero value is Undeclared, and TestPriceDeclared fails on it, so a new
	// subsystem cannot reach main until someone writes down what it costs. This is
	// the ONE place a surface's price is declared; DefaultPrice reads it and holds no
	// table of its own.
	Price Price

	// Shared opens this process's plane socket to every user on the host. The
	// socket stops being the boundary and the app's ops attest each peer from
	// what the kernel says about it instead; only an app whose every plane op
	// does so may set it, and today that is kms.
	Shared bool

	// OwnsHealth marks a subsystem that serves its OWN GET /v1/<name>/health
	// (a real, fail-closed probe). Serve's generic liveness loop skips these so
	// its always-ok route never shadows the subsystem's real probe.
	OwnsHealth bool

	// Required marks mandatory security/identity subsystems (e.g. iam, kms, authz)
	// that MUST fail closed and abort startup on mount error. Non-required
	// subsystems (Required == false && Root == nil) degrade gracefully on mount
	// error or init timeout, serving 503 on their prefixes and retrying via a
	// circuit-broken background supervisor.
	Required bool

	// Prefixes are the route subtrees this subsystem holds. Empty means the
	// convention it already follows — /v1/<Name>, the same subtree Serve's generic
	// liveness route assumes — so only a subsystem serving somewhere else has to
	// name it. It is the whole of what the subsystem may register and gate: UseAll
	// hands it a group at each of these and nothing above them, which is the same
	// bound the light host applies when it routes a child's declared prefixes.
	Prefixes []string

	// Root mounts on the app instead of a group, for a subsystem whose
	// middleware must cover every route. Set Use or Root, never both.
	Root func(*zip.App, Deps) error

	// Isolated marks a Root plugin whose Root callback only registers routes
	// and scoped middleware onto the *zip.App it receives and does not depend
	// on mutating the shared host *zip.App globally. UseAll runs isolated Root
	// plugins concurrently in parallel waves on isolated *zip.App definitions
	// and commits app.Use(def) in exact slice order.
	Isolated bool

	// Barrier forces UseAll to complete all earlier waves before mounting this
	// plugin and finish mounting this plugin before starting subsequent waves.
	// Non-isolated Root plugins are always implicit wave barriers.
	Barrier bool

	// Lazy defers spec.Use + def.Build() + plane op hot-include behind a
	// single-flight lazySlot until first HTTP request or HostStart/plane wake.
	// Ignored for Required, Root, Barrier, Offer, or pubsub plugins.
	Lazy bool

	// Offer is this subsystem's PER-CALLER contribution to the MCP server: the tools
	// that exist because of who is asking, which the build-time projection cannot
	// hold. Nil — every subsystem but one — leaves the MCP server exactly the typed
	// ops.
	//
	// It is stated HERE, at the composition root, for the reason Price and
	// Prefixes are: what a binary serves is a property of the binary, declared
	// where the binary is assembled, not installed from inside a Mount that runs
	// after the MCP server is configured.
	Offer zip.Source
}

// Offer is the ONE per-caller tool source of a binary. Two subsystems each
// claiming one would be two answers to "what else can this caller call", so the
// second is a composition error and not a merge.
func Offer(plugins []Plugin) (zip.Source, error) {
	var src zip.Source
	var held string
	for _, p := range plugins {
		if p.Offer == nil {
			continue
		}
		if src != nil {
			return nil, fmt.Errorf("%s and %s both declare an Offer — a binary has one per-caller tool source", held, p.Name)
		}
		src, held = p.Offer, p.Name
	}
	return src, nil
}

// UseAll mounts every ENABLED subsystem in specs, in slice order — the order is
// the composition root's (apps.Wire()); UseAll does NOT sort.
//
// app is the concrete *zip.App from Serve. A Root spec receives it. Everyone
// else receives a group at each prefix it declared and nothing above them, so
// what it registers and what it gates are the same subtrees, whatever its slice
// position. A subsystem that asks for a prefix it does not hold fails the mount
// — the binary refuses to boot rather than serve one subsystem's route under
// another's gate. It is the bound the light host already applies from the other
// side, where a child is routed its declared prefixes and nothing else.
//
// Every spec goes through spec.Use, whatever the grant: the Router it receives
// is the only difference, which is what makes [UseFunc] the fleet's ONE mount
// signature and lets the compiler check it at all 123 composition roots.
//
// Teardown is wired HERE, at mount time: right after a subsystem mounts, its
// ShutdownFunc (if any) is registered via app.OnShutdown. zip drains those hooks
// LIFO — AFTER the listeners stop accepting and in-flight requests drain — so
// registration-at-mount yields reverse-mount teardown (a dependency mounted before
// its dependents is torn down after them) with no subsystem torn down while a
// request still uses it. Only ENABLED specs mount, so only they register a hook;
// teardown needs no separate enablement gate.
// slowMountThreshold logs a warning whenever a single subsystem takes longer
// than this duration to mount, making boot regressions immediately visible.
const slowMountThreshold = 250 * time.Millisecond

// isWaveBarrier reports whether spec must run synchronously as a wave boundary:
// non-isolated Root specs mutate the shared host *zip.App directly, Barrier
// specs explicitly request ordering isolation, and pubsub registers the
// in-process NATS server consumed by sibling messaging/KV subsystems.
func isWaveBarrier(spec Plugin) bool {
	return (spec.Root != nil && !spec.Isolated) || spec.Barrier || spec.Name == "pubsub"
}

// UseAllStats summarizes a UseAll composition pass for boot telemetry.
type UseAllStats struct {
	Plugins         int
	Lazy            int
	Waves           int
	Duration        time.Duration
	Slowest         string
	SlowestDuration time.Duration
}

type waveResult struct {
	spec           Plugin
	prefixes       []string
	def            *zip.App
	pending        *mountAttempt
	lazy           bool
	err            error
	compositionErr error
	took           time.Duration
}

// UseAll mounts every ENABLED subsystem in specs, preserving exact slice order
// for route composition and LIFO shutdown hooks while executing independent
// subsystems concurrently in waves.
func UseAll(app *zip.App, specs []Plugin, cfg *Config, deps Deps) error {
	_, err := UseAllWithStats(app, specs, cfg, deps)
	return err
}

// UseAllWithStats mounts every ENABLED subsystem in specs and returns timing
// and wave statistics for startup profiling.
func UseAllWithStats(app *zip.App, specs []Plugin, cfg *Config, deps Deps) (UseAllStats, error) {
	allStart := time.Now()
	logger := luxlog.Default()
	// Declare the composition root BEFORE anything mounts: TracingMiddleware resolves
	// hanzo.subsystem off this, DefaultPrice resolves each surface's declared price off
	// it, and the inventory (including what is switched OFF) is what
	// /v1/admin/subsystems reports. Built once, read lock-free per request.
	Declare(specs, cfg)

	// Filter enabled specs and validate contract upfront in deterministic order.
	enabled := make([]Plugin, 0, len(specs))
	for _, spec := range specs {
		if !cfg.Enabled(spec.Name) {
			logger.Debug("subsystem disabled", "name", spec.Name)
			continue
		}
		if spec.Use == nil && spec.Root == nil {
			return UseAllStats{}, fmt.Errorf("use %s: no Use — a subsystem that registers nothing is not composed, it is absent", spec.Name)
		}
		if spec.Use != nil && spec.Root != nil {
			return UseAllStats{}, fmt.Errorf("use %s: set Use or Root, not both", spec.Name)
		}
		enabled = append(enabled, spec)
	}

	if network, address, ok := locus.Address(); ok && len(enabled) > 0 {
		if err := awaitDatabase(network, address, logger); err != nil {
			return UseAllStats{}, err
		}
	}

	stats := UseAllStats{Plugins: len(enabled)}
	logMount := func(name string, took time.Duration) {
		if took > stats.SlowestDuration {
			stats.Slowest = name
			stats.SlowestDuration = took
		}
		ms := took.Milliseconds()
		if took > slowMountThreshold {
			logger.Warn("composed subsystem (slow mount)", "name", name, "took_ms", ms)
		} else {
			logger.Info("composed subsystem", "name", name, "took_ms", ms)
		}
	}

	workers := max(8, min(32, runtime.GOMAXPROCS(0)*2))

	for i := 0; i < len(enabled); {
		stats.Waves++
		if isWaveBarrier(enabled[i]) {
			spec := enabled[i]
			i++
			start := time.Now()
			switch {
			case spec.Root != nil:
				if err := spec.Root(app, deps); err != nil {
					return stats, fmt.Errorf("mount %s: %w", spec.Name, err)
				}
			case spec.Required:
				def := zip.New(zip.Config{
					AppName:               spec.Name,
					Logger:                luxlog.Default(),
					DisableStartupMessage: true,
					MCP:                   zip.MCPConfig{Disabled: true},
					OpenAPI:               zip.OpenAPIConfig{Disabled: true},
				})
				if err := spec.Use(def, deps); err != nil {
					cleanupMountApp(def)
					return stats, fmt.Errorf("mount %s: %w", spec.Name, err)
				}
				if err := held(def, UsePrefixes(spec.Name, spec.Prefixes)); err != nil {
					cleanupMountApp(def)
					return stats, fmt.Errorf("mount %s: %w", spec.Name, err)
				}
				app.Use(def)
			default:
				prefixes := UsePrefixes(spec.Name, spec.Prefixes)
				def, pending, err, compositionErr := tryMountWithDeadlineAttempt(spec, deps, prefixes, PluginInitTimeout)
				if compositionErr != nil {
					return stats, fmt.Errorf("mount %s: %w", spec.Name, compositionErr)
				}
				if err != nil {
					installDegradedSlotWithPending(app, spec, deps, prefixes, err, pending, logger)
					continue
				}
				app.Use(def)
			}
			if spec.Shutdown != nil {
				app.OnShutdown(spec.Shutdown)
			}
			logMount(spec.Name, time.Since(start))
			continue
		}

		// Collect the contiguous slice of independent non-barrier plugins and
		// build their isolated *zip.App definitions concurrently.
		j := i
		for j < len(enabled) && !isWaveBarrier(enabled[j]) {
			j++
		}
		wave := enabled[i:j]
		i = j

		results := make([]waveResult, len(wave))
		sem := make(chan struct{}, min(workers, len(wave)))
		var wg sync.WaitGroup
		for idx, spec := range wave {
			if spec.Lazy && !spec.Required && spec.Root == nil && spec.Offer == nil {
				results[idx] = waveResult{
					spec:     spec,
					prefixes: UsePrefixes(spec.Name, spec.Prefixes),
					lazy:     true,
				}
				continue
			}
			wg.Add(1)
			go func(idx int, spec Plugin) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				start := time.Now()
				if spec.Root != nil {
					def := zip.New(zip.Config{
						AppName:               spec.Name,
						Logger:                luxlog.Default(),
						DisableStartupMessage: true,
						MCP:                   zip.MCPConfig{Disabled: true},
						OpenAPI:               zip.OpenAPIConfig{Disabled: true},
					})
					if err := spec.Root(def, deps); err != nil {
						cleanupMountApp(def)
						results[idx] = waveResult{spec: spec, err: err, took: time.Since(start)}
						return
					}
					results[idx] = waveResult{spec: spec, def: def, took: time.Since(start)}
					return
				}
				prefixes := UsePrefixes(spec.Name, spec.Prefixes)
				if spec.Required {
					def := zip.New(zip.Config{
						AppName:               spec.Name,
						Logger:                luxlog.Default(),
						DisableStartupMessage: true,
						MCP:                   zip.MCPConfig{Disabled: true},
						OpenAPI:               zip.OpenAPIConfig{Disabled: true},
					})
					if err := spec.Use(def, deps); err != nil {
						cleanupMountApp(def)
						results[idx] = waveResult{spec: spec, prefixes: prefixes, err: err, took: time.Since(start)}
						return
					}
					if err := held(def, prefixes); err != nil {
						cleanupMountApp(def)
						results[idx] = waveResult{spec: spec, prefixes: prefixes, compositionErr: err, took: time.Since(start)}
						return
					}
					results[idx] = waveResult{spec: spec, prefixes: prefixes, def: def, took: time.Since(start)}
					return
				}
				def, pending, err, compErr := tryMountWithDeadlineAttempt(spec, deps, prefixes, PluginInitTimeout)
				results[idx] = waveResult{
					spec:           spec,
					prefixes:       prefixes,
					def:            def,
					pending:        pending,
					err:            err,
					compositionErr: compErr,
					took:           time.Since(start),
				}
			}(idx, spec)
		}
		wg.Wait()

		// Check deterministic first fatal error before mutating app, cleaning up
		// all built definitions and pending attempts in this wave if we abort.
		var fatalErr error
		for _, r := range results {
			if r.compositionErr != nil {
				fatalErr = fmt.Errorf("mount %s: %w", r.spec.Name, r.compositionErr)
				break
			}
			if (r.spec.Required || r.spec.Root != nil) && r.err != nil {
				fatalErr = fmt.Errorf("mount %s: %w", r.spec.Name, r.err)
				break
			}
		}
		if fatalErr != nil {
			for _, r := range results {
				cleanupMountApp(r.def)
				if r.pending != nil {
					r.pending.abandoned.Store(true)
					select {
					case out := <-r.pending.ch:
						cleanupMountApp(out.def)
					default:
					}
				}
			}
			return stats, fatalErr
		}

		// Commit routes and shutdown hooks onto app in exact original slice order.
		for _, r := range results {
			if r.lazy {
				installLazySlot(app, r.spec, deps, r.prefixes, logger)
				stats.Lazy++
				continue
			}
			if r.err != nil {
				installDegradedSlotWithPending(app, r.spec, deps, r.prefixes, r.err, r.pending, logger)
				continue
			}
			app.Use(r.def)
			if r.spec.Shutdown != nil {
				app.OnShutdown(r.spec.Shutdown)
			}
			logMount(r.spec.Name, r.took)
		}
	}
	stats.Duration = time.Since(allStart)
	logger.Info("useall complete",
		"plugins", stats.Plugins,
		"lazy", stats.Lazy,
		"waves", stats.Waves,
		"took_ms", stats.Duration.Milliseconds(),
		"slowest", stats.Slowest,
		"slowest_ms", stats.SlowestDuration.Milliseconds(),
	)
	return stats, nil
}
