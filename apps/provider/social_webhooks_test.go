package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func hmacSHA256Hex(secret string, msg []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(msg)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestSocialWebhooks_YouTubeTikTokLinkedInThreadsAndMetaChanges(t *testing.T) {
	spy := installCRMCaptureSpy(t)
	app := newApp(t, newKMS(t))

	_ = mounted.State.store.Upsert(context.Background(), Connection{Org: "acme", Provider: "youtube", ExternalID: "UC_HANZO_1", Label: "UC_HANZO_1"})
	_ = mounted.State.store.Upsert(context.Background(), Connection{Org: "acme", Provider: "tiktok", ExternalID: "tt_open_1", Label: "tt_open_1"})
	_ = mounted.State.store.Upsert(context.Background(), Connection{Org: "acme", Provider: "linkedin", ExternalID: "urn:li:org:99", Label: "urn:li:org:99"})
	_ = mounted.State.store.Upsert(context.Background(), Connection{Org: "acme", Provider: "threads", ExternalID: "th_acct_1", Label: "th_acct_1"})
	_ = mounted.State.store.Upsert(context.Background(), Connection{Org: "acme", Provider: "facebook", ExternalID: "page-42", Label: "page-42"})

	// 1. YouTube WebSub verification & Atom push webhook
	t.Setenv("YOUTUBE_WEBHOOK_VERIFY_TOKEN", "yt_v_tok")
	t.Setenv("YOUTUBE_WEBHOOK_SECRET", "yt_hmac_secret")
	ytGet := req(t, app, http.MethodGet, "/v1/provider/youtube/webhook?hub.mode=subscribe&hub.verify_token=yt_v_tok&hub.challenge=ch_yt", "", nil)
	if ytGet.Code != http.StatusOK || string(ytGet.Body) != "ch_yt" {
		t.Fatalf("YT GET verify = %d (%s)", ytGet.Code, ytGet.Body)
	}
	atomXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns:yt="http://www.youtube.com/xml/schemas/2015" xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <yt:videoId>vid123</yt:videoId>
    <yt:channelId>UC_HANZO_1</yt:channelId>
    <title>Zen 7 Live Launch</title>
    <link rel="alternate" href="https://youtube.com/watch?v=vid123"/>
    <author><name>Hanzo AI</name><uri>https://youtube.com/channel/UC_HANZO_1</uri></author>
    <published>2026-12-29T12:00:00Z</published>
  </entry>
</feed>`)
	rqYT := httptest.NewRequest(http.MethodPost, "/v1/provider/youtube/webhook", bytes.NewReader(atomXML))
	rqYT.Header.Set("Content-Type", "application/atom+xml")
	rqYT.Header.Set("X-Hub-Signature", "sha256="+hmacSHA256Hex("yt_hmac_secret", atomXML))
	resp, err := app.Test(rqYT)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("YT POST webhook failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// 2. TikTok signed webhook
	t.Setenv("TIKTOK_WEBHOOK_SECRET", "tt_secret")
	ttBody := []byte(`{"event":"video.publish","user_openid":"tt_open_1","create_time":1735460000,"content":"Shipped Zen 7 Mini 1.75bpw"}`)
	rqTT := httptest.NewRequest(http.MethodPost, "/v1/provider/tiktok/webhook", bytes.NewReader(ttBody))
	rqTT.Header.Set("Content-Type", "application/json")
	rqTT.Header.Set("TikTok-Signature", "t=1735460000,s="+hmacSHA256Hex("tt_secret", append([]byte("1735460000."), ttBody...)))
	resp, err = app.Test(rqTT)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("TikTok POST webhook failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// 3. LinkedIn CRC + signed webhook
	t.Setenv("LINKEDIN_WEBHOOK_SECRET", "li_secret")
	liGet := req(t, app, http.MethodGet, "/v1/provider/linkedin/webhook?challengeCode="+url.QueryEscape("abc_123"), "", nil)
	if liGet.Code != http.StatusOK || !strings.Contains(string(liGet.Body), hmacSHA256Hex("li_secret", []byte("abc_123"))) {
		t.Fatalf("LinkedIn CRC = %d (%s)", liGet.Code, liGet.Body)
	}
	liBody := []byte(`{"type":"LEAD_GEN","organization":"urn:li:org:99","actor":"urn:li:person:dev1","entityId":"lead_1","text":"Requested enterprise trial","occurredAt":1735460001000}`)
	rqLI := httptest.NewRequest(http.MethodPost, "/v1/provider/linkedin/webhook", bytes.NewReader(liBody))
	rqLI.Header.Set("Content-Type", "application/json")
	rqLI.Header.Set("X-LI-Signature", "hmacsha256="+hmacSHA256Hex("li_secret", liBody))
	resp, err = app.Test(rqLI)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("LinkedIn POST webhook failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// 4. Threads signed webhook
	t.Setenv("THREADS_WEBHOOK_VERIFY_TOKEN", "th_v")
	t.Setenv("THREADS_APP_SECRET", "th_secret")
	thGet := req(t, app, http.MethodGet, "/v1/provider/threads/webhook?hub.mode=subscribe&hub.verify_token=th_v&hub.challenge=ch_th", "", nil)
	if thGet.Code != http.StatusOK || string(thGet.Body) != "ch_th" {
		t.Fatalf("Threads GET = %d (%s)", thGet.Code, thGet.Body)
	}
	thBody := []byte(`{"values":[{"field":"replies","value":{"id":"th_m1","owner_id":"th_acct_1","username":"builder","text":"Trying Hanzo MCP","timestamp":"2026-12-29T12:10:00Z"}}]}`)
	rqTH := httptest.NewRequest(http.MethodPost, "/v1/provider/threads/webhook", bytes.NewReader(thBody))
	rqTH.Header.Set("Content-Type", "application/json")
	rqTH.Header.Set("X-Hub-Signature-256", ghSign("th_secret", thBody))
	resp, err = app.Test(rqTH)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("Threads POST webhook failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// 5. Meta Page changes[] feed webhook alongside existing messaging
	t.Setenv("META_WEBHOOK_VERIFY_TOKEN", "meta_v")
	t.Setenv("META_APP_SECRET", "meta_secret")
	fbChange := []byte(`{"object":"page","entry":[{"id":"page-42","time":1735460050,"changes":[{"field":"feed","value":{"item":"comment","verb":"add","comment_id":"cmt_99","message":"Need GPU cluster pricing","from":{"id":"fb_u9","name":"Jordan Dev"}}}]}]}`)
	rqFB := httptest.NewRequest(http.MethodPost, "/v1/provider/meta/messaging/webhook", bytes.NewReader(fbChange))
	rqFB.Header.Set("Content-Type", "application/json")
	rqFB.Header.Set("X-Hub-Signature-256", ghSign("meta_secret", fbChange))
	resp, err = app.Test(rqFB)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("Meta change feed POST webhook failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	waitFor(t, 2*time.Second, func() bool {
		return spy.countEvents() == 5 && spy.countInteractions() == 5
	})
}
