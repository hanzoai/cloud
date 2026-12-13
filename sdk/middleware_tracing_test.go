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

package cloud

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"hanzo.ai/cloud/sdk/tasktrace"
	"zap-proto.io/zip"
)

// newRecordingTracer wires httpTracer to an in-memory SpanRecorder so a test can
// assert what the middleware emitted WITHOUT a live collector. It rebinds the
// package-level httpTracer (restored via t.Cleanup) rather than touching the OTel
// global — the global's first-writer-wins delegation makes it unusable across
// tests, and the middleware reads httpTracer directly.
func newRecordingTracer(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := httpTracer
	httpTracer = tp.Tracer(TracerName)
	t.Cleanup(func() { httpTracer = prev; _ = tp.Shutdown(t.Context()) })
	return sr
}

func attrOf(s sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func findSpan(spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	for _, s := range spans {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

// TestTracingMiddleware_EmitsServerSpan drives a real request through a zip app
// with the middleware and asserts a SERVER span with the HTTP semantic-convention
// attributes and the mapped status.
func TestTracingMiddleware_EmitsServerSpan(t *testing.T) {
	sr := newRecordingTracer(t)

	app := zip.New(zip.Config{})
	app.Use(TracingMiddleware())
	app.Raw(http.MethodGet, "/v1/models", func(c *zip.Ctx) error {
		return c.JSON(200, map[string]string{"ok": "yes"})
	})

	req := httptest.NewRequest("GET", "/v1/models", nil)
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	spans := sr.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}
	s := spans[0]
	if s.Name() != "GET /v1/models" {
		t.Errorf("span name = %q, want %q", s.Name(), "GET /v1/models")
	}
	if s.SpanKind() != trace.SpanKindServer {
		t.Errorf("span kind = %v, want Server", s.SpanKind())
	}
	if v, ok := attrOf(s, "http.request.method"); !ok || v.AsString() != "GET" {
		t.Errorf("http.request.method = %v (ok=%v), want GET", v.AsString(), ok)
	}
	if v, ok := attrOf(s, "http.route"); !ok || v.AsString() != "/v1/models" {
		t.Errorf("http.route = %v (ok=%v), want /v1/models", v.AsString(), ok)
	}
	if v, ok := attrOf(s, "http.response.status_code"); !ok || v.AsInt64() != 200 {
		t.Errorf("http.response.status_code = %d (ok=%v), want 200", v.AsInt64(), ok)
	}
	if s.Status().Code != codes.Ok {
		t.Errorf("status code = %v, want Ok", s.Status().Code)
	}
}

// TestTracingMiddleware_PropagatesContext proves the span written onto the
// request context parents a downstream (handler-created) span — the invariant
// that makes an agent run one trace tree (request → run → step → chat).
func TestTracingMiddleware_PropagatesContext(t *testing.T) {
	sr := newRecordingTracer(t)

	app := zip.New(zip.Config{})
	app.Use(TracingMiddleware())
	app.Raw(http.MethodPost, "/v1/agent/run", func(c *zip.Ctx) error {
		// Downstream span opened off c.Context() — exactly how clients/agents and
		// sdk/infer/http.go open their spans.
		_, child := httpTracer.Start(c.Context(), "agent.run")
		child.End()
		return c.JSON(200, map[string]string{"ok": "yes"})
	})

	req := httptest.NewRequest("POST", "/v1/agent/run", nil)
	if _, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
		t.Fatalf("app.Test: %v", err)
	}

	spans := sr.Ended()
	if len(spans) != 2 {
		t.Fatalf("recorded %d spans, want 2 (server + child)", len(spans))
	}
	server := findSpan(spans, "POST /v1/agent/run")
	child := findSpan(spans, "agent.run")
	if server == nil || child == nil {
		t.Fatalf("missing spans: server=%v child=%v", server != nil, child != nil)
	}
	if child.Parent().SpanID() != server.SpanContext().SpanID() {
		t.Errorf("child not parented under server span: child.parent=%v server=%v",
			child.Parent().SpanID(), server.SpanContext().SpanID())
	}
	if child.SpanContext().TraceID() != server.SpanContext().TraceID() {
		t.Errorf("child/server trace IDs differ: %v vs %v",
			child.SpanContext().TraceID(), server.SpanContext().TraceID())
	}
}

// TestTracingMiddleware_ErrorStatus maps a 5xx to an error span status.
func TestTracingMiddleware_ErrorStatus(t *testing.T) {
	sr := newRecordingTracer(t)

	app := zip.New(zip.Config{})
	app.Use(TracingMiddleware())
	app.Raw(http.MethodGet, "/v1/boom", func(c *zip.Ctx) error {
		return zip.Errorf(500, "boom")
	})

	req := httptest.NewRequest("GET", "/v1/boom", nil)
	if _, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	spans := sr.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}
	if spans[0].Status().Code != codes.Error {
		t.Errorf("status = %v, want Error", spans[0].Status().Code)
	}
}

// TestTracingMiddleware_SkipsNoise asserts health/metrics + non-/v1 paths open no
// span, so probes and static paths never flood the trace store.
func TestTracingMiddleware_SkipsNoise(t *testing.T) {
	sr := newRecordingTracer(t)

	app := zip.New(zip.Config{})
	app.Use(TracingMiddleware())
	app.Raw(http.MethodGet, "/v1/agent/health", func(c *zip.Ctx) error { return c.JSON(200, "ok") })
	app.Raw(http.MethodGet, "/healthz", func(c *zip.Ctx) error { return c.JSON(200, "ok") })
	app.Raw(http.MethodGet, "/", func(c *zip.Ctx) error { return c.JSON(200, "ok") })

	for _, p := range []string{"/v1/agent/health", "/healthz", "/"} {
		if _, err := app.Test(httptest.NewRequest("GET", p, nil), zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
			t.Fatalf("app.Test %s: %v", p, err)
		}
	}
	if n := len(sr.Ended()); n != 0 {
		t.Fatalf("recorded %d spans, want 0 (all skipped)", n)
	}
}

func TestTraceable(t *testing.T) {
	cases := map[string]bool{
		"/v1/chat/completions": true,
		"/v1/models":           true,
		"/v1/agent/x/run":      true,
		"/mcp":                 true,
		"/v1/agent/health":     false,
		"/v1/kms/health":       false,
		"/healthz":             false,
		"/metrics":             false,
		"/":                    false,
		"/zap":                 false,
		"/assets/app.js":       false,
	}
	for path, want := range cases {
		if got := traceable(path); got != want {
			t.Errorf("traceable(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestTracingMiddleware_JoinsTheCallersTrace is the correlation contract: a
// request that arrives carrying trace context is recorded IN that trace, not in a
// new one of its own.
//
// This is what makes a run's spans one chain across the fleet. The framework
// stamps a W3C traceparent at the edge and forwards it on every call it makes to
// another process, so the webhook, the plane hop that dispatches the agent and
// the run itself all arrive carrying the same id. Until this was extracted, each
// process started a fresh root and the three were three unrelated traces — every
// one of them individually well-formed, which is why nothing looked broken.
//
// It fails without the extraction: the middleware rooted its own trace and the
// assertion below reads a different id.
func TestTracingMiddleware_JoinsTheCallersTrace(t *testing.T) {
	sr := newRecordingTracer(t)

	app := zip.New(zip.Config{})
	app.Use(TracingMiddleware())
	app.Raw(http.MethodGet, "/v1/models", func(c *zip.Ctx) error { return c.JSON(200, map[string]string{"ok": "yes"}) })

	// A caller's trace, sampled, in the exact shape the framework forwards.
	const caller = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parent = "00f067aa0ba902b7"
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("traceparent", "00-"+caller+"-"+parent+"-01")
	if _, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
		t.Fatalf("request: %v", err)
	}

	span := findSpan(sr.Ended(), "GET /v1/models")
	if span == nil {
		t.Fatal("no server span recorded")
	}
	if got := span.SpanContext().TraceID().String(); got != caller {
		t.Fatalf("server span is in trace %q, want the caller's %q — the request "+
			"started a trace of its own, so its spans cannot be joined to the caller's", got, caller)
	}
	// The PARENT is the framework's own hop, not the caller's span id, and that is
	// correct rather than a near miss. The framework rewrites traceparent on the
	// way in — keeping the caller's trace id, substituting its own hop's span id —
	// before any of cloud's middleware runs, so the id extracted here names the hop
	// that actually handed us the request. It emits no OTel span of its own, which
	// leaves this span's parent dangling inside a valid trace; a waterfall renders
	// such a span as a root of what it can see, which is the honest picture. What
	// must NOT happen is a fresh trace, and that is what the assertion above pins.
	if !span.Parent().IsRemote() {
		t.Fatal("the extracted parent must be marked remote — it came off the wire")
	}
	// Sampling has to survive the join too. A parent that arrives sampled and a
	// child that is not recorded is the same silent drop in a different place.
	if !span.SpanContext().IsSampled() {
		t.Fatal("a span joined to a sampled caller must itself be sampled")
	}
}

// TestTracingMiddleware_RefusesAnUnusableCallerContext: a request that arrives
// with no trace context, or with a malformed or all-zero one, still gets a valid
// sampled trace — and never adopts the bogus id.
//
// Accepting an all-zero trace id is the failure worth naming: every broken sender
// emits the same one, so honouring it would merge unrelated requests from
// unrelated tenants into a single enormous trace. The framework rejects those and
// mints a fresh id before this middleware reads the header, so what extraction
// sees is always well-formed; this pins that the outcome is a real trace rather
// than the placeholder.
func TestTracingMiddleware_RefusesAnUnusableCallerContext(t *testing.T) {
	const zeros = "00000000000000000000000000000000"
	for _, tc := range []struct{ name, header string }{
		{"absent", ""},
		{"malformed", "not-a-traceparent"},
		{"all-zero trace id", "00-" + zeros + "-00f067aa0ba902b7-01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sr := newRecordingTracer(t)

			app := zip.New(zip.Config{})
			app.Use(TracingMiddleware())
			app.Raw(http.MethodGet, "/v1/models", func(c *zip.Ctx) error { return c.JSON(200, map[string]string{"ok": "yes"}) })

			req := httptest.NewRequest("GET", "/v1/models", nil)
			if tc.header != "" {
				req.Header.Set("traceparent", tc.header)
			}
			if _, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
				t.Fatalf("request: %v", err)
			}

			span := findSpan(sr.Ended(), "GET /v1/models")
			if span == nil {
				t.Fatal("no server span recorded")
			}
			id := span.SpanContext().TraceID()
			if !id.IsValid() {
				t.Fatal("a request with no usable caller context must still get a valid trace id")
			}
			if id.String() == zeros {
				t.Fatal("the all-zero placeholder was adopted as a trace id — every broken " +
					"sender would land in this one trace")
			}
			if !span.SpanContext().IsSampled() {
				t.Fatal("a minted trace must be sampled, or the request records nothing")
			}
		})
	}
}

// TestTracingMiddleware_ExtractsAndStampsTaskID proves the trust boundary
// between public ingress (TracingMiddleware) and authenticated internal peers
// (InternalTracingMiddleware):
//   - Public ingress downgrades caller X-Hanzo-Task-Id strictly to an untrusted
//     hanzo.external_correlation_id label (never setting authoritative
//     hanzo.task_id), strips disallowed caller baggage and tracestate, rejects
//     malformed headers, and still publishes zip.Traceparent for internal hops.
//   - Authenticated internal peers accept canonical hanzo.task_id and trace
//     continuity while stripping disallowed baggage members.
func TestTracingMiddleware_ExtractsAndStampsTaskID(t *testing.T) {
	sr := newRecordingTracer(t)

	var seenTaskID, seenExtCorr, seenTraceparent string
	var seenBagLen int
	var seenTraceStateLen int
	app := zip.New(zip.Config{})
	app.Use(TracingMiddleware())
	app.Raw(http.MethodGet, "/v1/models", func(c *zip.Ctx) error {
		seenTaskID = tasktrace.TaskID(c.Context())
		seenExtCorr = tasktrace.ExternalCorrelationID(c.Context())
		seenBagLen = baggage.FromContext(c.Context()).Len()
		seenTraceStateLen = trace.SpanContextFromContext(c.Context()).TraceState().Len()
		if zip.Traceparent != nil {
			seenTraceparent = zip.Traceparent(c.Context())
		}
		return c.JSON(200, map[string]string{"ok": "yes"})
	})

	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set(tasktrace.HeaderTaskID, "caller_corr_99")
	req.Header.Set("baggage", "secret=sk_live_leak,tenant_override=admin,hanzo.task_id=caller_bag_99")
	req.Header.Set("tracestate", "vendor=untrusted")
	if _, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
		t.Fatalf("request: %v", err)
	}
	if seenTaskID != "" {
		t.Fatalf("public ingress promoted caller header to authoritative TaskID = %q, want empty", seenTaskID)
	}
	if seenExtCorr != "caller_corr_99" {
		t.Fatalf("public ingress ExternalCorrelationID = %q, want caller_corr_99", seenExtCorr)
	}
	if seenBagLen != 0 {
		t.Fatalf("public ingress retained %d caller baggage members, want 0", seenBagLen)
	}
	if seenTraceStateLen != 0 {
		t.Fatalf("public ingress retained %d tracestate entries, want 0", seenTraceStateLen)
	}
	span := findSpan(sr.Ended(), "GET /v1/models")
	if span == nil {
		t.Fatal("no server span recorded")
	}
	if v, ok := attrOf(span, tasktrace.AttrTaskID); ok {
		t.Fatalf("public ingress server span stamped untrusted %s=%q, want omitted", tasktrace.AttrTaskID, v.AsString())
	}
	if v, ok := attrOf(span, tasktrace.AttrExternalCorrelationID); !ok || v.AsString() != "caller_corr_99" {
		t.Fatalf("server span %s = %q (ok=%v), want caller_corr_99", tasktrace.AttrExternalCorrelationID, v.AsString(), ok)
	}
	wantPrefix := "00-" + span.SpanContext().TraceID().String() + "-" + span.SpanContext().SpanID().String() + "-"
	if seenTraceparent == "" || len(seenTraceparent) < len(wantPrefix) || seenTraceparent[:len(wantPrefix)] != wantPrefix {
		t.Fatalf("zip.Traceparent(ctx) = %q, want prefix %q", seenTraceparent, wantPrefix)
	}

	// Malformed task id header must be rejected rather than stamped.
	sr2 := newRecordingTracer(t)
	badReq := httptest.NewRequest("GET", "/v1/models", nil)
	badReq.Header.Set(tasktrace.HeaderTaskID, "bad\r\ninjected")
	if _, err := app.Test(badReq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
		t.Fatalf("bad header request: %v", err)
	}
	if badSpan := findSpan(sr2.Ended(), "GET /v1/models"); badSpan != nil {
		if v, ok := attrOf(badSpan, tasktrace.AttrTaskID); ok {
			t.Fatalf("malformed header stamped %s=%q, want omitted", tasktrace.AttrTaskID, v.AsString())
		}
		if v, ok := attrOf(badSpan, tasktrace.AttrExternalCorrelationID); ok {
			t.Fatalf("malformed header stamped %s=%q, want omitted", tasktrace.AttrExternalCorrelationID, v.AsString())
		}
	}

	// Authenticated internal peer middleware (/mcp on private peer socket) accepts
	// canonical hanzo.task_id and traceparent while stripping disallowed baggage.
	sr3 := newRecordingTracer(t)
	var mcpTaskID, mcpDisallowedBag string
	var mcpTraceID string
	internalApp := zip.New(zip.Config{})
	internalApp.Use(InternalTracingMiddleware())
	internalApp.Raw(http.MethodPost, "/mcp", func(c *zip.Ctx) error {
		mcpTaskID = tasktrace.TaskID(c.Context())
		mcpDisallowedBag = baggage.FromContext(c.Context()).Member("secret").Value()
		mcpTraceID = trace.SpanContextFromContext(c.Context()).TraceID().String()
		return c.JSON(200, map[string]string{"ok": "yes"})
	})
	const mcpCallerTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	mcpReq := httptest.NewRequest("POST", "/mcp", nil)
	mcpReq.Header.Set("traceparent", "00-"+mcpCallerTrace+"-00f067aa0ba902b7-01")
	mcpReq.Header.Set(tasktrace.HeaderTaskID, "run_mcp_canonical_7")
	mcpReq.Header.Set("baggage", "hanzo.task_id=run_mcp_canonical_7,secret=must_drop")
	if _, err := internalApp.Test(mcpReq, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
		t.Fatalf("mcp request: %v", err)
	}
	if mcpTaskID != "run_mcp_canonical_7" {
		t.Fatalf("/mcp handler TaskID = %q, want run_mcp_canonical_7", mcpTaskID)
	}
	if mcpDisallowedBag != "" {
		t.Fatalf("/mcp handler leaked disallowed baggage secret=%q, want empty", mcpDisallowedBag)
	}
	if mcpTraceID != mcpCallerTrace {
		t.Fatalf("/mcp handler TraceID = %q, want %q", mcpTraceID, mcpCallerTrace)
	}
	mcpSpan := findSpan(sr3.Ended(), "POST /mcp")
	if mcpSpan == nil {
		t.Fatal("no POST /mcp server span recorded")
	}
	if v, ok := attrOf(mcpSpan, tasktrace.AttrTaskID); !ok || v.AsString() != "run_mcp_canonical_7" {
		t.Fatalf("POST /mcp span %s = %q (ok=%v), want run_mcp_canonical_7", tasktrace.AttrTaskID, v.AsString(), ok)
	}
}

// TestTracingMiddleware_DuplicateExternalTaskLabelsAcrossTwoTenants proves that
// two separate tenants supplying the EXACT same external X-Hanzo-Task-Id label
// (and even identical traceparent + disallowed baggage) on public ingress
// receive distinct server-generated canonical hanzo.task_id values, preserve
// tenant-scoped lookup and settlement isolation, and never leak baggage.
func TestTracingMiddleware_DuplicateExternalTaskLabelsAcrossTwoTenants(t *testing.T) {
	sr := newRecordingTracer(t)

	type settledRecord struct {
		TenantOrg   string
		CanonicalID string
		ExtLabel    string
	}
	// Tenant-scoped store + billing ledger fixtures keyed strictly by
	// (authenticated tenant org, server-generated canonical run id).
	tenantRuns := map[string]map[string]settledRecord{
		"tenant-alpha": {},
		"tenant-beta":  {},
	}
	serverRunIDs := map[string]string{
		"tenant-alpha": "run_alpha_server_001",
		"tenant-beta":  "run_beta_server_002",
	}

	app := zip.New(zip.Config{})
	app.Use(TracingMiddleware())
	app.Raw(http.MethodPost, "/v1/agent/run", func(c *zip.Ctx) error {
		// Authenticated tenant org resolved by auth middleware (here via test
		// fixture header representing validated principal org — never read from
		// traceparent, baggage, or X-Hanzo-Task-Id).
		tenantOrg := c.Header("X-Test-Validated-Org")
		if tenantOrg == "" {
			return zip.Errorf(http.StatusUnauthorized, "unauthenticated")
		}
		if baggage.FromContext(c.Context()).Len() != 0 {
			t.Errorf("tenant %s: public ingress leaked baggage %v", tenantOrg, baggage.FromContext(c.Context()))
		}
		// Server mints canonical run identity; EnsureTaskID must NOT be blocked
		// by the caller's untrusted X-Hanzo-Task-Id label.
		canonicalID := serverRunIDs[tenantOrg]
		runCtx := tasktrace.EnsureTaskID(c.Context(), canonicalID)
		runCtx, runSpan := httpTracer.Start(runCtx, "agent.run "+tenantOrg)
		runSpan.SetAttributes(attribute.String("hanzo.org", tenantOrg))
		tasktrace.Stamp(runCtx, runSpan)
		runSpan.End()

		// Record durable tenant-scoped run & settlement entry using server-owned IDs only.
		gotCanonical := tasktrace.TaskID(runCtx)
		tenantRuns[tenantOrg][gotCanonical] = settledRecord{
			TenantOrg:   tenantOrg,
			CanonicalID: gotCanonical,
			ExtLabel:    tasktrace.ExternalCorrelationID(runCtx),
		}
		return c.JSON(200, map[string]string{"run_id": gotCanonical})
	})

	const dupLabel = "shared-external-ticket-42"
	const sharedTrace = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	for _, org := range []string{"tenant-alpha", "tenant-beta"} {
		req := httptest.NewRequest("POST", "/v1/agent/run", nil)
		req.Header.Set("X-Test-Validated-Org", org)
		req.Header.Set("traceparent", sharedTrace)
		req.Header.Set(tasktrace.HeaderTaskID, dupLabel)
		req.Header.Set("baggage", "hanzo.task_id="+dupLabel+",secret=tenant_secret_"+org)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s request: %v", org, err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("%s status = %d, want 200", org, resp.StatusCode)
		}
	}

	// Verify tenant-scoped durable lookups are completely isolated and keyed by
	// server-generated canonical IDs, never by the duplicate caller label.
	if _, leaked := tenantRuns["tenant-alpha"][dupLabel]; leaked {
		t.Fatalf("tenant-alpha store keyed by untrusted caller label %q", dupLabel)
	}
	if _, leaked := tenantRuns["tenant-beta"][dupLabel]; leaked {
		t.Fatalf("tenant-beta store keyed by untrusted caller label %q", dupLabel)
	}
	if _, cross := tenantRuns["tenant-alpha"]["run_beta_server_002"]; cross {
		t.Fatal("tenant-alpha contains tenant-beta run")
	}
	if got := tenantRuns["tenant-alpha"]["run_alpha_server_001"]; got.CanonicalID != "run_alpha_server_001" || got.ExtLabel != dupLabel {
		t.Fatalf("tenant-alpha record = %+v, want canonical run_alpha_server_001 + ext %q", got, dupLabel)
	}
	if got := tenantRuns["tenant-beta"]["run_beta_server_002"]; got.CanonicalID != "run_beta_server_002" || got.ExtLabel != dupLabel {
		t.Fatalf("tenant-beta record = %+v, want canonical run_beta_server_002 + ext %q", got, dupLabel)
	}

	// Verify spans carry distinct canonical hanzo.task_id per tenant and keep the
	// duplicate caller label solely under hanzo.external_correlation_id.
	alphaSpan := findSpan(sr.Ended(), "agent.run tenant-alpha")
	betaSpan := findSpan(sr.Ended(), "agent.run tenant-beta")
	if alphaSpan == nil || betaSpan == nil {
		t.Fatalf("missing run spans: alpha=%v beta=%v", alphaSpan != nil, betaSpan != nil)
	}
	if v, _ := attrOf(alphaSpan, tasktrace.AttrTaskID); v.AsString() != "run_alpha_server_001" {
		t.Fatalf("alpha span %s = %q, want run_alpha_server_001", tasktrace.AttrTaskID, v.AsString())
	}
	if v, _ := attrOf(betaSpan, tasktrace.AttrTaskID); v.AsString() != "run_beta_server_002" {
		t.Fatalf("beta span %s = %q, want run_beta_server_002", tasktrace.AttrTaskID, v.AsString())
	}
	if v, _ := attrOf(alphaSpan, tasktrace.AttrExternalCorrelationID); v.AsString() != dupLabel {
		t.Fatalf("alpha span %s = %q, want %q", tasktrace.AttrExternalCorrelationID, v.AsString(), dupLabel)
	}
	if v, _ := attrOf(betaSpan, tasktrace.AttrExternalCorrelationID); v.AsString() != dupLabel {
		t.Fatalf("beta span %s = %q, want %q", tasktrace.AttrExternalCorrelationID, v.AsString(), dupLabel)
	}
}
