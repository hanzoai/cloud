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

func TestXDM_SendWebhookAndBaseCRMMirror(t *testing.T) {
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
		if strings.HasPrefix(a.Key, "POST /dm_conversations/with/224499/messages") {
			say(w, `{"data":{"dm_conversation_id":"conv_x_1","dm_event_id":"ev_x_out_1"}}`)
			return
		}
		refuse(w, http.StatusNotFound, "unknown")
	})
	swap(t, &xDMBaseURL, srv.URL)
	app := newApp(t, newKMS(t))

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

	// 2. Event-driven X Account Activity CRC & Signed Webhook (inbound + outbound echo).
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

	// Verify both event-driven paths captured into framework CRM AND Base CRM (people + activities).
	waitFor(t, 2*time.Second, func() bool {
		baseMu.Lock()
		n := len(baseUpserts)
		baseMu.Unlock()
		return spy.countEvents() == 2 && n >= 4
	})

	baseMu.Lock()
	defer baseMu.Unlock()
	var seenActs []string
	for _, u := range baseUpserts {
		if u.Collection == "activities" {
			var act map[string]any
			_ = json.Unmarshal(u.Records[0], &act)
			seenActs = append(seenActs, act["source_id"].(string))
			data, _ := act["data"].(map[string]any)
			if act["channel"] != "x_dm" || act["kind"] != "chat" || (data != nil && data["raw_kind"] != "dm") {
				t.Fatalf("unexpected Base activity: %+v", act)
			}
		}
	}
	if len(seenActs) != 2 {
		t.Fatalf("want 2 Base CRM x_dm activities, got %d: %v", len(seenActs), seenActs)
	}
}
