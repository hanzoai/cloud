package client_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	zapmcp "zap-proto.io/mcp"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/kit"
)

func TestRegisterEdgeSeparatesEdgeFromPlane(t *testing.T) {
	// Simulate an embedded subsystem where zip.Serving("emb") is the internal
	// plane app (hosting manifest.MCPPath) while client.ServingEdge("emb") is
	// the edge app (hosting /mcp with edge identity sanitization).
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	planeApp := zip.New(zip.Config{AppName: "emb", DisableStartupMessage: true})
	planeApp.Raw(http.MethodPost, manifest.MCPPath, func(c *zip.Ctx) error {
		b, err := zapmcp.Marshal(&zapmcp.Frame{
			Kind:   zapmcp.Response,
			Result: []byte(`{"surface":"plane"}`),
		})
		if err != nil {
			return err
		}
		c.SetHeader("Content-Type", zip.CallContentType)
		return c.Bytes(http.StatusOK, b)
	})
	sock := zip.SocketPath("emb")
	go func() { _ = planeApp.Listen(sock) }()
	t.Cleanup(func() { _ = planeApp.Shutdown() })
	deadline := time.Now().Add(5 * time.Second)
	for zip.Serving("emb") == nil {
		if time.Now().After(deadline) {
			t.Fatalf("emb never bound %s", sock)
		}
		time.Sleep(10 * time.Millisecond)
	}

	edgeApp := zip.New(zip.Config{AppName: "emb-edge", DisableStartupMessage: true})
	var sawSanitize bool
	edgeApp.Use(zip.H(func(c *zip.Ctx) error {
		if c.Path() == manifest.FrameworkMCPPath {
			sawSanitize = true
		}
		return c.Next()
	}))
	edgeApp.Get("/v1/emb/ping", func(context.Context, *struct{}) (*struct {
		Surface string `json:"surface"`
	}, error) {
		return &struct {
			Surface string `json:"surface"`
		}{Surface: "edge"}, nil
	}, zip.WithOperationID("embEdgePing"))
	if err := edgeApp.Build(); err != nil {
		t.Fatalf("edge Build: %v", err)
	}

	unreg := client.RegisterEdge("emb", edgeApp)
	t.Cleanup(unreg)

	if got := client.ServingEdge("emb"); got != edgeApp {
		t.Fatalf("ServingEdge(emb) = %p, want %p", got, edgeApp)
	}

	// Edge hop (/mcp) MUST hit edgeApp, never planeApp.
	req := toolsList()
	defer fasthttp.ReleaseRequest(req)
	edgeAt := func(string) (string, string, error) { return "/nonexistent.sock", manifest.FrameworkMCPPath, nil }
	edgeAns := client.Ask(context.Background(), edgeAt, []string{"emb"}, req)[0]
	if edgeAns.Err != nil {
		t.Fatalf("edge ask failed: %v", edgeAns.Err)
	}
	if !sawSanitize {
		t.Fatal("edge hop did not traverse edgeApp middleware")
	}
	if !strings.Contains(string(edgeAns.Body), "embEdgePing") {
		t.Fatalf("edge hop did not hit edgeApp tools, got: %s", edgeAns.Body)
	}

	// Internal plane hop (manifest.MCPPath) MUST hit planeApp (zip.Serving).
	planeAt := func(string) (string, string, error) { return "/nonexistent.sock", manifest.MCPPath, nil }
	planeAns := client.Ask(context.Background(), planeAt, []string{"emb"}, req)[0]
	if planeAns.Err != nil {
		t.Fatalf("plane ask failed: %v", planeAns.Err)
	}
	if !strings.Contains(string(planeAns.Body), `"surface":"plane"`) {
		t.Fatalf("plane hop did not hit planeApp, got: %s", planeAns.Body)
	}

	unreg()
	if got := client.ServingEdge("emb"); got != nil {
		t.Fatalf("after unregister, ServingEdge(emb) = %p, want nil", got)
	}
}

func TestRegisterEdgeLazyDefersBuildUntilReady(t *testing.T) {
	edgeApp := zip.New(zip.Config{AppName: "lazy-emb", DisableStartupMessage: true})
	edgeApp.Get("/v1/lazy/ping", func(context.Context, *struct{}) (*struct {
		OK bool `json:"ok"`
	}, error) {
		return &struct {
			OK bool `json:"ok"`
		}{OK: true}, nil
	}, zip.WithOperationID("lazyPing"))

	var (
		once   sync.Once
		builds atomic.Int32
		err    error
	)
	unreg := client.RegisterEdgeLazy("lazy-emb", edgeApp, func() error {
		once.Do(func() {
			builds.Add(1)
			err = edgeApp.Build()
		})
		return err
	})
	t.Cleanup(unreg)

	// ServingEdge must not trigger the deferred build.
	if got := client.ServingEdge("lazy-emb"); got != edgeApp {
		t.Fatalf("ServingEdge(lazy-emb) = %p, want %p", got, edgeApp)
	}
	if builds.Load() != 0 {
		t.Fatalf("ServingEdge triggered build (%d calls), want 0", builds.Load())
	}

	// Concurrent ServingEdgeReady + Ask calls must trigger Build exactly once and serve /mcp.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, gerr := client.ServingEdgeReady("lazy-emb")
			if gerr != nil || got != edgeApp {
				t.Errorf("ServingEdgeReady = (%p, %v), want (%p, nil)", got, gerr, edgeApp)
			}
		}()
	}
	wg.Wait()
	if builds.Load() != 1 {
		t.Fatalf("builds = %d, want 1", builds.Load())
	}

	req := toolsList()
	defer fasthttp.ReleaseRequest(req)
	edgeAt := func(string) (string, string, error) { return "/nonexistent.sock", manifest.FrameworkMCPPath, nil }
	ans := client.Ask(context.Background(), edgeAt, []string{"lazy-emb"}, req)[0]
	if ans.Err != nil {
		t.Fatalf("lazy edge ask failed: %v", ans.Err)
	}
	if !strings.Contains(string(ans.Body), "lazyPing") {
		t.Fatalf("lazy edge ask body = %s, want lazyPing", ans.Body)
	}
}
