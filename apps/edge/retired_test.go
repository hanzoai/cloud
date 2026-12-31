package edge

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zap-proto.io/zip"
)

func TestRetiredPrefixesAreGone(t *testing.T) {
	app := zip.New(zip.Config{DisableStartupMessage: true})
	gone(app)
	for _, path := range []string{
		"/v1/ingress", "/v1/ingress/routes/r1",
		"/v1/gateway/config", "/v1/gateway/traffic",
		"/v1/dns/zones", "/v1/dns/domain/register",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			res, err := app.Test(httptest.NewRequest(method, path, strings.NewReader("{not json")))
			if err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusGone {
				t.Errorf("%s %s = %d, want 410", method, path, res.StatusCode)
			}
			if loc := res.Header.Get("Location"); loc != "" {
				t.Errorf("%s %s redirects to %q", method, path, loc)
			}
		}
	}
	for _, r := range app.Declaration().Routes {
		t.Errorf("retired route %s %s is declared", r.Method, r.Pattern)
	}
}
