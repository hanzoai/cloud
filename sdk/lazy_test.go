// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/plane"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestLazySlotHealthDoesNotWakeAndHTTPWakesOnce(t *testing.T) {
	app := zip.New(zip.Config{
		AppName:               "test-lazy-http",
		Logger:                luxlog.Default(),
		DisableStartupMessage: true,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})

	var mountCalls atomic.Int32
	var shutdownCalls atomic.Int32
	spec := Plugin{
		Name:  "lazydemo",
		Price: Free,
		Lazy:  true,
		Use: func(r Router, _ Deps) error {
			mountCalls.Add(1)
			r.Group("/v1/lazydemo").Raw(http.MethodGet, "/ping", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"pong": "ok"})
			})
			return nil
		},
		Shutdown: func(context.Context) error {
			shutdownCalls.Add(1)
			return nil
		},
	}

	stats, err := UseAllWithStats(app, []Plugin{spec}, &Config{Enable: []string{"lazydemo"}}, Deps{})
	if err != nil {
		t.Fatalf("UseAllWithStats: %v", err)
	}
	if stats.Lazy != 1 {
		t.Fatalf("stats.Lazy = %d, want 1", stats.Lazy)
	}
	if got := mountCalls.Load(); got != 0 {
		t.Fatalf("spec.Use called %d times at boot, want 0", got)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}

	// 1. Health check answers 200 ok WITHOUT waking the lazy plugin.
	hresp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/lazydemo/health", nil))
	if err != nil {
		t.Fatalf("GET /v1/lazydemo/health: %v", err)
	}
	hbody, _ := io.ReadAll(hresp.Body)
	_ = hresp.Body.Close()
	if hresp.StatusCode != http.StatusOK || !strings.Contains(string(hbody), `"status":"ok"`) {
		t.Fatalf("GET /v1/lazydemo/health = %d %s, want 200 status ok", hresp.StatusCode, hbody)
	}
	if got := mountCalls.Load(); got != 0 {
		t.Fatalf("health probe woke lazy plugin (%d mounts), want 0", got)
	}

	// 2. First real HTTP request wakes the plugin and serves the live handler.
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/lazydemo/ping", nil))
	if err != nil {
		t.Fatalf("GET /v1/lazydemo/ping: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"pong":"ok"`) {
		t.Fatalf("GET /v1/lazydemo/ping = %d %s, want 200 pong ok", resp.StatusCode, body)
	}
	if got := mountCalls.Load(); got != 1 {
		t.Fatalf("after first HTTP hit: mountCalls = %d, want 1", got)
	}

	// 3. Subsequent HTTP request takes the atomic live fast path without remounting.
	resp2, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/lazydemo/ping", nil))
	if err != nil {
		t.Fatalf("second GET /v1/lazydemo/ping: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second GET /v1/lazydemo/ping = %d, want 200", resp2.StatusCode)
	}
	if got := mountCalls.Load(); got != 1 {
		t.Fatalf("after second HTTP hit: mountCalls = %d, want 1", got)
	}

	// 4. Host shutdown tears down the woken plugin once and clears the slot.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := app.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("ShutdownWithContext: %v", err)
	}
	if got := shutdownCalls.Load(); got != 1 {
		t.Fatalf("shutdownCalls = %d, want 1", got)
	}
	if IsLazy("lazydemo") {
		t.Fatal("IsLazy(lazydemo) still true after shutdown")
	}
}

func TestLazySlotConcurrentWakeSingleFlight(t *testing.T) {
	app := zip.New(zip.Config{
		AppName:               "test-lazy-singleflight",
		Logger:                luxlog.Default(),
		DisableStartupMessage: true,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})

	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var mountCalls atomic.Int32
	spec := Plugin{
		Name:  "lazyflight",
		Price: Free,
		Lazy:  true,
		Use: func(r Router, _ Deps) error {
			mountCalls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			r.Group("/v1/lazyflight").Raw(http.MethodGet, "/item", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}

	if _, err := UseAllWithStats(app, []Plugin{spec}, &Config{Enable: []string{"lazyflight"}}, Deps{}); err != nil {
		t.Fatalf("UseAllWithStats: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
	})

	const n = 16
	start := make(chan struct{})
	codes := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/lazyflight/item", nil), zip.TestConfig{Timeout: 10 * time.Second})
			if err != nil {
				errs[i] = err
				return
			}
			codes[i] = resp.StatusCode
			_ = resp.Body.Close()
		}(i)
	}
	close(start)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first wake to enter spec.Use")
	}
	close(release)
	wg.Wait()

	for i := range n {
		if errs[i] != nil {
			t.Fatalf("request %d error: %v", i, errs[i])
		}
		if codes[i] != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, codes[i])
		}
	}
	if got := mountCalls.Load(); got != 1 {
		t.Fatalf("concurrent wake ran spec.Use %d times, want 1", got)
	}
}

type lazyEchoIn struct {
	Msg string `json:"msg" zap:"@0"`
}

type lazyEchoOut struct {
	Msg string `json:"msg" zap:"@0"`
}

func TestLazySlotPlaneWakeHotIncludesOps(t *testing.T) {
	ResetPlane()
	t.Cleanup(ResetPlane)
	dir, err := os.MkdirTemp("/tmp", "hz-lazy-plane-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("ZIP_RUNTIME_DIR", dir)

	app := zip.New(zip.Config{
		AppName:               "test-lazy-plane",
		Logger:                luxlog.Default(),
		DisableStartupMessage: true,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})

	var mountCalls atomic.Int32
	spec := Plugin{
		Name:  "lazyplane",
		Price: Free,
		Lazy:  true,
		Use: func(r Router, _ Deps) error {
			mountCalls.Add(1)
			Plane().Post("/lazyplane/echo", func(_ context.Context, in *lazyEchoIn) (*lazyEchoOut, error) {
				return &lazyEchoOut{Msg: "echo:" + in.Msg}, nil
			}, zip.WithOperationID("lazyplane_echo"))
			r.Group("/v1/lazyplane").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}

	if _, err := UseAllWithStats(app, []Plugin{spec}, &Config{Enable: []string{"lazyplane"}}, Deps{}); err != nil {
		t.Fatalf("UseAllWithStats: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
	})

	stop, err := ServePlane("lazyplane", nil)
	if err != nil {
		t.Fatalf("ServePlane: %v", err)
	}
	t.Cleanup(func() { _ = stop() })

	if got := mountCalls.Load(); got != 0 {
		t.Fatalf("lazyplane mounted before first plane call (%d)", got)
	}

	out, err := plane.Call[lazyEchoIn, lazyEchoOut](context.Background(), "lazyplane", "lazyplane_echo", &lazyEchoIn{Msg: "hello"})
	if err != nil {
		t.Fatalf("plane.Call(lazyplane_echo): %v", err)
	}
	if out == nil || out.Msg != "echo:hello" {
		t.Fatalf("plane.Call reply = %+v, want echo:hello", out)
	}
	if got := mountCalls.Load(); got != 1 {
		t.Fatalf("after plane.Call: mountCalls = %d, want 1", got)
	}
}

func TestLazySlotShutdownWithoutWakeSkipsPluginShutdown(t *testing.T) {
	app := zip.New(zip.Config{
		AppName:               "test-lazy-cold-shutdown",
		Logger:                luxlog.Default(),
		DisableStartupMessage: true,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})

	var mountCalls, shutdownCalls atomic.Int32
	spec := Plugin{
		Name:  "lazycold",
		Price: Free,
		Lazy:  true,
		Use: func(r Router, _ Deps) error {
			mountCalls.Add(1)
			r.Group("/v1/lazycold").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
		Shutdown: func(context.Context) error {
			shutdownCalls.Add(1)
			return nil
		},
	}

	if _, err := UseAllWithStats(app, []Plugin{spec}, &Config{Enable: []string{"lazycold"}}, Deps{}); err != nil {
		t.Fatalf("UseAllWithStats: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := app.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("ShutdownWithContext: %v", err)
	}
	if mountCalls.Load() != 0 || shutdownCalls.Load() != 0 {
		t.Fatalf("cold shutdown: mounts=%d shutdowns=%d, want 0/0", mountCalls.Load(), shutdownCalls.Load())
	}
}
