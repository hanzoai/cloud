package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/locus"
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

// TestStatelessSQLBootGuard proves both deployment postures cleanly:
//  1. Production stateless mode (CLOUD_STATELESS=true + CLOUD_SQL_DSN + SQL_ADMIN_DSN)
//     validates with empty DataDir and never touches a read-only filesystem or
//     demands a local PVC when opening audit/edge stores.
//  2. Out-of-box OSS mode (unset CLOUD_STATELESS, unset CLOUD_SQL_DSN, unset
//     SQL_ADMIN_DSN) validates and opens the encrypted SQLite audit trail under
//     CLOUD_DATA_DIR cleanly.
func TestStatelessSQLBootGuard(t *testing.T) {
	t.Run("stateless SQL requires zero local PVC", func(t *testing.T) {
		roDir := t.TempDir()
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatalf("chmod 0500: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
		t.Cleanup(closeEdgePolicies)

		t.Setenv("CLOUD_STATELESS", "true")
		t.Setenv("CLOUD_AUDIT_DISABLED", "")
		t.Setenv("CLOUD_SQL_DSN", "postgres://cloud:pw@127.0.0.1:1/cloud?sslmode=disable")
		t.Setenv(locus.AdminEnv, "postgres://admin:pw@127.0.0.1:1/postgres?sslmode=disable")

		cfg := &cloud.Config{Brand: "hanzo", Domain: "api.hanzo.ai", DataDir: ""}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Config.Validate() in stateless SQL mode failed: %v", err)
		}

		// Recorder must route to hanzo-sql (failing only on the unreachable
		// test port or missing driver, never with "empty DataDir" and never
		// creating local directories).
		roCfg := &cloud.Config{Brand: "hanzo", Domain: "api.hanzo.ai", DataDir: filepath.Join(roDir, "no-pvc")}
		_, err := Recorder(roCfg, nil, "audit", true)
		if err == nil {
			t.Fatal("expected dial/driver error against closed port 127.0.0.1:1")
		}
		if strings.Contains(err.Error(), "empty DataDir") || strings.Contains(err.Error(), "data dir") {
			t.Fatalf("Recorder demanded local PVC despite hanzo-sql DSN: %v", err)
		}
		if _, statErr := os.Stat(roCfg.DataDir); !os.IsNotExist(statErr) {
			t.Fatalf("Recorder touched read-only path %q in stateless SQL mode (statErr=%v)", roCfg.DataDir, statErr)
		}

		// Non-stateless with hanzo-sql DSN and empty DataDir also must not refuse with empty DataDir.
		t.Setenv("CLOUD_STATELESS", "")
		_, err = Recorder(cfg, nil, "audit", true)
		if err == nil {
			t.Fatal("expected dial/driver error against closed port 127.0.0.1:1")
		}
		if strings.Contains(err.Error(), "empty DataDir") {
			t.Fatalf("Recorder refused empty DataDir even though hanzo-sql DSN is set: %v", err)
		}
	})

	t.Run("OSS mode boots cleanly with encrypted SQLite under DataDir", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("CLOUD_STATELESS", "")
		t.Setenv("CLOUD_AUDIT_DISABLED", "")
		t.Setenv("CLOUD_SQL_DSN", "")
		t.Setenv(locus.AdminEnv, "")
		t.Setenv("CLOUD_DATA_DIR", dir)

		cfg := &cloud.Config{Brand: "hanzo", Domain: "api.hanzo.ai", DataDir: dir}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("OSS Config.Validate() failed: %v", err)
		}
		rec, err := Recorder(cfg, nil, "audit", true)
		if err != nil {
			t.Fatalf("OSS Recorder() failed: %v", err)
		}
		t.Cleanup(func() { _ = rec.Close() })

		if _, err := rec.Append(context.Background(), audit.Record{
			Actor:   audit.Actor{Org: "hanzo", Sub: "oss-user"},
			Action:  "POST /v1/oss/check",
			Outcome: audit.Outcome{Result: "success", Status: 200},
		}); err != nil {
			t.Fatalf("OSS audit Append failed: %v", err)
		}
		if count, _ := rec.Head(); count != 1 {
			t.Fatalf("OSS audit count = %d, want 1", count)
		}
	})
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
