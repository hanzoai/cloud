package zoo

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/bus"
)

func TestFleetStrictAuthAndPrivacyFirewall(t *testing.T) {
	app := mountSQLZooApp(t, t.TempDir(), nil)
	defer func() { _ = Shutdown() }()

	// 1. Unauthenticated requests to ALL fleet/agent endpoints MUST return 401.
	st, _, _ := doRequest(t, app, http.MethodGet, "/v1/zoo/fleet", nil, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /v1/zoo/fleet status = %d, want 401", st)
	}
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id":     "anon-agent",
		"target_model": "zen7-35b-a3b",
		"phase":        "gate",
	}, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /v1/zoo/agents/heartbeat status = %d, want 401", st)
	}
	st, _, _ = doRequest(t, app, http.MethodDelete, "/v1/zoo/agents/anon-agent", nil, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated DELETE /v1/zoo/agents/:agent_id status = %d, want 401", st)
	}

	// 2. Cross-org requests MUST return 403.
	st, _, _ = doRequest(t, app, http.MethodGet, "/v1/zoo/fleet?org=hanzo", nil, acmeMemberHeaders())
	if st != http.StatusForbidden {
		t.Fatalf("cross-org GET /v1/zoo/fleet status = %d, want 403", st)
	}
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"org":          "hanzo",
		"agent_id":     "acme-intruder",
		"target_model": "zen7-35b-a3b",
	}, acmeMemberHeaders())
	if st != http.StatusForbidden {
		t.Fatalf("cross-org POST /v1/zoo/agents/heartbeat status = %d, want 403", st)
	}

	// 3. Authenticated heartbeat MUST NOT leak onto public /v1/zoo or /v1/zoo/dashboard.
	st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id":       "agent-secret-42",
		"session_name":   "secret-autonomous-runner",
		"agent_harness":  "antigravity",
		"agent_llm":      "gemini-neon",
		"machine_id":     "dgx-gb10-internal.lan",
		"hardware_class": "NVIDIA GB10 122GB",
		"gpu_backend":    "cuda",
		"target_model":   "zen7-35b-a3b",
		"phase":          "gate",
		"last_metric":    "11/12 gates",
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("authenticated heartbeat status = %d: %s", st, raw)
	}

	for _, pubPath := range []string{"/v1/zoo", "/v1/zoo/dashboard", "/v1/zoo/models/zen7-35b-a3b"} {
		st, _, pubBody := doRequest(t, app, http.MethodGet, pubPath, nil, nil)
		if st != http.StatusOK {
			t.Fatalf("GET %s status = %d", pubPath, st)
		}
		s := string(pubBody)
		for _, leak := range []string{"agent-secret-42", "secret-autonomous-runner", "dgx-gb10-internal.lan"} {
			if strings.Contains(s, leak) {
				t.Fatalf("public %s leaked private fleet detail %q", pubPath, leak)
			}
		}
	}
}

func TestFleetHeartbeatPersistenceStaleExpiredAndCollisionAlerts(t *testing.T) {
	var clkMu sync.Mutex
	curTime := time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		curTime = curTime.Add(d)
		clkMu.Unlock()
	}

	dataDir := t.TempDir()
	app := mountSQLZooApp(t, dataDir, nowFn)

	// Validation checks.
	st, _, _ := doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"target_model": "zen7-35b-a3b",
	}, hanzoMemberHeaders())
	if st != http.StatusBadRequest {
		t.Fatalf("missing agent_id status = %d, want 400", st)
	}
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id": "agent-no-target",
	}, hanzoMemberHeaders())
	if st != http.StatusBadRequest {
		t.Fatalf("missing target_model and phase status = %d, want 400", st)
	}
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id":      "agent-bad-harness",
		"target_model":  "zen7-35b-a3b",
		"agent_harness": "unknown-harness",
	}, hanzoMemberHeaders())
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("invalid agent_harness status = %d, want 422", st)
	}

	// Post agent A with ttl_seconds=60 and verify TTL clamping on agent B (>3600 -> 3600).
	st, _, rawA := doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id":       "ag-alpha",
		"session_name":   "zen7-gate-alpha",
		"agent_harness":  "antigravity",
		"agent_llm":      "gemini-neon",
		"machine_id":     "dgx-01",
		"hardware_class": "NVIDIA GB10 122GB",
		"gpu_backend":    "cuda",
		"target_model":   "zen7-35b-a3b",
		"study_id":       "zen7-cert-wave1",
		"phase":          "gate",
		"step_current":   9,
		"step_total":     12,
		"last_metric":    "9/12 gates pass",
		"job_id":         "gpu-job-101",
		"eta":            "18m",
		"ttl_seconds":    60,
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("heartbeat alpha status = %d: %s", st, rawA)
	}

	// Second distinct active agent claiming the SAME target_model -> duplicate_model_claim!
	st, _, rawB := doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id":       "ag-beta",
		"session_name":   "zen7-gate-beta",
		"agent_harness":  "claude",
		"agent_llm":      "claude-opus",
		"machine_id":     "ra-01",
		"hardware_class": "AMD Radeon 8060S 122GB",
		"gpu_backend":    "rocm",
		"target_model":   "zen7-35b-a3b",
		"phase":          "distill",
		"job_id":         "gpu-job-202",
		"ttl_seconds":    99999, // clamped to 3600
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("heartbeat beta status = %d: %s", st, rawB)
	}
	var outB AgentHeartbeatOut
	_ = json.Unmarshal(rawB, &outB)
	if outB.Agent.TTLSeconds != maxHeartbeatTTLSeconds {
		t.Fatalf("TTLSeconds = %d, want clamped %d", outB.Agent.TTLSeconds, maxHeartbeatTTLSeconds)
	}

	// Org isolation: acme heartbeat MUST NOT appear in hanzo fleet.
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id":     "acme-worker-1",
		"target_model": "zen7-35b-a3b",
		"phase":        "eval",
	}, acmeMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("acme heartbeat status = %d", st)
	}

	// Restart app against same DataDir to prove durable OrgStore SQL persistence.
	_ = Shutdown()
	app = mountSQLZooApp(t, dataDir, nowFn)
	defer func() { _ = Shutdown() }()

	st, _, rawFleet := doRequest(t, app, http.MethodGet, "/v1/zoo/fleet", nil, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/fleet status = %d: %s", st, rawFleet)
	}
	var fl FleetOut
	if err := json.Unmarshal(rawFleet, &fl); err != nil {
		t.Fatalf("unmarshal fleet: %v", err)
	}
	if fl.Summary.ActiveAgents != 2 || fl.Summary.ActiveModels != 1 || len(fl.Agents) != 2 {
		t.Fatalf("unexpected fleet summary after restart: %+v (agents=%d)", fl.Summary, len(fl.Agents))
	}
	hasCollision := false
	for _, a := range fl.Alerts {
		if a.Kind == "duplicate_model_claim" && a.TargetModel == "zen7-35b-a3b" && len(a.AgentIDs) == 2 {
			hasCollision = true
		}
	}
	if !hasCollision {
		t.Fatalf("expected duplicate_model_claim alert, got %+v", fl.Alerts)
	}

	// Deregister ag-beta -> collision clears immediately; second DELETE returns 404.
	st, _, rawDel := doRequest(t, app, http.MethodDelete, "/v1/zoo/agents/ag-beta", nil, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("DELETE ag-beta status = %d: %s", st, rawDel)
	}
	st, _, _ = doRequest(t, app, http.MethodDelete, "/v1/zoo/agents/ag-beta", nil, hanzoMemberHeaders())
	if st != http.StatusNotFound {
		t.Fatalf("second DELETE ag-beta status = %d, want 404", st)
	}

	// Advance clock to t+90s (>60s TTL, <=120s) -> ag-alpha becomes stale + stale_heartbeat alert.
	advance(90 * time.Second)
	st, _, rawStale := doRequest(t, app, http.MethodGet, "/v1/zoo/fleet", nil, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("GET stale fleet status = %d", st)
	}
	var flStale FleetOut
	_ = json.Unmarshal(rawStale, &flStale)
	if flStale.Summary.StaleAgents != 1 || flStale.Summary.ActiveAgents != 0 || flStale.Agents[0].Status != "stale" {
		t.Fatalf("expected stale agent at t+90s, got summary=%+v agents=%+v", flStale.Summary, flStale.Agents)
	}
	if len(flStale.Alerts) != 1 || flStale.Alerts[0].Kind != "stale_heartbeat" {
		t.Fatalf("expected stale_heartbeat alert, got %+v", flStale.Alerts)
	}

	// Advance clock to t+150s (>2*60s TTL) -> ag-alpha becomes expired + expired_lease alert + idle_machines=1.
	advance(60 * time.Second)
	st, _, rawExp := doRequest(t, app, http.MethodGet, "/v1/zoo/fleet", nil, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("GET expired fleet status = %d", st)
	}
	var flExp FleetOut
	_ = json.Unmarshal(rawExp, &flExp)
	if flExp.Summary.ActiveAgents != 0 || flExp.Summary.IdleMachines != 1 || flExp.Agents[0].Status != "expired" {
		t.Fatalf("expected expired agent & 1 idle machine at t+150s, got summary=%+v agents=%+v", flExp.Summary, flExp.Agents)
	}
	if len(flExp.Alerts) != 1 || flExp.Alerts[0].Kind != "expired_lease" {
		t.Fatalf("expected expired_lease alert, got %+v", flExp.Alerts)
	}
}

func TestFleetZAPInternalOnlyZeroPublicLeakage(t *testing.T) {
	mux := newTestZooZapMux()
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		DataDir:    t.TempDir(),
		ZapMux:     mux,
	})
	mux.Mount(app)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	addr := ln.Addr().String()
	baseURL := "http://" + addr
	go func() { _ = app.Fiber().Listener(ln) }()
	defer func() {
		_ = Shutdown()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = app.ShutdownWithContext(shutCtx)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pubCh, closePub := openZooZAPSub(t, ctx, addr, bus.Phys("hanzo", ZooTopicPublic), "")
	defer closePub()
	privCh, closePriv := openZooZAPSub(t, ctx, addr, bus.Phys("hanzo", ZooTopicPrivate), "super-tok")
	defer closePriv()

	postJSON := func(path string, body any, headers map[string]string) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST %s status = %d: %s", path, resp.StatusCode, raw)
		}
	}

	// 1. Agent heartbeat MUST reach privCh and MUST NEVER reach pubCh!
	postJSON("/v1/zoo/agents/heartbeat", map[string]any{
		"agent_id":       "ag-zap-private",
		"session_name":   "private-lab-agent",
		"agent_harness":  "antigravity",
		"agent_llm":      "gemini-neon",
		"machine_id":     "isis-m4max.local",
		"hardware_class": "Apple M4 Max 128GB",
		"gpu_backend":    "metal",
		"target_model":   "zen6-27b",
		"phase":          "quantize",
	}, superAdminHeaders())

	select {
	case ev := <-privCh:
		if ev.Event != "agent_heartbeat" || !strings.Contains(string(ev.Data), "ag-zap-private") || !strings.Contains(string(ev.Data), "isis-m4max.local") {
			t.Fatalf("private ZAP expected agent_heartbeat, got: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for private agent_heartbeat ZAP event")
	}

	// 2. Follow with a public status update — pubCh's VERY NEXT frame must be the public update, proving zero leakage!
	postJSON("/v1/zoo/families/zen/generations/zen6/updates", map[string]any{
		"kind":       "milestone",
		"title":      "Zen 6 public milestone",
		"visibility": "public",
	}, hanzoMemberHeaders())

	select {
	case ev := <-pubCh:
		if ev.Event == "agent_heartbeat" || strings.Contains(string(ev.Data), "ag-zap-private") || strings.Contains(string(ev.Data), "isis-m4max") {
			t.Fatalf("SECURITY VIOLATION: public ZAP leaked agent heartbeat: %+v", ev)
		}
		if ev.Event != "status_update" {
			t.Fatalf("expected public status_update after skipped agent_heartbeat, got: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for public status_update frame")
	}
}
