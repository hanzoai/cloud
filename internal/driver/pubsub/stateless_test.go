package pubsub

import "testing"

func TestUseInProcessStatelessAndExplicitFalse(t *testing.T) {
	t.Run("explicit PUBSUB_EMBED=false disables in-process even with config", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
		t.Setenv("PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("PUBSUB_EMBED", "false")
		t.Setenv("CLOUD_STATELESS", "")
		if useInProcess() {
			t.Fatal("useInProcess() = true, want false")
		}
	})

	t.Run("CLOUD_STATELESS=true disables in-process even with config", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
		t.Setenv("PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("PUBSUB_EMBED", "")
		t.Setenv("CLOUD_STATELESS", "true")
		if useInProcess() {
			t.Fatal("useInProcess() = true, want false")
		}
	})

	t.Run("explicit PUBSUB_EMBED=true enables in-process unless disabled", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
		t.Setenv("PUBSUB_EMBED", "true")
		t.Setenv("PUBSUB_INPROCESS", "")
		t.Setenv("CLOUD_STATELESS", "true")
		if !useInProcess() {
			t.Fatal("useInProcess() = false, want true")
		}
	})
}
