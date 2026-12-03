package notify

// A caller that loses the answer to "send this" (a timeout, a 502, a dropped
// connection) must be able to retry without the person getting the message twice.
// These hold the three things that let it, through the routes Use mounts: the same
// Idempotency-Key sends once, the same key with another message is 409, and a key
// is one org's.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hanzoai/cloud/internal/sqltest"
	"github.com/hanzoai/cloud/sdk"
	luxlog "github.com/luxfi/log"
	"github.com/zap-proto/zip"
)

// testMaster is the data-plane master a test deployment is given (cloud.Deps.MasterKey).
var testMaster = bytes.Repeat([]byte{0x5a}, 32)

// keyedApp mounts notify the way the host does — behind cloud.Bridge, with a data
// directory and a master — for two orgs whose only email provider is postbox, which
// records every message it is handed.
func keyedApp(t *testing.T) *zip.App {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	kms := fakeKMS{m: map[string]string{
		"orgs/acme/notify/postbox/token":   "tok",
		"orgs/globex/notify/postbox/token": "tok",
	}}
	if err := Use(app, cloud.Deps{KMS: kms, MasterKey: testMaster}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	return app
}

func receipt(text string) map[string]any {
	return map[string]any{"to": []string{"ana@acme.test"}, "channel": "email", "subject": "Receipt", "body": text}
}

func messageID(t *testing.T, raw []byte) string {
	t.Helper()
	var out notifyOutcome
	if err := json.Unmarshal(raw, &out); err != nil || out.MessageID == "" {
		t.Fatalf("not an outcome: %s (%v)", raw, err)
	}
	return out.MessageID
}

func TestASendUnderOneKeyGoesOutOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := keyedApp(t)
		before := len(posted)
		c1, b1 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-1", receipt("paid"))
		c2, b2 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-1", receipt("paid"))
		if c1 != http.StatusOK || c2 != http.StatusOK {
			t.Fatalf("first %d %s, repeat %d %s, want 200 both", c1, b1, c2, b2)
		}
		if !bytes.Equal(b1, b2) {
			t.Fatalf("the repeat answered another send: %s then %s", b1, b2)
		}
		if n := len(posted) - before; n != 1 {
			t.Fatalf("the provider was handed %d messages, want 1", n)
		}
	})
}

func TestAKeyUsedForAnotherSendIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := keyedApp(t)
		before := len(posted)
		if c, b := postKeyed(t, app, "/v1/notify/send/email?sync=true", "acme", "u_acme", "k-2", receipt("paid")); c != http.StatusOK {
			t.Fatalf("first: %d %s", c, b)
		}
		if c, b := postKeyed(t, app, "/v1/notify/send/email?sync=true", "acme", "u_acme", "k-2", receipt("refunded")); c != http.StatusConflict {
			t.Fatalf("another message under the same key: %d %s, want 409", c, b)
		}
		if n := len(posted) - before; n != 1 {
			t.Fatalf("the provider was handed %d messages, want 1", n)
		}
	})
}

func TestAnotherOrgsKeyIsItsOwn(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := keyedApp(t)
		before := len(posted)
		c1, b1 := postKeyed(t, app, "/v1/notify/send?sync=true", "acme", "u_acme", "k-3", receipt("paid"))
		c2, b2 := postKeyed(t, app, "/v1/notify/send?sync=true", "globex", "u_globex", "k-3", receipt("paid"))
		if c1 != http.StatusOK || c2 != http.StatusOK {
			t.Fatalf("acme %d %s, globex %d %s, want 200 both", c1, b1, c2, b2)
		}
		if messageID(t, b1) == messageID(t, b2) {
			t.Fatalf("globex was answered acme's send: %s", b2)
		}
		if n := len(posted) - before; n != 2 {
			t.Fatalf("the provider was handed %d messages, want 2: one per org", n)
		}
	})
}
