package registry

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/oci/oci"
	"hanzo.ai/pkg/pkg"
)

func newTestOCIPlugin(t *testing.T) (*oci.Handler, *mldsa.PrivateKey) {
	t.Helper()
	priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 key: %v", err)
	}
	verifier := oci.NewIAMVerifier(oci.IAMVerifierConfig{
		Service: oci.DefaultAuthService,
		Issuers: []string{oci.DefaultIAMIssuer, oci.DefaultRegistryIssuer},
	})
	if err := verifier.AddMLDSA65Key("test-pq-1", priv.PublicKey()); err != nil {
		t.Fatalf("add ML-DSA-65 key: %v", err)
	}
	h, err := oci.NewHandler(oci.Config{
		Store:         oci.NewMemoryStore(),
		Verifier:      verifier,
		Realm:         oci.DefaultAuthRealm,
		Service:       oci.DefaultAuthService,
		ImmutableTags: true,
	})
	if err != nil {
		t.Fatalf("oci.NewHandler: %v", err)
	}
	return h, priv
}

func signTestOCIToken(t *testing.T, priv *mldsa.PrivateKey, issuer, owner string) string {
	t.Helper()
	now := time.Now().UTC()
	claims := oci.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   owner + "/tester",
			Audience:  jwt.ClaimStrings{oci.DefaultAuthService},
			ExpiresAt: jwt.NewNumericDate(now.Add(15 * time.Minute)),
			NotBefore: jwt.NewNumericDate(now.Add(-5 * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
		},
		Owner: owner,
		Org:   owner,
	}
	tok := jwt.NewWithClaims(oci.SigningMethodMLDSA65, claims)
	tok.Header["kid"] = "test-pq-1"
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign ML-DSA-65 token: %v", err)
	}
	return signed
}

func newTestPkgPlugin(t *testing.T) (*pkg.Handler, *mldsa.PrivateKey) {
	t.Helper()
	priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 key: %v", err)
	}
	verifier := pkg.NewIAMVerifier(pkg.IAMVerifierConfig{
		Service: pkg.DefaultAuthService,
		Issuers: []string{pkg.DefaultIAMIssuer, pkg.DefaultRegistryIssuer},
	})
	if err := verifier.AddMLDSA65Key("test-pkg-pq-1", priv.PublicKey()); err != nil {
		t.Fatalf("add ML-DSA-65 key: %v", err)
	}
	h, err := pkg.NewHandler(pkg.NewMemoryStore(), verifier, pkg.Config{
		PublicURL: "https://pkg.hanzo.ai",
		BasePath:  "/v1/pkg",
		Realm:     pkg.DefaultAuthRealm,
		Service:   pkg.DefaultAuthService,
	})
	if err != nil {
		t.Fatalf("pkg.NewHandler: %v", err)
	}
	return h, priv
}

func signTestPkgToken(t *testing.T, priv *mldsa.PrivateKey, issuer, owner string) string {
	t.Helper()
	now := time.Now().UTC()
	claims := pkg.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   owner + "/tester",
			Audience:  jwt.ClaimStrings{pkg.DefaultAuthService},
			ExpiresAt: jwt.NewNumericDate(now.Add(15 * time.Minute)),
			NotBefore: jwt.NewNumericDate(now.Add(-5 * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
		},
		Owner: owner,
		Org:   owner,
	}
	tok := jwt.NewWithClaims(pkg.SigningMethodMLDSA65, claims)
	tok.Header["kid"] = "test-pkg-pq-1"
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign ML-DSA-65 pkg token: %v", err)
	}
	return signed
}

func TestRegistryUseMountsOCIWhenEnabled(t *testing.T) {
	// Without S3 creds or OCIFactory, /v2/ is not mounted (keeps /v1/registry typed-only).
	t.Setenv("OCI_V2_ENABLED", "")
	t.Setenv("PKG_ENABLED", "")
	t.Setenv("OCI_S3_ACCESS_KEY", "")
	t.Setenv("OCI_S3_SECRET_KEY", "")
	t.Setenv("S3_ADMIN_ACCESS_KEY", "")
	t.Setenv("S3_ADMIN_SECRET_KEY", "")
	t.Setenv("S3_ACCESS_KEY", "")
	t.Setenv("S3_SECRET_KEY", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	appOff := zip.New(zip.Config{Logger: luxlog.New("ocitest"), DisableStartupMessage: true})
	compose(appOff)
	if err := Use(appOff, cloud.Deps{}); err != nil {
		t.Fatalf("Use(off): %v", err)
	}
	respOff, err := appOff.Test(httptest.NewRequest(http.MethodGet, "/v2/", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("appOff.Test(/v2/): %v", err)
	}
	_ = respOff.Body.Close()
	if respOff.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v2/ without S3/OCIFactory = %d, want 404", respOff.StatusCode)
	}

	// Configured (OCIFactory set, OCI_V2_ENABLED unset): mounts automatically with zero toggle.
	prevFactory := OCIFactory
	t.Cleanup(func() { OCIFactory = prevFactory })
	handler, priv := newTestOCIPlugin(t)
	OCIFactory = func(cloud.Deps) (*oci.Handler, error) {
		return handler, nil
	}

	// Explicit opt-out (OCI_V2_ENABLED=false) disables mount even when configured.
	t.Setenv("OCI_V2_ENABLED", "false")
	appDisabled := zip.New(zip.Config{Logger: luxlog.New("ocitest"), DisableStartupMessage: true})
	compose(appDisabled)
	if err := Use(appDisabled, cloud.Deps{}); err != nil {
		t.Fatalf("Use(OCI_V2_ENABLED=false): %v", err)
	}
	respDis, err := appDisabled.Test(httptest.NewRequest(http.MethodGet, "/v2/", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("appDisabled.Test(/v2/): %v", err)
	}
	_ = respDis.Body.Close()
	if respDis.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v2/ with OCI_V2_ENABLED=false = %d, want 404", respDis.StatusCode)
	}

	// Default on with OCI_V2_ENABLED unset when configured: /v2/* serves hanzo.ai/oci Handler.
	t.Setenv("OCI_V2_ENABLED", "")
	appOn := zip.New(zip.Config{Logger: luxlog.New("ocitest"), DisableStartupMessage: true, ReadBufferSize: 16 << 10})
	compose(appOn)
	if err := Use(appOn, cloud.Deps{}); err != nil {
		t.Fatalf("Use(on): %v", err)
	}

	// 1. Unauthenticated /v2/ answers 401 with OCI API version & Hanzo IAM Bearer challenge.
	resp, err := appOn.Test(httptest.NewRequest(http.MethodGet, "/v2/", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("appOn.Test(/v2/): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v2/ unauthed = %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get(oci.APIVersionHeader); got != oci.APIVersionValue {
		t.Fatalf("%s = %q, want %q", oci.APIVersionHeader, got, oci.APIVersionValue)
	}
	if wa := resp.Header.Get("WWW-Authenticate"); !strings.Contains(wa, oci.DefaultAuthRealm) {
		t.Fatalf("WWW-Authenticate = %q, want realm %q", wa, oci.DefaultAuthRealm)
	}

	// 2. Authenticated Pure-PQ ML-DSA-65 bearer ping, blob push/pull, manifest push/pull & immutable tag guard.
	acmeTok := signTestOCIToken(t, priv, oci.DefaultIAMIssuer, "acme")
	globexTok := signTestOCIToken(t, priv, oci.DefaultIAMIssuer, "globex")

	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Header.Set("Authorization", "Bearer "+acmeTok)
	resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v2/ authed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/ authed = %d, want 200", resp.StatusCode)
	}

	blob := []byte("embedded-oci-plugin-blob")
	blobDigest := oci.SHA256Digest(blob)
	req = httptest.NewRequest(http.MethodPost, "/v2/acme/cloud/blobs/uploads/?digest="+url.QueryEscape(blobDigest), bytes.NewReader(blob))
	req.Header.Set("Authorization", "Bearer "+acmeTok)
	resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("POST blob upload: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || resp.Header.Get(oci.ContentDigestHeader) != blobDigest {
		t.Fatalf("POST blob upload = %d digest=%q", resp.StatusCode, resp.Header.Get(oci.ContentDigestHeader))
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/acme/cloud/blobs/"+blobDigest, nil)
	req.Header.Set("Authorization", "Bearer "+acmeTok)
	resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET blob: %v", err)
	}
	gotBlob, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotBlob, blob) {
		t.Fatalf("GET blob = %d body=%q", resp.StatusCode, string(gotBlob))
	}

	manifest1 := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[]}`)
	manifest2 := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[{"digest":"` + blobDigest + `"}]}`)
	req = httptest.NewRequest(http.MethodPut, "/v2/acme/cloud/manifests/v1.0.0", bytes.NewReader(manifest1))
	req.Header.Set("Authorization", "Bearer "+acmeTok)
	req.Header.Set("Content-Type", oci.MediaTypeImageManifest)
	resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("PUT manifest v1.0.0: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT manifest v1.0.0 = %d, want 201", resp.StatusCode)
	}

	// Immutable semver tag overwrite with different digest must fail 409 Conflict.
	req = httptest.NewRequest(http.MethodPut, "/v2/acme/cloud/manifests/v1.0.0", bytes.NewReader(manifest2))
	req.Header.Set("Authorization", "Bearer "+acmeTok)
	req.Header.Set("Content-Type", oci.MediaTypeImageManifest)
	resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("PUT overwrite v1.0.0: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("PUT overwrite immutable v1.0.0 = %d, want 409", resp.StatusCode)
	}

	// Cross-tenant isolation: globex cannot pull acme's private manifest.
	req = httptest.NewRequest(http.MethodGet, "/v2/acme/cloud/manifests/v1.0.0", nil)
	req.Header.Set("Authorization", "Bearer "+globexTok)
	resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("cross-tenant GET manifest: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant GET manifest = %d, want 403", resp.StatusCode)
	}
}

func TestUseOCIMountsDirectly(t *testing.T) {
	app := zip.New(zip.Config{Logger: luxlog.New("ocitest"), DisableStartupMessage: true})
	h, err := UseOCI(app, oci.Config{
		Store: oci.NewMemoryStore(),
	})
	if err != nil || h == nil {
		t.Fatalf("UseOCI: h=%v err=%v", h, err)
	}
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v2/", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v2/: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(oci.APIVersionHeader) != oci.APIVersionValue {
		t.Fatalf("GET /v2/ = %d header=%q", resp.StatusCode, resp.Header.Get(oci.APIVersionHeader))
	}
}

func TestOCIIAMVerifierFromEnvTrustsCloudIssuerAndDefaultIAM(t *testing.T) {
	t.Setenv("OCI_IAM_ISSUER", "")
	t.Setenv("IAM_ISSUER", "")
	t.Setenv("CLOUD_IAM_ISSUER", "")
	t.Setenv("IAM_URL", "")
	t.Setenv("OCI_AUTH_ISSUERS", "")
	t.Setenv("OCI_AUTH_JWKS_URL", "")
	t.Setenv("OCI_AUTH_CERT_FILE", "")

	priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 key: %v", err)
	}
	v, err := ociIAMVerifierFromEnv(cloud.Deps{IAMIssuer: "https://hanzo.ai"}, oci.DefaultAuthService, nil)
	if err != nil {
		t.Fatalf("ociIAMVerifierFromEnv: %v", err)
	}
	if err := v.AddMLDSA65Key("test-pq-1", priv.PublicKey()); err != nil {
		t.Fatalf("AddMLDSA65Key: %v", err)
	}

	for _, iss := range []string{"https://hanzo.ai", oci.DefaultIAMIssuer, oci.DefaultRegistryIssuer} {
		tok := signTestOCIToken(t, priv, iss, "hanzo")
		claims, err := v.Verify(context.Background(), tok)
		if err != nil || claims.Owner != "hanzo" {
			t.Fatalf("Verify(issuer=%q) = %+v, err=%v", iss, claims, err)
		}
	}

	evilTok := signTestOCIToken(t, priv, "https://untrusted.example", "hanzo")
	if _, err := v.Verify(context.Background(), evilTok); err == nil {
		t.Fatal("Verify accepted token from untrusted issuer")
	}
}

func TestRegistryUseMountsPkgWhenEnabled(t *testing.T) {
	t.Setenv("OCI_V2_ENABLED", "")
	t.Setenv("PKG_ENABLED", "")
	t.Setenv("PKG_S3_ACCESS_KEY", "")
	t.Setenv("PKG_S3_SECRET_KEY", "")
	t.Setenv("S3_ADMIN_ACCESS_KEY", "")
	t.Setenv("S3_ADMIN_SECRET_KEY", "")
	t.Setenv("S3_ACCESS_KEY", "")
	t.Setenv("S3_SECRET_KEY", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	// Without S3 creds or PkgFactory: /v1/pkg/ and /-/ping are not mounted.
	appOff := zip.New(zip.Config{Logger: luxlog.New("pkgtest"), DisableStartupMessage: true})
	compose(appOff)
	if err := Use(appOff, cloud.Deps{}); err != nil {
		t.Fatalf("Use(pkg off): %v", err)
	}
	for _, p := range []string{"/-/ping", "/v1/pkg/-/ping"} {
		resp, err := appOff.Test(httptest.NewRequest(http.MethodGet, p, nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s (off): %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s without S3/PkgFactory = %d, want 404", p, resp.StatusCode)
		}
	}

	// Configured (PkgFactory set, PKG_ENABLED unset): mounts embedded hanzo.ai/pkg
	// Handler automatically on /v1/pkg/* and native prefixes (/-, /go, /cargo, /pypi, /generic).
	prevPkgFactory := PkgFactory
	t.Cleanup(func() { PkgFactory = prevPkgFactory })
	pkgHandler, priv := newTestPkgPlugin(t)
	PkgFactory = func(cloud.Deps) (http.Handler, error) {
		return pkgHandler, nil
	}

	// Explicit opt-out (PKG_ENABLED=false) disables mount even when configured.
	t.Setenv("PKG_ENABLED", "false")
	appDisabled := zip.New(zip.Config{Logger: luxlog.New("pkgtest"), DisableStartupMessage: true})
	compose(appDisabled)
	if err := Use(appDisabled, cloud.Deps{}); err != nil {
		t.Fatalf("Use(PKG_ENABLED=false): %v", err)
	}
	respDis, err := appDisabled.Test(httptest.NewRequest(http.MethodGet, "/-/ping", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /-/ping (disabled): %v", err)
	}
	_ = respDis.Body.Close()
	if respDis.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /-/ping with PKG_ENABLED=false = %d, want 404", respDis.StatusCode)
	}

	t.Setenv("PKG_ENABLED", "")
	appOn := zip.New(zip.Config{Logger: luxlog.New("pkgtest"), DisableStartupMessage: true, ReadBufferSize: 16 << 10})
	compose(appOn)
	if err := Use(appOn, cloud.Deps{}); err != nil {
		t.Fatalf("Use(default on): %v", err)
	}

	for _, p := range []string{"/-/ping", "/v1/pkg/-/ping", "/v1/pkg/healthz"} {
		resp, err := appOn.Test(httptest.NewRequest(http.MethodGet, p, nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, resp.StatusCode)
		}
	}

	// Generic artifact publish & fetch under /v1/pkg/generic/<org>/<pkg>/<ver>/<file>
	// with Pure-PQ ML-DSA-65 bearer auth + cross-tenant isolation.
	acmeTok := signTestPkgToken(t, priv, pkg.DefaultIAMIssuer, "acme")
	globexTok := signTestPkgToken(t, priv, pkg.DefaultIAMIssuer, "globex")
	artifact := []byte("hanzo-pkg-generic-artifact-bytes")

	req := httptest.NewRequest(http.MethodPut, "/v1/pkg/generic/acme/cli/1.0.0/hanzo.tar.gz", bytes.NewReader(artifact))
	req.Header.Set("Authorization", "Bearer "+acmeTok)
	resp, err := appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("PUT generic artifact: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT generic artifact = %d, want 201", resp.StatusCode)
	}

	// Fetch back via both /v1/pkg/generic/... and root /generic/... (pkg.hanzo.ai).
	for _, p := range []string{"/v1/pkg/generic/acme/cli/1.0.0/hanzo.tar.gz", "/generic/acme/cli/1.0.0/hanzo.tar.gz"} {
		req = httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer "+acmeTok)
		resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, artifact) {
			t.Fatalf("GET %s = %d body=%q", p, resp.StatusCode, string(got))
		}
	}

	// Cross-tenant read must fail closed with 403 Forbidden.
	req = httptest.NewRequest(http.MethodGet, "/v1/pkg/generic/acme/cli/1.0.0/hanzo.tar.gz", nil)
	req.Header.Set("Authorization", "Bearer "+globexTok)
	resp, err = appOn.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("cross-tenant GET generic artifact: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant GET generic artifact = %d, want 403", resp.StatusCode)
	}
}

func TestPkgIAMVerifierFromEnvTrustsCloudIssuerAndDefaultIAM(t *testing.T) {
	t.Setenv("PKG_IAM_ISSUER", "")
	t.Setenv("IAM_ISSUER", "")
	t.Setenv("CLOUD_IAM_ISSUER", "")
	t.Setenv("IAM_URL", "")
	t.Setenv("PKG_AUTH_ISSUERS", "")
	t.Setenv("PKG_AUTH_JWKS_URL", "")
	t.Setenv("PKG_AUTH_CERT_FILE", "")

	priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 key: %v", err)
	}
	v, err := pkgIAMVerifierFromEnv(cloud.Deps{IAMIssuer: "https://hanzo.ai"}, pkg.DefaultAuthService, nil)
	if err != nil {
		t.Fatalf("pkgIAMVerifierFromEnv: %v", err)
	}
	if err := v.AddMLDSA65Key("test-pkg-pq-1", priv.PublicKey()); err != nil {
		t.Fatalf("AddMLDSA65Key: %v", err)
	}

	for _, iss := range []string{"https://hanzo.ai", pkg.DefaultIAMIssuer, pkg.DefaultRegistryIssuer} {
		tok := signTestPkgToken(t, priv, iss, "hanzo")
		claims, err := v.Verify(context.Background(), tok)
		if err != nil || claims.Owner != "hanzo" {
			t.Fatalf("Verify(issuer=%q) = %+v, err=%v", iss, claims, err)
		}
	}
}

func TestRegistryPackagesAliasAndLazyHostDispatch(t *testing.T) {
	t.Setenv("OCI_V2_ENABLED", "")
	t.Setenv("PKG_ENABLED", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	prevOCI := OCIFactory
	prevPkg := PkgFactory
	t.Cleanup(func() {
		OCIFactory = prevOCI
		PkgFactory = prevPkg
	})

	ociHandler, ociPriv := newTestOCIPlugin(t)
	pkgHandler, pkgPriv := newTestPkgPlugin(t)
	OCIFactory = func(cloud.Deps) (*oci.Handler, error) { return ociHandler, nil }
	PkgFactory = func(cloud.Deps) (http.Handler, error) { return pkgHandler, nil }

	// Seed a Go module and a generic artifact through the embedded pkg handler,
	// then prove lazy host boot via cloud.UseAllWithStats (Lazy: true) wakes
	// registry on the VERY FIRST cold /v2/ or /v1/packages/<org>/go/... request
	// and passes held(def, prefixes) with the full manifest prefix set.
	prefixes := []string{"/v1/registry", "/v2", "/v1/pkg", "/v1/packages", "/-", "/go", "/cargo", "/pypi", "/generic"}
	hostApp := zip.New(zip.Config{
		AppName:               "lazy-registry-host",
		Logger:                luxlog.New("reglazy"),
		DisableStartupMessage: true,
		ReadBufferSize:        16 << 10,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})
	spec := cloud.Plugin{
		Name:     "registry",
		Price:    cloud.Free,
		Lazy:     true,
		Prefixes: prefixes,
		Use:      Use,
	}
	stats, err := cloud.UseAllWithStats(hostApp, []cloud.Plugin{spec}, &cloud.Config{Enable: []string{"registry"}}, cloud.Deps{})
	if err != nil {
		t.Fatalf("UseAllWithStats(lazy registry): %v", err)
	}
	if stats.Lazy != 1 {
		t.Fatalf("stats.Lazy = %d, want 1", stats.Lazy)
	}
	if err := hostApp.Build(); err != nil {
		t.Fatalf("hostApp.Build: %v", err)
	}

	// 1. Cold first request to /v2/ wakes lazy registry and returns OCI 401 Bearer challenge.
	resp, err := hostApp.Test(httptest.NewRequest(http.MethodGet, "/v2/", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("cold GET /v2/: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cold GET /v2/ = %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get(oci.APIVersionHeader); got != oci.APIVersionValue {
		t.Fatalf("cold GET /v2/ %s = %q, want %q", oci.APIVersionHeader, got, oci.APIVersionValue)
	}
	if wa := resp.Header.Get("WWW-Authenticate"); !strings.Contains(wa, oci.DefaultAuthRealm) {
		t.Fatalf("cold GET /v2/ WWW-Authenticate = %q, want realm %q", wa, oci.DefaultAuthRealm)
	}

	// Authenticated /v2/ ping succeeds through the woken lazy slot.
	ociTok := signTestOCIToken(t, ociPriv, oci.DefaultIAMIssuer, "hanzoai")
	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Header.Set("Authorization", "Bearer "+ociTok)
	resp, err = hostApp.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("authed GET /v2/: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authed GET /v2/ = %d, want 200", resp.StatusCode)
	}

	// 2. /v1/packages/* health, npm ping, cargo config, generic artifact, and org-scoped Go proxy.
	for _, p := range []string{"/v1/packages/healthz", "/v1/packages/hanzoai/npm/-/ping", "/v1/packages/hanzoai/cargo/config.json"} {
		resp, err := hostApp.Test(httptest.NewRequest(http.MethodGet, p, nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, resp.StatusCode)
		}
	}

	// Generic artifact PUT + GET via org-scoped /v1/packages/<org>/generic/...
	pkgTok := signTestPkgToken(t, pkgPriv, pkg.DefaultIAMIssuer, "hanzoai")
	payload := []byte("hanzo-packages-alias-artifact")
	req = httptest.NewRequest(http.MethodPut, "/v1/packages/hanzoai/generic/cli/2.0.0/hanzo.tar.gz", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+pkgTok)
	resp, err = hostApp.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("PUT /v1/packages/hanzoai/generic/...: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT /v1/packages/hanzoai/generic/... = %d, want 201", resp.StatusCode)
	}

	for _, p := range []string{
		"/v1/packages/hanzoai/generic/cli/2.0.0/hanzo.tar.gz",
		"/v1/packages/generic/hanzoai/cli/2.0.0/hanzo.tar.gz",
		"/v1/pkg/generic/hanzoai/cli/2.0.0/hanzo.tar.gz",
		"/generic/hanzoai/cli/2.0.0/hanzo.tar.gz",
	} {
		req = httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Authorization", "Bearer "+pkgTok)
		resp, err = hostApp.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, payload) {
			t.Fatalf("GET %s = %d body=%q, want 200 %q", p, resp.StatusCode, string(got), string(payload))
		}
	}

	// Org-scoped Go proxy /v1/packages/hanzoai/go/... reaches handleGo:
	// unauthenticated returns 401 WWW-Authenticate, cross-tenant returns 403,
	// and authorized org returns 404 (module not found, not 400/500).
	resp, err = hostApp.Test(httptest.NewRequest(http.MethodGet, "/v1/packages/hanzoai/go/hanzo.ai/cloud/@v/list", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("unauthed GET /v1/packages/hanzoai/go/...: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed GET /v1/packages/hanzoai/go/... = %d, want 401", resp.StatusCode)
	}

	// hanzo.ai/cloud belongs to org "hanzo" (OrgForGoModule); token for "hanzoai" is 403, token for "hanzo" is 404.
	req = httptest.NewRequest(http.MethodGet, "/v1/packages/hanzoai/go/hanzo.ai/cloud/@v/list", nil)
	req.Header.Set("Authorization", "Bearer "+pkgTok)
	resp, err = hostApp.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("cross-org GET /v1/packages/hanzoai/go/hanzo.ai/cloud/...: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-org GET /v1/packages/hanzoai/go/hanzo.ai/cloud/... = %d, want 403", resp.StatusCode)
	}

	hanzoTok := signTestPkgToken(t, pkgPriv, pkg.DefaultIAMIssuer, "hanzo")
	req = httptest.NewRequest(http.MethodGet, "/v1/packages/hanzoai/go/hanzo.ai/cloud/@v/list", nil)
	req.Header.Set("Authorization", "Bearer "+hanzoTok)
	resp, err = hostApp.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("authed GET /v1/packages/hanzoai/go/hanzo.ai/cloud/...: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("authed GET /v1/packages/hanzoai/go/hanzo.ai/cloud/... (missing module) = %d, want 404", resp.StatusCode)
	}

	// github.com/hanzoai/runner belongs to org "hanzoai": token for "hanzoai" reaches handleGo (404).
	req = httptest.NewRequest(http.MethodGet, "/v1/packages/hanzoai/go/github.com/hanzoai/runner/@v/list", nil)
	req.Header.Set("Authorization", "Bearer "+pkgTok)
	resp, err = hostApp.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("authed GET /v1/packages/hanzoai/go/github.com/hanzoai/runner/...: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("authed GET /v1/packages/hanzoai/go/github.com/hanzoai/runner/... = %d, want 404", resp.StatusCode)
	}

	// Traversal and percent-encoded slash attempts inside routing segments under
	// /v1/packages must be rejected upfront with 400.
	for _, bad := range []string{
		"/v1/packages/hanzoai/go/%2e%2e/secret",
		"/v1/packages/hanzoai/go/.%2e/secret",
		"/v1/packages/hanzoai/go/%2e./secret",
		"/v1/packages/hanzoai/go/%252e./secret",
		"/v1/packages/acme/generic%2fevil/x",
		"/v1/packages/acme%2fevil/go/x",
	} {
		resp, err = hostApp.Test(httptest.NewRequest(http.MethodGet, bad, nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", bad, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400", bad, resp.StatusCode)
		}
	}

	// Scoped npm packages keep %2f intact in tail and direct @scope%2fpkg paths
	// (401 unauthed or 404 authed, never 400 bad path).
	for _, scoped := range []string{
		"/v1/packages/hanzoai/npm/@hanzoai%2fui",
		"/v1/packages/@hanzoai%2fui",
	} {
		req = httptest.NewRequest(http.MethodGet, scoped, nil)
		req.Header.Set("Authorization", "Bearer "+pkgTok)
		resp, err = hostApp.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", scoped, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s (missing scoped npm pkg) = %d, want 404", scoped, resp.StatusCode)
		}
	}
}
