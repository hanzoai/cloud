// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
)

func TestOpenLinksWithRetry_RecoversFromTransientFailure(t *testing.T) {
	prevBackoffs := openLinksBackoffs
	prevOpen := openLinksFn
	openLinksBackoffs = []time.Duration{
		2 * time.Millisecond,
		4 * time.Millisecond,
		8 * time.Millisecond,
		16 * time.Millisecond,
	}
	t.Cleanup(func() {
		openLinksBackoffs = prevBackoffs
		openLinksFn = prevOpen
	})

	var calls atomic.Int32
	openLinksFn = func(lg luxlog.Logger, dir string) (*linkStore, error) {
		n := calls.Add(1)
		if n < 4 {
			return nil, errors.New("dial tcp: i/o timeout")
		}
		return prevOpen(lg, dir)
	}

	s, err := openLinksWithRetry(context.Background(), luxlog.New("test"), t.TempDir())
	if err != nil {
		t.Fatalf("openLinksWithRetry failed after transient blips: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if got := calls.Load(); got != 4 {
		t.Fatalf("attempts = %d, want 4", got)
	}
}

func TestOpenLinksWithRetry_RespectsContextCancel(t *testing.T) {
	prevBackoffs := openLinksBackoffs
	prevOpen := openLinksFn
	openLinksBackoffs = []time.Duration{
		5 * time.Second,
		10 * time.Second,
	}
	t.Cleanup(func() {
		openLinksBackoffs = prevBackoffs
		openLinksFn = prevOpen
	})

	var calls atomic.Int32
	openLinksFn = func(_ luxlog.Logger, _ string) (*linkStore, error) {
		calls.Add(1)
		return nil, errors.New("postgres still starting")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := openLinksWithRetry(ctx, luxlog.New("test"), t.TempDir())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error on canceled retry, got nil")
	}
	if !strings.Contains(err.Error(), "postgres still starting") {
		t.Fatalf("err = %v, want underlying failure preserved", err)
	}
	if elapsed > time.Second {
		t.Fatalf("retry did not stop on context cancel (elapsed %v)", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestUse_StandalonePluginFailsFastInsteadOfZombie(t *testing.T) {
	prevBackoffs := openLinksBackoffs
	prevOpen := openLinksFn
	prevEmbedded := currentEmbedded()
	prevLinks := planLinks.Load()
	openLinksBackoffs = []time.Duration{
		1 * time.Millisecond,
		2 * time.Millisecond,
		4 * time.Millisecond,
		8 * time.Millisecond,
	}
	t.Cleanup(func() {
		openLinksBackoffs = prevBackoffs
		openLinksFn = prevOpen
		PublishEmbedded(prevEmbedded)
		planLinks.Store(prevLinks)
	})

	var calls atomic.Int32
	openLinksFn = func(_ luxlog.Logger, _ string) (*linkStore, error) {
		calls.Add(1)
		return nil, errors.New("dial tcp 10.0.0.1:5432: i/o timeout")
	}

	PublishEmbedded(nil)
	t.Setenv("ZIP_ADDR", "/tmp/commerce-test.sock")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	err := Use(app, cloud.Deps{})
	if err == nil {
		t.Fatal("standalone plugin Use returned nil on persistent openLinks failure; would wedge as permanent fail-closed zombie")
	}
	if !strings.Contains(err.Error(), "plan links not opened") {
		t.Fatalf("err = %v, want plan links not opened", err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("attempts = %d, want 5 (1 initial + 4 retries)", got)
	}
	if currentEmbedded() != nil {
		t.Fatal("PublishEmbedded must not be set when Use fails")
	}
}

func TestUse_StandalonePluginRecoversAfterTransientOpenLinksFailure(t *testing.T) {
	prevBackoffs := openLinksBackoffs
	prevOpen := openLinksFn
	prevEmbedded := currentEmbedded()
	prevLinks := planLinks.Load()
	openLinksBackoffs = []time.Duration{
		1 * time.Millisecond,
		2 * time.Millisecond,
		4 * time.Millisecond,
		8 * time.Millisecond,
	}
	t.Cleanup(func() {
		openLinksBackoffs = prevBackoffs
		openLinksFn = prevOpen
		PublishEmbedded(prevEmbedded)
		if cur := planLinks.Swap(prevLinks); cur != nil && cur != prevLinks {
			_ = cur.Close()
		}
	})

	var calls atomic.Int32
	openLinksFn = func(lg luxlog.Logger, dir string) (*linkStore, error) {
		if calls.Add(1) < 3 {
			return nil, errors.New("dial tcp 10.0.0.1:5432: i/o timeout")
		}
		return prevOpen(lg, dir)
	}

	PublishEmbedded(nil)
	t.Setenv("ZIP_ADDR", "/tmp/commerce-test.sock")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use failed after transient openLinks errors: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	if currentEmbedded() == nil {
		t.Fatal("PublishEmbedded must be populated after retry recovery")
	}
	if planLinks.Load() == nil {
		t.Fatal("planLinks must be populated after retry recovery")
	}
}

func TestUse_FusedHostRemainsFailClosedOnPersistentOpenLinksFailure(t *testing.T) {
	prevBackoffs := openLinksBackoffs
	prevOpen := openLinksFn
	prevEmbedded := currentEmbedded()
	prevLinks := planLinks.Load()
	openLinksBackoffs = []time.Duration{
		1 * time.Millisecond,
		2 * time.Millisecond,
	}
	t.Cleanup(func() {
		openLinksBackoffs = prevBackoffs
		openLinksFn = prevOpen
		PublishEmbedded(prevEmbedded)
		planLinks.Store(prevLinks)
	})

	var calls atomic.Int32
	openLinksFn = func(_ luxlog.Logger, _ string) (*linkStore, error) {
		calls.Add(1)
		return nil, errors.New("dial tcp 10.0.0.1:5432: i/o timeout")
	}

	PublishEmbedded(nil)
	t.Setenv("ZIP_ADDR", "")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("fused host Use returned error %v, want nil (fail-closed so cloud stays up)", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", got)
	}
	if why := readiness.Degradations()["commerce"]; why == "" {
		t.Fatal("expected readiness.Degradations()[\"commerce\"] to be recorded")
	}
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/commerce/nonexistent-failclosed-probe", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET fail-closed route: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
}
