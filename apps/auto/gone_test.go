package auto

import (
	"net/http"
	"testing"
)

func TestOldPrefixIsGone(t *testing.T) {
	app := newApp(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/auto"},
		{http.MethodGet, "/v1/auto/flows"},
		{http.MethodGet, "/v1/auto/health"},
		{http.MethodPost, "/v1/auto/hooks/github/push"},
	} {
		if got := req(t, app, c.method, c.path, "acme", nil); got.Code != http.StatusGone {
			t.Errorf("%s %s = %d, want 410", c.method, c.path, got.Code)
		}
	}
	if got := req(t, app, http.MethodGet, "/v1/autopilot/health", "", nil); got.Code != http.StatusOK {
		t.Errorf("GET /v1/autopilot/health = %d, want 200", got.Code)
	}
	if got := req(t, app, http.MethodGet, "/v1/autopilot/flows", "acme", nil); got.Code != http.StatusOK {
		t.Errorf("GET /v1/autopilot/flows = %d, want 200", got.Code)
	}
}
