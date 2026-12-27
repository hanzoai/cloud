package full_test

// The routes a schedule may name (sdk/route.go), against the composed Cloud: an
// operation serves each, and a plain member's delegated token naming it gets
// past identity to whatever answers there.

import (
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/cmd/cloud/full"
	_ "hanzo.ai/cloud/internal/host"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/oidctest"
)

const issuer = "https://hanzo.id"

// composed is the Cloud with every app that serves a schedulable route, behind
// the production chain, and a signer for a member's delegated token.
func composed(t *testing.T) (*zip.App, func(scope string) string) {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	jwk := func(kid string) []byte {
		b, _ := json.Marshal(map[string]any{"keys": []any{authz.PublicJWK(kid, key.PublicKey())}})
		return b
	}
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/iam/oauth/delegation/keys":
			_, _ = w.Write(jwk("cert-delegation"))
		case "/v1/iam/oauth/introspect":
			_, _ = w.Write([]byte(`{"active":true}`))
		case "/v1/iam/applications/admin/hanzo-cloud":
			_, _ = w.Write([]byte(`{"name":"hanzo-cloud","cert":"cert-hanzo"}`))
		case "/v1/iam/certs/admin/cert-hanzo":
			_, _ = w.Write([]byte(`{"name":"cert-hanzo","certificate":"-----BEGIN CERTIFICATE-----\nunused\n-----END CERTIFICATE-----"}`))
		case "/jwks":
			_, _ = w.Write(jwk("test-key"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(iam.Close)

	for name, value := range map[string]string{
		"IAM_URL": iam.URL, "IAM_CLIENT_ID": "hanzo-cloud", "IAM_CLIENT_SECRET": "cloud-secret",
		"CLOUD_BRAND": "hanzo", "IAM_APP_NAME": "hanzo-cloud", "CLOUD_DATA_DIR": t.TempDir(), "ZIP_RUNTIME_DIR": kit.Sockets(t),
		"CLOUD_PUBSUB_URL": "nats://127.0.0.1:1", "O11Y_PROBES": "false",
		"CLOUD_KMS_MASTER_KEY_REF": base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
	} {
		t.Setenv(name, value)
	}
	cfg := cloud.LoadConfig()
	cfg.IAMIssuer, cfg.Discovery = issuer, oidctest.Discovery(issuer)
	cfg.DiscoveryClient = oidctest.Client(issuer, iam.URL+"/jwks")

	serving := map[string]bool{}
	for _, r := range cloud.Scheduled() {
		serving[strings.Split(r.Path, "/")[2]] = true
	}
	// The model routes are one app, mounted over /v1.
	for _, p := range []string{"chat", "decisions", "images", "audio", "videos"} {
		delete(serving, p)
	}
	serving["ai"] = true
	// Folded commercial email and telephony are served by notify.
	delete(serving, "email")
	delete(serving, "tel")
	serving["notify"] = true
	var specs []cloud.Plugin
	full.Register(func(p cloud.Plugin) {
		if serving[p.Name] {
			specs = append(specs, p)
			delete(serving, p.Name)
		}
	})
	if len(serving) != 0 {
		t.Fatalf("no app of this repository is named %v", serving)
	}

	deps := cloud.BuildDeps(cfg)
	app := cloud.App("cloud", cfg, deps, nil)
	if err := cloud.UseAll(app, specs, cfg, deps); err != nil {
		t.Fatalf("compose: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, p := range specs {
			if p.Shutdown != nil {
				_ = p.Shutdown(ctx)
			}
		}
		_ = app.ShutdownWithContext(ctx)
	})

	return app, func(scope string) string {
		now := time.Now()
		tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, struct {
			authz.Claims
			Act map[string]string `json:"act"`
		}{authz.Claims{
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer: issuer, Subject: "9b1d0a2e-alice", Audience: jwt.ClaimStrings{"https://api.hanzo.ai"},
				IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
			},
			Scope: scope, Owner: "acme", Organization: "acme", Name: "alice", PreferredUsername: "alice",
			TokenType: "access-token", Orgs: []authz.Membership{{Org: "acme", Role: "member"}},
		}, map[string]string{"sub": "admin/hanzo-cloud", "owner": "admin", "name": "hanzo-cloud"}})
		tok.Header["kid"] = "cert-delegation"
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
}

// served reports whether the composition states r: an operation of its document,
// or a route it declares at that address. A relay over a whole prefix states
// neither.
func served(paths map[string]map[string]any, r cloud.Route) bool {
	want := strings.Split(r.Path, "/")
	for path, methods := range paths {
		if _, ok := methods[strings.ToLower(r.Method)]; !ok {
			continue
		}
		if slices.EqualFunc(want, strings.Split(path, "/"), func(w, got string) bool {
			if w == "*" {
				return strings.HasPrefix(got, "{")
			}
			return w == got
		}) {
			return true
		}
	}
	return false
}

func TestASchedulableRouteIsServedAndAdmitsAMember(t *testing.T) {
	app, delegated := composed(t)
	doc, err := json.Marshal(app.OpenAPISpec())
	if err != nil {
		t.Fatal(err)
	}
	var spec struct{ Paths map[string]map[string]any }
	if err := json.Unmarshal(doc, &spec); err != nil {
		t.Fatal(err)
	}
	paths := spec.Paths
	for _, route := range app.Routes() {
		if paths[route.Pattern] == nil {
			paths[route.Pattern] = map[string]any{}
		}
		paths[route.Pattern][strings.ToLower(route.Method)] = true
	}

	send := func(r cloud.Route, token string) (int, string) {
		req := httptest.NewRequest(r.Method, strings.ReplaceAll(r.Path, "*", "leads"), strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s: %v", r, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return resp.StatusCode, string(body)
	}

	for _, r := range cloud.Scheduled() {
		t.Run(r.String(), func(t *testing.T) {
			if !served(paths, r) {
				t.Error("no operation of the composed Cloud serves it")
			}
			token := delegated("ai:inference route:" + r.Method + ":" + strings.ReplaceAll(r.Path, "*", "leads"))
			code, body := send(r, token)
			if code == http.StatusUnauthorized || code == http.StatusForbidden || code >= http.StatusInternalServerError {
				t.Errorf("a member's delegated token naming it = %d %s", code, body)
			}
		})
	}
}
