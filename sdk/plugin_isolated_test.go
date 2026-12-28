// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/zip"
)

func TestUseAllIsolatedRootRunsConcurrentlyInSameWave(t *testing.T) {
	app := zip.New(zip.Config{AppName: "test-isolated", MCP: zip.MCPConfig{Disabled: true}})

	bothStarted := make(chan struct{})
	var started atomic.Int32
	signalAndWait := func() {
		if started.Add(1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
		case <-time.After(2 * time.Second):
			t.Errorf("plugins did not run concurrently in the same wave")
		}
	}

	var shutdownMu sync.Mutex
	var shutdownOrder []string
	recordShutdown := func(name string) ShutdownFunc {
		return func(context.Context) error {
			shutdownMu.Lock()
			shutdownOrder = append(shutdownOrder, name)
			shutdownMu.Unlock()
			return nil
		}
	}

	specs := []Plugin{
		{
			Name:     "alpha",
			Price:    Free,
			Isolated: true,
			Root: func(a *zip.App, _ Deps) error {
				signalAndWait()
				a.Raw(http.MethodGet, "/v1/alpha/ping", func(c *zip.Ctx) error {
					return c.JSON(http.StatusOK, map[string]string{"plugin": "alpha"})
				})
				return nil
			},
			Shutdown: recordShutdown("alpha"),
		},
		{
			Name:  "beta",
			Price: Free,
			Use: func(r Router, _ Deps) error {
				signalAndWait()
				r.Raw(http.MethodGet, "/v1/beta/ping", func(c *zip.Ctx) error {
					return c.JSON(http.StatusOK, map[string]string{"plugin": "beta"})
				})
				return nil
			},
			Shutdown: recordShutdown("beta"),
		},
	}

	stats, err := UseAllWithStats(app, specs, &Config{Enable: []string{"alpha", "beta"}}, Deps{})
	if err != nil {
		t.Fatalf("UseAllWithStats: %v", err)
	}
	if stats.Waves != 1 {
		t.Fatalf("Waves = %d, want 1 (isolated Root must share wave with regular Use)", stats.Waves)
	}
	if stats.Plugins != 2 {
		t.Fatalf("Plugins = %d, want 2", stats.Plugins)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}

	for _, path := range []string{"/v1/alpha/ping", "/v1/beta/ping"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
		}
	}

	if err := app.Shutdown(); err != nil {
		t.Fatalf("app.Shutdown: %v", err)
	}
	if len(shutdownOrder) != 2 || shutdownOrder[0] != "beta" || shutdownOrder[1] != "alpha" {
		t.Fatalf("LIFO shutdown order = %v, want [beta alpha]", shutdownOrder)
	}
}

func TestUseAllIsolatedRootErrorIsFatal(t *testing.T) {
	app := zip.New(zip.Config{AppName: "test-isolated-err", MCP: zip.MCPConfig{Disabled: true}})
	wantErr := errors.New("isolated root boom")
	specs := []Plugin{
		{
			Name:     "broken",
			Price:    Free,
			Isolated: true,
			Root: func(*zip.App, Deps) error {
				return wantErr
			},
		},
	}
	_, err := UseAllWithStats(app, specs, &Config{Enable: []string{"broken"}}, Deps{})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
}
