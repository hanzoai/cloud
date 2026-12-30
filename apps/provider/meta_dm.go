package provider

// meta_dm.go — Facebook Page Messenger & Instagram Direct messaging egress,
// authenticated org HTTP endpoints, and signed Meta Messaging webhook receiver
// on the Meta Graph API (v21.0), alongside WhatsApp Cloud API in
// whatsapp_send.go and whatsapp_events.go.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	metaMessagingSignatureHeader = "X-Hub-Signature-256"
	metaSignaturePrefix          = "sha256="
)

var errMetaNotConnected = errors.New("meta account not connected")

// MetaInboundDM is one normalized inbound Direct Message from Facebook Page
// Messenger or Instagram Direct delivered via Meta Webhooks.
type MetaInboundDM struct {
	Surface     string `json:"surface"`      // "facebook" | "instagram"
	RecipientID string `json:"recipient_id"` // Page ID or IG Business Account ID
	SenderID    string `json:"sender_id"`    // PSID or IGSID
	MessageID   string `json:"message_id"`
	Text        string `json:"text"`
	Timestamp   int64  `json:"timestamp"`
}

// metaDMSendIn is the payload for sending an outbound Facebook Page Messenger
// or Instagram Direct message on behalf of the calling org.
type metaDMSendIn struct {
	// Provider names which Meta messaging surface to send over ("facebook" or "instagram").
	Provider string `json:"provider" url:"-"`
	// AccountID selects the org's connected Facebook Page ID or Instagram Professional account ID when more than one is connected.
	AccountID string `json:"account_id,omitempty" url:"-"`
	// RecipientID is the recipient's scoped user identifier (PSID for Facebook Page Messenger or IGSID for Instagram Direct).
	RecipientID string `json:"recipient_id" url:"-"`
	// Text is the plain-text direct message body delivered to the recipient.
	Text string `json:"text" url:"-"`
}

// metaSurfaceDMSendIn is the payload for sending an outbound DM on a specific
// Meta surface route (/facebook/dm or /instagram/dm).
type metaSurfaceDMSendIn struct {
	// AccountID selects the org's connected Facebook Page ID or Instagram Professional account ID when more than one is connected.
	AccountID string `json:"account_id,omitempty" url:"-"`
	// RecipientID is the recipient's scoped user identifier (PSID for Facebook Page Messenger or IGSID for Instagram Direct).
	RecipientID string `json:"recipient_id" url:"-"`
	// Text is the plain-text direct message body delivered to the recipient.
	Text string `json:"text" url:"-"`
}

// metaDMSendOut summarizes a Meta direct message accepted by the Graph API.
type metaDMSendOut struct {
	// Provider identifies the Meta messaging surface that accepted the message ("facebook" or "instagram").
	Provider string `json:"provider"`
	// AccountID is the connected Page ID or Instagram Professional account ID that sent the message.
	AccountID string `json:"account_id,omitempty"`
	// RecipientID is the recipient's PSID or IGSID.
	RecipientID string `json:"recipient_id"`
	// MessageID is the Graph API message identifier returned when Meta accepted delivery.
	MessageID string `json:"message_id,omitempty"`
}

// SendFacebookDM sends a direct message from an org's connected Facebook Page
// to a recipient PSID via POST /{page-id}/messages.
func SendFacebookDM(ctx context.Context, org, pageID, recipientPSID, text string) (string, error) {
	res, err := sendMetaGraphDM(ctx, org, "facebook", pageID, recipientPSID, text)
	return res.MessageID, err
}

// SendInstagramDM sends a direct message from an org's connected Instagram
// Professional account to a recipient IGSID via POST /{ig-id}/messages.
func SendInstagramDM(ctx context.Context, org, igID, recipientIGSID, text string) (string, error) {
	res, err := sendMetaGraphDM(ctx, org, "instagram", igID, recipientIGSID, text)
	return res.MessageID, err
}

type metaSendDetail struct {
	AccountID string
	MessageID string
}

func sendMetaGraphDM(ctx context.Context, org, prov, accountID, recipientID, text string) (metaSendDetail, error) {
	if strings.TrimSpace(recipientID) == "" || strings.TrimSpace(text) == "" {
		return metaSendDetail{}, fmt.Errorf("%s dm: recipient and text are required", prov)
	}
	if mounted == nil {
		return metaSendDetail{}, fmt.Errorf("%s dm: integrations plane is not mounted", prov)
	}
	tok, conn, err := tokenAndConn(mounted, ctx, org, prov, accountID)
	if err != nil || len(tok) == 0 {
		return metaSendDetail{}, fmt.Errorf("%w: org %s has no connected %s account", errMetaNotConnected, org, prov)
	}
	payload := map[string]any{
		"recipient":      map[string]string{"id": recipientID},
		"messaging_type": "RESPONSE",
		"message":        map[string]string{"text": text},
	}
	raw, _ := json.Marshal(payload)
	u := fmt.Sprintf("%s/%s/messages", strings.TrimRight(graphAPI, "/"), url.PathEscape(conn.ExternalID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return metaSendDetail{}, err
	}
	req.Header.Set("Authorization", "Bearer "+string(tok))
	req.Header.Set("Content-Type", "application/json")
	resp, err := postClient.Do(req)
	if err != nil {
		return metaSendDetail{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return metaSendDetail{}, fmt.Errorf("%s dm rejected (%d)", prov, resp.StatusCode)
	}
	var out struct {
		MessageID string `json:"message_id"`
	}
	_ = json.Unmarshal(b, &out)
	emitMetaDMInteraction(mounted, org, "out", prov, conn.ExternalID, recipientID, out.MessageID, text, time.Now().UTC())
	return metaSendDetail{AccountID: conn.ExternalID, MessageID: out.MessageID}, nil
}

// metaDMSend sends a Facebook Page Messenger or Instagram Direct message for the
// calling org via the org's connected Meta account and records the outbound DM
// interaction in the org's CRM/event plane.
func (o ops) metaDMSend(ctx context.Context, in *metaDMSendIn) (*metaDMSendOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("provider, recipient_id and text are required")
	}
	return o.dispatchMetaDM(ctx, org, in.Provider, in.AccountID, in.RecipientID, in.Text)
}

// facebookDMSend sends a Facebook Page Messenger direct message for the calling
// org via its connected Facebook Page and records the outbound DM interaction.
func (o ops) facebookDMSend(ctx context.Context, in *metaSurfaceDMSendIn) (*metaDMSendOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("recipient_id and text are required")
	}
	return o.dispatchMetaDM(ctx, org, "facebook", in.AccountID, in.RecipientID, in.Text)
}

// instagramDMSend sends an Instagram Direct message for the calling org via its
// connected Instagram Professional account and records the outbound DM interaction.
func (o ops) instagramDMSend(ctx context.Context, in *metaSurfaceDMSendIn) (*metaDMSendOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("recipient_id and text are required")
	}
	return o.dispatchMetaDM(ctx, org, "instagram", in.AccountID, in.RecipientID, in.Text)
}

func (o ops) dispatchMetaDM(ctx context.Context, org, prov, accountID, recipientID, text string) (*metaDMSendOut, error) {
	prov = strings.ToLower(strings.TrimSpace(prov))
	switch prov {
	case "facebook", "instagram":
	default:
		return nil, zip.ErrBadRequest("provider must be facebook or instagram")
	}
	recipientID = strings.TrimSpace(recipientID)
	if recipientID == "" || strings.TrimSpace(text) == "" {
		return nil, zip.ErrBadRequest("recipient_id and text are required")
	}
	res, err := sendMetaGraphDM(ctx, org, prov, strings.TrimSpace(accountID), recipientID, text)
	if err != nil {
		if errors.Is(err, errMetaNotConnected) {
			return nil, zip.Errorf(http.StatusFailedDependency, "%s", err.Error())
		}
		return nil, zip.Errorf(http.StatusBadGateway, "%s", err.Error())
	}
	return &metaDMSendOut{
		Provider:    prov,
		AccountID:   res.AccountID,
		RecipientID: recipientID,
		MessageID:   res.MessageID,
	}, nil
}

// metaMessagingVerify answers Meta's subscription verification GET challenge
// for Page Messenger and Instagram Direct webhooks.
func metaMessagingVerify(s *cloud.Service[state], c *zip.Ctx) error {
	want := env.Or("META_WEBHOOK_VERIFY_TOKEN", "")
	if want == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "meta messaging webhook not configured")
	}
	if c.Query("hub.mode") != "subscribe" || !hmac.Equal([]byte(c.Query("hub.verify_token")), []byte(want)) {
		return zip.ErrUnauthorized("bad meta verify token")
	}
	return c.String(http.StatusOK, c.Query("hub.challenge"))
}

// metaMessagingWebhook verifies X-Hub-Signature-256 with META_APP_SECRET over
// the raw request body, parses inbound Facebook Messenger & Instagram Direct
// DMs, resolves the owning org, and forwards each interaction into the CRM/event
// plane best-effort.
func metaMessagingWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	secret := env.Or("META_APP_SECRET", "")
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "meta messaging webhook not configured")
	}
	body := slackReadBody(c)
	sig := strings.TrimSpace(c.Header(metaMessagingSignatureHeader))
	if !strings.HasPrefix(sig, metaSignaturePrefix) || !signed(secret, body, sig) {
		return zip.ErrUnauthorized("bad meta signature")
	}
	msgs, err := ParseMetaMessagingWebhook(body)
	if err != nil {
		s.Log.Warn("meta dm: ignoring malformed webhook payload", "err", err)
		return c.JSON(http.StatusOK, map[string]any{"received": 0, "delivered": 0})
	}
	delivered := 0
	for _, m := range msgs {
		org, ok := OrgForExternalID(m.Surface, m.RecipientID)
		if !ok {
			s.Log.Warn("meta dm: inbound message for unbound account", "surface", m.Surface, "recipient", m.RecipientID)
			continue
		}
		var at time.Time
		if m.Timestamp > 0 {
			sec := m.Timestamp
			nsec := int64(0)
			if sec > 1e12 {
				nsec = (sec % 1000) * int64(time.Millisecond)
				sec /= 1000
			}
			at = time.Unix(sec, nsec).UTC()
		}
		emitMetaDMInteraction(s, org, "in", m.Surface, m.RecipientID, m.SenderID, m.MessageID, m.Text, at)
		delivered++
	}
	if changes, cerr := ParseMetaPageChanges(body); cerr == nil {
		for _, ev := range changes {
			org, ok := OrgForExternalID(ev.Surface, ev.AccountID)
			if !ok {
				continue
			}
			at := time.Now().UTC()
			if ev.Timestamp > 0 {
				sec := ev.Timestamp
				if sec > 1e12 {
					sec /= 1000
				}
				at = time.Unix(sec, 0).UTC()
			}
			title := fmt.Sprintf("%s Page %s", strings.ToUpper(ev.Surface[:1])+ev.Surface[1:], ev.Field)
			emitSocialWebhookInteraction(s, org, ev.Surface, ev.AccountID, ev.ActorID, ev.ActorName, ev.ExternalID, title, ev.Text, ev.Permalink, at)
			delivered++
		}
	}
	return c.JSON(http.StatusOK, map[string]any{"received": len(msgs), "delivered": delivered})
}

// ParseMetaMessagingWebhook extracts inbound Facebook Page ("page") and
// Instagram ("instagram") Direct Messages from a Meta Graph webhook payload.
func ParseMetaMessagingWebhook(body []byte) ([]MetaInboundDM, error) {
	var envelope struct {
		Object string `json:"object"`
		Entry  []struct {
			ID        string `json:"id"`
			Messaging []struct {
				Sender struct {
					ID string `json:"id"`
				} `json:"sender"`
				Recipient struct {
					ID string `json:"id"`
				} `json:"recipient"`
				Timestamp int64 `json:"timestamp"`
				Message   *struct {
					MID    string `json:"mid"`
					Text   string `json:"text"`
					IsEcho bool   `json:"is_echo"`
				} `json:"message"`
			} `json:"messaging"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	surface := "facebook"
	if envelope.Object == "instagram" {
		surface = "instagram"
	}
	var out []MetaInboundDM
	for _, entry := range envelope.Entry {
		for _, m := range entry.Messaging {
			if m.Message == nil || m.Message.IsEcho || strings.TrimSpace(m.Message.Text) == "" {
				continue
			}
			recipientID := strings.TrimSpace(entry.ID)
			if recipientID == "" {
				recipientID = strings.TrimSpace(m.Recipient.ID)
			}
			out = append(out, MetaInboundDM{
				Surface:     surface,
				RecipientID: recipientID,
				SenderID:    strings.TrimSpace(m.Sender.ID),
				MessageID:   strings.TrimSpace(m.Message.MID),
				Text:        m.Message.Text,
				Timestamp:   m.Timestamp,
			})
		}
	}
	return out, nil
}
