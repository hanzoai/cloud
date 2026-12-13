// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"context"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"hanzo.ai/cloud/sdk/tasktrace"
)

const (
	s3VFSTracerName = "hanzo.ai/cloud/apps/s3"
	maxS3VFSKeyAttr = 256
)

func truncateS3VFSKey(k string) string {
	if len(k) <= maxS3VFSKeyAttr {
		return k
	}
	k = k[:maxS3VFSKeyAttr]
	for len(k) > 0 && !utf8.ValidString(k) {
		k = k[:len(k)-1]
	}
	return k
}

// startVFSSpan opens a hanzo.vfs client span for an S3 object operation under
// the active trace and unified hanzo.task_id. Never sets gen_ai.system so LLM
// observability views stay strictly isolated from storage spans.
func startVFSSpan(ctx context.Context, op, org, bucket, key string) (context.Context, trace.Span) {
	ctx, span := otel.Tracer(s3VFSTracerName).Start(ctx, tasktrace.SpanVFS, trace.WithSpanKind(trace.SpanKindClient))
	if !span.IsRecording() {
		return ctx, span
	}
	attrs := []attribute.KeyValue{
		attribute.String("hanzo.vfs.operation", op),
		attribute.String("hanzo.vfs.bucket", bucket),
	}
	if k := truncateS3VFSKey(key); k != "" {
		attrs = append(attrs, attribute.String("hanzo.vfs.key", k))
	}
	if org != "" {
		attrs = append(attrs, attribute.String("hanzo.org", org))
	}
	span.SetAttributes(attrs...)
	tasktrace.Stamp(ctx, span)
	return ctx, span
}
