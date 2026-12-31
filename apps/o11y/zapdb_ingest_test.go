// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package o11y

import (
	"testing"
	"time"

	"hanzo.ai/o11y/pkg/zapmetricreceiver"
)

func TestZapDBIngestEncodingAndConfig(t *testing.T) {
	t.Run("backend flag and endpoint resolution", func(t *testing.T) {
		t.Setenv("O11Y_INGEST_BACKEND", "")
		t.Setenv("CLOUD_O11Y_INGEST_BACKEND", "")
		if zapdbIngestEnabled() {
			t.Fatal("zapdbIngestEnabled() = true, want false by default")
		}
		t.Setenv("O11Y_INGEST_BACKEND", "zapdb-streams")
		if !zapdbIngestEnabled() {
			t.Fatal("zapdbIngestEnabled() = false, want true")
		}

		t.Setenv("HANZO_ZAPDB_ENDPOINT", "")
		t.Setenv("CLOUD_ZAPDB_ENDPOINT", "")
		t.Setenv("HANZO_QUASAR_ZAP_ENDPOINTS", "")
		t.Setenv("QUASAR_ZAP_ENDPOINTS", "")
		if got := resolveO11yZapDBEndpoint(); got != defaultO11yZapDBEndpoint {
			t.Fatalf("default endpoint = %q, want %q", got, defaultO11yZapDBEndpoint)
		}
	})

	t.Run("plane rows round-trip preserves exact Go types", func(t *testing.T) {
		ts := time.Date(2026, 12, 31, 6, 30, 0, 123000000, time.UTC)
		in := [][]any{{
			"hanzo", ts, "span-1", "POST /v1/chat", uint8(2), "cloud",
			"trace-1", "span-1", "", uint64(4200), uint8(1),
			map[string]string{"service.name": "cloud"},
		}}
		raw, err := encodePlaneRows(in)
		if err != nil {
			t.Fatalf("encodePlaneRows: %v", err)
		}
		out, err := decodePlaneRows(raw)
		if err != nil {
			t.Fatalf("decodePlaneRows: %v", err)
		}
		if len(out) != 1 || len(out[0]) != len(in[0]) {
			t.Fatalf("decoded shape mismatch: got %d rows", len(out))
		}
		gotTS, ok := out[0][1].(time.Time)
		if !ok || !gotTS.Equal(ts) {
			t.Fatalf("timestamp type/value mismatch: %#v", out[0][1])
		}
		if dur, ok := out[0][9].(uint64); !ok || dur != 4200 {
			t.Fatalf("duration type/value mismatch: %#v", out[0][9])
		}
		attrs, ok := out[0][11].(map[string]string)
		if !ok || attrs["service.name"] != "cloud" {
			t.Fatalf("attributes mismatch: %#v", out[0][11])
		}
	})

	t.Run("metric batches round-trip", func(t *testing.T) {
		val := 42.5
		in := []*zapmetricreceiver.MetricBatch{{
			AppName:     "cloud",
			TimestampNs: 1735600000000000000,
			Families: []zapmetricreceiver.MetricFamily{{
				Name: "hanzo_requests_total",
				Type: "counter",
				Metrics: []zapmetricreceiver.Metric{{
					Labels: map[string]string{"org": "hanzo"},
					Value:  &val,
				}},
			}},
		}}
		raw, err := encodeMetricBatches(in)
		if err != nil {
			t.Fatalf("encodeMetricBatches: %v", err)
		}
		out, err := decodeMetricBatches(raw)
		if err != nil {
			t.Fatalf("decodeMetricBatches: %v", err)
		}
		if len(out) != 1 || out[0].AppName != "cloud" || len(out[0].Families) != 1 || *out[0].Families[0].Metrics[0].Value != 42.5 {
			t.Fatalf("unexpected decoded metric batch: %#v", out)
		}
	})
}
