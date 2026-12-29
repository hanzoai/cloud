package host

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/cloud/sdk/zap"
	"zap-proto.io/zip"
)

// TestHealthDoesNotFreezeRouterBeforeSubAppMount verifies that calling health(app)
// before mounting sub-apps and deferring BindHostAdapters(app) until afterward keeps
// Fiber's subAppsRoutesAdded unlocked so DispatchLocalHTTP routes to mounted sub-apps.
func TestHealthDoesNotFreezeRouterBeforeSubAppMount(t *testing.T) {
	app := zip.New(zip.Config{AppName: "cloud-test", DisableStartupMessage: true})
	health(app)

	sub := zip.New(zip.Config{DisableStartupMessage: true})
	sub.Raw(http.MethodPost, "/oauth/token", func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	})
	app.Fiber().Use("/v1/iam", sub.Fiber())

	zap.Default().BindHostAdapters(app)
	defer zap.Default().BindHostAdapters(nil)

	req := httptest.NewRequest(http.MethodPost, "http://cloud:8000/v1/iam/oauth/token", nil)
	resp, handled, err := zap.Default().DispatchLocalHTTP(req)
	if err != nil {
		t.Fatalf("DispatchLocalHTTP: %v", err)
	}
	if !handled {
		t.Fatal("expected DispatchLocalHTTP to handle /v1/iam/oauth/token")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DispatchLocalHTTP status = %d; want 200 (sub-app route frozen before mount?)", resp.StatusCode)
	}
}
