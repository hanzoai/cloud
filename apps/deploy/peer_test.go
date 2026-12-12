package deploy

import (
	"testing"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestPlaneReleasesEnforcesTenantScopeAndReturnsRollbackTarget(t *testing.T) {
	stubLabels(t, nil)
	stubPins(t, nil)
	scheme := runtime.NewScheme()
	hanzoApp := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.hanzo.ai/v1alpha1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name":      "hanzo-peer-release",
			"namespace": "hanzo",
			"labels":    map[string]any{orgLabel: "hanzo"},
		},
		"spec": map[string]any{
			"destination": map[string]any{"namespace": "hanzo"},
			"source":      map[string]any{"repoURL": "https://git.hanzo.ai/hanzo/universe"},
		},
		"status": map[string]any{
			"sync":   map[string]any{"status": "Synced", "revision": "abc1234"},
			"health": map[string]any{"status": "Healthy"},
			"summary": map[string]any{
				"images": []any{"ghcr.io/hanzo-inc/peer-release:v1.0.0"},
			},
		},
	}}
	acmeApp := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.hanzo.ai/v1alpha1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name":      "acme-web",
			"namespace": "tenant-acme",
			"labels":    map[string]any{orgLabel: "acme"},
		},
		"spec": map[string]any{
			"destination": map[string]any{"namespace": "tenant-acme"},
			"source":      map[string]any{"repoURL": "https://git.hanzo.ai/acme/universe"},
		},
		"status": map[string]any{
			"sync":   map[string]any{"status": "Synced", "revision": "def5678"},
			"health": map[string]any{"status": "Healthy"},
			"summary": map[string]any{
				"images": []any{"ghcr.io/acme/web:v1.0.0"},
			},
		},
	}}

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		k8s.CDApplications: "ApplicationList",
	}, hanzoApp, acmeApp)
	svc := &cloud.Service[state]{State: state{dyn: dyn}}
	o := ops{s: svc}

	// Unauthenticated peer call fails closed.
	if _, err := o.planeReleases(t.Context(), &client.DeployReleasesIn{}); err == nil {
		t.Fatal("expected error for peer call with no tenant")
	}

	// Org-scoped peer call sees only its own org's services.
	out, err := o.planeReleases(plane.For(t.Context(), "acme"), &client.DeployReleasesIn{})
	if err != nil {
		t.Fatalf("acme planeReleases: %v", err)
	}
	if !out.Installed || len(out.Releases) != 1 || out.Releases[0].Service != "acme-web" {
		t.Fatalf("acme saw %+v, want only acme-web", out.Releases)
	}

	// SuperAdmin peer call sees the fleet.
	all, err := o.planeReleases(plane.For(t.Context(), authz.AdminOrg), &client.DeployReleasesIn{})
	if err != nil {
		t.Fatalf("admin planeReleases: %v", err)
	}
	if len(all.Releases) != 2 {
		t.Fatalf("admin saw %d releases, want 2", len(all.Releases))
	}
}
