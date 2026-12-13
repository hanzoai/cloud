package infer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"hanzo.ai/cloud/sdk/tasktrace"
)

func ctxWithTaskBaggage(t *testing.T, taskID string) context.Context {
	t.Helper()
	m, err := baggage.NewMember("hanzo.task_id", taskID)
	if err != nil {
		t.Fatalf("baggage member: %v", err)
	}
	b, err := baggage.New(m)
	if err != nil {
		t.Fatalf("baggage: %v", err)
	}
	return baggage.ContextWithBaggage(context.Background(), b)
}

func TestModelCallsCarryUnifiedTaskID(t *testing.T) {
	sr := spanRecorder(t)
	type wireSeen struct {
		path        string
		traceparent string
		taskID      string
	}
	var seen []wireSeen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, wireSeen{
			path:        r.URL.Path,
			traceparent: r.Header.Get("traceparent"),
			taskID:      r.Header.Get(tasktrace.HeaderTaskID),
		})
		switch r.URL.Path {
		case "/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"index": 0, "embedding": []float32{0.1, 0.2}}},
			})
		case "/rerank":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"index": 0, "relevance_score": 0.9}},
			})
		case "/audio/transcriptions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "hello world"})
		default:
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"model\":\"zen5-flash\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "zen5-flash",
				"choices": []map[string]any{{
					"message":       map[string]any{"role": "assistant", "content": "ok"},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
			})
		}
	}))
	defer srv.Close()

	ai := HTTPAt(srv.URL, "sk-test", FixedModel("zen5-flash"))
	const taskID = "task_unified_001"
	ctx := ctxWithTaskBaggage(t, taskID)

	if _, err := ai.ChatCompletion(ctx, &ChatRequest{Prompt: "hi", Org: "acme", RunID: "run_abc"}); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if sc, ok := ai.(StreamCompleter); ok {
		if _, err := sc.ChatStream(tasktrace.WithTaskID(context.Background(), taskID), &ChatRequest{Prompt: "hi", Org: "acme"}, func(string) error { return nil }); err != nil {
			t.Fatalf("ChatStream: %v", err)
		}
	}
	if _, err := ai.Embed(ctx, &EmbedRequest{Model: "bge-m3", Inputs: []string{"hello"}, Org: "acme"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if _, err := ai.Rerank(ctx, &RerankRequest{Model: "bge-reranker", Query: "q", Documents: []string{"d1"}, Org: "acme"}); err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	if tr, ok := ai.(Transcriber); ok {
		if _, err := tr.Transcribe(ctx, &TranscribeRequest{Model: "whisper-1", Audio: []byte("wav"), Name: "a.wav", Org: "acme"}); err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
	}

	ended := sr.Ended()
	if len(ended) != 5 {
		t.Fatalf("gen_ai spans = %d, want 5 (chat, stream, embeddings, rerank, transcriptions)", len(ended))
	}
	if len(seen) != len(ended) {
		t.Fatalf("gateway saw %d requests, want %d", len(seen), len(ended))
	}
	for i, sp := range ended {
		got, ok := spanAttr(sp, tasktrace.AttrTaskID)
		if !ok || got != taskID {
			t.Errorf("span %q: %s = %q (present=%v), want %q", sp.Name(), tasktrace.AttrTaskID, got, ok, taskID)
		}
		if seen[i].taskID != taskID {
			t.Errorf("wire[%d] (%s) %s = %q, want %q", i, seen[i].path, tasktrace.HeaderTaskID, seen[i].taskID, taskID)
		}
		wantPrefix := "00-" + sp.SpanContext().TraceID().String() + "-" + sp.SpanContext().SpanID().String() + "-"
		if !strings.HasPrefix(seen[i].traceparent, wantPrefix) {
			t.Errorf("wire[%d] (%s) traceparent = %q, want prefix %q", i, seen[i].path, seen[i].traceparent, wantPrefix)
		}
	}
}

func TestModelCallFallsBackToRunIDAndOmitsWhenEmpty(t *testing.T) {
	sr := spanRecorder(t)
	srv := chatServer(t, "zen5-flash")
	ai := HTTPAt(srv.URL, "sk-test", FixedModel("zen5-flash"))

	if _, err := ai.ChatCompletion(context.Background(), &ChatRequest{Prompt: "hi", Org: "acme", RunID: "run_only_1"}); err != nil {
		t.Fatalf("ChatCompletion with RunID: %v", err)
	}
	if _, err := ai.ChatCompletion(context.Background(), &ChatRequest{Prompt: "hi", Org: "acme"}); err != nil {
		t.Fatalf("ChatCompletion bare: %v", err)
	}

	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("spans = %d, want 2", len(ended))
	}
	if got, ok := spanAttr(ended[0], tasktrace.AttrTaskID); !ok || got != "run_only_1" {
		t.Errorf("RunID fallback: %s = %q (present=%v), want run_only_1", tasktrace.AttrTaskID, got, ok)
	}
	if got, ok := spanAttr(ended[1], tasktrace.AttrTaskID); ok {
		t.Errorf("bare call stamped %s=%q, want omitted", tasktrace.AttrTaskID, got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestViaPreservesWirePropagationAndEmbedDecodeErrorSetsSpanError(t *testing.T) {
	sr := spanRecorder(t)

	var seenTraceparent, seenBaggage, seenTaskID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenTraceparent = r.Header.Get("traceparent")
		seenBaggage = r.Header.Get("baggage")
		seenTaskID = r.Header.Get(tasktrace.HeaderTaskID)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/embeddings" {
			_, _ = w.Write([]byte(`{not-json`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "zen5-flash",
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "via-ok"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	base := HTTPM2M(srv.URL, srv.URL+"/token", "cid", "csec", FixedModel("zen5-flash"))
	via, ok := Via(base, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return http.DefaultTransport.RoundTrip(req)
	}))
	if !ok {
		t.Fatal("Via returned ok=false for M2M client")
	}

	ctx := tasktrace.WithTaskID(context.Background(), "task_via_007")
	if _, err := via.ChatCompletion(ctx, &ChatRequest{Prompt: "hi", Org: "acme"}); err != nil {
		t.Fatalf("Via ChatCompletion: %v", err)
	}
	if seenTaskID != "task_via_007" {
		t.Errorf("Via %s = %q, want task_via_007", tasktrace.HeaderTaskID, seenTaskID)
	}
	if !strings.Contains(seenBaggage, tasktrace.BaggageKeyTaskID+"=task_via_007") {
		t.Errorf("Via baggage = %q, want %s=task_via_007", seenBaggage, tasktrace.BaggageKeyTaskID)
	}
	if !strings.HasPrefix(seenTraceparent, "00-") {
		t.Errorf("Via traceparent = %q, want valid W3C traceparent", seenTraceparent)
	}

	// Embed JSON decode failure must mark its span codes.Error.
	if _, err := via.Embed(ctx, &EmbedRequest{Model: "bge-m3", Inputs: []string{"x"}, Org: "acme"}); err == nil {
		t.Fatal("Embed invalid JSON returned nil error")
	}
	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("spans = %d, want 2", len(ended))
	}
	if ended[1].Status().Code != codes.Error {
		t.Errorf("Embed decode error span status = %v, want Error", ended[1].Status().Code)
	}
	if got, ok := spanAttr(ended[1], tasktrace.AttrTaskID); !ok || got != "task_via_007" {
		t.Errorf("Embed error span %s = %q (ok=%v), want task_via_007", tasktrace.AttrTaskID, got, ok)
	}
}

// TestInferenceTransport_TrustBoundary_DisallowedBaggageRemoteAndCrossOriginRedirect
// is a loopback-only negative/positive test suite proving:
//  1. Disallowed baggage keys (secret, tenant_override, etc.) and untrusted
//     external correlation labels are NEVER forwarded, even to an internal peer.
//  2. Cross-origin HTTP redirects (different loopback port/origin) strip
//     traceparent, tracestate, baggage, and X-Hanzo-Task-Id on both default
//     (HTTPAt) and internal-peer (Via) transports.
//  3. Remote external destinations (non-loopback/non-internal hostnames on the
//     default transport, exercised over a loopback RoundTripper with zero real
//     provider network calls) receive NO traceparent, tracestate, baggage, or
//     internal task IDs.
func TestInferenceTransport_TrustBoundary_DisallowedBaggageRemoteAndCrossOriginRedirect(t *testing.T) {
	_ = spanRecorder(t)

	mTask, _ := baggage.NewMember(tasktrace.BaggageKeyTaskID, "run_canon_77")
	mSecret, _ := baggage.NewMember("secret", "sk_live_sensitive")
	mTenant, _ := baggage.NewMember("tenant_override", "other-org")
	dirtyBag, _ := baggage.New(mTask, mSecret, mTenant)
	ctx := baggage.ContextWithBaggage(
		tasktrace.WithExternalCorrelationID(
			tasktrace.WithTaskID(context.Background(), "run_canon_77"),
			"untrusted_caller_label",
		),
		dirtyBag,
	)

	// 1. Disallowed baggage is stripped on internal loopback peer while canonical
	//    hanzo.task_id and traceparent continue cleanly.
	var peerHeaders http.Header
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "zen5-flash",
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer peerSrv.Close()

	aiPeer := HTTPAt(peerSrv.URL, "sk-test", FixedModel("zen5-flash"))
	if _, err := aiPeer.ChatCompletion(ctx, &ChatRequest{Prompt: "hi", Org: "acme"}); err != nil {
		t.Fatalf("peer ChatCompletion: %v", err)
	}
	if got := peerHeaders.Get(tasktrace.HeaderTaskID); got != "run_canon_77" {
		t.Fatalf("internal peer %s = %q, want run_canon_77", tasktrace.HeaderTaskID, got)
	}
	if got := peerHeaders.Get("baggage"); got != tasktrace.BaggageKeyTaskID+"=run_canon_77" {
		t.Fatalf("internal peer baggage = %q, want ONLY allowlisted %s=run_canon_77", got, tasktrace.BaggageKeyTaskID)
	}
	if strings.Contains(peerHeaders.Get("baggage"), "sk_live_sensitive") || strings.Contains(peerHeaders.Get("baggage"), "other-org") {
		t.Fatalf("disallowed baggage leaked to internal peer: %q", peerHeaders.Get("baggage"))
	}

	// 2. Cross-origin redirect between two distinct loopback origins (ports) MUST
	//    strip traceparent, tracestate, baggage, and X-Hanzo-Task-Id before the
	//    redirected hop hits the target server.
	var redirectOriginHdrs, redirectTargetHdrs http.Header
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHdrs = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "zen5-flash",
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "redirected"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectOriginHdrs = r.Header.Clone()
		http.Redirect(w, r, targetSrv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer originSrv.Close()

	for _, tc := range []struct {
		name   string
		client Client
	}{
		{"default-transport", HTTPAt(originSrv.URL, "sk-test", FixedModel("zen5-flash"))},
		{"internal-via-transport", func() Client {
			base := HTTPM2M(originSrv.URL, originSrv.URL+"/token", "cid", "csec", FixedModel("zen5-flash"))
			v, ok := Via(base, http.DefaultTransport)
			if !ok {
				t.Fatal("Via returned ok=false")
			}
			return v
		}()},
	} {
		t.Run("cross-origin-redirect/"+tc.name, func(t *testing.T) {
			redirectOriginHdrs, redirectTargetHdrs = nil, nil
			if _, err := tc.client.ChatCompletion(ctx, &ChatRequest{Prompt: "hi", Org: "acme"}); err != nil {
				t.Fatalf("ChatCompletion across redirect: %v", err)
			}
			if redirectOriginHdrs.Get(tasktrace.HeaderTaskID) != "run_canon_77" {
				t.Fatalf("origin hop missing canonical %s: %q", tasktrace.HeaderTaskID, redirectOriginHdrs.Get(tasktrace.HeaderTaskID))
			}
			for _, forbidden := range []string{"traceparent", "tracestate", "baggage", tasktrace.HeaderTaskID} {
				if v := redirectTargetHdrs.Get(forbidden); v != "" {
					t.Errorf("cross-origin redirect leaked header %s=%q to %s", forbidden, v, targetSrv.URL)
				}
			}
		})
	}

	// 3. Remote external egress (non-internal hostname on default transport) MUST
	//    NOT receive traceparent, tracestate, baggage, or internal task IDs — even
	//    if pre-populated on the request. Verified completely offline via a local
	//    capture RoundTripper (no real DNS or external provider calls).
	var remoteSeen http.Header
	remoteRT := newTraceTransport("https://external-provider.example.test/v1", nil)
	remoteRT.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		remoteSeen = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       http.NoBody,
		}, nil
	})
	remoteReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://external-provider.example.test/v1/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	remoteReq.Header.Set("baggage", "secret=preexisting")
	remoteReq.Header.Set("tracestate", "vendor=preexisting")
	remoteReq.Header.Set(tasktrace.HeaderTaskID, "run_canon_77")
	resp, err := remoteRT.RoundTrip(remoteReq)
	if err != nil {
		t.Fatalf("remote RoundTrip: %v", err)
	}
	_ = resp.Body.Close()
	for _, forbidden := range []string{"traceparent", "tracestate", "baggage", tasktrace.HeaderTaskID} {
		if v := remoteSeen.Get(forbidden); v != "" {
			t.Errorf("remote egress leaked header %s=%q to external host", forbidden, v)
		}
	}
}
