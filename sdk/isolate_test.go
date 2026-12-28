// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/readiness"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestTryMountWithDeadlineCleansUpPartialResourcesOnFailureAndLateTimeout(t *testing.T) {
	var opened atomic.Int32
	var closed atomic.Int32

	// 1. Failed spec.Use must invoke def.OnShutdown to release partial pools/workers.
	failSpec := Plugin{
		Name: "partialfail",
		Use: func(app Router, _ Deps) error {
			opened.Add(1)
			app.OnShutdown(func(context.Context) error {
				closed.Add(1)
				return nil
			})
			return errors.New("boom after opening db pool")
		},
	}
	if _, err, _ := tryMountWithDeadline(failSpec, Deps{}, []string{"/v1/partialfail"}, time.Second); err == nil {
		t.Fatal("expected error from partialfail")
	}
	if opened.Load() != 1 || closed.Load() != 1 {
		t.Fatalf("partialfail cleanup: opened=%d closed=%d, want 1/1", opened.Load(), closed.Load())
	}

	// 2. Late completion after deadline expiry must still clean up its abandoned app.
	release := make(chan struct{})
	lateDone := make(chan struct{})
	lateSpec := Plugin{
		Name: "latemount",
		Use: func(app Router, _ Deps) error {
			opened.Add(1)
			app.OnShutdown(func(context.Context) error {
				closed.Add(1)
				close(lateDone)
				return nil
			})
			<-release
			app.Group("/v1/latemount").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}
	_, err, _ := tryMountWithDeadline(lateSpec, Deps{}, []string{"/v1/latemount"}, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "init deadline exceeded") {
		t.Fatalf("expected deadline error, got %v", err)
	}
	close(release)
	select {
	case <-lateDone:
	case <-time.After(2 * time.Second):
		t.Fatal("abandoned late-returning mount app was never shut down (resource leak)")
	}
	if opened.Load() != 2 || closed.Load() != 2 {
		t.Fatalf("latemount cleanup: opened=%d closed=%d, want 2/2", opened.Load(), closed.Load())
	}
}

func TestDegradedSlotTearsDownHotMountedAppAndRedactsSecrets(t *testing.T) {
	origInit, origMax, origTimeout := PluginRetryInitial, PluginRetryMax, PluginInitTimeout
	PluginRetryInitial = 20 * time.Millisecond
	PluginRetryMax = 50 * time.Millisecond
	PluginInitTimeout = time.Second
	t.Cleanup(func() {
		PluginRetryInitial = origInit
		PluginRetryMax = origMax
		PluginInitTimeout = origTimeout
		readiness.Clear("hotleak")
	})

	var attempts atomic.Int32
	var appClosed atomic.Int32

	spec := Plugin{
		Name: "hotleak",
		Use: func(app Router, _ Deps) error {
			n := attempts.Add(1)
			app.OnShutdown(func(context.Context) error {
				appClosed.Add(1)
				return nil
			})
			if n < 2 {
				return errors.New("connect https://ak:topsecret@s3:9000/base: refused")
			}
			app.Group("/v1/hotleak").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}

	hostApp := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: "test-host", Logger: luxlog.Default(), DisableStartupMessage: true})
	installDegradedSlot(hostApp, spec, Deps{}, []string{"/v1/hotleak"},
		errors.New("connect https://ak:topsecret@s3:9000/base: refused"), luxlog.Default())

	if reason := readiness.Degradations()["hotleak"]; strings.Contains(reason, "topsecret") {
		t.Fatalf("unredacted secret in readiness.Degradations(): %q", reason)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, degraded := readiness.Degradations()["hotleak"]; !degraded {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, degraded := readiness.Degradations()["hotleak"]; degraded {
		t.Fatal("hotleak did not recover to ready")
	}

	// Failed attempt 1 must have already run OnShutdown (appClosed == 1).
	if got := appClosed.Load(); got != 1 {
		t.Fatalf("failed retry cleanup count = %d, want 1", got)
	}

	// Host shutdown must shut down the hot-mounted live app too (appClosed == 2).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hostApp.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("hostApp.ShutdownWithContext: %v", err)
	}
	if got := appClosed.Load(); got != 2 {
		t.Fatalf("total OnShutdown count after host shutdown = %d, want 2 (1 failed retry + 1 live app)", got)
	}
}

func TestDegradedSlotAdoptsLateMountWithoutDuplicatePlaneOps(t *testing.T) {
	ResetPlane()
	t.Cleanup(ResetPlane)

	origInit, origMax, origTimeout := PluginRetryInitial, PluginRetryMax, PluginInitTimeout
	PluginRetryInitial = 10 * time.Millisecond
	PluginRetryMax = 50 * time.Millisecond
	PluginInitTimeout = 30 * time.Millisecond
	t.Cleanup(func() {
		PluginRetryInitial = origInit
		PluginRetryMax = origMax
		PluginInitTimeout = origTimeout
		readiness.Clear("lateplane")
	})

	release := make(chan struct{})
	var mountCalls atomic.Int32
	spec := Plugin{
		Name: "lateplane",
		Use: func(app Router, _ Deps) error {
			mountCalls.Add(1)
			<-release
			Plane().Post("/agents/session/event", func(context.Context, *struct{}) (*struct{}, error) {
				return &struct{}{}, nil
			}, zip.WithOperationID("lateplane_event"))
			app.Group("/v1/lateplane").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}

	_, pending, err, compErr := tryMountWithDeadlineAttempt(spec, Deps{}, []string{"/v1/lateplane"}, PluginInitTimeout)
	if compErr != nil || err == nil || pending == nil {
		t.Fatalf("expected timeout with live pending attempt, got err=%v compErr=%v pending=%v", err, compErr, pending)
	}

	hostApp := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: "test-host", Logger: luxlog.Default(), DisableStartupMessage: true})
	installDegradedSlotWithPending(hostApp, spec, Deps{}, []string{"/v1/lateplane"}, err, pending, luxlog.Default())

	close(release)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, degraded := readiness.Degradations()["lateplane"]; !degraded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, degraded := readiness.Degradations()["lateplane"]; degraded {
		t.Fatal("lateplane was not adopted after completing late")
	}
	if got := mountCalls.Load(); got != 1 {
		t.Fatalf("spec.Use ran %d times, want 1 (must adopt late attempt without retrying concurrently)", got)
	}
	if ops := Plane().Registry(); len(ops) != 1 {
		t.Fatalf("Plane().Registry() = %d ops, want 1", len(ops))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hostApp.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("hostApp.ShutdownWithContext: %v", err)
	}
}

func TestPlaneOnceIdempotentAndPreservesCrossOwnerConflict(t *testing.T) {
	ResetPlane()
	t.Cleanup(ResetPlane)

	handler := func(context.Context, *struct{}) (*struct{}, error) {
		return &struct{}{}, nil
	}
	register := func(p *zip.App) {
		p.Post("/agents/session/event", handler, zip.WithOperationID("agents_session_event"))
	}

	PlaneOnce("agents/compose/clients", register)
	PlaneOnce("agents/compose/clients", register)
	if ops := Plane().Registry(); len(ops) != 1 {
		t.Fatalf("after duplicate PlaneOnce key: got %d ops, want 1", len(ops))
	}

	ResetPlane()
	PlaneOnce("agents/compose/clients", register)
	if ops := Plane().Registry(); len(ops) != 1 {
		t.Fatalf("after ResetPlane + PlaneOnce: got %d ops, want 1", len(ops))
	}

	PlaneOnce("other/owner", register)
	defer func() {
		r := recover()
		if r == nil || !strings.Contains(fmt.Sprint(r), "declared by") {
			t.Fatalf("expected duplicate-route panic for distinct PlaneOnce owners, got %v", r)
		}
	}()
	_ = Plane().Registry()
}

func TestPlaneOnceAfterServePlanesHotIncludes(t *testing.T) {
	ResetPlane()
	t.Cleanup(ResetPlane)
	dir, err := os.MkdirTemp("/tmp", "hz-plane-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("ZIP_RUNTIME_DIR", dir)

	handler := func(context.Context, *struct{}) (*struct{}, error) {
		return &struct{}{}, nil
	}
	PlaneOnce("initial/owner", func(p *zip.App) {
		p.Post("/initial/ping", handler, zip.WithOperationID("initial_ping"))
	})

	stop, err := ServePlane("late-hot-include-test", nil)
	if err != nil {
		t.Fatalf("ServePlane: %v", err)
	}
	t.Cleanup(func() { _ = stop() })

	if !Plane().Frozen() {
		t.Fatal("expected Plane() to be frozen after ServePlane")
	}

	// Late-mounting subsystem calls PlaneOnce after ServePlane froze the root app.
	// Must hot-include via Host.Include without panicking.
	PlaneOnce("agents/compose/clients", func(p *zip.App) {
		p.Post("/agents/session/open", handler, zip.WithOperationID("agents_session_open"))
	})
	// Duplicate call for same key remains idempotent.
	PlaneOnce("agents/compose/clients", func(p *zip.App) {
		p.Post("/agents/session/open", handler, zip.WithOperationID("agents_session_open"))
	})

	ops := Plane().Registry()
	if len(ops) != 2 {
		t.Fatalf("after late PlaneOnce hot-include: got %d ops, want 2", len(ops))
	}
}

// A start that fails runs the app's own Shutdown, so a store it opened before the
// failure is closed before the next try opens it again.
func TestAFailedMountRunsTheAppsShutdown(t *testing.T) {
	var open atomic.Int32
	spec := Plugin{
		Name:     "halfopen",
		Use:      func(Router, Deps) error { open.Add(1); return errors.New("the second store refused") },
		Shutdown: func(context.Context) error { open.Add(-1); return nil },
	}
	for range 3 {
		if _, err, _ := tryMountWithDeadline(spec, Deps{}, []string{"/v1/halfopen"}, time.Second); err == nil {
			t.Fatal("a refused start reported success")
		}
	}
	if n := open.Load(); n != 0 {
		t.Fatalf("%d store(s) left open after three failed starts, want 0", n)
	}

	spec.Shutdown = func(context.Context) error { panic("nothing was mounted") }
	if _, err, _ := tryMountWithDeadline(spec, Deps{}, []string{"/v1/halfopen"}, time.Second); err == nil || strings.Contains(err.Error(), "panic") {
		t.Fatalf("err = %v, want the start's own refusal", err)
	}
}
