// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// This process's own measurements, pushed to the native store. One telemetry store
// holds traces, logs and metrics, and all three reach it the same way: in-process,
// with no listener and no scraper. The receiver on :4319 is for OTHER processes;
// this one owns the writer, so it calls it.

package o11y

import (
	"context"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/env"

	"hanzo.ai/o11y/pkg/datastoremetrics"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	luxlog "lux.network/log"
	luxmetric "lux.network/metric"

	"hanzo.ai/cloud/internal/host"
)

const (
	// metricsPushIntervalEnv overrides the push period.
	metricsPushIntervalEnv = "O11Y_METRICS_PUSH_INTERVAL"
	// defaultMetricsPushInterval matches the prober's own 30s period. Pushing
	// faster than the source changes stores duplicates, not information.
	defaultMetricsPushInterval = 30 * time.Second
	// metricsPushTimeout bounds one write. A store that is not answering must
	// cost this process one skipped push, never a wedged goroutine.
	metricsPushTimeout = 20 * time.Second
	// metricsPushAppName identifies these rows' origin in the store, beside the
	// receiver's own "cloud-o11y-metrics" node id.
	metricsPushAppName = "cloud"
)

// metricsPush is pinned for the process life so Shutdown can stop it.
var (
	metricsPushMu     sync.Mutex
	metricsPushCancel context.CancelFunc
)

// startNativeMetricsPush carries this process's measurements to the telemetry
// store on a timer.
//
// Fail-soft and self-disabling, matching every other telemetry path here: no
// store means no push and a warning, never a fatal. A process that cannot
// report its metrics must still serve its requests.
func startNativeMetricsPush(store telemetrystore.TelemetryStore, log luxlog.Logger) {
	if store == nil {
		log.Warn("native metrics push: no telemetry store; this process publishes no metrics")
		return
	}
	conn := store.Datastore()
	if conn == nil {
		log.Warn("native metrics push: datastore connection unavailable; this process publishes no metrics")
		return
	}
	interval := defaultMetricsPushInterval
	if v := env.Or(metricsPushIntervalEnv, ""); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			interval = d
		} else {
			log.Warn("native metrics push: unparseable interval; using default",
				"value", v, "default", interval)
		}
	}

	writer := datastoremetrics.NewWriter(conn)
	ctx, cancel := context.WithCancel(context.Background())
	metricsPushMu.Lock()
	metricsPushCancel = cancel
	metricsPushMu.Unlock()

	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pushOnce(ctx, writer.WriteMetrics, log)
			}
		}
	}()
	log.Info("native metrics push running (in-process, no scrape)",
		"interval", interval, "store", "datastore")
}

// stopNativeMetricsPush ends the loop. Idempotent.
func stopNativeMetricsPush() {
	metricsPushMu.Lock()
	defer metricsPushMu.Unlock()
	if metricsPushCancel != nil {
		metricsPushCancel()
		metricsPushCancel = nil
	}
}

// writeBatch is the sink one push writes to. Named so tests substitute it
// without a datastore — the client that keeps pushOnce pure.
type writeBatch func(context.Context, *zapmetricreceiver.MetricBatch) error

// pushOnce reads this process's measurements and writes one batch. A read error is
// logged and what was read is still written: one bad instrument costs itself alone.
func pushOnce(ctx context.Context, write writeBatch, log luxlog.Logger) {
	c, cancel := context.WithTimeout(ctx, metricsPushTimeout)
	defer cancel()
	families, err := host.ReadMetrics(c)
	if err != nil {
		log.Warn("native metrics push: partial read", "err", err, "families", len(families))
	}
	if len(families) == 0 {
		return
	}
	batch := batchFrom(families, time.Now())
	if err := write(c, batch); err != nil {
		log.Warn("native metrics push: write failed", "err", err, "families", len(batch.Families))
	}
}

// batchFrom is one read in the receiver's wire shape, which is the same model with
// its values optional.
func batchFrom(families []*luxmetric.MetricFamily, now time.Time) *zapmetricreceiver.MetricBatch {
	out := &zapmetricreceiver.MetricBatch{
		AppName:     metricsPushAppName,
		TimestampNs: now.UnixNano(),
		Families:    make([]zapmetricreceiver.MetricFamily, 0, len(families)),
	}
	for _, f := range families {
		if f == nil || f.Name == "" || len(f.Metrics) == 0 {
			continue
		}
		fam := zapmetricreceiver.MetricFamily{
			Name:    f.Name,
			Help:    f.Help,
			Type:    "gauge",
			Metrics: make([]zapmetricreceiver.Metric, 0, len(f.Metrics)),
		}
		switch f.Type {
		case luxmetric.MetricTypeCounter:
			fam.Type = "counter"
		case luxmetric.MetricTypeHistogram:
			fam.Type = "histogram"
		}
		for _, m := range f.Metrics {
			fam.Metrics = append(fam.Metrics, metricFrom(m, fam.Type == "histogram"))
		}
		out.Families = append(out.Families, fam)
	}
	return out
}

// metricFrom carries one sample across: a distribution's count, sum and buckets, or
// one number, whose zero is an answer and is stated.
func metricFrom(m luxmetric.Metric, distribution bool) zapmetricreceiver.Metric {
	out := zapmetricreceiver.Metric{Labels: make(map[string]string, len(m.Labels))}
	for _, l := range m.Labels {
		out.Labels[l.Name] = l.Value
	}
	v := m.Value
	if !distribution {
		out.Value = &v.Value
		return out
	}
	out.SampleCount, out.SampleSum = &v.SampleCount, &v.SampleSum
	for _, b := range v.Buckets {
		out.Buckets = append(out.Buckets, zapmetricreceiver.Bucket(b))
	}
	return out
}
