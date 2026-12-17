package platform

import (
	"os"
	"path/filepath"
	"testing"
)

// The fleet ApplicationSet and the AWS overlays sit where universe main holds
// them, deploy/aws/hanzo-cd/applicationset-fleet.yaml and deploy/aws/values. A
// clone laid out that way confirms an org's fence and merges its overlay; read
// from the old infra/ paths, the fence is unreadable and every commit to main
// is refused, and the overlay is silently skipped.
func TestTheFleetSetAndOverlaysAreWhereUniverseHoldsThem(t *testing.T) {
	root := t.TempDir()
	for path, body := range map[string]string{
		"deploy/aws/hanzo-cd/applicationset-fleet.yaml": fleetSetFixture,
		"charts/app/values/acme/web.yaml":               "partOf: shop\nimage:\n  repository: ghcr.io/acme/web\n  tag: v1.0.0\n",
		"deploy/aws/values/acme/web.yaml":               "replicas: 3\n",
	} {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkFence(root, "acme"); err != nil {
		t.Fatalf("checkFence(acme) on universe main's layout: %v", err)
	}
	d, err := readDeclaration(root, "acme", "web")
	if err != nil {
		t.Fatalf("readDeclaration: %v", err)
	}
	if d.Replicas != 3 {
		t.Fatalf("replicas = %d, want 3 from deploy/aws/values/acme/web.yaml", d.Replicas)
	}
}
