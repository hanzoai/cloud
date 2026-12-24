package research

import (
	"context"
	"encoding/json"

	"hanzo.ai/cloud/sdk"
)

// ── HIP-1400: Component Conformance Manifest ──────────────────────────────────

// ImplementedHIP declares one HIP specification version this component satisfies.
type ImplementedHIP struct {
	// HIP is the four-digit zero-padded HIP identifier (for example "1401").
	HIP string `json:"hip"`
	// Version is the semantic version of that HIP's contract implemented here.
	Version string `json:"version"`
	// Status is conformant or partial.
	Status string `json:"status"`
}

// StandardManifest is the HIP-1400 §2 component conformance manifest served by
// the research subsystem.
type StandardManifest struct {
	// SpecVersion is the target Hanzo OS standard.json semantic version.
	SpecVersion string `json:"spec_version"`
	// Component is the canonical layer and component identifier (research/cloud).
	Component string `json:"component"`
	// Version is this component's semantic release version.
	Version string `json:"version"`
	// ImplementedHIPs lists every HIP specification this component implements.
	ImplementedHIPs []ImplementedHIP `json:"implemented_hips"`
	// Capabilities lists the HIP-0139 capability identifiers served here.
	Capabilities []string `json:"capabilities"`
}

var parsedStandardManifest = func() StandardManifest {
	var m StandardManifest
	if err := json.Unmarshal(rawStandardManifest, &m); err != nil {
		panic("invalid embedded hanzo-standard.json: " + err.Error())
	}
	return m
}()

// GetResearchStandard returns the HIP-1400 component conformance manifest for
// the research, evolution, evidence, and XP plane.
func (o ops) getStandard(ctx context.Context, _ *cloud.Unit) (*StandardManifest, error) {
	if _, _, err := o.orgStore(ctx); err != nil {
		return nil, err
	}
	out := parsedStandardManifest
	return &out, nil
}
