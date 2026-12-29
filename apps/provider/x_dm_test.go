package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
)

func xSignWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestXDM_SendSyncWebhookAndBaseCRMMirror(t *testing.T) {
	spy := installCRMCaptureSpy(t)
	var baseMu sync.Mutex
	var baseUpserts []*client.BaseUpsertIn
	prevBaseList, prevBaseUpsert := crmBaseListFn, crmBaseUpsertFn
	crmBaseListFn = func(_ context.Context, _ *client.BaseListIn) (*client.BaseRecords, error) {
		return &client.BaseRecords{}, nil
	}
	crmBaseUpsertFn = func(_ context.Context, in *client.BaseUpsertIn) (*client.BaseUpserted, error) {
		baseMu.Lock()
		baseUpserts = append(baseUpserts, in)
		baseMu.Unlock()
		return &client.BaseUpserted{}, nil
	}
	t.Cleanup(func() {
		crmBaseListFn, crmBaseUpsertFn = prevBaseList, prevBaseUpsert
	})

	var mu sync.Mutex
	var lastAuth, lastPath string
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request, a asked) {
		mu.Lock()
		lastAuth = r.Header.Get("Authorization")
		lastPath = a.Key
		mu.Unlock()
		switch {
		case strings.HasPrefix(a.Key, "POST /dm_conversations/with/224499/messages"):
			say(w, `{"data":{"dm_conversation_id":"conv_x_1","dm_event_id":"ev_x_out_1"}}`)
		case strings.HasPrefix(a.Key, "GET /dm_events"):
			say(w, `{
				"data": [
					{
						"id": "ev_x_in_2",
						"event_type": "MessageCreate",
						"text": "Interested in Hanzo Cloud deployment",
						"created_at": "2026-12-29T10:00:00Z",
						"dm_conversation_id": "conv_x_2",
						"sender_id": "990011",
						"participant_ids": ["1500", "990011"]
					}
				],
				"includes": {
					"users": [
						{"id": "990011", "username": "devbuilder", "name": "Dev Builder"}
					]
				}
			}`)
		default:
			refuse(w, http.StatusNotFound, "unknown")
		}
	})
	swap(t, &xDMBaseURL, srv.URL)
	app := newApp(t, newKMS(t))

	// Connect an X account for acme.
	xConn := Connection{Org: "acme", Provider: "x", ExternalID: "1500", Label: "1500", AccountLabel: "acmehq"}
	if err := kmsPut(mounted, custodyPath(registry["x"], "acme", xConn.Label), accessSecret, []byte("secret-x-tok")); err != nil {
		t.Fatal(err)
	}
	if err := mounted.State.store.Upsert(context.Background(), xConn); err != nil {
		t.Fatal(err)
	}

	// 1. Outbound X DM send.
	res := req(t, app, http.MethodPost, "/v1/provider/x/dm", "acme", map[string]any{
		"recipient_id": "224499",
		"text":         "Hey! Happy to walk through Hanzo Cloud.",
	})
	if res.Code != http.StatusOK {
		t.Fatalf("POST /v1/provider/x/dm = %d (%s)", res.Code, res.Body)
	}
	var out xDMSendOut
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode send out: %v", err)
	}
	if out.MessageID != "ev_x_out_1" || out.ConversationID != "conv_x_1" {
		t.Fatalf("unexpected send out = %+v", out)
	}
	mu.Lock()
	if lastAuth != "Bearer secret-x-tok" || !strings.Contains(lastPath, "224499") {
		mu.Unlock()
		t.Fatalf("unexpected upstream request auth=%q path=%q", lastAuth, lastPath)
	}
	mu.Unlock()

	// 2. X DM polling sync.
	syncRes := req(t, app, http.MethodPost, "/v1/provider/x/dm/sync", "acme", map[string]any{"max_results": 25})
	if syncRes.Code != http.StatusOK {
		t.Fatalf("POST /v1/provider/x/dm/sync = %d (%s)", syncRes.Code, syncRes.Body)
	}
	var syncOut xDMSyncOut
	if err := json.Unmarshal(syncRes.Body, &syncOut); err != nil {
		t.Fatalf("decode sync out: %v", err)
	}
	if syncOut.Synced != 1 || len(syncOut.Events) != 1 || syncOut.Events[0].CounterpartyHandle != "devbuilder" {
		t.Fatalf("unexpected sync out = %+v", syncOut)
	}

	// 3. X Account Activity CRC & Signed Webhook.
	const whSecret = "x_webhook_secret_123"
	t.Setenv("X_WEBHOOK_SECRET", whSecret)
	crcRes := req(t, app, http.MethodGet, "/v1/provider/x/dm/webhook?crc_token="+url.QueryEscape("challenge_xyz"), "", nil)
	if crcRes.Code != http.StatusOK || !strings.Contains(string(crcRes.Body), `"response_token":"sha256=`) {
		t.Fatalf("CRC = %d (%s)", crcRes.Code, crcRes.Body)
	}

	rawWH := []byte(`{
		"for_user_id": "1500",
		"direct_message_events": [{
			"type": "message_create",
			"id": "ev_x_wh_3",
			"created_timestamp": "1735460000000",
			"message_create": {
				"target": {"recipient_id": "1500"},
				"sender_id": "778899",
				"message_data": {"text": "DM via X webhook!"}
			}
		}],
		"users": {
			"778899": {"id": "778899", "name": "Alice X", "screen_name": "alicex"}
		}
	}`)
	rq := httptest.NewRequest(http.MethodPost, "/v1/provider/x/dm/webhook", bytes.NewReader(rawWH))
	rq.Header.Set("Content-Type", "application/json")
	rq.Header.Set(xWebhookSignatureHeader, xSignWebhook(whSecret, rawWH))
	resp, err := app.Test(rq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("signed webhook want 200, got %d", resp.StatusCode)
	}

	// Verify all 3 DMs captured into framework CRM AND Base CRM (people + activities).
	waitFor(t, 2*time.Second, func() bool {
		baseMu.Lock()
		n := len(baseUpserts)
		baseMu.Unlock()
		return spy.countEvents() == 3 && n >= 6
	})

	baseMu.Lock()
	defer baseMu.Unlock()
	var seenActs []string
	for _, u := range baseUpserts {
		if u.Collection == "activities" {
			var act map[string]any
			_ = json.Unmarshal(u.Records[0], &act)
			seenActs = append(seenActs, act["source_id"].(string))
			if act["channel"] != "x_dm" || act["kind"] != "dm" {
				t.Fatalf("unexpected Base activity: %+v", act)
			}
		}
	}
	if len(seenActs) != 3 {
		t.Fatalf("want 3 Base CRM x_dm activities, got %d: %v", len(seenActs), seenActs)
	}
}
