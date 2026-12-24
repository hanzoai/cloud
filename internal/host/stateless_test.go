package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	cloud "hanzo.ai/cloud/sdk"
)

func TestRecorderStatelessSkipsReadOnlyDataDir(t *testing.T) {
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("CLOUD_AUDIT_DISABLED", "")
	t.Setenv("CLOUD_SQL_DSN", "")

	cfg := &cloud.Config{DataDir: filepath.Join(roDir, "audit-sub")}
	_, err := Recorder(cfg, nil, "admin", true)
	if err == nil {
		t.Fatal("Recorder must fail closed when CLOUD_STATELESS=true without CLOUD_SQL_DSN")
	}
	if !strings.Contains(err.Error(), "CLOUD_SQL_DSN") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, statErr := os.Stat(cfg.DataDir); !os.IsNotExist(statErr) {
		t.Fatalf("Recorder touched read-only data dir in stateless mode: statErr=%v", statErr)
	}
}

func TestEdgePolicyStatelessSkipsReadOnlyDataDir(t *testing.T) {
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
	t.Cleanup(closeEdgePolicies)

	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("CLOUD_SQL_DSN", "")

	cfg := &cloud.Config{DataDir: filepath.Join(roDir, "edge")}
	st := EdgePolicy(cfg)
	if st == nil {
		t.Fatal("EdgePolicy returned nil in stateless mode")
	}
	if _, statErr := os.Stat(cfg.DataDir); !os.IsNotExist(statErr) {
		t.Fatalf("EdgePolicy created %q under CLOUD_STATELESS=true (statErr=%v)", cfg.DataDir, statErr)
	}
}
