// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	luxlog "lux.network/log"
	"zap-proto.io/zip"
	"zap-proto.io/zip/middleware"

	"hanzo.ai/cloud/client/commerce/transport"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/markdown"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/edge"
	"hanzo.ai/cloud/sdk/network"
	"hanzo.ai/cloud/sdk/role"
)

// EmbeddedOptions configures in-process native plugin mounting inside the
// single Cloud host binary (cmd/cloud/host).
type EmbeddedOptions struct {
	// Coord is the host root's already-started deployment coordinator. Reused
	// directly so embedded subsystems never spin up a duplicate coordinator.
	Coord *coord.Coord
	// Logger overrides the default logger when non-nil.
	Logger luxlog.Logger
	// Hold is the public address to hold, unready, while the audit store cannot be
	// reached or written. Empty fails the mount at once.
	Hold string
}

// EmbeddedBootStats records per-phase timings for MountEmbedded so the host
// can emit one structured boot breakdown as soon as :8000 accepts connections.
type EmbeddedBootStats struct {
	Deps         time.Duration
	Audit        time.Duration
	UseAll       time.Duration
	Lazy         int
	Waves        int
	Slowest      string
	SlowestMount time.Duration
	MCP          time.Duration
	Planes       time.Duration
	Total        time.Duration
}

// EmbeddedHandle owns the mounted in-process plugin subtree, its edge MCP/GraphQL
// target, its plane socket listeners, and its idempotent shutdown teardown.
type EmbeddedHandle struct {
	// Routes is the zip.App subtree (MCP disabled so it composes cleanly onto
	// the host router via hostApp.Use(handle.Routes) without claiming /mcp).
	Routes *zip.App
	// Edge wraps Routes with zip MCP enabled so external /v1/mcp and /v1/graphql
	// hops dispatch directly in memory through the full edge security chain.
	Edge *zip.App
	// Names lists the mounted in-process subsystem names in mount order.
	Names []string
	// Deps is the shared process-wide dependency bundle built once for all
	// co-resident embedded subsystems.
	Deps cloud.Deps
	// Stats holds the measured phase timings of MountEmbedded.
	Stats EmbeddedBootStats

	ensureEdgeFn func() error
	stopOnce     sync.Once
	stopFn       func(context.Context) error
}

// EnsureEdge materializes the deferred edge MCP/GraphQL app exactly once.
// Safe to call concurrently from post-bind warmup and first-request dispatch.
func (h *EmbeddedHandle) EnsureEdge() error {
	if h == nil || h.ensureEdgeFn == nil {
		return nil
	}
	return h.ensureEdgeFn()
}

// Shutdown drains and tears down embedded plane sockets, edge registrations,
// telemetry, audit, and subsystem shutdown hooks exactly once.
func (h *EmbeddedHandle) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	var err error
	h.stopOnce.Do(func() {
		if h.stopFn != nil {
			err = h.stopFn(ctx)
		}
	})
	return err
}

// MountEmbedded initializes a set of native cloud.Plugins ONCE in-process
// inside the Cloud host binary with the canonical security, identity, audit,
// rate-limit, billing, and spend-gate middleware chain.
//
// Each mounted subsystem:
//   - runs in-process inside the single /cloud binary (zero child OS processes),
//   - is initialized once, organization-agnostically, serving all organizations
//     with organization-aware authorization and tenant-scoped storage,
//   - exposes its internal plane ops on its canonical unix socket AND in-memory
//     via zip.Serving(name) -> zip.Here for direct typed Go calls, and
//   - exposes its edge routes/MCP/GraphQL in-memory via client.RegisterEdge(name).
func MountEmbedded(plugins []cloud.Plugin, opts EmbeddedOptions) (*EmbeddedHandle, error) {
	bootStart := time.Now()
	if len(plugins) == 0 {
		return nil, nil
	}

	seen := make(map[string]bool, len(plugins))
	names := make([]string, 0, len(plugins))
	for _, p := range plugins {
		if p.Name == "" {
			return nil, errors.New("embedded plugin has empty name")
		}
		if seen[p.Name] {
			return nil, fmt.Errorf("embedded plugin %q declared more than once", p.Name)
		}
		seen[p.Name] = true
		names = append(names, p.Name)
	}

	cloud.BootMaster(cloud.DataDir())

	cfg := cloud.LoadConfig()
	for _, p := range plugins {
		if p.Shared {
			cloud.SetPlaneMode(0o666)
		}
	}
	cfg.Enable = append([]string(nil), names...)
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("embedded config: %w", err)
	}
	if err := network.SandboxMoney(network.NetworkOf(), os.Environ()); err != nil {
		return nil, fmt.Errorf("embedded sandbox money: %w", err)
	}
	resolvedRole, err := role.FromEnv()
	if err != nil {
		return nil, fmt.Errorf("embedded ha role: %w", err)
	}
	cfg.Role = resolvedRole

	depsStart := time.Now()
	deps, err := buildDepsWithCoordErr(cfg, opts.Coord)
	if err != nil {
		return nil, fmt.Errorf("embedded deps: %w", err)
	}
	depsDur := time.Since(depsStart)
	logger := opts.Logger
	if logger == nil {
		logger = luxlog.Default()
	}

	shardRtr := newShardRouter(cfg, logger, deps.LiveMembers)
	telemetryShutdown := InstallTelemetry(context.Background(), logger, "hanzo-cloud")

	source, err := cloud.Offer(plugins)
	if err != nil {
		return nil, err
	}

	readBuf := cfg.ReadBufferSize
	if readBuf <= 0 {
		readBuf = edge.ReadBufferSize()
	}
	name := procName(plugins)
	routesApp := zip.New(zip.Config{
		AppName:        name,
		Logger:         logger,
		ReadBufferSize: readBuf,
		BodyLimit:      cfg.BodyLimit,
		MCP:            zip.MCPConfig{Disabled: true},
		OpenAPI:        zip.OpenAPIConfig{Disabled: true},
		ErrorHandler:   cloud.ErrorHandler,
		ServerHeader:   cfg.Brand,
	})

	routesApp.Use(middleware.Recover())
	routesApp.Use(middleware.RequestID())
	ReportFaultsAs(cfg.Brand, name)
	routesApp.Use(middleware.ProductionHeaders(middleware.ProductionHeadersConfig{
		Brand:   func(host string) string { b, _ := brand.ForHostOK(host); return b },
		Neutral: cfg.Brand,
		Version: cfg.Version,
		HSTS:    true,
	}))
	routesApp.Use(markdown.Negotiation(cfg.MarkdownDefaultPrefixes))
	routesApp.Use(cloud.TracingMiddleware())
	routesApp.Use(manifest.ProviderWebhookMiddleware())
	routesApp.Use(zip.H(manifest.Retire))

	boundary := cloud.BoundaryOf(cfg)
	policy := EdgePolicy(cfg)
	routesApp.Use(EdgeRateLimit(policy, boundary.Glance))
	routesApp.Use(EdgeCORS(policy, cfg.IdentityHosts))
	routesApp.Use(EdgeOrigin())
	routesApp.Use(EdgeCache(policy))
	cloud.IdentifyWith(routesApp, boundary)

	rule := cloud.Rule(deps.Metering, deps.Commerce)
	cloud.Govern(routesApp, rule)

	routesApp.Use(cloud.AccountFromPrincipal())
	if shardRtr != nil {
		routesApp.Use(shardRtr.Middleware())
	}

	auditStart := time.Now()
	holdsAudit := holdsTrail(plugins)
	auditRec, err := Recorder(cfg, logger, name, holdsAudit)
	if err != nil && opts.Hold != "" && holdsAudit && unwritableStore(err) {
		auditRec, err = holdForTrail(opts.Hold, logger, err, func() (*audit.Recorder, error) {
			return Recorder(cfg, logger, name, holdsAudit)
		})
	}
	if err != nil {
		return nil, fmt.Errorf("embedded audit: %w", err)
	}
	auditDur := time.Since(auditStart)
	if holdsAudit && !hasAdminPlugin(plugins) && auditRec != nil {
		exposeAuditPlane(cloud.Plane(), auditRec)
	}
	deps.Audit = auditRec
	cloud.Witness(routesApp, auditRec)

	for _, p := range plugins {
		routesApp.Use(cloud.Stage(p.Name))
	}
	routesApp.Use(ScopeRateLimit(deps.Metering, policy))
	routesApp.Use(AbuseGate(deps, policy, Traffic()))
	routesApp.Use(BillingGate(deps.Metering, cloud.DefaultPrice))
	routesApp.Use(SpendGate(deps.Commerce))
	routesApp.Use(cloud.DenyEnvelope())

	for _, p := range plugins {
		if p.OwnsHealth {
			continue
		}
		pname := p.Name
		routesApp.Raw(http.MethodGet, manifest.Health(pname), func(c *zip.Ctx) error {
			return c.JSON(200, map[string]string{"service": pname, "status": "ok"})
		})
	}

	useAllStats, err := cloud.UseAllWithStats(routesApp, plugins, cfg, deps)
	if err != nil {
		if auditRec != nil {
			_ = auditRec.Close()
		}
		return nil, fmt.Errorf("embedded mount: %w", err)
	}
	// Re-point the lazy commerce S2S transport onto the composed routesApp so
	// in-process calls see both /v1/commerce/* and sibling /v1/billing/* routes
	// without having triggered an eager app.Fiber() build mid-UseAll.
	if transport.Available() {
		transport.SetZipApp(routesApp)
	}

	// Build a lightweight edge MCP/GraphQL wrapper referencing routesApp so
	// external /v1/mcp and /v1/graphql hops execute directly in-process through
	// the full edge middleware stack without colliding with hostApp's /mcp route.
	//
	// Include routesApp FIRST so GraphQL/route requests run routesApp's middleware
	// stack once (zero duplication); register edgeApp's security chain AFTER
	// routesApp so it wraps edgeApp's own /mcp control route (installed last by
	// zip during Build/prepare).
	//
	// Defer edgeApp.Build() (which reflects & marshals all typed-op MCP tool
	// schemas) behind a single-flight sync.Once triggered lazily on first
	// /v1/mcp or /v1/graphql request OR immediately after :8000 binds in
	// bootWithRuntime, so the public listener never waits on schema reflection.
	mcpStart := time.Now()
	edgeApp := zip.New(zip.Config{
		AppName:        name,
		Logger:         logger,
		ReadBufferSize: readBuf,
		BodyLimit:      cfg.BodyLimit,
		MCP:            zip.MCPConfig{Source: cloud.CallerTools(source)},
		OpenAPI:        zip.OpenAPIConfig{Disabled: true},
		ErrorHandler:   cloud.ErrorHandler,
		ServerHeader:   cfg.Brand,
	})
	edgeApp.Authorize(rule)
	edgeApp.Use(cloud.RetryUnavailable())
	edgeApp.Use(routesApp)
	edgeApp.Use(middleware.Recover())
	edgeApp.Use(middleware.RequestID())
	cloud.IdentifyWith(edgeApp, boundary)
	edgeApp.Use(cloud.AccountFromPrincipal())
	cloud.Witness(edgeApp, auditRec)
	edgeApp.Use(ScopeRateLimit(deps.Metering, policy))
	edgeApp.Use(AbuseGate(deps, policy, Traffic()))
	edgeApp.Use(BillingGate(deps.Metering, cloud.DefaultPrice))
	edgeApp.Use(SpendGate(deps.Commerce))
	edgeApp.Use(cloud.DenyEnvelope())

	var (
		edgeOnce sync.Once
		edgeErr  error
	)
	ensureEdge := func() error {
		edgeOnce.Do(func() {
			t0 := time.Now()
			edgeErr = edgeApp.Build()
			if edgeErr != nil {
				logger.Error("embedded edge build failed", "err", edgeErr)
			} else {
				logger.Info("embedded edge ready", "took_ms", time.Since(t0).Milliseconds())
			}
		})
		return edgeErr
	}

	cloud.UseMCPWith(edgeApp, ensureEdge)

	var unregEdges []func()
	for _, p := range plugins {
		if cloud.IsLazy(p.Name) {
			pname := p.Name
			var (
				subOnce sync.Once
				subApp  *zip.App
				subErr  error
			)
			unregEdges = append(unregEdges, client.RegisterEdgeDynamic(pname, edgeApp, func() (*zip.App, error) {
				subOnce.Do(func() {
					live, werr := cloud.WakeLazyApp(context.Background(), pname)
					if werr != nil {
						subErr = werr
						return
					}
					if live == nil {
						if eerr := ensureEdge(); eerr != nil {
							subErr = eerr
							return
						}
						subApp = edgeApp
						return
					}
					ea := zip.New(zip.Config{
						AppName:        pname,
						Logger:         logger,
						ReadBufferSize: readBuf,
						BodyLimit:      cfg.BodyLimit,
						MCP:            zip.MCPConfig{},
						OpenAPI:        zip.OpenAPIConfig{Disabled: true},
						ErrorHandler:   cloud.ErrorHandler,
						ServerHeader:   cfg.Brand,
					})
					ea.Authorize(rule)
					ea.Use(cloud.RetryUnavailable())
					ea.Use(middleware.Recover())
					ea.Use(middleware.RequestID())
					cloud.IdentifyWith(ea, boundary)
					ea.Use(cloud.AccountFromPrincipal())
					cloud.Witness(ea, auditRec)
					ea.Use(cloud.Stage(pname))
					ea.Use(ScopeRateLimit(deps.Metering, policy))
					ea.Use(AbuseGate(deps, policy, Traffic()))
					ea.Use(BillingGate(deps.Metering, cloud.DefaultPrice))
					ea.Use(SpendGate(deps.Commerce))
					ea.Use(cloud.DenyEnvelope())
					ea.Use(live)
					if berr := ea.Build(); berr != nil {
						subErr = berr
						return
					}
					subApp = ea
				})
				return subApp, subErr
			}))
			continue
		}
		unregEdges = append(unregEdges, client.RegisterEdgeLazy(p.Name, edgeApp, ensureEdge))
	}
	mcpDur := time.Since(mcpStart)

	planesStart := time.Now()
	var planeStop func() error
	if stop, err := cloud.ServePlanes(names, logger); err != nil {
		logger.Warn("embedded plane: sockets not served", "apps", names, "err", err)
	} else {
		planeStop = stop
	}
	planesDur := time.Since(planesStart)

	embCtx, embCancel := context.WithCancel(context.Background())
	durableApp, hasDurable := embeddedDurableApp(seen)
	if hasDurable {
		go cloud.InstallDurableIngest(embCtx, deps, durableApp)
	}

	stats := EmbeddedBootStats{
		Deps:         depsDur,
		Audit:        auditDur,
		UseAll:       useAllStats.Duration,
		Lazy:         useAllStats.Lazy,
		Waves:        useAllStats.Waves,
		Slowest:      useAllStats.Slowest,
		SlowestMount: useAllStats.SlowestDuration,
		MCP:          mcpDur,
		Planes:       planesDur,
		Total:        time.Since(bootStart),
	}
	logger.Info("embedded boot phases",
		"plugins", len(plugins),
		"lazy", stats.Lazy,
		"deps_ms", stats.Deps.Milliseconds(),
		"audit_ms", stats.Audit.Milliseconds(),
		"useall_ms", stats.UseAll.Milliseconds(),
		"waves", stats.Waves,
		"slowest", stats.Slowest,
		"slowest_ms", stats.SlowestMount.Milliseconds(),
		"mcp_ms", stats.MCP.Milliseconds(),
		"planes_ms", stats.Planes.Milliseconds(),
		"total_ms", stats.Total.Milliseconds(),
	)

	handle := &EmbeddedHandle{
		Routes:       routesApp,
		Edge:         edgeApp,
		Names:        names,
		Deps:         deps,
		Stats:        stats,
		ensureEdgeFn: ensureEdge,
	}
	handle.stopFn = func(ctx context.Context) error {
		embCancel()
		var errs []error
		for _, unreg := range unregEdges {
			unreg()
		}
		if planeStop != nil {
			if err := planeStop(); err != nil {
				errs = append(errs, err)
			}
		}
		cloud.ResetPlane()
		telemetryShutdown(ctx)
		if auditRec != nil {
			if err := auditRec.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		closeEdgePolicies()
		if err := routesApp.ShutdownWithContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errs = append(errs, err)
		}
		if err := cloud.CloseStores(); err != nil {
			errs = append(errs, err)
		}
		if hasDurable {
			cloud.StopDurable(ctx)
		}
		return errors.Join(errs...)
	}
	return handle, nil
}

// embeddedDurableApps lists embedded subsystems that depend on the shared
// in-process tasks engine, in resolution priority order. "flow" MUST win
// over "cloud" because manifest.SQLStores maps "tasks-flow" (and legacy "tasks-workflow")
// to the shared PostgreSQL tasks schema (never "tasks-cloud").
var embeddedDurableApps = []string{
	"flow",
	"auto",
	"ai",
	"marketing",
	"git",
	"sandbox",
	"agent",
	"coding",
	"knowledge",
}

func embeddedDurableApp(seen map[string]bool) (string, bool) {
	for _, name := range embeddedDurableApps {
		if seen[name] {
			return name, true
		}
	}
	return "", false
}
