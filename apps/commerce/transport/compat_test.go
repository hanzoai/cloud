package transport_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	legacy "hanzo.ai/cloud/apps/commerce/transport"
	shared "hanzo.ai/cloud/client/commerce/transport"
)

func TestBothImportPathsShareDispatchAndIdentity(t *testing.T) {
	type tenantKey struct{}
	ctx := context.WithValue(t.Context(), tenantKey{}, "tenant")
	legacy.SetIdentity(func(ctx context.Context, h http.Header) { h.Set("X-Org-Id", ctx.Value(tenantKey{}).(string)) })
	t.Cleanup(func() { shared.SetHandler(nil); legacy.SetIdentity(func(context.Context, http.Header) {}) })
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Org-Id") != "tenant" || r.RequestURI != "/balance?unit=usd" {
			t.Fatal("identity or request lost")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	check := func(c *http.Client) {
		t.Helper()
		if !legacy.Available() || !shared.Available() || legacy.BaseURL("") != shared.PlaceholderBase || shared.BaseURL("") != legacy.PlaceholderBase {
			t.Fatal("dispatch state diverged")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, legacy.PlaceholderBase+"/balance?unit=usd", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Org-Id", "forged")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	legacy.SetHandler(handler)
	check(shared.Client(time.Second))
	shared.SetHandler(nil)
	if legacy.Available() {
		t.Fatal("legacy handler remained after unmount")
	}
	shared.SetHandler(handler)
	check(legacy.Client(time.Second))
	legacy.SetHandler(nil)
	if shared.Available() {
		t.Fatal("shared handler remained after unmount")
	}
}
