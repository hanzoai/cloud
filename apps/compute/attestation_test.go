package compute

import "testing"

func TestAttestationTierSchedulingSegregation(t *testing.T) {
	// 1. Parsing and classification fail closed for community/free/OSS/research/unknown nodes.
	for _, raw := range []string{"", "community-unattested", "unattested", "public", "community", "free", "oss", "research", "bogus"} {
		if got := ParseAttestationTier(raw); got != AttestationCommunityUnattested {
			t.Errorf("ParseAttestationTier(%q) = %q, want %q", raw, got, AttestationCommunityUnattested)
		}
	}
	for _, raw := range []string{"kvm-isolated", "kvm", "vm", "hanzo-vm"} {
		if got := ParseAttestationTier(raw); got != AttestationKVMIsolated {
			t.Errorf("ParseAttestationTier(%q) = %q, want %q", raw, got, AttestationKVMIsolated)
		}
	}
	for _, raw := range []string{"tee-attested", "sev-snp", "tdx", "nvidia-cc", "confidential-tee-io", "confidential-cc", "confidential-cpu"} {
		if got := ParseAttestationTier(raw); got != AttestationTEEAttested {
			t.Errorf("ParseAttestationTier(%q) = %q, want %q", raw, got, AttestationTEEAttested)
		}
		if got := ClassifyWorkerAttestation(raw, true); got != AttestationTEEAttested {
			t.Errorf("ClassifyWorkerAttestation(%q, true) = %q, want %q", raw, got, AttestationTEEAttested)
		}
		// Unverified TEE quote must fail closed to community-unattested.
		if got := ClassifyWorkerAttestation(raw, false); got != AttestationCommunityUnattested {
			t.Errorf("ClassifyWorkerAttestation(%q, false) = %q, want %q", raw, got, AttestationCommunityUnattested)
		}
	}

	// 2. Scheduling matrix: community/unattested nodes NEVER receive standard or
	// confidential workloads; kvm-isolated NEVER receives confidential workloads.
	cases := []struct {
		tier AttestationTier
		conf WorkloadConfidentiality
		want bool
	}{
		{AttestationCommunityUnattested, ConfidentialityPublic, true},
		{AttestationCommunityUnattested, ConfidentialityStandard, false},
		{AttestationCommunityUnattested, ConfidentialityConfidential, false},
		{AttestationCommunityUnattested, WorkloadConfidentiality(""), false},

		{AttestationKVMIsolated, ConfidentialityPublic, true},
		{AttestationKVMIsolated, ConfidentialityStandard, true},
		{AttestationKVMIsolated, ConfidentialityConfidential, false},
		{AttestationKVMIsolated, WorkloadConfidentiality("unknown"), false},

		{AttestationTEEAttested, ConfidentialityPublic, true},
		{AttestationTEEAttested, ConfidentialityStandard, true},
		{AttestationTEEAttested, ConfidentialityConfidential, true},
		{AttestationTEEAttested, WorkloadConfidentiality(""), false},

		// Unknown tier fails closed even for public workloads.
		{AttestationTier(""), ConfidentialityPublic, false},
		{AttestationTier("unknown"), ConfidentialityConfidential, false},
	}
	for _, tc := range cases {
		if got := CanSchedule(tc.tier, tc.conf); got != tc.want {
			t.Errorf("CanSchedule(%q, %q) = %v, want %v", tc.tier, tc.conf, got, tc.want)
		}
	}

	// 3. KMS secret segregation: ONLY tee-attested nodes may receive KMS secrets.
	for _, tier := range []AttestationTier{AttestationCommunityUnattested, AttestationKVMIsolated, AttestationTier("")} {
		if CanReceiveKMSSecrets(tier) {
			t.Errorf("CanReceiveKMSSecrets(%q) = true, want false", tier)
		}
		if CanScheduleWithSecrets(tier, ConfidentialityPublic, true) {
			t.Errorf("CanScheduleWithSecrets(%q, public, hasKMSSecrets=true) = true, want false", tier)
		}
		if CanScheduleWithSecrets(tier, ConfidentialityConfidential, true) {
			t.Errorf("CanScheduleWithSecrets(%q, confidential, hasKMSSecrets=true) = true, want false", tier)
		}
	}
	if !CanReceiveKMSSecrets(AttestationTEEAttested) {
		t.Error("CanReceiveKMSSecrets(tee-attested) = false, want true")
	}
	if !CanScheduleWithSecrets(AttestationTEEAttested, ConfidentialityPublic, true) {
		t.Error("CanScheduleWithSecrets(tee-attested, public, hasKMSSecrets=true) = false, want true")
	}
	if !CanScheduleWithSecrets(AttestationTEEAttested, ConfidentialityConfidential, true) {
		t.Error("CanScheduleWithSecrets(tee-attested, confidential, hasKMSSecrets=true) = false, want true")
	}
}
