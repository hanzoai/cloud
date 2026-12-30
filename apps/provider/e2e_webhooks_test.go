package provider

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	_ "hanzo.ai/cloud/apps/base"
	_ "hanzo.ai/base/modules/crm"
	"hanzo.ai/cloud/client"
	basepeer "hanzo.ai/cloud/client/base"
	eventpeer "hanzo.ai/cloud/client/event"
	"hanzo.ai/cloud/harness/basetest"
	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestProviderWebhooksEndToEndToRealBaseCRM exercises the complete event-driven
// ingestion pipeline with zero CRM/Base mocks:
// signed vendor webhook HTTP request -> signature verification -> provider CRM
// capture -> real Event peer + Cloud Lifecycle bus -> real SQLite Base CRM
// (`people` and `activities`).
func TestProviderWebhooksEndToEndToRealBaseCRM(t *testing.T) {
	basetest.Serve(t)
	// Drain all in-flight async CRM captures before basetest shuts down Base SQLite.
	t.Cleanup(func() {
		for range cap(crmCaptureSem) {
			crmCaptureSem <- struct{}{}
		}
		for range cap(crmCaptureSem) {
			<-crmCaptureSem
		}
	})
	ctx := context.Background()
	org := "acme"
	orgCtx := cloud.For(ctx, org)

	// Install the real `crm` module into the real SQLite Base for this org.
	if _, err := basepeer.BaseImport(orgCtx, &client.BaseImportIn{Module: "crm"}); err != nil {
		t.Fatalf("BaseImport crm: %v", err)
	}

	// Bind a real in-process event peer over the internal plane socket.
	var (
		evMu     sync.Mutex
		evEvents []client.EventIn
		evNotify = make(chan struct{}, 32)
	)
	evPeer := zip.New(zip.Config{AppName: eventpeer.App, Logger: luxlog.NewNoOpLogger()})
	evPeer.Post("/event/capture", func(_ context.Context, in *client.EventIn) (*client.EventCaptured, error) {
		evMu.Lock()
		evEvents = append(evEvents, *in)
		evMu.Unlock()
		select {
		case evNotify <- struct{}{}:
		default:
		}
		return &client.EventCaptured{Accepted: 1}, nil
	}, zip.WithOperationID(client.EventCapture))
	planetest.Bind(t, eventpeer.App, evPeer)

	// Record real Cloud lifecycle events emitted by provider webhooks & DMs.
	var (
		lcMu     sync.Mutex
		lcKinds  = map[string]bool{}
		lcNotify = make(chan struct{}, 32)
	)
	cloud.RegisterLifecycleSubscriber(func(_ context.Context, ev cloud.LifecycleEvent) {
		lcMu.Lock()
		lcKinds[string(ev.Kind)] = true
		lcMu.Unlock()
		select {
		case lcNotify <- struct{}{}:
		default:
		}
	})
	t.Cleanup(cloud.ResetLifecycleSubscribers)

	kc := newKMS(t)
	app := newApp(t, kc)

	// Seed connected accounts for all webhook-driven channels + tokens for outbound planeChatSend.
	now := time.Now().Unix()
	conns := []Connection{
		{Org: org, Provider: "youtube", ExternalID: "UC_E2E_YT", Label: "UC_E2E_YT", AccountLabel: "Hanzo YouTube", ConnectedAt: now},
		{Org: org, Provider: "tiktok", ExternalID: "tt_e2e_1", Label: "tt_e2e_1", AccountLabel: "Hanzo TikTok", ConnectedAt: now},
		{Org: org, Provider: "linkedin", ExternalID: "urn:li:org:777", Label: "urn:li:org:777", AccountLabel: "Hanzo LinkedIn", ConnectedAt: now},
		{Org: org, Provider: "threads", ExternalID: "th_e2e_1", Label: "th_e2e_1", AccountLabel: "Hanzo Threads", ConnectedAt: now},
		{Org: org, Provider: "facebook", ExternalID: "fb_pg_e2e", Label: "fb_pg_e2e", AccountLabel: "Hanzo FB Page", ConnectedAt: now},
		{Org: org, Provider: "instagram", ExternalID: "ig_e2e_1", Label: "ig_e2e_1", AccountLabel: "Hanzo IG", ConnectedAt: now},
		{Org: org, Provider: "x", ExternalID: "x_acct_e2e", Label: "x_acct_e2e", AccountLabel: "hanzoai", ConnectedAt: now},
	}
	for _, c := range conns {
		if err := mounted.State.store.Upsert(ctx, c); err != nil {
			t.Fatalf("upsert conn %s: %v", c.Provider, err)
		}
	}

	// Seal short test tokens for outbound planeChatSend over Graph / X API.
	sealToken := func(prov, extID, tok string) {
		if err := kmsPut(mounted, custodyPath(registry[prov], org, extID), accessSecret, []byte(tok)); err != nil {
			t.Fatalf("seal %s token: %v", prov, err)
		}
	}
	sealToken("facebook", "fb_pg_e2e", "fb-test-token")
	sealToken("instagram", "ig_e2e_1", "ig-test-token")
	sealToken("x", "x_acct_e2e", "x-test-token")

	// Start a local vendor API endpoint to receive outbound Meta Graph + X DM requests from planeChatSend.
	vendorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "dm_conversations") {
			_, _ = w.Write([]byte(`{"data":{"dm_conversation_id":"x_conv_1","dm_event_id":"x_out_msg_1"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"message_id":"meta_out_msg_1"}`))
	}))
	defer vendorSrv.Close()
	swap(t, &graphAPI, vendorSrv.URL)
	swap(t, &xDMBaseURL, vendorSrv.URL)

	// Configure webhook secrets and verify tokens cleanly.
	t.Setenv("YOUTUBE_WEBHOOK_VERIFY_TOKEN", "yt_v_tok")
	t.Setenv("YOUTUBE_WEBHOOK_SECRET", "yt_hmac_secret")
	t.Setenv("TIKTOK_WEBHOOK_SECRET", "tt_secret")
	t.Setenv("LINKEDIN_WEBHOOK_SECRET", "li_secret")
	t.Setenv("THREADS_WEBHOOK_VERIFY_TOKEN", "th_verify")
	t.Setenv("THREADS_APP_SECRET", "th_secret")
	t.Setenv("META_WEBHOOK_VERIFY_TOKEN", "meta_verify")
	t.Setenv("META_APP_SECRET", "meta_secret")
	t.Setenv("X_WEBHOOK_SECRET", "x_secret")

	postSigned := func(path, sigHeader, sigVal, contentType string, body []byte) {
		t.Helper()
		rq := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		rq.Header.Set("Content-Type", cmp.Or(contentType, "application/json"))
		if sigHeader != "" {
			rq.Header.Set(sigHeader, sigVal)
		}
		resp, err := app.Test(rq, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			t.Fatalf("POST %s status = %d", path, resp.StatusCode)
		}
	}

	// 1. YouTube WebSub verification + Atom XML push (SHA-1 header coverage too).
	if r := req(t, app, http.MethodGet, "/v1/provider/youtube/webhook?hub.mode=subscribe&hub.verify_token=yt_v_tok&hub.challenge=ch_yt_e2e", "", nil); r.Code != http.StatusOK || string(r.Body) != "ch_yt_e2e" {
		t.Fatalf("YT verify failed: %d (%s)", r.Code, r.Body)
	}
	ytXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns:yt="http://www.youtube.com/xml/schemas/2015" xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <yt:videoId>vid_e2e_1</yt:videoId>
    <yt:channelId>UC_E2E_YT</yt:channelId>
    <title>End-to-End Sovereign AI Benchmarks</title>
    <link rel="alternate" href="https://youtube.com/watch?v=vid_e2e_1"/>
    <author><name>Hanzo YouTube</name></author>
    <published>2026-12-29T18:00:00Z</published>
  </entry>
</feed>`)
	mac1 := hmac.New(sha1.New, []byte("yt_hmac_secret"))
	mac1.Write(ytXML)
	postSigned("/v1/provider/youtube/webhook", "X-Hub-Signature", "sha1="+hex.EncodeToString(mac1.Sum(nil)), "application/atom+xml", ytXML)

	// 2. TikTok signed webhook.
	ttPayload := []byte(`{"event":"video.publish","user_openid":"tt_e2e_1","create_time":1735490000,"content":"Real Base CRM TikTok webhook e2e"}`)
	postSigned("/v1/provider/tiktok/webhook", "TikTok-Signature", "t=1735490000,s="+hmacSHA256Hex("tt_secret", append([]byte("1735490000."), ttPayload...)), "", ttPayload)

	// 3. LinkedIn CRC challenge + signed webhook.
	if r := req(t, app, http.MethodGet, "/v1/provider/linkedin/webhook?challengeCode="+url.QueryEscape("e2e_chal"), "", nil); r.Code != http.StatusOK || !strings.Contains(string(r.Body), hmacSHA256Hex("li_secret", []byte("e2e_chal"))) {
		t.Fatalf("LinkedIn CRC failed: %d (%s)", r.Code, r.Body)
	}
	liPayload := []byte(`{"type":"COMMENT","organization":"urn:li:org:777","actor":"urn:li:person:zeekay","entityId":"li_cmt_e2e","text":"Shipping pure Rust QAT pipeline!","occurredAt":1735490005000}`)
	postSigned("/v1/provider/linkedin/webhook", "X-LI-Signature", "hmacsha256="+hmacSHA256Hex("li_secret", liPayload), "", liPayload)

	// 4. Threads verification + signed webhook.
	if r := req(t, app, http.MethodGet, "/v1/provider/threads/webhook?hub.mode=subscribe&hub.verify_token=th_verify&hub.challenge=ch_th", "", nil); r.Code != http.StatusOK || string(r.Body) != "ch_th" {
		t.Fatalf("Threads verify failed: %d", r.Code)
	}
	thPayload := []byte(`{"values":[{"field":"replies","value":{"id":"th_rep_1","owner_id":"th_e2e_1","text":"Threads E2E reply works!","username":"devbuilder","permalink":"https://threads.net/@devbuilder/post/1","timestamp":"2026-12-29T18:05:00Z"}}]}`)
	postSigned("/v1/provider/threads/webhook", metaMessagingSignatureHeader, metaSignaturePrefix+hmacSHA256Hex("th_secret", thPayload), "", thPayload)

	// 5. Meta Facebook Page messaging + changes[] AND Instagram messaging + changes[].
	metaPayload := []byte(`{
		"object":"page",
		"entry":[{
			"id":"fb_pg_e2e",
			"time":1735490100,
			"messaging":[{"sender":{"id":"psid_e2e_1"},"recipient":{"id":"fb_pg_e2e"},"timestamp":1735490100000,"message":{"mid":"mid_fb_e2e","text":"Hi from FB Messenger E2E"}}],
			"changes":[{"field":"feed","value":{"post_id":"pg_post_1","message":"FB Page feed post E2E","from":{"id":"fb_actor_1","name":"FB Fan"}}}]
		}]
	}`)
	postSigned("/v1/provider/meta/messaging/webhook", metaMessagingSignatureHeader, metaSignaturePrefix+hmacSHA256Hex("meta_secret", metaPayload), "", metaPayload)

	igPayload := []byte(`{
		"object":"instagram",
		"entry":[{
			"id":"ig_e2e_1",
			"time":1735490110,
			"messaging":[{"sender":{"id":"igsid_e2e_1"},"recipient":{"id":"ig_e2e_1"},"timestamp":1735490110000,"message":{"mid":"mid_ig_e2e","text":"Hi from IG Direct E2E"}}]
		}]
	}`)
	postSigned("/v1/provider/meta/messaging/webhook", metaMessagingSignatureHeader, metaSignaturePrefix+hmacSHA256Hex("meta_secret", igPayload), "", igPayload)

	// 6. X DM CRC + signed webhook.
	if r := req(t, app, http.MethodGet, "/v1/provider/x/dm/webhook?crc_token=x_e2e_crc", "", nil); r.Code != http.StatusOK {
		t.Fatalf("X CRC status = %d", r.Code)
	}
	xPayload := []byte(`{
		"for_user_id":"x_acct_e2e",
		"users":{"x_sender_9":{"id":"x_sender_9","screen_name":"xdev9","name":"X Builder"}},
		"direct_message_events":[{"type":"message_create","id":"x_in_e2e_1","created_timestamp":"1735490120000","message_create":{"target":{"recipient_id":"x_acct_e2e"},"sender_id":"x_sender_9","message_data":{"text":"Inbound X DM E2E"}}}]
	}`)
	xMac := hmac.New(sha256.New, []byte("x_secret"))
	xMac.Write(xPayload)
	postSigned("/v1/provider/x/dm/webhook", xWebhookSignatureHeader, "sha256="+base64.StdEncoding.EncodeToString(xMac.Sum(nil)), "", xPayload)

	// 7. Outbound planeChatSend for facebook, instagram, and x (unified provider transport).
	for _, tc := range []struct {
		prov, rcpt, acct, text, wantID string
	}{
		{"facebook", "psid_e2e_1", "fb_pg_e2e", "Outbound FB reply via ChatSend", "meta_out_msg_1"},
		{"instagram", "igsid_e2e_1", "ig_e2e_1", "Outbound IG reply via ChatSend", "meta_out_msg_1"},
		{"x", "x_sender_9", "x_acct_e2e", "Outbound X reply via ChatSend", "x_out_msg_1"},
	} {
		out, err := planeChatSend(orgCtx, &client.ChatSendIn{
			Org:      org,
			Provider: tc.prov,
			Channel:  tc.rcpt,
			Root:     tc.acct,
			Text:     tc.text,
		})
		if err != nil || out == nil || out.MessageID != tc.wantID {
			t.Fatalf("planeChatSend %s = (%+v, %v), want MessageID=%q", tc.prov, out, err, tc.wantID)
		}
	}

	// Reactively wait on Event peer notifications until all 11 captures settle in real SQLite Base `activities`
	// (8 webhook/change records + 3 outbound ChatSend replies).
	wantSources := []string{
		"youtube_wh:vid_e2e_1",
		"tiktok_wh:",
		"linkedin_wh:li_cmt_e2e",
		"threads_wh:th_rep_1",
		"meta_dm:facebook:mid_fb_e2e",
		"facebook_wh:pg_post_1",
		"meta_dm:instagram:mid_ig_e2e",
		"x_dm:x_in_e2e_1",
		"meta_dm:facebook:meta_out_msg_1",
		"meta_dm:instagram:meta_out_msg_1",
		"x_dm:x_out_msg_1",
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	var seenSources map[string]bool
	for {
		recs, err := basepeer.BaseList(orgCtx, &client.BaseListIn{
			Collection: "activities",
			PerPage:    100,
			SkipTotal:  true,
		})
		if err == nil && recs != nil {
			seenSources = map[string]bool{}
			for _, raw := range recs.Items {
				var row map[string]any
				if json.Unmarshal(raw, &row) == nil {
					if sid, _ := row["source_id"].(string); sid != "" {
						seenSources[sid] = true
					}
				}
			}
			allFound := true
			for _, ws := range wantSources {
				if strings.HasSuffix(ws, ":") {
					matched := false
					for k := range seenSources {
						if strings.HasPrefix(k, ws) {
							matched = true
							break
						}
					}
					if !matched {
						allFound = false
						break
					}
				} else if !seenSources[ws] {
					allFound = false
					break
				}
			}
			if allFound {
				break
			}
		}
		select {
		case <-evNotify:
		case <-timer.C:
			t.Fatalf("timed out waiting for Base CRM activities; got source_ids=%v", seenSources)
		}
	}

	// Verify people were resolved/upserted into real SQLite Base `people`.
	ppl, err := basepeer.BaseList(orgCtx, &client.BaseListIn{Collection: "people", PerPage: 100, SkipTotal: true})
	if err != nil || ppl == nil || len(ppl.Items) < 5 {
		t.Fatalf("expected >=5 Base people rows created from webhook senders, got %+v err=%v", ppl, err)
	}

	// Reactively wait on lcNotify until Cloud Lifecycle events arrive for every webhook & DM channel.
	wantKinds := []string{"crm.interaction.youtube", "crm.interaction.tiktok", "crm.interaction.linkedin", "crm.interaction.threads", "crm.interaction.facebook", "crm.interaction.instagram", "crm.interaction.x"}
	lcTimer := time.NewTimer(3 * time.Second)
	defer lcTimer.Stop()
	for {
		lcMu.Lock()
		missing := ""
		for _, wantKind := range wantKinds {
			if !lcKinds[wantKind] {
				missing = wantKind
				break
			}
		}
		lcMu.Unlock()
		if missing == "" {
			break
		}
		select {
		case <-lcNotify:
		case <-lcTimer.C:
			lcMu.Lock()
			t.Fatalf("missing lifecycle event %q; got %v", missing, lcKinds)
		}
	}

	// Verify real Event peer captured all webhook + DM events.
	evMu.Lock()
	evCount := len(evEvents)
	evMu.Unlock()
	if evCount < len(wantSources) {
		t.Fatalf("expected >=%d EventCapture records, got %d", len(wantSources), evCount)
	}
}
