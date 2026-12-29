package provider

// x_dm.go — X (Twitter) Direct Messages API v2 egress, polling sync, org HTTP
// endpoints, and signed X Account Activity CRC/webhook receiver.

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

// xDMSyncIn requests an on-demand sync of recent X Direct Message events into CRM.
type xDMSyncIn struct {
	// AccountID selects which connected X account to sync when multiple accounts exist.
	AccountID string `json:"account_id,omitempty" url:"-"`
	// MaxResults bounds how many recent DM events are fetched from X API v2 (1..100).
	MaxResults int `json:"max_results,omitempty" url:"-"`
}

// xDMEventItem summarizes a single synchronized X Direct Message event.
type xDMEventItem struct {
	// EventID is the unique X DM event identifier.
	EventID string `json:"event_id"`
	// ConversationID identifies the X DM thread.
	ConversationID string `json:"conversation_id,omitempty"`
	// Direction is "in" for inbound messages and "out" for outbound messages.
	Direction string `json:"direction"`
	// SenderID is the X user ID of the sender.
	SenderID string `json:"sender_id,omitempty"`
	// CounterpartyHandle is the resolved @username of the other participant when expanded.
	CounterpartyHandle string `json:"counterparty_handle,omitempty"`
	// CounterpartyName is the resolved display name of the other participant when expanded.
	CounterpartyName string `json:"counterparty_name,omitempty"`
	// Text is the plain-text DM message body.
	Text string `json:"text"`
	// CreatedAt is the RFC3339 timestamp of the DM event.
	CreatedAt string `json:"created_at,omitempty"`
}

// xDMSyncOut reports the result of syncing recent X DM events into CRM.
type xDMSyncOut struct {
	// Provider identifies the messaging network ("x").
	Provider string `json:"provider"`
	// AccountID is the connected X account external ID that was synced.
	AccountID string `json:"account_id,omitempty"`
	// Synced is the number of DM events forwarded to CRM during this sync.
	Synced int `json:"synced"`
	// Events holds the synchronized DM summaries.
	Events []xDMEventItem `json:"events"`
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

// SyncXDMs fetches recent X DM events for an org's connected X account via
// GET /2/dm_events and mirrors each message into CRM.
func SyncXDMs(ctx context.Context, org, accountID string, maxResults int) (string, []xDMEventItem, error) {
	if mounted == nil {
		return "", nil, errors.New("provider service not mounted")
	}
	if maxResults <= 0 {
		maxResults = 50
	} else if maxResults > 100 {
		maxResults = 100
	}
	tok, conn, err := tokenAndConn(mounted, ctx, org, xProvider, accountID)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", errXNotConnected, err)
	}
	if len(tok) == 0 {
		return "", nil, errXNotConnected
	}

	u := strings.TrimRight(xDMBaseURL, "/") + "/dm_events?" + url.Values{
		"dm_event.fields": {"id,text,event_type,created_at,dm_conversation_id,sender_id,participant_ids"},
		"expansions":      {"sender_id,participant_ids"},
		"user.fields":     {"id,username,name"},
		"max_results":     {strconv.Itoa(maxResults)},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(tok))

	res, err := postClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("x dm sync failed: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return "", nil, fmt.Errorf("x dm sync unauthorized (%d): verify dm.read scope on the connected X app", res.StatusCode)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", nil, fmt.Errorf("x dm sync failed (%d): %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Data []struct {
			ID             string   `json:"id"`
			Text           string   `json:"text"`
			EventType      string   `json:"event_type"`
			CreatedAt      string   `json:"created_at"`
			ConversationID string   `json:"dm_conversation_id"`
			SenderID       string   `json:"sender_id"`
			ParticipantIDs []string `json:"participant_ids"`
		} `json:"data"`
		Includes struct {
			Users []struct {
				ID       string `json:"id"`
				Username string `json:"username"`
				Name     string `json:"name"`
			} `json:"users"`
		} `json:"includes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", nil, fmt.Errorf("x dm sync decode failed: %w", err)
	}

	type xUser struct{ username, name string }
	users := make(map[string]xUser, len(parsed.Includes.Users))
	for _, u := range parsed.Includes.Users {
		users[u.ID] = xUser{username: u.Username, name: u.Name}
	}

	acctID := cmp.Or(conn.ExternalID, conn.Label, accountID)
	out := make([]xDMEventItem, 0, len(parsed.Data))
	for _, ev := range parsed.Data {
		if strings.TrimSpace(ev.Text) == "" {
			continue
		}
		if ev.EventType != "" && ev.EventType != "MessageCreate" {
			continue
		}
		dir := "in"
		counterpartyID := ev.SenderID
		if ev.SenderID != "" && ev.SenderID == conn.ExternalID {
			dir = "out"
			for _, pid := range ev.ParticipantIDs {
				if pid != "" && pid != conn.ExternalID {
					counterpartyID = pid
					break
				}
			}
		}
		if counterpartyID == "" {
			counterpartyID = ev.ConversationID
		}
		uinfo := users[counterpartyID]
		at := time.Now().UTC()
		if ts, err := time.Parse(time.RFC3339, ev.CreatedAt); err == nil {
			at = ts.UTC()
		}
		emitXDMInteraction(mounted, org, dir, acctID, counterpartyID, uinfo.username, uinfo.name, ev.ID, ev.ConversationID, ev.Text, at)
		out = append(out, xDMEventItem{
			EventID:            ev.ID,
			ConversationID:     ev.ConversationID,
			Direction:          dir,
			SenderID:           ev.SenderID,
			CounterpartyHandle: uinfo.username,
			CounterpartyName:   uinfo.name,
			Text:               ev.Text,
			CreatedAt:          at.Format(time.RFC3339),
		})
	}
	return acctID, out, nil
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

// xDMSync synchronizes recent X direct messages into the caller organization's
// CRM timeline.
func (o ops) xDMSync(ctx context.Context, in *xDMSyncIn) (*xDMSyncOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	var acct string
	var maxRes int
	if in != nil {
		acct = in.AccountID
		maxRes = in.MaxResults
	}
	acctID, events, err := SyncXDMs(ctx, org, acct, maxRes)
	if err != nil {
		if errors.Is(err, errXNotConnected) {
			return nil, zip.Errorf(http.StatusFailedDependency, "%s", err.Error())
		}
		return nil, zip.Errorf(http.StatusBadGateway, "%s", err.Error())
	}
	return &xDMSyncOut{
		Provider:  xProvider,
		AccountID: acctID,
		Synced:    len(events),
		Events:    events,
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
// X DM events into CRM.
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
