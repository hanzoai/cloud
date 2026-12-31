// Package provenance implements a clean-room, zero-dependency SLSA v1.2 +
// Sigstore Cosign (DSSE v1 + Bundle v0.3 + Fulcio OIDC X.509 + RFC 6962
// Rekor-style Merkle transparency log) build provenance signer and verifier
// for agent-produced deliverables across Hanzo Cloud and Hanzo Factory
// (HIP-1348 / hanzoai/cloud#39).
//
// License: Apache-2.0 OR MIT.
package provenance

import "time"

const (
	// InTotoStatementTypeV1 is the canonical in-toto Attestation Statement v1 URI.
	InTotoStatementTypeV1 = "https://in-toto.io/Statement/v1"

	// SLSAProvenancePredicateV1 is the canonical SLSA Build Provenance v1.x predicate URI
	// (retained as v1 in SLSA v1.2 per https://slsa.dev/spec/v1.2/provenance).
	SLSAProvenancePredicateV1 = "https://slsa.dev/provenance/v1"

	// DSSEPayloadTypeInToto is the MIME payloadType for DSSE-wrapped in-toto statements.
	DSSEPayloadTypeInToto = "application/vnd.in-toto+json"

	// SigstoreBundleMediaTypeV03 is the Cosign / Sigstore Bundle v0.3 media type.
	SigstoreBundleMediaTypeV03 = "application/vnd.dev.sigstore.bundle.v0.3+json"

	// HanzoAgentBuildTypeV1 identifies Hanzo Cloud + Forge agent deliverable builds.
	HanzoAgentBuildTypeV1 = "https://hanzo.ai/forge/agent-build/v1"
)

// DeliverableSpec captures the required Hanzo Cloud / Factory build inputs and
// execution environment bound into SLSA v1.2 provenance.
type DeliverableSpec struct {
	ArtifactName   string    `json:"artifact_name"`
	SourceRepoURI  string    `json:"source_repo_uri"`
	SourceRef      string    `json:"source_ref"`
	SourceRevision string    `json:"source_revision"` // 40-hex Git commit SHA
	ToolchainName  string    `json:"toolchain_name"`
	ToolchainDig   string    `json:"toolchain_digest"` // sha256 hex
	RuntimeURI     string    `json:"runtime_uri"`      // Visor / container image URI
	RuntimeDigest  string    `json:"runtime_digest"`   // sha256 hex
	BuilderID      string    `json:"builder_id"`
	InvocationID   string    `json:"invocation_id"`
	TenantID       string    `json:"tenant_id"`
	ProjectID      string    `json:"project_id"`
	TaskID         string    `json:"task_id"`
	ForgeOrigin    string    `json:"forge_origin"` // matches factory.Authority.Origin
	IAMIssuer      string    `json:"iam_issuer"`   // matches factory.Authority.Issuer
	IAMAudience    string    `json:"iam_audience"` // matches factory.Authority.Audience
	StartedOn      time.Time `json:"started_on"`
	FinishedOn     time.Time `json:"finished_on"`
}

// InTotoStatement is an in-toto Attestation Statement v1.
type InTotoStatement struct {
	Type          string           `json:"_type"`
	Subject       []Subject        `json:"subject"`
	PredicateType string           `json:"predicateType"`
	Predicate     SLSAProvenanceV1 `json:"predicate"`
}

// Subject binds an artifact name to its cryptographic digest(s).
type Subject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

// SLSAProvenanceV1 models the SLSA v1.2 Build Track Provenance predicate.
type SLSAProvenanceV1 struct {
	BuildDefinition BuildDefinition `json:"buildDefinition"`
	RunDetails      RunDetails      `json:"runDetails"`
}

// BuildDefinition describes all external/internal inputs and resolved dependencies.
type BuildDefinition struct {
	BuildType            string               `json:"buildType"`
	ExternalParameters   ExternalParameters   `json:"externalParameters"`
	InternalParameters   InternalParameters   `json:"internalParameters"`
	ResolvedDependencies []ResourceDescriptor `json:"resolvedDependencies"`
}

// ExternalParameters are caller-supplied build inputs recorded by the builder.
type ExternalParameters struct {
	SourceRepoURI  string `json:"source_repo_uri"`
	SourceRef      string `json:"source_ref"`
	SourceRevision string `json:"source_revision"`
	ToolchainName  string `json:"toolchain_name"`
	ToolchainDig   string `json:"toolchain_digest"`
	TaskID         string `json:"task_id"`
}

// InternalParameters are platform-controlled values enforced by Hanzo Cloud / Forge.
type InternalParameters struct {
	TenantID      string `json:"tenant_id"`
	ProjectID     string `json:"project_id"`
	RuntimeURI    string `json:"runtime_uri"`
	RuntimeDigest string `json:"runtime_digest"`
	ForgeOrigin   string `json:"forge_origin"`
	IAMIssuer     string `json:"iam_issuer"`
	IAMAudience   string `json:"iam_audience"`
}

// ResourceDescriptor identifies a dependency (source revision, toolchain, runtime).
type ResourceDescriptor struct {
	URI    string            `json:"uri"`
	Digest map[string]string `json:"digest"`
	Name   string            `json:"name,omitempty"`
}

// RunDetails records the builder identity and build execution metadata.
type RunDetails struct {
	Builder  Builder       `json:"builder"`
	Metadata BuildMetadata `json:"metadata"`
}

// Builder identifies the trusted build platform (e.g. Hanzo Factory / Visor runner).
type Builder struct {
	ID      string            `json:"id"`
	Version map[string]string `json:"version,omitempty"`
}

// BuildMetadata records invocation identity and timestamps.
type BuildMetadata struct {
	InvocationID string    `json:"invocationId"`
	StartedOn    time.Time `json:"startedOn"`
	FinishedOn   time.Time `json:"finishedOn"`
}

// DSSEEnvelope is a Dead Simple Signing Envelope v1.
type DSSEEnvelope struct {
	PayloadType string          `json:"payloadType"`
	Payload     string          `json:"payload"` // standard base64
	Signatures  []DSSESignature `json:"signatures"`
}

// DSSESignature holds one signature over the DSSE PAE.
type DSSESignature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"` // standard base64
}

// TransparencyLogEntry is a Rekor-compatible RFC 6962 inclusion proof entry.
type TransparencyLogEntry struct {
	LogIndex       int64    `json:"logIndex"`
	LogID          string   `json:"logId"`          // sha256 hex of log public key
	IntegratedTime int64    `json:"integratedTime"` // unix seconds
	TreeSize       int64    `json:"treeSize"`
	RootHash       string   `json:"rootHash"`      // sha256 hex
	LeafHash       string   `json:"leafHash"`      // RFC 6962 0x00 || entry hash
	Hashes         []string `json:"hashes"`        // sibling hashes bottom-up
	CheckpointSig  string   `json:"checkpointSig"` // base64 signature over root checkpoint
}

// VerificationMaterial holds either a Fulcio-style X.509 cert chain (keyless)
// or a static public key hint (key-based), plus optional transparency log proofs.
type VerificationMaterial struct {
	CertificatePEM string                 `json:"certificatePem,omitempty"`
	PublicKeyID    string                 `json:"publicKeyId,omitempty"`
	Algorithm      string                 `json:"algorithm"` // "ecdsa-p256-sha256" | "ed25519"
	TlogEntries    []TransparencyLogEntry `json:"tlogEntries,omitempty"`
}

// SigstoreBundle is a Cosign-compatible Sigstore Bundle v0.3.
type SigstoreBundle struct {
	MediaType            string               `json:"mediaType"`
	VerificationMaterial VerificationMaterial `json:"verificationMaterial"`
	DSSEEnvelope         DSSEEnvelope         `json:"dsseEnvelope"`
}
