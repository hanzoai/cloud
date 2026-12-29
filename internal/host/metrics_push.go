// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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

package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/o11y/pkg/zappqtls"
	luxlog "lux.network/log"
	luxmetric "lux.network/metric"
	"lux.network/zap"
)

// metricsPushEvery is how often PushMetrics ships this process's measurements.
const metricsPushEvery = time.Minute

// PushMetrics ships this process's measurements to the o11y metrics receiver
// named by O11Y_METRICS_ADDR, once a minute until ctx ends.
//
// The o11y process writes its own measurements to the store in-process
// (apps/o11y/metricspush.go). Every other process's are read by
// nothing, so a subsystem whose measurements must be seen — the platform cron's
// schedule gauges, read by CronScheduleMissed, CronScheduleFailing and
// BackupStale — calls this from the process that records them. Unset address,
// no push. A failed push is logged and retried next minute; it never blocks
// the caller.
//
// EVERY POD PUSHES UNDER ITS OWN NAME. The exporter's ZAP identity is the app's
// name, and the receiver admits one connection per identity, so three pods
// pushing as "cloud-workflow" would each knock the others off in turn and the
// store would hold whichever batch landed last. A pod's identity is its own and
// its batches carry it as service.instance.id, so the measurements of three pods are
// three series and not one series written three times.
func PushMetrics(ctx context.Context, log luxlog.Logger, service string) {
	addr := env.Or("O11Y_METRICS_ADDR", "")
	if addr == "" {
		return
	}
	// The exporter's ZAP node identity is metric-<AppName>, and the receiver admits
	// one connection per identity, so each pushing process names itself.
	pod := coord.Default().Self()
	exp, err := metricExporter(addr, service, pod)
	if err != nil {
		log.Warn("metrics push unavailable; this process publishes no metrics", "addr", addr, "err", err)
		return
	}
	go func() {
		defer func() { _ = exp.Shutdown(context.Background()) }()
		t := time.NewTicker(metricsPushEvery)
		defer t.Stop()
		for {
			if err := pushMetricsOnce(ctx, exp); err != nil {
				log.Warn("metrics push", "addr", addr, "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	log.Info("metrics push to o11y", "addr", addr, "every", metricsPushEvery, "service", service)
}

// metricExporter keeps the batch typed all the way to the receiver. Local
// plugin sockets use filesystem isolation. TCP, including loopback, must
// establish an authenticated Pure-PQ session before sending any batch.
func metricExporter(addr, service, pod string) (*luxmetric.ZAPExporter, error) {
	cfg := luxmetric.ZAPExporterConfig{
		Endpoint: addr,
		AppName:  "cloud-" + service + "-" + pod,
		Resource: map[string]string{"service.name": service, "service.instance.id": pod},
		Binary:   true,
	}
	if zap.Network(addr) == "tcp" {
		host, _, err := net.SplitHostPort(addr)
		if err != nil || host == "" {
			return nil, fmt.Errorf("metrics push: expected host:port, got %q", addr)
		}
		ca, cert, key, _ := zappqtls.ResolveEnvPaths("", "", "")
		cfg.TLS, err = zappqtls.LoadClientConfig(ca, cert, key, host)
		if err != nil {
			return nil, fmt.Errorf("metrics push: Pure-PQ identity: %w", err)
		}
		cfg.RequirePurePQ = true
	}
	return luxmetric.NewZAPExporter(cfg)
}

// pushMetricsOnce reads this process's measurements and ships them as one batch. A
// partial read is shipped and reported: one bad instrument costs itself alone.
func pushMetricsOnce(ctx context.Context, exp *luxmetric.ZAPExporter) error {
	fams, err := ReadMetrics(ctx)
	if len(fams) == 0 {
		return err
	}
	return errors.Join(err, exp.Export(ctx, fams))
}
