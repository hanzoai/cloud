package compute

import "strings"

// AttestationTier classifies a compute node's hardware isolation and remote
// attestation posture. Scheduling decisions fail closed: unknown or empty tiers
// are treated as community-unattested.
type AttestationTier string

const (
	// AttestationCommunityUnattested covers unattested community, free, OSS,
	// edge, and research nodes without verified hardware isolation.
	AttestationCommunityUnattested AttestationTier = "community-unattested"
	// AttestationKVMIsolated covers nodes running hardware-virtualized KVM
	// microVMs (hanzo-vm) without hardware confidential-computing attestation.
	AttestationKVMIsolated AttestationTier = "kvm-isolated"
	// AttestationTEEAttested covers hardware-attested Trusted Execution
	// Environments: AMD SEV-SNP (sev-snp), Intel TDX (tdx), and NVIDIA
	// Confidential Computing (nvidia-cc / TEE-I/O).
	AttestationTEEAttested AttestationTier = "tee-attested"
)

// WorkloadConfidentiality states the confidentiality requirement of a compute
// workload. Unknown or empty values fail closed and are never scheduled.
type WorkloadConfidentiality string

const (
	// ConfidentialityPublic covers public, OSS, community, and non-sensitive
	// research workloads carrying zero secrets.
	ConfidentialityPublic WorkloadConfidentiality = "public"
	// ConfidentialityStandard covers isolated tenant workloads without
	// confidential production secrets (requires at least kvm-isolated).
	ConfidentialityStandard WorkloadConfidentiality = "standard"
	// ConfidentialityConfidential covers confidential production workloads and
	// any workload receiving KMS secrets (strictly requires tee-attested).
	ConfidentialityConfidential WorkloadConfidentiality = "confidential"
)

// ParseAttestationTier normalizes a node's advertised attestation or TEE class
// into a canonical AttestationTier. Unrecognized, empty, or community/unattested
// values fail closed to AttestationCommunityUnattested.
func ParseAttestationTier(raw string) AttestationTier {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(AttestationTEEAttested),
		"sev-snp", "sev_snp", "amd-sev-snp",
		"tdx", "intel-tdx",
		"nvidia-cc", "nvidia_cc",
		"confidential-tee-io", "confidential-cc", "confidential-cpu":
		return AttestationTEEAttested
	case string(AttestationKVMIsolated), "kvm", "vm", "hanzo-vm":
		return AttestationKVMIsolated
	default:
		return AttestationCommunityUnattested
	}
}

// ClassifyWorkerAttestation derives a worker's effective AttestationTier from
// its advertised TEE tier and verified attestation readiness. A node claiming a
// TEE tier without verified attestationReady fails closed to
// AttestationCommunityUnattested so unverified hardware can never receive
// confidential workloads or KMS secrets.
func ClassifyWorkerAttestation(teeTier string, attestationReady bool) AttestationTier {
	parsed := ParseAttestationTier(teeTier)
	if parsed == AttestationTEEAttested && !attestationReady {
		return AttestationCommunityUnattested
	}
	return parsed
}

// CanSchedule reports whether a node at tier may execute a workload with
// workloadConfidentiality. Fails closed for any unknown tier or unknown
// confidentiality class:
//   - community-unattested: public workloads only (never standard or confidential)
//   - kvm-isolated: public and standard workloads (never confidential)
//   - tee-attested: public, standard, and confidential workloads
func CanSchedule(tier AttestationTier, workloadConfidentiality WorkloadConfidentiality) bool {
	switch tier {
	case AttestationTEEAttested:
		switch workloadConfidentiality {
		case ConfidentialityPublic, ConfidentialityStandard, ConfidentialityConfidential:
			return true
		default:
			return false
		}
	case AttestationKVMIsolated:
		switch workloadConfidentiality {
		case ConfidentialityPublic, ConfidentialityStandard:
			return true
		default:
			return false
		}
	case AttestationCommunityUnattested:
		return workloadConfidentiality == ConfidentialityPublic
	default:
		return false
	}
}

// CanReceiveKMSSecrets reports whether a node at tier is permitted to receive
// KMS secrets. Only hardware-attested TEE nodes may receive KMS secrets.
func CanReceiveKMSSecrets(tier AttestationTier) bool {
	return tier == AttestationTEEAttested
}

// CanScheduleWithSecrets enforces both workload confidentiality and KMS secret
// delivery eligibility. Any workload carrying KMS secrets requires tee-attested
// hardware regardless of its declared confidentiality label.
func CanScheduleWithSecrets(tier AttestationTier, workloadConfidentiality WorkloadConfidentiality, hasKMSSecrets bool) bool {
	if hasKMSSecrets {
		if !CanReceiveKMSSecrets(tier) {
			return false
		}
		return CanSchedule(tier, ConfidentialityConfidential)
	}
	return CanSchedule(tier, workloadConfidentiality)
}
