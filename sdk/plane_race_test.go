// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type planeRaceIn struct {
	Value string `json:"value"`
}

type planeRaceOut struct {
	Echo string `json:"echo"`
}

func TestPlaneConcurrentUseAllAndPostFreezeRecovery(t *testing.T) {
	ResetPlane()
	t.Cleanup(ResetPlane)

	origTimeout := PluginInitTimeout
	origRetry := PluginRetryInitial
	origMax := PluginRetryMax
	PluginInitTimeout = 60 * time.Millisecond
	PluginRetryInitial = 20 * time.Millisecond
	PluginRetryMax = 40 * time.Millisecond
	t.Cleanup(func() {
		PluginInitTimeout = origTimeout
		PluginRetryInitial = origRetry
		PluginRetryMax = origMax
	})

	// BindRuntimeDir keeps a directory already named, and naming one lasts as
	// long as the process: this test names its own.
	t.Setenv("ZIP_RUNTIME_DIR", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	BindRuntimeDir()

	// 1. Parallel UseAll wave: 12 concurrent plugins registering on Plane() and
	// PlaneOnce() simultaneously, plus 2 slow plugins that exceed
	// PluginInitTimeout and finish AFTER ServePlanes freezes "plane":
	//   - slowOnce registers via PlaneOnce after freeze
	//   - slowDirect registers via bare Plane().Post after freeze
	//   - slowBoundary caches p := Plane() BEFORE freeze and calls p.Post AFTER
	//     freeze (reproducing the exact prod panic boundary).
	releaseLate := make(chan struct{})
	releaseBoundary := make(chan struct{})
	var boundaryAttempts atomic.Int32

	specs := make([]Plugin, 0, 15)
	for i := range 12 {
		idx := i
		name := fmt.Sprintf("fast%d", idx)
		specs = append(specs, Plugin{
			Name:  name,
			Price: Free,
			Use: func(r Router, _ Deps) error {
				r.Get("/v1/"+name+"/ping", func(_ context.Context, _ *Unit) (*planeRaceOut, error) {
					return &planeRaceOut{Echo: name}, nil
				})
				if idx%2 == 0 {
					PlaneOnce(name, func(p *zip.App) {
						p.Post("/"+name+"/echo", func(_ context.Context, in *planeRaceIn) (*planeRaceOut, error) {
							return &planeRaceOut{Echo: name + ":" + in.Value}, nil
						}, zip.WithOperationID("fastEcho"+fmt.Sprint(idx)))
					})
				} else {
					Plane().Post("/"+name+"/echo", func(_ context.Context, in *planeRaceIn) (*planeRaceOut, error) {
						return &planeRaceOut{Echo: name + ":" + in.Value}, nil
					}, zip.WithOperationID("fastEcho"+fmt.Sprint(idx)))
				}
				return nil
			},
		})
	}

	specs = append(specs,
		Plugin{
			Name:  "slowonce",
			Price: Free,
			Use: func(r Router, _ Deps) error {
				<-releaseLate
				PlaneOnce("slowonce", func(p *zip.App) {
					p.Post("/slowonce/echo", func(_ context.Context, in *planeRaceIn) (*planeRaceOut, error) {
						return &planeRaceOut{Echo: "once:" + in.Value}, nil
					}, zip.WithOperationID("slowOnceEcho"))
				})
				r.Get("/v1/slowonce/ping", func(_ context.Context, _ *Unit) (*planeRaceOut, error) {
					return &planeRaceOut{Echo: "slowonce"}, nil
				})
				return nil
			},
		},
		Plugin{
			Name:  "slowdirect",
			Price: Free,
			Use: func(r Router, _ Deps) error {
				<-releaseLate
				Plane().Post("/slowdirect/echo", func(_ context.Context, in *planeRaceIn) (*planeRaceOut, error) {
					return &planeRaceOut{Echo: "direct:" + in.Value}, nil
				}, zip.WithOperationID("slowDirectEcho"))
				r.Get("/v1/slowdirect/ping", func(_ context.Context, _ *Unit) (*planeRaceOut, error) {
					return &planeRaceOut{Echo: "slowdirect"}, nil
				})
				return nil
			},
		},
		Plugin{
			Name:  "slowboundary",
			Price: Free,
			Use: func(r Router, _ Deps) error {
				n := boundaryAttempts.Add(1)
				p := Plane()
				if n == 1 {
					// First attempt cached p BEFORE ServePlanes froze planeApp.app,
					// then writes to the frozen p AFTER ServePlanes runs.
					<-releaseBoundary
				}
				p.Post("/slowboundary/echo", func(_ context.Context, in *planeRaceIn) (*planeRaceOut, error) {
					return &planeRaceOut{Echo: "boundary:" + in.Value}, nil
				}, zip.WithOperationID("slowBoundaryEcho"))
				r.Get("/v1/slowboundary/ping", func(_ context.Context, _ *Unit) (*planeRaceOut, error) {
					return &planeRaceOut{Echo: "slowboundary"}, nil
				})
				return nil
			},
		},
	)

	app := zip.New(zip.Config{Logger: luxlog.NewNoOpLogger(), DisableStartupMessage: true})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
	})

	if err := UseAll(app, specs, &Config{}, Deps{}); err != nil {
		t.Fatalf("UseAll: %v", err)
	}

	// Freeze and serve the shared plane while the 3 timed-out plugins are still
	// in-flight (reproducing prod cloud-66d68796df-gwxr2).
	stopPlane, err := ServePlanes([]string{"fast0", "slowonce", "slowdirect", "slowboundary"}, luxlog.NewNoOpLogger())
	if err != nil {
		t.Fatalf("ServePlanes: %v", err)
	}
	t.Cleanup(func() { _ = stopPlane() })

	// Release all 3 late goroutines concurrently after the plane is frozen, plus
	// hammer Plane() / PlaneOnce() from extra concurrent callers.
	close(releaseLate)
	close(releaseBoundary)

	var hammer sync.WaitGroup
	for i := range 8 {
		idx := i
		hammer.Add(1)
		go func() {
			defer hammer.Done()
			PlaneOnce(fmt.Sprintf("late-hammer-%d", idx), func(p *zip.App) {
				p.Post(fmt.Sprintf("/hammer/%d", idx), func(_ context.Context, in *planeRaceIn) (*planeRaceOut, error) {
					return &planeRaceOut{Echo: in.Value}, nil
				}, zip.WithOperationID(fmt.Sprintf("lateHammer%d", idx)))
			})
		}()
	}
	hammer.Wait()

	// Verify every recovered post-freeze op is hot-included and live over the
	// plane socket without a single panic or data race.
	deadline := time.Now().Add(5 * time.Second)
	checks := []struct {
		app  string
		op   string
		want string
	}{
		{"fast0", "fastEcho0", "fast0:ok"},
		{"slowonce", "slowOnceEcho", "once:ok"},
		{"slowdirect", "slowDirectEcho", "direct:ok"},
		{"slowboundary", "slowBoundaryEcho", "boundary:ok"},
	}
	for _, tc := range checks {
		var lastErr error
		var got *planeRaceOut
		for time.Now().Before(deadline) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			got, lastErr = Ask[planeRaceIn, planeRaceOut](ctx, tc.app, tc.op, &planeRaceIn{Value: "ok"})
			cancel()
			if lastErr == nil && got != nil && got.Echo == tc.want {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if lastErr != nil || got == nil || got.Echo != tc.want {
			t.Fatalf("Ask(%s, %s) = (%+v, %v), want Echo=%q", tc.app, tc.op, got, lastErr, tc.want)
		}
	}
}
