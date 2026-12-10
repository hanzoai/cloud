package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TikTok answers 401 scope_not_authorized when user/info asks for a field the
// token's scopes do not cover. The connect asks for user.info.basic only, so the
// identity call must ask for basic fields only, or the account is saved with no
// id and no post can be addressed to it.
func TestTikTokIdentityAsksOnlyForBasicFields(t *testing.T) {
	basic := map[string]bool{"open_id": true, "union_id": true, "avatar_url": true, "display_name": true}
	srv := newStub(t, func(w http.ResponseWriter, _ *http.Request, a asked) {
		if a.Key != "GET /v2/user/info/" {
			refuse(w, 404, "no")
			return
		}
		for _, f := range strings.Split(a.Query.Get("fields"), ",") {
			if !basic[f] {
				refuse(w, 401, "scope_not_authorized: "+f)
				return
			}
		}
		say(w, `{"data":{"user":{"open_id":"OPEN-1","display_name":"Carbon District"}},"error":{"code":"ok"}}`)
	})
	swap(t, &tiktokAPI, srv.URL)
	who, err := identifyTikTok(context.Background(), "tok")
	if err != nil || who.ExternalID != "OPEN-1" || who.Label != "Carbon District" {
		t.Fatalf("who=%+v err=%v", who, err)
	}
}
