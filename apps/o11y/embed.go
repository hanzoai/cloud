// Copyright 2025 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/felixge/httpsnoop"
	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk/env"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/o11y/pkg/community"
	o11yrt "hanzo.ai/o11y/pkg/o11y"
	o11yapp "hanzo.ai/o11y/pkg/query-service/app"
	"hanzo.ai/o11y/pkg/telemetrystore/datastoretelemetrystore"
)

func init() {
	datastoretelemetrystore.RegisterZTDialer(cloudzt.DialContext)
}

// embeddedDSN is the enable signal AND the datastore (Hanzo Datastore) target for
// the in-process runtime. It reads the SAME operator knob the standalone o11y pod
// sets — the flat, canonical O11Y_DATASTORE_DSN (which o11y config maps onto
// telemetrystore.datastore.dsn and gives precedence) — falling back to the
// structured O11Y_TELEMETRYSTORE_DATASTORE_DSN. Set (prod CR) ⇒ construct the
// runtime in-process; empty (local dev / tests, no datastore) ⇒ buildEmbeddedHandler
// no-ops and /v1/o11y/* uses the reverse-proxy fallback. ONE knob, no separate flag.
func embeddedDSN() string {
	return cmp.Or(env.Or("O11Y_DATASTORE_DSN", ""), env.Or("O11Y_TELEMETRYSTORE_DATASTORE_DSN", ""))
}

// embeddedRuntime is the ONE in-process o11y runtime, held for the life of the
// process. It is the SAME runtime the standalone o11y cmd/community builds —
// telemetry stores (datastore/datastore), sqlstore, querier, rule manager,
// dashboards, alerts — served through cloud's HTTP stack instead of a second
// Deployment.
var (
	embeddedRuntime     *o11yrt.O11y
	embeddedRuntimeStop context.CancelFunc
)

func stopEmbeddedRuntime() {
	if embeddedRuntimeStop != nil {
		embeddedRuntimeStop()
		embeddedRuntimeStop = nil
	}
}

var errRuntimeConfig = errors.New("o11y configuration invalid")

// The public health response must never contain a raw DSN, path or SQL error.
func startupCause(err error) error {
	var sqlErr interface{ SQLState() string }
	switch {
	case errors.Is(err, errControlStore):
		return errControlStore
	case errors.Is(err, errRuntimeConfig):
		return errRuntimeConfig
	case errors.Is(err, datastoretelemetrystore.ErrPurePQRequired):
		return errors.New("o11y datastore TLS unavailable")
	case errors.As(err, &sqlErr):
		return errors.New("o11y SQL initialization failed")
	case errors.Is(err, os.ErrNotExist):
		return errors.New("o11y startup file missing")
	case errors.Is(err, os.ErrPermission):
		return errors.New("o11y startup permission denied")
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("o11y startup timed out")
	default:
		return errors.New("embedded o11y startup failed")
	}
}

func buildEmbeddedHandler(deps cloud.Deps) (http.Handler, error) {
	return buildEmbeddedHandlerCtx(context.Background(), deps)
}

// errEmbeddedServerInit marks a pre-start embedded server construction failure
// (e.g. transient Postgres migration/lock or Datastore dial error during boot).
// No background services or TCP listeners have been started when this error is
// returned, so startRuntime may retry it safely in the background.
var errEmbeddedServerInit = errors.New("embedded o11y server init failed")

// embeddedInitBackoffs bounds the short retry delays used inside
// buildEmbeddedHandlerCtx before surfacing a transient boot error as degraded.
// Overridable in tests.
var embeddedInitBackoffs = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
}

func retryEmbeddedStep(ctx context.Context, step func(context.Context) error) error {
	var err error
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			if err != nil {
				return err
			}
			return ctx.Err()
		}
		err = step(ctx)
		if err == nil || attempt >= len(embeddedInitBackoffs) {
			return err
		}
		delay := embeddedInitBackoffs[attempt]
		if delay <= 0 {
			continue
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

func buildEmbeddedHandlerCtx(parentCtx context.Context, deps cloud.Deps) (http.Handler, error) {
	if embeddedDSN() == "" {
		return nil, nil // disabled — proxy fallback
	}

	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx := parentCtx

	// In CLOUD_STATELESS=true mode, never create /var/lib/cloud/o11y or open a
	// local SQLite / Prometheus active-query tracker file: the control plane
	// must live on hanzo-sql (CLOUD_SQL_DSN) and the disk query tracker stays off.
	var dataDir string
	if !env.Stateless() {
		// o11y's sqlstore (sqlite, control-plane metadata) and Prometheus active-query
		// tracker need a writable dir. Cloud's container is distroless (no /tmp), so pin
		// both under cloud's data root and create it eagerly so o11y.New's migrations
		// don't fail on a missing parent. The standalone pod used an emptyDir at
		// /var/lib/o11y — this is the in-process equivalent, owned by cloud.
		dataDir = filepath.Join(cmp.Or(cloud.DataDir(), "/var/lib/cloud"), "o11y")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return nil, err
		}
	}

	// With hanzo-sql named, the control plane is a schema there and the process keeps no
	// store on its disk; a file from before is carried across first.
	var onServer bool
	if err := retryEmbeddedStep(ctx, func(rctx context.Context) error {
		storeCtx, storeCancel := context.WithTimeout(rctx, 10*time.Second)
		defer storeCancel()
		var openErr error
		onServer, openErr = openControlStore(storeCtx, dataDir)
		return openErr
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", errControlStore, err)
	}
	if !onServer && env.Stateless() {
		return nil, fmt.Errorf("%w: %s=true requires CLOUD_SQL_DSN for the control-plane store", errRuntimeConfig, env.StatelessKey)
	}
	applyEmbedEnvDefaults(dataDir)
	if onServer {
		_ = os.Setenv("O11Y_SQLSTORE_PROVIDER", "postgres")
	}

	cfg, err := embeddedConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRuntimeConfig, err)
	}

	var (
		server  *o11yapp.Server
		runtime *o11yrt.O11y
	)
	if err := retryEmbeddedStep(ctx, func(rctx context.Context) error {
		var buildErr error
		server, runtime, buildErr = buildEmbeddedServer(rctx, cfg)
		return buildErr
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", errEmbeddedServerInit, err)
	}

	embeddedRuntime = runtime

	bgCtx, bgCancel := context.WithCancel(ctx)
	embeddedRuntimeStop = bgCancel
	log := luxlog.Default().New("subsystem", "o11y-alerts")
	return startEmbeddedRuntime(bgCtx, coord.Default(), server.PublicHandler(), runtime.Start, func(lctx context.Context) {
		reconcileEmbeddedAlertWebhooks(lctx, runtime, log)
	}), nil
}

// Each replica needs its own ingest listeners and auth services. Registry.Start
// launches them asynchronously and cannot be called again on a lease handover.
// Rule evaluation is fenced separately in buildEmbeddedServer.
func startEmbeddedRuntime(ctx context.Context, c *coord.Coord, next http.Handler, start, reconcile func(context.Context)) http.Handler {
	start(ctx)

	// One replica repairs shared webhook configuration on acquisition, after
	// channel edits on any replica, or when the bus reports a delivery gap.
	const subject = "o11y.alerts.changed"
	wake := make(chan struct{}, 1)
	changed := func() { coord.Wake(wake) }
	go func() {
		unsubscribe := c.Subscribe(subject, func(string, []byte) { changed() }, changed)
		defer unsubscribe()
		stop := c.Lead(o11yRulerLeaseKey).OnAcquire(wake)
		defer stop()
		c.RunAsLeader(ctx, o11yRulerLeaseKey, wake, 0, reconcile)
	}()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const channels = "/v1/o11y/channels"
		if (r.Method == http.MethodPost && r.URL.Path == channels) ||
			(r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, channels+"/")) {
			if m := httpsnoop.CaptureMetrics(next, w, r); m.Code >= 200 && m.Code < 300 {
				changed()
				if err := c.Publish(subject, nil); err != nil {
					slog.WarnContext(ctx, "o11y: could not announce channel change", "err", err)
				}
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

// embeddedConfig is the runtime's configuration as Cloud runs it: its profile
// listener, when an operator turns it on, is on loopback whatever address it was
// given.
func embeddedConfig(ctx context.Context) (o11yrt.Config, error) {
	cfg, err := community.NewConfig(ctx, slog.Default(), nil)
	if err != nil {
		return cfg, err
	}
	// Platform serves the console. The API must start on a node without
	// standalone web assets, even if it inherits a standalone configuration.
	cfg.Web.Enabled = false
	if host, port, err := net.SplitHostPort(cfg.PProf.Address); err != nil {
		cfg.PProf.Address = "127.0.0.1:6060"
	} else if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		cfg.PProf.Address = net.JoinHostPort("127.0.0.1", port)
	}
	return cfg, nil
}

// applyEmbedEnvDefaults sets the env the embedded runtime needs but the operator
// does not have to know about — all overridable (setenvDefault), all safe for
// cloud's distroless single-process container:
//
//   - the sqlite control-plane store and Prometheus active-query tracker are
//     pinned under cloud's writable data root (the distroless image has no /tmp);
//   - the runtime's own OTel self-metrics Prometheus pull reader is turned OFF.
//     The o11y runtime default binds 0.0.0.0:9090, which collides with cloud's health
//     listener (CLOUD_HEALTH_LISTEN=:9090) and crash-loops the whole process — the
//     one listener the standalone pod never contended for. Cloud owns process-level
//     observability (it exports its own OTel telemetry), so activating the embed can
//     never take cloud down on a :9090 clash. An operator can still re-enable it on
//     a FREE port by setting the vars explicitly.
func applyEmbedEnvDefaults(dataDir string) {
	if dataDir == "" || env.Stateless() {
		// Pure-stateless pods run on readOnlyRootFilesystem without /var/lib/cloud:
		// disable Prometheus's mmap active-query tracker file and skip local SQLite paths.
		setenvDefault("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_ENABLED", "false")
	} else {
		setenvDefault("O11Y_SQLSTORE_SQLITE_PATH", filepath.Join(dataDir, "o11y.db"))
		setenvDefault("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_PATH", dataDir)
	}
	setenvDefault("O11Y_INSTRUMENTATION_METRICS_ENABLED", "false")
	// Cloud has its own profile listener (CLOUD_PPROF_ADDR).
	setenvDefault("O11Y_PPROF_ENABLED", "false")
	// Edge-trusted authorization: the gateway already validated the Hanzo IAM
	// session and injected trusted identity headers, and o11y's sharder gates
	// cross-org — so authorize the org-scoped user locally instead of round-tripping
	// back out to an external IAM Casbin enforcer (iamauthz) that the one-binary
	// carries no credentials for and that adds a synchronous failure mode to every
	// telemetry read. Same enforced policy, tuples kept in-process. See
	// o11y/pkg/authz/localauthz. Operator-overridable like every other embed default.
	setenvDefault("O11Y_AUTHZ_PROVIDER", "local")
}

// setenvDefault sets key=val only if key is currently unset, so an operator-pinned
// value always wins over the derived default.
func setenvDefault(key, val string) {
	if env.Or(key, "") == "" {
		_ = os.Setenv(key, val)
	}
}

// localRuntimeHandler serves o11y health/liveness probes locally when neither
// O11Y_DATASTORE_DSN nor O11Y_UPSTREAM is configured in a non-production run,
// and fails telemetry query endpoints with an explicit message naming the env
// vars required instead of proxying to an unreachable cluster DNS address.
func localRuntimeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/o11y/health", "/v1/o11y/healthz", "/v1/o11y/readyz", "/v1/o11y/livez":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"service":"o11y","status":"ok","mode":"embedded","store":"sqlite"}`))
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"o11y telemetry queries require O11Y_DATASTORE_DSN (in-process) or O11Y_UPSTREAM (remote runtime)","status":503,"title":"Service Unavailable","type":"about:blank"}`))
		}
	})
}
