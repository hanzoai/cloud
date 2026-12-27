package compute

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestFleetWorkerTEECapabilityObservationRoundTrip(t *testing.T) {
	rootHex := strings.Repeat("b2", 32)
	teeJSON := `{
  "hostname": "b200-tee-01",
  "os": "linux",
  "arch": "amd64",
  "cpus": 128,
  "memory": 1099511627776,
  "version": "1.60.0",
  "jobQueue": "gpu-jobs",
  "gpus": [{"name": "NVIDIA B200", "memoryTotal": "192000 MiB"}],
  "tee_tier": "confidential-tee-io",
  "attestation_ready": true,
  "composite_attestation_root": "` + rootHex + `",
  "workload_classes": ["confidential_inference", "tee_training"]
}`
	var reg fleetRegistration
	if err := json.Unmarshal([]byte(teeJSON), &reg); err != nil {
		t.Fatalf("decode TEE fleetRegistration: %v", err)
	}
	if reg.TeeTier != "confidential-tee-io" || !reg.AttestationReady || reg.CompositeAttestationRoot != rootHex {
		t.Fatalf("TEE registration fields dropped: %+v", reg)
	}
	if !slices.Equal(reg.WorkloadClasses, []string{"confidential_inference", "tee_training"}) {
		t.Fatalf("workload_classes dropped: %v", reg.WorkloadClasses)
	}

	w := byoWorker{
		ID:                       "b200-tee-01",
		Hostname:                 reg.Hostname,
		Provider:                 "byo",
		Status:                   "online",
		Os:                       reg.Os,
		Arch:                     reg.Arch,
		CPUs:                     reg.CPUs,
		Memory:                   reg.Memory,
		GPUs:                     reg.GPUs,
		TeeTier:                  reg.TeeTier,
		AttestationReady:         reg.AttestationReady,
		CompositeAttestationRoot: reg.CompositeAttestationRoot,
		WorkloadClasses:          reg.WorkloadClasses,
	}
	u := byoUnit(w)
	if u.Spec == nil {
		t.Fatal("byoUnit dropped Spec")
	}
	if u.Spec.TeeTier != "confidential-tee-io" || !u.Spec.AttestationReady || u.Spec.CompositeAttestationRoot != rootHex {
		t.Fatalf("byoUnit dropped TEE spec fields: %+v", u.Spec)
	}
	if !slices.Equal(u.Spec.WorkloadClasses, []string{"confidential_inference", "tee_training"}) {
		t.Fatalf("byoUnit workload_classes = %v", u.Spec.WorkloadClasses)
	}

	// Tier-0 edge node round-trip (unattested Pi/phone).
	edgeWorker := byoWorker{
		ID:              "pi5-edge-01",
		Hostname:        "pi5-edge-01",
		Provider:        "byo",
		Status:          "online",
		Os:              "linux",
		Arch:            "arm64",
		TeeTier:         "unattested",
		WorkloadClasses: []string{"tier0_edge"},
	}
	edgeBytes, err := json.Marshal(edgeWorker)
	if err != nil {
		t.Fatal(err)
	}
	var decodedEdge byoWorker
	if err := json.Unmarshal(edgeBytes, &decodedEdge); err != nil {
		t.Fatal(err)
	}
	if decodedEdge.TeeTier != "unattested" || !slices.Equal(decodedEdge.WorkloadClasses, []string{"tier0_edge"}) {
		t.Fatalf("edge worker round-trip mismatch: %+v", decodedEdge)
	}

	// Backwards compatibility: legacy worker omits all empty TEE fields.
	legacyBytes, err := json.Marshal(byoWorker{ID: "old", Hostname: "old", Provider: "byo", Status: "online"})
	if err != nil {
		t.Fatal(err)
	}
	legacyStr := string(legacyBytes)
	for _, omitted := range []string{"tee_tier", "attestation_ready", "composite_attestation_root", "workload_classes"} {
		if strings.Contains(legacyStr, `"`+omitted+`"`) {
			t.Fatalf("legacy byoWorker must omit empty %s (got %s)", omitted, legacyStr)
		}
	}
}
