package host

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/openapi"
	"zap-proto.io/zip"
)

// TestCapabilitiesAnsweredByHostNotPlatformOracle proves GET /v1/platform/capabilities
// is answered directly by the light host using the authoritative fleet registry
// without waking or proxying to the platform plugin, while sibling /v1/platform/*
// routes continue to reach platform and no flat /v1/capabilities route exists.
func TestCapabilitiesAnsweredByHostNotPlatformOracle(t *testing.T) {
	t.Setenv("HANZO_PLACEMENT", "")
	t.Setenv("HANZO_AIRGAPPED", "")
	t.Setenv("HANZO_LOCAL_ONLY", "")

	app := host(t)

	code, ctype, body := do(t, app, openapi.CapabilitiesPath)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d (%s), want 200", openapi.CapabilitiesPath, code, body)
	}
	if !strings.Contains(ctype, "application/json") {
		t.Errorf("GET %s Content-Type = %q, want application/json", openapi.CapabilitiesPath, ctype)
	}
	if strings.TrimSpace(body) == "platform" {
		t.Fatalf("GET %s was proxied to the platform plugin instead of being answered by the host", openapi.CapabilitiesPath)
	}

	var doc openapi.CapabilitiesDocument
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode %s: %v (body=%.160q)", openapi.CapabilitiesPath, err, body)
	}
	if doc.APIVersion != "1" {
		t.Errorf("api_version = %q, want 1", doc.APIVersion)
	}
	if doc.Placement != openapi.PlacementCloud {
		t.Errorf("placement = %q, want %q", doc.Placement, openapi.PlacementCloud)
	}
	for _, wantAvail := range []string{"ai", "agent", "base", "iam", "kms", "platform", "mcp"} {
		st, ok := doc.Capabilities[wantAvail]
		if !ok || !st.Available {
			t.Errorf("capability %q = %+v (present=%v), want available=true", wantAvail, st, ok)
		}
	}
	for _, wantStream := range []string{"ai", "agent", "sandbox", "studio"} {
		if !doc.Capabilities[wantStream].Streaming {
			t.Errorf("capability %q streaming = false, want true", wantStream)
		}
	}

	// Claiming /v1/platform/capabilities must NOT shadow sibling platform routes.
	for _, sibling := range []string{"/v1/platform/health", "/v1/platform/projects"} {
		if _, _, to := do(t, app, sibling); to != "platform" {
			t.Errorf("GET %s -> %q, want platform", sibling, to)
		}
	}

	// Flat /v1/capabilities MUST NOT be claimed by platform capabilities (it
	// remains routed to train per manifest.Apps; HIP-0119 / HIP-0128).
	if _, _, flat := do(t, app, "/v1/capabilities"); flat != "train" {
		t.Errorf("GET /v1/capabilities -> %q, want train (platform capabilities must stay under /v1/platform/capabilities)", flat)
	}
}

// TestCapabilitiesScopedDeploymentAndPlacement verifies that a host mounting a
// subset of apps reports only mounted capabilities as available, marks unmounted
// catalog apps as not_configured, and honors HANZO_PLACEMENT / HANZO_AIRGAPPED /
// HANZO_LOCAL_ONLY live.
func TestCapabilitiesScopedDeploymentAndPlacement(t *testing.T) {
	app := zip.New(zip.Config{DisableStartupMessage: true})
	capabilities(app, []string{"ai", "base", "kms", "platform", "websearch"})

	t.Setenv("HANZO_PLACEMENT", "cloud")
	t.Setenv("HANZO_AIRGAPPED", "")
	t.Setenv("HANZO_LOCAL_ONLY", "")

	code, _, body := do(t, app, openapi.CapabilitiesPath)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", openapi.CapabilitiesPath, code)
	}
	var cloudDoc openapi.CapabilitiesDocument
	if err := json.Unmarshal([]byte(body), &cloudDoc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !cloudDoc.Capabilities["ai"].Available || !cloudDoc.Capabilities["websearch"].Available {
		t.Fatalf("expected ai and websearch available in cloud mode: ai=%+v websearch=%+v",
			cloudDoc.Capabilities["ai"], cloudDoc.Capabilities["websearch"])
	}
	if cloudDoc.Capabilities["billing"].Available || cloudDoc.Capabilities["billing"].Reason != openapi.ReasonNotConfigured {
		t.Fatalf("unmounted billing = %+v, want available=false reason=%q",
			cloudDoc.Capabilities["billing"], openapi.ReasonNotConfigured)
	}

	// Switch to airgapped: forces sovereign placement and disables external egress.
	t.Setenv("HANZO_AIRGAPPED", "1")
	code, _, body = do(t, app, openapi.CapabilitiesPath)
	if code != http.StatusOK {
		t.Fatalf("GET %s (airgapped) = %d, want 200", openapi.CapabilitiesPath, code)
	}
	var airDoc openapi.CapabilitiesDocument
	if err := json.Unmarshal([]byte(body), &airDoc); err != nil {
		t.Fatalf("decode airgapped: %v", err)
	}
	if airDoc.Placement != openapi.PlacementSovereign {
		t.Errorf("airgapped placement = %q, want sovereign", airDoc.Placement)
	}
	if !airDoc.Capabilities["ai"].Available || !airDoc.Capabilities["kms"].Available {
		t.Errorf("local capabilities must remain available when airgapped")
	}
	if airDoc.Capabilities["websearch"].Available || airDoc.Capabilities["websearch"].Reason != openapi.ReasonAirgapped {
		t.Errorf("websearch in airgapped = %+v, want available=false reason=%q",
			airDoc.Capabilities["websearch"], openapi.ReasonAirgapped)
	}

	// Confirm every declared manifest app is accounted for.
	for _, name := range manifest.Names() {
		if _, ok := airDoc.Capabilities[name]; !ok {
			t.Errorf("manifest app %q missing from capabilities map", name)
		}
	}
}
