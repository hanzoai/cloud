// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package o11y

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	commoncfg "github.com/prometheus/common/config"
	"hanzo.ai/cloud/client"
	"hanzo.ai/o11y/pkg/alertmanager"
	"hanzo.ai/o11y/pkg/alertmanager/alertmanagerserver"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes"
	"hanzo.ai/o11y/pkg/valuer"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// alertsApp builds the receiver exactly as mountAlerts registers it, so the
// tests exercise the real route table and not the handlers in isolation.
func alertsApp(t *testing.T) *zip.App {
	t.Helper()
	recent = alertRing{}
	resetIncidents()
	prevInbox := inboxSyncFn
	inboxSyncFn = func(context.Context, *client.InboxTodoSyncIn) (*client.InboxTodoSyncOut, error) { return nil, nil }
	t.Cleanup(func() { inboxSyncFn = prevInbox })
	// A deterministic egress that always accepts. Without one the receiver now
	// answers 503 — which is the entire change, and is pinned by its own tests
	// below. Restored on cleanup so no test leaks a chain into the next.
	swapEgress(t, egress{name: "test", send: func(context.Context, string) error { return nil }})
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	mountAlerts(app)
	return app
}

// swapEgress installs a fixed chain for one test.
func swapEgress(t *testing.T, chain ...egress) {
	t.Helper()
	prev := egressChain
	egressChain = func() []egress { return chain }
	t.Cleanup(func() { egressChain = prev })
}

// post/get wrap the package's shared `do` helper (scope_test.go) so there is
// one request path in these tests.
func post(t *testing.T, app *zip.App, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	// the alert manager's own application
	req.Header.Set("X-User-Id", "app:admin/alertmanager")
	req.Header.Set("X-User-IsApp", "true")
	req.Header.Set("X-User-Owner", "admin")
	code, b := do(t, app, req)
	return code, string(b)
}

func get(t *testing.T, app *zip.App, path string) (int, string) {
	t.Helper()
	code, b := do(t, app, httptest.NewRequest(http.MethodGet, path, nil))
	return code, string(b)
}

// getAdmin is get as a platform administrator, who alone reads the alert trail.
func getAdmin(t *testing.T, app *zip.App, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-User-Id", "root")
	req.Header.Set("X-User-IsAdmin", "true")
	code, b := do(t, app, req)
	return code, string(b)
}

// The exact payload Alertmanager v0.27 posts, so the receipt is proven against
// the wire format rather than a hand-tuned fixture.
const pagePayload = `{
  "receiver": "lux-pager",
  "status": "firing",
  "alerts": [
    {"status":"firing",
     "labels":{"alertname":"LuxNetworkDown","severity":"critical","page":"true","network":"mainnet","instance":"luxd-0","brand":"lux"},
     "annotations":{"summary":"mainnet C-Chain has no reachable validator","description":"0/5 up"}}
  ],
  "commonLabels": {"brand":"lux","network":"mainnet","alertname":"LuxNetworkDown"},
  "commonAnnotations": {"summary":"mainnet C-Chain has no reachable validator"}
}`

func TestReceiptLineMatchesTheReplacedReceiver(t *testing.T) {
	var p webhook
	if err := json.Unmarshal([]byte(pagePayload), &p); err != nil {
		t.Fatal(err)
	}
	got := receipt("/v1/o11y/alerts/page", &p, p.Alerts[0])
	want := "ALERT-RECEIVED path=/v1/o11y/alerts/page receiver=lux-pager status=firing " +
		"alert=LuxNetworkDown severity=critical page=true network=mainnet instance=luxd-0 " +
		":: mainnet C-Chain has no reachable validator"
	if got != want {
		t.Fatalf("receipt mismatch\n got: %s\nwant: %s", got, want)
	}
}

// Every field has a defined stand-in when the payload omits it. These are the
// defaults the previous receiver used and operators' greps depend on them.
func TestReceiptDefaultsForAnEmptyPayload(t *testing.T) {
	var p webhook
	got := receipt("/v1/o11y/alerts/default", &p, alerts(&p)[0])
	want := "ALERT-RECEIVED path=/v1/o11y/alerts/default receiver=? status=? alert=? " +
		"severity=? page=- network=- instance=- :: "
	if got != want {
		t.Fatalf("defaults mismatch\n got: %q\nwant: %q", got, want)
	}
}

// No "alerts" key still yields one receipt, built from the common labels — a
// delivery that recorded nothing would be the one failure this cannot have.
func TestPayloadWithoutAlertsStillProducesOneReceipt(t *testing.T) {
	p := webhook{
		Receiver:          "lux-watchdog",
		Status:            "firing",
		CommonLabels:      map[string]string{"alertname": "Watchdog", "severity": "none"},
		CommonAnnotations: map[string]string{"summary": "dead-man switch"},
	}
	got := alerts(&p)
	if len(got) != 1 {
		t.Fatalf("want 1 synthetic alert, got %d", len(got))
	}
	line := receipt("/v1/o11y/alerts/watchdog", &p, got[0])
	if !strings.Contains(line, "alert=Watchdog") || !strings.Contains(line, ":: dead-man switch") {
		t.Fatalf("synthetic receipt lost the common labels: %s", line)
	}
	if !strings.Contains(line, "status=firing") {
		t.Fatalf("synthetic receipt must fall back to the payload status: %s", line)
	}
}

func TestPostAlwaysAnswersOKAndReplayShowsIt(t *testing.T) {
	a := alertsApp(t)

	code, body := getAdmin(t, a, "/v1/o11y/alerts/last")
	if code != 200 || body != "(none)" {
		t.Fatalf("empty replay: got %d %q, want 200 %q", code, body, "(none)")
	}

	for _, r := range []string{"default", "watchdog", "page", "slack"} {
		code, body := post(t, a, "/v1/o11y/alerts/"+r, pagePayload)
		if code != 200 || body != "ok" {
			t.Fatalf("POST /%s: got %d %q, want 200 %q", r, code, body, "ok")
		}
	}

	code, body = getAdmin(t, a, "/v1/o11y/alerts/last")
	if code != 200 {
		t.Fatalf("replay: got %d", code)
	}
	lines := strings.Split(body, "\n")
	// Two lines per delivery: the ARRIVAL receipt and the DELIVERY outcome.
	// Both, always — the pair is the record, and half of it was the bug.
	if len(lines) != 8 {
		t.Fatalf("want 8 lines (4 receipts + 4 outcomes), got %d:\n%s", len(lines), body)
	}
	for i, r := range []string{"default", "watchdog", "page", "slack"} {
		if !strings.HasPrefix(lines[i*2], "ALERT-RECEIVED path=/v1/o11y/alerts/"+r+" ") {
			t.Fatalf("line %d is not the %s receipt: %s", i*2, r, lines[i*2])
		}
		if !strings.HasPrefix(lines[i*2+1], "ALERT-DELIVERED via=test ") {
			t.Fatalf("line %d is not the %s outcome: %s", i*2+1, r, lines[i*2+1])
		}
	}
}

// A body Alertmanager could not have sent still proves the hop happened, so it
// is recorded rather than rejected: a 4xx here would make Alertmanager retry
// and the receipt would misreport how many pages were delivered.
func TestUnparseableBodyIsStillARecordedDelivery(t *testing.T) {
	a := alertsApp(t)
	code, body := post(t, a, "/v1/o11y/alerts/page", "not json at all")
	if code != 200 || body != "ok" {
		t.Fatalf("got %d %q, want 200 %q", code, body, "ok")
	}
	_, replayed := getAdmin(t, a, "/v1/o11y/alerts/last")
	if !strings.HasPrefix(replayed, "ALERT-RECEIVED path=/v1/o11y/alerts/page receiver=? status=?") {
		t.Fatalf("unparseable delivery not recorded: %q", replayed)
	}
}

func TestRingIsBoundedAndKeepsTheNewest(t *testing.T) {
	a := alertsApp(t)
	for i := range recentMax + 50 {
		body := fmt.Sprintf(`{"receiver":"r%d","alerts":[{"labels":{"alertname":"A%d"}}]}`, i, i)
		if code, _ := post(t, a, "/v1/o11y/alerts/page", body); code != 200 {
			t.Fatalf("post %d: %d", i, code)
		}
	}
	_, replayed := getAdmin(t, a, "/v1/o11y/alerts/last")
	lines := strings.Split(replayed, "\n")
	if len(lines) != recentMax {
		t.Fatalf("ring unbounded: %d lines, want %d", len(lines), recentMax)
	}
	// 250 posts × 2 lines each = 500; the ring keeps the last 200, so the oldest
	// survivor is line 300 — post 150's arrival receipt.
	if !strings.Contains(lines[0], "alert=A150") {
		t.Fatalf("oldest survivor should be A150, got: %s", lines[0])
	}
	// The newest line is the last post's DELIVERY outcome — the pair ends with
	// the fact about egress, which is the one an operator is reading for.
	if !strings.Contains(lines[len(lines)-1], fmt.Sprintf("receiver=r%d", recentMax+49)) {
		t.Fatalf("newest lost: %s", lines[len(lines)-1])
	}
	if !strings.Contains(lines[len(lines)-2], fmt.Sprintf("alert=A%d", recentMax+49)) {
		t.Fatalf("newest arrival lost: %s", lines[len(lines)-2])
	}
}

// The trail is the platform's: a stranger and an ordinary member are refused, the
// heartbeat stays public.
func TestTheTrailIsAPlatformAdministrators(t *testing.T) {
	a := alertsApp(t)
	for _, path := range []string{"/v1/o11y/incidents", "/v1/o11y/alerts/last"} {
		for name, h := range map[string]map[string]string{
			"anonymous": nil,
			"member":    {"X-User-Id": "u", "X-Org-Id": "acme"},
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			for k, v := range h {
				req.Header.Set(k, v)
			}
			if code, _ := do(t, a, req); code != http.StatusUnauthorized && code != http.StatusForbidden {
				t.Errorf("%s %s: %d", name, path, code)
			}
		}
		if code, _ := getAdmin(t, a, path); code != http.StatusOK {
			t.Errorf("an administrator %s: %d", path, code)
		}
	}
	if code, body := do(t, a, httptest.NewRequest(http.MethodGet, "/v1/o11y/alerts/heartbeat", nil)); code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Errorf("the heartbeat is public: %d %s", code, body)
	}
}

// The alert manager is the platform's own application: a validated application
// credential owned by the platform org. A person, a member's key or no credential at
// all is not, and the unidentified are counted.
func TestAlertSenderIsThePlatformsApplication(t *testing.T) {
	a := alertsApp(t)
	post := func(h map[string]string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/o11y/alerts/hanzo-slack", strings.NewReader(pagePayload))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range h {
			req.Header.Set(k, v)
		}
		code, _ := do(t, a, req)
		return code
	}
	before := anonymousAlerts.Load()
	if c := post(map[string]string{"X-User-Id": "app:admin/alertmanager", "X-User-IsApp": "true", "X-User-Owner": "admin"}); c != http.StatusOK {
		t.Fatalf("the alert manager: %d", c)
	}
	if anonymousAlerts.Load() != before {
		t.Fatal("the alert manager was counted as unidentified")
	}
	for name, h := range map[string]map[string]string{
		"none":   nil,
		"person": {"X-User-Id": "u", "X-User-Owner": "admin"},
		"member": {"X-User-Id": "app:acme/x", "X-User-IsApp": "true", "X-User-Owner": "acme"},
	} {
		if c := post(h); c != http.StatusUnauthorized && c != http.StatusForbidden {
			t.Errorf("%s was served: %d", name, c)
		}
		if anonymousAlerts.Load() == before {
			t.Errorf("%s was not counted", name)
		}
		before = anonymousAlerts.Load()
	}
}

// The token the alert manager reads is replaced whole, readable by us alone.
func TestAlertTokenFileIsReplacedAtomically(t *testing.T) {
	p := filepath.Join(t.TempDir(), alertTokenFile)
	for _, v := range []string{"one", "two"} {
		if err := writeFileAtomic(p, v); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		fi, _ := os.Stat(p)
		if string(b) != v || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%q %v", b, fi.Mode())
		}
	}
}

type fakeAlertmanagerStore struct {
	alertmanager.Alertmanager
	channels map[string][]*alertmanagertypes.Channel
	configs  map[string]*alertmanagertypes.Config
	updates  int
	setCalls int
}

func (f *fakeAlertmanagerStore) ListChannels(_ context.Context, orgID string) ([]*alertmanagertypes.Channel, error) {
	return f.channels[orgID], nil
}

func (f *fakeAlertmanagerStore) UpdateChannelByReceiverAndID(_ context.Context, orgID string, rcv *alertmanagertypes.Receiver, id valuer.UUID) error {
	for _, ch := range f.channels[orgID] {
		if ch.ID == id {
			if err := ch.Update(rcv); err != nil {
				return err
			}
			f.updates++
			if cfg := f.configs[orgID]; cfg != nil {
				_ = cfg.UpdateReceiver(rcv)
			}
			return nil
		}
	}
	return fmt.Errorf("channel %s not found", id.StringValue())
}

func (f *fakeAlertmanagerStore) GetConfig(_ context.Context, orgID string) (*alertmanagertypes.Config, error) {
	return f.configs[orgID], nil
}

func (f *fakeAlertmanagerStore) SetConfig(_ context.Context, cfg *alertmanagertypes.Config) error {
	f.configs[cfg.StoreableConfig().OrgID] = cfg
	f.setCalls++
	return nil
}

// Embedded Alertmanager must automatically attach o11y-alert.token to internal
// /v1/o11y/alerts/:receiver webhook URLs without weakening external auth or
// leaking the platform token to external webhook destinations.
func TestReconcileInternalAlertWebhooks(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"http://127.0.0.1:8000/v1/o11y/alerts/hanzo-slack", true},
		{"http://localhost:8000/v1/o11y/alerts/hanzo-slack", true},
		{"http://[::1]:8000/v1/o11y/alerts/page", true},
		{"http://cloud.hanzo.svc:8000/v1/o11y/alerts/hanzo-slack", true},
		{"http://cloud.hanzo.svc.cluster.local:8000/v1/o11y/alerts/hanzo-slack", true},
		{"http://o11y.zt:80/v1/o11y/alerts/hanzo-slack", true},
		{"http://cloud:8000/v1/o11y/alerts/hanzo-slack", true},
		{"https://hooks.slack.com/services/T000/B000/XXXX", false},
		{"https://evil.example.com/v1/o11y/alerts/hanzo-slack", false},
		{"http://169.254.169.254/v1/o11y/alerts/hanzo-slack", false},
		{"http://127.0.0.1:8000/v1/o11y/alerts/last", false},
		{"http://127.0.0.1:8000/v1/o11y/alerts/heartbeat", false},
		{"http://127.0.0.1:8000/v1/other/alerts", false},
	} {
		if got := isInternalAlertWebhookURL(tc.url); got != tc.want {
			t.Errorf("isInternalAlertWebhookURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}

	tokenPath := filepath.Join(t.TempDir(), alertTokenFile)
	if err := writeFileAtomic(tokenPath, "tok-iam-alertmanager-1"); err != nil {
		t.Fatal(err)
	}

	internalRcv, err := alertmanagertypes.NewReceiver(`{
		"name": "hanzo-slack",
		"webhook_configs": [{"url": "http://127.0.0.1:8000/v1/o11y/alerts/hanzo-slack"}]
	}`)
	if err != nil {
		t.Fatal(err)
	}
	externalRcv, err := alertmanagertypes.NewReceiver(`{
		"name": "external-webhook",
		"webhook_configs": [{"url": "https://hooks.example.com/v1/o11y/alerts/hanzo-slack"}]
	}`)
	if err != nil {
		t.Fatal(err)
	}

	orgID := "org-1"
	internalCh, err := alertmanagertypes.NewChannelFromReceiver(internalRcv, orgID)
	if err != nil {
		t.Fatal(err)
	}
	externalCh, err := alertmanagertypes.NewChannelFromReceiver(externalRcv, orgID)
	if err != nil {
		t.Fatal(err)
	}
	defAM := alertmanagerserver.NewConfig()
	amCfg, err := alertmanagertypes.NewConfigFromChannels(
		defAM.Global,
		defAM.Route,
		alertmanagertypes.Channels{internalCh, externalCh},
		orgID,
	)
	if err != nil {
		t.Fatal(err)
	}

	store := &fakeAlertmanagerStore{
		channels: map[string][]*alertmanagertypes.Channel{orgID: {internalCh, externalCh}},
		configs:  map[string]*alertmanagertypes.Config{orgID: amCfg},
	}

	n := reconcileInternalAlertWebhooks(context.Background(), store, []string{orgID}, tokenPath, luxlog.NewNoOpLogger())
	if n != 1 || store.updates != 1 {
		t.Fatalf("first reconcile: updated=%d channelUpdates=%d, want 1/1", n, store.updates)
	}

	// Idempotent: second reconcile makes zero writes.
	if n2 := reconcileInternalAlertWebhooks(context.Background(), store, []string{orgID}, tokenPath, luxlog.NewNoOpLogger()); n2 != 0 {
		t.Fatalf("second reconcile: updated=%d, want 0", n2)
	}

	// Verify internal receiver carries credentials_file and external receiver does NOT.
	parsedInternal, err := alertmanagertypes.NewReceiver(internalCh.Data)
	if err != nil {
		t.Fatal(err)
	}
	if parsedInternal.WebhookConfigs[0].HTTPConfig == nil {
		t.Fatal("internal receiver HTTPConfig is nil")
	}
	auth := parsedInternal.WebhookConfigs[0].HTTPConfig.Authorization
	if auth == nil || auth.Type != "Bearer" || auth.CredentialsFile != tokenPath {
		t.Fatalf("internal receiver authorization = %+v, want Bearer with %q", auth, tokenPath)
	}

	parsedExternal, err := alertmanagertypes.NewReceiver(externalCh.Data)
	if err != nil {
		t.Fatal(err)
	}
	if hc := parsedExternal.WebhookConfigs[0].HTTPConfig; hc != nil && hc.Authorization != nil {
		t.Fatalf("external receiver unexpectedly received authorization: %+v", hc.Authorization)
	}

	// Also verify stored alertmanager_config receiver carries the credentials_file.
	cfgRcv, err := store.configs[orgID].GetReceiver("hanzo-slack")
	if err != nil {
		t.Fatalf("GetReceiver(hanzo-slack): %v", err)
	}
	if cfgRcv.WebhookConfigs[0].HTTPConfig == nil || cfgRcv.WebhookConfigs[0].HTTPConfig.Authorization == nil ||
		cfgRcv.WebhookConfigs[0].HTTPConfig.Authorization.CredentialsFile != tokenPath {
		t.Fatalf("stored config receiver auth = %+v, want %q", cfgRcv.WebhookConfigs[0].HTTPConfig, tokenPath)
	}

	// End-to-end check: Prometheus HTTP client built from the reconciled HTTPConfig
	// reads the token file and sends Authorization: Bearer <token> on delivery.
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hc, err := commoncfg.NewClientFromConfig(*parsedInternal.WebhookConfigs[0].HTTPConfig, "webhook")
	if err != nil {
		t.Fatalf("NewClientFromConfig: %v", err)
	}
	resp, err := hc.Post(srv.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}
	_ = resp.Body.Close()
	if gotAuth != "Bearer tok-iam-alertmanager-1" {
		t.Fatalf("webhook Authorization header = %q, want %q", gotAuth, "Bearer tok-iam-alertmanager-1")
	}
}
