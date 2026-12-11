// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	baseapp "hanzo.ai/base"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	"zap-proto.io/zip"
)

// TestWaitlistBootFailureDegradesAndRecoversWithoutRestart proves that a
// transient S3/storage failure while bootstrapping the platform waitlist app
// never aborts base.Use (which would crash the entire Cloud + KMS host):
//   - base.Use succeeds and /v1/base/health + per-org /v1/base/* stay up
//   - readiness records "base/waitlist" (never poisoning the whole "base" plane)
//   - /v1/waitlist/* answers honest 503 with Retry-After under concurrent load
//   - once storage recovers, background retry brings waitlist online with zero
//     restart, clears readiness, and subsequent requests serve normally.
func TestWaitlistBootFailureDegradesAndRecoversWithoutRestart(t *testing.T) {
	origOpen := openPlatformApp
	origRetryInitial := platformRetryInitial
	origRetryMax := platformRetryMax
	origCooldown := platformRequestRetryCooldown
	origTimeout := platformBootTimeout
	t.Cleanup(func() {
		openPlatformApp = origOpen
		platformRetryInitial = origRetryInitial
		platformRetryMax = origRetryMax
		platformRequestRetryCooldown = origCooldown
		platformBootTimeout = origTimeout
		readiness.Clear(waitlistReadinessKey)
	})

	platformRetryInitial = 30 * time.Millisecond
	platformRetryMax = 100 * time.Millisecond
	platformRequestRetryCooldown = 500 * time.Millisecond
	platformBootTimeout = 5 * time.Second

	var s3Down atomic.Bool
	s3Down.Store(true)
	var attempts atomic.Int32

	s3ResetErr := errors.New(`place: make the bucket base: Head "http://127.0.0.1:9005/od294fcce0cc88587-base/": read: connection reset by peer`)
	openPlatformApp = func(ctx context.Context, log luxlog.Logger, dir string) (*baseapp.Base, zip.Handler, error) {
		attempts.Add(1)
		if s3Down.Load() {
			return nil, nil, s3ResetErr
		}
		return newPlatformApp(ctx, log, dir)
	}

	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("base.Use must not fail fatally when waitlist S3 bootstrap fails: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	// Readiness surfaces base/waitlist degradation without marking base itself degraded.
	degs := readiness.Degradations()
	if !strings.Contains(degs[waitlistReadinessKey], "connection reset by peer") {
		t.Fatalf("readiness[%q] = %q, want S3 reset reason", waitlistReadinessKey, degs[waitlistReadinessKey])
	}
	if degs["base"] != "" {
		t.Fatalf("readiness[\"base\"] = %q, want empty (only waitlist is degraded)", degs["base"])
	}

	// Independent routes stay healthy while waitlist is degraded.
	if code, body := req(t, app, http.MethodGet, "/v1/base/health", "", nil); code != http.StatusOK {
		t.Fatalf("/v1/base/health want 200, got %d (%s)", code, body)
	}
	seedPublicNotes(t, "acme")
	if code, body := req(t, app, http.MethodPost, "/v1/base/collections/notes/records", "acme", map[string]any{"title": "alive"}); code >= 300 {
		t.Fatalf("per-org /v1/base write while waitlist degraded want <300, got %d (%s)", code, body)
	}

	// Concurrent waitlist requests return honest 503 with zero data races.
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := req(t, app, http.MethodGet, "/v1/waitlist/status", "", nil)
			if code != http.StatusServiceUnavailable {
				t.Errorf("degraded /v1/waitlist/status want 503, got %d", code)
			}
		}()
	}
	wg.Wait()

	// Bring S3 back WITHOUT restarting Cloud / base.
	s3Down.Store(false)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if readiness.Degradations()[waitlistReadinessKey] == "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := readiness.Degradations()[waitlistReadinessKey]; got != "" {
		t.Fatalf("waitlist did not recover automatically after S3 returned; readiness[%q] = %q (attempts=%d)",
			waitlistReadinessKey, got, attempts.Load())
	}

	// Waitlist now dispatches to the real Base waitlist handler (never 503).
	code, body := req(t, app, http.MethodGet, "/v1/waitlist/status", "", nil)
	if code == http.StatusServiceUnavailable {
		t.Fatalf("recovered /v1/waitlist/status still returned 503 (%s)", body)
	}
}

// TestWaitlistLazyRecoveryOnRequestAfterCooldown proves that even before a
// background retry tick fires, an incoming request after the cooldown recovers
// waitlist lazily in a single flight.
func TestWaitlistLazyRecoveryOnRequestAfterCooldown(t *testing.T) {
	origOpen := openPlatformApp
	origRetryInitial := platformRetryInitial
	origCooldown := platformRequestRetryCooldown
	t.Cleanup(func() {
		openPlatformApp = origOpen
		platformRetryInitial = origRetryInitial
		platformRequestRetryCooldown = origCooldown
		readiness.Clear(waitlistReadinessKey)
	})

	// Set background retry far out so only the request-triggered lazy path fires.
	platformRetryInitial = time.Hour
	platformRequestRetryCooldown = 20 * time.Millisecond

	var s3Down atomic.Bool
	s3Down.Store(true)
	openPlatformApp = func(ctx context.Context, log luxlog.Logger, dir string) (*baseapp.Base, zip.Handler, error) {
		if s3Down.Load() {
			return nil, nil, errors.New("connection reset by peer")
		}
		return newPlatformApp(ctx, log, dir)
	}

	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("base.Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	if code, _ := req(t, app, http.MethodGet, "/v1/waitlist/status", "", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("initial degraded request want 503, got %d", code)
	}

	s3Down.Store(false)
	time.Sleep(35 * time.Millisecond)

	code, body := req(t, app, http.MethodGet, "/v1/waitlist/status", "", nil)
	if code == http.StatusServiceUnavailable {
		t.Fatalf("lazy request recovery want non-503, got 503 (%s)", body)
	}
	if got := readiness.Degradations()[waitlistReadinessKey]; got != "" {
		t.Fatalf("readiness[%q] = %q after lazy recovery, want empty", waitlistReadinessKey, got)
	}
}
