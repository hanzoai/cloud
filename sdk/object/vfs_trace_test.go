package object

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"hanzo.ai/cloud/sdk/tasktrace"
	"zap-proto.io/zip"
)

func vfsAttrs(sp sdktrace.ReadOnlySpan) map[string]string {
	out := make(map[string]string, len(sp.Attributes()))
	for _, kv := range sp.Attributes() {
		out[string(kv.Key)] = kv.Value.Emit()
	}
	return out
}

func TestVFSOperationsEmitSpansUnderUnifiedTaskID(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	m, err := baggage.NewMember("hanzo.task_id", "task_vfs_001")
	if err != nil {
		t.Fatalf("baggage member: %v", err)
	}
	b, err := baggage.New(m)
	if err != nil {
		t.Fatalf("baggage: %v", err)
	}
	ctx := baggage.ContextWithBaggage(context.Background(), b)
	ctx = zip.WithCaller(ctx, zip.Caller{Org: "acme", User: "u-acme"})
	ctx, root := tp.Tracer("test").Start(ctx, "task.root")

	v := NewBlobs(&Local{Dir: t.TempDir()}, "team-blobs")
	if err := v.Put(ctx, "team/blobs/acme/ws/doc.txt", []byte("hello vfs")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := v.Get(ctx, "team/blobs/acme/ws/doc.txt"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if err := v.Delete(ctx, "team/blobs/acme/ws/doc.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// Genuine miss must record hanzo.vfs.found=false without marking an internal error.
	if _, err := v.Get(ctx, "team/blobs/acme/ws/missing.txt"); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("Get missing = %v, want ErrBlobNotFound", err)
	}
	root.End()

	// Operation without task id must omit hanzo.task_id.
	if err := v.Put(context.Background(), "bare/key", []byte("x")); err != nil {
		t.Fatalf("bare Put: %v", err)
	}

	var vfsSpans []sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		if sp.Name() == tasktrace.SpanVFS {
			vfsSpans = append(vfsSpans, sp)
		}
	}
	if len(vfsSpans) != 5 {
		t.Fatalf("vfs spans = %d, want 5 (put, get, delete, get-miss, bare-put)", len(vfsSpans))
	}
	wantOps := []string{"put", "get", "delete", "get"}
	for i, op := range wantOps {
		sp := vfsSpans[i]
		if sp.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("vfs span %d (%s) not in root trace", i, op)
		}
		a := vfsAttrs(sp)
		if a["hanzo.vfs.operation"] != op {
			t.Errorf("span %d op = %q, want %q", i, a["hanzo.vfs.operation"], op)
		}
		if a[tasktrace.AttrTaskID] != "task_vfs_001" {
			t.Errorf("span %d %s = %q, want task_vfs_001", i, tasktrace.AttrTaskID, a[tasktrace.AttrTaskID])
		}
		if a["hanzo.org"] != "acme" {
			t.Errorf("span %d hanzo.org = %q, want acme", i, a["hanzo.org"])
		}
		if a["hanzo.vfs.bucket"] != "team-blobs" {
			t.Errorf("span %d bucket = %q, want team-blobs", i, a["hanzo.vfs.bucket"])
		}
	}
	// Miss span: found=false, status not Error.
	miss := vfsSpans[3]
	if vfsAttrs(miss)["hanzo.vfs.found"] != "false" {
		t.Errorf("miss span hanzo.vfs.found = %q, want false", vfsAttrs(miss)["hanzo.vfs.found"])
	}
	if miss.Status().Code == codes.Error {
		t.Errorf("miss span status = %v, want non-Error", miss.Status().Code)
	}
	// Bare span: hanzo.task_id omitted.
	if got, ok := vfsAttrs(vfsSpans[4])[tasktrace.AttrTaskID]; ok {
		t.Errorf("bare VFS span stamped %s=%q, want omitted", tasktrace.AttrTaskID, got)
	}
}

func TestVFSBackendErrorMarksSpanError(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	t.Setenv("CLOUD_ENV", "mainnet")
	t.Setenv("S3_ADMIN_ACCESS_KEY", "")
	v := NewBlobs(Default(), "team-blobs")
	ctx := tasktrace.WithTaskID(context.Background(), "task_vfs_err")
	if err := v.Put(ctx, "k", []byte("x")); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Put = %v, want ErrNotConfigured", err)
	}
	ended := sr.Ended()
	if len(ended) != 1 || ended[0].Status().Code != codes.Error {
		t.Fatalf("backend error spans = %d (status=%v), want 1 with Error", len(ended), ended[0].Status().Code)
	}
	if got := vfsAttrs(ended[0])[tasktrace.AttrTaskID]; got != "task_vfs_err" {
		t.Errorf("%s = %q, want task_vfs_err", tasktrace.AttrTaskID, got)
	}
}

func TestDefaultStoreEmitsVFSSpansWithoutDoubleSpanningBlobs(t *testing.T) {
	t.Setenv("CLOUD_ENV", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("S3_ADMIN_ACCESS_KEY", "")

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	ctx := zip.WithCaller(tasktrace.WithTaskID(context.Background(), "task_vfs_default"), zip.Caller{Org: "acme"})
	ctx, root := tp.Tracer("test").Start(ctx, "task.root")

	store := Default()
	const bucket = "vfs-default-test"
	if err := store.Ensure(ctx, bucket); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := store.Put(ctx, bucket, "dir/a.txt", strings.NewReader("alpha"), 5, Put{ContentType: "text/plain"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := store.Stat(ctx, bucket, "dir/a.txt"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	body, err := store.Open(ctx, bucket, "dir/a.txt", Get{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, _ = io.ReadAll(body)
	_ = body.Close()
	listed := 0
	for _, err := range store.List(ctx, bucket, List{Prefix: "dir/"}) {
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		listed++
	}
	if listed != 1 {
		t.Fatalf("listed = %d, want 1", listed)
	}
	if err := store.Remove(ctx, bucket, "dir/a.txt"); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	// Blobs over Default() must emit ONE hanzo.vfs span per op, not two.
	b := NewBlobs(store, bucket)
	if err := b.Put(ctx, "blob/b.txt", []byte("beta")); err != nil {
		t.Fatalf("Blobs.Put: %v", err)
	}
	root.End()

	var ops []string
	for _, sp := range sr.Ended() {
		if sp.Name() != tasktrace.SpanVFS {
			continue
		}
		if sp.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("vfs span not in root trace")
		}
		a := vfsAttrs(sp)
		if a[tasktrace.AttrTaskID] != "task_vfs_default" {
			t.Errorf("vfs span task_id = %q, want task_vfs_default", a[tasktrace.AttrTaskID])
		}
		ops = append(ops, a["hanzo.vfs.operation"])
	}
	want := []string{"put", "stat", "get", "list", "delete", "put"}
	if len(ops) != len(want) {
		t.Fatalf("vfs ops = %v, want %v (no duplicate spans through Blobs)", ops, want)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Errorf("op[%d] = %q, want %q", i, ops[i], want[i])
		}
	}
}

func TestVFSTruncatesLongUTF8KeysSafelyAndHandlesListEarlyBreakAndCopyErrors(t *testing.T) {
	t.Setenv("CLOUD_ENV", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("S3_ADMIN_ACCESS_KEY", "")

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	ctx := zip.WithCaller(tasktrace.WithTaskID(context.Background(), "task_vfs_edge"), zip.Caller{Org: "acme"})
	store := Default()
	const bucket = "vfs-edge-test"
	if err := store.Ensure(ctx, bucket); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	// 1. Multi-byte UTF-8 key exceeding maxVFSKeyAttr (256 bytes) must stay valid UTF-8.
	longUTF8Key := "docs/" + strings.Repeat("日", 100) + ".txt" // >300 bytes
	if _, err := store.Put(ctx, bucket, longUTF8Key, strings.NewReader("hi"), 2, Put{}); err != nil {
		t.Fatalf("Put utf8: %v", err)
	}

	// 2. List with early break must still close its span and record yielded count.
	for _, k := range []string{"p/1.txt", "p/2.txt", "p/3.txt"} {
		if _, err := store.Put(ctx, bucket, k, strings.NewReader("x"), 1, Put{}); err != nil {
			t.Fatalf("Put %s: %v", k, err)
		}
	}
	sr.Reset()
	seen := 0
	for _, err := range store.List(ctx, bucket, List{Prefix: "p/"}) {
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		seen++
		break // early termination
	}
	if seen != 1 {
		t.Fatalf("early-break List saw %d, want 1", seen)
	}

	// 3. Copy of missing source must mark span Error.
	if _, err := store.Copy(ctx, Ref{Bucket: bucket, Key: "p/dst.txt"}, Ref{Bucket: bucket, Key: "p/nonexistent.txt"}, Copy{}); err == nil {
		t.Fatal("Copy missing source succeeded, want error")
	}

	// Verify UTF-8 key truncation directly too.
	trunc := truncateVFSKey(longUTF8Key)
	if len(trunc) > maxVFSKeyAttr || !utf8.ValidString(trunc) {
		t.Fatalf("truncateVFSKey produced invalid UTF-8 or oversized string: len=%d valid=%v", len(trunc), utf8.ValidString(trunc))
	}

	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("ended spans = %d, want 2 (list early break + copy error)", len(ended))
	}
	aList := vfsAttrs(ended[0])
	if aList["hanzo.vfs.operation"] != "list" || aList["hanzo.vfs.count"] != "1" || aList[tasktrace.AttrTaskID] != "task_vfs_edge" {
		t.Errorf("early-break list span attrs = %+v", aList)
	}
	aCopy := vfsAttrs(ended[1])
	if aCopy["hanzo.vfs.operation"] != "copy" || ended[1].Status().Code != codes.Error || aCopy[tasktrace.AttrTaskID] != "task_vfs_edge" {
		t.Errorf("copy error span status=%v attrs=%+v", ended[1].Status().Code, aCopy)
	}
}

func TestStartVFSSpanZeroExtraAllocsWhenTracingDisabled(t *testing.T) {
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(noop.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	ctx := zip.WithCaller(tasktrace.WithTaskID(context.Background(), "task_vfs_off"), zip.Caller{Org: "acme"})
	base := testing.AllocsPerRun(200, func() {
		_, sp := otel.Tracer(vfsTracerName).Start(ctx, tasktrace.SpanVFS, trace.WithSpanKind(trace.SpanKindClient))
		sp.End()
	})
	got := testing.AllocsPerRun(200, func() {
		out, sp := startVFSSpan(ctx, "get", "bucket", "dir/file.txt")
		if out.Value(vfsTracedKey{}) != nil {
			t.Fatal("startVFSSpan wrapped vfsTracedKey on non-recording span")
		}
		sp.End()
	})
	if got > base {
		t.Fatalf("startVFSSpan allocated %.1f times vs %.1f baseline when tracing disabled, want 0 extra allocs", got, base)
	}
}
