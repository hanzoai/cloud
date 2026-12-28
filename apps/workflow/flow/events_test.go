package flow

import (
	"encoding/json"
	"net/http"
	"testing"

	"hanzo.ai/cloud/sdk/zap"
)

func TestFlowEventsRoutesAndFailClosedAuth(t *testing.T) {
	app := harness(t)

	for _, path := range []string{"/v1/flows/events", "/v1/flows/runs/events"} {
		// Unauthenticated must fail closed with 401 (never fall into /:flow or /runs/:id).
		code, body := do(t, app, http.MethodGet, path, "", "", "")
		if code != http.StatusUnauthorized {
			t.Fatalf("GET %s (no auth) = %d %s, want 401", path, code, body)
		}
		// Orgless user must also fail closed with 403.
		code, body = do(t, app, http.MethodGet, path, "u1", "", "")
		if code != http.StatusForbidden {
			t.Fatalf("GET %s (no org) = %d %s, want 403", path, code, body)
		}
		// Authenticated caller receives canonical ZAP realtime subscription descriptor.
		code, body = do(t, app, http.MethodGet, path, "u1", "acme", "")
		if code != http.StatusOK {
			t.Fatalf("GET %s (authed) = %d %s, want 200", path, code, body)
		}
		var out flowRealtimeOut
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("GET %s decode: %v (%s)", path, err, body)
		}
		if out.Org != "acme" || out.Realtime.Protocol != "zap" ||
			out.Realtime.Endpoint != zap.Path || out.Realtime.WSEndpoint != zap.WSPath ||
			out.Realtime.Subject != "t-acme-workflow.events" {
			t.Fatalf("GET %s unexpected realtime descriptor: %+v", path, out)
		}
	}
}
