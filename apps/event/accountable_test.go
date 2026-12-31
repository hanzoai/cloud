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

// Who stated an error fact is decided by the credential and carried to the bus:
// the org's secret key and a signed-in owner or admin are accountable; a public
// key, an anonymous caller and a plain member are not. No body can say so.
func TestOnlyAnAccountableSenderIsMarked(t *testing.T) {
	const body = `{"batch":[{"type":"error","accountable":true,"Accountable":true,"error":{"type":"E","message":"m"}}]}`
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{"public key", map[string]string{"Authorization": "Bearer pk-site"}, false},
		{"secret key", map[string]string{"Authorization": "Bearer sk-server", "X-Org-Id": "hanzo", "X-User-Id": "u"}, true},
		{"org admin", map[string]string{"X-Org-Id": "hanzo", "X-User-Id": "u", "X-User-IsOrgAdmin": "true"}, true},
		{"plain member", map[string]string{"X-Org-Id": "hanzo", "X-User-Id": "u"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := fakeWarehouse(t)
			prev := currentKeyResolver()
			SetKeyResolver(staticKeyResolver{"pk-site": {Org: "hanzo", Project: "site", KeepLocal: true}})
			org := resolveKeyOrg
			resolveKeyOrg = func(context.Context, string) (string, bool) { return "hanzo", true }
			t.Cleanup(func() { SetKeyResolver(prev); resolveKeyOrg = org })
			req := httptest.NewRequest(http.MethodPost, "/v1/event", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := mountApp(t).Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || len(w.facts) != 1 {
				t.Fatalf("status %d, %d facts", resp.StatusCode, len(w.facts))
			}
			if m := wire(w.facts[0]); m.Accountable != tc.want {
				t.Fatalf("accountable = %v, want %v", m.Accountable, tc.want)
			}
		})
	}
}
