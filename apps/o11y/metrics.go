// Copyright 2025 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	datastore "github.com/hanzo-ds/go"
	dsdriver "hanzo.ai/cloud/internal/driver/datastore"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/readiness"
	cloudzt "hanzo.ai/cloud/sdk/zt"

	"hanzo.ai/o11y/pkg/datastoremetrics"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/pubsub/zapstream"
	luxlog "lux.network/log"
	"lux.network/zap"
)

const nativeMetricsProbeName = "o11y-metrics"

// metricsTarget keeps the probed connection and its writer together across store changes.
type metricsTarget struct {
	*datastoremetrics.Writer
	conn datastore.Conn
}

func newMetricsTarget(conn datastore.Conn) *metricsTarget {
	return &metricsTarget{Writer: datastoremetrics.NewWriter(conn), conn: conn}
}

// metricsIngest is the native metrics receiver, and metricsBuffer coalesces the
// batches it delivers. Both are held for the process life because a shutdown has
// to reach them: the listener stops, and what the buffer still holds is written
// rather than dropped.
var (
	metricsMu          sync.Mutex
	metricsIngest      *zapmetricreceiver.Receiver
	metricsBuffer      *metricBuffer
	metricsZapClient   *zapstream.Client
	metricsZapRelay    *zapStreamRelay
	metricsWriter      atomic.Pointer[metricsTarget]
	metricsFallback    *datastoreSink
	metricsReconnectMu sync.Mutex
	metricsLastDial    time.Time
	metricsErr         error
	metricsWatched     bool
)

// metricsDialCooldown rate-limits on-demand fallback datastore dials when both
// embeddedRuntime and embeddedPlaneSink were unavailable at boot (preventing a
// permanent /readyz Catch-22 once Datastore recovers without adding a polling loop).
var metricsDialCooldown = 5 * time.Second

// metricsDialTimeout bounds a single on-demand fallback datastore dial inside
// checkNativeMetricsIngest so /readyz never stalls past its probe budget.
const metricsDialTimeout = 1200 * time.Millisecond

// openMetricsFallbackSink is a test seam wrapping newDatastoreSink.
var openMetricsFallbackSink = newDatastoreSink

func currentEmbeddedTelemetryStore() telemetrystore.TelemetryStore {
	if embeddedRuntime == nil {
		return nil
	}
	return embeddedRuntime.TelemetryStore
}

func planeSinkConn() datastore.Conn {
	if embeddedPlaneSink == nil || embeddedPlaneSink.sink == nil {
		return nil
	}
	return embeddedPlaneSink.sink.conn
}

func resolveMetricsDatastoreConn(store telemetrystore.TelemetryStore) datastore.Conn {
	if store != nil {
		if conn := store.Datastore(); conn != nil {
			return conn
		}
	}
	return planeSinkConn()
}

func nativeMetricsIngestRequired(listen string) bool {
	if req, err := strconv.ParseBool(strings.TrimSpace(env.Or("O11Y_METRICS_ZAP_REQUIRED", ""))); err == nil && req {
		return true
	}
	return strings.TrimSpace(listen) != "" && cloudzt.RequirePQ()
}

// ensureMetricsWriter returns the active metrics writer or lazily attaches one
// from the embedded telemetry store, the plane sink, or a rate-limited direct
// datastore connection using planeSinkDSN(). When recovery succeeds, it clears
// any prior startup-unavailable error so /readyz transitions back to healthy.
func ensureMetricsWriter(ctx context.Context) *metricsTarget {
	if w := metricsWriter.Load(); w != nil {
		return w
	}
	if conn := resolveMetricsDatastoreConn(currentEmbeddedTelemetryStore()); conn != nil {
		return installRecoveredMetricsTarget(conn, nil)
	}
	dsn := planeSinkDSN()
	if dsn == "" {
		return nil
	}
	metricsReconnectMu.Lock()
	defer metricsReconnectMu.Unlock()
	if w := metricsWriter.Load(); w != nil {
		return w
	}
	if conn := resolveMetricsDatastoreConn(currentEmbeddedTelemetryStore()); conn != nil {
		return installRecoveredMetricsTarget(conn, nil)
	}
	if !metricsLastDial.IsZero() && time.Since(metricsLastDial) < metricsDialCooldown {
		return nil
	}
	metricsLastDial = time.Now()
	dialCtx, cancel := context.WithTimeout(ctx, metricsDialTimeout)
	defer cancel()
	sink, err := openMetricsFallbackSink(dialCtx, dsn)
	if err != nil || sink == nil || sink.conn == nil {
		return nil
	}
	return installRecoveredMetricsTarget(sink.conn, sink)
}

func installRecoveredMetricsTarget(conn datastore.Conn, owned *datastoreSink) *metricsTarget {
	metricsMu.Lock()
	if metricsIngest == nil && metricsBuffer == nil {
		metricsMu.Unlock()
		if owned != nil {
			_ = owned.Close()
		}
		return nil
	}
	if existing := metricsWriter.Load(); existing != nil {
		metricsMu.Unlock()
		if owned != nil {
			_ = owned.Close()
		}
		return existing
	}
	target := newMetricsTarget(conn)
	metricsWriter.Store(target)
	if owned != nil {
		if prev := metricsFallback; prev != nil {
			_ = prev.Close()
		}
		metricsFallback = owned
	}
	metricsErr = nil
	readiness.Clear(nativeMetricsProbeName)
	metricsMu.Unlock()
	return target
}

func checkNativeMetricsIngest(ctx context.Context) error {
	metricsMu.Lock()
	err, listening, target := metricsErr, metricsIngest != nil, metricsWriter.Load()
	metricsMu.Unlock()
	if !listening {
		if err != nil {
			return err
		}
		return errors.New("native metrics ZAP receiver is not listening")
	}
	// If boot-time init missed the datastore (e.g. transient datastore refuse
	// or o11y SQL migration lock timeout), recover on probe demand once the
	// datastore is reachable rather than keeping the pod stuck 0/1 forever.
	if target == nil {
		if recovered := ensureMetricsWriter(ctx); recovered != nil {
			target = recovered
			err = nil
		}
	}
	if err != nil {
		return err
	}
	if target == nil {
		return errors.New("native metrics ingest: datastore writer not ready")
	}
	if err := target.conn.Ping(ctx); err != nil {
		return fmt.Errorf("native metrics ingest: datastore ping: %w", err)
	}
	if metricsWriter.Load() != target {
		return errors.New("native metrics ingest: datastore writer changed during probe")
	}
	return nil
}

func registerNativeMetricsProbeLocked() {
	if metricsWatched {
		return
	}
	metricsWatched = true
	readiness.RegisterVitalProbe(nativeMetricsProbeName, readiness.DefaultVitalProbeTTL, checkNativeMetricsIngest)
}

func recordNativeMetricsFailureLocked(err error) error {
	metricsErr = err
	readiness.Degraded(nativeMetricsProbeName, err)
	return err
}

func markNativeMetricsStoreUnavailable(reason error) {
	metricsMu.Lock()
	defer metricsMu.Unlock()
	if metricsIngest == nil || metricsWriter.Load() != nil || planeSinkConn() != nil {
		return
	}
	err := errors.New("native metrics ingest: embedded telemetry store unavailable")
	if reason != nil {
		err = fmt.Errorf("native metrics ingest: embedded telemetry store unavailable: %w", reason)
	}
	_ = recordNativeMetricsFailureLocked(err)
}

// stopNativeMetricsIngest stops the listener and then flushes what the buffer
// holds, in that order — closing first would flush and then be handed batches the
// receiver was still delivering. Both references are cleared with them, so a
// second shutdown is a no-op like every other step in ShutdownO11y.
func stopNativeMetricsIngest() {
	metricsMu.Lock()
	rcv := metricsIngest
	buf := metricsBuffer
	zapRelay := metricsZapRelay
	zapClient := metricsZapClient
	fallback := metricsFallback
	metricsIngest = nil
	metricsBuffer = nil
	metricsZapRelay = nil
	metricsZapClient = nil
	metricsFallback = nil
	metricsWriter.Store(nil)
	metricsErr = nil
	watched := metricsWatched
	metricsWatched = false
	metricsMu.Unlock()

	metricsReconnectMu.Lock()
	metricsLastDial = time.Time{}
	metricsReconnectMu.Unlock()

	if watched {
		readiness.UnregisterVitalProbe(nativeMetricsProbeName)
	}
	readiness.Clear(nativeMetricsProbeName)
	unregisterMetricsZAPMux()
	if rcv != nil {
		rcv.Stop()
	}
	if buf != nil {
		buf.Close()
	}
	if zapRelay != nil {
		zapRelay.Close()
	}
	if zapClient != nil {
		_ = zapClient.Close()
	}
	if fallback != nil {
		_ = fallback.Close()
	}
}

// buildMetricsWriteLocked returns the flush callback for metricsBuffer. When
// O11Y_INGEST_BACKEND=zapdb-streams is enabled and ZapDB is reachable, batches
// append to Hanzo Streams (o11y.metrics) and drain asynchronously into Hanzo
// Datastore via STREAM_WAIT + STREAM_ACK + STREAM_TRIM so zero rows drop across
// Datastore restarts. Caller must hold metricsMu.
func buildMetricsWriteLocked(log luxlog.Logger) func(context.Context, []*zapmetricreceiver.MetricBatch) error {
	directWrite := func(ctx context.Context, batches []*zapmetricreceiver.MetricBatch) error {
		w := ensureMetricsWriter(ctx)
		if w == nil {
			return errors.New("native metrics ingest: datastore writer not ready")
		}
		return w.WriteMetricsMany(ctx, batches)
	}
	if !zapdbIngestEnabled() {
		return directWrite
	}
	if metricsZapRelay == nil {
		ep := resolveO11yZapDBEndpoint()
		zc, err := zapstream.Open(ep)
		if err != nil {
			if log != nil {
				log.Warn("o11y metrics zapdb-streams unavailable; falling back to direct datastore flush", "endpoint", ep, "err", err)
			}
			return directWrite
		}
		metricsZapClient = zc
		metricsZapRelay = newZapStreamRelay(zc, o11yStreamMetrics, o11yConsumerMetrics, func(ctx context.Context, payload []byte) error {
			batches, derr := decodeMetricBatches(payload)
			if derr != nil {
				return derr
			}
			return directWrite(ctx, batches)
		}, log)
		if log != nil {
			log.Info("o11y metrics ingest backed by Hanzo Streams zapdb 0x05", "endpoint", ep, "stream", o11yStreamMetrics)
		}
	}
	relay := metricsZapRelay
	return func(ctx context.Context, batches []*zapmetricreceiver.MetricBatch) error {
		raw, err := encodeMetricBatches(batches)
		if err != nil {
			return err
		}
		return relay.enqueue(ctx, raw)
	}
}

// startNativeMetricsIngest starts o11y-native datastore metrics ingest in-process:
// a ZAP metric receiver that decodes MsgMetricBatch and writes each batch to the
// datastore over UPSTREAM ch-go via o11y's pkg/datastoremetrics driver — with NO
// histogram-fork dependency (classic bucket/quantile decomposition, never a
// DDSketch/exp_hist). It reuses the embedded runtime's ONE datastore connection
// (store.Datastore) or the synchronous plane sink connection, registers a vital
// readiness probe, and returns any startup/bind error so callers fail closed
// when required.
func startNativeMetricsIngest(store telemetrystore.TelemetryStore, log luxlog.Logger) error {
	listen := strings.TrimSpace(env.Or("O11Y_METRICS_ZAP_LISTEN", ""))
	if env.DisabledValue(listen) {
		listen = ""
	}
	if listen == "" {
		if nativeMetricsIngestRequired("") {
			metricsMu.Lock()
			registerNativeMetricsProbeLocked()
			err := recordNativeMetricsFailureLocked(errors.New("native metrics ingest: O11Y_METRICS_ZAP_LISTEN is required when O11Y_METRICS_ZAP_REQUIRED=true"))
			metricsMu.Unlock()
			return err
		}
		// Standalone :4319 listener disabled by default — multiplex metric
		// ZAP batches (MsgMetricBatch / MsgMetricBatchBinary) and OTLP metrics
		// directly onto the primary :9653 Pure-PQ ZAP listener whenever a
		// datastore writer or DSN is configured.
		metricsMu.Lock()
		defer metricsMu.Unlock()
		if conn := resolveMetricsDatastoreConn(store); conn != nil {
			metricsWriter.Store(newMetricsTarget(conn))
		}
		if metricsWriter.Load() == nil && planeSinkDSN() == "" {
			return nil
		}
		if metricsBuffer == nil {
			metricsBuffer = newMetricBufferWithBreaker(buildMetricsWriteLocked(log), 5*time.Second, 2048, slog.Default(), dsdriver.DefaultBreaker())
		}
		registerMetricsZAPMux(metricsBuffer, log)
		log.Info("native datastore metrics ingest multiplexed on primary ZAP (:9653)")
		return nil
	}

	metricsMu.Lock()
	defer metricsMu.Unlock()

	registerNativeMetricsProbeLocked()

	if conn := resolveMetricsDatastoreConn(store); conn != nil {
		metricsWriter.Store(newMetricsTarget(conn))
	}

	if metricsIngest != nil {
		if metricsWriter.Load() != nil {
			metricsErr = nil
			readiness.Clear(nativeMetricsProbeName)
		}
		return nil
	}

	if metricsWriter.Load() == nil && embeddedDSN() == "" {
		err := errors.New("native metrics ingest: datastore connection unavailable")
		log.Error("native metrics ingest unavailable: no telemetry store or plane datastore connection", "listen", listen)
		return recordNativeMetricsFailureLocked(err)
	}

	// Batches are coalesced before they reach the datastore — see
	// metricsbuffer.go for the arithmetic. 5s bounds staleness against a store
	// whose finest rollup is five minutes wide; 2048 bounds memory if the
	// datastore stops accepting writes.
	buf := newMetricBufferWithBreaker(buildMetricsWriteLocked(log), 5*time.Second, 2048, slog.Default(), dsdriver.DefaultBreaker())

	rcv, err := zapmetricreceiver.New(zapmetricreceiver.Config{
		// Accept both batch formats while older senders are rolling out.
		RequirePurePQ: zap.Network(listen) == "tcp",
		Listen:        listen,
		NodeID:        "cloud-o11y-metrics",
		OnBatch:       buf.add,
		Logger:        slog.Default(),
	})
	if err != nil {
		buf.Close()
		wrapped := fmt.Errorf("native metrics ingest failed to bind %q: %w", listen, err)
		log.Error("native metrics ingest failed to start", "listen", listen, "err", err)
		return recordNativeMetricsFailureLocked(wrapped)
	}

	metricsBuffer = buf
	metricsIngest = rcv
	metricsErr = nil
	readiness.Clear(nativeMetricsProbeName)
	registerMetricsZAPMux(buf, log)
	log.Info("native datastore metrics ingest listening (upstream ch-go, no fork)", "listen", listen)
	return nil
}
