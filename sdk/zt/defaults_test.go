package zt

import "testing"

func TestInClusterModeAndServiceDefaults(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("ZT_CONTROLLER_URL", "")
	t.Setenv("EGRESS_URL", "")
	t.Setenv("EGRESS_URL", "")

	if InClusterMode() {
		t.Fatal("InClusterMode must be false when cluster/ZT env vars are unset")
	}
	for _, svc := range []string{"s3", "mpc", "egress"} {
		if got := ResolveServiceEndpoint("", svc); got != "" {
			t.Fatalf("outside cluster mode ResolveServiceEndpoint(%q)=%q, want empty", svc, got)
		}
	}
	if got := DefaultEgressURL(); got != "" {
		t.Fatalf("outside cluster mode DefaultEgressURL=%q, want empty", got)
	}

	// Kubernetes cluster mode activates canonical zap://<svc>.zt defaults.
	t.Setenv("KUBERNETES_SERVICE_HOST", "kubernetes.default.svc")
	if !InClusterMode() {
		t.Fatal("InClusterMode must be true when KUBERNETES_SERVICE_HOST is set")
	}
	if DefaultZAPPort != "9999" {
		t.Fatalf("DefaultZAPPort = %q, want 9999", DefaultZAPPort)
	}
	if DefaultCloudEndpoint != "zap://cloud.zt" || DefaultS3Endpoint != "zap://s3.zt" ||
		DefaultMPCEndpoint != "zap://mpc.zt" || DefaultMPCAPIEndpoint != "zap://mpc-api.zt" ||
		DefaultEgressEndpoint != "zap://egress.zt" || DefaultPubSubEndpoint != "zap://pubsub.zt" {
		t.Fatalf("canonical defaults must be port-free zap://<svc>.zt: cloud=%q s3=%q mpc=%q mpc-api=%q egress=%q pubsub=%q",
			DefaultCloudEndpoint, DefaultS3Endpoint, DefaultMPCEndpoint, DefaultMPCAPIEndpoint, DefaultEgressEndpoint, DefaultPubSubEndpoint)
	}
	if got := ResolveServiceEndpoint("", "s3"); got != DefaultS3Endpoint {
		t.Fatalf("s3 default=%q, want %q", got, DefaultS3Endpoint)
	}
	if got := ResolveServiceEndpoint("", "s3.zt"); got != DefaultS3Endpoint {
		t.Fatalf("s3.zt default=%q, want %q", got, DefaultS3Endpoint)
	}
	if got := ResolveServiceEndpoint("", "mpc"); got != DefaultMPCEndpoint {
		t.Fatalf("mpc default=%q, want %q", got, DefaultMPCEndpoint)
	}
	if got := ResolveServiceEndpoint("", "egress"); got != DefaultEgressEndpoint {
		t.Fatalf("egress default=%q, want %q", got, DefaultEgressEndpoint)
	}
	if got := DefaultEgressURL(); got != DefaultEgressEndpoint {
		t.Fatalf("DefaultEgressURL in cluster=%q, want %q", got, DefaultEgressEndpoint)
	}

	// Explicit override always wins.
	if got := ResolveServiceEndpoint("zap://custom.internal:9653", "egress"); got != "zap://custom.internal:9653" {
		t.Fatalf("explicit override lost: got %q", got)
	}
	t.Setenv("EGRESS_URL", "zap://egress-override:9653")
	if got := DefaultEgressURL(); got != "zap://egress-override:9653" {
		t.Fatalf("EGRESS_URL override lost: got %q", got)
	}

	// ZT_CONTROLLER_URL alone also enables ZT defaults.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("ZT_CONTROLLER_URL", "https://zt-api.hanzo.ai")
	t.Setenv("EGRESS_URL", "")
	if !InClusterMode() {
		t.Fatal("InClusterMode must be true when ZT_CONTROLLER_URL is set")
	}
	if got := DefaultEgressURL(); got != DefaultEgressEndpoint {
		t.Fatalf("DefaultEgressURL with ZT_CONTROLLER_URL=%q, want %q", got, DefaultEgressEndpoint)
	}
}
