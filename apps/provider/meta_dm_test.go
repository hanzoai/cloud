package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
)

type capturedCRMEvent struct {
	org string
	in  *client.EventIn
}

type crmCaptureSpy struct {
	mu           sync.Mutex
	seq          int
	events       []capturedCRMEvent
	contacts     []map[string]any
	convs        []map[string]any
	interactions []map[string]any
	byKey        map[string]string
}

func installCRMCaptureSpy(t *testing.T) *crmCaptureSpy {
	t.Helper()
	spy := &crmCaptureSpy{byKey: map[string]string{}}
	prevEvent := crmEventCaptureFn
	prevInst := crmFwInstalledFn
	prevFind := crmFwFindFn
	prevIngest := crmFwIngestFn

	crmEventCaptureFn = func(ctx context.Context, in *client.EventIn) (*client.EventCaptured, error) {
		spy.mu.Lock()
		defer spy.mu.Unlock()
		spy.events = append(spy.events, capturedCRMEvent{org: cloud.Who(ctx).Org, in: in})
		return &client.EventCaptured{Accepted: 1}, nil
	}
	crmFwInstalledFn = func(_ context.Context, _ *client.FwRef) (*client.FwInstalled, error) {
		return &client.FwInstalled{Installed: true}, nil
	}
	crmFwFindFn = func(ctx context.Context, in *client.FwFindIn) (*client.FwFound, error) {
		spy.mu.Lock()
		defer spy.mu.Unlock()
		k := cloud.Who(ctx).Org + "|" + in.Doctype + "|" + in.Field + "|" + in.Value
		return &client.FwFound{Name: spy.byKey[k]}, nil
	}
	crmFwIngestFn = func(ctx context.Context, in *client.FwIngestIn) (*client.FwIngested, error) {
		var row map[string]any
		_ = json.Unmarshal(in.Data, &row)
		spy.mu.Lock()
		defer spy.mu.Unlock()
		spy.seq++
		org := cloud.Who(ctx).Org
		name := fmt.Sprintf("%s-%d", strings.ToLower(strings.TrimPrefix(in.Doctype, "crm.")), spy.seq)
		row["_name"] = name
		row["_org"] = org
		switch in.Doctype {
		case crmDoctypeContact:
			spy.contacts = append(spy.contacts, row)
			if src, _ := row["source"].(string); src != "" {
				spy.byKey[org+"|"+in.Doctype+"|source|"+src] = name
			}
		case crmDoctypeConv:
			spy.convs = append(spy.convs, row)
			if thr, _ := row["external_thread_id"].(string); thr != "" {
				spy.byKey[org+"|"+in.Doctype+"|external_thread_id|"+thr] = name
			}
		case crmDoctypeInter:
			spy.interactions = append(spy.interactions, row)
			if ext, _ := row["external_id"].(string); ext != "" {
				spy.byKey[org+"|"+in.Doctype+"|external_id|"+ext] = name
			}
		}
		return &client.FwIngested{Name: name}, nil
	}

	t.Cleanup(func() {
		crmEventCaptureFn = prevEvent
		crmFwInstalledFn = prevInst
		crmFwFindFn = prevFind
		crmFwIngestFn = prevIngest
	})
	return spy
}

func (s *crmCaptureSpy) countEvents() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

func (s *crmCaptureSpy) countInteractions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.interactions)
}

func TestParseMetaMessagingWebhook(t *testing.T) {
	payload := []byte(`{
		"object": "instagram",
		"entry": [{
			"id": "",
			"messaging": [
				{"sender": {"id": "igsid-1"}, "recipient": {"id": "ig-acct-9"}, "timestamp": 1735000000, "message": {"mid": "mid.1", "text": "Hi from IG"}},
				{"sender": {"id": "ig-acct-9"}, "recipient": {"id": "igsid-1"}, "timestamp": 1735000001, "message": {"mid": "mid.echo", "text": "echo", "is_echo": true}},
				{"sender": {"id": "igsid-2"}, "recipient": {"id": "ig-acct-9"}, "timestamp": 1735000002, "message": {"mid": "mid.empty", "text": "   "}}
			]
		}]
	}`)
	msgs, err := ParseMetaMessagingWebhook(payload)
	if err != nil {
		t.Fatalf("ParseMetaMessagingWebhook: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d msgs, want 1: %+v", len(msgs), msgs)
	}
	if msgs[0].Surface != "instagram" || msgs[0].RecipientID != "ig-acct-9" || msgs[0].SenderID != "igsid-1" || msgs[0].Text != "Hi from IG" {
		t.Fatalf("parsed msg = %+v", msgs[0])
	}
}

func TestMetaDM_SendRoutesAndCRMCapture(t *testing.T) {
	spy := installCRMCaptureSpy(t)
	var mu sync.Mutex
	var hits []asked
	var igSeq int
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request, a asked) {
		mu.Lock()
		hits = append(hits, a)
		if a.Key == "POST /ig-1/messages" {
			igSeq++
		}
		seq := igSeq
		mu.Unlock()
		switch a.Key {
		case "POST /pg-1/messages":
			say(w, `{"recipient_id":"psid-77","message_id":"m_fb_1"}`)
		case "POST /ig-1/messages":
			say(w, fmt.Sprintf(`{"recipient_id":"igsid-88","message_id":"m_ig_%d"}`, seq))
		default:
			refuse(w, http.StatusNotFound, "unknown path")
		}
	})
	swap(t, &graphAPI, srv.URL)
	app := newApp(t, newKMS(t))

	// Unauthenticated callers are rejected fail-closed with 401.
	for _, path := range []string{"/v1/provider/meta/messaging/send", "/v1/provider/facebook/dm", "/v1/provider/instagram/dm"} {
		if r := req(t, app, http.MethodPost, path, "", map[string]any{"provider": "facebook", "recipient_id": "psid-1", "text": "hi"}); r.Code != http.StatusUnauthorized {
			t.Fatalf("%s unauth want 401, got %d (%s)", path, r.Code, r.Body)
		}
	}

	// Disconnected org gets 424 Failed Dependency rather than 500.
	if r := req(t, app, http.MethodPost, "/v1/provider/facebook/dm", "acme", map[string]any{"recipient_id": "psid-77", "text": "hello"}); r.Code != http.StatusFailedDependency {
		t.Fatalf("disconnected facebook dm want 424, got %d (%s)", r.Code, r.Body)
	}
	// Bad provider rejected 400.
	if r := req(t, app, http.MethodPost, "/v1/provider/meta/messaging/send", "acme", map[string]any{"provider": "threads", "recipient_id": "x", "text": "hi"}); r.Code != http.StatusBadRequest {
		t.Fatalf("bad provider want 400, got %d (%s)", r.Code, r.Body)
	}

	// Connect both Facebook Page and Instagram Professional accounts for acme.
	fbConn := Connection{Org: "acme", Provider: "facebook", ExternalID: "pg-1", Label: "pg-1", AccountLabel: "Acme Page", BotUserID: "page"}
	igConn := Connection{Org: "acme", Provider: "instagram", ExternalID: "ig-1", Label: "ig-1", AccountLabel: "@acme", BotUserID: "page"}
	if err := kmsPut(mounted, custodyPath(registry["facebook"], "acme", fbConn.Label), accessSecret, []byte("secret-fb-tok")); err != nil {
		t.Fatal(err)
	}
	if err := kmsPut(mounted, custodyPath(registry["instagram"], "acme", igConn.Label), accessSecret, []byte("secret-ig-tok")); err != nil {
		t.Fatal(err)
	}
	if err := mounted.State.store.Upsert(context.Background(), fbConn); err != nil {
		t.Fatal(err)
	}
	if err := mounted.State.store.Upsert(context.Background(), igConn); err != nil {
		t.Fatal(err)
	}

	// Facebook DM via dedicated route.
	fbRes := req(t, app, http.MethodPost, "/v1/provider/facebook/dm", "acme", map[string]any{
		"recipient_id": "psid-77",
		"text":         "Welcome to Hanzo!",
	})
	if fbRes.Code != http.StatusOK {
		t.Fatalf("facebook dm want 200, got %d (%s)", fbRes.Code, fbRes.Body)
	}
	var fbOut metaDMSendOut
	if err := json.Unmarshal(fbRes.Body, &fbOut); err != nil {
		t.Fatal(err)
	}
	if fbOut.Provider != "facebook" || fbOut.AccountID != "pg-1" || fbOut.MessageID != "m_fb_1" {
		t.Fatalf("facebook out = %+v", fbOut)
	}

	// Instagram DM via unified meta/messaging/send route.
	igRes := req(t, app, http.MethodPost, "/v1/provider/meta/messaging/send", "acme", map[string]any{
		"provider":     "instagram",
		"recipient_id": "igsid-88",
		"text":         "Thanks for reaching out on IG!",
	})
	if igRes.Code != http.StatusOK {
		t.Fatalf("instagram dm want 200, got %d (%s)", igRes.Code, igRes.Body)
	}
	waitFor(t, 2*time.Second, func() bool {
		return spy.countEvents() == 2 && spy.countInteractions() == 2
	})

	// Direct instagram surface route reuses the same Contact and Conversation.
	igSurfaceRes := req(t, app, http.MethodPost, "/v1/provider/instagram/dm", "acme", map[string]any{
		"recipient_id": "igsid-88",
		"text":         "Follow-up on IG",
	})
	if igSurfaceRes.Code != http.StatusOK {
		t.Fatalf("instagram surface dm want 200, got %d (%s)", igSurfaceRes.Code, igSurfaceRes.Body)
	}

	mu.Lock()
	if len(hits) != 3 {
		t.Fatalf("graph calls = %d, want 3", len(hits))
	}
	if got := hits[0].Header.Get("Authorization"); got != "Bearer secret-fb-tok" {
		t.Fatalf("fb auth header = %q", got)
	}
	if got := hits[1].Header.Get("Authorization"); got != "Bearer secret-ig-tok" {
		t.Fatalf("ig auth header = %q", got)
	}
	if strings.Contains(hits[0].Key, "secret-fb-tok") || strings.Contains(hits[0].Query.Encode(), "secret-fb-tok") {
		t.Fatal("token leaked in Graph request URL/query")
	}
	mu.Unlock()

	waitFor(t, 2*time.Second, func() bool {
		return spy.countEvents() == 3 && spy.countInteractions() == 3
	})
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.contacts) != 2 || len(spy.convs) != 2 {
		t.Fatalf("want 2 contacts & 2 conversations (reused across IG follow-up), got contacts=%d convs=%d", len(spy.contacts), len(spy.convs))
	}
	if spy.events[0].org != "acme" || spy.events[0].in.Name != "meta_dm_sent" {
		t.Fatalf("first event = %+v", spy.events[0].in)
	}
	if spy.interactions[0]["kind"] != "dm" || spy.interactions[0]["direction"] != "out" {
		t.Fatalf("interaction = %+v", spy.interactions[0])
	}
}

func TestMetaMessagingWebhook_VerifySignAndForward(t *testing.T) {
	app := newApp(t, newKMS(t))
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "facebook", ExternalID: "page-42", Label: "page-42",
	})
	_ = mounted.State.store.Upsert(context.Background(), Connection{
		Org: "acme", Provider: "instagram", ExternalID: "ig-99", Label: "ig-99",
	})

	// Unconfigured GET & POST fail closed with 503.
	t.Setenv("META_WEBHOOK_VERIFY_TOKEN", "")
	t.Setenv("META_APP_SECRET", "")
	r := req(t, app, http.MethodGet, "/v1/provider/meta/messaging/webhook?hub.mode=subscribe&hub.verify_token=tok&hub.challenge=ch1", "", nil)
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured GET want 503, got %d", r.Code)
	}
	r = req(t, app, http.MethodPost, "/v1/provider/meta/messaging/webhook", "", map[string]any{"object": "page"})
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured POST want 503, got %d", r.Code)
	}

	const verifyTok = "meta_verify_secret"
	const appSecret = "meta_app_hmac_secret"
	t.Setenv("META_WEBHOOK_VERIFY_TOKEN", verifyTok)
	t.Setenv("META_APP_SECRET", appSecret)

	// GET challenge verification.
	badGet := req(t, app, http.MethodGet, "/v1/provider/meta/messaging/webhook?hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=ch", "", nil)
	if badGet.Code != http.StatusUnauthorized {
		t.Fatalf("bad verify token want 401, got %d", badGet.Code)
	}
	okGet := req(t, app, http.MethodGet, "/v1/provider/meta/messaging/webhook?hub.mode=subscribe&hub.verify_token="+url.QueryEscape(verifyTok)+"&hub.challenge=echo_123", "", nil)
	if okGet.Code != http.StatusOK || string(okGet.Body) != "echo_123" {
		t.Fatalf("valid GET want 200 echo_123, got %d %q", okGet.Code, string(okGet.Body))
	}

	// POST signature enforcement (missing prefix, wrong digest -> 401).
	rawFB := []byte(`{"object":"page","entry":[{"id":"page-42","messaging":[{"sender":{"id":"psid-alice"},"recipient":{"id":"page-42"},"timestamp":1735000100,"message":{"mid":"mid.fb.1","text":"Hey, is enterprise pricing available?"}}]}]}`)
	rqNoSig := httptest.NewRequest(http.MethodPost, "/v1/provider/meta/messaging/webhook", bytes.NewReader(rawFB))
	rqNoSig.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(rqNoSig)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned POST want 401, got %d", resp.StatusCode)
	}

	sigBare := strings.TrimPrefix(ghSign(appSecret, rawFB), "sha256=")
	rqBare := httptest.NewRequest(http.MethodPost, "/v1/provider/meta/messaging/webhook", bytes.NewReader(rawFB))
	rqBare.Header.Set("Content-Type", "application/json")
	rqBare.Header.Set("X-Hub-Signature-256", sigBare)
	resp, err = app.Test(rqBare)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signature without sha256= prefix want 401, got %d", resp.StatusCode)
	}

	// Without any peer mounted (standalone), signed webhook still succeeds 200 and fails gracefully.
	rqUnmounted := httptest.NewRequest(http.MethodPost, "/v1/provider/meta/messaging/webhook", bytes.NewReader(rawFB))
	rqUnmounted.Header.Set("Content-Type", "application/json")
	rqUnmounted.Header.Set("X-Hub-Signature-256", ghSign(appSecret, rawFB))
	resp, err = app.Test(rqUnmounted)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("standalone signed webhook want 200 even without CRM peer, got %d", resp.StatusCode)
	}

	// With CRM + Event spy mounted: test both Facebook Page Messenger & Instagram Direct deliveries + unbound account isolation.
	spy := installCRMCaptureSpy(t)
	rawIG := []byte(`{"object":"instagram","entry":[{"id":"ig-99","messaging":[{"sender":{"id":"igsid-bob"},"recipient":{"id":"ig-99"},"timestamp":1735000200,"message":{"mid":"mid.ig.2","text":"Can we book a demo?"}}]},{"id":"ig-unbound","messaging":[{"sender":{"id":"igsid-other"},"recipient":{"id":"ig-unbound"},"timestamp":1735000201,"message":{"mid":"mid.ig.unbound","text":"Should not deliver"}}]}]}`)
	for _, body := range [][]byte{rawFB, rawIG} {
		rq := httptest.NewRequest(http.MethodPost, "/v1/provider/meta/messaging/webhook", bytes.NewReader(body))
		rq.Header.Set("Content-Type", "application/json")
		rq.Header.Set("X-Hub-Signature-256", ghSign(appSecret, body))
		r, err := app.Test(rq)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("signed webhook want 200, got %d", r.StatusCode)
		}
	}

	waitFor(t, 2*time.Second, func() bool {
		return spy.countEvents() == 2 && spy.countInteractions() == 2
	})
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if spy.events[0].org != "acme" || spy.events[0].in.Name != "meta_dm_received" || spy.events[0].in.Subject != "meta:facebook:psid-alice" {
		t.Fatalf("fb inbound event = %+v", spy.events[0])
	}
	if spy.events[1].org != "acme" || spy.events[1].in.Name != "meta_dm_received" || spy.events[1].in.Subject != "meta:instagram:igsid-bob" {
		t.Fatalf("ig inbound event = %+v", spy.events[1])
	}
	if spy.interactions[0]["channel"] != "facebook" || spy.interactions[0]["direction"] != "in" || spy.interactions[0]["kind"] != "dm" {
		t.Fatalf("fb crm interaction = %+v", spy.interactions[0])
	}
	if spy.interactions[1]["channel"] != "instagram" || spy.interactions[1]["direction"] != "in" || spy.interactions[1]["kind"] != "dm" {
		t.Fatalf("ig crm interaction = %+v", spy.interactions[1])
	}
}
