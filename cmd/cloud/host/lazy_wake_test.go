// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/plane"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type lazyWakePingIn struct {
	Who string `json:"who" zap:"@0"`
}

type lazyWakePingOut struct {
	Reply string `json:"reply" zap:"@0"`
}

func TestEndpointConfigDisablesZipOpenAPI(t *testing.T) {
	cfg := endpointConfig()
	if !cfg.OpenAPI.Disabled {
		t.Fatal("endpointConfig().OpenAPI.Disabled = false, want true (host serves /v1/openapi.json and /.well-known/openapi.json via openapi.UseFleet)")
	}
	if !cfg.MCP.Disabled {
		t.Fatal("endpointConfig().MCP.Disabled = false, want true")
	}
}

func TestHostStartWakesLazyEmbeddedPluginAndHotIncludesPlaneOps(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	cloud.ResetPlane()
	t.Cleanup(cloud.ResetPlane)

	routesApp := zip.New(zip.Config{
		AppName:               "lazy-routes",
		Logger:                luxlog.New("test"),
		DisableStartupMessage: true,
		MCP:                   zip.MCPConfig{Disabled: true},
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
	})

	var mountCalls atomic.Int32
	spec := cloud.Plugin{
		Name:  "lazystart",
		Price: cloud.Free,
		Lazy:  true,
		Use: func(r cloud.Router, _ cloud.Deps) error {
			mountCalls.Add(1)
			cloud.Plane().Post("/lazystart/ping", func(_ context.Context, in *lazyWakePingIn) (*lazyWakePingOut, error) {
				return &lazyWakePingOut{Reply: "hi:" + in.Who}, nil
			}, zip.WithOperationID("lazystart_ping"))
			r.Group("/v1/lazystart").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}

	if _, err := cloud.UseAllWithStats(routesApp, []cloud.Plugin{spec}, &cloud.Config{Enable: []string{"lazystart"}}, cloud.Deps{}); err != nil {
		t.Fatalf("UseAllWithStats: %v", err)
	}
	if err := routesApp.Build(); err != nil {
		t.Fatalf("routesApp.Build: %v", err)
	}
	stopPlane, err := cloud.ServePlanes([]string{"lazystart"}, luxlog.New("test"))
	if err != nil {
		t.Fatalf("ServePlanes: %v", err)
	}
	t.Cleanup(func() {
		_ = stopPlane()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = routesApp.ShutdownWithContext(ctx)
	})

	hostApp := zip.New(endpointConfig())
	serveWakeWithEmbedded(hostApp, nil, map[string]bool{"lazystart": true})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hostApp.ShutdownWithContext(ctx)
	})

	if got := mountCalls.Load(); got != 0 {
		t.Fatalf("lazystart mounted before HostStart (%d)", got)
	}

	conn, err := zip.Dial(zip.SocketPath(plane.HostApp))
	if err != nil {
		t.Fatalf("dial host wake socket: %v", err)
	}
	defer func() { _ = conn.Close() }()

	started, err := zip.Call[plane.StartIn, plane.Started](
		context.Background(), conn, plane.HostStart, &plane.StartIn{App: "lazystart"},
	)
	if err != nil {
		t.Fatalf("HostStart(lazystart): %v", err)
	}
	if !started.Known || started.Addr != zip.SocketPath("lazystart") {
		t.Fatalf("HostStart(lazystart) = %+v, want Known=true Addr=%q", started, zip.SocketPath("lazystart"))
	}
	if got := mountCalls.Load(); got != 1 {
		t.Fatalf("after HostStart: mountCalls = %d, want 1", got)
	}

	out, err := zip.Here[lazyWakePingIn, lazyWakePingOut](
		context.Background(), zip.Serving("lazystart"), "lazystart_ping", &lazyWakePingIn{Who: "wake"},
	)
	if err != nil {
		t.Fatalf("zip.Here(lazystart_ping) after HostStart: %v", err)
	}
	if out == nil || out.Reply != "hi:wake" {
		t.Fatalf("zip.Here(lazystart_ping) = %+v, want hi:wake", out)
	}
}
