package projects

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/kmstest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
)

type stubEdge struct {
	token  string
	zone   string
	mu     sync.Mutex
	purged [][]string
}

func (e *stubEdge) Name() string     { return "cloudflare" }
func (e *stubEdge) Reach() []string  { return []string{"hanzo.app", "hanzo.ai"} }
func (e *stubEdge) Configured() bool { return e.token != "" }
func (e *stubEdge) EnsureVerbatim(context.Context) {
}
func (e *stubEdge) PurgeTags(_ context.Context, tags ...string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.purged = append(e.purged, append([]string(nil), tags...))
	return nil
}
func (e *stubEdge) PurgePrefixes(context.Context, ...string) error { return nil }

func stubProviderTokenFor(t *testing.T, fn func(context.Context, string, string, string) ([]byte, error)) {
	t.Helper()
	prev := providerTokenFor
	providerTokenFor = fn
	t.Cleanup(func() { providerTokenFor = prev })
}

// TestEdgeResolvesViaSplitPluginKMSPeer proves that in split-plugin mode
// (provider.mounted == nil inside plugin/project), newEdge resolves the sealed
// Cloudflare integration token through deps.KMS (cloud.KMSPeer over the real
// ZAP unix socket), always acting as edgeOrg even when called from another
// tenant's context.
func TestEdgeResolvesViaSplitPluginKMSPeer(t *testing.T) {
	t.Setenv("CF_API_TOKEN", "")
	t.Setenv("CF_ZONE_ID", "")
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))

	stubProviderTokenFor(t, func(context.Context, string, string, string) ([]byte, error) {
		return nil, errors.New("integrations: not mounted")
	})

	var mu sync.Mutex
	var gotRef, gotOrg string
	kmsApp := zip.New(zip.Config{AppName: "kms", Logger: luxlog.New("test")})
	kmsApp.Post("/kms/get", func(ctx context.Context, in *client.SecretIn) (*client.Secret, error) {
		mu.Lock()
		gotRef = in.Ref
		gotOrg = cloud.Who(ctx).Org
		mu.Unlock()
		if in.Ref != edgeTokenRef {
			return nil, zip.ErrNotFound("unexpected ref")
		}
		if cloud.Who(ctx).Org != edgeOrg {
			return nil, zip.ErrForbidden("wrong acting org")
		}
		return &client.Secret{Value: []byte("  cf-peer-token-123  ")}, nil
	}, zip.WithOperationID(client.KMSGet))
	go func() { _ = kmsApp.Listen(zip.SocketPath("kms")) }()
	t.Cleanup(func() { _ = kmsApp.Shutdown() })
	waitForSocket(t, "kms")

	// Pass a foreign tenant context to verify resolveEdgeToken isolates the
	// KMS peer call onto edgeOrg rather than leaking the caller's org.
	foreignCtx := cloud.For(context.Background(), "acme")
	edge := newEdge(foreignCtx, cloud.KMSPeer{}, luxlog.New("test"))

	mu.Lock()
	ref, org := gotRef, gotOrg
	mu.Unlock()
	if ref != edgeTokenRef {
		t.Fatalf("KMS peer ref = %q, want %q", ref, edgeTokenRef)
	}
	if org != edgeOrg {
		t.Fatalf("KMS peer acting org = %q, want %q", org, edgeOrg)
	}
	if !edge.Configured() {
		t.Fatal("edge.Configured() = false, want true via KMSPeer")
	}

	o := ops{s: serviceWithEdge(t, edge)}
	st, err := o.edge(foreignCtx, nil)
	if err != nil {
		t.Fatalf("ops.edge: %v", err)
	}
	if st.Status != "ok" || !st.Configured || st.StatusCode() != http.StatusOK {
		t.Fatalf("ops.edge = %+v (code %d), want 200 ok configured=true", st, st.StatusCode())
	}
}

func waitForSocket(t *testing.T, app string) {
	t.Helper()
	for range 200 {
		if c, err := net.Dial("unix", zip.SocketPath(app)); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never began listening", zip.SocketPath(app))
}

// TestEdgeLazyRecoversWhenStartupBeatsKMS proves that when startup beats KMS
// readiness, the edge does not permanently lock into configured=false: retries
// are bounded while unconfigured, recover once KMS serves the token, and stop
// querying KMS once configured.
func TestEdgeLazyRecoversWhenStartupBeatsKMS(t *testing.T) {
	t.Setenv("CF_API_TOKEN", "")
	t.Setenv("CF_ZONE_ID", "zone-pinned")

	stubProviderTokenFor(t, func(context.Context, string, string, string) ([]byte, error) {
		return nil, errors.New("integrations: not mounted")
	})

	store := kmstest.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var built *stubEdge
	l := newLazyEdge(
		context.Background(),
		"zone-pinned",
		luxlog.New("test"),
		func(ctx context.Context) (string, string) { return resolveEdgeToken(ctx, store) },
		func(tok, zone string) sites.Edge {
			e := &stubEdge{token: tok, zone: zone}
			if tok != "" {
				built = e
			}
			return e
		},
	)
	l.now = func() time.Time { return now }
	l.lastTry = now

	if l.Configured() {
		t.Fatal("initial Configured() = true, want false before KMS has token")
	}
	if got := store.Reads(); got != 1 {
		t.Fatalf("initial KMS reads = %d, want 1", got)
	}

	// Repeated checks inside edgeRetryInterval must NOT spam KMS.
	o := ops{s: serviceWithEdge(t, l)}
	for i := 0; i < 5; i++ {
		now = now.Add(time.Second)
		st, err := o.edge(context.Background(), nil)
		if err != nil {
			t.Fatalf("ops.edge: %v", err)
		}
		if st.Configured || st.StatusCode() != http.StatusServiceUnavailable {
			t.Fatalf("call %d: got configured=%v code=%d, want false / 503", i, st.Configured, st.StatusCode())
		}
	}
	if got := store.Reads(); got != 1 {
		t.Fatalf("KMS reads within retry window = %d, want 1 (bounded)", got)
	}

	// KMS becomes ready and holds the Cloudflare integration token.
	if err := store.PutSecret(cloud.For(context.Background(), edgeOrg), edgeTokenRef, []byte("cf-late-token")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}

	// Still inside the retry window: bounded, no check yet.
	if l.Configured() {
		t.Fatal("Configured() recovered before retry interval elapsed")
	}
	if got := store.Reads(); got != 1 {
		t.Fatalf("KMS reads before retry window elapsed = %d, want 1", got)
	}

	// Advance past edgeRetryInterval: recovers cleanly.
	now = now.Add(edgeRetryInterval)
	st, err := o.edge(context.Background(), nil)
	if err != nil {
		t.Fatalf("ops.edge after recovery: %v", err)
	}
	if !st.Configured || st.Status != "ok" || st.StatusCode() != http.StatusOK {
		t.Fatalf("ops.edge after recovery = %+v (code %d), want 200 ok configured=true", st, st.StatusCode())
	}
	if got := store.Reads(); got != 2 {
		t.Fatalf("KMS reads after recovery = %d, want 2", got)
	}
	if built == nil || built.token != "cf-late-token" || built.zone != "zone-pinned" {
		t.Fatalf("built edge = %+v, want token=cf-late-token zone=zone-pinned", built)
	}

	// Subsequent calls (even long after retryInterval) hit the cached configured
	// edge without querying KMS again, and purges reach the recovered edge.
	now = now.Add(10 * edgeRetryInterval)
	if !l.Configured() {
		t.Fatal("Configured() = false after recovery")
	}
	if err := l.PurgeTags(context.Background(), "site-hanzo-demo"); err != nil {
		t.Fatalf("PurgeTags: %v", err)
	}
	if got := store.Reads(); got != 2 {
		t.Fatalf("KMS reads after configured = %d, want 2 (no further lookups)", got)
	}
	if len(built.purged) != 1 || len(built.purged[0]) != 1 || built.purged[0][0] != "site-hanzo-demo" {
		t.Fatalf("purged tags = %v, want [[site-hanzo-demo]]", built.purged)
	}
}

// TestEdgeCoResidentProviderAndEnvFallbacks verifies the full precedence order:
// KMS > co-resident provider.TokenFor > CF_API_TOKEN env > fail-soft unconfigured.
func TestEdgeCoResidentProviderAndEnvFallbacks(t *testing.T) {
	t.Run("co-resident provider fallback when KMS has no secret", func(t *testing.T) {
		t.Setenv("CF_API_TOKEN", "env-should-lose")
		var called atomic.Int32
		stubProviderTokenFor(t, func(_ context.Context, org, prov, name string) ([]byte, error) {
			called.Add(1)
			if org != edgeOrg || prov != "cloudflare" || name != "api_token" {
				t.Errorf("provider.TokenFor(%q, %q, %q) unexpected", org, prov, name)
			}
			return []byte("cf-provider-token"), nil
		})

		tok, src := resolveEdgeToken(context.Background(), kmstest.New())
		if tok != "cf-provider-token" || src != "provider" {
			t.Fatalf("resolveEdgeToken = (%q, %q), want (cf-provider-token, provider)", tok, src)
		}
		if called.Load() != 1 {
			t.Fatalf("providerTokenFor calls = %d, want 1", called.Load())
		}
	})

	t.Run("KMS takes precedence over provider and env", func(t *testing.T) {
		t.Setenv("CF_API_TOKEN", "env-should-lose")
		stubProviderTokenFor(t, func(context.Context, string, string, string) ([]byte, error) {
			t.Error("providerTokenFor must not be called when KMS returned a token")
			return []byte("provider-should-lose"), nil
		})
		store := kmstest.New()
		if err := store.PutSecret(cloud.For(context.Background(), edgeOrg), edgeTokenRef, []byte("cf-kms-token")); err != nil {
			t.Fatalf("PutSecret: %v", err)
		}

		tok, src := resolveEdgeToken(context.Background(), store)
		if tok != "cf-kms-token" || src != "kms" {
			t.Fatalf("resolveEdgeToken = (%q, %q), want (cf-kms-token, kms)", tok, src)
		}
	})

	t.Run("CF_API_TOKEN env fallback when KMS and provider are unavailable", func(t *testing.T) {
		t.Setenv("CF_API_TOKEN", "cf-env-token")
		stubProviderTokenFor(t, func(context.Context, string, string, string) ([]byte, error) {
			return nil, errors.New("integrations: not mounted")
		})

		tok, src := resolveEdgeToken(context.Background(), nil)
		if tok != "cf-env-token" || src != "env" {
			t.Fatalf("resolveEdgeToken = (%q, %q), want (cf-env-token, env)", tok, src)
		}
		edge := newEdge(context.Background(), nil, luxlog.New("test"))
		if !edge.Configured() {
			t.Fatal("edge.Configured() = false with CF_API_TOKEN set")
		}
	})

	t.Run("fail soft when nothing is configured", func(t *testing.T) {
		t.Setenv("CF_API_TOKEN", "")
		stubProviderTokenFor(t, func(context.Context, string, string, string) ([]byte, error) {
			return nil, errors.New("integrations: not mounted")
		})

		edge := newEdge(context.Background(), nil, luxlog.New("test"))
		if edge.Configured() {
			t.Fatal("edge.Configured() = true, want false")
		}
		if edge.Name() != "cloudflare" {
			t.Fatalf("edge.Name() = %q, want cloudflare", edge.Name())
		}
		if err := edge.PurgeTags(context.Background(), "site-hanzo-noop"); err != nil {
			t.Fatalf("PurgeTags on unconfigured edge must be a no-op, got %v", err)
		}
	})
}
