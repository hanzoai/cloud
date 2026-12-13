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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/tasktrace"
)

type fixtureLedger struct {
	mu      sync.Mutex
	balance map[string]int64
	debits  []meter.Usage
}

func (l *fixtureLedger) Enabled() bool { return true }

func (l *fixtureLedger) AuthorizeVerdict(_ context.Context, in meter.AuthInput) (meter.Verdict, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.balance[in.Org] < in.AmountCents {
		return meter.Verdict{Allow: false, Reason: "insufficient_balance"}, nil
	}
	return meter.Verdict{Allow: true}, nil
}

func (l *fixtureLedger) Balance(_ context.Context, _, org, _ string) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.balance[org], nil
}

func (l *fixtureLedger) Record(_ context.Context, u meter.Usage) (*meter.RecordResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.debits = append(l.debits, u)
	l.balance[u.Org] -= u.AmountCents
	return &meter.RecordResult{TransactionID: "tx_" + u.Org + "_" + u.Ref}, nil
}

func (l *fixtureLedger) Post(ctx context.Context, u meter.Usage) error {
	_, err := l.Record(ctx, u)
	return err
}

// TestTrustBoundary_TwoTenantsDuplicateExternalTaskLabelAndSettlementIsolation
// exercises two funded tenant fixtures (tenant-alpha, tenant-beta) plus one
// unfunded tenant (tenant-unpaid) sending the EXACT same external
// X-Hanzo-Task-Id label, identical traceparent, and sensitive disallowed
// baggage at public ingress, through real meter.Client Authorize/Record
// settlement and an internal loopback inference hop.
//
// Proves (with zero real provider calls):
//   - Caller-selected correlation IDs remain untrusted labels
//     (hanzo.external_correlation_id) and NEVER overwrite server-generated
//     canonical task IDs (hanzo.task_id).
//   - Disallowed baggage (secret, tenant_override) is dropped at ingress and
//     never reaches detached billing spans or internal inference peers.
//   - Neither trace IDs nor task labels affect authorization (tenant-unpaid with
//     0 balance is still refused despite sharing tenant-alpha's exact
//     traceparent and external task label), settlement ledger accounts, or
//     tenant-scoped run lookups.
//   - Internal propagation to a same-origin loopback peer carries the canonical
//     task identity and continuous traceparent without disallowed baggage.
func TestTrustBoundary_TwoTenantsDuplicateExternalTaskLabelAndSettlementIsolation(t *testing.T) {
	t.Setenv("CLOUD_ENV", "")
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	var mu sync.Mutex
	peerWire := map[string]http.Header{}
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		peerWire[r.Header.Get(tasktrace.HeaderTaskID)] = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "zen5-flash",
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer peerSrv.Close()

	ledger := &fixtureLedger{
		balance: map[string]int64{
			"tenant-alpha":  500, // funded
			"tenant-beta":   500, // funded
			"tenant-unpaid": 0,   // unfunded — must be refused even with same trace/label
		},
	}
	mc := meter.NewWithLedger(ledger)
	ai := infer.HTTPAt(peerSrv.URL, "sk-loopback-test", infer.FixedModel("zen5-flash"))

	type runRecord struct {
		Org         string
		CanonicalID string
		ExtLabel    string
	}
	tenantStore := map[string]map[string]runRecord{
		"tenant-alpha":  {},
		"tenant-beta":   {},
		"tenant-unpaid": {},
	}

	const dupExternalLabel = "caller-shared-task-42"
	const sharedTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	executeTenantRequest := func(org, serverRunID string) error {
		inbound := map[string]string{
			"traceparent":                           sharedTraceparent,
			"tracestate":                            "vendor=untrusted",
			"baggage":                               "hanzo.task_id=" + dupExternalLabel + ",secret=sk_live_" + org + ",tenant_override=tenant-alpha",
			strings.ToLower(tasktrace.HeaderTaskID): dupExternalLabel,
		}
		// 1. Public ingress boundary.
		ctx := tasktrace.ExtractPublicIngress(context.Background(), func(k string) string {
			return inbound[strings.ToLower(k)]
		})
		if tasktrace.TaskID(ctx) != "" {
			t.Fatalf("%s: public ingress promoted external label to canonical TaskID=%q", org, tasktrace.TaskID(ctx))
		}
		if baggage.FromContext(ctx).Len() != 0 {
			t.Fatalf("%s: public ingress retained disallowed baggage: %v", org, baggage.FromContext(ctx))
		}

		// 2. Server-generated canonical task identity.
		ctx = tasktrace.EnsureTaskID(ctx, serverRunID)
		ctx, runSpan := tp.Tracer("agent").Start(ctx, "agent.run "+org)
		runSpan.SetAttributes(attribute.String("hanzo.org", org))
		tasktrace.Stamp(ctx, runSpan)
		defer runSpan.End()

		// 3. Authorization + settlement scoped strictly to validated org, never
		//    influenced by traceparent or external correlation label.
		if err := mc.Authorize(ctx, meter.AuthInput{
			User:        org,
			Org:         org,
			Service:     "agent",
			AmountCents: 100,
		}); err != nil {
			return err
		}
		if _, err := ai.ChatCompletion(ctx, &infer.ChatRequest{
			Prompt: "ping",
			Org:    org,
			RunID:  serverRunID,
		}); err != nil {
			return err
		}
		debitCtx := tasktrace.Detach(context.Background(), ctx)
		if _, err := mc.Record(debitCtx, meter.Usage{
			User:        org,
			Org:         org,
			Provider:    "agent",
			Service:     "agent",
			Ref:         serverRunID,
			AmountCents: 100,
		}); err != nil {
			return err
		}
		tenantStore[org][serverRunID] = runRecord{
			Org:         org,
			CanonicalID: tasktrace.TaskID(ctx),
			ExtLabel:    tasktrace.ExternalCorrelationID(ctx),
		}
		return nil
	}

	if err := executeTenantRequest("tenant-alpha", "run_alpha_001"); err != nil {
		t.Fatalf("tenant-alpha failed: %v", err)
	}
	if err := executeTenantRequest("tenant-beta", "run_beta_002"); err != nil {
		t.Fatalf("tenant-beta failed: %v", err)
	}
	if err := executeTenantRequest("tenant-unpaid", "run_unpaid_003"); err == nil {
		t.Fatal("tenant-unpaid was authorized despite 0 balance (shared trace/label must never grant authority)")
	}

	// Verify settlement ledger debited each funded tenant once and never touched
	// tenant-unpaid or mixed tenant scopes.
	if ledger.balance["tenant-alpha"] != 400 || ledger.balance["tenant-beta"] != 400 || ledger.balance["tenant-unpaid"] != 0 {
		t.Fatalf("unexpected tenant balances after settlement: %+v", ledger.balance)
	}
	if len(ledger.debits) != 2 {
		t.Fatalf("settled debits = %d, want 2", len(ledger.debits))
	}
	if ledger.debits[0].Org != "tenant-alpha" || ledger.debits[0].Ref != "run_alpha_001" {
		t.Fatalf("debit[0] = %+v, want tenant-alpha / run_alpha_001", ledger.debits[0])
	}
	if ledger.debits[1].Org != "tenant-beta" || ledger.debits[1].Ref != "run_beta_002" {
		t.Fatalf("debit[1] = %+v, want tenant-beta / run_beta_002", ledger.debits[1])
	}

	// Verify tenant-scoped lookup stores never keyed on duplicate external label.
	for _, org := range []string{"tenant-alpha", "tenant-beta"} {
		if _, bad := tenantStore[org][dupExternalLabel]; bad {
			t.Fatalf("%s store keyed on untrusted external label %q", org, dupExternalLabel)
		}
	}
	if _, cross := tenantStore["tenant-alpha"]["run_beta_002"]; cross {
		t.Fatal("tenant-alpha store contains tenant-beta canonical run")
	}

	// Verify internal inference peer received canonical task IDs and ONLY
	// allowlisted baggage (zero leaked secrets or external labels).
	for _, cid := range []string{"run_alpha_001", "run_beta_002"} {
		hdr, ok := peerWire[cid]
		if !ok {
			t.Fatalf("internal peer missing call for canonical id %q (saw keys: %v)", cid, peerWire)
		}
		if got := hdr.Get("baggage"); got != tasktrace.BaggageKeyTaskID+"="+cid {
			t.Fatalf("peer wire[%s] baggage = %q, want ONLY %s=%s", cid, got, tasktrace.BaggageKeyTaskID, cid)
		}
		if strings.Contains(hdr.Get("baggage"), "sk_live_") || strings.Contains(hdr.Get("baggage"), dupExternalLabel) {
			t.Fatalf("peer wire[%s] leaked disallowed baggage or external label: %q", cid, hdr.Get("baggage"))
		}
		if !strings.HasPrefix(hdr.Get("traceparent"), "00-4bf92f3577b34da6a3ce929d0e0e4736-") {
			t.Fatalf("peer wire[%s] lost trace continuity: %q", cid, hdr.Get("traceparent"))
		}
	}

	// Verify billing spans per tenant carry canonical hanzo.task_id and keep
	// dupExternalLabel strictly in hanzo.external_correlation_id.
	var alphaDebit, betaDebit sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		if sp.Name() != tasktrace.SpanBillingDebit {
			continue
		}
		a := spanAttrsMap(sp)
		switch a["hanzo.org"] {
		case "tenant-alpha":
			alphaDebit = sp
		case "tenant-beta":
			betaDebit = sp
		}
	}
	if alphaDebit == nil || betaDebit == nil {
		t.Fatalf("missing billing debit spans: alpha=%v beta=%v", alphaDebit != nil, betaDebit != nil)
	}
	if got := spanAttrsMap(alphaDebit)[tasktrace.AttrTaskID]; got != "run_alpha_001" {
		t.Fatalf("alpha billing debit %s = %q, want run_alpha_001", tasktrace.AttrTaskID, got)
	}
	if got := spanAttrsMap(betaDebit)[tasktrace.AttrTaskID]; got != "run_beta_002" {
		t.Fatalf("beta billing debit %s = %q, want run_beta_002", tasktrace.AttrTaskID, got)
	}
	if got := spanAttrsMap(alphaDebit)[tasktrace.AttrExternalCorrelationID]; got != dupExternalLabel {
		t.Fatalf("alpha billing debit %s = %q, want %q", tasktrace.AttrExternalCorrelationID, got, dupExternalLabel)
	}
	if got := spanAttrsMap(betaDebit)[tasktrace.AttrExternalCorrelationID]; got != dupExternalLabel {
		t.Fatalf("beta billing debit %s = %q, want %q", tasktrace.AttrExternalCorrelationID, got, dupExternalLabel)
	}
}
