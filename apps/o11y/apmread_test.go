package o11y

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func withMockAPMStore(t *testing.T, fn func(ctx context.Context, query string, args ...any) ([]map[string]any, error)) {
	t.Helper()
	prevReady, prevQuery := apmStoreReady, apmStoreQuery
	apmStoreReady = func() bool { return true }
	apmStoreQuery = fn
	t.Cleanup(func() {
		apmStoreReady = prevReady
		apmStoreQuery = prevQuery
	})
}

func TestOrgScopedAPM_StrictTenantIsolation(t *testing.T) {
	byOrg := map[string][]map[string]any{
		"acme": {
			{"service": "acme-api", "p99": float64(42_000_000), "avg_duration": float64(12_000_000), "num_calls": int64(120), "num_errors": int64(3), "num_4xx": int64(5)},
		},
		"other": {
			{"service": "other-secret-svc", "p99": float64(99_000_000), "avg_duration": float64(50_000_000), "num_calls": int64(999), "num_errors": int64(0), "num_4xx": int64(0)},
		},
	}

	var lastSQL string
	var lastArgs []any
	withMockAPMStore(t, func(_ context.Context, query string, args ...any) ([]map[string]any, error) {
		lastSQL = query
		lastArgs = append([]any(nil), args...)
		if strings.Contains(query, "org = ?") && len(args) > 0 {
			org, _ := args[0].(string)
			return byOrg[org], nil
		}
		var all []map[string]any
		for _, rows := range byOrg {
			all = append(all, rows...)
		}
		return all, nil
	})

	h := gate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("APM read should not reach unscoped runtime when datastore is ready")
	}))

	// 1. Org member ("acme") gets 200 with ONLY acme's services, even when attempting ?org=other&allOrgs=true.
	req := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/services?org=other&allOrgs=true", strings.NewReader(`{"tags":[]}`))
	req.Header.Set("X-User-Id", "u_acme")
	req.Header.Set("X-Org-Id", "acme")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("org member POST /v1/o11y/services = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(lastSQL, "org = ?") || len(lastArgs) == 0 || lastArgs[0] != "acme" {
		t.Fatalf("query not pinned to acme: sql=%q args=%v", lastSQL, lastArgs)
	}
	var out struct {
		Status string          `json:"status"`
		Data   []apmServiceRow `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode services: %v (%s)", err, rec.Body.String())
	}
	if out.Status != "success" || len(out.Data) != 1 || out.Data[0].ServiceName != "acme-api" {
		t.Fatalf("unexpected services for acme: %+v", out)
	}
	if strings.Contains(rec.Body.String(), "other-secret-svc") {
		t.Fatalf("cross-org leak in services response: %s", rec.Body.String())
	}

	// 2. Org member with zero telemetry ("carbon") gets 200 with empty list — NEVER 403!
	reqEmpty := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/services", strings.NewReader(`{}`))
	reqEmpty.Header.Set("X-User-Id", "u_carbon")
	reqEmpty.Header.Set("X-Org-Id", "carbon")
	recEmpty := httptest.NewRecorder()
	h.ServeHTTP(recEmpty, reqEmpty)

	if recEmpty.Code != http.StatusOK {
		t.Fatalf("zero-telemetry org POST /v1/o11y/services = %d %s, want 200", recEmpty.Code, recEmpty.Body.String())
	}
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode empty services: %v", err)
	}
	if out.Data == nil || len(out.Data) != 0 {
		t.Fatalf("want non-nil empty data array, got %+v (%s)", out.Data, recEmpty.Body.String())
	}

	// 3. SuperAdmin with ?allOrgs=true gets platform-wide view across all orgs.
	reqSuperAll := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/services?allOrgs=true", strings.NewReader(`{}`))
	reqSuperAll.Header.Set("X-User-Id", "u_admin")
	reqSuperAll.Header.Set("X-Org-Id", "hanzo")
	reqSuperAll.Header.Set("X-User-IsAdmin", "true")
	recSuperAll := httptest.NewRecorder()
	h.ServeHTTP(recSuperAll, reqSuperAll)

	if recSuperAll.Code != http.StatusOK {
		t.Fatalf("SuperAdmin allOrgs POST /v1/o11y/services = %d %s, want 200", recSuperAll.Code, recSuperAll.Body.String())
	}
	if strings.Contains(lastSQL, "org = ?") {
		t.Fatalf("SuperAdmin allOrgs unexpectedly pinned org: %q", lastSQL)
	}
	if err := json.Unmarshal(recSuperAll.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode SuperAdmin services: %v", err)
	}
	if len(out.Data) != 2 {
		t.Fatalf("SuperAdmin allOrgs services = %d, want 2", len(out.Data))
	}

	// 4. SuperAdmin targeting a specific org via ?org=other gets only that org.
	reqSuperOrg := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/services?org=other", strings.NewReader(`{}`))
	reqSuperOrg.Header.Set("X-User-Id", "u_admin")
	reqSuperOrg.Header.Set("X-User-IsAdmin", "true")
	recSuperOrg := httptest.NewRecorder()
	h.ServeHTTP(recSuperOrg, reqSuperOrg)

	if recSuperOrg.Code != http.StatusOK {
		t.Fatalf("SuperAdmin ?org=other = %d %s, want 200", recSuperOrg.Code, recSuperOrg.Body.String())
	}
	if err := json.Unmarshal(recSuperOrg.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode SuperAdmin ?org=other: %v", err)
	}
	if len(out.Data) != 1 || out.Data[0].ServiceName != "other-secret-svc" {
		t.Fatalf("SuperAdmin ?org=other = %+v, want other-secret-svc", out.Data)
	}
}

func TestOrgScopedAPM_UnauthenticatedGets401(t *testing.T) {
	withMockAPMStore(t, func(_ context.Context, _ string, _ ...any) ([]map[string]any, error) {
		t.Fatal("unauthenticated request must never query datastore")
		return nil, nil
	})
	h := gate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("unauthenticated request must never reach runtime")
	}))

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/o11y/services"},
		{http.MethodGet, "/v1/o11y/services/list"},
		{http.MethodPost, "/v1/o11y/dependency_graph"},
		{http.MethodPost, "/v1/o11y/service/top_operations"},
		{http.MethodGet, "/v1/o11y/traces/trace-123"},
	} {
		req := httptest.NewRequest(tc.method, "http://api.hanzo.ai"+tc.path, nil)
		req.Header.Set("X-Org-Id", "victim")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauth %s %s = %d %s, want 401", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestOrgScopedAPM_DependencyGraphOpsAndTraceDetail(t *testing.T) {
	now := time.Now().UTC()
	withMockAPMStore(t, func(_ context.Context, query string, args ...any) ([]map[string]any, error) {
		if !strings.Contains(query, "org = ?") || len(args) == 0 || args[0] != "carbon" {
			t.Errorf("expected org = ? bound to carbon; sql=%q args=%v", query, args)
		}
		switch {
		case strings.Contains(query, "INNER JOIN spans AS p"):
			return []map[string]any{
				{"parent": "gateway", "child": "api", "call_count": int64(50), "error_count": int64(1), "p50": float64(5e6), "p75": float64(8e6), "p90": float64(12e6), "p95": float64(15e6), "p99": float64(25e6)},
			}, nil
		case strings.Contains(query, "GROUP BY name"):
			return []map[string]any{
				{"name": "GET /v1/health", "p50": float64(2e6), "p95": float64(5e6), "p99": float64(9e6), "num_calls": int64(40), "error_count": int64(0)},
			}, nil
		case strings.Contains(query, "SELECT DISTINCT service FROM"):
			return []map[string]any{{"service": "api"}, {"service": "gateway"}}, nil
		case strings.Contains(query, "trace_id = ?"):
			return []map[string]any{
				{"time": now, "span_id": "s1", "trace_id": "tr1", "service": "api", "name": "GET /", "kind": "server", "duration": int64(3_000_000), "parent": "", "status": "ok"},
			}, nil
		default:
			return nil, nil
		}
	})

	h := gate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("should be handled by apmread")
	}))

	req := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/dependency_graph", strings.NewReader(`{}`))
	req.Header.Set("X-User-Id", "u1")
	req.Header.Set("X-Org-Id", "carbon")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"parent":"gateway"`) {
		t.Fatalf("dependency_graph = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/service/top_operations", strings.NewReader(`{"service":"api"}`))
	req.Header.Set("X-User-Id", "u1")
	req.Header.Set("X-Org-Id", "carbon")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"GET /v1/health"`) {
		t.Fatalf("top_operations = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "http://api.hanzo.ai/v1/o11y/services/list", nil)
	req.Header.Set("X-User-Id", "u1")
	req.Header.Set("X-Org-Id", "carbon")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gateway"`) {
		t.Fatalf("services/list = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "http://api.hanzo.ai/v1/o11y/traces/tr1", nil)
	req.Header.Set("X-User-Id", "u1")
	req.Header.Set("X-Org-Id", "carbon")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tr1"`) {
		t.Fatalf("traces/tr1 = %d %s", rec.Code, rec.Body.String())
	}
}

func TestOrgScopedRuntimeReads_LogsAndQueryRange(t *testing.T) {
	var gotBody string
	var gotOrg string
	var reached bool
	h := gate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		gotOrg = r.Header.Get("X-Org-Id")
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"success","data":{"results":[]}}`)
	}))

	// 1. GET /v1/o11y/logs allowed for org member (runtime binds WHERE org = ?).
	reached = false
	req := httptest.NewRequest(http.MethodGet, "http://api.hanzo.ai/v1/o11y/logs?limit=20", nil)
	req.Header.Set("X-User-Id", "u1")
	req.Header.Set("X-Org-Id", "carbon")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !reached || gotOrg != "carbon" {
		t.Fatalf("GET /v1/o11y/logs for org member = %d reached=%v org=%q, want 200", rec.Code, reached, gotOrg)
	}

	// 2. POST /v1/o11y/query_range for logs/traces builder_query allowed and body restored intact.
	for _, sig := range []string{"logs", "traces"} {
		reached = false
		gotBody = ""
		payload := `{"schemaVersion":"v1","requestType":"raw","compositeQuery":{"queries":[{"type":"builder_query","spec":{"name":"A","signal":"` + sig + `","limit":50}}]}}`
		req := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/query_range", strings.NewReader(payload))
		req.Header.Set("X-User-Id", "u1")
		req.Header.Set("X-Org-Id", "carbon")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !reached {
			t.Fatalf("POST /v1/o11y/query_range (%s) for org member = %d reached=%v %s, want 200", sig, rec.Code, reached, rec.Body.String())
		}
		if gotBody != payload {
			t.Fatalf("POST /v1/o11y/query_range (%s) body was not restored intact: got %q", sig, gotBody)
		}
	}

	// 3. POST /v1/o11y/query_range with raw SQL, PromQL, or metrics STILL refused 403 for non-SuperAdmin.
	for _, bad := range []string{
		`{"compositeQuery":{"queries":[{"type":"clickhouse_sql","spec":{"query":"SELECT * FROM event.log"}}]}}`,
		`{"compositeQuery":{"queries":[{"type":"promql","spec":{"query":"up"}}]}}`,
		`{"compositeQuery":{"queries":[{"type":"builder_query","spec":{"name":"A","signal":"metrics"}}]}}`,
	} {
		reached = false
		req := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/query_range", strings.NewReader(bad))
		req.Header.Set("X-User-Id", "u1")
		req.Header.Set("X-Org-Id", "carbon")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || reached {
			t.Fatalf("unscoped query_range %s = %d reached=%v, want 403", bad, rec.Code, reached)
		}
	}

	// 4. SuperAdmin can still execute raw SQL / PromQL query_range.
	reached = false
	reqSuper := httptest.NewRequest(http.MethodPost, "http://api.hanzo.ai/v1/o11y/query_range", strings.NewReader(`{"compositeQuery":{"queries":[{"type":"promql","spec":{"query":"up"}}]}}`))
	reqSuper.Header.Set("X-User-Id", "u_admin")
	reqSuper.Header.Set("X-User-IsAdmin", "true")
	recSuper := httptest.NewRecorder()
	h.ServeHTTP(recSuper, reqSuper)
	if recSuper.Code != http.StatusOK || !reached {
		t.Fatalf("SuperAdmin promql query_range = %d reached=%v, want 200", recSuper.Code, reached)
	}
}
