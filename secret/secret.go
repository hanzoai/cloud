package secret

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/iam"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

const (
	// tokenVar names the file holding the projected ServiceAccount token —
	// the assertion this process authenticates with. The default is where the
	// platform projects it.
	tokenVar  = "HANZO_SA_TOKEN"
	tokenFile = "/var/run/secrets/hanzo/iam/token"

	// iamVar is the identity origin the assertion is exchanged at. The public
	// issuer is the default because a service outside the cluster has no other
	// address; in-cluster deployments point it at zap+pq://cloud.zt:9653 so the
	// exchange stays inside the Pure-PQ Zero Trust fabric.
	iamVar     = "HANZO_IAM_URL"
	iamHost    = "https://hanzo.ai"
	tokenRoute = "/v1/iam/oauth/token"

	// kmsVar is where the values live. The default is Hanzo Cloud's Pure-PQ ZAP
	// listener on the Zero Trust fabric (never plaintext HTTP :8000/:8010).
	kmsVar  = "KMS_URL"
	kmsHost = "zap+pq://cloud.zt:9653"

	// altPQTLSDir is the secondary mount path for the hanzo-pq-zap-tls bundle
	// checked when neither HANZO_ZAP_TLS_* / HANZO_PQ_TLS_DIR nor the canonical
	// /etc/hanzo/pq-zap-tls directory is present.
	altPQTLSDir = "/certs/hanzo-pq-zap"

	// envVar selects the environment a value is resolved in: one name in two
	// environments is two secrets, and reading the wrong one is a 404 rather
	// than a wrong value, which is the failure a caller can act on.
	envVar     = "HANZO_ENV"
	envDefault = "prod"

	// devVar admits the one env fallback, for a laptop with no ServiceAccount
	// token to project. See Boot.
	devVar = "HANZO_DEV"

	// bearerGrant is RFC 7523 §2.1: a JWT presented as an authorization grant.
	// The ServiceAccount token IS that JWT, so no second credential exists to
	// be distributed, rotated or leaked.
	bearerGrant = "urn:ietf:params:oauth:grant-type:jwt-bearer"

	// maxBody bounds either upstream's answer. A token response is a few
	// hundred bytes and a secret is a key, not a corpus.
	maxBody = 1 << 20
)

var (
	// ErrScope is a workload token IAM issued without a scope it was asked for:
	// the application does not declare it, so IAM dropped it. The fix is the
	// application's scope declaration in IAM, never a wider token.
	ErrScope = errors.New("secret: iam token: the application is not granted scope")

	// ErrInsecureEndpoint is returned fail-closed when HANZO_IAM_URL or KMS_URL
	// uses a forbidden scheme or non-loopback plaintext http://.
	ErrInsecureEndpoint = errors.New("secret: insecure endpoint")
)

var (
	pqTLSDefaultDir = cloudzt.DefaultPQTLSPath
	pqTLSAltDir     = altPQTLSDir

	secretPQZAP = cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{
		Getenv: pqTLSGetenv,
	})

	// exchange is the shared client for both upstreams. Boot runs before a
	// service listens, so a hung IAM or KMS must fail the boot rather than hold
	// it open forever with nothing to time it out.
	exchange = &http.Client{
		Timeout:   15 * time.Second,
		Transport: &exchangeRoundTripper{base: cloudzt.HTTPTransport(nil), zap: secretPQZAP},
	}
)

// exchangeRoundTripper routes native Pure-PQ ZAP schemes through secretPQZAP
// (which supports both canonical /etc/hanzo/pq-zap-tls and fallback
// /certs/hanzo-pq-zap bundles) and delegates https:// / ZT fabric / loopback
// http:// requests to cloudzt.HTTPTransport.
type exchangeRoundTripper struct {
	base http.RoundTripper
	zap  http.RoundTripper
}

func (t *exchangeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil {
		if cloudzt.IsZapHTTPScheme(req.URL.Scheme) {
			return nil, fmt.Errorf("%w: scheme=%q", cloudzt.ErrZapHTTPForbidden, req.URL.Scheme)
		}
		if cloudzt.IsZAPScheme(req.URL.Scheme) {
			return t.zap.RoundTrip(req)
		}
	}
	return t.base.RoundTrip(req)
}

// pqTLSGetenv reads PQ ZAP TLS environment variables via os.Getenv, falling
// back to /certs/hanzo-pq-zap/{tls.crt,tls.key,ca.crt} only when no explicit
// PQ TLS environment variables are set and the canonical /etc/hanzo/pq-zap-tls
// mount does not exist.
func pqTLSGetenv(key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	var filename string
	switch key {
	case "HANZO_ZAP_TLS_CERT":
		filename = "tls.crt"
	case "HANZO_ZAP_TLS_KEY":
		filename = "tls.key"
	case "HANZO_ZAP_TLS_CA":
		filename = "ca.crt"
	default:
		return ""
	}
	if strings.TrimSpace(os.Getenv("HANZO_PQ_TLS_DIR")) != "" ||
		strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CERT")) != "" ||
		strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_KEY")) != "" ||
		strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CA")) != "" {
		return ""
	}
	if fileExists(filepath.Join(pqTLSDefaultDir, "tls.crt")) {
		return ""
	}
	cand := filepath.Join(pqTLSAltDir, filename)
	if fileExists(cand) {
		return cand
	}
	return ""
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

type secretCoord struct {
	path string
	key  string
}

type pathGroup struct {
	path string
	keys []string
}

// Boot resolves each key beneath path and returns them by name.
//
// One login, one read per key, and the values never touch disk. path is the
// coordinate beneath the caller's own org root (the org comes from the bearer,
// so it is neither named here nor nameable); each key is a bare name — a
// subpath belongs in path, which is what keeps `cloud secret fetch` writing a
// file per key and never a directory.
//
// EVERY key must resolve. A missing one fails the whole Boot naming it, because
// the alternative is a map short one entry and a service that starts, serves,
// and fails at the first request that needed it.
//
// On a laptop there is no ServiceAccount token to project. With HANZO_DEV=1 and
// no token file, Boot reads the keys from the environment instead and says so.
// That is the only path by which a secret reaches this process from the
// environment; in production an absent token is an error, not a fallback.
func Boot(ctx context.Context, path string, keys ...string) (map[string]string, error) {
	path = strings.Trim(strings.TrimSpace(path), "/")
	if path == "" {
		return nil, errors.New("secret: path is required")
	}
	if len(keys) == 0 {
		return nil, errors.New("secret: name at least one key")
	}
	resolved, err := bootGroups(ctx, []pathGroup{{path: path, keys: keys}})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		out[key] = resolved[secretCoord{path: path, key: key}]
	}
	return out, nil
}

// bootGroups resolves one or more (path, keys) groups with a single IAM login
// and zero files on disk.
func bootGroups(ctx context.Context, groups []pathGroup) (map[secretCoord]string, error) {
	if len(groups) == 0 {
		return nil, errors.New("secret: name at least one key")
	}
	total := 0
	var allKeys []string
	coords := make([]secretCoord, 0)
	seen := make(map[secretCoord]struct{})
	for _, g := range groups {
		p := strings.Trim(strings.TrimSpace(g.path), "/")
		if p == "" {
			return nil, errors.New("secret: path is required")
		}
		if len(g.keys) == 0 {
			return nil, errors.New("secret: name at least one key")
		}
		for _, key := range g.keys {
			if !name(key) {
				return nil, fmt.Errorf("secret: %q is not a key name — a subpath belongs in path", key)
			}
			c := secretCoord{path: p, key: key}
			if _, dup := seen[c]; !dup {
				seen[c] = struct{}{}
				coords = append(coords, c)
				allKeys = append(allKeys, key)
			}
			total++
		}
	}
	if total == 0 {
		return nil, errors.New("secret: name at least one key")
	}

	file := env.Or(tokenVar, tokenFile)
	assertion, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && env.Or(devVar, "") == "1" {
			vals, err := fromEnv(allKeys)
			if err != nil {
				return nil, err
			}
			out := make(map[secretCoord]string, len(coords))
			for _, c := range coords {
				out[c] = vals[c.key]
			}
			return out, nil
		}
		return nil, fmt.Errorf("secret: read the service account token at %s: %w", file, err)
	}

	bearer, err := login(ctx, string(assertion))
	if err != nil {
		return nil, err
	}

	out := make(map[secretCoord]string, len(coords))
	// A bearer that expired between two reads is worth exactly one more login.
	// A second 401 is a real refusal — the identity is not admitted — and
	// retrying that is how a boot loop becomes a login flood against IAM.
	relogged := false
	for _, c := range coords {
		value, status, err := read(ctx, bearer, c.path, c.key)
		if status == http.StatusUnauthorized && !relogged {
			relogged = true
			if bearer, err = login(ctx, string(assertion)); err != nil {
				return nil, err
			}
			value, _, err = read(ctx, bearer, c.path, c.key)
		}
		if err != nil {
			return nil, err
		}
		out[c] = value
	}
	return out, nil
}

// fromEnv is the development path: the keys, read from the process environment.
//
// It holds the same all-or-nothing contract as the real read, so a laptop fails
// the same way the cluster does — at boot, naming what is missing — instead of
// discovering it at the first request.
func fromEnv(keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		value, ok := os.LookupEnv(key)
		if !ok {
			return nil, fmt.Errorf("secret: %s is not in the environment (%s=1, no service account token at %s)", key, devVar, env.Or(tokenVar, tokenFile))
		}
		out[key] = value
	}
	slog.Warn("secrets read from the environment: no service account token and "+devVar+"=1", "keys", len(keys))
	return out, nil
}

// login exchanges the ServiceAccount token for a bearer at IAM, asking the
// minimal scope (iam.MachineScope): a KMS read needs the identity alone, never
// Hanzo Factory scopes the application may declare.
//
// The assertion is form-encoded like every other grant IAM serves, so this is
// the same endpoint and the same shape as the client_credentials exchange
// beside it — one token endpoint, one encoding, a different grant.
func login(ctx context.Context, assertion string) (string, error) {
	token, err := exchangeToken(ctx, assertion, iam.MachineScope, "")
	if err != nil {
		return "", err
	}
	return token.AccessToken, nil
}

// Projected reports whether this process holds a projected workload assertion:
// nil when it does, an error wrapping fs.ErrNotExist when it has none (a process
// outside a pod). A caller asks before doing work that only an identity makes
// worth doing.
func Projected() error {
	if _, err := os.Stat(env.Or(tokenVar, tokenFile)); err != nil {
		return fmt.Errorf("secret: read workload assertion: %w", err)
	}
	return nil
}

// WorkloadToken exchanges this pod's projected assertion using the native IAM
// grant, asking for scope (RFC 6749 §3.3; required, since IAM answers an empty
// ask with the application's whole declared list) and naming the
// resource server the token is for (RFC 8707; IAM makes it the token's `aud`, and
// empty leaves the application's own). Callers keep the returned bearer in memory
// and refresh before its expiry.
//
// IAM holds the request to the scopes the application declares, and drops what
// the application does not hold rather than refusing. Each scope asked is
// therefore checked against the scope IAM answers, and any one missing refuses the
// token: a narrower token would fail at the resource server, and one with none of
// its Factory scopes is read there as an unscoped token, which is wider than any
// read-only request.
func WorkloadToken(ctx context.Context, scope, resource string) (*oauth2.Token, error) {
	assertion, err := os.ReadFile(env.Or(tokenVar, tokenFile))
	if err != nil {
		return nil, fmt.Errorf("secret: read workload assertion: %w", err)
	}
	return exchangeToken(ctx, string(assertion), scope, resource)
}

func exchangeToken(ctx context.Context, assertion, scope, resource string) (*oauth2.Token, error) {
	form := url.Values{
		"grant_type": {bearerGrant},
		"assertion":  {strings.TrimSpace(assertion)},
	}
	// A grant that asks no scope is answered with the application's whole declared
	// list (RFC 6749 §3.3), Factory scopes included, so none is sent without one.
	asked := strings.Fields(scope)
	if len(asked) == 0 {
		return nil, errors.New("secret: iam token: no scope asked")
	}
	form.Set("scope", strings.Join(asked, " "))
	if resource = strings.TrimSpace(resource); resource != "" {
		form.Set("resource", resource)
	}
	base, err := resolveEndpoint(iamVar, iamHost)
	if err != nil {
		return nil, fmt.Errorf("secret: iam token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+tokenRoute, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("secret: iam token: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := exchange.Do(req)
	if err != nil {
		return nil, fmt.Errorf("secret: iam token: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("secret: iam token: status %d", resp.StatusCode)
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Scope       string `json:"scope"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("secret: iam token: %w", err)
	}
	if answer.AccessToken == "" {
		// IAM may answer 200 with {"error":...}; no token is an auth failure
		// whatever the status said.
		return nil, errors.New("secret: iam token: the answer carried no access_token")
	}
	granted := strings.Fields(answer.Scope)
	for _, s := range asked {
		if !slices.Contains(granted, s) {
			return nil, fmt.Errorf("%w: %s", ErrScope, s)
		}
	}
	return &oauth2.Token{AccessToken: answer.AccessToken, TokenType: "Bearer", Expiry: time.Now().Add(time.Duration(answer.ExpiresIn) * time.Second)}, nil
}

// read GETs one value.
//
// It returns the HTTP status alongside the error so Boot can tell an expired
// bearer (401, worth one more login) from a secret that is not there (404,
// worth nothing but naming it).
func read(ctx context.Context, bearer, path, key string) (string, int, error) {
	env := env.Or(envVar, envDefault)
	base, err := resolveEndpoint(kmsVar, kmsHost)
	if err != nil {
		return "", 0, fmt.Errorf("secret: read %s/%s: %w", path, key, err)
	}
	addr := base + "/v1/kms/secrets/" + escape(path) + "/" + url.PathEscape(key) +
		"?env=" + url.QueryEscape(env)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return "", 0, fmt.Errorf("secret: read %s/%s: %w", path, key, err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/json")

	resp, err := exchange.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("secret: read %s/%s: %w", path, key, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound:
		return "", resp.StatusCode, fmt.Errorf("secret: %s/%s is not in kms under env %s", path, key, env)
	default:
		return "", resp.StatusCode, fmt.Errorf("secret: read %s/%s: status %d", path, key, resp.StatusCode)
	}
	var answer struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", resp.StatusCode, fmt.Errorf("secret: read %s/%s: %w", path, key, err)
	}
	return answer.Value, resp.StatusCode, nil
}

// name reports whether key addresses one secret rather than a place.
//
// A key is a bare name: no separator, and neither of the two names that mean a
// directory. That is what the address wants anyway — the subpath is the path's
// half — and it is also what makes `cloud secret fetch` safe by construction,
// since a name that cannot hold a separator or a `..` cannot write outside the
// directory it was given.
func name(key string) bool {
	switch key {
	case "", ".", "..":
		return false
	}
	return key == strings.TrimSpace(key) && !strings.ContainsAny(key, `/\`)
}

// host reads a base URL out of the environment without its trailing slash, so
// the routes below compose by concatenation and never produce a double slash.
func host(key, def string) string {
	return strings.TrimRight(strings.TrimSpace(env.Or(key, def)), "/")
}

// resolveEndpoint returns the validated base URL for key (defaulting to def).
//
// Supported transports are Pure-PQ ZAP (zap+pq://, zap+native+pq://, zap://,
// etc. routed through sdk/zt's PurePQZAPTransport) and https://. Plaintext
// http:// is refused fail-closed on non-loopback hosts by default, and always
// refused on non-loopback hosts when HANZO_ZAP_REQUIRE_PQ=true. Loopback
// http:// (127.0.0.1, localhost, ::1) and HANZO_DEV=1 laptop development remain
// supported unless HANZO_ZAP_REQUIRE_PQ=true blocks non-loopback plaintext.
func resolveEndpoint(envKey, def string) (string, error) {
	raw := host(envKey, def)
	if raw == "" {
		return "", fmt.Errorf("%w: %s is empty", ErrInsecureEndpoint, envKey)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("%w: %s=%q must include scheme and host", ErrInsecureEndpoint, envKey, raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if cloudzt.IsZapHTTPScheme(scheme) {
		return "", fmt.Errorf("%w: %w: %s=%q", ErrInsecureEndpoint, cloudzt.ErrZapHTTPForbidden, envKey, u.Redacted())
	}
	switch scheme {
	case "zap+plain", "zap+insecure", "zap+tls":
		return "", fmt.Errorf("%w: %s=%q refuses plaintext/classical ZAP scheme %q (use zap+pq:// or zap+native+pq://)",
			ErrInsecureEndpoint, envKey, u.Redacted(), u.Scheme)
	case "https":
		return raw, nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return raw, nil
		}
		if cloudzt.RequirePQ() {
			return "", fmt.Errorf("%w: %w: %s=%q refuses plaintext http:// when %s=true (use zap+pq://, zap+native+pq://, or https://)",
				cloudzt.ErrPQRequired, ErrInsecureEndpoint, envKey, u.Redacted(), cloudzt.RequirePQEnv)
		}
		if env.Or(devVar, "") == "1" {
			return raw, nil
		}
		return "", fmt.Errorf("%w: %s=%q refuses non-loopback plaintext http:// (use zap+pq://, zap+native+pq://, or https://)",
			ErrInsecureEndpoint, envKey, u.Redacted())
	default:
		if cloudzt.IsZAPScheme(scheme) {
			return raw, nil
		}
		return "", fmt.Errorf("%w: %s=%q uses unsupported scheme %q (use zap+pq://, zap+native+pq://, or https://)",
			ErrInsecureEndpoint, envKey, u.Redacted(), u.Scheme)
	}
}

func isLoopbackHost(h string) bool {
	h = strings.ToLower(strings.Trim(strings.TrimSpace(h), "[]"))
	if h == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.IsLoopback()
	}
	return false
}

// escape percent-encodes a `/`-separated path one segment at a time, so the
// separators survive as separators and everything else is data.
func escape(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}
