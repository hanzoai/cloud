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
	metricsMu      sync.Mutex
	metricsIngest  *zapmetricreceiver.Receiver
	metricsBuffer  *metricBuffer
	metricsWriter  atomic.Pointer[metricsTarget]
	metricsErr     error
	metricsWatched bool
)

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

func checkNativeMetricsIngest(ctx context.Context) error {
	metricsMu.Lock()
	err, listening, target := metricsErr, metricsIngest != nil, metricsWriter.Load()
	metricsMu.Unlock()
	if err != nil {
		return err
	}
	if !listening {
		return errors.New("native metrics ZAP receiver is not listening")
	}
	// The listener binds before the embedded store finishes initializing. Use
	// the same connection as the writer, outside the lifecycle lock.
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
	metricsIngest = nil
	metricsBuffer = nil
	metricsWriter.Store(nil)
	metricsErr = nil
	watched := metricsWatched
	metricsWatched = false
	metricsMu.Unlock()

	if watched {
		readiness.UnregisterVitalProbe(nativeMetricsProbeName)
	}
	readiness.Clear(nativeMetricsProbeName)
	if rcv != nil {
		rcv.Stop()
	}
	if buf != nil {
		buf.Close()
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
	if listen == "" {
		if nativeMetricsIngestRequired("") {
			metricsMu.Lock()
			registerNativeMetricsProbeLocked()
			err := recordNativeMetricsFailureLocked(errors.New("native metrics ingest: O11Y_METRICS_ZAP_LISTEN is required when O11Y_METRICS_ZAP_REQUIRED=true"))
			metricsMu.Unlock()
			return err
		}
		return nil // disabled — the standalone collector keeps the metrics path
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
	buf := newMetricBufferWithBreaker(func(ctx context.Context, batches []*zapmetricreceiver.MetricBatch) error {
		w := metricsWriter.Load()
		if w == nil {
			if c := resolveMetricsDatastoreConn(currentEmbeddedTelemetryStore()); c != nil {
				w = newMetricsTarget(c)
				metricsWriter.Store(w)
			}
		}
		if w == nil {
			return errors.New("native metrics ingest: datastore writer not ready")
		}
		return w.WriteMetricsMany(ctx, batches)
	}, 5*time.Second, 2048, slog.Default(), dsdriver.DefaultBreaker())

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
	log.Info("native datastore metrics ingest listening (upstream ch-go, no fork)", "listen", listen)
	return nil
}
