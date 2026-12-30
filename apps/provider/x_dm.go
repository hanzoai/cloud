package provider

// x_dm.go — X (Twitter) Direct Messages API v2 event-driven egress,
// Account Activity CRC verification, and signed webhook receiver (zero polling).

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const xWebhookSignatureHeader = "X-Twitter-Webhooks-Signature"

// xDMBaseURL is the base URL for X API v2 Direct Message requests (swappable in tests).
var xDMBaseURL = "https://api.x.com/2"

var errXNotConnected = errors.New("x account not connected")

// xDMSendIn is the payload for sending an outbound X Direct Message on behalf of
// the calling organization.
type xDMSendIn struct {
	// AccountID selects the org's connected X account ID or @username when more than one is connected.
	AccountID string `json:"account_id,omitempty" url:"-"`
	// RecipientID is the recipient's X numeric user ID (or conversation participant ID).
	RecipientID string `json:"recipient_id" url:"-"`
	// Text is the direct message body delivered to the recipient.
	Text string `json:"text" url:"-"`
}

// xDMSendOut summarizes an X Direct Message accepted by X API v2.
type xDMSendOut struct {
	// Provider identifies the messaging network ("x").
	Provider string `json:"provider"`
	// AccountID is the connected X account external ID that sent the message.
	AccountID string `json:"account_id,omitempty"`
	// RecipientID is the recipient's X user ID.
	RecipientID string `json:"recipient_id"`
	// MessageID is the X dm_event_id returned on delivery.
	MessageID string `json:"message_id,omitempty"`
	// ConversationID is the X dm_conversation_id returned on delivery.
	ConversationID string `json:"conversation_id,omitempty"`
}

type xDMSendResult struct {
	AccountID      string
	MessageID      string
	ConversationID string
}

// SendXDM sends a 1:1 Direct Message from the org's connected X account to
// recipientID via POST /2/dm_conversations/with/:participant_id/messages.
func SendXDM(ctx context.Context, org, accountID, recipientID, text string) (xDMSendResult, error) {
	if mounted == nil {
		return xDMSendResult{}, errors.New("provider service not mounted")
	}
	recipientID = strings.TrimSpace(recipientID)
	text = strings.TrimSpace(text)
	if recipientID == "" || text == "" {
		return xDMSendResult{}, errors.New("recipient_id and text are required")
	}
	tok, conn, err := tokenAndConn(mounted, ctx, org, xProvider, accountID)
	if err != nil {
		return xDMSendResult{}, fmt.Errorf("%w: %v", errXNotConnected, err)
	}
	if len(tok) == 0 {
		return xDMSendResult{}, errXNotConnected
	}

	endpoint := strings.TrimRight(xDMBaseURL, "/") + "/dm_conversations/with/" + url.PathEscape(recipientID) + "/messages"
	payload, _ := json.Marshal(map[string]any{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return xDMSendResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+string(tok))
	req.Header.Set("Content-Type", "application/json")

	res, err := postClient.Do(req)
	if err != nil {
		return xDMSendResult{}, fmt.Errorf("x dm request failed: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return xDMSendResult{}, fmt.Errorf("x dm unauthorized (%d): verify dm.write scope on the connected X app", res.StatusCode)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return xDMSendResult{}, fmt.Errorf("x dm failed (%d): %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Data struct {
			ConversationID string `json:"dm_conversation_id"`
			EventID        string `json:"dm_event_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &parsed)

	acctID := cmp.Or(conn.ExternalID, conn.Label, accountID)
	emitXDMInteraction(mounted, org, "out", acctID, recipientID, "", "", parsed.Data.EventID, parsed.Data.ConversationID, text, time.Now().UTC())
	return xDMSendResult{
		AccountID:      acctID,
		MessageID:      parsed.Data.EventID,
		ConversationID: parsed.Data.ConversationID,
	}, nil
}

// xDMSend sends a direct message over the caller organization's connected X
// (Twitter) account and captures the outbound interaction into CRM.
func (o ops) xDMSend(ctx context.Context, in *xDMSendIn) (*xDMSendOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil || strings.TrimSpace(in.RecipientID) == "" || strings.TrimSpace(in.Text) == "" {
		return nil, zip.ErrBadRequest("recipient_id and text are required")
	}
	sent, err := SendXDM(ctx, org, in.AccountID, in.RecipientID, in.Text)
	if err != nil {
		if errors.Is(err, errXNotConnected) {
			return nil, zip.Errorf(http.StatusFailedDependency, "%s", err.Error())
		}
		return nil, zip.Errorf(http.StatusBadGateway, "%s", err.Error())
	}
	return &xDMSendOut{
		Provider:       xProvider,
		AccountID:      sent.AccountID,
		RecipientID:    strings.TrimSpace(in.RecipientID),
		MessageID:      sent.MessageID,
		ConversationID: sent.ConversationID,
	}, nil
}

func xWebhookSigningSecret() string {
	return cmp.Or(env.Or("X_WEBHOOK_SECRET", ""), env.Or("TWITTER_WEBHOOK_SECRET", ""), xCreds().ClientSecret)
}

// xDMCRC answers X Account Activity API CRC verification challenges using HMAC-SHA256.
func xDMCRC(s *cloud.Service[state], c *zip.Ctx) error {
	secret := xWebhookSigningSecret()
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "X DM webhook signing secret not configured")
	}
	crcToken := strings.TrimSpace(c.Query("crc_token"))
	if crcToken == "" {
		return zip.ErrBadRequest("crc_token is required")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(crcToken))
	return c.JSON(http.StatusOK, map[string]string{
		"response_token": "sha256=" + base64.StdEncoding.EncodeToString(mac.Sum(nil)),
	})
}

// xDMWebhook verifies X Account Activity signatures and captures inbound/outbound
// X DM events into CRM in real time (zero polling).
func xDMWebhook(s *cloud.Service[state], c *zip.Ctx) error {
	secret := xWebhookSigningSecret()
	if secret == "" {
		return zip.Errorf(http.StatusServiceUnavailable, "X DM webhook signing secret not configured")
	}
	raw := slackReadBody(c)
	sigHeader := strings.TrimSpace(c.Header(xWebhookSignatureHeader))
	if !strings.HasPrefix(sigHeader, "sha256=") {
		return zip.ErrUnauthorized("invalid webhook signature")
	}
	gotSig, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sigHeader, "sha256="))
	if err != nil {
		return zip.ErrUnauthorized("invalid webhook signature")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return zip.ErrUnauthorized("webhook signature mismatch")
	}

	var envPayload struct {
		ForUserID           string `json:"for_user_id"`
		DirectMessageEvents []struct {
			Type             string `json:"type"`
			ID               string `json:"id"`
			CreatedTimestamp string `json:"created_timestamp"`
			MessageCreate    *struct {
				Target struct {
					RecipientID string `json:"recipient_id"`
				} `json:"target"`
				SenderID    string `json:"sender_id"`
				MessageData struct {
					Text string `json:"text"`
				} `json:"message_data"`
			} `json:"message_create"`
		} `json:"direct_message_events"`
		Users map[string]struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			ScreenName string `json:"screen_name"`
		} `json:"users"`
	}
	if err := json.Unmarshal(raw, &envPayload); err != nil {
		return zip.ErrBadRequest("malformed x webhook payload")
	}
	acctID := strings.TrimSpace(envPayload.ForUserID)
	org, ok := OrgForExternalID(xProvider, acctID)
	if !ok {
		return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": 0})
	}
	delivered := 0
	for _, ev := range envPayload.DirectMessageEvents {
		if ev.Type != "message_create" || ev.MessageCreate == nil {
			continue
		}
		text := strings.TrimSpace(ev.MessageCreate.MessageData.Text)
		if text == "" {
			continue
		}
		senderID := strings.TrimSpace(ev.MessageCreate.SenderID)
		recipientID := strings.TrimSpace(ev.MessageCreate.Target.RecipientID)
		dir := "in"
		counterpartyID := senderID
		if acctID != "" && senderID == acctID {
			dir = "out"
			counterpartyID = recipientID
		}
		if counterpartyID == "" {
			counterpartyID = senderID
		}
		uinfo := envPayload.Users[counterpartyID]
		at := time.Now().UTC()
		if ms, err := strconv.ParseInt(strings.TrimSpace(ev.CreatedTimestamp), 10, 64); err == nil && ms > 0 {
			if ms > 1e12 {
				at = time.UnixMilli(ms).UTC()
			} else {
				at = time.Unix(ms, 0).UTC()
			}
		}
		convID := "x:" + acctID + ":" + counterpartyID
		emitXDMInteraction(s, org, dir, acctID, counterpartyID, uinfo.ScreenName, uinfo.Name, ev.ID, convID, text, at)
		delivered++
	}
	return c.JSON(http.StatusOK, map[string]any{"ok": true, "delivered": delivered})
}
