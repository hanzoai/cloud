package pubsub

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShouldEmbedStatelessAndExplicitFalse(t *testing.T) {
	t.Run("explicit false wins over PUBSUB_CONFIG and unset URL", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "")
		t.Setenv("PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("CLOUD_PUBSUB_CONFIG", "")
		t.Setenv("PUBSUB_EMBED", "false")
		t.Setenv("CLOUD_PUBSUB_EMBED", "")
		t.Setenv("CLOUD_STATELESS", "")
		if shouldEmbed() {
			t.Fatal("shouldEmbed() = true, want false when PUBSUB_EMBED=false")
		}
	})

	t.Run("stateless disables embed even with PUBSUB_CONFIG", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
		t.Setenv("PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("CLOUD_PUBSUB_CONFIG", "")
		t.Setenv("PUBSUB_EMBED", "")
		t.Setenv("CLOUD_PUBSUB_EMBED", "")
		t.Setenv("CLOUD_STATELESS", "true")
		if shouldEmbed() {
			t.Fatal("shouldEmbed() = true, want false when CLOUD_STATELESS=true")
		}
	})

	t.Run("explicit true still overrides stateless when intentionally requested", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
		t.Setenv("PUBSUB_EMBED", "true")
		t.Setenv("CLOUD_PUBSUB_EMBED", "")
		t.Setenv("CLOUD_STATELESS", "true")
		if !shouldEmbed() {
			t.Fatal("shouldEmbed() = false, want true when PUBSUB_EMBED=true")
		}
	})

	t.Run("CLOUD_PUBSUB_EMBED=true overrides CLOUD_STATELESS=true and honors CLOUD_PUBSUB_CONFIG", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
		t.Setenv("PUBSUB_EMBED", "")
		t.Setenv("PUBSUB_CONFIG", "")
		t.Setenv("CLOUD_PUBSUB_EMBED", "true")
		t.Setenv("CLOUD_PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("CLOUD_STATELESS", "true")
		t.Setenv("CLOUD_ZAP_ONLY", "true")
		t.Setenv("PUBSUB_ZAP_ONLY", "")
		t.Setenv("CLOUD_PUBSUB_ZAP_ONLY", "")
		if !shouldEmbed() {
			t.Fatal("shouldEmbed() = false, want true when CLOUD_STATELESS=true and CLOUD_PUBSUB_EMBED=true")
		}
		if !needsClusterBroker() {
			t.Fatal("needsClusterBroker() = false, want true when CLOUD_PUBSUB_CONFIG is set")
		}
		if pubsubZAPOnly() {
			t.Fatal("pubsubZAPOnly() = true, want false when only CLOUD_ZAP_ONLY=true is set")
		}
	})

	t.Run("CLOUD_PUBSUB_EMBED=false disables embed under CLOUD_STATELESS=true", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "")
		t.Setenv("PUBSUB_EMBED", "")
		t.Setenv("CLOUD_PUBSUB_EMBED", "false")
		t.Setenv("CLOUD_PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("CLOUD_STATELESS", "true")
		if shouldEmbed() {
			t.Fatal("shouldEmbed() = true, want false when CLOUD_STATELESS=true and CLOUD_PUBSUB_EMBED=false")
		}
	})

	t.Run("CLOUD_STATELESS=true with neither embed flag set disables embed", func(t *testing.T) {
		t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
		t.Setenv("PUBSUB_EMBED", "")
		t.Setenv("CLOUD_PUBSUB_EMBED", "")
		t.Setenv("PUBSUB_CONFIG", "")
		t.Setenv("CLOUD_PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("CLOUD_STATELESS", "true")
		if shouldEmbed() {
			t.Fatal("shouldEmbed() = true, want false when CLOUD_STATELESS=true and neither embed flag is set")
		}
	})
}

func TestUseStatelessSkipsReadOnlyDataDir(t *testing.T) {
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	for _, tc := range []struct {
		name      string
		embed     string
		stateless string
		cfg       string
	}{
		{"PUBSUB_EMBED=false with leftover config", "false", "", "/etc/pubsub/server.conf"},
		{"CLOUD_STATELESS=true", "", "true", "/etc/pubsub/server.conf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv = nil
			t.Setenv("PUBSUB_URL", "tls://pubsub.hanzo.svc:4222")
			t.Setenv("PUBSUB_EMBED", tc.embed)
			t.Setenv("CLOUD_PUBSUB_EMBED", "")
			t.Setenv("CLOUD_STATELESS", tc.stateless)
			t.Setenv("PUBSUB_CONFIG", tc.cfg)
			t.Setenv("CLOUD_PUBSUB_CONFIG", "")
			t.Setenv("PUBSUB_STORE_DIR", filepath.Join(roDir, "pubsub"))
			t.Setenv("CLOUD_PUBSUB_STORE_DIR", "")
			t.Setenv("CLOUD_DATA_DIR", roDir)

			if err := Use(testApp(), testDeps()); err != nil {
				t.Fatalf("Use() failed on read-only dir: %v", err)
			}
			if srv != nil {
				t.Fatal("Use() started an embedded broker when embedding is disabled")
			}
		})
	}
}
