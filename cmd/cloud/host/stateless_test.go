package host

import (
	"testing"

	"hanzo.ai/cloud/manifest"
)

func TestHasChildPlugins(t *testing.T) {
	apps := []manifest.App{
		{Name: "ai"},
		{Name: "zen", Coresident: true},
		{Name: "o11y"},
	}
	if hasChildPlugins(apps, map[string]bool{"ai": true, "o11y": true}) {
		t.Fatal("expected false when all non-coresident apps are embedded")
	}
	if !hasChildPlugins(apps, map[string]bool{"ai": true}) {
		t.Fatal("expected true when o11y is not embedded")
	}
}

func TestGzipFetchStagingDirStatelessSkipsDataDir(t *testing.T) {
	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("CLOUD_PLUGIN_CACHE_DIR", "")
	t.Setenv("CLOUD_DATA_DIR", "/var/lib/cloud")
	t.Setenv("ZIP_RUNTIME_DIR", "/run/hanzo")

	tr := &gzipFetchTransport{}
	if got := tr.stagingDir(); got != "/run/hanzo" {
		t.Fatalf("stagingDir() under CLOUD_STATELESS=true = %q, want /run/hanzo", got)
	}
}
