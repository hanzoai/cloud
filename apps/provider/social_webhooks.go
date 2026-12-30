package provider

// social_webhooks.go implements 100% event-driven, signature-verified inbound
// webhooks for YouTube Channels (WebSub/PubSubHubbub), TikTok Accounts, LinkedIn
// Pages/Leads, Threads, and Meta Page/Instagram change feeds (zero polling).

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"zap-proto.io/zip"
)

// MetaPageEvent is one normalized event pushed from Facebook Page or Instagram
// entry[].changes[] webhooks (feed posts, comments, mentions, leadgen forms).
type MetaPageEvent struct {
	Surface    string `json:"surface"` // "facebook" | "instagram"
	AccountID  string `json:"account_id"`
	Field      string `json:"field"`
	ExternalID string `json:"external_id"`
	ActorID    string `json:"actor_id,omitempty"`
	ActorName  string `json:"actor_name,omitempty"`
	Text       string `json:"text,omitempty"`
	Permalink  string `json:"permalink,omitempty"`
	Timestamp  int64  `json:"timestamp,omitempty"`
}

// ParseMetaPageChanges extracts feed/comment/mention/leadgen change events from
// a Meta Graph webhook envelope so Facebook Pages and Instagram accounts push
// non-DM activity into CRM in real time.
func ParseMetaPageChanges(body []byte) ([]MetaPageEvent, error) {
	var envelope struct {
		Object string `json:"object"`
		Entry  []struct {
			ID      string `json:"id"`
			Time    int64  `json:"time"`
			Changes []struct {
				Field string `json:"field"`
				Value struct {
					Item        string `json:"item"`
					Verb        string `json:"verb"`
					PostID      string `json:"post_id"`
					CommentID   string `json:"comment_id"`
					LeadgenID   string `json:"leadgen_id"`
					MediaID     string `json:"media_id"`
					Message     string `json:"message"`
					Text        string `json:"text"`
					Permalink   string `json:"permalink_url"`
					CreatedTime int64  `json:"created_time"`
					From        *struct {
						ID       string `json:"id"`
						Name     string `json:"name"`
						Username string `json:"username"`
					} `json:"from"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	surface := "facebook"
	if envelope.Object == "instagram" {
		surface = "instagram"
	}
	var out []MetaPageEvent
	for _, entry := range envelope.Entry {
		acct := strings.TrimSpace(entry.ID)
		if acct == "" {
			continue
		}
		for idx, ch := range entry.Changes {
			v := ch.Value
			extID := cmp.Or(v.CommentID, v.LeadgenID, v.PostID, v.MediaID, fmt.Sprintf("%s:%d:%d", ch.Field, cmp.Or(v.CreatedTime, entry.Time), idx))
			actorID := ""
			actorName := ""
			if v.From != nil {
				actorID = strings.TrimSpace(v.From.ID)
				actorName = cmp.Or(strings.TrimSpace(v.From.Name), strings.TrimSpace(v.From.Username))
			}
			text := cmp.Or(strings.TrimSpace(v.Message), strings.TrimSpace(v.Text), fmt.Sprintf("%s %s event on %s", surface, ch.Field, cmp.Or(v.Verb, "created")))
			ts := cmp.Or(v.CreatedTime, entry.Time)
			out = append(out, MetaPageEvent{
				Surface:    surface,
				AccountID:  acct,
				Field:      cmp.Or(strings.TrimSpace(ch.Field), "feed"),
				ExternalID: extID,
				ActorID:    actorID,
				ActorName:  actorName,
				Text:       text,
				Permalink:  strings.TrimSpace(v.Permalink),
				Timestamp:  ts,
			})
		}
	}
	return out, nil
}

func emitSocialWebhookInteraction(s *cloud.Service[state], org, prov, accountID, actorID, actorName, extID, title, text, permalink string, at time.Time) {
	if s == nil || org == "" {
		return
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	snippet := truncateSnippet(text, maxCRMSnippetLen)
	contact := cmp.Or(strings.TrimSpace(actorID), strings.TrimSpace(accountID), "webhook")
	contactName := cmp.Or(strings.TrimSpace(actorName), prov+" "+contact)
	fullExtID := prov + "_wh:" + cmp.Or(strings.TrimSpace(extID), at.Format(time.RFC3339Nano))

	dispatchCRMCapture(s, crmCapturePayload{
		org:         org,
		eventName:   prov + "_webhook",
		eventID:     fullExtID,
		subject:     prov + ":" + contact,
		contactKey:  prov + ":" + contact,
		contactName: contactName,
		contactTags: prov + ",webhook",
		threadID:    prov + ":" + cmp.Or(accountID, contact),
		threadTitle: title,
		externalID:  fullExtID,
		channel:     prov,
		provider:    prov,
		kind:        "social",
		direction:   "in",
		interTitle:  title,
		body:        snippet,
		occurredAt:  at.UTC().Format(time.RFC3339),
		attrs: []client.Signal{
			{Name: "interaction_kind", Value: prov + "_webhook"},
			{Name: "provider", Value: prov},
			{Name: "account_id", Value: accountID},
			{Name: "external_url", Value: permalink},
			{Name: "body_snippet", Value: snippet},
		},
		metadata: map[string]any{
			"kind":         prov + "_webhook",
			"provider":     prov,
			"account_id":   accountID,
			"actor_id":     actorID,
			"external_url": permalink,
			"body":         strings.TrimSpace(text),
			"body_snippet": snippet,
		},
	})
	cloud.EmitLifecycle(cloud.For(context.Background(), org), cloud.LifecycleEvent{
		Kind:   cloud.LifecycleKind("crm.interaction." + prov),
		Org:    org,
		Detail: fullExtID,
	})
}

func hmacHexEqual(sigHeader, prefix string, key, payload []byte, isSHA1 bool) bool {
	if !strings.HasPrefix(strings.ToLower(sigHeader), prefix) {
		return false
	}
	hexPart := sigHeader[len(prefix):]
	got, err := hex.DecodeString(strings.TrimSpace(hexPart))
	if err != nil {
		return false
	}
	var want []byte
	if isSHA1 {
		mac := hmac.New(sha1.New, key)
		mac.Write(payload)
		want = mac.Sum(nil)
	} else {
		mac := hmac.New(sha256.New, key)
		mac.Write(payload)
		want = mac.Sum(nil)
	}
	return hmac.Equal(got, want)
}

// youtubeWebhookVerify echoes PubSubHubbub / WebSub subscription challenges
// for YouTube Channel push notifications.
func youtubeWebhookVerify(_ *cloud.Service[state], c *zip.Ctx) error {
	mode := strings.TrimSpace(c.Query("hub.mode"))
	challenge := c.Query("hub.challenge")
	if (mode != "subscribe" && mode != "unsubscribe") || challenge == "" {
		return zip.ErrBadRequest("youtube webhook: hub.mode and hub.challenge required")
	}
	if tok := env.Or("YOUTUBE_WEBHOOK_VERIFY_TOKEN", ""); tok != "" {
		if !hmac.Equal([]byte(c.Query("hub.verify_token")), []byte(tok)) {
			return zip.ErrUnauthorized("bad youtube verify token")
		}
	}
	return c.String(http.StatusOK, challenge)
}

// youtubeWebhook receives signed WebSub Atom XML notifications when a connected
// YouTube Channel publishes or updates a video and records it in CRM (zero polling).
func youtubeWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	secret := env.Or("YOUTUBE_WEBHOOK_SECRET", "")
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "youtube webhook secret not configured")
	}
	raw := slackReadBody(c)
	sig := strings.TrimSpace(c.Header("X-Hub-Signature"))
	if !hmacHexEqual(sig, "sha1=", []byte(secret), raw, true) && !hmacHexEqual(sig, "sha256=", []byte(secret), raw, false) {
		return zip.ErrUnauthorized("invalid youtube webhook signature")
	}
	var feed struct {
		Entries []struct {
			VideoID   string `xml:"http://www.youtube.com/xml/schemas/2015 videoId"`
			ChannelID string `xml:"http://www.youtube.com/xml/schemas/2015 channelId"`
			Title     string `xml:"title"`
			Updated   string `xml:"updated"`
			Published string `xml:"published"`
			Author    struct {
				Name string `xml:"name"`
				URI  string `xml:"uri"`
			} `xml:"author"`
			Link struct {
				Href string `xml:"href,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal(raw, &feed); err != nil {
		return zip.ErrBadRequest("malformed youtube atom feed")
	}
	delivered := 0
	for _, entry := range feed.Entries {
		chID := strings.TrimSpace(entry.ChannelID)
		if chID == "" {
			continue
		}
		org, ok := OrgForExternalID("youtube", chID)
		if !ok {
			continue
		}
		at := time.Now().UTC()
		if rawTime := cmp.Or(strings.TrimSpace(entry.Published), strings.TrimSpace(entry.Updated)); rawTime != "" {
			if t, err := time.Parse(time.RFC3339, rawTime); err == nil {
				at = t.UTC()
			}
		}
		videoURL := cmp.Or(strings.TrimSpace(entry.Link.Href), "https://www.youtube.com/watch?v="+strings.TrimSpace(entry.VideoID))
		title := fmt.Sprintf("YouTube Video Event: %s", cmp.Or(strings.TrimSpace(entry.Title), entry.VideoID))
		emitSocialWebhookInteraction(s, org, "youtube", chID, chID, entry.Author.Name, cmp.Or(entry.VideoID, chID), title, entry.Title, videoURL, at)
		delivered++
	}
	return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": delivered})
}

// tiktokWebhook verifies TikTok-Signature (t=<unix>,s=<hmac_sha256_hex>) over
// `<timestamp>.<raw_body>` or `<raw_body>` and pushes TikTok video/comment events to CRM.
func tiktokWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	secret := cmp.Or(env.Or("TIKTOK_WEBHOOK_SECRET", ""), env.Or("TIKTOK_CLIENT_SECRET", ""))
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "tiktok webhook secret not configured")
	}
	raw := slackReadBody(c)
	sigHeader := strings.TrimSpace(c.Header("TikTok-Signature"))
	var tsPart, hexSig string
	for _, seg := range strings.Split(sigHeader, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(seg), "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "t":
			tsPart = strings.TrimSpace(v)
		case "s":
			hexSig = strings.TrimSpace(v)
		}
	}
	if hexSig == "" {
		return zip.ErrUnauthorized("missing tiktok signature")
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return zip.ErrUnauthorized("invalid tiktok signature")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	if tsPart != "" {
		mac.Write([]byte(tsPart + "."))
	}
	mac.Write(raw)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return zip.ErrUnauthorized("tiktok signature mismatch")
	}

	var payload struct {
		Event      string `json:"event"`
		UserOpenID string `json:"user_openid"`
		CreateTime int64  `json:"create_time"`
		Content    string `json:"content"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return zip.ErrBadRequest("malformed tiktok webhook payload")
	}
	openID := strings.TrimSpace(payload.UserOpenID)
	org, ok := OrgForExternalID("tiktok", openID)
	if !ok {
		return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": 0})
	}
	at := time.Now().UTC()
	if payload.CreateTime > 0 {
		at = time.Unix(payload.CreateTime, 0).UTC()
	}
	extID := fmt.Sprintf("%s:%s:%d", payload.Event, openID, payload.CreateTime)
	title := fmt.Sprintf("TikTok %s", cmp.Or(payload.Event, "event"))
	emitSocialWebhookInteraction(s, org, "tiktok", openID, openID, "TikTok Account", extID, title, cmp.Or(payload.Content, payload.Event), "", at)
	return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": 1})
}

// linkedinWebhookVerify answers LinkedIn webhook CRC challenge requests.
func linkedinWebhookVerify(_ *cloud.Service[state], c *zip.Ctx) error {
	secret := cmp.Or(env.Or("LINKEDIN_WEBHOOK_SECRET", ""), env.Or("LINKEDIN_CLIENT_SECRET", ""))
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "linkedin webhook secret not configured")
	}
	challenge := strings.TrimSpace(c.Query("challengeCode"))
	if challenge == "" {
		return zip.ErrBadRequest("challengeCode is required")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(challenge))
	return c.JSON(http.StatusOK, map[string]string{
		"challengeCode":     challenge,
		"challengeResponse": hex.EncodeToString(mac.Sum(nil)),
	})
}

// linkedinWebhook verifies X-LI-Signature and forwards LinkedIn Page/Lead events into CRM.
func linkedinWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	secret := cmp.Or(env.Or("LINKEDIN_WEBHOOK_SECRET", ""), env.Or("LINKEDIN_CLIENT_SECRET", ""))
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "linkedin webhook secret not configured")
	}
	raw := slackReadBody(c)
	sig := strings.TrimSpace(c.Header("X-LI-Signature"))
	if !hmacHexEqual(sig, "hmacsha256=", []byte(secret), raw, false) {
		return zip.ErrUnauthorized("invalid linkedin signature")
	}
	var payload struct {
		Type         string `json:"type"`
		Organization string `json:"organization"`
		Actor        string `json:"actor"`
		EntityID     string `json:"entityId"`
		Text         string `json:"text"`
		OccurredAt   int64  `json:"occurredAt"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return zip.ErrBadRequest("malformed linkedin webhook payload")
	}
	acct := strings.TrimSpace(cmp.Or(payload.Organization, payload.Actor))
	org, ok := OrgForExternalID("linkedin", acct)
	if !ok {
		return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": 0})
	}
	at := time.Now().UTC()
	if payload.OccurredAt > 0 {
		if payload.OccurredAt > 1e12 {
			at = time.UnixMilli(payload.OccurredAt).UTC()
		} else {
			at = time.Unix(payload.OccurredAt, 0).UTC()
		}
	}
	ext := cmp.Or(payload.EntityID, strconv.FormatInt(at.UnixNano(), 10))
	emitSocialWebhookInteraction(s, org, "linkedin", acct, payload.Actor, payload.Actor, ext, fmt.Sprintf("LinkedIn %s", cmp.Or(payload.Type, "event")), cmp.Or(payload.Text, payload.Type), "", at)
	return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": 1})
}

// threadsWebhookVerify echoes Meta Threads webhook verification challenges.
func threadsWebhookVerify(_ *cloud.Service[state], c *zip.Ctx) error {
	want := cmp.Or(env.Or("THREADS_WEBHOOK_VERIFY_TOKEN", ""), env.Or("META_WEBHOOK_VERIFY_TOKEN", ""))
	if want == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "threads webhook not configured")
	}
	if c.Query("hub.mode") != "subscribe" || !hmac.Equal([]byte(c.Query("hub.verify_token")), []byte(want)) {
		return zip.ErrUnauthorized("bad threads verify token")
	}
	return c.String(http.StatusOK, c.Query("hub.challenge"))
}

// threadsWebhook verifies X-Hub-Signature-256 and records Threads replies/mentions in CRM.
func threadsWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	secret := cmp.Or(env.Or("THREADS_APP_SECRET", ""), env.Or("META_APP_SECRET", ""))
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "threads webhook secret not configured")
	}
	body := slackReadBody(c)
	sig := strings.TrimSpace(c.Header(metaMessagingSignatureHeader))
	if !strings.HasPrefix(sig, metaSignaturePrefix) || !signed(secret, body, sig) {
		return zip.ErrUnauthorized("bad threads signature")
	}
	var envPayload struct {
		Values []struct {
			Field string `json:"field"`
			Value struct {
				ID        string `json:"id"`
				OwnerID   string `json:"owner_id"`
				Text      string `json:"text"`
				Username  string `json:"username"`
				Permalink string `json:"permalink"`
				Timestamp string `json:"timestamp"`
			} `json:"value"`
		} `json:"values"`
	}
	if err := json.Unmarshal(body, &envPayload); err != nil {
		return zip.ErrBadRequest("malformed threads webhook payload")
	}
	delivered := 0
	for _, v := range envPayload.Values {
		acct := strings.TrimSpace(v.Value.OwnerID)
		org, ok := OrgForExternalID("threads", acct)
		if !ok {
			continue
		}
		at := time.Now().UTC()
		if ts, err := time.Parse(time.RFC3339, v.Value.Timestamp); err == nil {
			at = ts.UTC()
		}
		emitSocialWebhookInteraction(s, org, "threads", acct, v.Value.Username, v.Value.Username, cmp.Or(v.Value.ID, acct), fmt.Sprintf("Threads %s", cmp.Or(v.Field, "mention")), v.Value.Text, v.Value.Permalink, at)
		delivered++
	}
	return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": delivered})
}
