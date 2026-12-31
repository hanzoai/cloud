package event

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zap-proto.io/zip"
)

// A public key writes its own event names, and neither a billing moment nor a
// revenue figure; the secret key writes both.
func TestAPublicKeyWritesNoMoney(t *testing.T) {
	const custom = `{"event":"level_completed","revenue":9,"properties":{"revenue":9,"level":3}}`
	const order = `{"event":"order_completed","revenue":99}`
	const invoice = `{"event":"invoice_paid"}`
	const disguised = `{"event":"$Invoice.Paid"}`
	for _, tc := range []struct {
		name, key, events string
		status            int
		names             string
		revenue           string
	}{
		{"custom and first-party names stay", "pk-site", custom + "," + order, http.StatusOK, "level_completed order_completed", ""},
		{"reserved names are dropped from a batch", "pk-site", invoice + "," + custom, http.StatusOK, "level_completed", ""},
		{"reserved alone is refused", "pk-site", invoice + "," + disguised, http.StatusForbidden, "", ""},
		{"the secret key writes them", "sk-server", invoice + "," + order, http.StatusOK, "invoice_paid order_completed", "99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := fakeWarehouse(t)
			prev := currentKeyResolver()
			SetKeyResolver(staticKeyResolver{"pk-site": {Org: "hanzo", Project: "site", KeepLocal: true}})
			org := resolveKeyOrg
			resolveKeyOrg = func(context.Context, string) (string, bool) { return "hanzo", true }
			t.Cleanup(func() { SetKeyResolver(prev); resolveKeyOrg = org })
			req := httptest.NewRequest(http.MethodPost, "/v1/event", strings.NewReader(`{"batch":[`+tc.events+`]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tc.key)
			if tc.key == "sk-server" {
				req.Header.Set("X-Org-Id", "hanzo")
				req.Header.Set("X-User-Id", "u")
			}
			resp, err := mountApp(t).Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			var names []string
			revenue := ""
			for _, f := range w.facts {
				names = append(names, f.name)
				revenue += f.attributes[revenueKey]
			}
			if got := strings.Join(names, " "); resp.StatusCode != tc.status || got != tc.names || revenue != tc.revenue {
				t.Fatalf("status %d names %q revenue %q, want %d %q %q", resp.StatusCode, got, revenue, tc.status, tc.names, tc.revenue)
			}
		})
	}
}
