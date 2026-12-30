package social

// crm_bridge.go mirrors connected social channels (Facebook Pages, YouTube
// Channels, TikTok Accounts, Instagram, LinkedIn, X, Threads, Pinterest, Reddit,
// Bluesky, Mastodon, etc.) and published posts into each organization's Base CRM
// (companies + activities) whenever CRM is installed for that org.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/base"
	"hanzo.ai/cloud/sdk"
)

// Injectable seams for unit tests without a running Base peer.
var (
	socialBaseListFn   = base.BaseList
	socialBaseUpsertFn = base.BaseUpsert
)

func deterministicCRMRecordID(prefix, key string) string {
	sum := sha256.Sum256([]byte(prefix + "\x00" + strings.ToLower(strings.TrimSpace(key))))
	return hex.EncodeToString(sum[:])[:15]
}

func providerDisplayLabel(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "facebook":
		return "Facebook Page"
	case "youtube":
		return "YouTube Channel"
	case "tiktok":
		return "TikTok Account"
	case "instagram":
		return "Instagram"
	case "linkedin":
		return "LinkedIn"
	case "x":
		return "X (Twitter)"
	case "threads":
		return "Threads"
	case "bluesky":
		return "Bluesky"
	case "mastodon":
		return "Mastodon"
	case "pinterest":
		return "Pinterest"
	case "reddit":
		return "Reddit"
	case "twitch":
		return "Twitch"
	case "discord", "discord-webhook":
		return "Discord"
	case "telegram", "telegram-bot":
		return "Telegram"
	case "slack":
		return "Slack"
	case "devto":
		return "Dev.to"
	case "hashnode":
		return "Hashnode"
	case "medium":
		return "Medium"
	case "hanzo-cms":
		return "Hanzo CMS"
	default:
		return provider
	}
}

func channelProfileURL(provider, handle, externalID string) (normalizedHandle, profileURL string) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	raw := cmp.Or(strings.TrimSpace(handle), strings.TrimSpace(externalID))
	h := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if strings.Contains(raw, "://") {
		return h, raw
	}
	if h == "" {
		return "", ""
	}
	switch prov {
	case "facebook":
		if externalID != "" && handle == "" {
			return externalID, "https://facebook.com/" + externalID
		}
		return h, "https://facebook.com/" + h
	case "youtube":
		if strings.HasPrefix(externalID, "UC") {
			return h, "https://youtube.com/channel/" + externalID
		}
		return h, "https://youtube.com/@" + h
	case "tiktok":
		return h, "https://www.tiktok.com/@" + h
	case "instagram":
		return h, "https://instagram.com/" + h
	case "linkedin":
		return h, "https://www.linkedin.com/in/" + h
	case "x":
		return h, "https://x.com/" + h
	case "threads":
		return h, "https://www.threads.net/@" + h
	case "bluesky":
		return h, "https://bsky.app/profile/" + h
	case "pinterest":
		return h, "https://www.pinterest.com/" + h
	case "reddit":
		return h, "https://www.reddit.com/user/" + strings.TrimPrefix(h, "u/")
	case "twitch":
		return h, "https://www.twitch.tv/" + h
	case "devto":
		return h, "https://dev.to/" + h
	case "medium":
		return h, "https://medium.com/@" + h
	default:
		return h, ""
	}
}

func hasBaseCRMInstalled(ctx context.Context) bool {
	if socialBaseListFn == nil {
		return false
	}
	_, err := socialBaseListFn(ctx, &client.BaseListIn{
		Collection: "activities",
		PerPage:    1,
		SkipTotal:  true,
	})
	return err == nil
}

func emitSocialLifecycle(ctx context.Context, kind cloud.LifecycleKind, org, detail string) {
	if org == "" {
		return
	}
	cloud.EmitLifecycle(cloud.For(context.WithoutCancel(ctx), org), cloud.LifecycleEvent{
		Kind:   kind,
		Org:    org,
		Detail: detail,
	})
}

func mirrorChannelAsync(ctx context.Context, org string, a socialAccount) {
	listFn := socialBaseListFn
	upsertFn := socialBaseUpsertFn
	detail := strings.ToLower(strings.TrimSpace(a.Provider)) + ":" + cmp.Or(strings.TrimSpace(a.ExternalID), strings.TrimSpace(a.Handle), a.ID)
	emitSocialLifecycle(ctx, cloud.LifecycleKind("social.channel.connected"), org, detail)
	bg, cancel := context.WithTimeout(cloud.For(context.WithoutCancel(ctx), org), 3*time.Second)
	go func() {
		defer cancel()
		mirrorChannelToCRMWith(bg, org, a, listFn, upsertFn)
	}()
}

func mirrorPostAsync(ctx context.Context, org string, p socialPost, postURL string) {
	listFn := socialBaseListFn
	upsertFn := socialBaseUpsertFn
	detail := strings.ToLower(strings.TrimSpace(p.Channel)) + ":" + p.ID
	emitSocialLifecycle(ctx, cloud.LifecycleKind("social.post.published"), org, detail)
	bg, cancel := context.WithTimeout(cloud.For(context.WithoutCancel(ctx), org), 3*time.Second)
	go func() {
		defer cancel()
		mirrorPostToCRMWith(bg, org, p, postURL, listFn, upsertFn)
	}()
}

func mirrorChannelToCRM(ctx context.Context, org string, a socialAccount) {
	mirrorChannelToCRMWith(ctx, org, a, socialBaseListFn, socialBaseUpsertFn)
}

func mirrorChannelToCRMWith(
	ctx context.Context,
	org string,
	a socialAccount,
	listFn func(context.Context, *client.BaseListIn) (*client.BaseRecords, error),
	upsertFn func(context.Context, *client.BaseUpsertIn) (*client.BaseUpserted, error),
) {
	if org == "" || a.Provider == "" || listFn == nil || upsertFn == nil {
		return
	}
	if _, err := listFn(ctx, &client.BaseListIn{Collection: "activities", PerPage: 1, SkipTotal: true}); err != nil {
		return
	}

	prov := strings.ToLower(strings.TrimSpace(a.Provider))
	key := cmp.Or(strings.TrimSpace(a.ExternalID), strings.TrimSpace(a.Handle), a.ID)
	compID := deterministicCRMRecordID("company", "social_channel:"+prov+":"+key)
	normHandle, profURL := channelProfileURL(prov, a.Handle, a.ExternalID)
	label := cmp.Or(strings.TrimSpace(a.Name), strings.TrimSpace(a.Handle), normHandle, providerDisplayLabel(prov))

	compRec := map[string]any{
		"id":   compID,
		"name": fmt.Sprintf("%s (%s)", label, providerDisplayLabel(prov)),
		"type": "prospect",
		"metafields": map[string]any{
			"kind":        "social_channel",
			"provider":    prov,
			"external_id": a.ExternalID,
			"handle":      a.Handle,
			"status":      cmp.Or(a.Status, "connected"),
			"channel_id":  a.ID,
		},
		"enrichment": map[string]any{
			"kind":        "social_channel",
			"provider":    prov,
			"external_id": a.ExternalID,
			"handle":      a.Handle,
			"status":      cmp.Or(a.Status, "connected"),
			"channel_id":  a.ID,
		},
	}
	if profURL != "" {
		compRec["domain"] = map[string]any{
			"primaryLinkUrl":   profURL,
			"primaryLinkLabel": providerDisplayLabel(prov),
		}
	}
	if rawComp, err := json.Marshal(compRec); err == nil {
		_, _ = upsertFn(ctx, &client.BaseUpsertIn{
			Collection: "companies",
			Source:     "webhook",
			Records:    []json.RawMessage{rawComp},
		})
	}

	sourceID := "social_channel:" + prov + ":" + key
	actRec := map[string]any{
		"id":        deterministicCRMRecordID("activity", sourceID),
		"kind":      "system",
		"direction": "in",
		"channel":   prov,
		"source_id": sourceID,
		"subject":   fmt.Sprintf("Connected %s: %s", providerDisplayLabel(prov), label),
		"snippet":   truncateSocialSnippet(fmt.Sprintf("%s connected for CRM omnichannel sync (%s)", label, profURL)),
		"body":      fmt.Sprintf("%s channel connected (%s · @%s)", providerDisplayLabel(prov), cmp.Or(a.Status, "connected"), cmp.Or(normHandle, key)),
		"at":        time.Now().UTC().Format("2006-01-02 15:04:05.000Z"),
		"company":   compID,
		"thread_id": "channel:" + prov + ":" + key,
		"data": map[string]any{
			"raw_kind":     "social",
			"provider":     prov,
			"external_id":  a.ExternalID,
			"handle":       a.Handle,
			"external_url": profURL,
			"channel_id":   a.ID,
			"status":       "connected",
		},
	}
	if rawAct, err := json.Marshal(actRec); err == nil {
		_, _ = upsertFn(ctx, &client.BaseUpsertIn{
			Collection: "activities",
			Key:        "source_id",
			Source:     "webhook",
			Records:    []json.RawMessage{rawAct},
		})
	}
}

func mirrorPostToCRM(ctx context.Context, org string, p socialPost, postURL string) {
	mirrorPostToCRMWith(ctx, org, p, postURL, socialBaseListFn, socialBaseUpsertFn)
}

func mirrorPostToCRMWith(
	ctx context.Context,
	org string,
	p socialPost,
	postURL string,
	listFn func(context.Context, *client.BaseListIn) (*client.BaseRecords, error),
	upsertFn func(context.Context, *client.BaseUpsertIn) (*client.BaseUpserted, error),
) {
	if org == "" || p.ID == "" || listFn == nil || upsertFn == nil {
		return
	}
	if _, err := listFn(ctx, &client.BaseListIn{Collection: "activities", PerPage: 1, SkipTotal: true}); err != nil {
		return
	}

	prov := strings.ToLower(strings.TrimSpace(p.Channel))
	sourceID := "social_post:" + p.ID
	snippet := truncateSocialSnippet(p.Content)
	actRec := map[string]any{
		"id":        deterministicCRMRecordID("activity", sourceID),
		"kind":      "chat",
		"direction": "out",
		"channel":   prov,
		"source_id": sourceID,
		"subject":   fmt.Sprintf("Published to %s: %s", providerDisplayLabel(prov), snippet),
		"snippet":   snippet,
		"body":      p.Content,
		"at":        time.Now().UTC().Format("2006-01-02 15:04:05.000Z"),
		"thread_id": cmp.Or(strings.TrimSpace(p.AccountID), "post:"+p.ID),
		"data": map[string]any{
			"raw_kind":     "social",
			"provider":     prov,
			"post_id":      p.ID,
			"account_id":   p.AccountID,
			"external_id":  p.ExternalID,
			"external_url": postURL,
			"status":       "sent",
		},
	}
	if rawAct, err := json.Marshal(actRec); err == nil {
		_, _ = upsertFn(ctx, &client.BaseUpsertIn{
			Collection: "activities",
			Key:        "source_id",
			Source:     "webhook",
			Records:    []json.RawMessage{rawAct},
		})
	}
}

func truncateSocialSnippet(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	r := []rune(s)
	if len(r) <= 140 {
		return s
	}
	return string(r[:139]) + "…"
}
