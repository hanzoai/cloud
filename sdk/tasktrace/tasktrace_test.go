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

package tasktrace

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestSanitize(t *testing.T) {
	valid := []string{
		"task_0123456789abcdef",
		"run_abc-123",
		"550e8400-e29b-41d4-a716-446655440000",
		"org:task/42.v1",
		"  task_trimmed  ",
		strings.Repeat("a", MaxTaskIDLen),
	}
	for _, in := range valid {
		got := Sanitize(in)
		want := strings.TrimSpace(in)
		if got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}

	invalid := []string{
		"",
		"   ",
		strings.Repeat("a", MaxTaskIDLen+1),
		"task\r\nX-Org-Id: evil",
		"task\ninjected",
		"task with spaces",
		"task,baggage=injected",
		"task;prop=1",
		"task=val",
		"task\x00null",
		"task\"quote",
	}
	for _, in := range invalid {
		if got := Sanitize(in); got != "" {
			t.Errorf("Sanitize(%q) = %q, want empty (rejected)", in, got)
		}
	}
}

func TestWithTaskIDAndEnsureTaskID(t *testing.T) {
	if got := TaskID(nil); got != "" {
		t.Fatalf("TaskID(nil) = %q, want empty", got)
	}
	if got := TaskID(context.Background()); got != "" {
		t.Fatalf("TaskID(bg) = %q, want empty", got)
	}

	// Mutable byte slice backing string: WithTaskID must clone so mutating the
	// caller's buffer never corrupts retained context state.
	buf := []byte("task_owned_01")
	ctx := WithTaskID(context.Background(), string(buf))
	copy(buf, "XXXXXXXXXXXXX")
	if got := TaskID(ctx); got != "task_owned_01" {
		t.Fatalf("TaskID after source buffer mutation = %q, want task_owned_01", got)
	}

	// EnsureTaskID must preserve an outer task id rather than overwriting it.
	ctx2 := EnsureTaskID(ctx, "run_inner_99")
	if got := TaskID(ctx2); got != "task_owned_01" {
		t.Fatalf("EnsureTaskID overwrote outer task id: got %q, want task_owned_01", got)
	}
	// When no outer id exists, EnsureTaskID binds the fallback.
	ctx3 := EnsureTaskID(context.Background(), "run_inner_99")
	if got := TaskID(ctx3); got != "run_inner_99" {
		t.Fatalf("EnsureTaskID on empty ctx = %q, want run_inner_99", got)
	}
	// Invalid task id leaves ctx unchanged.
	ctx4 := WithTaskID(ctx, "bad\r\nid")
	if got := TaskID(ctx4); got != "task_owned_01" {
		t.Fatalf("invalid WithTaskID altered existing id: got %q", got)
	}
}

func TestTaskIDReadsBaggageFallbackAndContextPrecedence(t *testing.T) {
	m, err := baggage.NewMember(BaggageKeyTaskID, "task_from_baggage")
	if err != nil {
		t.Fatal(err)
	}
	b, err := baggage.New(m)
	if err != nil {
		t.Fatal(err)
	}
	bctx := baggage.ContextWithBaggage(context.Background(), b)
	if got := TaskID(bctx); got != "task_from_baggage" {
		t.Fatalf("TaskID from baggage = %q, want task_from_baggage", got)
	}
	explicit := WithTaskID(bctx, "task_explicit")
	if got := TaskID(explicit); got != "task_explicit" {
		t.Fatalf("explicit TaskID = %q, want task_explicit", got)
	}
}

func TestInjectExtractAndTraceparentRoundTrip(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	ctx := WithTaskID(context.Background(), "task_wire_42")
	ctx, parent := tp.Tracer("test").Start(ctx, "parent")
	defer parent.End()

	tpHeader := Traceparent(ctx)
	if tpHeader == "" {
		t.Fatal("Traceparent returned empty for valid span")
	}
	if !strings.HasPrefix(tpHeader, "00-"+parent.SpanContext().TraceID().String()+"-"+parent.SpanContext().SpanID().String()+"-") {
		t.Fatalf("unexpected traceparent format: %q", tpHeader)
	}
	if got := Traceparent(context.Background()); got != "" {
		t.Fatalf("Traceparent(bg) = %q, want empty", got)
	}

	headers := map[string]string{}
	Inject(ctx, func(k, v string) { headers[strings.ToLower(k)] = v })
	if headers["traceparent"] != tpHeader {
		t.Fatalf("injected traceparent = %q, want %q", headers["traceparent"], tpHeader)
	}
	if headers[strings.ToLower(HeaderTaskID)] != "task_wire_42" {
		t.Fatalf("injected %s = %q, want task_wire_42", HeaderTaskID, headers[strings.ToLower(HeaderTaskID)])
	}
	if headers["baggage"] != BaggageKeyTaskID+"=task_wire_42" {
		t.Fatalf("injected baggage = %q, want %s=task_wire_42", headers["baggage"], BaggageKeyTaskID)
	}

	// Standard OTel receivers that only read W3C traceparent+baggage (no
	// proprietary X-Hanzo-Task-Id header) still recover hanzo.task_id.
	otelOnly := map[string]string{
		"traceparent": headers["traceparent"],
		"baggage":     headers["baggage"],
	}
	exOtel := Extract(context.Background(), func(k string) string { return otelOnly[strings.ToLower(k)] })
	if got := TaskID(exOtel); got != "task_wire_42" {
		t.Fatalf("W3C baggage-only round-trip TaskID = %q, want task_wire_42", got)
	}

	// Inject drops non-allowlisted W3C baggage members (env, secret, etc.) and
	// emits ONLY the allowlisted hanzo.task_id updated to the authoritative value.
	mEnv, _ := baggage.NewMember("env", "prod")
	mSecret, _ := baggage.NewMember("secret", "do-not-leak")
	mStale, _ := baggage.NewMember(BaggageKeyTaskID, "task_stale")
	bExist, _ := baggage.New(mEnv, mSecret, mStale)
	ctxMerged := WithTaskID(baggage.ContextWithBaggage(ctx, bExist), "task_fresh_9")
	mergedHdrs := map[string]string{}
	Inject(ctxMerged, func(k, v string) { mergedHdrs[strings.ToLower(k)] = v })
	if mergedHdrs["baggage"] != BaggageKeyTaskID+"=task_fresh_9" {
		t.Fatalf("Inject leaked non-allowlisted baggage: got %q, want %q", mergedHdrs["baggage"], BaggageKeyTaskID+"=task_fresh_9")
	}
	exMerged := Extract(context.Background(), func(k string) string { return mergedHdrs[strings.ToLower(k)] })
	if got := TaskID(exMerged); got != "task_fresh_9" {
		t.Fatalf("merged baggage TaskID = %q, want task_fresh_9", got)
	}
	if got := baggage.FromContext(exMerged).Member("env").Value(); got != "" {
		t.Fatalf("merged baggage retained disallowed env member: got %q, want empty", got)
	}
	if got := baggage.FromContext(exMerged).Member("secret").Value(); got != "" {
		t.Fatalf("merged baggage retained disallowed secret member: got %q, want empty", got)
	}
	if got := baggage.FromContext(exMerged).Member(BaggageKeyTaskID).Value(); got != "task_fresh_9" {
		t.Fatalf("merged baggage kept stale %s=%q, want task_fresh_9", BaggageKeyTaskID, got)
	}

	extracted := Extract(context.Background(), func(k string) string { return headers[strings.ToLower(k)] })
	if got := TaskID(extracted); got != "task_wire_42" {
		t.Fatalf("extracted TaskID = %q, want task_wire_42", got)
	}
	sc := trace.SpanContextFromContext(extracted)
	if !sc.IsValid() || sc.TraceID() != parent.SpanContext().TraceID() || sc.SpanID() != parent.SpanContext().SpanID() {
		t.Fatalf("extracted SpanContext = %+v, want parent %+v", sc, parent.SpanContext())
	}

	// Baggage-only extraction fallback when X-Hanzo-Task-Id is absent.
	bagOnly := map[string]string{
		"traceparent": tpHeader,
		"baggage":     "hanzo.task_id=task_bag_7",
	}
	exBag := Extract(context.Background(), func(k string) string { return bagOnly[strings.ToLower(k)] })
	if got := TaskID(exBag); got != "task_bag_7" {
		t.Fatalf("baggage-extracted TaskID = %q, want task_bag_7", got)
	}

	// Malformed header is rejected rather than stamped.
	malformed := map[string]string{
		strings.ToLower(HeaderTaskID): "task_1\r\nEvil: 1",
	}
	exBad := Extract(context.Background(), func(k string) string { return malformed[strings.ToLower(k)] })
	if got := TaskID(exBad); got != "" {
		t.Fatalf("malformed header produced TaskID %q, want empty", got)
	}
}

func TestExtractIfMissingPreservesActiveLocalSpan(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	// Caller creates a remote parent span and serializes its traceparent.
	callerCtx, remoteParent := tp.Tracer("caller").Start(context.Background(), "caller")
	wire := map[string]string{}
	Inject(WithTaskID(callerCtx, "task_wire_77"), func(k, v string) { wire[strings.ToLower(k)] = v })
	remoteParent.End()

	// Server middleware extracts remoteParent and starts a local server span.
	extracted := Extract(context.Background(), func(k string) string { return wire[strings.ToLower(k)] })
	serverCtx, serverSpan := tp.Tracer("server").Start(extracted, "POST /v1/mcp")
	defer serverSpan.End()

	// Handler calls ExtractIfMissing with the SAME inbound headers: it MUST keep
	// serverSpan active (not clobber it back to remoteParent).
	kept := ExtractIfMissing(serverCtx, func(k string) string { return wire[strings.ToLower(k)] })
	sc := trace.SpanContextFromContext(kept)
	if sc.SpanID() != serverSpan.SpanContext().SpanID() {
		t.Fatalf("ExtractIfMissing overwrote active local span: got %s, want %s", sc.SpanID(), serverSpan.SpanContext().SpanID())
	}
	if got := TaskID(kept); got != "task_wire_77" {
		t.Fatalf("ExtractIfMissing TaskID = %q, want task_wire_77", got)
	}

	// When serverSpan has no task id yet (e.g. task id only in MCP _meta baggage),
	// ExtractIfMissing preserves serverSpan AND fills the missing task id.
	bareServerCtx, bareSpan := tp.Tracer("server").Start(context.Background(), "bare.server")
	defer bareSpan.End()
	metaOnly := map[string]string{
		"traceparent": wire["traceparent"],
		"baggage":     "hanzo.task_id=task_from_meta",
	}
	filled := ExtractIfMissing(bareServerCtx, func(k string) string { return metaOnly[strings.ToLower(k)] })
	if trace.SpanContextFromContext(filled).SpanID() != bareSpan.SpanContext().SpanID() {
		t.Fatal("ExtractIfMissing clobbered bare local server span")
	}
	if got := TaskID(filled); got != "task_from_meta" {
		t.Fatalf("ExtractIfMissing baggage fill = %q, want task_from_meta", got)
	}

	// When no local span exists (internal socket without middleware), ExtractIfMissing
	// extracts the remote traceparent and task id cleanly.
	direct := ExtractIfMissing(context.Background(), func(k string) string { return wire[strings.ToLower(k)] })
	if trace.SpanContextFromContext(direct).SpanID() != remoteParent.SpanContext().SpanID() {
		t.Fatal("ExtractIfMissing failed to extract remote parent onto empty context")
	}
	if got := TaskID(direct); got != "task_wire_77" {
		t.Fatalf("direct ExtractIfMissing TaskID = %q, want task_wire_77", got)
	}

	// When no local span exists BUT ctx already carries a task id, ExtractIfMissing
	// must extract the remote SpanContext while preserving the existing task id.
	preTagged := WithTaskID(context.Background(), "task_existing_88")
	preserved := ExtractIfMissing(preTagged, func(k string) string { return wire[strings.ToLower(k)] })
	if trace.SpanContextFromContext(preserved).SpanID() != remoteParent.SpanContext().SpanID() {
		t.Fatal("ExtractIfMissing failed to extract remote parent onto pre-tagged context")
	}
	if got := TaskID(preserved); got != "task_existing_88" {
		t.Fatalf("ExtractIfMissing overwrote existing TaskID: got %q, want task_existing_88", got)
	}

	// When both X-Hanzo-Task-Id and W3C baggage are present, X-Hanzo-Task-Id wins
	// and non-allowlisted baggage members (tier) are stripped.
	both := map[string]string{
		"traceparent":                 wire["traceparent"],
		strings.ToLower(HeaderTaskID): "task_header_wins",
		"baggage":                     "hanzo.task_id=task_bag_loses,tier=pro,secret=dropme",
	}
	exBoth := ExtractIfMissing(context.Background(), func(k string) string { return both[strings.ToLower(k)] })
	if got := TaskID(exBoth); got != "task_header_wins" {
		t.Fatalf("ExtractIfMissing precedence: got %q, want task_header_wins", got)
	}
	if got := baggage.FromContext(exBoth).Member("tier").Value(); got != "" {
		t.Fatalf("ExtractIfMissing retained disallowed baggage member tier: got %q, want empty", got)
	}
	if got := baggage.FromContext(exBoth).Member("secret").Value(); got != "" {
		t.Fatalf("ExtractIfMissing retained disallowed baggage member secret: got %q, want empty", got)
	}
	if got := baggage.FromContext(exBoth).Member(BaggageKeyTaskID).Value(); got != "task_header_wins" {
		t.Fatalf("ExtractIfMissing allowlisted baggage = %q, want task_header_wins", got)
	}
}

func TestDetachPreservesTraceAndTaskWithoutCancellation(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	mExtra, _ := baggage.NewMember("tenant_tier", "enterprise")
	bExtra, _ := baggage.New(mExtra)
	parentCtx, cancel := context.WithCancel(baggage.ContextWithBaggage(WithTaskID(context.Background(), "task_detached_1"), bExtra))
	parentCtx, root := tp.Tracer("test").Start(parentCtx, "root")
	detached := Detach(context.Background(), parentCtx)
	cancel()
	root.End()

	if detached.Err() != nil {
		t.Fatalf("detached ctx inherited cancellation: %v", detached.Err())
	}
	if got := TaskID(detached); got != "task_detached_1" {
		t.Fatalf("detached TaskID = %q, want task_detached_1", got)
	}
	if got := baggage.FromContext(detached).Member("tenant_tier").Value(); got != "" {
		t.Fatalf("Detach leaked disallowed baggage tenant_tier: got %q, want empty", got)
	}
	if got := baggage.FromContext(detached).Member(BaggageKeyTaskID).Value(); got != "task_detached_1" {
		t.Fatalf("Detach allowlisted baggage = %q, want task_detached_1", got)
	}
	_, child := tp.Tracer("test").Start(detached, "detached.child")
	Stamp(detached, child)
	child.End()

	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("spans = %d, want 2", len(ended))
	}
	if ended[1].SpanContext().TraceID() != ended[0].SpanContext().TraceID() {
		t.Fatalf("detached child trace %s != root trace %s", ended[1].SpanContext().TraceID(), ended[0].SpanContext().TraceID())
	}
	if ended[1].Parent().SpanID() != ended[0].SpanContext().SpanID() {
		t.Fatalf("detached child parent %s != root span %s", ended[1].Parent().SpanID(), ended[0].SpanContext().SpanID())
	}
}

func TestStampZeroAllocsWhenTracingDisabled(t *testing.T) {
	tp := noop.NewTracerProvider()
	ctx := WithTaskID(context.Background(), "task_noop")
	_, span := tp.Tracer("noop").Start(ctx, "op")
	defer span.End()

	allocs := testing.AllocsPerRun(200, func() {
		Stamp(ctx, span, "fallback_id")
	})
	if allocs != 0 {
		t.Fatalf("Stamp allocated %.1f times on non-recording span, want 0", allocs)
	}
}

func TestStampOmitsEmptyTaskID(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	_, span := tp.Tracer("test").Start(context.Background(), "bare")
	Stamp(context.Background(), span, "", "   ", "bad\nid")
	span.End()

	for _, kv := range sr.Ended()[0].Attributes() {
		if string(kv.Key) == AttrTaskID {
			t.Fatalf("empty/invalid task id still stamped %s=%q", AttrTaskID, kv.Value.Emit())
		}
	}
}

func TestTrustBoundary_PublicIngressAndHostClassification(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	// Public ingress with caller traceparent, untrusted tracestate, disallowed
	// baggage, and caller-chosen X-Hanzo-Task-Id.
	hdrs := map[string]string{
		"traceparent":                 "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"tracestate":                  "vendor=secret_state",
		"baggage":                     "secret=sk_live_123,tenant=evil,hanzo.task_id=caller_bag_id",
		strings.ToLower(HeaderTaskID): "caller_hdr_id",
	}
	pubCtx := ExtractPublicIngress(context.Background(), func(k string) string { return hdrs[strings.ToLower(k)] })

	// Trace continuity via traceparent is preserved, while caller tracestate is stripped.
	sc := trace.SpanContextFromContext(pubCtx)
	if !sc.IsValid() || sc.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("public ingress lost traceparent continuity: %+v", sc)
	}
	if sc.TraceState().Len() != 0 {
		t.Fatalf("public ingress retained untrusted tracestate: %v", sc.TraceState())
	}
	// All caller baggage is dropped.
	if baggage.FromContext(pubCtx).Len() != 0 {
		t.Fatalf("public ingress retained caller baggage: %v", baggage.FromContext(pubCtx))
	}
	// Caller correlation id is downgraded strictly to ExternalCorrelationID — NEVER TaskID.
	if got := TaskID(pubCtx); got != "" {
		t.Fatalf("public ingress promoted caller header to authoritative TaskID=%q, want empty", got)
	}
	if got := ExternalCorrelationID(pubCtx); got != "caller_hdr_id" {
		t.Fatalf("public ingress ExternalCorrelationID=%q, want caller_hdr_id", got)
	}

	// EnsureTaskID binds the server-generated canonical id without being blocked
	// by the untrusted external correlation label.
	bound := EnsureTaskID(pubCtx, "run_server_canonical_1")
	if got := TaskID(bound); got != "run_server_canonical_1" {
		t.Fatalf("EnsureTaskID = %q, want run_server_canonical_1", got)
	}
	if got := ExternalCorrelationID(bound); got != "caller_hdr_id" {
		t.Fatalf("ExternalCorrelationID lost after EnsureTaskID: %q", got)
	}

	// Span stamps canonical hanzo.task_id and untrusted hanzo.external_correlation_id separately.
	_, sp := tp.Tracer("test").Start(bound, "op")
	Stamp(bound, sp)
	sp.End()
	attrs := map[string]string{}
	for _, kv := range sr.Ended()[0].Attributes() {
		attrs[string(kv.Key)] = kv.Value.AsString()
	}
	if attrs[AttrTaskID] != "run_server_canonical_1" {
		t.Fatalf("span %s = %q, want run_server_canonical_1", AttrTaskID, attrs[AttrTaskID])
	}
	if attrs[AttrExternalCorrelationID] != "caller_hdr_id" {
		t.Fatalf("span %s = %q, want caller_hdr_id", AttrExternalCorrelationID, attrs[AttrExternalCorrelationID])
	}

	// InjectRemote emits nothing; StripHeaders clears all 4 telemetry headers.
	remote := map[string]string{
		"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"tracestate":  "k=v",
		"baggage":     "secret=1",
		HeaderTaskID:  "run_server_canonical_1",
	}
	StripHeaders(func(k string) { delete(remote, k) })
	InjectRemote(bound, func(k, v string) { remote[k] = v })
	if len(remote) != 0 {
		t.Fatalf("StripHeaders + InjectRemote left headers: %v", remote)
	}

	// Host classification fails closed for external destinations.
	for _, internal := range []string{"127.0.0.1", "::1", "localhost", "api.localhost", "ai.hanzo.svc", "ai.hanzo.svc.cluster.local", "ai.internal"} {
		if !IsInternalHost(internal) {
			t.Errorf("IsInternalHost(%q) = false, want true", internal)
		}
	}
	for _, external := range []string{"", "api.openai.com", "api.hanzo.ai", "example.com", "8.8.8.8", "10.0.0.5"} {
		if IsInternalHost(external) {
			t.Errorf("IsInternalHost(%q) = true, want false", external)
		}
	}
}

func BenchmarkStamp_TracingOff(b *testing.B) {
	tp := noop.NewTracerProvider()
	ctx := WithTaskID(context.Background(), "task_bench_off")
	_, span := tp.Tracer("bench").Start(ctx, "op")
	defer span.End()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		Stamp(ctx, span)
	}
}

func BenchmarkStamp_TracingOn(b *testing.B) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	ctx := WithTaskID(context.Background(), "task_bench_on")
	tr := tp.Tracer("bench")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, span := tr.Start(ctx, "op")
		Stamp(ctx, span)
		span.End()
	}
}

func BenchmarkInjectExtract_RoundTrip(b *testing.B) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	ctx := WithTaskID(context.Background(), "task_bench_wire")
	ctx, span := tp.Tracer("bench").Start(ctx, "root")
	defer span.End()
	hdrs := make(map[string]string, 4)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		clear(hdrs)
		Inject(ctx, func(k, v string) { hdrs[k] = v })
		_ = Extract(context.Background(), func(k string) string { return hdrs[k] })
	}
}
