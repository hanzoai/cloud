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
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"hanzo.ai/cloud/internal/pqtest"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
	luxlog "lux.network/log"
	luxmetric "lux.network/metric"
)

func telemetryIdentity(t *testing.T) {
	t.Helper()
	dir, ca, cert, key := pqtest.Bundle(t, "localhost", []string{"localhost"})
	t.Setenv(zappqtls.EnvPQTLSDIR, dir)
	t.Setenv(zappqtls.EnvZAPTLSCA, ca)
	t.Setenv(zappqtls.EnvZAPTLSCert, cert)
	t.Setenv(zappqtls.EnvZAPTLSKey, key)
	t.Setenv(zappqtls.EnvZAPRequirePQ, "true")
}

func TestMetricExporterRefusesMissingIdentity(t *testing.T) {
	t.Setenv(zappqtls.EnvPQTLSDIR, t.TempDir())
	for _, key := range []string{zappqtls.EnvZAPTLSCA, zappqtls.EnvZAPTLSCert, zappqtls.EnvZAPTLSKey} {
		t.Setenv(key, "")
	}
	if exp, err := metricExporter("127.0.0.1:4319", "workflow", "unknown"); err == nil {
		_ = exp.Shutdown(t.Context())
		t.Fatal("created TCP exporter without a client identity")
	}
}

// A gauge recorded in this process reaches the o11y metrics receiver whole:
// name, labels and value, in one batch over ZAP.
func TestPushMetricsReachesTheReceiver(t *testing.T) {
	telemetryIdentity(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	var mu sync.Mutex
	got := map[string]float64{}
	rcv, err := zapmetricreceiver.New(zapmetricreceiver.Config{
		RequirePurePQ: true,
		BinaryOnly:    true,
		Listen:        "127.0.0.1:" + strconv.Itoa(port),
		NodeID:        "test-metrics",
		OnBatch: func(_ context.Context, b *zapmetricreceiver.MetricBatch) error {
			mu.Lock()
			defer mu.Unlock()
			for _, f := range b.Families {
				if f.Name != "test_push_last_action_timestamp_seconds" {
					continue
				}
				for _, m := range f.Metrics {
					if m.Value != nil {
						got[m.Labels["entry"]] = *m.Value
					}
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rcv.Stop()

	measure(t, "test_push_last_action_timestamp_seconds", 1790776417, attribute.String("entry", "cron-sql-backup"))

	exp, err := metricExporter("127.0.0.1:"+strconv.Itoa(port), "workflow", "cloud-0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = exp.Shutdown(context.Background()) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := pushMetricsOnce(context.Background(), exp); err != nil {
			t.Logf("push: %v", err)
		}
		mu.Lock()
		v, ok := got["cron-sql-backup"]
		mu.Unlock()
		if ok {
			if v != 1790776417 {
				t.Fatalf("value = %v, want 1790776417", v)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the receiver never saw the gauge")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Three pods pushing to one receiver are three identities, each heard. The receiver
// admits one connection per ZAP identity, and an identity that named the service
// alone was the same for every pod, so the pods knocked each other off and the store
// kept whichever batch landed last. Each pod now pushes as itself and says so in
// service.instance.id.
//
// MUTATION: name the exporter "cloud-"+service again and the receiver hears one pod
// at a time, never all three.
func TestEveryPodPushesUnderItsOwnName(t *testing.T) {
	telemetryIdentity(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	addr := "127.0.0.1:" + strconv.Itoa(port)
	t.Setenv("O11Y_METRICS_ADDR", addr)

	var mu sync.Mutex
	heard := map[string]bool{}
	rcv, err := zapmetricreceiver.New(zapmetricreceiver.Config{
		RequirePurePQ: true,
		BinaryOnly:    true,
		Listen:        addr,
		NodeID:        "test-metrics",
		OnBatch: func(_ context.Context, b *zapmetricreceiver.MetricBatch) error {
			for _, f := range b.Families {
				if f.Name != "test_pods_gauge" {
					continue
				}
				mu.Lock()
				heard[b.Resource["service.instance.id"]] = true
				mu.Unlock()
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rcv.Stop()

	measure(t, "test_pods_gauge", 1)

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	was := coord.Default()
	defer coord.SetDefault(was)
	pods := []string{"cloud-0", "cloud-1", "cloud-2"}
	pod := coordtest.Memory(t)
	for _, id := range pods {
		coord.SetDefault(pod(id))
		PushMetrics(ctx, luxlog.New("test"), "workflow")
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		n := len(heard)
		all := heard["cloud-0"] && heard["cloud-1"] && heard["cloud-2"]
		mu.Unlock()
		if all {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the receiver heard %d of %d pods: %v", n, len(pods), heard)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// measure installs a meter provider for the test and records one gauge through it.
func measure(t *testing.T, name string, v float64, attrs ...attribute.KeyValue) {
	t.Helper()
	prev := otel.GetMeterProvider()
	stop := installMeter(luxlog.New("test"), resource.Empty())
	t.Cleanup(func() {
		stop(context.Background())
		otel.SetMeterProvider(prev)
	})
	g, err := otel.GetMeterProvider().Meter("test").Float64Gauge(name)
	if err != nil {
		t.Fatal(err)
	}
	g.Record(t.Context(), v, metric.WithAttributes(attrs...))
}

// What a read says of each instrument is what the store files: a sum that only grows
// is a counter, one that can fall is a gauge, a histogram's buckets accumulate, and
// one name from two scopes is one family.
func TestReadMetricsStatesEveryInstrument(t *testing.T) {
	measure(t, "g", 0, attribute.String("service", "iam"))
	ctx, mp := t.Context(), otel.GetMeterProvider()
	c, _ := mp.Meter("a").Int64Counter("c_total")
	c.Add(ctx, 2, metric.WithAttributes(attribute.String("k", "a")))
	c2, _ := mp.Meter("b").Int64Counter("c_total")
	c2.Add(ctx, 3, metric.WithAttributes(attribute.String("k", "b")))
	u, _ := mp.Meter("a").Int64UpDownCounter("u")
	u.Add(ctx, -4)
	h, _ := mp.Meter("a").Float64Histogram("h_seconds", metric.WithExplicitBucketBoundaries(1, 5))
	for _, v := range []float64{0.5, 2, 3, 9} {
		h.Record(ctx, v)
	}

	fams, err := ReadMetrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*luxmetric.MetricFamily{}
	for _, f := range fams {
		if by[f.Name] != nil {
			t.Errorf("%s is two families", f.Name)
		}
		by[f.Name] = f
	}
	for name, kind := range map[string]luxmetric.MetricType{
		"g": luxmetric.MetricTypeGauge, "c_total": luxmetric.MetricTypeCounter,
		"u": luxmetric.MetricTypeGauge, "h_seconds": luxmetric.MetricTypeHistogram,
	} {
		if by[name] == nil || by[name].Type != kind {
			t.Fatalf("%s = %+v, want a %v", name, by[name], kind)
		}
	}
	if m := by["g"].Metrics[0]; m.Value.Value != 0 || len(m.Labels) != 1 || m.Labels[0].Value != "iam" {
		t.Errorf("gauge = %+v", m)
	}
	if n := len(by["c_total"].Metrics); n != 2 {
		t.Errorf("c_total holds %d series, want both scopes'", n)
	}
	if v := by["u"].Metrics[0].Value.Value; v != -4 {
		t.Errorf("u = %v", v)
	}
	v := by["h_seconds"].Metrics[0].Value
	if v.SampleCount != 4 || v.SampleSum != 14.5 || len(v.Buckets) != 2 || v.Buckets[0].CumulativeCount != 1 || v.Buckets[1].CumulativeCount != 3 {
		t.Errorf("histogram = %+v", v)
	}
}

// TestReadMetricsHoldsWhatAModuleDeclares: a module this process embeds declares its
// counters in the default registry, and they leave with the host's own.
func TestReadMetricsHoldsWhatAModuleDeclares(t *testing.T) {
	refused := luxmetric.NewCounterVec(luxmetric.CounterOpts{
		Name: "test_read_refused", Help: "refusals",
	}, []string{"provider"})
	refused.WithLabelValues("vendor-a").Inc()
	measure(t, "test_read_depth", 3)

	fams, err := ReadMetrics(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range fams {
		for _, m := range f.Metrics {
			got[f.Name] += m.Value.Value
		}
	}
	if got["test_read_refused"] != 1 || got["test_read_depth"] != 3 {
		t.Fatalf("read %v, want the module's counter at 1 and the host's gauge at 3", got)
	}
}
