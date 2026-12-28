// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/zip"
)

func TestUseAllParallelConcurrencyAndDeterministicOrder(t *testing.T) {
	const count = 6
	const sleepDur = 60 * time.Millisecond

	var (
		active    atomic.Int32
		maxActive atomic.Int32
		sdMu      sync.Mutex
		sdOrder   []string
	)

	names := make([]string, count)
	specs := make([]Plugin, count)
	for i := range count {
		name := "par" + string(rune('a'+i))
		names[i] = name
		specs[i] = Plugin{
			Name:  name,
			Price: Free,
			Use: func(r Router, _ Deps) error {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(sleepDur)
				active.Add(-1)
				r.Raw(http.MethodGet, "/v1/"+name+"/ping", func(c *zip.Ctx) error {
					return c.JSON(http.StatusOK, map[string]string{"name": name})
				})
				return nil
			},
			Shutdown: func(context.Context) error {
				sdMu.Lock()
				sdOrder = append(sdOrder, name)
				sdMu.Unlock()
				return nil
			},
		}
	}

	app := zip.New(zip.Config{AppName: "parallel-test", DisableStartupMessage: true})
	cfg := &Config{Enable: names}

	start := time.Now()
	if err := UseAll(app, specs, cfg, Deps{}); err != nil {
		t.Fatalf("UseAll failed: %v", err)
	}
	elapsed := time.Since(start)

	// Serial execution would take >= count*sleepDur (360ms). Parallel should
	// complete in well under 220ms and observe concurrency > 1.
	if maxActive.Load() < 2 {
		t.Fatalf("expected concurrent Use execution, maxActive=%d", maxActive.Load())
	}
	if elapsed >= time.Duration(count-1)*sleepDur {
		t.Fatalf("UseAll appears serial: elapsed=%s for %d x %s specs", elapsed, count, sleepDur)
	}

	// Verify every mounted route answers cleanly.
	for _, name := range names {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/"+name+"/ping", nil))
		if err != nil {
			t.Fatalf("GET /v1/%s/ping: %v", name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/%s/ping status=%d, want 200", name, resp.StatusCode)
		}
	}

	// Verify LIFO shutdown order matches exact reverse slice order.
	if err := app.ShutdownWithContext(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if len(sdOrder) != count {
		t.Fatalf("shutdown hooks run=%d, want %d", len(sdOrder), count)
	}
	for i := range count {
		want := names[count-1-i]
		if sdOrder[i] != want {
			t.Fatalf("shutdown[%d]=%q, want %q (full order: %v)", i, sdOrder[i], want, sdOrder)
		}
	}
}

func TestUseAllWaveBarriersAndDeterministicFirstError(t *testing.T) {
	var (
		mu     sync.Mutex
		events []string
	)
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}

	specs := []Plugin{
		{
			Name:  "wave1a",
			Price: Free,
			Use: func(r Router, _ Deps) error {
				time.Sleep(20 * time.Millisecond)
				record("wave1")
				r.Raw(http.MethodGet, "/v1/wave1a/ok", func(c *zip.Ctx) error { return c.NoContent(200) })
				return nil
			},
		},
		{
			Name:  "wave1b",
			Price: Free,
			Use: func(r Router, _ Deps) error {
				time.Sleep(20 * time.Millisecond)
				record("wave1")
				r.Raw(http.MethodGet, "/v1/wave1b/ok", func(c *zip.Ctx) error { return c.NoContent(200) })
				return nil
			},
		},
		{
			Name:  "rootmid",
			Price: Free,
			Root: func(_ *zip.App, _ Deps) error {
				record("rootmid")
				return nil
			},
		},
		{
			Name:  "wave2a",
			Price: Free,
			Use: func(r Router, _ Deps) error {
				record("wave2")
				r.Raw(http.MethodGet, "/v1/wave2a/ok", func(c *zip.Ctx) error { return c.NoContent(200) })
				return nil
			},
		},
	}

	app := zip.New(zip.Config{AppName: "barrier-test", DisableStartupMessage: true})
	if err := UseAll(app, specs, &Config{Enable: []string{"wave1a", "wave1b", "rootmid", "wave2a"}}, Deps{}); err != nil {
		t.Fatalf("UseAll: %v", err)
	}
	defer func() { _ = app.ShutdownWithContext(context.Background()) }()

	// wave1a and wave1b must both finish before rootmid, which must finish before wave2a.
	if len(events) != 4 || events[0] != "wave1" || events[1] != "wave1" || events[2] != "rootmid" || events[3] != "wave2" {
		t.Fatalf("unexpected barrier order: %v", events)
	}

	// Deterministic first fatal error: even if req2 fails faster than req1, req1's error wins.
	errSpecs := []Plugin{
		{
			Name:     "req1",
			Price:    Free,
			Required: true,
			Use: func(Router, Deps) error {
				time.Sleep(40 * time.Millisecond)
				return errors.New("req1 boom")
			},
		},
		{
			Name:     "req2",
			Price:    Free,
			Required: true,
			Use: func(Router, Deps) error {
				return errors.New("req2 boom")
			},
		},
	}
	app2 := zip.New(zip.Config{AppName: "err-order-test", DisableStartupMessage: true})
	err := UseAll(app2, errSpecs, &Config{Enable: []string{"req1", "req2"}}, Deps{})
	if err == nil || !strings.Contains(err.Error(), "req1 boom") {
		t.Fatalf("expected deterministic first error from req1, got: %v", err)
	}
}
