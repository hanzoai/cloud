package deploy

import (
	"testing"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/plane"
)

func TestPlaneReleasesEnforcesTenantScopeAndReturnsRollbackTarget(t *testing.T) {
	stubLabels(t, nil)
	svc := fakeService()
	place(t, svc, "hanzo", "hanzo-peer-release", "ghcr.io/hanzo-inc/peer-release:v1.0.0"+oneSum, "ghcr.io/hanzo-inc/peer-release:v2.0.0"+twoSum)
	place(t, svc, "tenant-acme", "acme-web", "ghcr.io/acme/web:v1.0.0"+oneSum, "ghcr.io/acme/web:v2.0.0"+twoSum)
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
	if len(out.Releases) != 1 || out.Releases[0].Service != "acme-web" || out.Releases[0].Previous == nil || out.Releases[0].Previous.Tag != "v1.0.0" {
		t.Fatalf("acme saw %+v, want only acme-web and v1.0.0 to go back to", out.Releases)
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
