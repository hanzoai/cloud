package registry

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/oci/oci"
	"hanzo.ai/pkg/pkg"
	"zap-proto.io/zip"
)

// OCIFactory optionally builds the embedded *oci.Handler mounted by Use when
// Pure-PQ S3 credentials or OCIFactory are configured (unless OCI_V2_ENABLED=false).
// Nil defaults to NewOCIHandlerFromEnv (Pure-PQ Hanzo S3 + optional Pure-PQ ZAP KV
// + Hanzo IAM MLDSA65 verifier).
var OCIFactory func(deps cloud.Deps) (*oci.Handler, error)

// PkgFactory optionally builds the embedded package registry http.Handler
// mounted by Use when Pure-PQ S3 credentials or PkgFactory are configured
// (unless PKG_ENABLED=false). Nil defaults to NewPkgHandlerFromEnv (hanzo.ai/pkg
// backed by Pure-PQ Hanzo S3 + optional Pure-PQ ZAP KV + Hanzo IAM MLDSA65 verifier).
var PkgFactory func(deps cloud.Deps) (http.Handler, error)

// ociV2Enabled reports whether the embedded hanzo.ai/oci Distribution v1.1
// plugin mounts at /v2/*. Mounted by default whenever S3 credentials or a
// custom OCIFactory are configured; set OCI_V2_ENABLED=false to disable.
func ociV2Enabled() bool {
	if v := strings.TrimSpace(os.Getenv("OCI_V2_ENABLED")); v != "" {
		return env.Bool("OCI_V2_ENABLED", true)
	}
	if OCIFactory != nil {
		return true
	}
	return env.First("OCI_S3_ACCESS_KEY", "S3_ADMIN_ACCESS_KEY", "S3_ACCESS_KEY") != "" &&
		env.First("OCI_S3_SECRET_KEY", "S3_ADMIN_SECRET_KEY", "S3_SECRET_KEY") != ""
}

// pkgEnabled reports whether the embedded hanzo.ai/pkg package registry plugin
// mounts at /v1/pkg/* and native prefixes. Mounted by default whenever S3
// credentials or a custom PkgFactory are configured; set PKG_ENABLED=false to
// disable.
func pkgEnabled() bool {
	if v := strings.TrimSpace(os.Getenv("PKG_ENABLED")); v != "" {
		return env.Bool("PKG_ENABLED", true)
	}
	if PkgFactory != nil {
		return true
	}
	return env.First("PKG_S3_ACCESS_KEY", "S3_ADMIN_ACCESS_KEY", "S3_ACCESS_KEY") != "" &&
		env.First("PKG_S3_SECRET_KEY", "S3_ADMIN_SECRET_KEY", "S3_SECRET_KEY") != ""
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

// MountPkg mounts an embedded hanzo.ai/pkg Handler at /v1/pkg/*, the
// Factory-compatible /v1/packages/* alias (including org-scoped
// /v1/packages/<org>/{go,cargo,pypi,generic,npm}/*), and the native package
// ecosystem prefixes (/-, /go, /cargo, /pypi, /generic) for pkg.hanzo.ai
// without altering the 100%-typed /v1/registry/* control plane.
func MountPkg(app cloud.Router, h http.Handler) {
	if app == nil || h == nil {
		return
	}
	adapted := zip.AdaptNetHTTP(h)
	for _, prefix := range []string{"/v1/pkg", "/-", "/go", "/cargo", "/pypi", "/generic"} {
		g := app.Group(prefix)
		g.Raw(zip.MethodAll, "", adapted)
		g.Raw(zip.MethodAll, "/*", adapted)
	}
	pkgAlias := zip.AdaptNetHTTP(packagesAliasHandler(h))
	g := app.Group("/v1/packages")
	g.Raw(zip.MethodAll, "", pkgAlias)
	g.Raw(zip.MethodAll, "/*", pkgAlias)
}

// packagesAliasHandler rewrites /v1/packages/* requests into the /v1/pkg/*
// paths served by hanzo.ai/pkg so existing Factory/Go/CI callers
// (for example GOPROXY=https://pkg.hanzo.ai/v1/packages/hanzoai/go) work
// without client changes.
func packagesAliasHandler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rewrittenPath, rewrittenRaw, ok := rewritePackagesPath(r.URL.Path, r.URL.EscapedPath())
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid path"}` + "\n"))
			return
		}
		r2 := r.Clone(r.Context())
		u := *r.URL
		u.Path = rewrittenPath
		if rewrittenRaw != "" && rewrittenRaw != rewrittenPath {
			u.RawPath = rewrittenRaw
		} else {
			u.RawPath = ""
		}
		r2.URL = &u
		h.ServeHTTP(w, r2)
	})
}

func rewritePackagesPath(reqPath, rawPath string) (string, string, bool) {
	if hasPackagesTraversal(reqPath) || hasPackagesTraversal(rawPath) {
		return "", "", false
	}
	if reqPath == "/v1/packages" || reqPath == "/v1/packages/" {
		return "/v1/pkg", "", true
	}
	if !strings.HasPrefix(reqPath, "/v1/packages/") {
		return reqPath, rawPath, true
	}
	rest := strings.TrimPrefix(reqPath, "/v1/packages/")
	rawRest := strings.TrimPrefix(rawPath, "/v1/packages/")

	// Direct ecosystem or probe paths under /v1/packages:
	//   /v1/packages/healthz, /v1/packages/readyz,
	//   /v1/packages/{go,cargo,pypi,generic,-}/...
	// Reject percent-encoded slashes inside the first/eco routing segments so
	// Path and RawPath can never desync on malformed segments, while still
	// preserving scoped npm packages like /v1/packages/@scope%2fpkg or
	// /v1/packages/<org>/npm/@scope%2fpkg.
	first, afterFirst, hasSlash := strings.Cut(rest, "/")
	rawFirst, rawAfterFirst, _ := strings.Cut(rawRest, "/")
	if strings.Contains(strings.ToLower(rawFirst), "%2f") && !strings.HasPrefix(rawFirst, "@") {
		return "", "", false
	}
	switch first {
	case "healthz", "readyz", "go", "cargo", "pypi", "generic", "-":
		return "/v1/pkg/" + rest, "/v1/pkg/" + rawRest, true
	}

	// Org-scoped Factory/Gitea-compatible paths:
	//   /v1/packages/<org>/go/...      -> /v1/pkg/go/...
	//   /v1/packages/<org>/cargo/...   -> /v1/pkg/cargo/...
	//   /v1/packages/<org>/pypi[/...]  -> /v1/pkg/pypi[/...]
	//   /v1/packages/<org>/generic/... -> /v1/pkg/generic/<org>/...
	//   /v1/packages/<org>/npm/...     -> /v1/pkg/...
	if !hasSlash || !pkg.ValidOrg(first) {
		return "/v1/pkg/" + rest, "/v1/pkg/" + rawRest, true
	}
	eco, tail, ecoHasSlash := strings.Cut(afterFirst, "/")
	rawEco, rawTail, _ := strings.Cut(rawAfterFirst, "/")
	if strings.Contains(strings.ToLower(rawEco), "%2f") {
		return "", "", false
	}
	switch eco {
	case "go", "cargo":
		if !ecoHasSlash {
			return "/v1/pkg/" + eco, "", true
		}
		return "/v1/pkg/" + eco + "/" + tail, "/v1/pkg/" + eco + "/" + rawTail, true
	case "pypi":
		if !ecoHasSlash {
			return "/v1/pkg/pypi", "", true
		}
		return "/v1/pkg/pypi/" + tail, "/v1/pkg/pypi/" + rawTail, true
	case "generic":
		if !ecoHasSlash || tail == "" {
			return "/v1/pkg/generic/" + first, "", true
		}
		return "/v1/pkg/generic/" + first + "/" + tail, "/v1/pkg/generic/" + first + "/" + rawTail, true
	case "npm":
		if !ecoHasSlash || tail == "" {
			return "/v1/pkg", "", true
		}
		return "/v1/pkg/" + tail, "/v1/pkg/" + rawTail, true
	default:
		return "/v1/pkg/" + rest, "/v1/pkg/" + rawRest, true
	}
}

func hasPackagesTraversal(p string) bool {
	if strings.Contains(p, `\`) || strings.Contains(p, "\x00") {
		return true
	}
	low := strings.ToLower(p)
	for _, needle := range []string{"%2e%2e", ".%2e", "%2e.", "%252e", "%5c", "%00"} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// UsePkg constructs an embedded hanzo.ai/pkg Handler and mounts it onto app.
func UsePkg(app cloud.Router, store pkg.Store, auth pkg.Verifier, cfg pkg.Config) (*pkg.Handler, error) {
	h, err := pkg.NewHandler(store, auth, cfg)
	if err != nil {
		return nil, err
	}
	MountPkg(app, h)
	return h, nil
}

// NewOCIHandlerFromEnv builds the production embedded hanzo.ai/oci Handler
// backed by cloud's Pure-PQ Hanzo S3 credentials, optional Pure-PQ ZAP KV
// cache (KV_URL), and Hanzo IAM Pure-PQ MLDSA65 bearer JWT verification.
func NewOCIHandlerFromEnv(deps cloud.Deps) (*oci.Handler, error) {
	pqHTTPClient, err := oci.NewPurePQHTTPClientFromEnv(15 * time.Second)
	if err != nil {
		return nil, fmt.Errorf("oci Pure-PQ HTTP client: %w", err)
	}
	store, err := oci.NewS3StoreFromEnv()
	if err != nil {
		return nil, err
	}

	authRealm := env.Or("OCI_AUTH_REALM", oci.DefaultAuthRealm)
	if err := oci.ValidatePurePQHTTPURL(authRealm); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("invalid OCI_AUTH_REALM: %w", err)
	}
	authService := env.Or("OCI_AUTH_SERVICE", oci.DefaultAuthService)

	verifier, err := ociIAMVerifierFromEnv(deps, authService, pqHTTPClient)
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
		TokenProxyClient:   pqHTTPClient,
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return h, nil
}

func ociIAMVerifierFromEnv(deps cloud.Deps, authService string, httpClient *http.Client) (*oci.IAMVerifier, error) {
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
	if err := oci.ValidatePurePQHTTPURL(iamIssuer); err != nil {
		return nil, fmt.Errorf("invalid OCI IAM issuer: %w", err)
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
	for _, u := range jwksURLs {
		if err := oci.ValidatePurePQHTTPURL(u); err != nil {
			return nil, fmt.Errorf("invalid OCI JWKS URL: %w", err)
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
		Service:    authService,
		Issuers:    issuers,
		JWKSURLs:   jwksURLs,
		HTTPClient: httpClient,
	})
	if certFile := env.Or("OCI_AUTH_CERT_FILE", ""); certFile != "" {
		if err := verifier.LoadPEMFile(certFile); err != nil {
			return nil, err
		}
	}
	return verifier, nil
}

// NewPkgHandlerFromEnv builds the production embedded hanzo.ai/pkg Handler
// backed by cloud's Pure-PQ Hanzo S3 credentials, optional Pure-PQ ZAP KV
// cache (PKG_KV_URL / KV_URL), and Hanzo IAM Pure-PQ MLDSA65 bearer JWT
// verification.
func NewPkgHandlerFromEnv(deps cloud.Deps) (*pkg.Handler, error) {
	pqHTTPClient, err := pkg.NewPurePQHTTPClientFromEnv(15 * time.Second)
	if err != nil {
		return nil, fmt.Errorf("pkg Pure-PQ HTTP client: %w", err)
	}
	store, err := pkg.NewS3StoreFromEnv()
	if err != nil {
		return nil, err
	}

	authRealm := env.Or("PKG_AUTH_REALM", pkg.DefaultAuthRealm)
	if err := pkg.ValidatePurePQHTTPURL(authRealm); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("invalid PKG_AUTH_REALM: %w", err)
	}
	authService := env.Or("PKG_AUTH_SERVICE", pkg.DefaultAuthService)

	verifier, err := pkgIAMVerifierFromEnv(deps, authService, pqHTTPClient)
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	h, err := pkg.NewHandler(store, verifier, pkg.Config{
		PublicURL:       env.Or("PKG_PUBLIC_URL", "https://pkg.hanzo.ai"),
		BasePath:        env.Or("PKG_BASE_PATH", "/v1/pkg"),
		Realm:           authRealm,
		Service:         authService,
		DefaultOrg:      env.Or("PKG_DEFAULT_ORG", ""),
		AllowPublicRead: env.Bool("PKG_PUBLIC_READ", false),
		AllowOverwrite:  env.Bool("PKG_ALLOW_OVERWRITE", false),
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return h, nil
}

func pkgIAMVerifierFromEnv(deps cloud.Deps, authService string, httpClient *http.Client) (*pkg.IAMVerifier, error) {
	iamIssuer := strings.TrimRight(
		env.First("PKG_IAM_ISSUER", "IAM_ISSUER", "CLOUD_IAM_ISSUER", "IAM_URL"),
		"/",
	)
	if iamIssuer == "" {
		iamIssuer = strings.TrimRight(strings.TrimSpace(deps.IAMIssuer), "/")
	}
	if iamIssuer == "" {
		iamIssuer = pkg.DefaultIAMIssuer
	}
	if err := pkg.ValidatePurePQHTTPURL(iamIssuer); err != nil {
		return nil, fmt.Errorf("invalid PKG IAM issuer: %w", err)
	}

	jwksURLs := env.List("PKG_AUTH_JWKS_URL")
	if len(jwksURLs) == 0 {
		jwksURLs = []string{
			iamIssuer + "/v1/iam/registry/jwks",
			iamIssuer + "/.well-known/jwks.json",
		}
		if iamIssuer != pkg.DefaultIAMIssuer {
			jwksURLs = append(jwksURLs,
				pkg.DefaultIAMIssuer+"/v1/iam/registry/jwks",
				pkg.DefaultIAMIssuer+"/.well-known/jwks.json",
			)
		}
	}
	for _, u := range jwksURLs {
		if err := pkg.ValidatePurePQHTTPURL(u); err != nil {
			return nil, fmt.Errorf("invalid PKG JWKS URL: %w", err)
		}
	}

	issuers := env.List("PKG_AUTH_ISSUERS")
	if len(issuers) == 0 {
		issuers = []string{pkg.DefaultRegistryIssuer, iamIssuer}
		if !slices.Contains(issuers, pkg.DefaultIAMIssuer) {
			issuers = append(issuers, pkg.DefaultIAMIssuer)
		}
	}

	verifier := pkg.NewIAMVerifier(pkg.IAMVerifierConfig{
		Service:    authService,
		Issuers:    issuers,
		JWKSURLs:   jwksURLs,
		HTTPClient: httpClient,
	})
	if certFile := env.Or("PKG_AUTH_CERT_FILE", ""); certFile != "" {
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
	if pkgEnabled() {
		var (
			h   http.Handler
			err error
		)
		if PkgFactory != nil {
			h, err = PkgFactory(deps)
		} else {
			h, err = NewPkgHandlerFromEnv(deps)
		}
		if err != nil {
			return fmt.Errorf("registry.Use: pkg: %w", err)
		}
		MountPkg(app, h)
	}
	return nil
}
