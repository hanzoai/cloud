// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package sites

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zap-proto.io/zip"
)

func TestMiddlewareLiveStorefrontReadPassthroughAndWriteGuard(t *testing.T) {
	fr := &fakeResolver{
		found: true,
		site:  Site{Org: "carbon", Slug: "carbon", Bucket: "hanzo-sites", Prefix: "carbon/carbon", Status: "live"},
	}
	SetResolver(fr)
	defer SetResolver(nil)

	app := newTestApp(selfServer())

	// Strictly read-only published storefront catalog & fitment paths pass through
	// to the commerce router on both <slug>.hanzo.app and verified custom domains.
	for _, host := range []string{"carbon.hanzo.app", "carbondistrict.ie", "carbondistrict.co.uk"} {
		for _, path := range []string{
			"/v1/commerce/store/search-index",
			"/v1/commerce/store/regions",
			"/v1/commerce/store/collections",
			"/v1/commerce/store/product-categories",
			"/v1/commerce/store/products",
			"/v1/commerce/store/products/g80-front-lip",
			"/v1/commerce/store/locales",
			"/v1/commerce/vehicle",
			"/v1/commerce/fitment/eligible",
			"/v1/commerce/fitment/verdict",
		} {
			req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
			resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("GET %s%s: %v", host, path, err)
			}
			if resp.Header.Get("X-Sentinel") != "hit" {
				t.Fatalf("GET %s%s did not pass through to commerce (status %d)", host, path, resp.StatusCode)
			}
		}

		// Mutations and merchant/inventory paths must NOT pass through via sites.
		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/v1/commerce/store/products"},
			{http.MethodPost, "/v1/commerce/vehicle"},
			{http.MethodGet, "/v1/commerce/inventoryitem"},
			{http.MethodGet, "/v1/commerce/store/current"},
			{http.MethodGet, "/v1/commerce/product"},
		} {
			req := httptest.NewRequest(tc.method, "http://"+host+tc.path, nil)
			resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("%s %s%s: %v", tc.method, host, tc.path, err)
			}
			if resp.Header.Get("X-Sentinel") == "hit" {
				t.Fatalf("%s %s%s unexpectedly passed through sites middleware", tc.method, host, tc.path)
			}
		}
	}
}
