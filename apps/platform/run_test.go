package platform

import (
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
)

// TestRunCreatesAutoscaledServiceCR proves the container-serverless one-shot: POST
// /v1/platform/run queues a /v1/cd release into tenant-<org> (derived from the
// VALIDATED org, never the body) with the requested image, autoscaling bounds
// [minScale,maxScale], port, and default-host ingress — and returns the run's
// live URL + status.
func TestRunCreatesAutoscaledServiceCR(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		k := fakeK8s()
		app := mountAppK8s(t, k)

		code, body := do(t, app, http.MethodPost, "/v1/platform/run", "maxpower", map[string]any{
			"name":     "api",
			"image":    "ghcr.io/hanzoai/nginx:1.27",
			"port":     8080,
			"minScale": 2,
			"maxScale": 7,
			"shape":    "medium",
			"env":      []map[string]any{{"key": "LOG_LEVEL", "value": "info"}},
		})
		if code != http.StatusAccepted {
			t.Fatalf("run want 202, got %d (%s)", code, body)
		}

		var rv runView
		if err := json.Unmarshal(body, &rv); err != nil {
			t.Fatalf("decode runView: %v (%s)", err, body)
		}
		if rv.ID == "" || rv.Name != "api" || rv.Status != "deploying" || rv.Shape != "medium" {
			t.Fatalf("unexpected runView: %+v", rv)
		}
		if want := "https://api.hanzo.app"; rv.URL != want {
			t.Fatalf("url want %q, got %q", want, rv.URL)
		}

		// The /v1/cd release must exist in tenant-maxpower with the run's image,
		// autoscaling bounds, port, and default host — written via applyService.
		rec, ok := k.cd.(*fakeCDClient).get("tenant-maxpower", "api")
		if !ok {
			t.Fatal("/v1/cd release not created in tenant-maxpower")
		}
		if rec.Spec.Image == nil || rec.Spec.Image.Image != "ghcr.io/hanzoai/nginx:1.27" {
			t.Fatalf("release image wrong: %+v", rec.Spec.Image)
		}
		if rec.Spec.Image.MinScale != 2 || rec.Spec.Image.MaxScale != 7 {
			t.Fatalf("release autoscaling wrong: min=%d max=%d", rec.Spec.Image.MinScale, rec.Spec.Image.MaxScale)
		}
		if rec.Org != "maxpower" {
			t.Fatalf("release must be scoped to maxpower, got %q", rec.Org)
		}
		if len(rec.Hosts) != 1 || rec.Hosts[0] != "api.hanzo.app" {
			t.Fatalf("release ingress hosts wrong: %v", rec.Hosts)
		}

		// The run is a first-class Application in the org's default project: re-running
		// the same name UPDATES it in place (idempotent), not a second app.
		code, body = do(t, app, http.MethodPost, "/v1/platform/run", "maxpower", map[string]any{
			"name": "api", "image": "ghcr.io/hanzoai/nginx:1.28", "minScale": 1,
		})
		if code != http.StatusAccepted {
			t.Fatalf("re-run want 202, got %d (%s)", code, body)
		}
		code, listBody := do(t, app, http.MethodGet, "/v1/platform/projects/default/apps", "maxpower", nil)
		if code != http.StatusOK {
			t.Fatalf("list apps want 200, got %d (%s)", code, listBody)
		}
		var apps []appOut
		_ = json.Unmarshal(listBody, &apps)
		if len(apps) != 1 || apps[0].Slug != "api" || apps[0].Image.Tag != "1.28" {
			t.Fatalf("re-run must update one app to 1.28, got %+v", apps)
		}
	})
}

// TestRunTenantGateAndFailClosed proves /v1/platform/run refuses the forgeable no-principal
// path (403) and fails closed with 503 when the cluster is unreachable — never a
// fabricated URL.
func TestRunTenantGateAndFailClosed(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		// No validated principal (X-User-Id omitted) → 401, even with an org header.
		appNoCluster := mountApp(t)
		if code, _ := doAs(t, appNoCluster, http.MethodPost, "/v1/platform/run", "maxpower", "", map[string]any{
			"name": "api", "image": "ghcr.io/hanzoai/nginx:1.27",
		}); code != http.StatusUnauthorized {
			t.Fatalf("no-principal run want 401, got %d", code)
		}

		// Validated principal but no cluster → fail closed 503 (honest), not a fake URL.
		if code, body := do(t, appNoCluster, http.MethodPost, "/v1/platform/run", "maxpower", map[string]any{
			"name": "api", "image": "ghcr.io/hanzoai/nginx:1.27",
		}); code != http.StatusServiceUnavailable {
			t.Fatalf("no-cluster run want 503, got %d (%s)", code, body)
		}

		// Missing image is a 400 at the boundary.
		appK8s := mountAppK8s(t, fakeK8s())
		if code, _ := do(t, appK8s, http.MethodPost, "/v1/platform/run", "maxpower", map[string]any{"name": "api"}); code != http.StatusBadRequest {
			t.Fatalf("missing image want 400, got %d", code)
		}
	})
}

// TestRunWorksWithoutDefaultProjectRow pins the implicit default: an org whose
// IAM has not materialized the "default" project row yet can still run — the
// row is owed by provisioning, and a run must not 424 on it. Platform still
// never creates the project (nothing here writes the project store).
func TestRunWorksWithoutDefaultProjectRow(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		k := fakeK8s()
		app := mountAppK8s(t, k)
		code, body := do(t, app, http.MethodPost, "/v1/platform/run", "maxpower", map[string]any{
			"name": "api", "image": "ghcr.io/hanzoai/nginx:1.27", "port": 8080,
		})
		if code != http.StatusAccepted {
			t.Fatalf("run without a default project row want 202, got %d (%s)", code, body)
		}
	})
}
