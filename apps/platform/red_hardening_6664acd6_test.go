package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestImageLaneCrossOrgDowngradeAndPodHardening verifies Patch 2:
// - An estate image build pointing at an unowned / third-party repo URL is
//   downgraded to the customer lane and never attaches estate credentials or
//   artifact-s3 admin credentials.
// - buildJobSpec enforces vm runtimeClassName, enableServiceLinks=false,
//   RuntimeDefault seccomp & AppArmor profiles, zero legacy beta AppArmor
//   annotations, allowPrivilegeEscalation=false, and capabilities.drop=[ALL].
func TestImageLaneCrossOrgDowngradeAndPodHardening(t *testing.T) {
	t.Setenv("SANDBOX_APPARMOR_PROFILE", "")
	holdAudience(t, "https://factory.hanzo.ai")
	k := fakeK8s()

	// Third-party and cross-org repos must be downgraded from estate -> customer.
	for i, repo := range []string{
		"https://github.com/evil-third-party/exploit",
		"https://github.com/luxfi/node",
	} {
		gotLane, _ := ownLane(context.Background(), estate, "hanzo", repo, "main")
		if gotLane != customer {
			t.Fatalf("ownLane(estate, hanzo, %s) = %v, want customer", repo, gotLane)
		}
		name, err := k.launchDirectBuild(context.Background(), estate, "hanzo", "",
			repo, "main", "ghcr.io/hanzoai/test:v1", "Dockerfile", "", "", fmt.Sprintf("bld_xorg_%d", i), nil, nil)
		if err != nil {
			t.Fatalf("launchDirectBuild(%s): %v", repo, err)
		}
		j := job(t, k, name)
		raw, _ := json.Marshal(j.Object)
		for _, forbidden := range []string{"factory-identity", "factory-assertion", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", artifactS3Secret} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("unowned repo %s leaked estate credential %s", repo, forbidden)
			}
		}
	}

	// buildJobSpec pod & container hardening assertions (both estate and customer).
	for _, l := range []lane{estate, customer} {
		j := k.buildJobSpec(l, "pf-hard", "bld_hard", "hanzo", "app", "push-hanzoai",
			"ghcr.io/hanzoai/app:v1", []any{runnerBinPath, "oci-push"}, defaultArch, nil)
		pod := podSpec(j.Object)
		if got := pod["runtimeClassName"]; got != "vm" {
			t.Fatalf("lane=%v runtimeClassName = %v, want vm", l, got)
		}
		if got, found, _ := unstructured.NestedBool(pod, "enableServiceLinks"); !found || got {
			t.Fatalf("lane=%v enableServiceLinks = %v (found=%v), want false", l, got, found)
		}
		if got, _, _ := unstructured.NestedString(pod, "securityContext", "seccompProfile", "type"); got != "RuntimeDefault" {
			t.Fatalf("lane=%v pod seccompProfile = %q, want RuntimeDefault", l, got)
		}
		if got, _, _ := unstructured.NestedString(pod, "securityContext", "appArmorProfile", "type"); got != "RuntimeDefault" {
			t.Fatalf("lane=%v pod appArmorProfile = %q, want RuntimeDefault", l, got)
		}
		raw, _ := json.Marshal(j.Object)
		if strings.Contains(string(raw), "container.apparmor.security.beta.kubernetes.io") {
			t.Fatalf("lane=%v carries retired beta AppArmor annotation", l)
		}
		inits, mains := containersOf(j)
		for _, c := range slices.Concat(inits, mains) {
			if ape, found, _ := unstructured.NestedBool(c, "securityContext", "allowPrivilegeEscalation"); !found || ape {
				t.Fatalf("lane=%v container %v allowPrivilegeEscalation = %v (found=%v), want false", l, c["name"], ape, found)
			}
			if drop, _, _ := unstructured.NestedStringSlice(c, "securityContext", "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
				t.Fatalf("lane=%v container %v capabilities.drop = %v, want [ALL]", l, c["name"], drop)
			}
		}
	}
}

// TestRunnerJobHardeningAndFactoryIdentityAudience verifies Patch 3:
// - Default runner namespace in cluster mode is "hanzo-ci" (never "hanzo").
// - Runner Job uses runtimeClassName="vm", enableServiceLinks=false, and full
//   hardened pod+container securityContext.
// - Factory identity projected service account token audience aligns with
//   https://hanzo.ai for the default Hanzo brand.
func TestRunnerJobHardeningAndFactoryIdentityAudience(t *testing.T) {
	t.Setenv("SANDBOX_APPARMOR_PROFILE", "")
	t.Setenv("CLOUD_IAM_ISSUER", "")
	t.Setenv("CLOUD_BRAND", "hanzo")

	// Default runner namespace in cluster mode must be hanzo-ci (never hanzo).
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	if got := defaultPlatformSettings().RunnerNamespace; got != "hanzo-ci" {
		t.Fatalf("default cluster RunnerNamespace = %q, want hanzo-ci", got)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")

	// Projected token audience in factory_identity.go aligns with https://hanzo.ai.
	holdAudience(t, "https://factory.hanzo.ai")
	podMap := map[string]any{"volumes": []any{}}
	addFactoryIdentity(podMap, "hanzo")
	foundAud := false
	for _, v := range podMap["volumes"].([]any) {
		vm := v.(map[string]any)
		if vm["name"] != "factory-assertion" {
			continue
		}
		sources, _, _ := unstructured.NestedSlice(vm, "projected", "sources")
		for _, s := range sources {
			aud, _, _ := unstructured.NestedString(s.(map[string]any), "serviceAccountToken", "audience")
			if aud == "https://hanzo.ai" {
				foundAud = true
			}
		}
	}
	if !foundAud {
		t.Fatalf("factory-assertion projected token audience did not match https://hanzo.ai: %v", podMap["volumes"])
	}

	// Runner Job emitted by launchLocal has vm runtime, enableServiceLinks=false,
	// and hardened pod+container securityContext.
	s := jobService(t)
	seedPlatformSettings(t, s.State.store, PlatformSettings{RunnerNamespace: "hanzo-ci"})
	name, err := launch(s, context.Background(), cloud.JobEvent{
		Org:      "hanzo",
		Provider: "factory",
		Repo:     "hanzoai/cloud",
		ID:       4242,
		Labels:   []string{"linux-amd64"},
	})
	if err != nil {
		t.Fatalf("launch runner: %v", err)
	}
	j, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo-ci").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get runner job: %v", err)
	}
	pod := podSpec(j.Object)
	if got := pod["runtimeClassName"]; got != "vm" {
		t.Fatalf("runner runtimeClassName = %v, want vm", got)
	}
	if got, found, _ := unstructured.NestedBool(pod, "enableServiceLinks"); !found || got {
		t.Fatalf("runner enableServiceLinks = %v (found=%v), want false", got, found)
	}
	assertHardenedPod(t, "runner-job", j, "vm", "")
}
