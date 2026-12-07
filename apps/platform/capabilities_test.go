package platform

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/openapi"
)

// TestHTTPCapabilities proves GET /v1/platform/capabilities works without
// authentication on the platform surface, derives capability availability and
// streaming dynamically, honors placement/egress env vars, and leaks zero
// internal infrastructure details.
func TestHTTPCapabilities(t *testing.T) {
	app := mountApp(t)

	t.Setenv("HANZO_PLACEMENT", "private")
	t.Setenv("HANZO_AIRGAPPED", "")
	t.Setenv("HANZO_LOCAL_ONLY", "true")

	code, body := do(t, app, http.MethodGet, openapi.CapabilitiesPath, "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d (%s), want 200", openapi.CapabilitiesPath, code, body)
	}

	var doc openapi.CapabilitiesDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode capabilities: %v (%s)", err, body)
	}
	if doc.APIVersion != "1" {
		t.Errorf("api_version = %q, want 1", doc.APIVersion)
	}
	if doc.Placement != openapi.PlacementPrivate {
		t.Errorf("placement = %q, want %q", doc.Placement, openapi.PlacementPrivate)
	}
	if !doc.Capabilities["platform"].Available {
		t.Errorf("platform capability = %+v, want available=true", doc.Capabilities["platform"])
	}
	if !doc.Capabilities["ai"].Available || !doc.Capabilities["ai"].Streaming {
		t.Errorf("ai capability = %+v, want available=true streaming=true", doc.Capabilities["ai"])
	}
	if doc.Capabilities["websearch"].Available || doc.Capabilities["websearch"].Reason != openapi.ReasonLocalOnly {
		t.Errorf("websearch capability under HANZO_LOCAL_ONLY = %+v, want available=false reason=%q",
			doc.Capabilities["websearch"], openapi.ReasonLocalOnly)
	}

	wire := string(body)
	for _, forbidden := range []string{"http://", "https://", "127.0.0.1", "localhost", ":9653", ":8080", "svc.cluster.local"} {
		if strings.Contains(wire, forbidden) {
			t.Errorf("response leaked forbidden token %q: %s", forbidden, wire)
		}
	}
}
