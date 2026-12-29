// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/o11y/pkg/zappqtls"
	"hanzo.ai/o11y/pkg/zapreceiver"
)

func TestTraceExporterRequiresPQOnTCP(t *testing.T) {
	t.Setenv(zappqtls.EnvPQTLSDIR, t.TempDir())
	for _, key := range []string{zappqtls.EnvZAPTLSCA, zappqtls.EnvZAPTLSCert, zappqtls.EnvZAPTLSKey} {
		t.Setenv(key, "")
	}
	for _, addr := range []string{"", ":4317", "127.0.0.1:4317", defaultZapEndpoint} {
		if exp, err := traceExporter(addr, "cloud", "worker"); err == nil {
			_ = exp.Shutdown(t.Context())
			t.Errorf("trace exporter accepted %q without identity", addr)
		}
	}
}

func TestTraceExporterTypedDelivery(t *testing.T) {
	for _, network := range []string{"unix", "tcp"} {
		t.Run(network, func(t *testing.T) {
			got := make(chan *zapreceiver.SpanBatch, 2)
			cfg := zapreceiver.Config{
				BinaryOnly: true,
				Listen:     filepath.Join(t.TempDir(), "s.sock"),
				OnBatch: func(_ context.Context, b *zapreceiver.SpanBatch) error {
					got <- b
					return nil
				},
			}
			if network == "tcp" {
				telemetryIdentity(t)
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				cfg.Listen = l.Addr().String()
				_ = l.Close()
				cfg.RequirePurePQ = true
				cfg.TLS, err = zappqtls.ServerConfigFromEnv()
				if err != nil {
					t.Fatal(err)
				}
			}
			rcv, err := zapreceiver.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer rcv.Stop()
			// Identical service and PID across pod namespaces.
			var exporters []sdktrace.SpanExporter
			for _, pod := range []string{"cloud-0", "cloud-1"} {
				t.Setenv("CLOUD_POD_NAME", pod)
				if coord.PodID() != pod {
					t.Fatal("bootstrap used the wrong pod ID")
				}
				exp, err := traceExporter(cfg.Listen, "cloud", coord.PodID())
				if err != nil {
					t.Fatal(err)
				}
				defer exp.Shutdown(t.Context())
				exporters = append(exporters, exp)
			}
			const count = int64(1<<56 + 7)
			now := time.Now()
			stub := tracetest.SpanStub{Name: "chat", StartTime: now, EndTime: now, Attributes: []attribute.KeyValue{attribute.Int64("tokens", count)}}
			for _, exp := range exporters {
				if err := exp.ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{stub.Snapshot()}); err != nil {
					t.Fatal(err)
				}
			}
			seen := make(map[string]bool)
			for range exporters {
				select {
				case batch := <-got:
					if seen[batch.AppName] || len(batch.Spans) != 1 || batch.Spans[0].Attributes["tokens"] != count {
						t.Fatalf("invalid batch %+v", batch)
					}
					seen[batch.AppName] = true
				case <-time.After(3 * time.Second):
					t.Fatal("missing typed span batch")
				}
			}
		})
	}
}
