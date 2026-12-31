// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package settings

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/internal/iamtest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/oidctest"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestMain stands up the IAM that resolves two people's API keys before any test
// builds an identity boundary: the key resolver is one per binary. It reports the
// admin's key as an admin's, which changes nothing: a key is never an org admin.
func TestMain(m *testing.M) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		name, admin := "bob", "false"
		if strings.Contains(r.URL.RawQuery, "sk-ada") {
			name, admin = "ada", "true"
		}
		_, _ = w.Write([]byte(`{"status":"ok","data":{"owner":"acme","name":"` + name + `","org":"acme","isAdmin":` + admin + `,"scope":"","key":"k"}}`))
	}))
	for k, v := range map[string]string{"IAM_URL": srv.URL, "IAM_MINT_CLIENT_ID": "test", "IAM_MINT_CLIENT_SECRET": "test"} {
		_ = os.Setenv(k, v)
	}
	code := m.Run()
	srv.Close()
	os.Exit(code)
}

// settingsBehindIAM is the settings surface behind the real identity boundary,
// and a way to call it: a person's signed token or an API key.
func settingsBehindIAM(t *testing.T) (person func(name string, orgs ...map[string]any) string, call func(method, credential, product, body string) (int, string)) {
	t.Helper()
	store, err := openSettingsStore(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	iss := iamtest.New(t)
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, Logger: luxlog.NewNoOpLogger()})
	cloud.Identify(app, &cloud.Config{IAMIssuer: iamtest.Issuer, Discovery: oidctest.Discovery(iamtest.Issuer), DiscoveryClient: oidctest.Client(iamtest.Issuer, iss.URL)})
	routes(app, &service{store: store, kms: newFakeKMS(), log: luxlog.New("test")})

	person = func(name string, orgs ...map[string]any) string {
		return iss.Sign(t, iamtest.Claims{Sub: "uuid-" + name, PreferredUsername: name, Owner: orgs[0]["org"].(string), Orgs: orgs})
	}
	call = func(method, credential, product, body string) (int, string) {
		req := httptest.NewRequest(method, "/v1/settings/"+product, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("X-Org-Id", "acme") // eve's home is elsewhere; every call here is in acme
		code, b := send(t, app, req)
		return code, string(b)
	}
	return person, call
}

func in(org, role string) map[string]any { return map[string]any{"org": org, "role": role} }

// A member's profile and feedback are the member's own: each writes and reads
// their own document, which no other person reads or overwrites.
func TestAPersonsSettingsAreTheirOwn(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		person, call := settingsBehindIAM(t)
		bob, cyn, ada := person("bob", in("acme", "member")), person("cyn", in("acme", "member")), person("ada", in("acme", "admin"))

		for _, product := range []string{"profile", "feedback"} {
			for name, token := range map[string]string{"bob": bob, "cyn": cyn, "ada": ada} {
				if code, body := call(http.MethodPut, token, product, `{"config":{"by":"`+name+`"}}`); code != http.StatusOK || !strings.Contains(body, `"product":"`+product+`"`) {
					t.Fatalf("%s writes own %s: %d %s", name, product, code, body)
				}
			}
			for name, token := range map[string]string{"bob": bob, "cyn": cyn, "ada": ada} {
				if code, body := call(http.MethodGet, token, product, ""); code != http.StatusOK || !strings.Contains(body, `"by":"`+name+`"`) {
					t.Errorf("%s reads own %s: %d %s", name, product, code, body)
				}
			}
			// a secret belongs to no person's document
			if code, body := call(http.MethodPut, bob, product, `{"secrets":{"token":"s"}}`); code != http.StatusBadRequest {
				t.Errorf("a secret in %s: %d %s", product, code, body)
			}
		}

		// The same person's API key reads and writes that person's own document.
		if code, body := call(http.MethodGet, "sk-bob", "profile", ""); code != http.StatusOK || !strings.Contains(body, `"by":"bob"`) {
			t.Errorf("bob's key reads bob's profile: %d %s", code, body)
		}
		if code, body := call(http.MethodPut, "sk-bob", "profile", `{"config":{"by":"bob's key"}}`); code != http.StatusOK {
			t.Errorf("bob's key writes bob's profile: %d %s", code, body)
		}
		if _, body := call(http.MethodGet, bob, "profile", ""); !strings.Contains(body, `"by":"bob's key"`) {
			t.Errorf("bob does not see what his key wrote: %s", body)
		}
		if _, body := call(http.MethodGet, cyn, "profile", ""); !strings.Contains(body, `"by":"cyn"`) {
			t.Errorf("cyn's profile moved: %s", body)
		}
	})
}

// Every other product is the organization's: an owner or admin writes it, and no
// API key does, an admin's included. The shared vault is one of these.
func TestAnOrganizationsSettingsTakeAnAdmin(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		person, call := settingsBehindIAM(t)
		ada, bob := person("ada", in("acme", "admin")), person("bob", in("acme", "member"))
		eve := person("eve", in("globex", "admin"), in("acme", "member"))

		for _, product := range []string{"privacy", "platform-console", "models", "vault", "agent-resources", "app-nav", "anything-new"} {
			if code, body := call(http.MethodPut, ada, product, `{"config":{"by":"ada"}}`); code != http.StatusOK {
				t.Fatalf("admin writes %s: %d %s", product, code, body)
			}
			for name, credential := range map[string]string{"a member": bob, "another org's admin": eve, "a member's key": "sk-bob", "an admin's key": "sk-ada"} {
				if code, body := call(http.MethodPut, credential, product, `{"config":{"by":"x"}}`); code != http.StatusForbidden {
					t.Errorf("%s writes %s: %d %s, want 403", name, product, code, body)
				}
			}
			if code, body := call(http.MethodGet, bob, product, ""); code != http.StatusOK || !strings.Contains(body, `"by":"ada"`) {
				t.Errorf("member reads %s: %d %s", product, code, body)
			}
		}
	})
}
