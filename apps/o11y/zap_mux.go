// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/valyala/fasthttp"
	"go.opentelemetry.io/otel/attribute"
	zaplogreceiver "hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	zapreceiver "hanzo.ai/o11y/pkg/zapreceiver"
	luxlog "lux.network/log"
	luxmetric "lux.network/metric"
	zaplib "lux.network/zap"

	"hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/plane"
)

const (
	// O11yZAPAddrEnv opts into a legacy standalone :4318 o11y ZAP log listener.
	// Empty by default so o11y ZAP telemetry multiplexes on the primary :9653
	// Pure-PQ mTLS 1.3 ZAP listener.
	O11yZAPAddrEnv = "O11Y_ZAP_ADDR"

	// O11yOTLPListenEnv opts into a legacy standalone :4317 o11y span/OTLP
	// listener. Empty by default so spans multiplex on the primary :9653 ZAP
	// listener and /v1/o11y/otlp/* ZAP routes.
	O11yOTLPListenEnv = "O11Y_OTLP_LISTEN"

	otlpTracesPath     = "/v1/o11y/otlp/v1/traces"
	otlpLogsPath       = "/v1/o11y/otlp/v1/logs"
	otlpMetricsPath    = "/v1/o11y/otlp/v1/metrics"
	metricsPromPath    = "/v1/o11y/metrics/prometheus"
	rootMetricsPromURL = "/metrics"
)

var errInvalidZAPFrame = errors.New("o11y zap mux: invalid typed ZAP frame")

// planeSpanTCPListen returns the optional legacy standalone span TCP listener
// address, defaulting to "" (disabled — multiplexed onto :9653).
func planeSpanTCPListen() string {
	v := strings.TrimSpace(env.First(O11yOTLPListenEnv, "O11Y_SPANS_ZAP_LISTEN"))
	if env.DisabledValue(v) {
		return ""
	}
	return v
}

// planeLogTCPListen returns the optional legacy standalone log TCP listener
// address, defaulting to "" (disabled — multiplexed onto :9653).
func planeLogTCPListen() string {
	v := strings.TrimSpace(env.First(O11yZAPAddrEnv, "O11Y_LOGS_ZAP_LISTEN"))
	if env.DisabledValue(v) {
		return ""
	}
	return v
}

// registerZAPMux registers span and log ZAP msg_type handlers plus ZAP-routed
// OTLP ingest and Prometheus /metrics exposition directly on the primary :9653
// Pure-PQ mTLS 1.3 ZAP server dispatcher.
func (ps *planeSink) registerZAPMux(log luxlog.Logger, id Identify) {
	spanWrite := func(ctx context.Context, rows [][]any) error {
		return ps.insertSpans(ctx, log, rows)
	}
	onSpanMsg := func(ctx context.Context, meta plane.ZAPMsgContext, msg *zaplib.Message) (*zaplib.Message, error) {
		batch, err := decodeSpanZAPMsg(msg)
		if err != nil {
			log.Warn("o11y zap mux: decode span batch", "from", meta.PeerID, "err", err)
			return nil, nil
		}
		who := senderNetwork
		if meta.PQMTLS {
			who = senderMesh
		}
		if err := spanHandler(who, id, spanWrite)(ctx, batch); err != nil {
			log.Warn("o11y zap mux: ingest span batch", "from", meta.PeerID, "spans", len(batch.Spans), "err", err)
		}
		return nil, nil
	}
	onLogMsg := func(ctx context.Context, meta plane.ZAPMsgContext, msg *zaplib.Message) (*zaplib.Message, error) {
		batch, err := decodeLogZAPMsg(msg)
		if err != nil {
			log.Warn("o11y zap mux: decode log batch", "from", meta.PeerID, "err", err)
			return nil, nil
		}
		who := senderNetwork
		if meta.PQMTLS {
			who = senderMesh
		}
		if err := ps.logHandler(log, who, id)(ctx, batch); err != nil {
			log.Warn("o11y zap mux: ingest log batch", "from", meta.PeerID, "records", len(batch.Records), "err", err)
		}
		return nil, nil
	}

	plane.RegisterZAPHandler(zapreceiver.MsgSpanBatch, onSpanMsg)
	plane.RegisterZAPHandler(zapreceiver.MsgSpanBatchBinary, onSpanMsg)
	plane.RegisterZAPHandler(zaplogreceiver.MsgLogBatch, onLogMsg)
	plane.RegisterZAPHandler(zaplogreceiver.MsgLogBatchBinary, onLogMsg)

	plane.RegisterZAPRoute(fasthttp.MethodPost, otlpTracesPath, func(ctx *fasthttp.RequestCtx) {
		var batch zapreceiver.SpanBatch
		if err := json.Unmarshal(ctx.PostBody(), &batch); err != nil {
			ctx.SetStatusCode(fasthttp.StatusBadRequest)
			ctx.SetBodyString("invalid span batch json")
			return
		}
		if err := spanHandler(senderMesh, id, spanWrite)(ctx, &batch); err != nil {
			ctx.SetStatusCode(fasthttp.StatusForbidden)
			ctx.SetBodyString(err.Error())
			return
		}
		ctx.SetStatusCode(fasthttp.StatusAccepted)
	})
	plane.RegisterZAPRoute(fasthttp.MethodPost, otlpLogsPath, func(ctx *fasthttp.RequestCtx) {
		var batch zaplogreceiver.LogBatch
		if err := json.Unmarshal(ctx.PostBody(), &batch); err != nil {
			ctx.SetStatusCode(fasthttp.StatusBadRequest)
			ctx.SetBodyString("invalid log batch json")
			return
		}
		if err := ps.logHandler(log, senderMesh, id)(ctx, &batch); err != nil {
			ctx.SetStatusCode(fasthttp.StatusForbidden)
			ctx.SetBodyString(err.Error())
			return
		}
		ctx.SetStatusCode(fasthttp.StatusAccepted)
	})
	promHandler := serveZAPPrometheusMetrics
	plane.RegisterZAPRoute(fasthttp.MethodGet, metricsPromPath, promHandler)
	plane.RegisterZAPRoute(fasthttp.MethodGet, rootMetricsPromURL, promHandler)

	ps.stops = append(ps.stops, func() {
		plane.RegisterZAPHandler(zapreceiver.MsgSpanBatch, nil)
		plane.RegisterZAPHandler(zapreceiver.MsgSpanBatchBinary, nil)
		plane.RegisterZAPHandler(zaplogreceiver.MsgLogBatch, nil)
		plane.RegisterZAPHandler(zaplogreceiver.MsgLogBatchBinary, nil)
		plane.RegisterZAPRoute(fasthttp.MethodPost, otlpTracesPath, nil)
		plane.RegisterZAPRoute(fasthttp.MethodPost, otlpLogsPath, nil)
		plane.RegisterZAPRoute(fasthttp.MethodGet, metricsPromPath, nil)
		plane.RegisterZAPRoute(fasthttp.MethodGet, rootMetricsPromURL, nil)
	})
}

func registerMetricsZAPMux(buf *metricBuffer, log luxlog.Logger) {
	if buf == nil {
		return
	}
	onMetricMsg := func(ctx context.Context, meta plane.ZAPMsgContext, msg *zaplib.Message) (*zaplib.Message, error) {
		batch, err := decodeMetricZAPMsg(msg)
		if err != nil {
			log.Warn("o11y zap mux: decode metric batch", "from", meta.PeerID, "err", err)
			return nil, nil
		}
		if err := buf.add(ctx, batch); err != nil {
			log.Warn("o11y zap mux: ingest metric batch", "from", meta.PeerID, "app", batch.AppName, "err", err)
		}
		return nil, nil
	}
	plane.RegisterZAPHandler(zapmetricreceiver.MsgMetricBatch, onMetricMsg)
	plane.RegisterZAPHandler(zapmetricreceiver.MsgMetricBatchBinary, onMetricMsg)
	plane.RegisterZAPRoute(fasthttp.MethodPost, otlpMetricsPath, func(ctx *fasthttp.RequestCtx) {
		var batch zapmetricreceiver.MetricBatch
		if err := json.Unmarshal(ctx.PostBody(), &batch); err != nil {
			ctx.SetStatusCode(fasthttp.StatusBadRequest)
			ctx.SetBodyString("invalid metric batch json")
			return
		}
		if err := buf.add(ctx, &batch); err != nil {
			ctx.SetStatusCode(fasthttp.StatusInternalServerError)
			ctx.SetBodyString(err.Error())
			return
		}
		ctx.SetStatusCode(fasthttp.StatusAccepted)
	})
}

func unregisterMetricsZAPMux() {
	plane.RegisterZAPHandler(zapmetricreceiver.MsgMetricBatch, nil)
	plane.RegisterZAPHandler(zapmetricreceiver.MsgMetricBatchBinary, nil)
	plane.RegisterZAPRoute(fasthttp.MethodPost, otlpMetricsPath, nil)
}

func serveZAPPrometheusMetrics(ctx *fasthttp.RequestCtx) {
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.Response.Header.Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var sb strings.Builder
	sb.WriteString("# HELP cloud_up 1 if the process is serving.\n# TYPE cloud_up gauge\ncloud_up 1\n")
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	fams, _ := host.ReadMetrics(rctx)
	cancel()
	for _, f := range fams {
		if f == nil || f.Name == "" || len(f.Metrics) == 0 {
			continue
		}
		promType := "gauge"
		switch f.Type {
		case luxmetric.MetricTypeCounter:
			promType = "counter"
		case luxmetric.MetricTypeHistogram:
			promType = "histogram"
		}
		if f.Help != "" {
			sb.WriteString("# HELP ")
			sb.WriteString(f.Name)
			sb.WriteByte(' ')
			sb.WriteString(strings.ReplaceAll(f.Help, "\n", " "))
			sb.WriteByte('\n')
		}
		sb.WriteString("# TYPE ")
		sb.WriteString(f.Name)
		sb.WriteByte(' ')
		sb.WriteString(promType)
		sb.WriteByte('\n')
		for _, m := range f.Metrics {
			lbl := formatPromLabels(m.Labels)
			if promType == "histogram" {
				sb.WriteString(f.Name)
				sb.WriteString("_count")
				sb.WriteString(lbl)
				sb.WriteByte(' ')
				sb.WriteString(strconv.FormatUint(m.Value.SampleCount, 10))
				sb.WriteByte('\n')
				sb.WriteString(f.Name)
				sb.WriteString("_sum")
				sb.WriteString(lbl)
				sb.WriteByte(' ')
				sb.WriteString(strconv.FormatFloat(m.Value.SampleSum, 'g', -1, 64))
				sb.WriteByte('\n')
				continue
			}
			sb.WriteString(f.Name)
			sb.WriteString(lbl)
			sb.WriteByte(' ')
			sb.WriteString(strconv.FormatFloat(m.Value.Value, 'g', -1, 64))
			sb.WriteByte('\n')
		}
	}
	ctx.SetBodyString(sb.String())
}

func formatPromLabels(labels []luxmetric.LabelPair) string {
	if len(labels) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteByte('{')
	for i, l := range labels {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(l.Name)
		sb.WriteString(`="`)
		sb.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(l.Value))
		sb.WriteByte('"')
	}
	sb.WriteByte('}')
	return sb.String()
}

// ── ZAP wire decoders (bit-identical to hanzo.ai/o11y/pkg/zap*receiver) ───

type muxWireDecoder struct {
	budget int
	err    error
}

func (d *muxWireDecoder) take(n int) bool {
	if n < 0 || d.budget < n || d.err != nil {
		d.err = errInvalidZAPFrame
		return false
	}
	d.budget -= n
	return true
}

func (d *muxWireDecoder) text(o zaplib.Object, off int) string {
	s := o.Text(off)
	if uint32(len(s)) != o.Uint32(off+4) || !d.take(len(s)) {
		d.err = errInvalidZAPFrame
		return ""
	}
	return strings.Clone(s)
}

func (d *muxWireDecoder) list(o zaplib.Object, off, width int) zaplib.List {
	l := o.ListStride(off, 4)
	if uint32(l.Len()) != o.Uint32(off+4) || l.Len() > d.budget/(4+width) || !d.take(l.Len()*(4+width)) {
		d.err = errInvalidZAPFrame
		return zaplib.List{}
	}
	return l
}

func (d *muxWireDecoder) row(l zaplib.List, i, width int) zaplib.Object {
	o := l.ObjectPtr(i)
	if o.IsNull() || o.Offset() > o.Message().Size()-width {
		d.err = errInvalidZAPFrame
		return zaplib.Object{}
	}
	return o
}

func (d *muxWireDecoder) pairs(o zaplib.Object, off int) map[string]string {
	l := d.list(o, off, 16)
	if l.Len() == 0 {
		return nil
	}
	m := make(map[string]string, l.Len())
	for i := range l.Len() {
		p := d.row(l, i, 16)
		if d.err != nil {
			return nil
		}
		k, v := d.text(p, 0), d.text(p, 8)
		m[k] = v
	}
	return m
}

func (d *muxWireDecoder) vector(o zaplib.Object, stride int) zaplib.List {
	l := o.ListStride(16, uint32(stride))
	if uint32(l.Len()) != o.Uint32(20) || l.Len() > d.budget/stride || !d.take(l.Len()*stride) {
		d.err = errInvalidZAPFrame
		return zaplib.List{}
	}
	return l
}

func (d *muxWireDecoder) attrValue(o zaplib.Object, depth int) attribute.Value {
	if depth > 16 || d.err != nil {
		d.err = errInvalidZAPFrame
		return attribute.Value{}
	}
	switch attribute.Type(o.Uint8(8)) {
	case attribute.EMPTY:
		return attribute.Value{}
	case attribute.BOOL:
		if o.Uint8(16) > 1 {
			d.err = errInvalidZAPFrame
		}
		return attribute.BoolValue(o.Bool(16))
	case attribute.INT64:
		return attribute.Int64Value(o.Int64(16))
	case attribute.FLOAT64:
		return attribute.Float64Value(o.Float64(16))
	case attribute.STRING:
		return attribute.StringValue(d.text(o, 16))
	case attribute.BYTESLICE:
		data := o.Bytes(16)
		if uint32(len(data)) != o.Uint32(20) || !d.take(len(data)) {
			d.err = errInvalidZAPFrame
			return attribute.Value{}
		}
		return attribute.ByteSliceValue(data)
	case attribute.BOOLSLICE:
		l := d.vector(o, 1)
		v := make([]bool, l.Len())
		for i := range v {
			b := l.Uint8(i)
			if b > 1 {
				d.err = errInvalidZAPFrame
				return attribute.Value{}
			}
			v[i] = b == 1
		}
		return attribute.BoolSliceValue(v)
	case attribute.INT64SLICE:
		l := d.vector(o, 8)
		v := make([]int64, l.Len())
		for i := range v {
			v[i] = int64(l.Uint64(i))
		}
		return attribute.Int64SliceValue(v)
	case attribute.FLOAT64SLICE:
		l := d.vector(o, 8)
		v := make([]float64, l.Len())
		for i := range v {
			v[i] = math.Float64frombits(l.Uint64(i))
		}
		return attribute.Float64SliceValue(v)
	case attribute.STRINGSLICE:
		l := d.list(o, 16, 8)
		v := make([]string, l.Len())
		for i := range v {
			row := d.row(l, i, 8)
			if d.err != nil {
				return attribute.Value{}
			}
			v[i] = d.text(row, 0)
		}
		return attribute.StringSliceValue(v)
	case attribute.SLICE:
		l := d.list(o, 16, 24)
		v := make([]attribute.Value, l.Len())
		for i := range v {
			row := d.row(l, i, 24)
			if d.err != nil {
				return attribute.Value{}
			}
			v[i] = d.attrValue(row, depth+1)
		}
		return attribute.SliceValue(v...)
	default:
		d.err = errInvalidZAPFrame
		return attribute.Value{}
	}
}

func (d *muxWireDecoder) attrs(o zaplib.Object, off int, resource map[string]string) map[string]any {
	l := d.list(o, off, 24)
	if l.Len() == 0 {
		return nil
	}
	out := make(map[string]any, l.Len())
	for i := range l.Len() {
		row := d.row(l, i, 24)
		if d.err != nil {
			return nil
		}
		k := d.text(row, 0)
		v := d.attrValue(row, 0)
		if d.err != nil {
			return nil
		}
		out[k] = v.AsInterface()
		if resource != nil {
			resource[k] = v.Emit()
		}
	}
	return out
}

func decodeSpanZAPMsg(m *zaplib.Message) (*zapreceiver.SpanBatch, error) {
	if m == nil {
		return nil, errInvalidZAPFrame
	}
	var b zapreceiver.SpanBatch
	switch m.Flags() >> 8 {
	case zapreceiver.MsgSpanBatch:
		if err := json.Unmarshal(m.Root().Bytes(0), &b); err != nil {
			return nil, err
		}
		return &b, nil
	case zapreceiver.MsgSpanBatchBinary:
		root := m.Root()
		if root.IsNull() || root.Offset() > m.Size()-40 || root.Uint32(0) != 1 {
			return nil, errInvalidZAPFrame
		}
		d := muxWireDecoder{budget: m.Size() - zaplib.HeaderSize - 40}
		b = zapreceiver.SpanBatch{AppName: d.text(root, 8), Version: d.text(root, 16), Resource: map[string]string{}}
		b.ResourceAttributes = d.attrs(root, 24, b.Resource)
		spans := d.list(root, 32, 96)
		b.Spans = make([]zapreceiver.Span, spans.Len())
		for i := range b.Spans {
			row := d.row(spans, i, 96)
			if d.err != nil {
				return nil, d.err
			}
			s := &b.Spans[i]
			s.TraceID = hex.EncodeToString(row.BytesFixedSlice(0, 16))
			s.SpanID = hex.EncodeToString(row.BytesFixedSlice(16, 8))
			if row.Uint64(24) != 0 {
				s.ParentSpanID = hex.EncodeToString(row.BytesFixedSlice(24, 8))
			}
			s.StartUnixNs = row.Int64(32)
			s.EndUnixNs = row.Int64(40)
			s.Name = d.text(row, 48)
			s.Kind = d.text(row, 56)
			s.Attributes = d.attrs(row, 64, nil)
			s.StatusCode = d.text(row, 80)
			s.StatusMsg = d.text(row, 88)
			events := d.list(row, 72, 24)
			if events.Len() != 0 {
				s.Events = make([]zapreceiver.SpanEvent, events.Len())
			}
			for j := range s.Events {
				e := d.row(events, j, 24)
				if d.err != nil {
					return nil, d.err
				}
				s.Events[j] = zapreceiver.SpanEvent{Name: d.text(e, 0), TimeUnixNs: e.Int64(8), Attributes: d.attrs(e, 16, nil)}
			}
		}
		if d.err != nil {
			return nil, d.err
		}
		return &b, nil
	default:
		return nil, fmt.Errorf("o11y zap mux: unexpected span msg_type 0x%02x", m.Flags()>>8)
	}
}

var muxLogRequestKeys = [...]string{
	"", "http.request.method", "url.path", "http.response.status_code", "http.route",
	"hanzo.org", "hanzo.user", "hanzo.request", "client.address", "duration_ms", "error",
}

func decodeLogZAPMsg(m *zaplib.Message) (*zaplogreceiver.LogBatch, error) {
	if m == nil {
		return nil, errInvalidZAPFrame
	}
	var out zaplogreceiver.LogBatch
	switch m.Flags() >> 8 {
	case zaplogreceiver.MsgLogBatch:
		if err := json.Unmarshal(m.Root().Bytes(0), &out); err != nil {
			return nil, err
		}
		return &out, nil
	case zaplogreceiver.MsgLogBatchBinary:
		root := m.Root()
		if root.IsNull() || root.Offset() > m.Size()-40 || root.Uint32(0) != 1 {
			return nil, errInvalidZAPFrame
		}
		d := muxWireDecoder{budget: m.Size() - zaplib.HeaderSize - 40}
		out = zaplogreceiver.LogBatch{AppName: d.text(root, 8), Version: d.text(root, 16), Resource: d.pairs(root, 24)}
		rows := d.list(root, 32, 72)
		if d.err != nil {
			return nil, d.err
		}
		out.Records = make([]zaplogreceiver.LogRecord, rows.Len())
		for i := range out.Records {
			row := d.row(rows, i, 72)
			if d.err != nil {
				return nil, d.err
			}
			r := &out.Records[i]
			r.TimeUnixNs = row.Int64(0)
			r.ObservedTimeUnixNs = row.Int64(8)
			r.Severity = int(row.Int64(16))
			if int64(r.Severity) != row.Int64(16) {
				return nil, errInvalidZAPFrame
			}
			r.SeverityText = d.text(row, 24)
			r.Body = d.text(row, 32)
			r.TraceID = d.text(row, 40)
			r.SpanID = d.text(row, 48)
			r.EventName = d.text(row, 56)
			attrs := d.list(row, 64, 24)
			if attrs.Len() > 0 {
				r.Attributes = make(map[string]any, attrs.Len())
			}
			for j := range attrs.Len() {
				a := d.row(attrs, j, 24)
				if d.err != nil {
					return nil, d.err
				}
				key := d.text(a, 0)
				if id := a.Uint32(12); id != 0 {
					if id >= uint32(len(muxLogRequestKeys)) || a.Uint64(0) != 0 {
						return nil, errInvalidZAPFrame
					}
					key = muxLogRequestKeys[id]
				}
				if _, dup := r.Attributes[key]; dup {
					return nil, errInvalidZAPFrame
				}
				var v any
				switch a.Uint32(8) {
				case 0:
				case 1:
					v = d.text(a, 16)
				case 2:
					if a.Uint64(16) > 1 {
						return nil, errInvalidZAPFrame
					}
					v = a.Uint64(16) == 1
				case 3:
					v = a.Int64(16)
				case 4:
					v = a.Uint64(16)
				case 5:
					f := a.Float64(16)
					if math.IsInf(f, 0) || math.IsNaN(f) {
						return nil, errInvalidZAPFrame
					}
					v = f
				default:
					return nil, errInvalidZAPFrame
				}
				r.Attributes[key] = v
			}
			if d.err != nil {
				return nil, d.err
			}
		}
		return &out, nil
	default:
		return nil, fmt.Errorf("o11y zap mux: unexpected log msg_type 0x%02x", m.Flags()>>8)
	}
}

func decodeMetricZAPMsg(m *zaplib.Message) (*zapmetricreceiver.MetricBatch, error) {
	if m == nil {
		return nil, errInvalidZAPFrame
	}
	var out zapmetricreceiver.MetricBatch
	switch m.Flags() >> 8 {
	case zapmetricreceiver.MsgMetricBatch:
		if err := json.Unmarshal(m.Root().Bytes(0), &out); err != nil {
			return nil, err
		}
		return &out, nil
	case zapmetricreceiver.MsgMetricBatchBinary:
		root := m.Root()
		if root.IsNull() || root.Offset() > m.Size()-48 || root.Uint32(0) != 1 {
			return nil, errInvalidZAPFrame
		}
		d := muxWireDecoder{budget: m.Size() - zaplib.HeaderSize - 48}
		out = zapmetricreceiver.MetricBatch{
			TimestampNs: root.Int64(8),
			AppName:     d.text(root, 16),
			Version:     d.text(root, 24),
			Resource:    d.pairs(root, 32),
		}
		families := d.list(root, 40, 32)
		out.Families = make([]zapmetricreceiver.MetricFamily, families.Len())
		for i := range out.Families {
			f := d.row(families, i, 32)
			if d.err != nil {
				return nil, d.err
			}
			family := &out.Families[i]
			family.Name = d.text(f, 0)
			family.Help = d.text(f, 8)
			family.Type = d.text(f, 16)
			switch family.Type {
			case "gauge", "counter", "summary", "histogram", "untyped":
			default:
				return nil, errInvalidZAPFrame
			}
			samples := d.list(f, 24, 40)
			family.Metrics = make([]zapmetricreceiver.Metric, samples.Len())
			for j := range family.Metrics {
				s := d.row(samples, j, 40)
				if d.err != nil {
					return nil, d.err
				}
				met := &family.Metrics[j]
				met.Labels = d.pairs(s, 0)
				points := d.list(s, 32, 16)
				switch family.Type {
				case "counter", "gauge", "untyped":
					if points.Len() != 0 {
						return nil, errInvalidZAPFrame
					}
					v := s.Float64(8)
					met.Value = &v
				case "histogram", "summary":
					count, sum := s.Uint64(16), s.Float64(24)
					met.SampleCount = &count
					met.SampleSum = &sum
					if points.Len() == 0 {
						continue
					}
					if family.Type == "histogram" {
						met.Buckets = make([]zapmetricreceiver.Bucket, points.Len())
					} else {
						met.Quantiles = make([]zapmetricreceiver.Quantile, points.Len())
					}
					for k := range points.Len() {
						p := d.row(points, k, 16)
						if d.err != nil {
							return nil, d.err
						}
						if family.Type == "histogram" {
							met.Buckets[k] = zapmetricreceiver.Bucket{UpperBound: p.Float64(0), CumulativeCount: p.Uint64(8)}
						} else {
							met.Quantiles[k] = zapmetricreceiver.Quantile{Quantile: p.Float64(0), Value: p.Float64(8)}
						}
					}
				}
			}
		}
		if d.err != nil {
			return nil, d.err
		}
		return &out, nil
	default:
		return nil, fmt.Errorf("o11y zap mux: unexpected metric msg_type 0x%02x", m.Flags()>>8)
	}
}
