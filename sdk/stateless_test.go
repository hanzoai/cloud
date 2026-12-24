package cloud

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestConfigValidateAllowsEmptyDataDirInStatelessMode(t *testing.T) {
	t.Setenv("CLOUD_STATELESS", "true")
	cfg := &Config{
		Brand:   "hanzo",
		Domain:  "api.hanzo.ai",
		DataDir: "",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Config.Validate() with empty DataDir in CLOUD_STATELESS=true failed: %v", err)
	}

	t.Setenv("CLOUD_STATELESS", "")
	if err := cfg.Validate(); err == nil {
		t.Fatal("Config.Validate() with empty DataDir when non-stateless should fail")
	}
}

func TestInstallDurableIngestStatelessSkipsReadOnlyDataDir(t *testing.T) {
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("CLOUD_DATA_DIR", roDir)
	t.Setenv("CLOUD_SQL_DSN", "")

	InstallDurableIngest(context.Background(), Deps{}, "workflow")

	if _, err := os.Stat(filepath.Join(roDir, "tasks")); !os.IsNotExist(err) {
		t.Fatalf("InstallDurableIngest touched read-only data dir in stateless mode: statErr=%v", err)
	}
}

func TestDurableSocketAddrFallsBackToLoopbackWhenReadOnly(t *testing.T) {
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("ZIP_RUNTIME_DIR", filepath.Join(roDir, "run"))

	addr := durableSocketAddr("workflow")
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("expected TCP loopback fallback when ZIP_RUNTIME_DIR is read-only, got %q (%v)", addr, err)
	}
	if host != "127.0.0.1" || port == "" || port == "0" {
		t.Fatalf("unexpected loopback fallback addr %q", addr)
	}
}
