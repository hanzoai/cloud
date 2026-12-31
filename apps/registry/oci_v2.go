package registry

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/oci/oci"
	"zap-proto.io/zip"
)

// OCIFactory optionally builds the embedded *oci.Handler mounted by Use when
// OCI_V2_ENABLED=true. Nil defaults to NewOCIHandlerFromEnv (Hanzo S3 +
// optional Pure-PQ ZAP KV + Hanzo IAM MLDSA65/RS256 verifier).
var OCIFactory func(deps cloud.Deps) (*oci.Handler, error)

// PkgFactory optionally builds the embedded package registry http.Handler
// mounted by Use when PKG_ENABLED=true (wired to hanzo.ai/pkg once v0.1.0 is
// tagged). When nil, PKG_ENABLED=true is a safe no-op until wired.
var PkgFactory func(deps cloud.Deps) (http.Handler, error)

func ociV2Enabled() bool {
	return env.Bool("OCI_V2_ENABLED", false)
}

func pkgEnabled() bool {
	return env.Bool("PKG_ENABLED", false)
}

// MountOCI mounts an embedded hanzo.ai/oci Handler at /v2 and /v2/* on app
// without altering the 100%-typed /v1/registry/* control plane.
func MountOCI(app cloud.Router, h *oci.Handler) {
	if app == nil || h == nil {
		return
	}
	adapted := zip.AdaptNetHTTP(h)
	g := app.Group("/v2")
	g.Raw(zip.MethodAll, "", adapted)
	g.Raw(zip.MethodAll, "/*", adapted)
}

// UseOCI constructs an embedded hanzo.ai/oci Handler from cfg and mounts it
// at /v2/*.
func UseOCI(app cloud.Router, cfg oci.Config) (*oci.Handler, error) {
	h, err := oci.NewHandler(cfg)
	if err != nil {
		return nil, err
	}
	MountOCI(app, h)
	return h, nil
}

// MountPkg mounts an embedded package registry http.Handler at /pkg, /pkg/*,
// /-, and /-/* without altering the 100%-typed /v1/registry/* control plane.
func MountPkg(app cloud.Router, h http.Handler) {
	if app == nil || h == nil {
		return
	}
	adapted := zip.AdaptNetHTTP(h)
	for _, prefix := range []string{"/pkg", "/-"} {
		g := app.Group(prefix)
		g.Raw(zip.MethodAll, "", adapted)
		g.Raw(zip.MethodAll, "/*", adapted)
	}
}

// NewOCIHandlerFromEnv builds the production embedded hanzo.ai/oci Handler
// backed by cloud's Hanzo S3 credentials (Pure-PQ ZAP transport via
// internal/driver/s3), optional Pure-PQ ZAP KV cache (KV_URL), and Hanzo IAM
// bearer JWT verification (MLDSA65 + RS256).
func NewOCIHandlerFromEnv(deps cloud.Deps) (*oci.Handler, error) {
	store, err := oci.NewS3StoreFromEnv()
	if err != nil {
		return nil, err
	}

	authRealm := env.Or("OCI_AUTH_REALM", oci.DefaultAuthRealm)
	authService := env.Or("OCI_AUTH_SERVICE", oci.DefaultAuthService)

	verifier, err := ociIAMVerifierFromEnv(deps, authService)
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	h, err := oci.NewHandler(oci.Config{
		Store:              store,
		Verifier:           verifier,
		Realm:              authRealm,
		Service:            authService,
		ImmutableTags:      env.Bool("OCI_IMMUTABLE_TAGS", true),
		ProxyTokenEndpoint: env.Bool("OCI_PROXY_TOKEN_ENDPOINT", true),
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return h, nil
}

func ociIAMVerifierFromEnv(deps cloud.Deps, authService string) (*oci.IAMVerifier, error) {
	iamIssuer := strings.TrimRight(
		env.First("OCI_IAM_ISSUER", "IAM_ISSUER", "CLOUD_IAM_ISSUER", "IAM_URL"),
		"/",
	)
	if iamIssuer == "" {
		iamIssuer = strings.TrimRight(strings.TrimSpace(deps.IAMIssuer), "/")
	}
	if iamIssuer == "" {
		iamIssuer = oci.DefaultIAMIssuer
	}

	jwksURLs := env.List("OCI_AUTH_JWKS_URL")
	if len(jwksURLs) == 0 {
		jwksURLs = []string{
			iamIssuer + "/v1/iam/registry/jwks",
			iamIssuer + "/.well-known/jwks.json",
		}
		if iamIssuer != oci.DefaultIAMIssuer {
			jwksURLs = append(jwksURLs,
				oci.DefaultIAMIssuer+"/v1/iam/registry/jwks",
				oci.DefaultIAMIssuer+"/.well-known/jwks.json",
			)
		}
	}

	issuers := env.List("OCI_AUTH_ISSUERS")
	if len(issuers) == 0 {
		issuers = []string{oci.DefaultRegistryIssuer, iamIssuer}
		if !slices.Contains(issuers, oci.DefaultIAMIssuer) {
			issuers = append(issuers, oci.DefaultIAMIssuer)
		}
	}

	verifier := oci.NewIAMVerifier(oci.IAMVerifierConfig{
		Service:  authService,
		Issuers:  issuers,
		JWKSURLs: jwksURLs,
	})
	if certFile := env.Or("OCI_AUTH_CERT_FILE", ""); certFile != "" {
		if err := verifier.LoadPEMFile(certFile); err != nil {
			return nil, err
		}
	}
	return verifier, nil
}

func mountEmbeddedPlugins(app cloud.Router, deps cloud.Deps) error {
	if ociV2Enabled() {
		var (
			h   *oci.Handler
			err error
		)
		if OCIFactory != nil {
			h, err = OCIFactory(deps)
		} else {
			h, err = NewOCIHandlerFromEnv(deps)
		}
		if err != nil {
			return fmt.Errorf("registry.Use: oci v2: %w", err)
		}
		MountOCI(app, h)
	}
	if pkgEnabled() && PkgFactory != nil {
		h, err := PkgFactory(deps)
		if err != nil {
			return fmt.Errorf("registry.Use: pkg: %w", err)
		}
		MountPkg(app, h)
	}
	return nil
}
