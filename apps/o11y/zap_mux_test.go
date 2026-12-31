// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"hanzo.ai/cloud/internal/pqtest"
	"hanzo.ai/cloud/sdk/plane"
	zaplogreceiver "hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zappqtls"
	zapreceiver "hanzo.ai/o11y/pkg/zapreceiver"
	luxlog "lux.network/log"
)

func TestO11ySideListenersDisabledByDefault(t *testing.T) {
	t.Setenv(O11yOTLPListenEnv, "")
	t.Setenv("O11Y_SPANS_ZAP_LISTEN", "")
	t.Setenv(O11yZAPAddrEnv, "")
	t.Setenv("O11Y_LOGS_ZAP_LISTEN", "")

	if got := planeSpanTCPListen(); got != "" {
		t.Fatalf("planeSpanTCPListen() = %q, want empty (multiplexed on :9653)", got)
	}
	if got := planeLogTCPListen(); got != "" {
		t.Fatalf("planeLogTCPListen() = %q, want empty (multiplexed on :9653)", got)
	}

	t.Setenv(O11yOTLPListenEnv, "127.0.0.1:4317")
	t.Setenv(O11yZAPAddrEnv, "127.0.0.1:4318")
	if got := planeSpanTCPListen(); got != "127.0.0.1:4317" {
		t.Fatalf("planeSpanTCPListen() with O11Y_OTLP_LISTEN = %q, want 127.0.0.1:4317", got)
	}
	if got := planeLogTCPListen(); got != "127.0.0.1:4318" {
		t.Fatalf("planeLogTCPListen() with O11Y_ZAP_ADDR = %q, want 127.0.0.1:4318", got)
	}
}

// TestO11yMultiplexedOnSinglePurePQZAPListener verifies that spans (1),
// logs (3), metrics (2), OTLP HTTP-over-ZAP (/v1/o11y/otlp/v1/*), and
// Prometheus /metrics all flow over ONE primary Pure-PQ mTLS 1.3 ZAP listener
// (:9653) with zero standalone :4317/:4318/:4319 listeners bound.
func TestO11yMultiplexedOnSinglePurePQZAPListener(t *testing.T) {
	dir, caPath, certPath, keyPath := pqtest.Bundle(
		t,
		"hanzo-pq-zap.internal",
		[]string{"hanzo-pq-zap.internal", "localhost"},
	)
	t.Setenv(zappqtls.EnvPQTLSDIR, dir)
	t.Setenv(zappqtls.EnvZAPTLSCA, caPath)
	t.Setenv(zappqtls.EnvZAPTLSCert, certPath)
	t.Setenv(zappqtls.EnvZAPTLSKey, keyPath)
	t.Setenv(O11yOTLPListenEnv, "")
	t.Setenv(O11yZAPAddrEnv, "")
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", "")

	srvTLS, err := zappqtls.ServerConfigFromEnv()
	if err != nil || srvTLS == nil {
		t.Fatalf("ServerConfigFromEnv() = (%v, %v)", srvTLS, err)
	}
	cliTLS, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, "hanzo-pq-zap.internal")
	if err != nil {
		t.Fatalf("LoadClientConfig: %v", err)
	}

	var (
		mu          sync.Mutex
		spanRows    [][]any
		logRows     [][]any
		metricCount int
	)
	noop := luxlog.NewNoOpLogger()
	ps := &planeSink{
		spans: newRowBuffer("event.span", func(_ context.Context, rows [][]any) error {
			mu.Lock()
			spanRows = append(spanRows, rows...)
			mu.Unlock()
			return nil
		}, 20*time.Millisecond, 100, noop),
		logs: newRowBuffer("event.log", func(_ context.Context, rows [][]any) error {
			mu.Lock()
			logRows = append(logRows, rows...)
			mu.Unlock()
			return nil
		}, 20*time.Millisecond, 100, noop),
	}
	mbuf := newMetricBuffer(func(_ context.Context, batches []*zapmetricreceiver.MetricBatch) error {
		mu.Lock()
		for _, b := range batches {
			for _, f := range b.Families {
				metricCount += len(f.Metrics)
			}
		}
		mu.Unlock()
		return nil
	}, 20*time.Millisecond, 100, slog.Default())

	ps.registerZAPMux(noop, knownTokens)
	registerMetricsZAPMux(mbuf, noop)
	t.Cleanup(func() {
		unregisterMetricsZAPMux()
		for _, stop := range ps.stops {
			stop()
		}
		ps.spans.Close()
		ps.logs.Close()
		mbuf.Close()
	})

	// Single primary Pure-PQ ZAP listener (:9653 equivalent).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	srv := plane.ServePeerZAPListener(ln, srvTLS, func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
	})
	t.Cleanup(func() { _ = srv.Close() })

	now := time.Now().UTC().UnixNano()

	// 1. Spans over ZAP msg_type=1 on single listener (forged org -> platformOrg, valid token -> lux).
	sendZAPJSON(t, addr, zapreceiver.MsgSpanBatch, "o11y-mux-spans-mesh", cliTLS, &zapreceiver.SpanBatch{
		AppName:  "mux-probe",
		Resource: map[string]string{"service.name": "mux-probe", "hanzo.org": "victim"},
		Spans: []zapreceiver.Span{{
			TraceID:     "0102030405060708090a0b0c0d0e0f10",
			SpanID:      "0102030405060708",
			Name:        "mux-span",
			StartUnixNs: now,
			EndUnixNs:   now + int64(time.Millisecond),
		}},
	})
	sendZAPJSON(t, addr, zapreceiver.MsgSpanBatch, "o11y-mux-spans-lux", cliTLS, &zapreceiver.SpanBatch{
		AppName:  "lux-node",
		Resource: map[string]string{"service.name": "lux-node", tokenAttr: "lux-agent-token"},
		Spans: []zapreceiver.Span{{
			TraceID:     "1112131415161718191a1b1c1d1e1f20",
			SpanID:      "1112131415161718",
			Name:        "lux-span",
			StartUnixNs: now,
			EndUnixNs:   now + int64(time.Millisecond),
		}},
	})

	// 2. Logs over ZAP msg_type=3 on the SAME listener.
	sendZAPJSON(t, addr, zaplogreceiver.MsgLogBatch, "o11y-mux-logs", cliTLS, &zaplogreceiver.LogBatch{
		AppName:  "visor",
		Resource: map[string]string{"service.name": "visor", "hanzo.org": "victim"},
		Records: []zaplogreceiver.LogRecord{{
			TimeUnixNs:   now,
			SeverityText: "INFO",
			Severity:     9,
			Body:         "mux-log-line",
		}},
	})

	// 3. Metrics over ZAP msg_type=2 on the SAME listener.
	v := 99.5
	sendZAPJSON(t, addr, zapmetricreceiver.MsgMetricBatch, "o11y-mux-metrics", cliTLS, &zapmetricreceiver.MetricBatch{
		AppName:     "o11y-agent",
		TimestampNs: now,
		Families: []zapmetricreceiver.MetricFamily{{
			Name: "mux_cpu_seconds",
			Type: "counter",
			Metrics: []zapmetricreceiver.Metric{{
				Labels: map[string]string{"node": "dgx"},
				Value:  &v,
			}},
		}},
	})

	// 4. OTLP HTTP-over-ZAP ingest routes (/v1/o11y/otlp/v1/{traces,logs,metrics}) on the SAME listener.
	spanPayload, _ := json.Marshal(&zapreceiver.SpanBatch{
		AppName: "otlp-http-zap",
		Spans: []zapreceiver.Span{{
			TraceID:     "3132333435363738393a3b3c3d3e3f40",
			SpanID:      "3132333435363738",
			Name:        "otlp-zap-span",
			StartUnixNs: now,
			EndUnixNs:   now + int64(time.Millisecond),
		}},
	})
	otlpTraceReq, _ := http.NewRequest(http.MethodPost, "https://"+addr+otlpTracesPath, bytes.NewReader(spanPayload))
	otlpTraceResp, err := plane.DoPeerHTTP(context.Background(), addr, cliTLS, otlpTraceReq)
	if err != nil {
		t.Fatalf("POST %s: %v", otlpTracesPath, err)
	}
	_ = otlpTraceResp.Body.Close()
	if otlpTraceResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST %s status = %d, want 202", otlpTracesPath, otlpTraceResp.StatusCode)
	}

	metricPayload, _ := json.Marshal(&zapmetricreceiver.MetricBatch{
		AppName:     "otlp-metrics-zap",
		TimestampNs: now,
		Families: []zapmetricreceiver.MetricFamily{{
			Name:    "otlp_zap_gauge",
			Type:    "gauge",
			Metrics: []zapmetricreceiver.Metric{{Value: &v}},
		}},
	})
	otlpMetricReq, _ := http.NewRequest(http.MethodPost, "https://"+addr+otlpMetricsPath, bytes.NewReader(metricPayload))
	otlpMetricResp, err := plane.DoPeerHTTP(context.Background(), addr, cliTLS, otlpMetricReq)
	if err != nil {
		t.Fatalf("POST %s: %v", otlpMetricsPath, err)
	}
	_ = otlpMetricResp.Body.Close()
	if otlpMetricResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST %s status = %d, want 202", otlpMetricsPath, otlpMetricResp.StatusCode)
	}

	// 5. Prometheus /metrics and /v1/o11y/metrics/prometheus reachable over the SAME ZAP listener.
	for _, p := range []string{rootMetricsPromURL, metricsPromPath} {
		req, _ := http.NewRequest(http.MethodGet, "https://"+addr+p, nil)
		resp, err := plane.DoPeerHTTP(context.Background(), addr, cliTLS, req)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "cloud_up 1") {
			t.Fatalf("GET %s = (%d, %q), want (200, contains cloud_up 1)", p, resp.StatusCode, string(body))
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := len(spanRows) >= 3 && len(logRows) >= 1 && metricCount >= 2
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(spanRows) != 3 {
		t.Fatalf("spanRows = %d, want 3 (2 ZAP msg_type + 1 OTLP-over-ZAP)", len(spanRows))
	}
	if spanRows[0][0] != platformOrg || attrsOf(spanRows[0])[senderAttr] != "mesh" {
		t.Fatalf("first span row = org:%v sender:%v, want org:%q sender:\"mesh\"",
			spanRows[0][0], attrsOf(spanRows[0])[senderAttr], platformOrg)
	}
	if spanRows[1][0] != "lux" {
		t.Fatalf("second span row org = %v, want lux", spanRows[1][0])
	}
	if len(logRows) != 1 || logRows[0][0] != platformOrg {
		t.Fatalf("logRows = %d, want 1 under %q", len(logRows), platformOrg)
	}
	if metricCount != 2 {
		t.Fatalf("metricCount = %d, want 2 (1 ZAP msg_type + 1 OTLP-over-ZAP)", metricCount)
	}
}
