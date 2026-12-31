package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/mcp"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
	fiber "zap-proto.io/fiber/v3"
	"zap-proto.io/zip"
)

type memKMS struct {
	mu      sync.RWMutex
	secrets map[string][]byte
}

func newMemKMS() *memKMS { return &memKMS{secrets: map[string][]byte{}} }

func (m *memKMS) GetSecret(_ context.Context, ref string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.secrets[ref]
	if !ok {
		return nil, secret.ErrNone
	}
	return append([]byte(nil), v...), nil
}

func (m *memKMS) PutSecret(_ context.Context, ref string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.secrets[ref] = append([]byte(nil), value...)
	return nil
}

func (m *memKMS) DeleteSecret(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.secrets[ref]; !ok {
		return secret.ErrNone
	}
	delete(m.secrets, ref)
	return nil
}

func (m *memKMS) Sign(_ context.Context, _ string, _ []byte) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func mountRegistryApp(t *testing.T, kms secret.Store, httpClient *http.Client) (*zip.App, *Registry, func(method, path, org string, body any) (*http.Response, []byte)) {
	t.Helper()
	t.Setenv(locus.Env, "")
	t.Setenv(locus.AdminEnv, "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	z := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	z.Use(cloud.Bridge())
	if err := Use(z, cloud.Deps{KMS: kms}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	reg := mountedRegistry.Load()
	if httpClient != nil {
		reg.http = httpClient
	}
	t.Cleanup(func() { _ = Shutdown() })

	fa := z.Fiber()
	do := func(method, path, org string, body any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader = bytes.NewReader(nil)
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Content-Type", "application/json")
		if org != "" {
			req.Header.Set("X-Org-Id", org)
			req.Header.Set("X-User-Id", "u_"+org)
		}
		resp, err := fa.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	return z, reg, do
}

// TestCanonicalPluginKindsAndIsolation verifies that all 5 canonical kinds
// (native, oauth, key, channel, mcp) register cleanly with per-org isolation,
// while non-canonical kinds are rejected.
func TestCanonicalPluginKindsAndIsolation(t *testing.T) {
	kms := newMemKMS()
	_, _, do := mountRegistryApp(t, kms, nil)

	// Unsupported / retired kinds are refused with 400.
	resp, body := do(http.MethodPost, "/v1/plugins", "acme", map[string]any{
		"name": "Unsupported", "kind": "legacy",
	})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "native|oauth|key|channel|mcp") {
		t.Fatalf("unsupported kind: got %d (%s), want 400 listing canonical kinds", resp.StatusCode, body)
	}

	// Register all 5 canonical plugin kinds.
	cases := []map[string]any{
		{"id": "billing-native", "name": "Billing", "kind": KindNative},
		{"id": "git-oauth", "name": "Git OAuth", "kind": KindOAuth},
		{"id": "payments-key", "name": "Payments API", "kind": KindKey, "authSecret": "sk_test_12345"},
		{"id": "ops-chan", "name": "Ops Channel", "kind": KindChannel},
		{"id": "docs-mcp", "name": "Docs MCP", "kind": KindMCP, "endpoint": "https://mcp.example.com/rpc"},
	}
	for _, tc := range cases {
		resp, body := do(http.MethodPost, "/v1/plugins", "acme", tc)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("register %v: got %d (%s), want 201", tc["id"], resp.StatusCode, body)
		}
		if strings.Contains(string(body), "sk_test_12345") {
			t.Fatalf("raw authSecret leaked in response: %s", body)
		}
	}

	// List all 5 for acme; beta sees 0 (tenant isolation).
	resp, body = do(http.MethodGet, "/v1/plugins", "acme", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list acme: %d (%s)", resp.StatusCode, body)
	}
	var listed ListPluginsOut
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listed.Total != 5 || len(listed.Data) != 5 {
		t.Fatalf("acme total=%d len=%d, want 5", listed.Total, len(listed.Data))
	}

	resp, body = do(http.MethodGet, "/v1/plugins", "beta", nil)
	_ = json.Unmarshal(body, &listed)
	if resp.StatusCode != http.StatusOK || listed.Total != 0 {
		t.Fatalf("beta must see 0 plugins, got %d (%s)", resp.StatusCode, body)
	}

	// beta cannot GET or DELETE acme's plugin by id, and acme's plugin survives.
	if resp, body := do(http.MethodGet, "/v1/plugins/payments-key", "beta", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("beta GET acme plugin want 404, got %d (%s)", resp.StatusCode, body)
	}
	if resp, body := do(http.MethodDelete, "/v1/plugins/payments-key", "beta", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("beta DELETE acme plugin want 404, got %d (%s)", resp.StatusCode, body)
	}
	if resp, body := do(http.MethodGet, "/v1/plugins/payments-key", "acme", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("acme plugin must survive cross-org delete attempt, got %d (%s)", resp.StatusCode, body)
	}

	// Cross-org KMS authRef is refused.
	resp, body = do(http.MethodPost, "/v1/plugins", "beta", map[string]any{
		"id":       "evil-mcp",
		"name":     "Evil",
		"kind":     KindMCP,
		"endpoint": "https://mcp.example.com/rpc",
		"authRef":  "orgs/acme/plugins/payments-key/auth",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-org authRef want 400, got %d (%s)", resp.StatusCode, body)
	}
}

// TestRemoteMCPPluginDiscoveryAndV1MCPProjection proves end-to-end:
//  1. Registering a remote kind="mcp" plugin via POST /v1/plugins seals its
//     authSecret in KMS and discovers its tools via JSON-RPC tools/list.
//  2. Concurrent ?refresh=true / discover calls coalesce via singleflight with
//     zero background polling.
//  3. Registered MCP plugin tools project directly into the host's /v1/mcp
//     (tools/list + tools/call) scoped strictly to the owning org, injecting
//     the KMS-resolved auth header on outbound calls.
//  4. Deleting the plugin removes its tools from /v1/mcp and purges KMS.
func TestRemoteMCPPluginDiscoveryAndV1MCPProjection(t *testing.T) {
	var (
		listCalls atomic.Int32
		callCount atomic.Int32
		lastAuth  atomic.Value
	)
	const expectedSecret = "Bearer mcp_secret_token_999"

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		lastAuth.Store(auth)
		if auth != expectedSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			listCalls.Add(1)
			time.Sleep(25 * time.Millisecond) // allow concurrent callers to coalesce via singleflight
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "search_issues",
							"description": "Search remote tracker issues",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"query": map[string]any{"type": "string"},
								},
							},
						},
					},
				},
			})
		case "tools/call":
			callCount.Add(1)
			args, _ := req.Params["arguments"].(map[string]any)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": "matched:" + strings.TrimSpace(args["query"].(string))},
					},
				},
			})
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	}))
	defer remote.Close()

	kms := newMemKMS()
	_, _, do := mountRegistryApp(t, kms, remote.Client())

	// 1. Register kind="mcp" plugin with authSecret + discover=true.
	resp, body := do(http.MethodPost, "/v1/plugins", "acme", map[string]any{
		"id":         "tracker",
		"name":       "Tracker Remote MCP",
		"kind":       KindMCP,
		"endpoint":   remote.URL,
		"authHeader": "Authorization",
		"authSecret": expectedSecret,
		"discover":   true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register mcp plugin: %d (%s)", resp.StatusCode, body)
	}
	if strings.Contains(string(body), expectedSecret) {
		t.Fatalf("secret leaked in register response: %s", body)
	}
	var rec PluginRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("decode rec: %v", err)
	}
	if !rec.HasSecret || rec.AuthRef != "orgs/acme/plugins/tracker/auth" {
		t.Fatalf("unexpected auth metadata: %+v", rec)
	}
	if len(rec.Tools) != 1 || rec.Tools[0].Name != "search_issues" || rec.Tools[0].QualifiedName != "tracker_search_issues" {
		t.Fatalf("unexpected discovered tools: %+v", rec.Tools)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("expected 1 remote tools/list call on register, got %d", got)
	}

	// 2. Concurrent GET /v1/plugins?refresh=true coalesces via singleflight.
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, b := do(http.MethodGet, "/v1/plugins?refresh=true", "acme", nil)
			if r.StatusCode != http.StatusOK {
				t.Errorf("concurrent refresh got %d (%s)", r.StatusCode, b)
			}
		}()
	}
	wg.Wait()
	if got := listCalls.Load(); got > 2 {
		t.Fatalf("singleflight failed to coalesce concurrent refreshes: listCalls=%d", got)
	}

	// 3. Project into host /v1/mcp via client.Use and verify tools/list + tools/call.
	host := zip.New(zip.Config{AppName: "host", DisableStartupMessage: true})
	host.Use(cloud.Bridge())
	m := client.Use(host, mcp.Path, nil, func(string) (string, string, error) {
		return "", "", errors.New("no child")
	})
	_ = m

	mcpCall := func(org string, payload map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, mcp.Path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-user-jwt")
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u_"+org)
		r, err := host.Fiber().Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatalf("POST %s: %v", mcp.Path, err)
		}
		defer func() { _ = r.Body.Close() }()
		raw, _ := io.ReadAll(r.Body)
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode mcp reply: %v (%s)", err, raw)
		}
		return out
	}

	// Owning org ("acme") sees "tracker_search_issues" on /v1/mcp tools/list.
	listed := mcpCall("acme", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	resMap, _ := listed["result"].(map[string]any)
	rawTools, _ := resMap["tools"].([]any)
	foundTool := false
	for _, item := range rawTools {
		if tm, ok := item.(map[string]any); ok && tm["name"] == "tracker_search_issues" {
			foundTool = true
		}
	}
	if !foundTool {
		t.Fatalf("/v1/mcp tools/list missing tracker_search_issues for acme: %+v", listed)
	}

	// Another org ("beta") must NOT see acme's MCP plugin tools.
	betaListed := mcpCall("beta", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	betaTools, _ := betaListed["result"].(map[string]any)["tools"].([]any)
	for _, item := range betaTools {
		if tm, ok := item.(map[string]any); ok && tm["name"] == "tracker_search_issues" {
			t.Fatalf("/v1/mcp leaked acme tool into beta: %+v", betaListed)
		}
	}

	// Calling "tracker_search_issues" through /v1/mcp dispatches to remote MCP with KMS auth header.
	called := mcpCall("acme", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "tracker_search_issues",
			"arguments": map[string]any{"query": "hip-1505"},
		},
	})
	rawCalled, _ := json.Marshal(called)
	if !strings.Contains(string(rawCalled), "matched:hip-1505") {
		t.Fatalf("/v1/mcp tools/call unexpected response: %s", rawCalled)
	}
	if callCount.Load() != 1 || lastAuth.Load() != expectedSecret {
		t.Fatalf("remote call count=%d auth=%v", callCount.Load(), lastAuth.Load())
	}

	// Direct /v1/plugins/tools projection also lists it.
	resp, body = do(http.MethodGet, "/v1/plugins/tools", "acme", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "tracker_search_issues") {
		t.Fatalf("GET /v1/plugins/tools got %d (%s)", resp.StatusCode, body)
	}

	// 4. Delete removes plugin, purges KMS secret, and removes tool from /v1/mcp.
	resp, body = do(http.MethodDelete, "/v1/plugins/tracker", "acme", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete plugin got %d (%s), want 204", resp.StatusCode, body)
	}
	if _, err := kms.GetSecret(context.Background(), "orgs/acme/plugins/tracker/auth"); !errors.Is(err, secret.ErrNone) {
		t.Fatalf("KMS secret should be purged on delete, got err=%v", err)
	}
	afterDel := mcpCall("acme", map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/list"})
	afterTools, _ := afterDel["result"].(map[string]any)["tools"].([]any)
	for _, item := range afterTools {
		if tm, ok := item.(map[string]any); ok && tm["name"] == "tracker_search_issues" {
			t.Fatalf("deleted plugin tool still present on /v1/mcp: %+v", afterDel)
		}
	}
}

// TestZeroPollingTickersInPluginPackage enforces the HIP-1505 zero-polling
// invariant across every non-test Go file in apps/plugin.
func TestZeroPollingTickersInPluginPackage(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(".", e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for _, forbidden := range []string{"NewTicker", "time.Tick("} {
			if strings.Contains(string(src), forbidden) {
				t.Errorf("%s contains forbidden polling ticker %q", e.Name(), forbidden)
			}
		}
	}
}
