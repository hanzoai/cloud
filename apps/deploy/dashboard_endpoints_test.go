package deploy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/zap"
	luxlog "lux.network/log"

	"zap-proto.io/zip"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

// getJSON drives one guarded GET through the full router as a SuperAdmin and
// decodes the JSON body. It asserts a 200 so a route-not-registered (404) or a
// guard reject (403) fails loudly.
func getJSON(t *testing.T, s *cloud.Service[state], path string) map[string]any {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	routes(app, s)
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("X-User-IsAdmin", "true")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s (admin) = %d, want 200", path, resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return body
}

// ── clusters endpoint ─────────────────────────────────────────────────────────

// TestDashClustersEndpoint: /clusters returns a ClusterList the SPA's Destination
// column reads (items[].server/name/connectionState), with the fleet's app count,
// and NO cluster credential.
func TestDashClustersEndpoint(t *testing.T) {
	s := fakeService(
		appCR("App", "hanzo", "cloud", "u1", "ghcr.io/hanzoai/cloud", "v1", "Running", 1, 1),
		appCR("App", "hanzo", "iam", "u2", "ghcr.io/hanzoai/iam", "v1", "Running", 1, 1),
	)
	body := getJSON(t, s, "/v1/cd/clusters")

	items, ok := body["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("clusters items = %v, want exactly one (in-cluster)", body["items"])
	}
	c0 := items[0].(map[string]any)
	if c0["server"] != inClusterServer || c0["name"] != inClusterName {
		t.Fatalf("cluster[0] = %v, want in-cluster", c0)
	}
	if cs, _ := c0["connectionState"].(map[string]any); cs["status"] != "Successful" {
		t.Fatalf("connectionState = %v, want status Successful", c0["connectionState"])
	}
	if info, _ := c0["info"].(map[string]any); info["applicationsCount"].(float64) != 2 {
		t.Fatalf("applicationsCount = %v, want 2", c0["info"])
	}
	// Credential-leak guard at the HTTP boundary.
	raw, _ := json.Marshal(body)
	for _, forbidden := range []string{"config", "bearerToken", "tlsClientConfig", "execProviderConfig"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("clusters response leaked %q: %s", forbidden, raw)
		}
	}
}

// ── projects endpoint ─────────────────────────────────────────────────────────

// TestDashProjectsEndpoint_Synthesizes: with no AppProject CRD served, /projects
// synthesizes the distinct App-CR project set (default always present).
func TestDashProjectsEndpoint_Synthesizes(t *testing.T) {
	s := fakeService(appCR("App", "hanzo", "cloud", "u1", "ghcr.io/hanzoai/cloud", "v1", "Running", 1, 1))
	body := getJSON(t, s, "/v1/cd/projects")

	items, ok := body["items"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("projects items = %v, want at least [default]", body["items"])
	}
	found := false
	for _, it := range items {
		if it.(map[string]any)["metadata"].(map[string]any)["name"] == "default" {
			found = true
		}
	}
	if !found {
		t.Fatalf("projects missing 'default': %v", items)
	}
}

// TestDashProjectsEndpoint_PrefersRealCRs: when real AppProject CRs are served,
// /projects lists THOSE (not synthesized ones) and surfaces only intended fields.
func TestDashProjectsEndpoint_PrefersRealCRs(t *testing.T) {
	s := fakeService(
		appCR("App", "hanzo", "cloud", "u1", "ghcr.io/hanzoai/cloud", "v1", "Running", 1, 1),
		appProjectCR("team-a", "https://git.hanzo.ai/team-a/*"),
	)
	body := getJSON(t, s, "/v1/cd/projects")
	items := body["items"].([]any)
	names := map[string]bool{}
	for _, it := range items {
		names[it.(map[string]any)["metadata"].(map[string]any)["name"].(string)] = true
	}
	if !names["team-a"] {
		t.Fatalf("real AppProject 'team-a' not listed: %v", names)
	}
	// The synthesized 'default' must NOT appear when real projects are preferred.
	if names["default"] {
		t.Fatalf("synthesized 'default' present alongside real projects: %v", names)
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), "secret-role") {
		t.Fatalf("real AppProject leaked role metadata: %s", raw)
	}
}

// ── auth: every new route is SuperAdmin-gated ─────────────────────────────────

// TestNewRoutesRequireAdmin: clusters, projects, and the stream must 403 without
// the SuperAdmin claim (fail-closed, no fleet/cluster data to an anonymous caller).
func TestNewRoutesRequireAdmin(t *testing.T) {
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	routes(app, fakeService())
	for _, path := range []string{"/v1/cd/clusters", "/v1/cd/projects", "/v1/cd/stream/applications"} {
		// EventSource sends Accept: text/event-stream + Sec-Fetch-Dest: empty, so a
		// non-admin gets a 403 (not the browser-document redirect) — assert both.
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Sec-Fetch-Dest", "empty")
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		code := resp.StatusCode
		_ = resp.Body.Close()
		if code != http.StatusForbidden {
			t.Errorf("GET %s WITHOUT admin = %d, want 403", path, code)
		}
	}
}

// ── stream: ZAP realtime descriptor + scoped snapshot ────────────────────────

// TestStreamFailsClosedWithoutCluster: no k8s client → the handler 503s BEFORE
// returning any snapshot or descriptor (fail-closed).
func TestStreamFailsClosedWithoutCluster(t *testing.T) {
	noK8s := &cloud.Service[state]{Log: luxlog.New("test"), State: state{initErr: "no kubeconfig", store: memoryStore(), engine: newEngine()}}
	_, err := (ops{s: noK8s}).streamApplications(t.Context(), &cloud.Unit{})
	if err == nil {
		t.Fatal("streamApplications with no cluster client = nil error, want 503")
	}
	var he *zip.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusServiceUnavailable {
		t.Fatalf("stream no-cluster error = %v, want 503 HTTPError", err)
	}
}

// TestStreamApplicationsReturnsZAPRealtimeAndApps: GET /v1/cd/stream/applications
// returns the projected apps plus the canonical binary ZAP realtime descriptor.
func TestStreamApplicationsReturnsZAPRealtimeAndApps(t *testing.T) {
	s := fakeService(
		appCR("App", "hanzo", "cloud", "u1", "ghcr.io/hanzoai/cloud", "v1", "Running", 1, 1),
		appCR("App", "hanzo", "iam", "u2", "ghcr.io/hanzoai/iam", "v1", "Running", 1, 1),
	)
	resp := getAs(t, s, "/v1/cd/stream/applications", map[string]string{"X-User-IsAdmin": "true"})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/cd/stream/applications = %d, want 200", resp.StatusCode)
	}
	var out deployApplicationsStream
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode stream out: %v", err)
	}
	if out.Realtime.Protocol != "zap" || out.Realtime.Endpoint != zap.Path ||
		out.Realtime.WSEndpoint != zap.WSPath || out.Realtime.Subject != "t-admin-deploy.events" {
		t.Fatalf("unexpected realtime descriptor: %+v", out.Realtime)
	}
	names := map[string]bool{}
	for _, app := range out.Applications {
		if app.APIVersion != "argoproj.io/v1alpha1" || app.Kind != "Application" {
			t.Fatalf("application is not an argo Application: %+v", app)
		}
		names[app.Metadata.Name] = true
	}
	if !names["cloud"] || !names["iam"] {
		t.Fatalf("stream snapshot missing an app: got %v", names)
	}
}

// TestStreamBurstZeroAppsNoPanic: an empty fleet returns empty apps slice without panic.
func TestStreamBurstZeroAppsNoPanic(t *testing.T) {
	apps := collectScopedApps(fakeService(), superScope(), t.Context())
	if len(apps) != 0 {
		t.Fatalf("zero-app snapshot returned %d apps, want 0", len(apps))
	}
}

// TestForwardWatchSkipsTypedNilObjectNotFatal proves a malformed watch event
// carrying a typed-nil *unstructured.Unstructured is skipped, not fatal: the
// forwardWatch goroutine must not nil-deref on GetName() and a following valid
// event must still forward. A watch event is a system boundary and the read
// plane installs no panic recovery — a crash here would take down the process.
func TestForwardWatchSkipsTypedNilObjectNotFatal(t *testing.T) {
	ctx := t.Context()
	fw := watch.NewFake()
	events := make(chan streamEvent, 4)
	go forwardWatch(ctx, superScope(), "hanzo", fw, events)

	go func() {
		// a typed-nil object as ADDED: e.Object.(*unstructured.Unstructured) is
		// (nil, true), so the pre-guard code nil-derefs on GetName().
		fw.Action(watch.Added, (*unstructured.Unstructured)(nil))
		// then a valid App CR in a platform namespace — must still come through.
		fw.Action(watch.Added, appCR("App", "hanzo", "cloud", "u1", "ghcr.io/hanzoai/cloud", "v1", "Running", 1, 1))
	}()

	select {
	case ev := <-events:
		if ev.obj == nil || ev.obj.GetName() != "cloud" {
			t.Fatalf("expected the valid App CR to forward; got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("valid event never arrived — forwardWatch died on the typed-nil object")
	}
}

// ── watchType mapping ─────────────────────────────────────────────────────────

func TestWatchTypeMapsArgoVocab(t *testing.T) {
	cases := map[string]string{"ADDED": "ADDED", "MODIFIED": "MODIFIED", "DELETED": "DELETED", "BOOKMARK": "", "ERROR": ""}
	for in, want := range cases {
		if got := watchType(watch.EventType(in)); got != want {
			t.Errorf("watchType(%q) = %q, want %q", in, got, want)
		}
	}
}
