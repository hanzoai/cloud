package device

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestDeviceTEECapabilityObservationRoundTrip(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)

		// 1. Blackwell TEE-I/O node (confidential-tee-io + LP-5626 32-byte root).
		b200 := newDevice(t)
		rootHex := strings.Repeat("a1", 32)
		linkTEE := b200.link("b200-tee-01")
		linkTEE["kind"] = "node"
		linkTEE["zap"] = ""
		linkTEE["tee_tier"] = "confidential-tee-io"
		linkTEE["attestation_ready"] = true
		linkTEE["composite_attestation_root"] = rootHex
		linkTEE["workload_classes"] = []string{"confidential_inference", "tee_training"}
		teeID := r.as1(t, grid, "acme", linkTEE)

		code, body := r.as(http.MethodGet, "/v1/devices/"+teeID, grid, "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get TEE device: %d %s", code, body)
		}
		var gotTEE Device
		if err := json.Unmarshal([]byte(body), &gotTEE); err != nil {
			t.Fatalf("decode TEE device: %v", err)
		}
		if gotTEE.TeeTier != "confidential-tee-io" || !gotTEE.AttestationReady || gotTEE.CompositeAttestationRoot != rootHex {
			t.Fatalf("TEE fields did not round-trip: %+v", gotTEE)
		}
		if !slices.Equal(gotTEE.WorkloadClasses, []string{"confidential_inference", "tee_training"}) {
			t.Fatalf("workload_classes = %v, want [confidential_inference tee_training]", gotTEE.WorkloadClasses)
		}

		// 2. Mobile / Raspberry Pi tier0_edge node (unattested).
		pi := newDevice(t)
		linkEdge := pi.link("pi5-edge-01")
		linkEdge["kind"] = "mobile"
		linkEdge["tee_tier"] = "unattested"
		linkEdge["attestation_ready"] = false
		linkEdge["workload_classes"] = []string{"tier0_edge", "edge_inference"}
		edgeID := r.as1(t, "alice", "acme", linkEdge)

		code, body = r.as(http.MethodGet, "/v1/devices/"+edgeID, "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get edge device: %d %s", code, body)
		}
		var gotEdge Device
		if err := json.Unmarshal([]byte(body), &gotEdge); err != nil {
			t.Fatalf("decode edge device: %v", err)
		}
		if gotEdge.TeeTier != "unattested" || gotEdge.AttestationReady {
			t.Fatalf("edge TEE fields wrong: %+v", gotEdge)
		}
		if !slices.Equal(gotEdge.WorkloadClasses, []string{"tier0_edge", "edge_inference"}) {
			t.Fatalf("edge workload_classes = %v", gotEdge.WorkloadClasses)
		}

		// 3. Backwards compatibility: legacy device omits empty TEE fields on wire.
		legacy := newDevice(t)
		legacyID := r.as1(t, "alice", "acme", legacy.link("legacy-laptop"))
		code, body = r.as(http.MethodGet, "/v1/devices/"+legacyID, "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get legacy device: %d %s", code, body)
		}
		for _, omitted := range []string{"tee_tier", "attestation_ready", "composite_attestation_root", "workload_classes"} {
			if strings.Contains(body, `"`+omitted+`"`) {
				t.Fatalf("legacy device JSON must omit empty %s (got %s)", omitted, body)
			}
		}

		// 4. Invalid tee_tier and malformed composite_attestation_root are rejected 400.
		bad := newDevice(t)
		badLink := bad.link("bad-tee")
		badLink["tee_tier"] = "bogus-tier"
		if code, _ := r.as(http.MethodPost, "/v1/devices", "alice", "acme", badLink); code != http.StatusBadRequest {
			t.Fatalf("invalid tee_tier status = %d, want 400", code)
		}
		badLink["tee_tier"] = "confidential-cc"
		badLink["composite_attestation_root"] = "not-64-hex"
		if code, _ := r.as(http.MethodPost, "/v1/devices", "alice", "acme", badLink); code != http.StatusBadRequest {
			t.Fatalf("invalid composite_attestation_root status = %d, want 400", code)
		}
	})
}
