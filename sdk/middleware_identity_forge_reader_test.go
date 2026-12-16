package cloud

import (
	"net/http"
	"testing"
	"time"

	"zap-proto.io/zip"
)

// A cached verification must still be authorized on each call. Exercise the
// middleware before an otherwise permissive route, without a networked IAM.
func TestBuildReaderCannotActAsCloudTenant(t *testing.T) {
	v := &Boundary{claims: newIdentityCache()}
	future := time.Now().Add(time.Hour)
	reader := asProgram(tokenClaims("resource", "acme", "", false, future))
	reader.Subject = "admin/acme-forge-reader"
	reader.Azp = "acme-forge-reader"
	v.claims.put("reader", &reader)
	bySubject := reader
	bySubject.Azp = ""
	v.claims.put("by-subject", &bySubject)
	byClient := reader
	byClient.Subject = "admin/renamed"
	v.claims.put("by-client", &byClient)

	other := reader
	other.Subject, other.Azp = "admin/acme-cloud", "acme-cloud"
	v.claims.put("unrelated", &other)
	person := tokenClaims("acme-forge-reader", "acme", "user@example.org", false, future)
	person.Azp = reader.Azp
	v.claims.put("person", &person)

	app := zip.New(zip.Config{})
	app.Use(SanitizeIdentity(v))
	ok := func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]string{"org": c.Org()})
	}
	for _, path := range []string{"/v1/billing/balance", "/v1/ci/runs", "/v1/mcp", "/v1/iam/users", "/v1/kms/secrets"} {
		app.Raw(http.MethodGet, path, ok)
		app.Raw(http.MethodPost, path, ok)
	}
	for _, tc := range []struct {
		credential, method, path string
		want                     int
	}{
		{"reader", http.MethodGet, "/v1/billing/balance", http.StatusForbidden},
		{"reader", http.MethodGet, "/v1/ci/runs", http.StatusForbidden},
		{"reader", http.MethodPost, "/v1/mcp", http.StatusForbidden},
		{"reader", http.MethodPost, "/v1/iam/users", http.StatusForbidden},
		{"reader", http.MethodGet, "/v1/kms/secrets", http.StatusForbidden},
		{"by-subject", http.MethodGet, "/v1/ci/runs", http.StatusForbidden},
		{"by-client", http.MethodGet, "/v1/billing/balance", http.StatusForbidden},
		{"unrelated", http.MethodGet, "/v1/ci/runs", http.StatusOK},
		{"person", http.MethodGet, "/v1/billing/balance", http.StatusOK},
	} {
		if status, _ := send(t, app, tc.method, tc.path, tc.credential); status != tc.want {
			t.Errorf("%s %s %s: got %d, want %d", tc.credential, tc.method, tc.path, status, tc.want)
		}
	}
}
