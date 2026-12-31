package social

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestUnifiedChannelAndPostLifecycle(t *testing.T) {
	app := mountSocial(t)

	// Unauthenticated fails closed with 401 on both /v1/channel and /v1/post.
	if code, _ := req(t, app, http.MethodGet, "/v1/channel", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("anon GET /v1/channel = %d, want 401", code)
	}
	if code, _ := req(t, app, http.MethodGet, "/v1/post", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("anon GET /v1/post = %d, want 401", code)
	}

	// Register two channels in group "Antje Worring" and one in "Hanzo AI".
	code, b1 := req(t, app, http.MethodPost, "/v1/channel/connect", "hanzo", map[string]any{
		"provider": "x",
		"handle":   "@antje_worring",
		"group":    "Antje Worring",
	})
	if code != http.StatusOK {
		t.Fatalf("connect 1 = %d (%s)", code, b1)
	}
	var c1 struct {
		Connected bool `json:"connected"`
		Channel   struct {
			ID        string `json:"id"`
			GroupName string `json:"groupName"`
		} `json:"channel"`
	}
	_ = json.Unmarshal(b1, &c1)
	if !c1.Connected || c1.Channel.ID == "" || c1.Channel.GroupName != "Antje Worring" {
		t.Fatalf("unexpected connect 1: %s", b1)
	}

	code, b2 := req(t, app, http.MethodPost, "/v1/channel/connect", "hanzo", map[string]any{
		"provider": "linkedin",
		"handle":   "Antje Worring",
		"group":    "Antje Worring",
	})
	if code != http.StatusOK {
		t.Fatalf("connect 2 = %d (%s)", code, b2)
	}

	code, b3 := req(t, app, http.MethodPost, "/v1/channel/connect", "hanzo", map[string]any{
		"provider": "bluesky",
		"handle":   "@hanzoai.bsky.social",
		"group":    "Hanzo AI",
	})
	if code != http.StatusOK {
		t.Fatalf("connect 3 = %d (%s)", code, b3)
	}
	var c3 struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	_ = json.Unmarshal(b3, &c3)

	// List groups.
	code, grpBody := req(t, app, http.MethodGet, "/v1/channel/groups", "hanzo", nil)
	if code != http.StatusOK || !bytes.Contains(grpBody, []byte("Antje Worring")) || !bytes.Contains(grpBody, []byte("Hanzo AI")) {
		t.Fatalf("groups = %d (%s)", code, grpBody)
	}

	// Filter channels by group via both /v1/channel and canonical /v1/post/channels.
	for _, chPath := range []string{"/v1/channel?group=Antje%20Worring", "/v1/post/channels?group=Antje%20Worring"} {
		code, listBody := req(t, app, http.MethodGet, chPath, "hanzo", nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d (%s)", chPath, code, listBody)
		}
		var listedCh struct {
			Data []struct {
				ID     string `json:"id"`
				Handle string `json:"handle"`
			} `json:"data"`
		}
		_ = json.Unmarshal(listBody, &listedCh)
		if len(listedCh.Data) != 2 {
			t.Fatalf("GET %s count = %d, want 2 (%s)", chPath, len(listedCh.Data), listBody)
		}
	}

	// Schedule a post across the whole "Antje Worring" group -> creates 2 fanout posts!
	future := time.Now().Unix() + 3600
	code, createBody := req(t, app, http.MethodPost, "/v1/post", "hanzo", map[string]any{
		"content":    "Unified Hanzo Cloud social API",
		"group":      "Antje Worring",
		"scheduleAt": future,
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /v1/post = %d (%s)", code, createBody)
	}
	var created struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Posts  []struct {
			ID      string `json:"id"`
			Channel string `json:"channel"`
		} `json:"posts"`
	}
	_ = json.Unmarshal(createBody, &created)
	if created.Status != "scheduled" || len(created.Posts) != 2 {
		t.Fatalf("expected 2 scheduled fanout posts, got: %s", createBody)
	}

	// PATCH /v1/post/:id partially updates content while preserving scheduleAt and status.
	code, patchBody := req(t, app, http.MethodPatch, "/v1/post/"+created.ID, "hanzo", map[string]any{
		"content": "Patched Hanzo Cloud social API",
	})
	if code != http.StatusOK {
		t.Fatalf("PATCH /v1/post/:id = %d (%s)", code, patchBody)
	}
	var patched struct {
		ID         string `json:"id"`
		Content    string `json:"content"`
		Status     string `json:"status"`
		ScheduleAt int64  `json:"scheduleAt"`
	}
	_ = json.Unmarshal(patchBody, &patched)
	if patched.Content != "Patched Hanzo Cloud social API" || patched.Status != "scheduled" || patched.ScheduleAt != future {
		t.Fatalf("PATCH did not preserve omitted fields: %s", patchBody)
	}

	// Filter posts by group.
	code, postListBody := req(t, app, http.MethodGet, "/v1/post?group=Antje%20Worring", "hanzo", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/post?group = %d (%s)", code, postListBody)
	}
	var listedPosts struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(postListBody, &listedPosts)
	if len(listedPosts.Data) != 2 {
		t.Fatalf("expected 2 posts for group, got %d (%s)", len(listedPosts.Data), postListBody)
	}

	// Channel and post analytics.
	code, chAn := req(t, app, http.MethodGet, "/v1/channel/"+c1.Channel.ID+"/analytics", "hanzo", nil)
	if code != http.StatusOK || !bytes.Contains(chAn, []byte(c1.Channel.ID)) {
		t.Fatalf("GET /v1/channel/:id/analytics = %d (%s)", code, chAn)
	}
	code, postAn := req(t, app, http.MethodGet, "/v1/post/"+created.ID+"/analytics", "hanzo", nil)
	if code != http.StatusOK || !bytes.Contains(postAn, []byte(created.ID)) {
		t.Fatalf("GET /v1/post/:id/analytics = %d (%s)", code, postAn)
	}

	// List available providers and inspect + update a connected channel.
	code, provBody := req(t, app, http.MethodGet, "/v1/channel/providers", "hanzo", nil)
	if code != http.StatusOK || !bytes.Contains(provBody, []byte("linkedin")) {
		t.Fatalf("GET /v1/channel/providers = %d (%s)", code, provBody)
	}
	code, chGetBody := req(t, app, http.MethodGet, "/v1/channel/"+c1.Channel.ID, "hanzo", nil)
	if code != http.StatusOK || !bytes.Contains(chGetBody, []byte(c1.Channel.ID)) {
		t.Fatalf("GET /v1/channel/:id = %d (%s)", code, chGetBody)
	}
	code, chUpdBody := req(t, app, http.MethodPut, "/v1/channel/"+c1.Channel.ID, "hanzo", map[string]any{
		"name":     "Antje Worring Updated",
		"disabled": false,
	})
	if code != http.StatusOK || !bytes.Contains(chUpdBody, []byte("Antje Worring Updated")) {
		t.Fatalf("PUT /v1/channel/:id = %d (%s)", code, chUpdBody)
	}

	// Reassign c3 group via PUT /v1/channel/:id/group.
	code, updBody := req(t, app, http.MethodPut, "/v1/channel/"+c3.Channel.ID+"/group", "hanzo", map[string]any{
		"group": "Brand Core",
	})
	if code != http.StatusOK || !bytes.Contains(updBody, []byte("Brand Core")) {
		t.Fatalf("setGroup = %d (%s)", code, updBody)
	}

	// GET + PUT /v1/post/:id, plus POST /v1/post/:id/publish (fails closed when no upstream credentials exist, or records publish attempt).
	code, postGetBody := req(t, app, http.MethodGet, "/v1/post/"+created.ID, "hanzo", nil)
	if code != http.StatusOK || !bytes.Contains(postGetBody, []byte("Patched Hanzo Cloud social API")) {
		t.Fatalf("GET /v1/post/:id = %d (%s)", code, postGetBody)
	}
	code, postPutBody := req(t, app, http.MethodPut, "/v1/post/"+created.ID, "hanzo", map[string]any{
		"content": "Replaced Hanzo Cloud social API",
		"status":  "draft",
	})
	if code != http.StatusOK || !bytes.Contains(postPutBody, []byte("Replaced Hanzo Cloud social API")) {
		t.Fatalf("PUT /v1/post/:id = %d (%s)", code, postPutBody)
	}
	code, _ = req(t, app, http.MethodPost, "/v1/post/"+created.ID+"/publish", "hanzo", nil)
	if code != http.StatusOK && code != http.StatusServiceUnavailable {
		t.Fatalf("POST /v1/post/:id/publish unexpected status = %d", code)
	}

	// Delete post & channel -> 204.
	if code, _ := req(t, app, http.MethodDelete, "/v1/post/"+created.ID, "hanzo", nil); code != http.StatusNoContent {
		t.Fatalf("DELETE /v1/post/:id = %d, want 204", code)
	}
	if code, _ := req(t, app, http.MethodDelete, "/v1/channel/"+c3.Channel.ID, "hanzo", nil); code != http.StatusNoContent {
		t.Fatalf("DELETE /v1/channel/:id = %d, want 204", code)
	}
}

// TestPostPluginStandalone verifies that MountPost mounts /v1/post and /v1/channel
// cleanly as a standalone Cloud plugin app without requiring social.Use.
func TestPostPluginStandalone(t *testing.T) {
	_ = Shutdown()
	_ = Shutdown()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := MountPost(app, cloud.Deps{MasterKey: testMaster}); err != nil {
		t.Fatalf("MountPost: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })

	code, chBody := req(t, app, http.MethodPost, "/v1/channel/connect", "hanzo", map[string]any{
		"provider": "x",
		"handle":   "@antje_worring",
		"group":    "Antje Worring",
	})
	if code != http.StatusOK || !bytes.Contains(chBody, []byte("Antje Worring")) {
		t.Fatalf("standalone POST /v1/channel/connect = %d (%s)", code, chBody)
	}

	future := time.Now().Unix() + 3600
	code, postBody := req(t, app, http.MethodPost, "/v1/post", "hanzo", map[string]any{
		"content":    "Standalone post plugin active",
		"group":      "Antje Worring",
		"scheduleAt": future,
	})
	if code != http.StatusCreated || !bytes.Contains(postBody, []byte("Standalone post plugin active")) {
		t.Fatalf("standalone POST /v1/post = %d (%s)", code, postBody)
	}

	// Legacy /v1/social is not mounted when only post plugin is enabled.
	if code, _ := req(t, app, http.MethodGet, "/v1/social/summary", "hanzo", nil); code != http.StatusNotFound {
		t.Fatalf("standalone /v1/social/summary = %d, want 404", code)
	}
}
