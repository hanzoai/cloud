package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/readiness"
	zapwire "zap-proto.io/go"
	"zap-proto.io/zip"
)

func TestNativeReadinessNegotiation(t *testing.T) {
	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
	health(app)
	checkPath := func(path string, ready bool) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://cloud"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", readiness.VerdictMedia)
		resp, err := app.Test(req, deadline)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		code := http.StatusServiceUnavailable
		if ready {
			code = http.StatusOK
		}
		if resp.StatusCode != code || resp.Header.Get("Content-Type") != readiness.VerdictMedia || !bytes.Equal(b, readiness.Verdict(ready)) {
			t.Fatalf("unexpected verdict %d %q %x", resp.StatusCode, resp.Header.Get("Content-Type"), b)
		}
		msg, err := zapwire.Parse(b)
		if err != nil || msg.Root().Bool(0) != ready {
			t.Fatalf("invalid native frame: %v", err)
		}
	}
	check := func(ok bool) { checkPath("/readyz", ok) }
	check(true)
	checkPath("/v1/health", true)
	readiness.Degraded("synthetic-check", errors.New("offline"))
	defer readiness.Clear("synthetic-check")
	checkPath("/v1/health", false)
	check(true)
	if code, _, body := do(t, app, "/v1/health"); code != 200 || !strings.Contains(body, `"status":"degraded"`) {
		t.Fatalf("public health changed %d %s", code, body)
	}
	readiness.Clear("synthetic-check")
	checkPath("/v1/health", true)
	draining.Store(true)
	t.Cleanup(func() { draining.Store(false); readiness.UnregisterVitalProbe("iam") })
	check(false)
	checkPath("/v1/health", false)
	if code, _, _ := do(t, app, "/v1/health"); code != 200 {
		t.Fatalf("public liveness /v1/health while draining = %d, want 200", code)
	}
	draining.Store(false)
	readiness.RegisterVitalProbe("iam", time.Second, func(context.Context) error { return errors.New("dependency offline") })
	check(false)
	readiness.UnregisterVitalProbe("iam")
	check(true)
	if code, _, body := do(t, app, "/readyz"); code != 200 || body != `{"status":"ok"}` {
		t.Fatalf("public response changed: %d %q", code, body)
	}
}
