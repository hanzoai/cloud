// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package settings

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/internal/iamtest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/oidctest"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// Changing an organization's settings takes its owner or admin, or a SuperAdmin;
// reading them takes membership. Driven through the real identity boundary with
// signed tokens, so the role is the one IAM states and not a test's header.
func TestOnlyAnOwnerOrAdminChangesSettings(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		store, err := openSettingsStore(t.TempDir())
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		iss := iamtest.New(t)
		app := zip.New(zip.Config{ReadBufferSize: 16 << 10, Logger: luxlog.NewNoOpLogger()})
		cloud.Identify(app, &cloud.Config{IAMIssuer: iamtest.Issuer, Discovery: oidctest.Discovery(iamtest.Issuer), DiscoveryClient: oidctest.Client(iamtest.Issuer, iss.URL)})
		routes(app, &service{store: store, log: luxlog.New("test")})

		type membership = map[string]any
		person := func(sub string, orgs ...membership) string {
			return iss.Sign(t, iamtest.Claims{Sub: sub, Name: sub, Owner: orgs[0]["org"].(string), Orgs: orgs})
		}
		in := func(org, role string) membership { return membership{"org": org, "role": role} }
		call := func(method, token, org, body string) (int, string) {
			req := httptest.NewRequest(method, "/v1/settings/privacy", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			if org != "" {
				req.Header.Set("X-Org-Id", org)
			}
			code, b := send(t, app, req)
			return code, string(b)
		}

		owner := person("ada", in("acme", "owner"))
		if code, body := call(http.MethodPut, owner, "", `{"config":{"zdrEnabled":true}}`); code != http.StatusOK {
			t.Fatalf("owner put: %d %s", code, body)
		}

		refused := map[string]string{
			"a member":                         person("bob", in("acme", "member")),
			"another org's admin, member here": person("eve", in("globex", "admin"), in("acme", "member")),
		}
		for who, token := range refused {
			if code, body := call(http.MethodPut, token, "acme", `{"config":{"zdrEnabled":false}}`); code != http.StatusForbidden {
				t.Errorf("%s put: %d %s, want 403", who, code, body)
			}
			if code, body := call(http.MethodGet, token, "acme", ""); code != http.StatusOK || !strings.Contains(body, `"zdrEnabled":true`) {
				t.Errorf("%s get: %d %s, want the unchanged setting", who, code, body)
			}
		}
		// An admin of another organization with no membership here never reaches
		// this organization's settings, whatever the request names.
		call(http.MethodPut, person("mal", in("initech", "admin")), "acme", `{"config":{"zdrEnabled":false}}`)
		if _, body := call(http.MethodGet, owner, "", ""); !strings.Contains(body, `"zdrEnabled":true`) {
			t.Errorf("another organization's admin changed acme: %s", body)
		}

		admins := map[string]string{
			"an admin":           person("cyn", in("acme", "admin")),
			"an admin by invite": person("dee", in("globex", "member"), in("acme", "admin")),
			"a SuperAdmin":       person("zed", in("admin", "admin")),
		}
		for who, token := range admins {
			if code, body := call(http.MethodPut, token, "acme", `{"config":{"zdrEnabled":true,"by":"`+who+`"}}`); code != http.StatusOK {
				t.Errorf("%s put: %d %s, want 200", who, code, body)
			}
		}
	})
}
