// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"bytes"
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
	iamserver "github.com/hanzoai/iam/server"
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

	// Verify /v1/iam/auth/methods reports code:true & password:true in local dev.
	// (EnableCodeSignin=true + local dev OTP console logger bound when notify is absent.)
	t.Cleanup(func() { iamserver.BindSender(nil) })
	app2 := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown before methods check: %v", err)
	}
	if err := Use(app2, cloud.Deps{}); err != nil {
		t.Fatalf("Use for methods check: %v", err)
	}
	mResp, err := app2.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/auth/methods?clientId=hanzo-app&responseType=code", nil),
		zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/auth/methods: %v", err)
	}
	mRaw, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/iam/auth/methods = %d (%s), want 200", mResp.StatusCode, string(mRaw))
	}
	var mEnv struct {
		Status string `json:"status"`
		Data   struct {
			Code     bool `json:"code"`
			Password bool `json:"password"`
		} `json:"data"`
	}
	if err := json.Unmarshal(mRaw, &mEnv); err != nil {
		t.Fatalf("decode methods: %v (%s)", err, string(mRaw))
	}
	if !mEnv.Data.Code || !mEnv.Data.Password {
		t.Fatalf("local dev auth/methods = %+v, want code:true and password:true", mEnv.Data)
	}

	// Verify canonical first-party @hanzo/event publishable key is seeded in local dev IAM.
	pkRow, err := iamstore.PublishableKeyByAccessKey(ctx, DB(), devPublishableKeys[0].key, time.Now())
	if err != nil || pkRow == nil || pkRow.Owner != "hanzo" {
		t.Fatalf("PublishableKeyByAccessKey(hanzo dev key) = (%+v, %v), want owner=hanzo", pkRow, err)
	}

	// Verify loopback redirect URIs accept arbitrary ports on 127.0.0.1, ::1, and localhost.
	devApp, err := iamstore.GetApplicationByName(ctx, DB(), "admin", devAppName)
	if err != nil || devApp == nil {
		t.Fatalf("GetApplicationByName(%s): %v", devAppName, err)
	}
	for _, uri := range []string{
		"http://127.0.0.1:4180/auth/callback",
		"http://[::1]:4180/auth/callback",
		"http://localhost:4180/auth/callback",
		"http://localhost:3000/callback",
	} {
		if !devApp.IsRedirectUriValid(uri) {
			t.Errorf("dev hanzo-app IsRedirectUriValid(%q) = false, want true", uri)
		}
	}
}

func TestDevLogSenderPrintsOTP(t *testing.T) {
	var otpBuf bytes.Buffer
	ds := devLogSender{log: luxlog.New("test").Output(&otpBuf)}
	if err := ds.Send(context.Background(), iamserver.Message{
		Channel: "email", Org: "hanzo", To: "dev@hanzo.ai", Subject: "Code", Body: "123456",
	}); err != nil {
		t.Fatalf("devLogSender.Send: %v", err)
	}
	if !bytes.Contains(otpBuf.Bytes(), []byte("123456")) {
		t.Fatalf("devLogSender did not log OTP code: %s", otpBuf.String())
	}
}

