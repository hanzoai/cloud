// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzoai/cloud/sdk"
	cloudiam "github.com/hanzoai/cloud/sdk/iam"
	iamstore "github.com/hanzoai/iam/pkg/store"
	luxlog "github.com/luxfi/log"
	"github.com/zap-proto/zip"
)

func TestDevBootstrapRefusedWithoutOptIn(t *testing.T) {
	t.Setenv(DevBootstrapEnv, "")
	if devBootstrapAllowed() {
		t.Fatal("dev bootstrap must be disabled unless IAM_DEV_BOOTSTRAP=1")
	}
	if _, _, err := openStore(t.TempDir()); err == nil {
		t.Fatal("openStore must refuse an absent store when IAM_DEV_BOOTSTRAP is unset")
	}
	if id, sec := cloudiam.DevMintCreds(); id != "" || sec != "" {
		t.Fatalf("DevMintCreds must be empty without opt-in, got id=%q", id)
	}
}

func TestDevBootstrapRefusedOnMainnet(t *testing.T) {
	t.Setenv(DevBootstrapEnv, "1")
	t.Setenv("CLOUD_ENV", "mainnet")
	if devBootstrapAllowed() {
		t.Fatal("dev bootstrap must be refused on CLOUD_ENV=mainnet even when IAM_DEV_BOOTSTRAP=1")
	}
	if _, _, err := openStore(t.TempDir()); err == nil {
		t.Fatal("openStore must refuse an absent store on CLOUD_ENV=mainnet")
	}
	if id, sec := cloudiam.DevMintCreds(); id != "" || sec != "" {
		t.Fatalf("DevMintCreds must be empty on mainnet, got id=%q", id)
	}
}

func TestDevBootstrapStandsUpWorkingEncryptedIAM(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DevBootstrapEnv, "1")
	t.Setenv("CLOUD_ENV", "local")
	t.Setenv("CLOUD_DATA_DIR", dir)
	t.Setenv("IAM_DEV_HOST_RELATIVE", "")
	t.Setenv("IAM_ISSUER", "")
	t.Setenv("IAM_ISSUER_MAP", "")
	t.Setenv("IAM_SIGNING_KEYS", "")
	t.Setenv("IAM_MINT_CLIENT_SECRET", "")
	t.Setenv("initDataFile", filepath.Join(dir, "absent.json"))
	t.Cleanup(func() { _ = Shutdown() })

	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use with IAM_DEV_BOOTSTRAP=1: %v", err)
	}
	if DB() == nil {
		t.Fatal("DB() must be non-nil after dev bootstrap mount (fixes admin iam_directory 500)")
	}
	keyPath := filepath.Join(devKeysDir(dir), devCertName)
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("expected generated dev signing key: %v", err)
	}

	// Verify admin/cert-local carries a real, parseable self-signed X.509 PEM
	// certificate matching the private key on disk (fixes JWKS / GET /v1/models 503).
	ctx := context.Background()
	certRow, err := iamstore.GetCert(ctx, DB(), "admin", devCertName)
	if err != nil || certRow == nil {
		t.Fatalf("GetCert(admin/%s): row=%v err=%v", devCertName, certRow, err)
	}
	if certRow.Certificate == "" {
		t.Fatal("admin/cert-local Certificate PEM must be non-empty")
	}
	block, _ := pem.Decode([]byte(certRow.Certificate))
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("admin/cert-local Certificate is not a valid CERTIFICATE PEM block")
	}
	parsedCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("x509.ParseCertificate(admin/cert-local): %v", err)
	}
	pub, ok := parsedCert.PublicKey.(*rsa.PublicKey)
	if !ok {
		t.Fatalf("cert public key type = %T, want *rsa.PublicKey", parsedCert.PublicKey)
	}
	privKey, err := ensureDevRSAKey(keyPath)
	if err != nil {
		t.Fatalf("load dev rsa key: %v", err)
	}
	if pub.N.Cmp(privKey.PublicKey.N) != 0 || pub.E != privKey.PublicKey.E {
		t.Fatal("admin/cert-local X.509 certificate public key does not match private key on disk")
	}

	// Verify JWKS endpoint publishes kid=cert-local cleanly (200, non-empty keys).
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/.well-known/jwks", nil), zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/.well-known/jwks: %v", err)
	}
	jwksBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/iam/.well-known/jwks = %d (%s), want 200", resp.StatusCode, string(jwksBody))
	}
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(jwksBody, &jwks); err != nil {
		t.Fatalf("decode jwks: %v (%s)", err, string(jwksBody))
	}
	foundKid := false
	for _, k := range jwks.Keys {
		if k.Kid == devCertName {
			foundKid = true
		}
	}
	if !foundKid {
		t.Fatalf("JWKS missing kid %q: %s", devCertName, string(jwksBody))
	}

	// Verify default local dev org and apps are seeded idempotently.
	if org, err := iamstore.GetOrganizationByName(ctx, DB(), devDefaultOrg); err != nil || org == nil {
		t.Fatalf("expected seeded org %q: org=%v err=%v", devDefaultOrg, org, err)
	}
	if appRow, err := iamstore.GetApplicationByName(ctx, DB(), "admin", devAppName); err != nil || appRow == nil {
		t.Fatalf("expected seeded app %q: app=%v err=%v", devAppName, appRow, err)
	}
	consoleRow, err := iamstore.GetApplicationByName(ctx, DB(), "admin", devConsoleName)
	if err != nil || consoleRow == nil {
		t.Fatalf("expected seeded app %q: app=%v err=%v", devConsoleName, consoleRow, err)
	}
	devID, devSecret := cloudiam.DevMintCreds()
	if devID != devConsoleName || devSecret == "" {
		t.Fatalf("DevMintCreds() = (%q, empty=%v), want (%q, non-empty)", devID, devSecret == "", devConsoleName)
	}
	if consoleRow.ClientSecret != devSecret {
		t.Fatal("hanzo-console ClientSecret does not match bootstrapped dev secret file")
	}

	// Simulate an upgraded older dev volume whose cert.Certificate was blank,
	// then restart and verify repairDevStore restores a valid PEM idempotently.
	certRow.Certificate = ""
	if err := certRow.UpdateCtx(ctx); err != nil {
		t.Fatalf("clear cert PEM to simulate older volume: %v", err)
	}
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	t.Setenv("IAM_SIGNING_KEYS", "")
	if err := Use(zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true}), cloud.Deps{}); err != nil {
		t.Fatalf("second Use after restart: %v", err)
	}
	if DB() == nil {
		t.Fatal("DB() must stay open across restarts when IAM_DEV_BOOTSTRAP=1")
	}
	repaired, err := iamstore.GetCert(ctx, DB(), "admin", devCertName)
	if err != nil || repaired == nil || repaired.Certificate == "" {
		t.Fatalf("expected repairDevStore to restore cert.Certificate on restart: cert=%v err=%v", repaired, err)
	}
}
