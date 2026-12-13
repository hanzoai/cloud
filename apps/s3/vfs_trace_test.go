// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"hanzo.ai/cloud/sdk/tasktrace"
)

func TestS3VFSSpanStampsTaskIDAndTruncatesUTF8Safely(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	ctx := tasktrace.WithTaskID(context.Background(), "task_s3_001")
	ctx, root := tp.Tracer("test").Start(ctx, "root")
	longKey := "docs/" + strings.Repeat("日", 100) + ".bin"
	_, sp := startVFSSpan(ctx, "put", "acme", "artifacts", longKey)
	sp.End()
	root.End()

	var vfsSpan sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		if s.Name() == tasktrace.SpanVFS {
			vfsSpan = s
			break
		}
	}
	if vfsSpan == nil {
		t.Fatalf("no %q span emitted", tasktrace.SpanVFS)
	}
	if vfsSpan.SpanContext().TraceID() != root.SpanContext().TraceID() {
		t.Errorf("s3 vfs span trace %s != root %s", vfsSpan.SpanContext().TraceID(), root.SpanContext().TraceID())
	}
	attrs := map[string]string{}
	for _, kv := range vfsSpan.Attributes() {
		attrs[string(kv.Key)] = kv.Value.Emit()
	}
	if attrs[tasktrace.AttrTaskID] != "task_s3_001" {
		t.Errorf("%s = %q, want task_s3_001", tasktrace.AttrTaskID, attrs[tasktrace.AttrTaskID])
	}
	if attrs["hanzo.org"] != "acme" || attrs["hanzo.vfs.operation"] != "put" || attrs["hanzo.vfs.bucket"] != "artifacts" {
		t.Errorf("unexpected s3 vfs attrs: %+v", attrs)
	}
	if k := attrs["hanzo.vfs.key"]; len(k) > maxS3VFSKeyAttr || !utf8.ValidString(k) {
		t.Errorf("invalid truncated s3 key: len=%d valid=%v", len(k), utf8.ValidString(k))
	}
	if _, has := attrs["gen_ai.system"]; has {
		t.Error("s3 vfs span must not carry gen_ai.system")
	}

	// Tracing disabled: zero extra allocations above bare OTel noop Start.
	otel.SetTracerProvider(noop.NewTracerProvider())
	base := testing.AllocsPerRun(200, func() {
		_, sp := otel.Tracer(s3VFSTracerName).Start(ctx, tasktrace.SpanVFS, trace.WithSpanKind(trace.SpanKindClient))
		sp.End()
	})
	got := testing.AllocsPerRun(200, func() {
		_, off := startVFSSpan(ctx, "get", "acme", "artifacts", "k")
		off.End()
	})
	if got > base {
		t.Fatalf("startVFSSpan allocated %.1f times vs %.1f baseline when tracing disabled, want 0 extra allocs", got, base)
	}
}
