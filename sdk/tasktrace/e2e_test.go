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

package tasktrace_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"hanzo.ai/cloud/sdk/activation"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/object"
	"hanzo.ai/cloud/sdk/tasktrace"
	"zap-proto.io/zip"
)

// recordingLedger is an in-memory meter.Ledger used as the independent billing
// ground truth to reconcile exported OpenTelemetry spans against real charges.
type recordingLedger struct {
	mu      sync.Mutex
	auths   []meter.AuthInput
	debits  []meter.Usage
	txCount atomic.Int64
}

func (l *recordingLedger) Enabled() bool { return true }

func (l *recordingLedger) AuthorizeVerdict(_ context.Context, in meter.AuthInput) (meter.Verdict, error) {
	l.mu.Lock()
	l.auths = append(l.auths, in)
	l.mu.Unlock()
	return meter.Verdict{Allow: true}, nil
}

func (l *recordingLedger) Balance(context.Context, string, string, string) (int64, error) {
	return 100000, nil
}

func (l *recordingLedger) Record(_ context.Context, u meter.Usage) (*meter.RecordResult, error) {
	n := l.txCount.Add(1)
	l.mu.Lock()
	l.debits = append(l.debits, u)
	l.mu.Unlock()
	return &meter.RecordResult{
		TransactionID: fmt.Sprintf("tx_%d", n),
		User:          u.User,
		Amount:        u.AmountCents,
		Currency:      u.Currency,
		Type:          "debit",
	}, nil
}

func (l *recordingLedger) Post(ctx context.Context, u meter.Usage) error {
	_, err := l.Record(ctx, u)
	return err
}

func (l *recordingLedger) snapshotDebits() []meter.Usage {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]meter.Usage, len(l.debits))
	copy(out, l.debits)
	return out
}

func spanAttrsMap(sp sdktrace.ReadOnlySpan) map[string]string {
	out := make(map[string]string, len(sp.Attributes()))
	for _, kv := range sp.Attributes() {
		out[string(kv.Key)] = kv.Value.Emit()
	}
	return out
}

type wireRecord struct {
	mu   sync.Mutex
	reqs []wireReq
}

type wireReq struct {
	path        string
	traceparent string
	taskID      string
}

func (w *wireRecord) add(r *http.Request) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.reqs = append(w.reqs, wireReq{
		path:        r.URL.Path,
		traceparent: r.Header.Get("traceparent"),
		taskID:      r.Header.Get(tasktrace.HeaderTaskID),
	})
	w.mu.Unlock()
}

func (w *wireRecord) snapshot() []wireReq {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]wireReq, len(w.reqs))
	copy(out, w.reqs)
	return out
}

func fakeGateway(t testing.TB, failFirstForTask *atomic.Bool, failOrg string, rec *wireRecord) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/embeddings":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"index": 0, "embedding": []float32{0.25, 0.75}}},
			})
		case "/rerank":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"index": 0, "relevance_score": 0.92}},
			})
		default:
			if failFirstForTask != nil && strings.Contains(r.Header.Get("X-Fail-Org"), failOrg) {
				if failFirstForTask.CompareAndSwap(true, false) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"message":"upstream overloaded"}}`))
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "zen5-flash",
				"choices": []map[string]any{{
					"message":       map[string]any{"role": "assistant", "content": "answer"},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 8, "total_tokens": 20},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runSixOpTask executes all six canonical operations under a single task id:
// (1) model calls, (2) retrieval, (3) MCP tool dispatch + wire propagation,
// (4) VFS operations, (5) detached sandbox startup, and (6) billing.
func runSixOpTask(
	ctx context.Context,
	taskID, org, toolName string,
	ai infer.Client,
	vfs object.Blobs,
	billing *meter.Client,
	injectToolFailure bool,
) (traceID trace.TraceID, billingRef string, err error) {
	ctx = zip.WithCaller(ctx, zip.Caller{Org: org, User: "u-" + org})
	ctx = tasktrace.WithTaskID(ctx, taskID)

	tr := otel.Tracer("hanzo.ai/cloud/agents")
	ctx, root := tr.Start(ctx, "agent.run assistant", trace.WithSpanKind(trace.SpanKindInternal))
	defer root.End()
	if root.IsRecording() {
		root.SetAttributes(
			attribute.String(tasktrace.AttrGenAIOperationName, tasktrace.OpInvokeAgent),
			attribute.String(tasktrace.AttrGenAIAgentName, "assistant"),
			attribute.String("hanzo.org", org),
		)
		tasktrace.Stamp(ctx, root)
	}
	traceID = root.SpanContext().TraceID()

	// (6a) Billing authorize before work.
	if err := billing.Authorize(ctx, meter.AuthInput{
		User: org, Org: org, Service: "agent", AmountCents: 5,
	}); err != nil {
		return traceID, "", err
	}

	// (1) Model call (chat).
	if _, err := ai.ChatCompletion(ctx, &infer.ChatRequest{
		Prompt: "find docs and write artifact", Org: org, RunID: taskID,
		RuntimeDigest: "sha256:rt1", CacheConnector: "radix",
	}); err != nil {
		return traceID, "", err
	}

	// (3) MCP tool invocation (with optional first-attempt timeout + retry),
	// propagating traceparent + X-Hanzo-Task-Id across a simulated socket hop.
	attempts := 1
	if injectToolFailure {
		attempts = 2
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		tctx, toolSpan := tr.Start(ctx, "agent.tool "+toolName, trace.WithSpanKind(trace.SpanKindInternal))
		if toolSpan.IsRecording() {
			toolSpan.SetAttributes(
				attribute.String(tasktrace.AttrGenAIOperationName, tasktrace.OpExecuteTool),
				attribute.String("gen_ai.tool.name", toolName),
				attribute.String(tasktrace.AttrGenAIToolType, "mcp"),
				attribute.String(tasktrace.AttrMCPMethodName, "tools/call"),
				attribute.String("hanzo.org", org),
				attribute.Int("hanzo.agent.tool_attempt", attempt),
			)
			tasktrace.Stamp(tctx, toolSpan)
		}
		// Wire propagation across MCP hop.
		wire := map[string]string{}
		tasktrace.Inject(tctx, func(k, v string) { wire[k] = v })
		hopCtx := tasktrace.Extract(context.Background(), func(k string) string { return wire[k] })
		hopCtx = zip.WithCaller(hopCtx, zip.Caller{Org: org, User: "u-" + org})

		if injectToolFailure && attempt == 1 {
			// Simulated timeout on attempt 1: records error on span, emits NO debit.
			toolErr := context.DeadlineExceeded
			toolSpan.RecordError(toolErr)
			toolSpan.SetStatus(codes.Error, "tool timed out")
			toolSpan.End()
			continue
		}

		// (2) Retrieval (wraps embeddings + rerank model calls).
		rctx, retSpan := otel.Tracer("hanzo.ai/cloud/apps/search").Start(hopCtx, tasktrace.SpanRetrieval, trace.WithSpanKind(trace.SpanKindInternal))
		if retSpan.IsRecording() {
			retSpan.SetAttributes(
				attribute.String(tasktrace.AttrGenAIOperationName, tasktrace.OpRetrieval),
				attribute.Int(tasktrace.AttrGenAIRetrievalTopK, 10),
				attribute.String("hanzo.org", org),
				attribute.String("hanzo.retrieval.source", "search"),
				attribute.String("hanzo.retrieval.mode", "hybrid"),
			)
			tasktrace.Stamp(rctx, retSpan)
		}
		if _, err := ai.Embed(rctx, &infer.EmbedRequest{Model: "bge-m3", Inputs: []string{"query"}, Org: org}); err != nil {
			retSpan.RecordError(err)
			retSpan.SetStatus(codes.Error, "embed failed")
			retSpan.End()
			toolSpan.End()
			return traceID, "", err
		}
		if _, err := ai.Rerank(rctx, &infer.RerankRequest{Model: "bge-reranker", Query: "q", Documents: []string{"doc"}, Org: org}); err != nil {
			retSpan.RecordError(err)
			retSpan.SetStatus(codes.Error, "rerank failed")
			retSpan.End()
			toolSpan.End()
			return traceID, "", err
		}
		if retSpan.IsRecording() {
			retSpan.SetAttributes(attribute.Int("hanzo.retrieval.hits", 1))
		}
		retSpan.SetStatus(codes.Ok, "")
		retSpan.End()

		// (4) VFS operations (put, get, delete).
		vfsKey := fmt.Sprintf("team/blobs/%s/%s/artifact.txt", org, taskID)
		if err := vfs.Put(hopCtx, vfsKey, []byte("payload-"+taskID)); err != nil {
			toolSpan.End()
			return traceID, "", err
		}
		if _, err := vfs.Get(hopCtx, vfsKey); err != nil {
			toolSpan.End()
			return traceID, "", err
		}
		if err := vfs.Delete(hopCtx, vfsKey); err != nil {
			toolSpan.End()
			return traceID, "", err
		}

		// (5) Sandbox startup on a detached goroutine (mirrors apps/agents/box.go).
		sandboxDone := make(chan struct{})
		detached := tasktrace.Detach(context.Background(), hopCtx)
		go func(dctx context.Context) {
			defer close(sandboxDone)
			clk := activation.Start()
			clk.Is(activation.Cold, false)
			clk.End(dctx, "sandbox", org, nil, attribute.String("hanzo.sandbox.id", "m_"+taskID))
		}(detached)
		<-sandboxDone

		// (6b) Billing debit ONLY on the successful attempt, sealed with unique ref.
		u := meter.Usage{
			User:        org,
			Org:         org,
			Provider:    "ai",
			Service:     "ai",
			Model:       "zen5-flash",
			AmountCents: 5,
			TotalTokens: 20,
			RequestID:   taskID,
			Ref:         "debit_" + taskID,
		}
		if _, err := billing.Record(hopCtx, u); err != nil {
			toolSpan.End()
			return traceID, "", err
		}
		billingRef = u.Ref
		toolSpan.SetStatus(codes.Ok, "")
		toolSpan.End()
	}

	return traceID, billingRef, nil
}

// TestUnifiedSixOperationsUnderOneTaskID proves completeness across all six
// operations named in issue #29: model calls, retrieval, MCP tools, VFS
// operations, sandbox startup and billing share ONE trace id, ONE hanzo.task_id,
// valid parent-child linkage and strict gen_ai.* separation on non-LLM spans.
func TestUnifiedSixOperationsUnderOneTaskID(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	wire := &wireRecord{}
	srv := fakeGateway(t, nil, "", wire)
	ai := infer.HTTPAt(srv.URL, "sk-test", infer.FixedModel("zen5-flash"))
	vfs := object.NewBlobs(&object.Local{Dir: t.TempDir()}, "agent-vfs")
	ledger := &recordingLedger{}
	billing := meter.NewWithLedger(ledger)

	const taskID = "task_complete_001"
	traceID, billingRef, err := runSixOpTask(context.Background(), taskID, "acme", "post_search_query", ai, vfs, billing, false)
	if err != nil {
		t.Fatalf("runSixOpTask: %v", err)
	}

	spans := sr.Ended()
	byID := make(map[trace.SpanID]sdktrace.ReadOnlySpan, len(spans))
	counts := map[string]int{}
	for _, sp := range spans {
		byID[sp.SpanContext().SpanID()] = sp
		counts[sp.Name()]++
	}

	// Completeness across all 6 operation categories + root agent span.
	wantMin := map[string]int{
		"agent.run assistant":          1,
		"chat zen5-flash":              1, // (1) model call: chat
		"embeddings bge-m3":            1, // (1) model call: embeddings
		"rerank bge-reranker":          1, // (1) model call: rerank
		tasktrace.SpanRetrieval:        1, // (2) retrieval
		"agent.tool post_search_query": 1, // (3) MCP tool
		tasktrace.SpanVFS:              3, // (4) VFS put/get/delete
		activation.Span:                1, // (5) sandbox startup
		tasktrace.SpanBillingAuthorize: 1, // (6) billing authorize
		tasktrace.SpanBillingDebit:     1, // (6) billing debit
	}
	for name, want := range wantMin {
		if counts[name] != want {
			t.Errorf("span %q count = %d, want %d", name, counts[name], want)
		}
	}

	// Single trace ID, single hanzo.task_id, valid parent linkage, and tenant org.
	for _, sp := range spans {
		if sp.SpanContext().TraceID() != traceID {
			t.Errorf("span %q has trace %s, want %s", sp.Name(), sp.SpanContext().TraceID(), traceID)
		}
		a := spanAttrsMap(sp)
		if got := a[tasktrace.AttrTaskID]; got != taskID {
			t.Errorf("span %q has %s=%q, want %q", sp.Name(), tasktrace.AttrTaskID, got, taskID)
		}
		if got := a["hanzo.org"]; got != "acme" {
			t.Errorf("span %q has hanzo.org=%q, want acme", sp.Name(), got)
		}
		if sp.Name() != "agent.run assistant" {
			if !sp.Parent().IsValid() {
				t.Errorf("span %q has no parent", sp.Name())
			} else if _, ok := byID[sp.Parent().SpanID()]; !ok {
				t.Errorf("span %q parent %s missing from trace", sp.Name(), sp.Parent().SpanID())
			}
		}
		// Non-LLM spans must never carry gen_ai.system (and sandbox activation must
		// carry no gen_ai.* attribute at all).
		if sp.Name() == activation.Span {
			for k := range a {
				if strings.HasPrefix(k, "gen_ai.") {
					t.Errorf("activation span carries forbidden gen_ai attr %q", k)
				}
			}
		}
		if sp.Name() == tasktrace.SpanVFS || sp.Name() == tasktrace.SpanBillingAuthorize ||
			sp.Name() == tasktrace.SpanBillingDebit || sp.Name() == tasktrace.SpanRetrieval {
			if _, has := a["gen_ai.system"]; has {
				t.Errorf("non-LLM span %q carries gen_ai.system (would pollute LLM rollups)", sp.Name())
			}
		}
		if sp.Name() == tasktrace.SpanBillingDebit && a["hanzo.billing.ref"] != billingRef {
			t.Errorf("billing debit span ref = %q, want %q", a["hanzo.billing.ref"], billingRef)
		}
	}

	// Independent ledger check: exactly one debit matching billingRef.
	debits := ledger.snapshotDebits()
	if len(debits) != 1 || debits[0].Ref != billingRef || debits[0].RequestID != taskID {
		t.Fatalf("ledger debits = %+v, want 1 debit with ref=%q task=%q", debits, billingRef, taskID)
	}

	// Outbound HTTP wire check: chat, embeddings and rerank all propagated the
	// unified trace id and X-Hanzo-Task-Id to the model gateway.
	reqs := wire.snapshot()
	if len(reqs) != 3 {
		t.Fatalf("gateway received %d requests, want 3 (chat, embeddings, rerank)", len(reqs))
	}
	wantTracePrefix := "00-" + traceID.String() + "-"
	for _, r := range reqs {
		if r.taskID != taskID {
			t.Errorf("gateway %s received %s=%q, want %q", r.path, tasktrace.HeaderTaskID, r.taskID, taskID)
		}
		if !strings.HasPrefix(r.traceparent, wantTracePrefix) {
			t.Errorf("gateway %s traceparent=%q, want prefix %q", r.path, r.traceparent, wantTracePrefix)
		}
	}
}

// TestConcurrentTasksRetryTimeoutAndBillingReconciliation exercises the exact
// concurrency failure mode: two concurrent tasks share the same tool name,
// model and VFS bucket; one times out and retries while the other runs; only
// the successful attempt produces a billing event. Exported spans are
// reconciled against an independent event ledger separating missing events,
// wrong parents, cross-task attribution and duplicate charges.
func TestConcurrentTasksRetryTimeoutAndBillingReconciliation(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	srv := fakeGateway(t, nil, "", nil)
	ai := infer.HTTPAt(srv.URL, "sk-test", infer.FixedModel("zen5-flash"))
	vfs := object.NewBlobs(&object.Local{Dir: t.TempDir()}, "shared-vfs")
	ledger := &recordingLedger{}
	billing := meter.NewWithLedger(ledger)

	type taskSpec struct {
		taskID      string
		org         string
		retryTool   bool
		wantToolCnt int
	}
	specs := []taskSpec{
		{taskID: "task_alpha", org: "org-alpha", retryTool: true, wantToolCnt: 2}, // 1 timeout + 1 success
		{taskID: "task_beta", org: "org-beta", retryTool: false, wantToolCnt: 1},  // 1 success
	}

	const sharedTool = "shared_mcp_tool"
	var wg sync.WaitGroup
	traceByTask := make(map[string]trace.TraceID)
	refByTask := make(map[string]string)
	var mu sync.Mutex
	errs := make(chan error, len(specs))

	startGate := make(chan struct{})
	for _, sp := range specs {
		wg.Add(1)
		go func(s taskSpec) {
			defer wg.Done()
			<-startGate
			tid, ref, err := runSixOpTask(context.Background(), s.taskID, s.org, sharedTool, ai, vfs, billing, s.retryTool)
			if err != nil {
				errs <- fmt.Errorf("%s: %w", s.taskID, err)
				return
			}
			mu.Lock()
			traceByTask[s.taskID] = tid
			refByTask[s.taskID] = ref
			mu.Unlock()
		}(sp)
	}
	close(startGate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if traceByTask["task_alpha"] == traceByTask["task_beta"] {
		t.Fatalf("concurrent tasks collapsed into one trace id %s", traceByTask["task_alpha"])
	}

	spans := sr.Ended()
	bySpanID := make(map[trace.SpanID]sdktrace.ReadOnlySpan, len(spans))
	for _, sp := range spans {
		bySpanID[sp.SpanContext().SpanID()] = sp
	}

	var missingEvents, wrongParents, crossTask, duplicateCharges int
	expectedOrg := map[string]string{"task_alpha": "org-alpha", "task_beta": "org-beta"}
	spanCountsByTask := map[string]map[string]int{
		"task_alpha": {},
		"task_beta":  {},
	}
	errorToolByTask := map[string]int{}
	debitRefsByTask := map[string][]string{}

	for _, sp := range spans {
		a := spanAttrsMap(sp)
		tid := a[tasktrace.AttrTaskID]
		wantTrace, known := traceByTask[tid]
		if !known {
			crossTask++
			t.Errorf("span %q carries unknown task_id %q", sp.Name(), tid)
			continue
		}
		// Cross-task attribution check: trace ID AND tenant org must match task ID.
		if sp.SpanContext().TraceID() != wantTrace {
			crossTask++
			t.Errorf("span %q tagged %s landed in trace %s, want %s", sp.Name(), tid, sp.SpanContext().TraceID(), wantTrace)
		}
		if a["hanzo.org"] != expectedOrg[tid] {
			crossTask++
			t.Errorf("span %q tagged %s carries org %q, want %q", sp.Name(), tid, a["hanzo.org"], expectedOrg[tid])
		}
		// Parent integrity check: parent must exist AND belong to the exact same task.
		if sp.Name() != "agent.run assistant" {
			parent, ok := bySpanID[sp.Parent().SpanID()]
			if !ok {
				wrongParents++
				t.Errorf("span %q (%s) parent %s not found", sp.Name(), tid, sp.Parent().SpanID())
			} else if pa := spanAttrsMap(parent); pa[tasktrace.AttrTaskID] != tid {
				wrongParents++
				t.Errorf("span %q (%s) parent %q belongs to %s", sp.Name(), tid, parent.Name(), pa[tasktrace.AttrTaskID])
			}
		}
		spanCountsByTask[tid][sp.Name()]++
		if sp.Name() == "agent.tool "+sharedTool && sp.Status().Code == codes.Error {
			errorToolByTask[tid]++
		}
		if sp.Name() == tasktrace.SpanBillingDebit {
			debitRefsByTask[tid] = append(debitRefsByTask[tid], a["hanzo.billing.ref"])
		}
	}

	// Reconcile per-task expected span counts across all 6 operations.
	for _, s := range specs {
		got := spanCountsByTask[s.taskID]
		expected := map[string]int{
			"agent.run assistant":          1,
			"chat zen5-flash":              1,
			"embeddings bge-m3":            1,
			"rerank bge-reranker":          1,
			tasktrace.SpanRetrieval:        1,
			"agent.tool " + sharedTool:     s.wantToolCnt,
			tasktrace.SpanVFS:              3,
			activation.Span:                1,
			tasktrace.SpanBillingAuthorize: 1,
			tasktrace.SpanBillingDebit:     1,
		}
		for op, want := range expected {
			if got[op] < want {
				missingEvents += want - got[op]
				t.Errorf("%s missing %q: got %d, want %d", s.taskID, op, got[op], want)
			}
			if op == tasktrace.SpanBillingDebit && got[op] > want {
				duplicateCharges += got[op] - want
			}
		}
	}

	if errorToolByTask["task_alpha"] != 1 || errorToolByTask["task_beta"] != 0 {
		t.Errorf("error tool spans: alpha=%d beta=%d, want alpha=1 beta=0",
			errorToolByTask["task_alpha"], errorToolByTask["task_beta"])
	}

	// Independent billing ledger reconciliation: exactly 2 charges total (1 per task),
	// zero charge for task_alpha's timed-out attempt 1.
	debits := ledger.snapshotDebits()
	if len(debits) != 2 {
		duplicateCharges += max(0, len(debits)-2)
		t.Errorf("ledger debits = %d, want 2 (1 per task)", len(debits))
	}
	seenLedgerRefs := map[string]int{}
	for _, d := range debits {
		seenLedgerRefs[d.Ref]++
		if seenLedgerRefs[d.Ref] > 1 {
			duplicateCharges++
		}
		if d.Org != expectedOrg[d.RequestID] {
			crossTask++
			t.Errorf("ledger debit for task %q billed org %q, want %q", d.RequestID, d.Org, expectedOrg[d.RequestID])
		}
	}
	for _, s := range specs {
		refs := debitRefsByTask[s.taskID]
		if len(refs) != 1 || refs[0] != refByTask[s.taskID] || seenLedgerRefs[refByTask[s.taskID]] != 1 {
			t.Errorf("%s billing reconciliation failed: spanRefs=%v wantRef=%q ledgerCount=%d",
				s.taskID, refs, refByTask[s.taskID], seenLedgerRefs[refByTask[s.taskID]])
		}
	}

	if missingEvents != 0 || wrongParents != 0 || crossTask != 0 || duplicateCharges != 0 {
		t.Fatalf("reconciliation errors: missing=%d wrongParents=%d crossTask=%d duplicateCharges=%d",
			missingEvents, wrongParents, crossTask, duplicateCharges)
	}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

// TestInstrumentationOverheadOffVsOn measures real p50 and p95 latency across
// the 6-operation pipeline with tracing OFF (noop provider) vs tracing ON
// (OpenTelemetry SDK TracerProvider) and logs the raw figures.
func TestInstrumentationOverheadOffVsOn(t *testing.T) {
	srv := fakeGateway(t, nil, "", nil)
	ai := infer.HTTPAt(srv.URL, "sk-test", infer.FixedModel("zen5-flash"))
	vfs := object.NewBlobs(&object.Local{Dir: t.TempDir()}, "bench-vfs")
	ledger := &recordingLedger{}
	billing := meter.NewWithLedger(ledger)

	const (
		warmup = 5
		iters  = 40
	)
	measure := func(tp trace.TracerProvider) (p50, p95 time.Duration) {
		prev := otel.GetTracerProvider()
		otel.SetTracerProvider(tp)
		defer otel.SetTracerProvider(prev)

		for i := range warmup {
			if _, _, err := runSixOpTask(context.Background(), fmt.Sprintf("warm_%d", i), "acme", "search", ai, vfs, billing, false); err != nil {
				t.Fatalf("warmup: %v", err)
			}
		}
		durs := make([]time.Duration, iters)
		for i := range iters {
			t0 := time.Now()
			if _, _, err := runSixOpTask(context.Background(), fmt.Sprintf("iter_%d", i), "acme", "search", ai, vfs, billing, false); err != nil {
				t.Fatalf("iter %d: %v", i, err)
			}
			durs[i] = time.Since(t0)
		}
		slices.Sort(durs)
		return percentile(durs, 0.50), percentile(durs, 0.95)
	}

	offP50, offP95 := measure(noop.NewTracerProvider())

	sr := tracetest.NewSpanRecorder()
	sdkTP := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	defer func() { _ = sdkTP.Shutdown(context.Background()) }()
	onP50, onP95 := measure(sdkTP)

	// Completeness check across all 45 runs (5 warmup + 40 measured) * 12 spans/run.
	wantSpans := (warmup + iters) * 12
	if got := len(sr.Ended()); got != wantSpans {
		t.Fatalf("recorded spans = %d, want %d (12 spans x %d runs)", got, wantSpans, warmup+iters)
	}
	t.Logf("6-op pipeline latency (%d runs): OFF p50=%v p95=%v | ON p50=%v p95=%v | delta p50=%v p95=%v",
		iters, offP50, offP95, onP50, onP95, onP50-offP50, onP95-offP95)
}

func BenchmarkSixOpPipeline_TracingOff(b *testing.B) {
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(noop.NewTracerProvider())
	b.Cleanup(func() { otel.SetTracerProvider(prev) })

	srv := fakeGateway(b, nil, "", nil)
	ai := infer.HTTPAt(srv.URL, "sk-test", infer.FixedModel("zen5-flash"))
	vfs := object.NewBlobs(&object.Local{Dir: b.TempDir()}, "bench-vfs")
	billing := meter.NewWithLedger(&recordingLedger{})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := runSixOpTask(context.Background(), "task_bench_off", "acme", "search", ai, vfs, billing, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSixOpPipeline_TracingOn(b *testing.B) {
	tp := sdktrace.NewTracerProvider()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	b.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})

	srv := fakeGateway(b, nil, "", nil)
	ai := infer.HTTPAt(srv.URL, "sk-test", infer.FixedModel("zen5-flash"))
	vfs := object.NewBlobs(&object.Local{Dir: b.TempDir()}, "bench-vfs")
	billing := meter.NewWithLedger(&recordingLedger{})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := runSixOpTask(context.Background(), "task_bench_on", "acme", "search", ai, vfs, billing, false); err != nil {
			b.Fatal(err)
		}
	}
}

// runPureSixOpInstrumentation executes the exact 12-span instrumentation envelope
// (agent.run, billing.authorize, chat, agent.tool + wire Inject/Extract,
// retrieval, embeddings, rerank, 3x VFS, detached activation, billing.debit)
// without loopback TCP or filesystem I/O so benchmarks isolate instrumentation
// cost cleanly.
func runPureSixOpInstrumentation(ctx context.Context, billing *meter.Client) {
	ctx = tasktrace.WithTaskID(ctx, "task_micro_01")
	tr := otel.Tracer("hanzo.ai/cloud/agents")
	ctx, root := tr.Start(ctx, "agent.run assistant", trace.WithSpanKind(trace.SpanKindInternal))
	if root.IsRecording() {
		root.SetAttributes(
			attribute.String(tasktrace.AttrGenAIOperationName, tasktrace.OpInvokeAgent),
			attribute.String(tasktrace.AttrGenAIAgentName, "assistant"),
			attribute.String("hanzo.org", "acme"),
		)
		tasktrace.Stamp(ctx, root)
	}
	_ = billing.Authorize(ctx, meter.AuthInput{User: "acme", Org: "acme", Service: "agent", AmountCents: 5})

	_, chatSpan := infer.StartGenAISpan(ctx, "hanzo", "chat", "zen5-flash", "acme", "")
	chatSpan.End()

	tctx, toolSpan := tr.Start(ctx, "agent.tool search", trace.WithSpanKind(trace.SpanKindInternal))
	if toolSpan.IsRecording() {
		toolSpan.SetAttributes(
			attribute.String(tasktrace.AttrGenAIOperationName, tasktrace.OpExecuteTool),
			attribute.String("gen_ai.tool.name", "search"),
			attribute.String(tasktrace.AttrGenAIToolType, "mcp"),
			attribute.String(tasktrace.AttrMCPMethodName, "tools/call"),
			attribute.String("hanzo.org", "acme"),
		)
		tasktrace.Stamp(tctx, toolSpan)
	}
	wire := map[string]string{}
	tasktrace.Inject(tctx, func(k, v string) { wire[k] = v })
	hopCtx := tasktrace.Extract(context.Background(), func(k string) string { return wire[k] })

	rctx, retSpan := otel.Tracer("hanzo.ai/cloud/apps/search").Start(hopCtx, tasktrace.SpanRetrieval, trace.WithSpanKind(trace.SpanKindInternal))
	if retSpan.IsRecording() {
		retSpan.SetAttributes(
			attribute.String(tasktrace.AttrGenAIOperationName, tasktrace.OpRetrieval),
			attribute.Int(tasktrace.AttrGenAIRetrievalTopK, 10),
			attribute.String("hanzo.org", "acme"),
		)
		tasktrace.Stamp(rctx, retSpan)
	}
	_, embSpan := infer.StartGenAISpan(rctx, "hanzo", "embeddings", "bge-m3", "acme", "")
	embSpan.End()
	_, rrSpan := infer.StartGenAISpan(rctx, "hanzo", "rerank", "bge-reranker", "acme", "")
	rrSpan.End()
	retSpan.End()

	vfsTr := otel.Tracer("hanzo.ai/cloud/sdk/object")
	for _, op := range []string{"put", "get", "delete"} {
		_, vspan := vfsTr.Start(hopCtx, tasktrace.SpanVFS, trace.WithSpanKind(trace.SpanKindClient))
		if vspan.IsRecording() {
			vspan.SetAttributes(attribute.String("hanzo.vfs.operation", op), attribute.String("hanzo.org", "acme"))
			tasktrace.Stamp(hopCtx, vspan)
		}
		vspan.End()
	}

	dctx := tasktrace.Detach(context.Background(), hopCtx)
	clk := activation.Start()
	clk.Is(activation.Warm, true)
	clk.End(dctx, "sandbox", "acme", nil)

	_, _ = billing.Record(hopCtx, meter.Usage{User: "acme", Org: "acme", Provider: "ai", AmountCents: 5, Ref: "debit_micro"})
	toolSpan.End()
	root.End()
}

func BenchmarkSixOpInstrumentation_TracingOff(b *testing.B) {
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(noop.NewTracerProvider())
	b.Cleanup(func() { otel.SetTracerProvider(prev) })

	billing := meter.NewWithLedger(&recordingLedger{})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		runPureSixOpInstrumentation(context.Background(), billing)
	}
}

func BenchmarkSixOpInstrumentation_TracingOn(b *testing.B) {
	tp := sdktrace.NewTracerProvider()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	b.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})

	billing := meter.NewWithLedger(&recordingLedger{})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		runPureSixOpInstrumentation(context.Background(), billing)
	}
}
