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
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/tasktrace"
	"zap-proto.io/zip"
)

// TestMCPDispatchPreservesServerParentExtractsMetaAndPropagatesDownstream runs
// the real client.MCP dispatcher against a real co-resident child *zip.App and
// proves three load-bearing behaviors:
//  1. Behind TracingMiddleware (an active local server span), mcp.tool parents
//     under that local server span instead of clobbering it back to the caller.
//  2. Without middleware, SEP-414 JSON-RPC params._meta (traceparent + baggage)
//     still links mcp.tool into the caller's trace and task id.
//  3. The downstream child receives traceparent pointing at mcp.tool and the
//     exact X-Hanzo-Task-Id header.
func TestMCPDispatchPreservesServerParentExtractsMetaAndPropagatesDownstream(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	// Child app mounted in memory via zip.Serve-compatible test routing.
	// Mimics TracingMiddleware on /mcp (extract + server span + SetContext) so
	// we verify the child's typed handler receives both TraceID and TaskID.
	var childTraceparent, childTaskID, handlerTaskID string
	var handlerTraceID trace.TraceID
	child := zip.New(zip.Config{AppName: "probe_mcp_child", DisableStartupMessage: true})
	child.Use(zip.Handler(func(c *zip.Ctx) error {
		childTraceparent = strings.Clone(c.Header("traceparent"))
		childTaskID = strings.Clone(c.Header(tasktrace.HeaderTaskID))
		ex := tasktrace.Extract(c.Context(), func(k string) string { return strings.Clone(c.Header(k)) })
		ctx, sp := tp.Tracer("child").Start(ex, "POST "+strings.Clone(c.Path()), trace.WithSpanKind(trace.SpanKindServer))
		tasktrace.Stamp(ctx, sp)
		c.Fiber().SetContext(ctx)
		defer sp.End()
		return c.Continue()
	}))
	type echoIn struct {
		Msg  string `json:"msg"`
		Fail bool   `json:"fail,omitempty"`
	}
	type echoOut struct {
		Echo string `json:"echo"`
	}
	child.Post("/v1/probe/echo", func(ctx context.Context, in *echoIn) (*echoOut, error) {
		handlerTaskID = tasktrace.TaskID(ctx)
		handlerTraceID = trace.SpanContextFromContext(ctx).TraceID()
		_, opSpan := tp.Tracer("child.op").Start(ctx, "child.probe_echo")
		tasktrace.Stamp(ctx, opSpan)
		defer opSpan.End()
		if in.Fail {
			return nil, zip.ErrBadRequest("simulated tool error")
		}
		return &echoOut{Echo: in.Msg}, nil
	}, zip.WithOperationID("probe_echo"), zip.WithSummary("echo probe"))
	// Register child as a live co-resident edge target so client.Ask routes in
	// memory without needing a unix socket.
	if _, err := child.Test(httptestNewReq("GET", "/v1/openapi.json", ""), zip.TestConfig{Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("prepare child: %v", err)
	}
	client.RegisterEdge("probe_mcp_child", child)
	t.Cleanup(func() { client.RegisterEdge("probe_mcp_child", nil) })

	at := func(app string) (string, string, error) {
		return "inmem://" + app, manifest.FrameworkMCPPath, nil
	}
	catalog := func(app string) []client.Op {
		if app != "probe_mcp_child" {
			return nil
		}
		return []client.Op{{ID: "probe_echo", Doc: "echo probe"}}
	}

	// --- Case 1: Internal plane MCP (edge=false) behind an outer server span ---
	// Canonical hanzo.task_id and trace continuity propagate across the internal
	// peer hop while disallowed baggage is stripped.
	hostWithMW := zip.New(zip.Config{AppName: "cloud_mw", DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}})
	hostWithMW.Use(zip.Handler(func(c *zip.Ctx) error {
		ex := tasktrace.Extract(c.Context(), func(k string) string { return strings.Clone(c.Header(k)) })
		ctx, sp := tp.Tracer("edge").Start(ex, "POST /v1/mcp", trace.WithSpanKind(trace.SpanKindServer))
		tasktrace.Stamp(ctx, sp)
		c.Fiber().SetContext(ctx)
		defer sp.End()
		return c.Continue()
	}))
	d1 := client.Use(zip.New(zip.Config{AppName: "unused_edge", DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}}), "/v1/mcp", []string{"probe_mcp_child"}, at)
	d1.Catalog = catalog
	d1.Serve(hostWithMW, "/v1/mcp", at)

	callerCtx, callerSpan := tp.Tracer("agent").Start(tasktrace.WithTaskID(context.Background(), "task_mcp_mw_1"), "agent.tool probe_echo")
	req := httptestNewReq("POST", "http://cloud/v1/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"probe_echo","arguments":{"msg":"hello"}}}`)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test")
	tasktrace.Inject(callerCtx, req.Header.Set)
	callerSpan.End()

	resp, err := hostWithMW.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("hostWithMW tools/call: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `\"echo\":\"hello\"`) {
		t.Fatalf("unexpected MCP response %d: %s", resp.StatusCode, body)
	}

	var serverSpan, mcpSpan sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		switch sp.Name() {
		case "POST /v1/mcp":
			serverSpan = sp
		case "mcp.tool probe_echo":
			mcpSpan = sp
		}
	}
	if serverSpan == nil || mcpSpan == nil {
		t.Fatalf("missing spans: server=%v mcp=%v", serverSpan != nil, mcpSpan != nil)
	}
	if mcpSpan.SpanContext().TraceID() != callerSpan.SpanContext().TraceID() {
		t.Errorf("mcp.tool trace %s != caller trace %s", mcpSpan.SpanContext().TraceID(), callerSpan.SpanContext().TraceID())
	}
	if mcpSpan.Parent().SpanID() != serverSpan.SpanContext().SpanID() {
		t.Errorf("mcp.tool parent %s != server span %s (clobbered local server span!)", mcpSpan.Parent().SpanID(), serverSpan.SpanContext().SpanID())
	}
	a := spanAttrsMap(mcpSpan)
	if a[tasktrace.AttrTaskID] != "task_mcp_mw_1" {
		t.Errorf("mcp.tool %s = %q, want task_mcp_mw_1", tasktrace.AttrTaskID, a[tasktrace.AttrTaskID])
	}
	if a[tasktrace.AttrGenAIOperationName] != tasktrace.OpExecuteTool {
		t.Errorf("mcp.tool %s = %q, want %q", tasktrace.AttrGenAIOperationName, a[tasktrace.AttrGenAIOperationName], tasktrace.OpExecuteTool)
	}
	if a[tasktrace.AttrMCPMethodName] != "tools/call" {
		t.Errorf("mcp.tool %s = %q, want tools/call", tasktrace.AttrMCPMethodName, a[tasktrace.AttrMCPMethodName])
	}
	// zip's own request middleware continues the inbound traceparent's TraceID
	// (minting its own child span id in the header), so the child must share
	// mcpSpan's exact TraceID and receive the exact X-Hanzo-Task-Id header.
	wantChildTracePrefix := "00-" + mcpSpan.SpanContext().TraceID().String() + "-"
	if !strings.HasPrefix(childTraceparent, wantChildTracePrefix) {
		t.Errorf("child received traceparent %q, want trace prefix %q", childTraceparent, wantChildTracePrefix)
	}
	if childTaskID != "task_mcp_mw_1" {
		t.Errorf("child received %s=%q, want task_mcp_mw_1", tasktrace.HeaderTaskID, childTaskID)
	}
	if handlerTaskID != "task_mcp_mw_1" {
		t.Errorf("child typed handler TaskID = %q, want task_mcp_mw_1", handlerTaskID)
	}
	if handlerTraceID != callerSpan.SpanContext().TraceID() {
		t.Errorf("child typed handler TraceID = %s, want %s", handlerTraceID, callerSpan.SpanContext().TraceID())
	}
	var childOpSpan sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		if sp.Name() == "child.probe_echo" {
			childOpSpan = sp
			break
		}
	}
	if childOpSpan == nil {
		t.Fatal("child typed handler did not emit child.probe_echo span")
	}
	if childOpSpan.SpanContext().TraceID() != callerSpan.SpanContext().TraceID() {
		t.Errorf("child.probe_echo trace %s != caller trace %s", childOpSpan.SpanContext().TraceID(), callerSpan.SpanContext().TraceID())
	}
	if got := spanAttrsMap(childOpSpan)[tasktrace.AttrTaskID]; got != "task_mcp_mw_1" {
		t.Errorf("child.probe_echo %s = %q, want task_mcp_mw_1", tasktrace.AttrTaskID, got)
	}

	// --- Case 2: Internal plane MCP without middleware, context via SEP-414 params._meta ---
	sr.Reset()
	childTraceparent, childTaskID = "", ""
	hostBare := zip.New(zip.Config{AppName: "cloud_bare", DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}})
	d2 := client.Use(zip.New(zip.Config{AppName: "unused_edge2", DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}}), "/v1/mcp", []string{"probe_mcp_child"}, at)
	d2.Catalog = catalog
	d2.Serve(hostBare, "/v1/mcp", at)

	metaCallerCtx, metaCallerSpan := tp.Tracer("agent").Start(context.Background(), "agent.tool.meta")
	metaTP := tasktrace.Traceparent(metaCallerCtx)
	metaCallerSpan.End()

	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "probe_echo",
			"arguments": map[string]any{"msg": "via-meta"},
			"_meta": map[string]any{
				"traceparent": metaTP,
				"baggage":     "hanzo.task_id=task_mcp_meta_2",
			},
		},
	})
	req2 := httptestNewReq("POST", "http://cloud/v1/mcp", string(payload))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer test")

	resp2, err := hostBare.Test(req2, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("hostBare tools/call: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 || !strings.Contains(string(body2), `\"echo\":\"via-meta\"`) {
		t.Fatalf("unexpected bare MCP response %d: %s", resp2.StatusCode, body2)
	}

	var metaMCPSpan sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		if sp.Name() == "mcp.tool probe_echo" {
			metaMCPSpan = sp
			break
		}
	}
	if metaMCPSpan == nil {
		t.Fatal("bare MCP did not emit mcp.tool probe_echo")
	}
	if metaMCPSpan.SpanContext().TraceID() != metaCallerSpan.SpanContext().TraceID() {
		t.Errorf("SEP-414 trace %s != caller trace %s", metaMCPSpan.SpanContext().TraceID(), metaCallerSpan.SpanContext().TraceID())
	}
	if metaMCPSpan.Parent().SpanID() != metaCallerSpan.SpanContext().SpanID() {
		t.Errorf("SEP-414 parent %s != caller span %s", metaMCPSpan.Parent().SpanID(), metaCallerSpan.SpanContext().SpanID())
	}
	if got := spanAttrsMap(metaMCPSpan)[tasktrace.AttrTaskID]; got != "task_mcp_meta_2" {
		t.Errorf("SEP-414 %s = %q, want task_mcp_meta_2", tasktrace.AttrTaskID, got)
	}
	if childTaskID != "task_mcp_meta_2" {
		t.Errorf("SEP-414 child received %s=%q, want task_mcp_meta_2", tasktrace.HeaderTaskID, childTaskID)
	}

	// --- Case 3: Malformed params._meta.traceparent falls back safely to active server span ---
	sr.Reset()
	childTraceparent, childTaskID = "", ""
	badMetaPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "probe_echo",
			"arguments": map[string]any{"msg": "bad-meta"},
			"_meta": map[string]any{
				"traceparent": "not-a-valid-traceparent",
				"baggage":     "hanzo.task_id=bad\r\ninjected",
			},
		},
	})
	req3 := httptestNewReq("POST", "http://cloud/v1/mcp", string(badMetaPayload))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("Authorization", "Bearer test")
	tasktrace.Inject(callerCtx, req3.Header.Set)

	resp3, err := hostWithMW.Test(req3, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("hostWithMW bad-meta tools/call: %v", err)
	}
	_ = resp3.Body.Close()

	var srv3, mcp3 sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		switch sp.Name() {
		case "POST /v1/mcp":
			srv3 = sp
		case "mcp.tool probe_echo":
			mcp3 = sp
		}
	}
	if srv3 == nil || mcp3 == nil {
		t.Fatalf("bad-meta missing spans: srv=%v mcp=%v", srv3 != nil, mcp3 != nil)
	}
	if mcp3.Parent().SpanID() != srv3.SpanContext().SpanID() {
		t.Errorf("bad-meta clobbered local server span: parent=%s want=%s", mcp3.Parent().SpanID(), srv3.SpanContext().SpanID())
	}
	if got := spanAttrsMap(mcp3)[tasktrace.AttrTaskID]; got != "task_mcp_mw_1" {
		t.Errorf("bad-meta %s = %q, want task_mcp_mw_1", tasktrace.AttrTaskID, got)
	}

	// --- Case 4: Tool returns MCP isError:true -> mcp.tool span MUST be Error with error.type ---
	sr.Reset()
	failReq := httptestNewReq("POST", "http://cloud/v1/mcp",
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"probe_echo","arguments":{"msg":"boom","fail":true}}}`)
	failReq.Header.Set("Content-Type", "application/json")
	failReq.Header.Set("Authorization", "Bearer test")
	tasktrace.Inject(callerCtx, failReq.Header.Set)
	resp4, err := hostWithMW.Test(failReq, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("hostWithMW fail tools/call: %v", err)
	}
	body4, _ := io.ReadAll(resp4.Body)
	_ = resp4.Body.Close()
	if resp4.StatusCode != 200 || !strings.Contains(string(body4), `"isError":true`) {
		t.Fatalf("expected MCP isError:true reply, got %d: %s", resp4.StatusCode, body4)
	}
	var mcp4 sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		if sp.Name() == "mcp.tool probe_echo" {
			mcp4 = sp
			break
		}
	}
	if mcp4 == nil {
		t.Fatal("fail tools/call missing mcp.tool span")
	}
	if mcp4.Status().Code != codes.Error {
		t.Errorf("isError:true mcp.tool status = %v, want Error", mcp4.Status().Code)
	}
	if got := spanAttrsMap(mcp4)[tasktrace.AttrErrorType]; got != "mcp_tool_error" {
		t.Errorf("isError:true mcp.tool %s = %q, want mcp_tool_error", tasktrace.AttrErrorType, got)
	}

	// --- Case 5: SEP-414 params._meta.traceparent behind TracingMiddleware parents under _meta AND links ambient server span ---
	sr.Reset()
	sepCallerCtx, sepCallerSpan := tp.Tracer("agent").Start(context.Background(), "agent.sep414")
	sepTP := tasktrace.Traceparent(sepCallerCtx)
	sepCallerSpan.End()
	sepPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "probe_echo",
			"arguments": map[string]any{"msg": "sep-linked"},
			"_meta": map[string]any{
				"traceparent":     sepTP,
				"X-Hanzo-Task-Id": "task_sep_override_5",
			},
		},
	})
	req5 := httptestNewReq("POST", "http://cloud/v1/mcp", string(sepPayload))
	req5.Header.Set("Content-Type", "application/json")
	req5.Header.Set("Authorization", "Bearer test")
	tasktrace.Inject(callerCtx, req5.Header.Set) // distinct outer HTTP trace/task
	resp5, err := hostWithMW.Test(req5, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("hostWithMW sep-linked tools/call: %v", err)
	}
	_ = resp5.Body.Close()

	var srv5, mcp5 sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		switch sp.Name() {
		case "POST /v1/mcp":
			srv5 = sp
		case "mcp.tool probe_echo":
			mcp5 = sp
		}
	}
	if srv5 == nil || mcp5 == nil {
		t.Fatalf("sep-linked missing spans: srv=%v mcp=%v", srv5 != nil, mcp5 != nil)
	}
	if mcp5.Parent().SpanID() != sepCallerSpan.SpanContext().SpanID() {
		t.Errorf("sep-linked parent = %s, want _meta parent %s", mcp5.Parent().SpanID(), sepCallerSpan.SpanContext().SpanID())
	}
	if got := spanAttrsMap(mcp5)[tasktrace.AttrTaskID]; got != "task_sep_override_5" {
		t.Errorf("sep-linked %s = %q, want task_sep_override_5", tasktrace.AttrTaskID, got)
	}
	linkedAmbient := false
	for _, lk := range mcp5.Links() {
		if lk.SpanContext.SpanID() == srv5.SpanContext().SpanID() {
			linkedAmbient = true
			break
		}
	}
	if !linkedAmbient {
		t.Errorf("sep-linked mcp.tool missing SpanLink to ambient server span %s (links=%+v)", srv5.SpanContext().SpanID(), mcp5.Links())
	}

	// --- Case 6: Message-level _meta task id without traceparent overrides HTTP task id ---
	sr.Reset()
	metaTaskOnly, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "probe_echo",
			"arguments": map[string]any{"msg": "meta-task-only"},
			"_meta": map[string]any{
				"X-Hanzo-Task-Id": "task_msg_scope_6",
			},
		},
	})
	req6 := httptestNewReq("POST", "http://cloud/v1/mcp", string(metaTaskOnly))
	req6.Header.Set("Content-Type", "application/json")
	req6.Header.Set("Authorization", "Bearer test")
	tasktrace.Inject(callerCtx, req6.Header.Set) // carries task_mcp_mw_1 on HTTP
	resp6, err := hostWithMW.Test(req6, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("hostWithMW meta-task-only: %v", err)
	}
	_ = resp6.Body.Close()

	var srv6, mcp6 sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		switch sp.Name() {
		case "POST /v1/mcp":
			srv6 = sp
		case "mcp.tool probe_echo":
			mcp6 = sp
		}
	}
	if srv6 == nil || mcp6 == nil {
		t.Fatalf("meta-task-only missing spans: srv=%v mcp=%v", srv6 != nil, mcp6 != nil)
	}
	if mcp6.Parent().SpanID() != srv6.SpanContext().SpanID() {
		t.Errorf("meta-task-only clobbered server parent: got %s, want %s", mcp6.Parent().SpanID(), srv6.SpanContext().SpanID())
	}
	if got := spanAttrsMap(mcp6)[tasktrace.AttrTaskID]; got != "task_msg_scope_6" {
		t.Errorf("meta-task-only %s = %q, want task_msg_scope_6", tasktrace.AttrTaskID, got)
	}

	// --- Case 7: Public edge MCP (edge=true) MUST NOT promote untrusted caller
	// X-Hanzo-Task-Id or disallowed baggage into canonical hanzo.task_id or forward
	// them to the downstream child ---
	sr.Reset()
	childTraceparent, childTaskID, handlerTaskID = "", "", ""
	edgeHost := zip.New(zip.Config{AppName: "cloud_edge", DisableStartupMessage: true, MCP: zip.MCPConfig{Disabled: true}})
	dEdge := client.Use(edgeHost, "/v1/mcp", []string{"probe_mcp_child"}, at)
	dEdge.Catalog = catalog

	edgePayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "probe_echo",
			"arguments": map[string]any{"msg": "edge-untrusted"},
			"_meta": map[string]any{
				"X-Hanzo-Task-Id": "caller_forged_task_99",
				"baggage":         "hanzo.task_id=caller_forged_task_99,secret=edge_secret_leak",
			},
		},
	})
	req7 := httptestNewReq("POST", "http://cloud/v1/mcp", string(edgePayload))
	req7.Header.Set("Content-Type", "application/json")
	req7.Header.Set("Authorization", "Bearer test")
	req7.Header.Set(tasktrace.HeaderTaskID, "caller_forged_task_99")
	req7.Header.Set("baggage", "hanzo.task_id=caller_forged_task_99,secret=edge_secret_leak")
	resp7, err := edgeHost.Test(req7, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("edgeHost tools/call: %v", err)
	}
	_ = resp7.Body.Close()

	var mcp7 sdktrace.ReadOnlySpan
	for _, sp := range sr.Ended() {
		if sp.Name() == "mcp.tool probe_echo" {
			mcp7 = sp
			break
		}
	}
	if mcp7 == nil {
		t.Fatal("edgeHost missing mcp.tool probe_echo span")
	}
	attrs7 := spanAttrsMap(mcp7)
	if got := attrs7[tasktrace.AttrTaskID]; got != "" {
		t.Errorf("public edge MCP promoted caller header to canonical %s=%q, want empty", tasktrace.AttrTaskID, got)
	}
	if got := attrs7[tasktrace.AttrExternalCorrelationID]; got != "caller_forged_task_99" {
		t.Errorf("public edge MCP %s=%q, want caller_forged_task_99", tasktrace.AttrExternalCorrelationID, got)
	}
	if childTaskID != "" {
		t.Errorf("public edge MCP forwarded untrusted %s=%q to child, want empty", tasktrace.HeaderTaskID, childTaskID)
	}
	if handlerTaskID != "" {
		t.Errorf("child handler saw untrusted TaskID=%q from public edge MCP, want empty", handlerTaskID)
	}
}

func httptestNewReq(method, target, body string) *http.Request {
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	return req
}
