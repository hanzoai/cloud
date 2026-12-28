package auto

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/tools"
	"hanzo.ai/cloud/harness/sqltest"
	"zap-proto.io/zip"
)

// reqWithHeaders issues an authenticated request on app with custom headers.
func reqWithHeaders(t *testing.T, app *zip.App, method, path, org string, headers map[string]string, body any) httpResult {
	t.Helper()
	var raw []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		raw = b
	}
	r, err := http.NewRequest(method, path, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		r.Header.Set("X-Org-Id", org)
		r.Header.Set("X-User-Id", "u-"+org)
		r.Header.Set("X-User-IsOrgAdmin", "true")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	resp, err := app.Test(r, zip.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatalf("app.Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf strings.Builder
	b := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(b)
		if n > 0 {
			buf.Write(b[:n])
		}
		if rerr != nil {
			break
		}
	}
	return httpResult{Code: resp.StatusCode, Body: []byte(buf.String())}
}

// waitRunTerminal waits event-driven for run id to reach a terminal status.
func waitRunTerminal(t *testing.T, org, id string) FlowRun {
	t.Helper()
	wake, unsub := mounted.State.store.events.subscribeJobs(org, "")
	defer unsub()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	for {
		if r, err := mounted.State.store.GetRun(context.Background(), org, id); err == nil && terminal(r.Status) {
			return r
		}
		select {
		case <-wake:
		case <-deadline.C:
			r, _ := mounted.State.store.GetRun(context.Background(), org, id)
			t.Fatalf("run %s did not reach terminal status: %+v", id, r)
		}
	}
}

// TestAutopilotRuleCompileAndCRUD verifies /v1/autopilot/compile and
// /v1/autopilot/rules CRUD, compilation to canonical /v1/flows (hanzo.flow/v1)
// graphs, and tenant isolation.
func TestAutopilotRuleCompileAndCRUD(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := newApp(t)

		// 1. Stateless compile preview for an event + filter + provider action rule.
		compRes := req(t, app, http.MethodPost, "/v1/autopilot/compile", "acme", map[string]any{
			"name": "Deploy Alert",
			"if": map[string]any{
				"kind":     "event",
				"provider": "github",
				"event":    "push",
			},
			"filter": map[string]any{
				"field": "{{trigger.branch}}",
				"op":    "eq",
				"value": "main",
			},
			"then": []map[string]any{
				{
					"name":     "notify_ops",
					"provider": "slack",
					"action":   "send_message",
					"input":    map[string]any{"channel": "#ops", "text": "Push to {{trigger.repo}}"},
				},
			},
		})
		if compRes.Code != http.StatusOK {
			t.Fatalf("POST /v1/autopilot/compile want 200, got %d (%s)", compRes.Code, compRes.Body)
		}
		var comp AutopilotCompileOut
		if err := json.Unmarshal(compRes.Body, &comp); err != nil {
			t.Fatalf("decode compile out: %v", err)
		}
		if comp.Graph.Schema != "hanzo.flow/v1" {
			t.Fatalf("graph schema = %q, want hanzo.flow/v1", comp.Graph.Schema)
		}
		if comp.EventKey != "github/push" {
			t.Fatalf("eventKey = %q, want github/push", comp.EventKey)
		}
		if len(comp.Graph.Nodes) != 3 {
			t.Fatalf("graph nodes = %d, want 3 (trigger + condition + tool): %+v", len(comp.Graph.Nodes), comp.Graph.Nodes)
		}
		if comp.Graph.Nodes[0].Kind != "trigger" || comp.Graph.Nodes[1].Kind != "condition" || comp.Graph.Nodes[2].Kind != "tool" {
			t.Fatalf("unexpected node kinds: %+v", comp.Graph.Nodes)
		}
		if comp.Graph.Nodes[2].Data["tool"] != "slack_send_message" || comp.Graph.Nodes[2].Data["provider"] != "slack" {
			t.Fatalf("unexpected tool node data: %+v", comp.Graph.Nodes[2].Data)
		}
		if len(comp.Graph.Edges) != 2 || comp.Graph.Edges[1].Branch != "true" {
			t.Fatalf("unexpected edges: %+v", comp.Graph.Edges)
		}

		// 2. Stateless compile preview for a schedule rule compiles to CRON_TZ.
		schedRes := req(t, app, http.MethodPost, "/v1/autopilot/compile", "acme", map[string]any{
			"name": "Morning Digest",
			"if": map[string]any{
				"kind": "schedule",
				"schedule": map[string]any{
					"kind": "daily",
					"at":   "09:00",
					"tz":   "America/Los_Angeles",
				},
			},
			"then": []map[string]any{
				{"provider": "core", "action": "http_request", "input": map[string]any{"url": "https://example.com"}},
			},
		})
		if schedRes.Code != http.StatusOK {
			t.Fatalf("schedule compile want 200, got %d (%s)", schedRes.Code, schedRes.Body)
		}
		var schedComp AutopilotCompileOut
		if err := json.Unmarshal(schedRes.Body, &schedComp); err != nil {
			t.Fatalf("decode schedule compile: %v", err)
		}
		if schedComp.Schedule != "CRON_TZ=America/Los_Angeles 0 9 * * *" {
			t.Fatalf("schedule = %q, want CRON_TZ=America/Los_Angeles 0 9 * * *", schedComp.Schedule)
		}
		if schedComp.Graph.Nodes[0].Data["triggerType"] != "schedule" || schedComp.Graph.Nodes[1].Kind != "http" {
			t.Fatalf("unexpected schedule graph: %+v", schedComp.Graph)
		}

		// 3. Create rule via POST /v1/autopilot/rules, fetch via GET, compile via /flows/:id/compile, delete.
		createRes := req(t, app, http.MethodPost, "/v1/autopilot/rules", "acme", map[string]any{
			"name":    "Push To Slack",
			"enabled": true,
			"if":      map[string]any{"kind": "event", "provider": "github", "event": "push"},
			"then": []map[string]any{
				{"provider": "slack", "action": "send_message", "input": map[string]any{"channel": "#ops", "text": "hi"}},
			},
		})
		if createRes.Code != http.StatusCreated {
			t.Fatalf("POST /v1/autopilot/rules want 201, got %d (%s)", createRes.Code, createRes.Body)
		}
		var created AutopilotRule
		if err := json.Unmarshal(createRes.Body, &created); err != nil {
			t.Fatalf("decode rule: %v", err)
		}
		if created.ID == "" || created.Org != "acme" || created.Status != FlowEnabled || created.Graph.Schema != "hanzo.flow/v1" {
			t.Fatalf("unexpected created rule: %+v", created)
		}

		// Cross-tenant isolation: beta cannot see acme's rule.
		if other := req(t, app, http.MethodGet, "/v1/autopilot/rules/"+created.ID, "beta", nil); other.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant GET want 404, got %d", other.Code)
		}

		// GET /v1/autopilot/flows/:id/compile produces the same hanzo.flow/v1 graph.
		flowComp := req(t, app, http.MethodGet, "/v1/autopilot/flows/"+created.ID+"/compile", "acme", nil)
		if flowComp.Code != http.StatusOK {
			t.Fatalf("GET /v1/autopilot/flows/:id/compile want 200, got %d (%s)", flowComp.Code, flowComp.Body)
		}
		var fc AutopilotCompileOut
		if err := json.Unmarshal(flowComp.Body, &fc); err != nil {
			t.Fatalf("decode flow compile: %v", err)
		}
		if fc.Graph.Schema != "hanzo.flow/v1" || len(fc.Steps) != 1 || fc.Steps[0].Tool != "slack_send_message" {
			t.Fatalf("unexpected flow compile: %+v", fc)
		}

		// List rules returns it.
		listRes := req(t, app, http.MethodGet, "/v1/autopilot/rules", "acme", nil)
		if listRes.Code != http.StatusOK {
			t.Fatalf("GET /v1/autopilot/rules want 200, got %d", listRes.Code)
		}
		var listed AutopilotRuleList
		if err := json.Unmarshal(listRes.Body, &listed); err != nil {
			t.Fatalf("decode rules list: %v", err)
		}
		if len(listed.Data) != 1 || listed.Data[0].ID != created.ID {
			t.Fatalf("unexpected rules list: %+v", listed.Data)
		}

		// Delete rule disarms and removes it.
		delRes := req(t, app, http.MethodDelete, "/v1/autopilot/rules/"+created.ID, "acme", nil)
		if delRes.Code != http.StatusNoContent && delRes.Code != http.StatusOK {
			t.Fatalf("DELETE /v1/autopilot/rules/:id want 204/200, got %d (%s)", delRes.Code, delRes.Body)
		}
		if after := req(t, app, http.MethodGet, "/v1/autopilot/rules/"+created.ID, "acme", nil); after.Code != http.StatusNotFound {
			t.Fatalf("GET after delete want 404, got %d", after.Code)
		}
	})
}

// TestAutopilotEventDrivenExecutionViaCanonicalProviderAct proves that an IFTTT
// rule created on /v1/autopilot/rules executes durably on /v1/tasks when an
// event arrives on /v1/autopilot/hooks/:source/:event, evaluates core.conditional
// filters cleanly, and dispatches any external provider (including a peer
// provider added in apps/provider) through the ONE canonical actProvider path.
func TestAutopilotEventDrivenExecutionViaCanonicalProviderAct(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		app := newApp(t)
		engineFor(ctx, t, "acme")

		type actCall struct {
			org      string
			provider string
			action   string
			input    map[string]any
		}
		var (
			mu    sync.Mutex
			calls []actCall
		)
		origAct := providerAct
		providerAct = func(_ context.Context, org, providerID, action string, input map[string]any) (any, error) {
			mu.Lock()
			calls = append(calls, actCall{org: org, provider: providerID, action: action, input: cloneMap(input)})
			mu.Unlock()
			return map[string]any{"ok": true, "issueId": "LIN-42"}, nil
		}
		t.Cleanup(func() { providerAct = origAct })

		// Create an enabled IFTTT rule targeting a peer provider ("custom_crm")
		// not statically registered in apps/auto, gated by a branch filter.
		createRes := req(t, app, http.MethodPost, "/v1/autopilot/rules", "acme", map[string]any{
			"name":    "Main Push To Peer Provider",
			"enabled": true,
			"if":      map[string]any{"kind": "event", "provider": "github", "event": "push"},
			"filter":  map[string]any{"field": "{{trigger.branch}}", "op": "eq", "value": "main"},
			"then": []map[string]any{
				{
					"name":     "record_deploy",
					"provider": "custom_crm",
					"action":   "log_deploy",
					"input":    map[string]any{"repo": "{{trigger.repo}}", "sha": "{{trigger.sha}}"},
				},
			},
		})
		if createRes.Code != http.StatusCreated {
			t.Fatalf("create rule want 201, got %d (%s)", createRes.Code, createRes.Body)
		}

		// 1. Non-matching branch event: filter halts cleanly without invoking providerAct.
		skipRes := reqWithHeaders(t, app, http.MethodPost, "/v1/autopilot/hooks/github/push", "acme",
			map[string]string{"X-Idempotency-Key": "evt-skip-1"},
			map[string]any{"branch": "dev", "repo": "hanzoai/cloud", "sha": "aaa111"},
		)
		if skipRes.Code != http.StatusOK || !strings.Contains(string(skipRes.Body), `"matched":1`) {
			t.Fatalf("skip hook = %d %s", skipRes.Code, skipRes.Body)
		}

		// 2. Matching branch event: filter passes and providerAct executes with resolved {{trigger.*}}.
		fireRes := reqWithHeaders(t, app, http.MethodPost, "/v1/autopilot/hooks/github/push", "acme",
			map[string]string{"X-Idempotency-Key": "evt-main-1"},
			map[string]any{"branch": "main", "repo": "hanzoai/cloud", "sha": "bbb222"},
		)
		if fireRes.Code != http.StatusOK || !strings.Contains(string(fireRes.Body), `"matched":1`) {
			t.Fatalf("fire hook = %d %s", fireRes.Code, fireRes.Body)
		}

		// Wait for both runs to settle.
		runsRes := req(t, app, http.MethodGet, "/v1/autopilot/runs", "acme", nil)
		if runsRes.Code != http.StatusOK {
			t.Fatalf("list runs = %d %s", runsRes.Code, runsRes.Body)
		}
		var rp runPage
		if err := json.Unmarshal(runsRes.Body, &rp); err != nil {
			t.Fatalf("decode runs: %v", err)
		}
		if len(rp.Data) != 2 {
			t.Fatalf("want 2 runs, got %d", len(rp.Data))
		}
		for _, r := range rp.Data {
			done := waitRunTerminal(t, "acme", r.ID)
			if done.Status != RunSucceeded {
				t.Fatalf("run %s status = %s, want SUCCEEDED", done.ID, done.Status)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(calls) != 1 {
			t.Fatalf("want exactly 1 providerAct call (filtered dev out), got %d: %+v", len(calls), calls)
		}
		got := calls[0]
		if got.org != "acme" || got.provider != "custom_crm" || got.action != "log_deploy" {
			t.Fatalf("unexpected providerAct target: %+v", got)
		}
		if got.input["repo"] != "hanzoai/cloud" || got.input["sha"] != "bbb222" {
			t.Fatalf("trigger refs not resolved: %+v", got.input)
		}
	})
}

// TestAutopilotDuplicateWebhookReplayIdempotent verifies that replaying the
// same webhook with X-Idempotency-Key, X-Event-Id, or identical body does NOT
// double-execute actions.
func TestAutopilotDuplicateWebhookReplayIdempotent(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		app := newApp(t)
		engineFor(ctx, t, "acme")

		var (
			mu    sync.Mutex
			count int
		)
		origAct := providerAct
		providerAct = func(_ context.Context, org, providerID, action string, input map[string]any) (any, error) {
			mu.Lock()
			count++
			mu.Unlock()
			return map[string]any{"ok": true}, nil
		}
		t.Cleanup(func() { providerAct = origAct })

		createRes := req(t, app, http.MethodPost, "/v1/autopilot/rules", "acme", map[string]any{
			"name":    "Idempotent Stripe Rule",
			"enabled": true,
			"if":      map[string]any{"kind": "event", "provider": "stripe", "event": "charge.succeeded"},
			"then": []map[string]any{
				{"provider": "custom_ledger", "action": "record", "input": map[string]any{"charge": "{{trigger.id}}"}},
			},
		})
		if createRes.Code != http.StatusCreated {
			t.Fatalf("create rule want 201, got %d (%s)", createRes.Code, createRes.Body)
		}

		// 1. Replay with same X-Idempotency-Key -> second delivery is a no-op (matched: 0).
		r1 := reqWithHeaders(t, app, http.MethodPost, "/v1/autopilot/hooks/stripe/charge.succeeded", "acme",
			map[string]string{"X-Idempotency-Key": "evt_ch_001"},
			map[string]any{"id": "ch_001", "amount": 5000},
		)
		r2 := reqWithHeaders(t, app, http.MethodPost, "/v1/autopilot/hooks/stripe/charge.succeeded", "acme",
			map[string]string{"X-Idempotency-Key": "evt_ch_001"},
			map[string]any{"id": "ch_001", "amount": 5000},
		)
		if r1.Code != http.StatusOK || !strings.Contains(string(r1.Body), `"matched":1`) {
			t.Fatalf("first delivery want matched:1, got %d %s", r1.Code, r1.Body)
		}
		if r2.Code != http.StatusOK || !strings.Contains(string(r2.Body), `"matched":0`) {
			t.Fatalf("duplicate X-Idempotency-Key replay want matched:0, got %d %s", r2.Code, r2.Body)
		}

		// 2. Replay with same X-Event-Id -> second delivery is a no-op (matched: 0).
		r3 := reqWithHeaders(t, app, http.MethodPost, "/v1/autopilot/hooks/stripe/charge.succeeded", "acme",
			map[string]string{"X-Event-Id": "stripe_ev_002"},
			map[string]any{"id": "ch_002", "amount": 9000},
		)
		r4 := reqWithHeaders(t, app, http.MethodPost, "/v1/autopilot/hooks/stripe/charge.succeeded", "acme",
			map[string]string{"X-Event-Id": "stripe_ev_002"},
			map[string]any{"id": "ch_002", "amount": 9000},
		)
		if r3.Code != http.StatusOK || !strings.Contains(string(r3.Body), `"matched":1`) {
			t.Fatalf("first X-Event-Id delivery want matched:1, got %d %s", r3.Code, r3.Body)
		}
		if r4.Code != http.StatusOK || !strings.Contains(string(r4.Body), `"matched":0`) {
			t.Fatalf("duplicate X-Event-Id replay want matched:0, got %d %s", r4.Code, r4.Body)
		}

		// Wait for the 2 unique runs to complete.
		runsRes := req(t, app, http.MethodGet, "/v1/autopilot/runs", "acme", nil)
		var rp runPage
		if err := json.Unmarshal(runsRes.Body, &rp); err != nil {
			t.Fatalf("decode runs: %v", err)
		}
		if len(rp.Data) != 2 {
			t.Fatalf("want exactly 2 persisted runs across 4 webhook deliveries, got %d", len(rp.Data))
		}
		for _, r := range rp.Data {
			done := waitRunTerminal(t, "acme", r.ID)
			if done.Status != RunSucceeded {
				t.Fatalf("run %s status = %s, want SUCCEEDED", done.ID, done.Status)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if count != 2 {
			t.Fatalf("providerAct executed %d times across 4 deliveries (2 unique + 2 replays), want exactly 2", count)
		}
	})
}

// TestAutopilotScheduleRidesDurableTasks verifies scheduled IFTTT rules arm
// durable /v1/tasks schedules (zero polling loops) and disarm cleanly on delete.
func TestAutopilotScheduleRidesDurableTasks(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		app := newApp(t)
		cli := engineFor(ctx, t, "acme")

		createRes := req(t, app, http.MethodPost, "/v1/autopilot/rules", "acme", map[string]any{
			"name":    "Every 5 Min Check",
			"enabled": true,
			"if":      map[string]any{"kind": "schedule", "cron": "*/5 * * * *", "tz": "UTC"},
			"then": []map[string]any{
				{"provider": "core", "action": "code", "input": map[string]any{"ping": "ok"}},
			},
		})
		if createRes.Code != http.StatusCreated {
			t.Fatalf("create scheduled rule want 201, got %d (%s)", createRes.Code, createRes.Body)
		}
		var rule AutopilotRule
		if err := json.Unmarshal(createRes.Body, &rule); err != nil {
			t.Fatalf("decode rule: %v", err)
		}
		if _, err := cli.DescribeSchedule(ctx, "flow-"+rule.ID); err != nil {
			t.Fatalf("durable /v1/tasks schedule was not armed: %v", err)
		}

		delRes := req(t, app, http.MethodDelete, "/v1/autopilot/rules/"+rule.ID, "acme", nil)
		if delRes.Code != http.StatusNoContent && delRes.Code != http.StatusOK {
			t.Fatalf("delete scheduled rule want 204/200, got %d (%s)", delRes.Code, delRes.Body)
		}
		if _, err := cli.DescribeSchedule(ctx, "flow-"+rule.ID); err == nil {
			t.Fatalf("durable schedule was not disarmed after rule delete")
		}
	})
}

// TestConnectorToolProviderUsesCanonicalDispatch verifies tool-plane dispatch
// shares dispatchTool → actProvider and maps unknown tools to tools.ErrUnknownTool.
func TestConnectorToolProviderUsesCanonicalDispatch(t *testing.T) {
	out, err := (connectorToolProvider{}).Dispatch(context.Background(), tools.Principal{Org: "acme"}, "core_conditional", map[string]any{
		"field": "main",
		"op":    "eq",
		"value": "main",
	})
	if err != nil {
		t.Fatalf("core_conditional dispatch: %v", err)
	}
	m, ok := out.(map[string]any)
	if !ok || m["matched"] != true || m["halt"] != false {
		t.Fatalf("unexpected conditional result: %#v", out)
	}
	if _, err := (connectorToolProvider{}).Dispatch(context.Background(), tools.Principal{Org: "acme"}, "no_such_tool_ever", nil); err != tools.ErrUnknownTool {
		t.Fatalf("unknown tool want tools.ErrUnknownTool, got %v", err)
	}
}

// TestAutopilotRulePatchRunAndProjection verifies PATCH /v1/autopilot/rules/:id,
// POST /v1/autopilot/rules/:id/run, and direct OpenAPI/MCP projection of /v1/autopilot/*.
func TestAutopilotRulePatchRunAndProjection(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		app := newApp(t)
		engineFor(ctx, t, "acme")

		// Verify /v1/autopilot/* rule CRUD & compile are directly projected as typed ops.
		haveCmd := map[string]bool{}
		for _, c := range app.Commands() {
			haveCmd[c.Method+" "+c.Path] = true
		}
		for _, want := range []string{
			"POST /v1/autopilot/compile",
			"GET /v1/autopilot/rules",
			"POST /v1/autopilot/rules",
			"GET /v1/autopilot/rules/:id",
			"PATCH /v1/autopilot/rules/:id",
			"DELETE /v1/autopilot/rules/:id",
			"POST /v1/autopilot/rules/:id/run",
		} {
			if !haveCmd[want] {
				t.Errorf("typed op %q missing from app.Commands() (OpenAPI/MCP projection)", want)
			}
		}

		createRes := req(t, app, http.MethodPost, "/v1/autopilot/rules", "acme", map[string]any{
			"name":    "Initial Rule",
			"enabled": false,
			"if":      map[string]any{"kind": "manual"},
			"then": []map[string]any{
				{"provider": "core", "action": "code", "input": map[string]any{"v": 1}},
			},
		})
		if createRes.Code != http.StatusCreated {
			t.Fatalf("POST /v1/autopilot/rules want 201, got %d (%s)", createRes.Code, createRes.Body)
		}
		var created AutopilotRule
		if err := json.Unmarshal(createRes.Body, &created); err != nil {
			t.Fatalf("decode rule: %v", err)
		}

		// PATCH updates name, action, and enabled state.
		patchRes := req(t, app, http.MethodPatch, "/v1/autopilot/rules/"+created.ID, "acme", map[string]any{
			"name":    "Updated Rule",
			"enabled": true,
			"then": []map[string]any{
				{"provider": "core", "action": "code", "input": map[string]any{"v": 2}},
			},
		})
		if patchRes.Code != http.StatusOK {
			t.Fatalf("PATCH /v1/autopilot/rules/:id want 200, got %d (%s)", patchRes.Code, patchRes.Body)
		}
		var patched AutopilotRule
		if err := json.Unmarshal(patchRes.Body, &patched); err != nil {
			t.Fatalf("decode patched rule: %v", err)
		}
		if patched.Name != "Updated Rule" || patched.Status != FlowEnabled || len(patched.Then) != 1 {
			t.Fatalf("unexpected patched rule: %+v", patched)
		}

		// POST /v1/autopilot/rules/:id/run starts a durable run on demand.
		runRes := req(t, app, http.MethodPost, "/v1/autopilot/rules/"+created.ID+"/run", "acme", nil)
		if runRes.Code != http.StatusCreated {
			t.Fatalf("POST /v1/autopilot/rules/:id/run want 201, got %d (%s)", runRes.Code, runRes.Body)
		}
		var run FlowRun
		if err := json.Unmarshal(runRes.Body, &run); err != nil {
			t.Fatalf("decode run: %v", err)
		}
		if run.ID == "" || run.FlowID != created.ID {
			t.Fatalf("unexpected run: %+v", run)
		}
		final := waitRunTerminal(t, "acme", run.ID)
		if final.Status != RunSucceeded {
			t.Fatalf("rule run finished with %s (%+v), want SUCCEEDED", final.Status, final)
		}
	})
}
