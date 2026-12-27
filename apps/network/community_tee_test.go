package network

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCommunityTEECapabilityObservationAndCohort(t *testing.T) {
	dir := t.TempDir()
	clk := newMeshClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	app, closeApp := mountCommunityApp(t, dir, clk)

	kpTEE := newCommunityKeypair(t)
	kpEdge := newCommunityKeypair(t)
	kpLegacy := newCommunityKeypair(t)
	rootHex := strings.Repeat("c3", 32)

	// 1. Register Blackwell TEE-I/O node (Tier 3 high-VRAM + confidential-tee-io).
	code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID:                 "b200-tee-01",
		ShareScope:               "network",
		PublicKey:                kpTEE.pubB64,
		Backend:                  "cuda",
		MemoryGB:                 192,
		OptedIn:                  true,
		ConsentSigned:            true,
		TeeTier:                  "confidential-tee-io",
		AttestationReady:         true,
		CompositeAttestationRoot: rootHex,
		WorkloadClasses:          []string{"confidential_inference", "tee_training"},
	})
	if code != http.StatusCreated {
		t.Fatalf("register TEE node: %d %s", code, raw)
	}
	var teeView CommunityNodeView
	if err := json.Unmarshal(raw, &teeView); err != nil {
		t.Fatalf("decode TEE view: %v", err)
	}
	if teeView.Tier != "tier3_high_vram" || teeView.TeeTier != "confidential-tee-io" || !teeView.AttestationReady || teeView.CompositeAttestationRoot != rootHex {
		t.Fatalf("unexpected TEE node view: %+v", teeView)
	}
	if !slices.Equal(teeView.WorkloadClasses, []string{"confidential_inference", "tee_training"}) {
		t.Fatalf("TEE workload_classes = %v", teeView.WorkloadClasses)
	}

	// 2. Register Pi/phone tier0_edge node (unattested).
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID:        "iphone-edge-01",
		ShareScope:      "network",
		PublicKey:       kpEdge.pubB64,
		Backend:         "ios-metal",
		MemoryGB:        8,
		OptedIn:         true,
		ConsentSigned:   true,
		TeeTier:         "unattested",
		WorkloadClasses: []string{"tier0_edge", "edge_inference"},
	})
	if code != http.StatusCreated {
		t.Fatalf("register edge node: %d %s", code, raw)
	}
	var edgeView CommunityNodeView
	if err := json.Unmarshal(raw, &edgeView); err != nil {
		t.Fatalf("decode edge view: %v", err)
	}
	if edgeView.Tier != "tier0_edge" || edgeView.TeeTier != "unattested" || edgeView.AttestationReady {
		t.Fatalf("unexpected edge node view: %+v", edgeView)
	}
	if !slices.Equal(edgeView.WorkloadClasses, []string{"tier0_edge", "edge_inference"}) {
		t.Fatalf("edge workload_classes = %v", edgeView.WorkloadClasses)
	}

	// 3. Backwards compatibility: legacy node omits empty TEE fields.
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID:      "legacy-node-01",
		ShareScope:    "network",
		PublicKey:     kpLegacy.pubB64,
		Backend:       "cpu",
		MemoryGB:      16,
		OptedIn:       true,
		ConsentSigned: true,
	})
	if code != http.StatusCreated {
		t.Fatalf("register legacy node: %d %s", code, raw)
	}
	rawStr := string(raw)
	for _, omitted := range []string{"tee_tier", "attestation_ready", "composite_attestation_root", "workload_classes"} {
		if strings.Contains(rawStr, `"`+omitted+`"`) {
			t.Fatalf("legacy node view must omit empty %s (got %s)", omitted, rawStr)
		}
	}

	// 4. Verify persistence across restart + global observability on GET /v1/network/cohort.
	closeApp()
	app2, _ := mountCommunityApp(t, dir, clk)
	code, raw = meshReq(t, app2, http.MethodGet, "/v1/network/cohort", asMember("acme"), nil)
	if code != http.StatusOK {
		t.Fatalf("get cohort after restart: %d %s", code, raw)
	}
	var cohort CommunityCohortView
	if err := json.Unmarshal(raw, &cohort); err != nil {
		t.Fatalf("decode cohort: %v", err)
	}
	if cohort.TotalNodes != 3 {
		t.Fatalf("TotalNodes = %d, want 3", cohort.TotalNodes)
	}
	if cohort.ByTeeTier["confidential-tee-io"].Total != 1 || cohort.ByTeeTier["unattested"].Total != 1 {
		t.Fatalf("ByTeeTier missing expected buckets after restart: %+v", cohort.ByTeeTier)
	}
	if cohort.ByTier["tier0_edge"].Total != 1 || cohort.ByTier["tier3_high_vram"].Total != 1 {
		t.Fatalf("ByTier missing expected tiers: %+v", cohort.ByTier)
	}

	// 5. Reject invalid tee_tier and malformed composite_attestation_root with 400.
	code, _ = meshReq(t, app2, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID:   "bad-tee-node",
		ShareScope: "network",
		PublicKey:  kpTEE.pubB64,
		Backend:    "cuda",
		MemoryGB:   64,
		TeeTier:    "invalid-tier",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid tee_tier status = %d, want 400", code)
	}
	code, _ = meshReq(t, app2, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID:                 "bad-root-node",
		ShareScope:               "network",
		PublicKey:                kpTEE.pubB64,
		Backend:                  "cuda",
		MemoryGB:                 64,
		TeeTier:                  "confidential-cc",
		CompositeAttestationRoot: "deadbeef",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid composite_attestation_root status = %d, want 400", code)
	}
}
