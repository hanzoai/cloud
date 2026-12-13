package meter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"hanzo.ai/cloud/sdk/tasktrace"
	"hanzo.ai/decimal"
	hz "hanzo.ai/money"
)

type stubLedger struct {
	mu      sync.Mutex
	verdict Verdict
	authErr error
	recErr  error
	posted  []Usage
	done    chan struct{}
}

func (s *stubLedger) Enabled() bool { return true }
func (s *stubLedger) AuthorizeVerdict(context.Context, AuthInput) (Verdict, error) {
	return s.verdict, s.authErr
}
func (s *stubLedger) Balance(context.Context, string, string, string) (int64, error) { return 0, nil }
func (s *stubLedger) Record(_ context.Context, u Usage) (*RecordResult, error) {
	if s.recErr != nil {
		return nil, s.recErr
	}
	s.mu.Lock()
	s.posted = append(s.posted, u)
	ch := s.done
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return &RecordResult{TransactionID: "tx_1"}, nil
}
func (s *stubLedger) Post(ctx context.Context, u Usage) error {
	_, err := s.Record(ctx, u)
	return err
}

func billingAttrs(sp sdktrace.ReadOnlySpan) map[string]string {
	out := make(map[string]string, len(sp.Attributes()))
	for _, kv := range sp.Attributes() {
		out[string(kv.Key)] = kv.Value.Emit()
	}
	return out
}

func TestBillingOperationsEmitSpansUnderUnifiedTaskID(t *testing.T) {
	t.Setenv("CLOUD_ENV", "")
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	m, err := baggage.NewMember("hanzo.task_id", "task_bill_001")
	if err != nil {
		t.Fatalf("baggage member: %v", err)
	}
	b, err := baggage.New(m)
	if err != nil {
		t.Fatalf("baggage: %v", err)
	}
	ctx := baggage.ContextWithBaggage(context.Background(), b)
	ctx, root := tp.Tracer("test").Start(ctx, "task.root")

	l := &stubLedger{verdict: Verdict{Allow: true}}
	c := NewWithLedger(l)
	if err := c.Authorize(ctx, AuthInput{User: "acme", Org: "acme", Service: "ai", AmountCents: 10}); err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if _, err := c.Record(ctx, Usage{User: "acme", Org: "acme", Provider: "ai", AmountCents: 10, TotalTokens: 42}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := c.Post(ctx, Usage{User: "acme", Org: "acme", Provider: "ai", AmountCents: 5}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	root.End()

	// Bare call without task id omits hanzo.task_id.
	if err := c.Authorize(context.Background(), AuthInput{User: "acme", Org: "acme"}); err != nil {
		t.Fatalf("bare Authorize: %v", err)
	}

	var authSpans, debitSpans []sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		switch sp.Name() {
		case tasktrace.SpanBillingAuthorize:
			authSpans = append(authSpans, sp)
		case tasktrace.SpanBillingDebit:
			debitSpans = append(debitSpans, sp)
		}
	}
	if len(authSpans) != 2 || len(debitSpans) != 2 {
		t.Fatalf("auth=%d debit=%d, want 2 and 2", len(authSpans), len(debitSpans))
	}
	// Task-scoped authorize & debits join the root trace and carry hanzo.task_id.
	for _, sp := range []sdktrace.ReadOnlySpan{authSpans[0], debitSpans[0], debitSpans[1]} {
		if sp.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("%s not in root trace", sp.Name())
		}
		a := billingAttrs(sp)
		if a[tasktrace.AttrTaskID] != "task_bill_001" {
			t.Errorf("%s %s = %q, want task_bill_001", sp.Name(), tasktrace.AttrTaskID, a[tasktrace.AttrTaskID])
		}
		if a["hanzo.org"] != "acme" {
			t.Errorf("%s hanzo.org = %q, want acme", sp.Name(), a["hanzo.org"])
		}
	}
	if got := billingAttrs(debitSpans[0])["hanzo.billing.ref"]; got == "" {
		t.Error("debit span missing sealed hanzo.billing.ref")
	}
	if got := billingAttrs(debitSpans[0])["hanzo.billing.transaction_id"]; got != "tx_1" {
		t.Errorf("transaction_id = %q, want tx_1", got)
	}
	if got, ok := billingAttrs(authSpans[1])[tasktrace.AttrTaskID]; ok {
		t.Errorf("bare authorize stamped %s=%q, want omitted", tasktrace.AttrTaskID, got)
	}
}

func TestBillingDeniedAndInvalidPathsRecordOutcomeAndErrors(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	ctx := tasktrace.WithTaskID(context.Background(), "task_bill_deny")
	l := &stubLedger{verdict: Verdict{Allow: false, Reason: "insufficient_balance"}}
	c := NewWithLedger(l)

	if err := c.Authorize(ctx, AuthInput{User: "acme", Org: "acme", AmountCents: 10}); err == nil {
		t.Fatal("denied authorize returned nil")
	}
	if _, err := c.Record(ctx, Usage{User: "acme", Org: "acme", Amount: hz.New(decimal.New(-5, 2), credit)}); err == nil {
		t.Fatal("negative debit returned nil")
	}
	if err := c.Post(ctx, Usage{User: "acme", AmountCents: 5}); err == nil {
		t.Fatal("org-less post returned nil")
	}
	if len(l.posted) != 0 {
		t.Fatalf("ledger received %d debits for invalid usage, want 0", len(l.posted))
	}

	ended := sr.Ended()
	if len(ended) != 3 {
		t.Fatalf("spans = %d, want 3", len(ended))
	}
	aAuth := billingAttrs(ended[0])
	if aAuth["hanzo.billing.outcome"] != "denied" || aAuth["hanzo.billing.reason"] != "insufficient_balance" {
		t.Errorf("denied authorize attrs = %+v", aAuth)
	}
	if aAuth[tasktrace.AttrTaskID] != "task_bill_deny" {
		t.Errorf("denied authorize task_id = %q, want task_bill_deny", aAuth[tasktrace.AttrTaskID])
	}
	for i, op := range []string{"debit", "post"} {
		sp := ended[i+1]
		a := billingAttrs(sp)
		if sp.Status().Code != codes.Error || a["hanzo.billing.outcome"] != "error" || a["hanzo.billing.operation"] != op {
			t.Errorf("invalid %s span status=%v attrs=%+v, want Error", op, sp.Status().Code, a)
		}
		if a[tasktrace.AttrTaskID] != "task_bill_deny" {
			t.Errorf("invalid %s span task_id = %q, want task_bill_deny", op, a[tasktrace.AttrTaskID])
		}
	}
}

func TestBillingMiddlewareCorrelatesAuthorizeAndDetachedDebitUnderTaskID(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	l := &stubLedger{verdict: Verdict{Allow: true}, done: make(chan struct{}, 1)}
	c := NewWithLedger(l)
	mw := c.Middleware(MiddlewareConfig{
		Provider: "search",
		Price:    func(*http.Request, int, AuthInput) int64 { return 7 },
	})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	reqCtx, cancel := context.WithCancel(tasktrace.WithTaskID(context.Background(), "task_mw_bill_1"))
	reqCtx, root := tp.Tracer("test").Start(reqCtx, "http.request")
	req := httptest.NewRequest(http.MethodPost, "/v1/search", nil).WithContext(reqCtx)
	req.Header.Set(HeaderOrgID, "acme")
	req.Header.Set(HeaderUserID, "u-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	cancel()
	root.End()

	select {
	case <-l.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async middleware debit")
	}

	// Wait briefly for the debit span's defer span.End() after ledger.Record returns.
	deadline := time.Now().Add(2 * time.Second)
	var authSpan, debitSpan sdktrace.ReadOnlySpan
	for time.Now().Before(deadline) {
		authSpan, debitSpan = nil, nil
		for _, sp := range sr.Ended() {
			switch sp.Name() {
			case tasktrace.SpanBillingAuthorize:
				authSpan = sp
			case tasktrace.SpanBillingDebit:
				debitSpan = sp
			}
		}
		if authSpan != nil && debitSpan != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if authSpan == nil || debitSpan == nil {
		t.Fatalf("missing billing spans: auth=%v debit=%v", authSpan != nil, debitSpan != nil)
	}
	for _, sp := range []sdktrace.ReadOnlySpan{authSpan, debitSpan} {
		if sp.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("%s trace %s != root trace %s", sp.Name(), sp.SpanContext().TraceID(), root.SpanContext().TraceID())
		}
		if sp.Parent().SpanID() != root.SpanContext().SpanID() {
			t.Errorf("%s parent %s != root span %s", sp.Name(), sp.Parent().SpanID(), root.SpanContext().SpanID())
		}
		if got := billingAttrs(sp)[tasktrace.AttrTaskID]; got != "task_mw_bill_1" {
			t.Errorf("%s %s = %q, want task_mw_bill_1", sp.Name(), tasktrace.AttrTaskID, got)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.posted) != 1 || l.posted[0].RequestID != "task_mw_bill_1" {
		t.Errorf("posted usage = %+v, want RequestID=task_mw_bill_1", l.posted)
	}
}
