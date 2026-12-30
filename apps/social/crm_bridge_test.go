package social

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
)

func TestMirrorSocialChannelsAndPostsToBaseCRM(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		prevList, prevUpsert := socialBaseListFn, socialBaseUpsertFn
		t.Cleanup(func() {
			socialBaseListFn, socialBaseUpsertFn = prevList, prevUpsert
		})

		// 1. Bare org without Base CRM installed -> graceful no-op, zero panics.
		socialBaseListFn = func(context.Context, *client.BaseListIn) (*client.BaseRecords, error) {
			return nil, errors.New("crm not installed")
		}
		var upserted []*client.BaseUpsertIn
		socialBaseUpsertFn = func(_ context.Context, in *client.BaseUpsertIn) (*client.BaseUpserted, error) {
			upserted = append(upserted, in)
			return &client.BaseUpserted{}, nil
		}
		mirrorChannelToCRM(ctx, "acme", socialAccount{ID: "ch_fb", Provider: "facebook", ExternalID: "page_1", Handle: "AcmePage", Status: "connected"})
		if len(upserted) != 0 {
			t.Fatalf("bare org without CRM must not upsert records, got %d", len(upserted))
		}

		// 2. Installed CRM org -> Facebook Page, YouTube Channel, TikTok Account, and published post all mirror cleanly.
		var mu sync.Mutex
		socialBaseListFn = func(context.Context, *client.BaseListIn) (*client.BaseRecords, error) {
			return &client.BaseRecords{}, nil
		}
		socialBaseUpsertFn = func(_ context.Context, in *client.BaseUpsertIn) (*client.BaseUpserted, error) {
			mu.Lock()
			upserted = append(upserted, in)
			mu.Unlock()
			return &client.BaseUpserted{}, nil
		}

		channels := []socialAccount{
			{ID: "ch_fb", Provider: "facebook", ExternalID: "pg_42", Name: "Hanzo AI Page", Handle: "hanzoai", Status: "connected"},
			{ID: "ch_yt", Provider: "youtube", ExternalID: "UC123456", Name: "Hanzo AI YouTube", Handle: "hanzoai", Status: "connected"},
			{ID: "ch_tt", Provider: "tiktok", ExternalID: "tt_open_9", Name: "Hanzo TikTok", Handle: "@hanzo.ai", Status: "connected"},
		}
		for _, ch := range channels {
			mirrorChannelToCRM(ctx, "acme", ch)
		}
		mirrorPostToCRM(ctx, "acme", socialPost{
			ID:        "post_yt_1",
			AccountID: "ch_yt",
			Channel:   "youtube",
			Content:   "Zen 7 MoE benchmark walkthrough on Hanzo Cloud",
			Status:    http.StatusText(http.StatusOK),
		}, "https://youtube.com/watch?v=abc123")

		mu.Lock()
		defer mu.Unlock()
		// 3 channels * (1 company + 1 activity) + 1 published post activity = 7 upserts.
		if len(upserted) != 7 {
			t.Fatalf("want 7 Base CRM upserts, got %d", len(upserted))
		}

		var companies []map[string]any
		var acts []map[string]any
		for _, u := range upserted {
			var rec map[string]any
			if err := json.Unmarshal(u.Records[0], &rec); err != nil {
				t.Fatalf("unmarshal record: %v", err)
			}
			switch u.Collection {
			case "companies":
				companies = append(companies, rec)
			case "activities":
				acts = append(acts, rec)
			}
		}
		if len(companies) != 3 || len(acts) != 4 {
			t.Fatalf("companies=%d acts=%d, want 3 and 4", len(companies), len(acts))
		}
		var sawFB, sawYT, sawTT, sawPost bool
		for _, a := range acts {
			switch a["source_id"] {
			case "social_channel:facebook:pg_42":
				sawFB = a["channel"] == "facebook"
			case "social_channel:youtube:UC123456":
				sawYT = a["channel"] == "youtube"
			case "social_channel:tiktok:tt_open_9":
				sawTT = a["channel"] == "tiktok"
			case "social_post:post_yt_1":
				sawPost = a["channel"] == "youtube" && a["direction"] == "out"
			}
		}
		if !sawFB || !sawYT || !sawTT || !sawPost {
			t.Fatalf("missing mirrored records fb=%v yt=%v tt=%v post=%v", sawFB, sawYT, sawTT, sawPost)
		}
	})
}

func TestSocialLifecycleEventsEmitted(t *testing.T) {
	ctx := context.Background()
	prevList, prevUpsert := socialBaseListFn, socialBaseUpsertFn
	socialBaseListFn = nil
	socialBaseUpsertFn = nil
	t.Cleanup(func() {
		socialBaseListFn, socialBaseUpsertFn = prevList, prevUpsert
		cloud.ResetLifecycleSubscribers()
	})

	var (
		mu   sync.Mutex
		seen = map[cloud.LifecycleKind]string{}
	)
	done := make(chan struct{}, 3)
	cloud.RegisterLifecycleSubscriber(func(_ context.Context, ev cloud.LifecycleEvent) {
		mu.Lock()
		seen[ev.Kind] = ev.Org + ":" + ev.Detail
		mu.Unlock()
		done <- struct{}{}
	})

	mirrorChannelAsync(ctx, "acme", socialAccount{ID: "ch_yt", Provider: "youtube", ExternalID: "UC99", Handle: "hanzoai"})
	mirrorPostAsync(ctx, "acme", socialPost{ID: "post_tt_1", Channel: "tiktok"}, "https://tiktok.com/@hanzo/video/1")
	emitSocialLifecycle(ctx, cloud.LifecycleKind("social.channel.disconnected"), "acme", "facebook:pg_42")

	for range 3 {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for social lifecycle events, got %v", seen)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if seen["social.channel.connected"] != "acme:youtube:UC99" {
		t.Fatalf("connected event = %q", seen["social.channel.connected"])
	}
	if seen["social.post.published"] != "acme:tiktok:post_tt_1" {
		t.Fatalf("published event = %q", seen["social.post.published"])
	}
	if seen["social.channel.disconnected"] != "acme:facebook:pg_42" {
		t.Fatalf("disconnected event = %q", seen["social.channel.disconnected"])
	}
}
