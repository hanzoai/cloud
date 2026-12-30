package provider

// crm_base_bridge.go mirrors provider DM and GitHub PR capture events into
// each organization's Base CRM collections (people + activities) when Base CRM
// is installed, and exposes emitXDMInteraction for X Direct Messages.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/base"
	"hanzo.ai/cloud/sdk"
)

// Injectable for unit tests; defaults call Base over the internal peer plane.
var (
	crmBaseListFn   = base.BaseList
	crmBaseUpsertFn = base.BaseUpsert
	crmBaseMirrorFn = defaultCRMBaseMirror
)

// emitXDMInteraction forwards an inbound or outbound X (Twitter) Direct Message
// onto the event bus and CRM (both framework & Base CRM when installed).
func emitXDMInteraction(s *cloud.Service[state], org, direction, accountID, counterpartyID, handle, displayName, messageID, conversationID, text string, occurredAt time.Time) {
	if s == nil || org == "" {
		return
	}
	snippet := truncateSnippet(text, maxCRMSnippetLen)
	dir := cmp.Or(strings.TrimSpace(direction), "in")
	cleanHandle := strings.TrimPrefix(strings.TrimSpace(handle), "@")
	contactID := cmp.Or(cleanHandle, strings.TrimSpace(counterpartyID), "unknown")
	contactName := cmp.Or(strings.TrimSpace(displayName), func() string {
		if cleanHandle != "" {
			return "@" + cleanHandle
		}
		return "X " + contactID
	}())
	ext := cmp.Or(strings.TrimSpace(messageID), accountID+":"+contactID+":"+occurredAt.UTC().Format(time.RFC3339Nano))
	thread := cmp.Or(strings.TrimSpace(conversationID), "x:"+accountID+":"+contactID)
	eventName := "x_dm_received"
	title := "X DM received"
	if dir == "out" {
		eventName = "x_dm_sent"
		title = "X DM sent"
	}
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}

	dispatchCRMCapture(s, crmCapturePayload{
		org:         org,
		eventName:   eventName,
		eventID:     "x_dm:" + ext,
		subject:     "x:" + contactID,
		contactKey:  "x:" + contactID,
		contactName: contactName,
		contactTags: "x,dm",
		threadID:    thread,
		threadTitle: "X DM thread (" + cmp.Or(cleanHandle, accountID, contactID) + ")",
		externalID:  "x_dm:" + ext,
		channel:     "x_dm",
		provider:    "x",
		kind:        "dm",
		direction:   dir,
		interTitle:  title,
		body:        snippet,
		occurredAt:  occurredAt.UTC().Format(time.RFC3339),
		attrs: []client.Signal{
			{Name: "interaction_kind", Value: "x_dm"},
			{Name: "surface", Value: "x"},
			{Name: "account_id", Value: accountID},
			{Name: "sender_id", Value: contactID},
			{Name: "x_handle", Value: cleanHandle},
			{Name: "direction", Value: dir},
			{Name: "body_snippet", Value: snippet},
		},
		metadata: map[string]any{
			"kind":            "x_dm",
			"surface":         "x",
			"account_id":      accountID,
			"sender_id":       contactID,
			"x_handle":        cleanHandle,
			"direction":       dir,
			"conversation_id": thread,
			"body":            strings.TrimSpace(text),
			"body_snippet":    snippet,
		},
	})
}

func deterministicBaseCRMHash(prefix, key string) string {
	sum := sha256.Sum256([]byte(prefix + "\x00" + strings.ToLower(strings.TrimSpace(key))))
	return hex.EncodeToString(sum[:])[:15]
}

func baseStampUTC(rawRFC3339 string) string {
	t := time.Now().UTC()
	if rawRFC3339 != "" {
		if parsed, err := time.Parse(time.RFC3339, rawRFC3339); err == nil {
			t = parsed.UTC()
		}
	}
	return t.Format("2006-01-02 15:04:05.000Z")
}

func basePlatformFromPayload(p crmCapturePayload) string {
	if s := strings.ToLower(strings.TrimSpace(p.provider)); s != "" {
		return s
	}
	c := strings.ToLower(strings.TrimSpace(p.channel))
	return strings.TrimSuffix(c, "_dm")
}

// defaultCRMBaseMirror writes normalized person + activity rows to Base CRM if
// the organization already has CRM collections installed. Bare orgs and unit
// tests without Base skip silently.
func defaultCRMBaseMirror(ctx context.Context, p crmCapturePayload) {
	if crmBaseListFn == nil || crmBaseUpsertFn == nil || p.org == "" || p.externalID == "" {
		return
	}
	// Probe without side effects: BaseList on activities fails unless Base + crm module are installed.
	if _, err := crmBaseListFn(ctx, &client.BaseListIn{
		Collection: "activities",
		PerPage:    1,
		SkipTotal:  true,
	}); err != nil {
		return
	}

	platform := basePlatformFromPayload(p)
	handle := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(p.contactKey), platform+":"), "@")
	if handle == "" {
		handle = cmp.Or(strings.TrimSpace(p.subject), p.externalID)
	}
	personID := deterministicBaseCRMHash("person", platform+":"+handle)

	firstName, lastName, _ := strings.Cut(strings.Join(strings.Fields(p.contactName), " "), " ")
	outreach := "sent"
	if p.direction == "in" {
		outreach = "replied"
	}
	personRec := map[string]any{
		"id":        personID,
		"lifecycle": "lead",
		"outreach":  outreach,
		"contacted": baseStampUTC(p.occurredAt),
		"source":    p.channel,
		"enrichment": map[string]any{
			"socials": map[string]any{
				platform: handle,
			},
		},
	}
	if platform == "linkedin" && handle != "" {
		liURL := handle
		if !strings.Contains(liURL, "://") {
			liURL = "https://www.linkedin.com/in/" + strings.TrimPrefix(liURL, "@")
		}
		personRec["linkedin"] = map[string]any{
			"primaryLinkUrl":   liURL,
			"primaryLinkLabel": "@" + strings.TrimPrefix(handle, "@"),
		}
	}
	if firstName != "" || lastName != "" {
		personRec["name"] = map[string]any{
			"firstName": firstName,
			"lastName":  lastName,
		}
	}
	if platform == "x" && handle != "" {
		personRec["x"] = map[string]any{
			"primaryLinkUrl":   "https://x.com/" + strings.TrimPrefix(handle, "@"),
			"primaryLinkLabel": "@" + strings.TrimPrefix(handle, "@"),
		}
	}
	if rawPerson, err := json.Marshal(personRec); err == nil {
		_, _ = crmBaseUpsertFn(ctx, &client.BaseUpsertIn{
			Collection: "people",
			Source:     "webhook",
			Records:    []json.RawMessage{rawPerson},
		})
	}

	fullBody := p.body
	if p.metadata != nil {
		if b, _ := p.metadata["body"].(string); strings.TrimSpace(b) != "" {
			fullBody = strings.TrimSpace(b)
		}
	}
	actData := map[string]any{
		"status":   map[string]string{"in": "received", "out": "sent"}[cmp.Or(p.direction, "in")],
		"channel":  p.channel,
		"provider": platform,
		"raw_kind": cmp.Or(p.kind, "dm"),
	}
	if p.metadata != nil {
		for k, v := range p.metadata {
			if k == "body" {
				continue
			}
			actData[k] = v
		}
	}
	actRec := map[string]any{
		"id":        deterministicBaseCRMHash("activity", p.externalID),
		"kind":      baseSafeActivityKind(p.kind),
		"direction": cmp.Or(p.direction, "in"),
		"channel":   p.channel,
		"source_id": p.externalID,
		"subject":   cmp.Or(p.interTitle, p.threadTitle, p.channel),
		"snippet":   p.body,
		"body":      fullBody,
		"at":        baseStampUTC(p.occurredAt),
		"person":    personID,
		"thread_id": p.threadID,
		"data":      actData,
	}
	if rawAct, err := json.Marshal(actRec); err == nil {
		_, _ = crmBaseUpsertFn(ctx, &client.BaseUpsertIn{
			Collection: "activities",
			Key:        "source_id",
			Source:     "webhook",
			Records:    []json.RawMessage{rawAct},
		})
	}
}

func baseSafeActivityKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "email", "sms", "whatsapp", "chat", "call", "meeting", "note", "form", "order", "task", "booking", "system":
		return strings.ToLower(strings.TrimSpace(raw))
	case "dm", "social":
		return "chat"
	default:
		return "system"
	}
}
