package host

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/manifest"
)

// A port-only app is still registered for app.Start, and HTTP never reaches it.
func TestPortOnlyAppIsGone(t *testing.T) {
	a, ok := manifest.Named("resp")
	if !ok || a.Wire == 0 || len(a.Prefixes) != 0 {
		t.Fatalf("resp = %+v, want a port and no prefix", a)
	}
	t.Setenv("CLOUD_RESP_ADDR", "127.0.0.1:1")
	app := zip.New(endpointConfig())
	app.Use(zip.H(manifest.Retire))
	if err := mount(app, a, false); err != nil {
		t.Fatal(err)
	}
	registered := false
	for _, p := range app.Plugins() {
		registered = registered || p.Name == a.Name
	}
	if !registered {
		t.Error("resp is not registered, so its port cannot start it")
	}
	for _, path := range []string{"/v1/resp", "/v1/RESP/health"} {
		res, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusGone {
			t.Errorf("GET %s = %d, want 410", path, res.StatusCode)
		}
	}
}
