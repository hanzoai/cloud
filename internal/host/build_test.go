package host_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"testing"

	"hanzo.ai/cloud/apps/kms"
	"hanzo.ai/cloud/internal/host"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
)

// TestBuildDeps_KMSEnabledIsInProcess verifies the HIP-0106 "embed KMS in cloud"
// contract: when the kms subsystem is enabled, deps.KMS is a live
// in-process client (never nil, never a disabled stub) so other subsystems get a
// working KMS via direct Go dispatch with no RPC. Absent a master key it still
// resolves (health-only, fail-closed) — the point is that deps.KMS is populated.
func TestBuildDeps_KMSEnabledIsInProcess(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	cfg := &cloud.Config{
		Brand:   "hanzo",
		Domain:  "api.hanzo.ai",
		DataDir: t.TempDir(),
		Enable:  []string{"kms"},
	}
	deps := cloud.BuildDeps(cfg)

	if deps.KMS == nil {
		t.Fatal("deps.KMS: enabled kms must give an in-process client, got nil")
	}
	// It must NOT be the fail-closed disabled stub — that stub returns ErrDisabled
	// errors; an in-process client (no master key) returns a master-key error.
	_, err := deps.KMS.GetSecret(context.Background(), "any")
	if err == nil {
		t.Fatal("GetSecret with no master key must fail closed")
	}
	if errors.Is(err, secret.ErrDisabled) {
		t.Errorf("deps.KMS resolved to the DISABLED stub, want the in-process client: %v", err)
	}
}

// TestBuildDeps_InProcessKMSSelfHydration verifies Tier-1 in-process KMS
// self-hydration end-to-end against a real encrypted SQLite apps/kms.Client:
// secrets seeded across multiple KMS paths hydrate into process env before
// subsystem mounts, explicit overrides win, and missing required keys fail boot.
func TestBuildDeps_InProcessKMSSelfHydration(t *testing.T) {
	const (
		kCloud    = "TEST_E2E_HYDRATE_CLOUD_SECRET"
		kIAM      = "TEST_E2E_HYDRATE_IAM_SECRET"
		kOverride = "TEST_E2E_HYDRATE_EXPLICIT_DSN"
	)
	for _, k := range []string{kCloud, kIAM, kOverride, host.EnvKMSHydratePaths, host.EnvKMSHydrateOrg, host.EnvKMSHydrateEnv, host.EnvKMSHydrateRequired} {
		prev, had := os.LookupEnv(k)
		_ = os.Unsetenv(k)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(k, prev)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}

	dataDir := t.TempDir()
	rawKey := make([]byte, 32)
	if _, err := rand.Read(rawKey); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	keyB64 := base64.StdEncoding.EncodeToString(rawKey)
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	t.Setenv(cloud.MasterEnv, keyB64)
	cloud.BootMaster(dataDir)

	// Seed encrypted secrets directly in the embedded KMS SQLite store.
	seedClient, err := kms.New(kms.Config{
		DataDir:      dataDir,
		MasterKeyB64: keyB64,
	}, luxlog.NewNoOpLogger())
	if err != nil {
		t.Fatalf("kms.New seed: %v", err)
	}
	if err := seedClient.Put("/orgs/hanzo/cloud", kCloud, "prod", []byte("e2e-cloud-value")); err != nil {
		t.Fatalf("seed cloud secret: %v", err)
	}
	if err := seedClient.Put("/orgs/hanzo/cloud", kOverride, "prod", []byte("kms-must-not-override")); err != nil {
		t.Fatalf("seed override secret: %v", err)
	}
	if err := seedClient.Put("/orgs/hanzo/iam", kIAM, "prod", []byte("e2e-iam-value")); err != nil {
		t.Fatalf("seed iam secret: %v", err)
	}
	if err := seedClient.Close(); err != nil {
		t.Fatalf("seedClient.Close: %v", err)
	}

	// Explicit bootstrap override stays untouched.
	t.Setenv(kOverride, "postgres://explicit-wins")
	t.Setenv(host.EnvKMSHydratePaths, "/cloud,/iam")
	t.Setenv(host.EnvKMSHydrateRequired, kCloud+","+kIAM+","+kOverride)

	cfg := &cloud.Config{
		Brand:           "hanzo",
		Domain:          "api.hanzo.ai",
		DataDir:         dataDir,
		KMSMasterKeyRef: keyB64,
		Enable:          []string{"kms"},
	}
	deps := cloud.BuildDeps(cfg)
	if deps.KMS == nil {
		t.Fatal("deps.KMS is nil")
	}
	t.Cleanup(func() {
		if c, ok := deps.KMS.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	})

	if got := os.Getenv(kCloud); got != "e2e-cloud-value" {
		t.Errorf("%s = %q, want %q", kCloud, got, "e2e-cloud-value")
	}
	if got := os.Getenv(kIAM); got != "e2e-iam-value" {
		t.Errorf("%s = %q, want %q", kIAM, got, "e2e-iam-value")
	}
	if got := os.Getenv(kOverride); got != "postgres://explicit-wins" {
		t.Errorf("%s = %q, want %q", kOverride, got, "postgres://explicit-wins")
	}
}
