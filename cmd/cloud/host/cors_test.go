package host

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hanzoai/cloud/sdk/edge"
	"github.com/zap-proto/zip"
)

func TestHostCORS_PreflightAndErrorOnUnmountedPlugin(t *testing.T) {
	t.Run("dev origin OPTIONS preflight on dead/unmounted /v1/pref returns 204 with ACAO and ACAC", func(t *testing.T) {
		t.Setenv("IAM_DEV_BOOTSTRAP", "1")
		t.Setenv("CLOUD_ENV", "local")

		app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
		app.Use(edge.HostCORS())
		if err := mount(app, lazyDead(t, "pref", "/v1/pref"), false); err != nil {
			t.Fatalf("mount lazyDead pref: %v", err)
		}

		req := httptest.NewRequest(http.MethodOptions, "/v1/pref", nil)
		req.Header.Set("Origin", "https://app.hanzo.local")
		req.Header.Set("Access-Control-Request-Method", "GET")
		req.Header.Set("Access-Control-Request-Headers", "authorization, content-type")

		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("OPTIONS /v1/pref: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("OPTIONS /v1/pref status = %d, want 204", resp.StatusCode)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://app.hanzo.local" {
			t.Errorf("ACAO = %q, want https://app.hanzo.local", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Errorf("ACAC = %q, want true", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Headers"); got != "authorization, content-type" {
			t.Errorf("ACAH = %q, want authorization, content-type", got)
		}
	})

	t.Run("anonymous origin OPTIONS preflight on dead/unmounted /v1/pref returns 204 with ACAO and no ACAC", func(t *testing.T) {
		t.Setenv("IAM_DEV_BOOTSTRAP", "")
		t.Setenv("IAM_DEV_HOST_RELATIVE", "")
		t.Setenv("CLOUD_ENV", "mainnet")

		app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
		app.Use(edge.HostCORS())
		if err := mount(app, lazyDead(t, "pref", "/v1/pref"), false); err != nil {
			t.Fatalf("mount lazyDead pref: %v", err)
		}

		req := httptest.NewRequest(http.MethodOptions, "/v1/pref", nil)
		req.Header.Set("Origin", "https://customer.example.com")
		req.Header.Set("Access-Control-Request-Method", "GET")

		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("OPTIONS /v1/pref: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("OPTIONS /v1/pref status = %d, want 204", resp.StatusCode)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://customer.example.com" {
			t.Errorf("ACAO = %q, want https://customer.example.com", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("ACAC = %q, want empty for anonymous origin", got)
		}
	})

	t.Run("GET on dead/unmounted /v1/pref returns 503 with ACAO for admitted origin", func(t *testing.T) {
		t.Setenv("IAM_DEV_BOOTSTRAP", "1")
		t.Setenv("CLOUD_ENV", "local")

		app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
		app.Use(edge.HostCORS())
		if err := mount(app, lazyDead(t, "pref", "/v1/pref"), false); err != nil {
			t.Fatalf("mount lazyDead pref: %v", err)
		}

		req := httptest.NewRequest(http.MethodGet, "/v1/pref", nil)
		req.Header.Set("Origin", "https://app.hanzo.local")

		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET /v1/pref: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("GET /v1/pref status = %d, want 503", resp.StatusCode)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://app.hanzo.local" {
			t.Errorf("ACAO on 503 = %q, want https://app.hanzo.local", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Errorf("ACAC on 503 = %q, want true", got)
		}
	})

	t.Run("does not clobber wildcard ACAO set by healthy child", func(t *testing.T) {
		t.Setenv("IAM_DEV_BOOTSTRAP", "1")
		t.Setenv("CLOUD_ENV", "local")

		app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
		app.Use(edge.HostCORS())
		app.Raw(http.MethodGet, "/v1/project/tags", func(c *zip.Ctx) error {
			c.SetHeader("Access-Control-Allow-Origin", "*")
			return c.JSON(http.StatusOK, map[string]any{"tags": []any{}})
		})

		req := httptest.NewRequest(http.MethodGet, "/v1/project/tags", nil)
		req.Header.Set("Origin", "https://app.hanzo.local")
		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET /v1/project/tags: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("ACAO = %q, want *", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("ACAC = %q, must stay empty alongside ACAO *", got)
		}
	})

	t.Run("withholds ACAO on disallowed session route preflight", func(t *testing.T) {
		t.Setenv("IAM_DEV_BOOTSTRAP", "")
		t.Setenv("IAM_DEV_HOST_RELATIVE", "")
		t.Setenv("CLOUD_ENV", "mainnet")

		app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
		app.Use(edge.HostCORS())
		if err := mount(app, lazyDead(t, "iam", "/v1/iam"), false); err != nil {
			t.Fatalf("mount lazyDead iam: %v", err)
		}

		req := httptest.NewRequest(http.MethodOptions, "/v1/iam/login", nil)
		req.Header.Set("Origin", "https://evil.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")

		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("OPTIONS /v1/iam/login: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", resp.StatusCode)
		}
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("ACAO on disallowed session route = %q, want empty", got)
		}
	})
}
