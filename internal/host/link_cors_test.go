package host

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"zap-proto.io/zip"

	edge "hanzo.ai/cloud/apps/edge/policy"
	luxlog "lux.network/log"
)

// A link holder's route answers CORS itself: the edge neither answers its
// preflight nor takes its Origin, whatever the platform's list says.
func TestTheEdgeLeavesALinksCORSToItsApp(t *testing.T) {
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(EdgeCORS(staticPol(t, edge.Policy{CORSOrigins: []string{"https://admitted.example"}}), nil))
	app.Use(EdgeOrigin())
	var seen string
	app.Raw(http.MethodOptions, "/v1/base/link/:org/:grant", func(c *zip.Ctx) error {
		seen = c.Header("Origin")
		return c.NoContent(http.StatusOK)
	})
	rq := httptest.NewRequest(http.MethodOptions, "/v1/base/link/acme/g1", nil)
	rq.Header.Set("Origin", "https://admitted.example")
	rq.Header.Set("Access-Control-Request-Method", "GET")
	resp, err := app.Test(rq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || seen != "https://admitted.example" || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("status %d, origin seen %q, edge answered %q", resp.StatusCode, seen, resp.Header.Get("Access-Control-Allow-Origin"))
	}
}
