package kms_test

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/zapmux"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestLoginBrokerUsesInProcessZapMuxWhenIAMCoResident proves /v1/kms/auth/login
// exchanges credentials directly against the co-resident IAM handler via
// zapmux.Default().DispatchDirect instead of making a loopback HTTP request to
// http://cloud.zt:8000.
func TestLoginBrokerUsesInProcessZapMuxWhenIAMCoResident(t *testing.T) {
	t.Cleanup(func() {
		zapmux.Default().HandleDirect(zapmux.DirectOpLocalHTTP, nil)
		iam.RegisterLocalDispatcher(nil)
	})

	var iamHits atomic.Int32
	hostApp := zip.New(zip.Config{Logger: luxlog.New("test")})
	hostApp.Raw(http.MethodPost, "/v1/iam/oauth/token", func(c *zip.Ctx) error {
		iamHits.Add(1)
		return c.JSON(http.StatusOK, map[string]any{
			"access_token": "inproc-iam-jwt",
			"expires_in":   1800,
			"token_type":   "Bearer",
		})
	})
	zapmux.Default().BindHostAdapters(hostApp)

	t.Setenv("IAM_URL", "http://cloud.zt:8000")

	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		iamHits.Store(0)
		cfg := baseCfg(t, masterKeyB64(t))
		app, _ := newApp(t, cfg)

		body, _ := json.Marshal(map[string]string{
			"clientId":     "acme-platform-kms",
			"clientSecret": "inproc-secret",
		})
		resp := do(t, app, "POST", "/v1/kms/auth/login", "", string(body), false, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login status = %d, want 200", resp.StatusCode)
		}
		if got := decode(t, resp.Body)["accessToken"]; got != "inproc-iam-jwt" {
			t.Fatalf("accessToken = %v, want inproc-iam-jwt", got)
		}
		if iamHits.Load() != 1 {
			t.Fatalf("in-process IAM hits = %d, want 1", iamHits.Load())
		}
	})
}
