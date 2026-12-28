package network

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const registryReconcilePath = "/v1/admin/network/registry/reconcile"

type registryMockZT struct {
	mu                                      sync.Mutex
	configs, services, policies, identities []map[string]any
	puts                                    map[string]int
	patches                                 []map[string]any
}

func newRegistryMockZT(identities ...map[string]any) *registryMockZT {
	ids := append([]map[string]any{{
		"id": "i-cloud", "name": subjectOf(cloudClient), "externalId": subjectOf(cloudClient),
		"isAdmin": true, "roleAttributes": []any{"org-admin"},
	}}, identities...)
	return &registryMockZT{identities: ids, puts: map[string]int{}}
}

func (m *registryMockZT) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(mgmtBase+"/authenticate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"token": "reg-sess", "expiresAt": time.Now().Add(20 * time.Minute).Format(time.RFC3339),
		}})
	})
	mux.HandleFunc(mgmtBase+"/configs", func(w http.ResponseWriter, r *http.Request) { m.handleCol(w, r, "cfg", &m.configs) })
	mux.HandleFunc(mgmtBase+"/services", func(w http.ResponseWriter, r *http.Request) { m.handleCol(w, r, "svc", &m.services) })
	mux.HandleFunc(mgmtBase+"/service-policies", func(w http.ResponseWriter, r *http.Request) { m.handleCol(w, r, "pol", &m.policies) })
	mux.HandleFunc(mgmtBase+"/identities", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if r.Header.Get(sessionHeader) == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f := r.URL.Query().Get("filter")
		var match []map[string]any
		switch {
		case f == "":
			match = m.identities
		case strings.HasPrefix(f, "name="), strings.HasPrefix(f, "externalId="):
			key, raw, _ := strings.Cut(f, "=")
			var want string
			_ = json.Unmarshal([]byte(raw), &want)
			for _, id := range m.identities {
				if id[key] == want {
					match = append(match, id)
				}
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writePage(w, match)
	})
	mux.HandleFunc(mgmtBase+"/identities/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, mgmtBase+"/identities/")
		i := slices.IndexFunc(m.identities, func(it map[string]any) bool { return it["id"] == id })
		var body map[string]any
		if r.Header.Get(sessionHeader) == "" || i < 0 || r.Method != http.MethodPatch || json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.identities[i]["roleAttributes"] = body["roleAttributes"]
		m.patches = append(m.patches, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{}}`))
	})
	mux.HandleFunc(mgmtBase+"/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, mgmtBase+"/"), "/")
		var body map[string]any
		if r.Header.Get(sessionHeader) == "" || r.Method != http.MethodPut || len(parts) != 2 || json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		items := map[string][]map[string]any{"configs": m.configs, "services": m.services, "service-policies": m.policies}[parts[0]]
		i := slices.IndexFunc(items, func(it map[string]any) bool { return it["id"] == parts[1] })
		if i < 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for k, v := range body {
			items[i][k] = v
		}
		m.puts[parts[0]]++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (m *registryMockZT) handleCol(w http.ResponseWriter, r *http.Request, prefix string, store *[]map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Header.Get(sessionHeader) == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		writePage(w, named(r, *store))
		return
	}
	var body map[string]any
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if held(w, *store, body["name"]) {
		return
	}
	id := fmt.Sprintf("%s-%d", prefix, len(*store)+1)
	rec := map[string]any{"id": id}
	for k, v := range body {
		rec[k] = v
	}
	*store = append(*store, rec)
	writeCreated(w, id)
}

func mountRegistryApp(t *testing.T, m *registryMockZT, withAudit bool) *zip.App {
	t.Helper()
	if m != nil {
		iam := &fakeIAM{id: cloudClient, secret: "s3cr3t"}
		t.Setenv("ZT_CONTROLLER_URL", m.server(t).URL)
		t.Setenv("IAM_URL", iam.server(t).URL)
		t.Setenv("IAM_CLIENT_ID", cloudClient)
		t.Setenv("IAM_CLIENT_SECRET", "s3cr3t")
	} else {
		t.Setenv("IAM_CLIENT_ID", "")
		t.Setenv("IAM_CLIENT_SECRET", "")
	}
	var deps cloud.Deps
	if withAudit {
		tr, err := audit.Open(t.TempDir(), "audit", nil)
		if err != nil {
			t.Fatalf("audit.Open: %v", err)
		}
		t.Cleanup(func() { _ = tr.Close() })
		deps.Audit = tr
	}
	app := zip.New(zip.Config{Logger: luxlog.NewNoOpLogger()})
	compose(app)
	if err := Use(app, deps); err != nil {
		t.Fatalf("Use: %v", err)
	}
	return app
}

func postReconcile(t *testing.T, app *zip.App, super, orgAdmin bool, body string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, registryReconcilePath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Id", "hanzo")
	req.Header.Set("X-User-Id", "admin/z")
	if super {
		req.Header.Set("X-User-IsAdmin", "true")
	}
	if orgAdmin {
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("POST %s: %v", registryReconcilePath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestRegistryReconcileRejectsNonSuperAdmin(t *testing.T) {
	app := mountRegistryApp(t, newRegistryMockZT(), true)
	payload := `{"services":[{"name":"cloud","host":"cloud.hanzo.svc","port":8000}]}`
	if code, _ := postReconcile(t, app, false, false, payload); code != http.StatusForbidden {
		t.Fatalf("plain member want 403, got %d", code)
	}
	if code, _ := postReconcile(t, app, false, true, payload); code != http.StatusForbidden {
		t.Fatalf("org admin want 403, got %d", code)
	}
	o := ops{s: &cloud.Service[state]{State: state{cl: &client{}}}}
	if _, err := o.reconcileRegistry(context.Background(), &RegistrySpec{}); err == nil {
		t.Fatal("direct non-super call succeeded, want 403")
	}
}

func TestRegistryReconcileFailsClosedWhenZTUnconfigured(t *testing.T) {
	app := mountRegistryApp(t, nil, false)
	payload := `{"services":[{"name":"cloud","host":"cloud.hanzo.svc","port":8000}]}`
	if code, body := postReconcile(t, app, true, false, payload); code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured ZT want 503, got %d (%s)", code, body)
	}
}

func TestRegistryReconcileIdempotentServicesAndIdentities(t *testing.T) {
	mock := newRegistryMockZT(map[string]any{
		"id": "i-ingress", "name": "admin/hanzo-ingress", "externalId": "admin/hanzo-ingress",
		"roleAttributes": []any{"existing-role", "org-admin"},
	})
	app := mountRegistryApp(t, mock, true)
	body := `{
		"services": [
			{"name": "cloud", "host": "cloud.hanzo.svc", "port": 8000},
			{"name": "dds", "host": "dds.hanzo.svc", "portRange": "4317-4319", "intercept": "dds.internal.zt", "bindRoles": ["#dds-router"]}
		],
		"identities": [
			{"name": "admin/hanzo-ingress", "roles": ["cloud-dial", "dds-dial"]},
			{"name": "admin/missing-agent", "roles": ["cloud-dial"]}
		]
	}`

	code, raw := postReconcile(t, app, true, false, body)
	if code != http.StatusOK {
		t.Fatalf("first reconcile want 200, got %d (%s)", code, raw)
	}
	var out RegistryReconcileOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.ReconciledServices != 2 || out.ReconciledIdentities != 1 || len(out.Results) != 4 {
		t.Fatalf("unexpected summary: %+v", out)
	}
	if out.Results[0].Status != "created" || out.Results[1].Status != "created" ||
		out.Results[2].Status != "updated" || out.Results[3].Status != "not_found" {
		t.Fatalf("unexpected statuses: %+v", out.Results)
	}
	if len(mock.configs) != 4 || len(mock.services) != 2 || len(mock.policies) != 4 {
		t.Fatalf("objects configs=%d services=%d policies=%d, want 4/2/4",
			len(mock.configs), len(mock.services), len(mock.policies))
	}
	if mock.configs[2]["data"].(map[string]any)["forwardPort"] != true {
		t.Fatalf("dds host.v1 want forwardPort=true, got %+v", mock.configs[2]["data"])
	}
	if len(mock.policies[0]["identityRoles"].([]any)) != 1 || mock.policies[0]["identityRoles"].([]any)[0] != "#platform-host" {
		t.Fatalf("cloud default bind policy identityRoles = %v, want [#platform-host]", mock.policies[0]["identityRoles"])
	}
	if mock.policies[2]["identityRoles"].([]any)[0] != "#dds-router" {
		t.Fatalf("dds bind policy identityRoles mismatch: %+v", mock.policies[2])
	}
	wantRoles := []any{"cloud-dial", "dds-dial", "existing-role", "org-admin"}
	if len(mock.patches) != 1 || fmt.Sprint(mock.patches[0]["roleAttributes"]) != fmt.Sprint(wantRoles) {
		t.Fatalf("identity patches = %+v, want single patch with %v", mock.patches, wantRoles)
	}

	// Second run: idempotent PUT/replace for all 10 service objects and zero extra identity PATCH.
	code, raw = postReconcile(t, app, true, false, body)
	if code != http.StatusOK {
		t.Fatalf("second reconcile want 200, got %d (%s)", code, raw)
	}
	var out2 RegistryReconcileOut
	if err := json.Unmarshal(raw, &out2); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	if out2.Results[0].Status != "updated" || out2.Results[1].Status != "updated" || out2.Results[2].Status != "unchanged" {
		t.Fatalf("second run statuses = %+v", out2.Results)
	}
	if mock.puts["configs"] != 4 || mock.puts["services"] != 2 || mock.puts["service-policies"] != 4 || len(mock.patches) != 1 {
		t.Fatalf("second run puts=%+v patches=%d", mock.puts, len(mock.patches))
	}
}

func TestRegistryReconcileFromFileAndYAML(t *testing.T) {
	mock := newRegistryMockZT(map[string]any{
		"id": "i-ing", "name": "admin/hanzo-ingress", "roleAttributes": []any{"org-admin"},
	})
	yamlContent := `services:
  - name: explorer-api
    host: explorer.lux.svc
    port: 4000
  - name: s3-http
    host: s3.hanzo.svc
    portRange: "9000-9001"
identities:
  - name: admin/hanzo-ingress
    authPolicyId: iam
    isAdmin: true
    roles:
      - explorer-api-dial
      - s3-http-dial
`
	filePath := filepath.Join(t.TempDir(), "registry.yaml")
	if err := os.WriteFile(filePath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write temp registry: %v", err)
	}
	t.Setenv("ZT_REGISTRY_FILE", filePath)
	app := mountRegistryApp(t, mock, false)

	code, raw := postReconcile(t, app, true, false, `{}`)
	if code != http.StatusOK {
		t.Fatalf("file fallback want 200, got %d (%s)", code, raw)
	}
	var out RegistryReconcileOut
	if err := json.Unmarshal(raw, &out); err != nil || out.ReconciledServices != 2 || out.ReconciledIdentities != 1 {
		t.Fatalf("file reconcile mismatch: %+v (%v)", out, err)
	}

	inlineYAML, _ := json.Marshal(map[string]any{"registry_yaml": "services:\n  - name: evo\n    host: evo.lan\n    port: 8080\n"})
	if code, body := postReconcile(t, app, true, false, string(inlineYAML)); code != http.StatusOK {
		t.Fatalf("inline registry_yaml want 200, got %d (%s)", code, body)
	}
	if code, _ := postReconcile(t, app, true, false, `{"services":[{"name":"bad_name","host":"h","port":80}]}`); code != http.StatusBadRequest {
		t.Fatalf("invalid service name want 400, got %d", code)
	}
	if code, _ := postReconcile(t, app, true, false, `{"services":[{"name":"ok","host":"h","port_range":"9000-8000"}]}`); code != http.StatusBadRequest {
		t.Fatalf("inverted port range want 400, got %d", code)
	}
}

func TestRegistryReconcileDefaultAndExplicitBindRoles(t *testing.T) {
	mock := newRegistryMockZT()
	app := mountRegistryApp(t, mock, true)
	body := `{
		"services": [
			{"name": "default-svc", "host": "default.hanzo.svc", "port": 8000},
			{"name": "explicit-all", "host": "all.hanzo.svc", "port": 8001, "bindRoles": ["all"]},
			{"name": "custom-svc", "host": "custom.hanzo.svc", "port": 8002, "bindRoles": ["#custom-host", "edge-b"]}
		]
	}`
	code, raw := postReconcile(t, app, true, false, body)
	if code != http.StatusOK {
		t.Fatalf("reconcile want 200, got %d (%s)", code, raw)
	}
	if len(mock.policies) != 6 {
		t.Fatalf("policies = %d, want 6", len(mock.policies))
	}
	if got := fmt.Sprint(mock.policies[0]["identityRoles"]); got != "[#platform-host]" {
		t.Fatalf("default-svc bind identityRoles = %s, want [#platform-host]", got)
	}
	if got := fmt.Sprint(mock.policies[2]["identityRoles"]); got != "[#all]" {
		t.Fatalf("explicit-all bind identityRoles = %s, want [#all]", got)
	}
	if got := fmt.Sprint(mock.policies[4]["identityRoles"]); got != "[#custom-host #edge-b]" {
		t.Fatalf("custom-svc bind identityRoles = %s, want [#custom-host #edge-b]", got)
	}
}
