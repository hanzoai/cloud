package commerce

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/zip"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	luxlog "lux.network/log"
)

// A commerce that could not open its plan links is absent, and mounts itself once
// the database takes the table.
func TestUseFusedCommerceComesBack(t *testing.T) {
	prevBackoffs, prevOpen := bootBackoffs, openLinksFn
	prevEmbedded, prevLinks := currentEmbedded(), planLinks.Load()
	prevInitial, prevMax := cloud.PluginRetryInitial, cloud.PluginRetryMax
	bootBackoffs = []time.Duration{time.Millisecond}
	cloud.PluginRetryInitial, cloud.PluginRetryMax = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		bootBackoffs, openLinksFn = prevBackoffs, prevOpen
		cloud.PluginRetryInitial, cloud.PluginRetryMax = prevInitial, prevMax
		PublishEmbedded(prevEmbedded)
		planLinks.Store(prevLinks)
	})

	var writable atomic.Bool
	openLinksFn = func(lg luxlog.Logger, dir string) (*linkStore, error) {
		if !writable.Load() {
			return nil, errors.New("cannot execute CREATE TABLE in a read-only transaction")
		}
		return prevOpen(lg, dir)
	}
	PublishEmbedded(nil)
	t.Setenv("ZIP_ADDR", "")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })
	get := func(path string) (int, string) {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	if readiness.Degradations()["commerce"] == "" {
		t.Fatal("commerce is not listed absent")
	}
	if _, body := get("/v1/commerce/health"); !strings.Contains(body, "degraded") {
		t.Fatalf("health while absent = %s", body)
	}
	if code, _ := get("/v1/commerce/plans/entries"); code != http.StatusServiceUnavailable {
		t.Fatalf("catalog while absent = %d, want 503", code)
	}

	writable.Store(true)
	deadline := time.Now().Add(2 * time.Minute)
	for readiness.Degradations()["commerce"] != "" {
		if time.Now().After(deadline) {
			t.Fatalf("commerce did not come back: %s", readiness.Degradations()["commerce"])
		}
		time.Sleep(50 * time.Millisecond)
	}
	if currentEmbedded() == nil {
		t.Fatal("commerce is not embedded after recovery")
	}
	if code, body := get("/v1/commerce/health"); code != http.StatusOK || strings.Contains(body, "degraded") {
		t.Fatalf("health after recovery = %d %s", code, body)
	}
	if code, body := get("/v1/commerce/plans/entries"); code == http.StatusServiceUnavailable || code == http.StatusNotFound {
		t.Fatalf("catalog after recovery = %d %s", code, body)
	}
}
