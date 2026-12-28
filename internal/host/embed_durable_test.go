// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
)

func TestEmbeddedDurableAppSelection(t *testing.T) {
	if got, ok := embeddedDurableApp(map[string]bool{"ai": true, "workflow": true, "git": true}); !ok || got != "workflow" {
		t.Fatalf("embeddedDurableApp with workflow = (%q, %v), want (%q, true)", got, ok, "workflow")
	}
	if got, ok := embeddedDurableApp(map[string]bool{"sandbox": true, "commerce": true}); !ok || got != "sandbox" {
		t.Fatalf("embeddedDurableApp without workflow = (%q, %v), want (%q, true)", got, ok, "sandbox")
	}
	if got, ok := embeddedDurableApp(map[string]bool{"commerce": true, "dns": true}); ok || got != "" {
		t.Fatalf("embeddedDurableApp unrelated = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestMountEmbeddedStartsAndStopsDurableEngineForWorkflow(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_SQL_DSN", "")
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	t.Setenv("CLOUD_MASTER_KEY", key)

	workflowPlugin := cloud.Plugin{
		Name: "workflow",
		Use: func(_ cloud.Router, _ cloud.Deps) error {
			return nil
		},
	}

	h, err := MountEmbedded([]cloud.Plugin{workflowPlugin}, EmbeddedOptions{})
	if err != nil {
		t.Fatalf("MountEmbedded(workflow): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
	})

	deadline := time.Now().Add(5 * time.Second)
	for cloud.EmbeddedTasks() == nil {
		if time.Now().After(deadline) {
			t.Fatal("cloud.EmbeddedTasks() remained nil after MountEmbedded(workflow)")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Shutdown(ctx); err != nil {
		t.Fatalf("handle.Shutdown: %v", err)
	}
	if cloud.EmbeddedTasks() != nil {
		t.Fatal("cloud.EmbeddedTasks() remained non-nil after handle.Shutdown")
	}
}
