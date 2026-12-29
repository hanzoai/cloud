package platform

import (
	"context"
	"testing"

	"hanzo.ai/cloud/k8s"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestAppsGVR pins the legacy App GVR identity for the fleet observer.
func TestAppsGVR(t *testing.T) {
	want := schema.GroupVersionResource{Group: "hanzo.ai", Version: "v1", Resource: "apps"}
	if k8s.Apps != want {
		t.Fatalf("k8s.Apps = %v, want %v", k8s.Apps, want)
	}
}

// TestTenantDeployTargetsCDNotAppCR proves customer PaaS deploys compile into
// the canonical /v1/cd release engine and NEVER write dead hanzo.ai/v1 App CRs.
func TestTenantDeployTargetsCDNotAppCR(t *testing.T) {
	k := fakeK8s()
	ctx := context.Background()

	if err := k.applyService(ctx, "maxpower", "proj", Application{Slug: "api", Replicas: 1, Port: 8080}, "ghcr.io/hanzoai/nginx:1.27"); err != nil {
		t.Fatalf("applyService: %v", err)
	}
	rec, ok := k.cd.(*fakeCDClient).get("tenant-maxpower", "api")
	if !ok {
		t.Fatal("deploy must record a /v1/cd release in tenant-maxpower")
	}
	if rec.Spec.Kind != "image" || rec.Spec.Image == nil || rec.Spec.Image.Image != "ghcr.io/hanzoai/nginx:1.27" {
		t.Fatalf("unexpected /v1/cd release spec: %+v", rec.Spec)
	}
	if _, err := k.dyn.Resource(k8s.Apps).Namespace("tenant-maxpower").Get(ctx, "api", metav1.GetOptions{}); err == nil {
		t.Fatal("legacy hanzo.ai/v1 App CR must NOT be created for customer deploys")
	}
}

// TestRedeployAdvancesCDReleaseInPlace — a redeploy over an existing /v1/cd app
// advances its release number with the new image rather than minting a twin.
func TestRedeployAdvancesCDReleaseInPlace(t *testing.T) {
	k := fakeK8s()
	ctx := context.Background()

	if err := k.applyService(ctx, "maxpower", "proj", Application{Slug: "api", Replicas: 1}, "ghcr.io/hanzoai/nginx:1.26"); err != nil {
		t.Fatalf("applyService initial: %v", err)
	}
	if err := k.applyService(ctx, "maxpower", "proj", Application{Slug: "api", Replicas: 1}, "ghcr.io/hanzoai/nginx:1.27"); err != nil {
		t.Fatalf("applyService redeploy: %v", err)
	}
	rec, ok := k.cd.(*fakeCDClient).get("tenant-maxpower", "api")
	if !ok || rec.Release != 2 || rec.Spec.Image.Image != "ghcr.io/hanzoai/nginx:1.27" {
		t.Fatalf("expected release 2 with 1.27, got %+v (ok=%v)", rec, ok)
	}
}

// TestDeleteRemovesTheCDApp — teardown removes the tenant's /v1/cd release so
// it stops reconciling (and stops billing).
func TestDeleteRemovesTheCDApp(t *testing.T) {
	k := fakeK8s()
	ctx := context.Background()

	if err := k.applyService(ctx, "maxpower", "proj", Application{Slug: "api", Replicas: 1}, "ghcr.io/hanzoai/nginx:1.27"); err != nil {
		t.Fatalf("applyService: %v", err)
	}
	if err := k.deleteService(ctx, "maxpower", "api"); err != nil {
		t.Fatalf("deleteService: %v", err)
	}
	if _, ok := k.cd.(*fakeCDClient).get("tenant-maxpower", "api"); ok {
		t.Error("/v1/cd app survived deleteService")
	}
}

// TestDeleteOfAnAbsentAppIsSuccess — teardown is idempotent.
func TestDeleteOfAnAbsentAppIsSuccess(t *testing.T) {
	k := fakeK8s()
	if err := k.deleteService(context.Background(), "maxpower", "ghost"); err != nil {
		t.Fatalf("deleting an absent app must be success (already gone), got %v", err)
	}
}
