// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// mesh_receipts.go implements self-contained, deterministically serializable,
// FIPS 204 ML-DSA-65 signed placement and failover receipts for apps/network
// (wire-compatible with hanzo.receipt/v1 across compute and billing without
// importing sibling apps).
//
// Security & determinism invariants:
//   - Canonical ReceiptID ("rcpt-" + 32 hex chars of SHA3-256 over domain
//     "hanzo.receipt.id.v1\x00" + canonical JSON) covers Finality, FencingToken,
//     LeaseKey, OrgID, Verification.Placement, commitments, and signer metadata.
//   - FIPS 204 ML-DSA-65 signature over domain "hanzo.receipt.v1\x00" +
//     canonical JSON is independently verifiable offline with VerifyMLDSA65
//     against an explicitly anchored expectedPub (nil fails closed).
//   - Deterministic ReplayMeshReceipts verifies every signature against
//     expectedPub, deduplicates identical ReceiptIDs idempotently, rejects
//     duplicate or regressive fencing tokens on non-duplicate transitions,
//     enforces tenant OrgID isolation, and computes a deterministic SHA3-256
//     StateHash with zero SQL access.
package network

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha3"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"hanzo.ai/ha/lease"
)

const (
	// MeshReceiptProtocolVersionV1 is the canonical wire version for signed
	// mesh placement and failover receipts (byte-compatible with hanzo.receipt/v1).
	MeshReceiptProtocolVersionV1 = "hanzo.receipt/v1"
	// MeshReceiptSignatureAlgMLDSA65 is the FIPS 204 ML-DSA-65 signature algorithm.
	MeshReceiptSignatureAlgMLDSA65 = "ML-DSA-65"

	meshReceiptSignDomain = "hanzo.receipt.v1\x00"
	meshReceiptIDDomain   = "hanzo.receipt.id.v1\x00"

	meshReceiptNetworkID  = "hanzo-mesh"
	meshReceiptProviderID = "hanzo-network-mesh"
)

// MeshReceiptServiceKind identifies the canonical service class of a mesh receipt.
type MeshReceiptServiceKind string

const (
	MeshReceiptKindPlacement    MeshReceiptServiceKind = "placement"
	MeshReceiptKindFailover     MeshReceiptServiceKind = "failover"
	MeshReceiptKindDeployment   MeshReceiptServiceKind = "deployment"
	MeshReceiptKindMigration    MeshReceiptServiceKind = "migration"
	MeshReceiptKindCancellation MeshReceiptServiceKind = "cancellation"
)

// MeshReceiptOutcome identifies the closed outcome of a mesh placement/failover receipt.
type MeshReceiptOutcome string

const (
	MeshReceiptOutcomePlaced     MeshReceiptOutcome = "placed"
	MeshReceiptOutcomeReplaced   MeshReceiptOutcome = "replaced"
	MeshReceiptOutcomeUnreplaced MeshReceiptOutcome = "unreplaced"
	MeshReceiptOutcomeCanceled   MeshReceiptOutcome = "canceled"
	MeshReceiptOutcomeExpired    MeshReceiptOutcome = "expired"
)

// MeshReceiptFinality identifies the finality state bound into ReceiptID and ML-DSA-65 signature.
type MeshReceiptFinality string

const (
	MeshReceiptFinalityPending  MeshReceiptFinality = "pending"
	MeshReceiptFinalityRecorded MeshReceiptFinality = "recorded"
	MeshReceiptFinalityVerified MeshReceiptFinality = "verified"
	MeshReceiptFinalitySettled  MeshReceiptFinality = "settled"
	MeshReceiptFinalityDisputed MeshReceiptFinality = "disputed"
	MeshReceiptFinalityReverted MeshReceiptFinality = "reverted"
)

var (
	// ErrInvalidMeshReceipt indicates a malformed receipt envelope, commitment, or ReceiptID.
	ErrInvalidMeshReceipt = errors.New("network: invalid mesh receipt envelope")
	// ErrMeshReceiptSignatureInvalid indicates a missing, malformed, untrusted, or failing ML-DSA-65 signature.
	ErrMeshReceiptSignatureInvalid = errors.New("network: mesh receipt ML-DSA-65 signature invalid")
	// ErrMeshReceiptConflict indicates a ReceiptID collided with a different canonical payload.
	ErrMeshReceiptConflict = errors.New("network: mesh receipt id conflict with different payload")
	// ErrMeshStaleFencingToken indicates a zero, duplicate, or regressive fencing token.
	ErrMeshStaleFencingToken = errors.New("network: stale or non-monotonic mesh fencing token")
	// ErrMeshOrgMismatch indicates a cross-tenant organization mismatch (fail-closed).
	ErrMeshOrgMismatch = errors.New("network: mesh organization mismatch")
	// ErrMeshPlacementConflict indicates a concurrent placement/failover contention conflict.
	ErrMeshPlacementConflict = errors.New("network: concurrent mesh placement conflict")
	// ErrMeshQuorumLost indicates consensus quorum or backing store unavailability (fail-closed 503).
	ErrMeshQuorumLost = fmt.Errorf("network: mesh quorum or store unavailable: %w", lease.ErrQuorumLost)
)

// MeshReceiptConsumption captures optional resource usage metadata on a receipt.
type MeshReceiptConsumption struct {
	DurationMS      int64              `json:"duration_ms,omitempty"`
	GPUSeconds      float64            `json:"gpu_seconds,omitempty"`
	CPUSeconds      float64            `json:"cpu_seconds,omitempty"`
	MemoryGBSeconds float64            `json:"memory_gb_seconds,omitempty"`
	InputTokens     int64              `json:"input_tokens,omitempty"`
	OutputTokens    int64              `json:"output_tokens,omitempty"`
	StorageBytes    int64              `json:"storage_bytes,omitempty"`
	EgressBytes     int64              `json:"egress_bytes,omitempty"`
	Units           float64            `json:"units,omitempty"`
	UnitName        string             `json:"unit_name,omitempty"`
	Metrics         map[string]float64 `json:"metrics,omitempty"`
}

// MeshReceiptPricing carries optional account attribution matching hanzo.receipt/v1.
type MeshReceiptPricing struct {
	Currency         string `json:"currency,omitempty"`
	AmountDecimal    string `json:"amount_decimal,omitempty"`
	UnitPriceDecimal string `json:"unit_price_decimal,omitempty"`
	PayerAccount     string `json:"payer_account,omitempty"`
	PayeeAccount     string `json:"payee_account,omitempty"`
	Model            string `json:"model,omitempty"`
	Project          string `json:"project,omitempty"`
}

// MeshPlacementEvidence binds replica placement and failover transition fields
// into the canonical signed receipt log for deterministic replay.
type MeshPlacementEvidence struct {
	App             string `json:"app,omitempty"`
	Revision        int64  `json:"revision,omitempty"`
	ManifestDigest  string `json:"manifest_digest,omitempty"`
	NodeID          string `json:"node_id,omitempty"`
	EvictedNode     string `json:"evicted_node,omitempty"`
	EvictedDomain   string `json:"evicted_domain,omitempty"`
	ReplacementNode string `json:"replacement_node,omitempty"`
	FailureDomain   string `json:"failure_domain,omitempty"`
	ExecutionClass  string `json:"execution_class,omitempty"`
	TrustTier       string `json:"trust_tier,omitempty"`
	Reason          string `json:"reason,omitempty"`
	Seq             int64  `json:"seq,omitempty"`
}

// MeshReceiptVerification records verification metadata and placement evidence.
type MeshReceiptVerification struct {
	Method          string                 `json:"method,omitempty"`
	AttestationRoot string                 `json:"attestation_root,omitempty"`
	QuasarEpoch     uint64                 `json:"quasar_epoch,omitempty"`
	VerifierID      string                 `json:"verifier_id,omitempty"`
	EvidenceDigest  string                 `json:"evidence_digest,omitempty"`
	Placement       *MeshPlacementEvidence `json:"placement,omitempty"`
}

// MeshReceiptEnvelope is the canonical FIPS 204 ML-DSA-65 signed execution
// receipt envelope v1 (`hanzo.receipt/v1`) emitted for mesh placements and failovers.
type MeshReceiptEnvelope struct {
	ProtocolVersion    string                  `json:"protocol_version"`
	ReceiptID          string                  `json:"receipt_id"`
	ServiceKind        MeshReceiptServiceKind  `json:"service_kind"`
	NetworkID          string                  `json:"network_id"`
	OrgID              string                  `json:"org_id"`
	ProviderID         string                  `json:"provider_id"`
	WorkerID           string                  `json:"worker_id,omitempty"`
	DeviceID           string                  `json:"device_id,omitempty"`
	JobID              string                  `json:"job_id,omitempty"`
	AttemptID          string                  `json:"attempt_id,omitempty"`
	LeaseID            string                  `json:"lease_id,omitempty"`
	LeaseKey           string                  `json:"lease_key,omitempty"`
	FencingToken       uint64                  `json:"fencing_token,omitempty"`
	InputCommitment    string                  `json:"input_commitment"`
	OutputCommitment   string                  `json:"output_commitment"`
	WorkloadCommitment string                  `json:"workload_commitment"`
	Consumption        MeshReceiptConsumption  `json:"consumption"`
	Outcome            MeshReceiptOutcome      `json:"outcome"`
	Pricing            MeshReceiptPricing      `json:"pricing"`
	Verification       MeshReceiptVerification `json:"verification"`
	SignerKeyID        string                  `json:"signer_key_id,omitempty"`
	SignerPublicKey    []byte                  `json:"signer_public_key,omitempty"`
	SignatureAlg       string                  `json:"signature_alg,omitempty"`
	Signature          []byte                  `json:"signature,omitempty"`
	SettlementRef      string                  `json:"settlement_ref,omitempty"`
	Finality           MeshReceiptFinality     `json:"finality,omitempty"`
	IssuedAt           time.Time               `json:"issued_at"`
}

// MeshSHA3Commitment returns the canonical 64-char lowercase hex SHA3-256 digest of data.
func MeshSHA3Commitment(data []byte) string {
	sum := sha3.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isMeshHexSHA3(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// canonicalUnsignedMeshReceipt mirrors apps/billing.canonicalUnsignedReceipt and
// apps/compute.canonicalUnsignedComputeReceipt field-for-field (including Finality)
// so ReceiptID and ML-DSA-65 signatures are byte-identical across the platform.
type canonicalUnsignedMeshReceipt struct {
	ProtocolVersion    string                  `json:"protocol_version"`
	ServiceKind        MeshReceiptServiceKind  `json:"service_kind"`
	NetworkID          string                  `json:"network_id"`
	OrgID              string                  `json:"org_id"`
	ProviderID         string                  `json:"provider_id"`
	WorkerID           string                  `json:"worker_id,omitempty"`
	DeviceID           string                  `json:"device_id,omitempty"`
	JobID              string                  `json:"job_id,omitempty"`
	AttemptID          string                  `json:"attempt_id,omitempty"`
	LeaseID            string                  `json:"lease_id,omitempty"`
	LeaseKey           string                  `json:"lease_key,omitempty"`
	FencingToken       uint64                  `json:"fencing_token,omitempty"`
	InputCommitment    string                  `json:"input_commitment"`
	OutputCommitment   string                  `json:"output_commitment"`
	WorkloadCommitment string                  `json:"workload_commitment"`
	Consumption        MeshReceiptConsumption  `json:"consumption"`
	Outcome            MeshReceiptOutcome      `json:"outcome"`
	Pricing            MeshReceiptPricing      `json:"pricing"`
	Verification       MeshReceiptVerification `json:"verification"`
	SignerKeyID        string                  `json:"signer_key_id,omitempty"`
	SignerPublicKey    []byte                  `json:"signer_public_key,omitempty"`
	SignatureAlg       string                  `json:"signature_alg,omitempty"`
	Finality           MeshReceiptFinality     `json:"finality,omitempty"`
	IssuedAt           string                  `json:"issued_at"`
}

func (r MeshReceiptEnvelope) canonicalBodyBytes() ([]byte, error) {
	ver := r.ProtocolVersion
	if ver == "" {
		ver = MeshReceiptProtocolVersionV1
	}
	issued := ""
	if !r.IssuedAt.IsZero() {
		issued = r.IssuedAt.UTC().Format(time.RFC3339Nano)
	}
	u := canonicalUnsignedMeshReceipt{
		ProtocolVersion:    ver,
		ServiceKind:        r.ServiceKind,
		NetworkID:          strings.TrimSpace(r.NetworkID),
		OrgID:              strings.TrimSpace(r.OrgID),
		ProviderID:         strings.TrimSpace(r.ProviderID),
		WorkerID:           strings.TrimSpace(r.WorkerID),
		DeviceID:           strings.TrimSpace(r.DeviceID),
		JobID:              strings.TrimSpace(r.JobID),
		AttemptID:          strings.TrimSpace(r.AttemptID),
		LeaseID:            strings.TrimSpace(r.LeaseID),
		LeaseKey:           strings.TrimSpace(r.LeaseKey),
		FencingToken:       r.FencingToken,
		InputCommitment:    strings.ToLower(strings.TrimSpace(r.InputCommitment)),
		OutputCommitment:   strings.ToLower(strings.TrimSpace(r.OutputCommitment)),
		WorkloadCommitment: strings.ToLower(strings.TrimSpace(r.WorkloadCommitment)),
		Consumption:        r.Consumption,
		Outcome:            r.Outcome,
		Pricing:            r.Pricing,
		Verification:       r.Verification,
		SignerKeyID:        strings.TrimSpace(r.SignerKeyID),
		SignerPublicKey:    r.SignerPublicKey,
		SignatureAlg:       strings.TrimSpace(r.SignatureAlg),
		Finality:           r.Finality,
		IssuedAt:           issued,
	}
	return json.Marshal(u)
}

// ComputeReceiptID deterministically computes the canonical ReceiptID
// ("rcpt-" + 32 hex chars of SHA3-256 over the domain-separated canonical body).
func (r MeshReceiptEnvelope) ComputeReceiptID() (string, error) {
	body, err := r.canonicalBodyBytes()
	if err != nil {
		return "", err
	}
	h := sha3.New256()
	_, _ = h.Write([]byte(meshReceiptIDDomain))
	_, _ = h.Write(body)
	return "rcpt-" + hex.EncodeToString(h.Sum(nil))[:32], nil
}

// CanonicalSignBytes returns the exact domain-separated bytes signed by ML-DSA-65.
func (r MeshReceiptEnvelope) CanonicalSignBytes() ([]byte, error) {
	body, err := r.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(meshReceiptSignDomain)+len(body))
	out = append(out, meshReceiptSignDomain...)
	out = append(out, body...)
	return out, nil
}

// Validate checks structural, commitment, fencing, finality, and deterministic
// ReceiptID invariants on the receipt envelope.
func (r MeshReceiptEnvelope) Validate() error {
	if r.ProtocolVersion != MeshReceiptProtocolVersionV1 {
		return fmt.Errorf("%w: unsupported protocol_version %q (want %q)", ErrInvalidMeshReceipt, r.ProtocolVersion, MeshReceiptProtocolVersionV1)
	}
	switch r.ServiceKind {
	case MeshReceiptKindPlacement, MeshReceiptKindFailover, MeshReceiptKindDeployment,
		MeshReceiptKindMigration, MeshReceiptKindCancellation:
	default:
		return fmt.Errorf("%w: unsupported service_kind %q", ErrInvalidMeshReceipt, r.ServiceKind)
	}
	for _, f := range []struct {
		name string
		val  string
	}{
		{"network_id", r.NetworkID},
		{"org_id", r.OrgID},
		{"provider_id", r.ProviderID},
		{"worker_id", r.WorkerID},
		{"device_id", r.DeviceID},
		{"job_id", r.JobID},
		{"attempt_id", r.AttemptID},
		{"lease_id", r.LeaseID},
		{"lease_key", r.LeaseKey},
		{"signer_key_id", r.SignerKeyID},
		{"signature_alg", r.SignatureAlg},
	} {
		if f.val != strings.TrimSpace(f.val) {
			return fmt.Errorf("%w: %s must not contain leading or trailing whitespace", ErrInvalidMeshReceipt, f.name)
		}
	}
	if r.Verification.Placement != nil && r.Verification.Placement.App != strings.TrimSpace(r.Verification.Placement.App) {
		return fmt.Errorf("%w: verification.placement.app must not contain leading or trailing whitespace", ErrInvalidMeshReceipt)
	}
	if r.OrgID == "" {
		return fmt.Errorf("%w: org_id is required", ErrInvalidMeshReceipt)
	}
	if r.ProviderID == "" {
		return fmt.Errorf("%w: provider_id is required", ErrInvalidMeshReceipt)
	}
	if r.LeaseKey == "" {
		return fmt.Errorf("%w: lease_key is required", ErrInvalidMeshReceipt)
	}
	if r.FencingToken == 0 {
		return fmt.Errorf("%w: fencing_token must be positive", ErrInvalidMeshReceipt)
	}
	if !isMeshHexSHA3(r.InputCommitment) {
		return fmt.Errorf("%w: input_commitment must be canonical 64-char lowercase hex SHA3-256", ErrInvalidMeshReceipt)
	}
	if !isMeshHexSHA3(r.OutputCommitment) {
		return fmt.Errorf("%w: output_commitment must be canonical 64-char lowercase hex SHA3-256", ErrInvalidMeshReceipt)
	}
	if !isMeshHexSHA3(r.WorkloadCommitment) {
		return fmt.Errorf("%w: workload_commitment must be canonical 64-char lowercase hex SHA3-256", ErrInvalidMeshReceipt)
	}
	switch r.Finality {
	case MeshReceiptFinalityPending, MeshReceiptFinalityRecorded, MeshReceiptFinalityVerified,
		MeshReceiptFinalitySettled, MeshReceiptFinalityDisputed, MeshReceiptFinalityReverted:
	default:
		return fmt.Errorf("%w: unsupported or missing finality %q", ErrInvalidMeshReceipt, r.Finality)
	}
	expectedID, err := r.ComputeReceiptID()
	if err != nil {
		return fmt.Errorf("%w: compute receipt id: %v", ErrInvalidMeshReceipt, err)
	}
	if strings.TrimSpace(r.ReceiptID) == "" {
		return fmt.Errorf("%w: receipt_id is required", ErrInvalidMeshReceipt)
	}
	if r.ReceiptID != expectedID {
		return fmt.Errorf("%w: receipt_id %q does not match canonical digest %q", ErrInvalidMeshReceipt, r.ReceiptID, expectedID)
	}
	return nil
}

// SignMLDSA65 normalizes metadata, binds the signer's ML-DSA-65 public key,
// computes the deterministic ReceiptID (covering Finality), validates, and
// attaches a FIPS 204 ML-DSA-65 signature over CanonicalSignBytes.
func (r *MeshReceiptEnvelope) SignMLDSA65(sk *mldsa.PrivateKey, keyID string) error {
	if sk == nil || sk.PublicKey().Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: private key must be ML-DSA-65", ErrMeshReceiptSignatureInvalid)
	}
	r.ProtocolVersion = strings.TrimSpace(r.ProtocolVersion)
	if r.ProtocolVersion == "" {
		r.ProtocolVersion = MeshReceiptProtocolVersionV1
	}
	r.NetworkID = strings.TrimSpace(r.NetworkID)
	if r.NetworkID == "" {
		r.NetworkID = meshReceiptNetworkID
	}
	r.OrgID = strings.TrimSpace(r.OrgID)
	r.ProviderID = strings.TrimSpace(r.ProviderID)
	if r.ProviderID == "" {
		r.ProviderID = meshReceiptProviderID
	}
	r.WorkerID = strings.TrimSpace(r.WorkerID)
	r.DeviceID = strings.TrimSpace(r.DeviceID)
	r.JobID = strings.TrimSpace(r.JobID)
	r.AttemptID = strings.TrimSpace(r.AttemptID)
	r.LeaseID = strings.TrimSpace(r.LeaseID)
	r.LeaseKey = strings.TrimSpace(r.LeaseKey)
	r.InputCommitment = strings.ToLower(strings.TrimSpace(r.InputCommitment))
	r.OutputCommitment = strings.ToLower(strings.TrimSpace(r.OutputCommitment))
	r.WorkloadCommitment = strings.ToLower(strings.TrimSpace(r.WorkloadCommitment))
	if r.Verification.Placement != nil {
		r.Verification.Placement.App = strings.TrimSpace(r.Verification.Placement.App)
	}
	if r.IssuedAt.IsZero() {
		r.IssuedAt = time.Now().UTC()
	} else {
		r.IssuedAt = r.IssuedAt.UTC()
	}
	if r.Finality == "" {
		r.Finality = MeshReceiptFinalityRecorded
	}
	if r.Verification.QuasarEpoch == 0 {
		r.Verification.QuasarEpoch = r.FencingToken
	}
	r.SignatureAlg = MeshReceiptSignatureAlgMLDSA65
	r.SignerKeyID = strings.TrimSpace(keyID)
	r.SignerPublicKey = sk.PublicKey().Bytes()

	id, err := r.ComputeReceiptID()
	if err != nil {
		return err
	}
	r.ReceiptID = id

	if err := r.Validate(); err != nil {
		return err
	}
	msg, err := r.CanonicalSignBytes()
	if err != nil {
		return err
	}
	sig, err := sk.Sign(nil, msg, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMeshReceiptSignatureInvalid, err)
	}
	r.Signature = sig
	return nil
}

// VerifyMLDSA65 validates the receipt envelope and cryptographically verifies its
// FIPS 204 ML-DSA-65 signature completely offline against an explicitly anchored
// expectedPub key. Passing nil or a mismatched key fails closed. Any tampering
// with Finality, FencingToken, OrgID, Placement evidence, or signature fails closed.
func (r MeshReceiptEnvelope) VerifyMLDSA65(expectedPub *mldsa.PublicKey) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.SignatureAlg != MeshReceiptSignatureAlgMLDSA65 {
		return fmt.Errorf("%w: unsupported signature_alg %q", ErrMeshReceiptSignatureInvalid, r.SignatureAlg)
	}
	if len(r.Signature) != mldsa.MLDSA65SignatureSize {
		return fmt.Errorf("%w: invalid ML-DSA-65 signature length %d (want %d)", ErrMeshReceiptSignatureInvalid, len(r.Signature), mldsa.MLDSA65SignatureSize)
	}
	if expectedPub == nil {
		return fmt.Errorf("%w: trusted expected public key is required (fail-closed)", ErrMeshReceiptSignatureInvalid)
	}
	if expectedPub.Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: expected public key must be ML-DSA-65", ErrMeshReceiptSignatureInvalid)
	}
	if len(r.SignerPublicKey) == 0 || !bytes.Equal(r.SignerPublicKey, expectedPub.Bytes()) {
		return fmt.Errorf("%w: signer_public_key does not match trusted key", ErrMeshReceiptSignatureInvalid)
	}
	msg, err := r.CanonicalSignBytes()
	if err != nil {
		return err
	}
	if err := mldsa.Verify(expectedPub, msg, r.Signature, nil); err != nil {
		return fmt.Errorf("%w: %v", ErrMeshReceiptSignatureInvalid, err)
	}
	return nil
}

// MeshReceiptSigner holds a FIPS 204 ML-DSA-65 keypair used to sign and
// self-verify mesh placement and failover receipt envelopes.
type MeshReceiptSigner struct {
	sk    *mldsa.PrivateKey
	pub   *mldsa.PublicKey
	keyID string
}

// NewMeshReceiptSigner creates a MeshReceiptSigner from sk, generating a fresh
// ephemeral FIPS 204 ML-DSA-65 keypair when sk is nil.
func NewMeshReceiptSigner(sk *mldsa.PrivateKey, keyID string) (*MeshReceiptSigner, error) {
	if sk == nil {
		var err error
		sk, err = mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			return nil, fmt.Errorf("network: generate ML-DSA-65 mesh receipt key: %w", err)
		}
	}
	pub := sk.PublicKey()
	if pub.Parameters() != mldsa.MLDSA65() {
		return nil, fmt.Errorf("%w: signer key must be ML-DSA-65", ErrMeshReceiptSignatureInvalid)
	}
	kid := strings.TrimSpace(keyID)
	if kid == "" {
		kid = "network-mesh-mldsa65-" + MeshSHA3Commitment(pub.Bytes())[:16]
	}
	return &MeshReceiptSigner{
		sk:    sk,
		pub:   pub,
		keyID: kid,
	}, nil
}

// NewMeshReceiptSignerFromEnv derives a deterministic ML-DSA-65 signer from
// HANZO_NETWORK_RECEIPT_KEY_SEED (64-hex / 32-byte seed) when set, falling back
// to an ephemeral keypair in dev/test. Fails closed if the env var is malformed.
func NewMeshReceiptSignerFromEnv() (*MeshReceiptSigner, error) {
	keyID := strings.TrimSpace(os.Getenv("HANZO_NETWORK_RECEIPT_KEY_ID"))
	seedHex := strings.TrimSpace(os.Getenv("HANZO_NETWORK_RECEIPT_KEY_SEED"))
	if seedHex == "" {
		return NewMeshReceiptSigner(nil, keyID)
	}
	seed, err := hex.DecodeString(strings.TrimPrefix(seedHex, "0x"))
	if err != nil || len(seed) != 32 {
		return nil, errors.New("network: HANZO_NETWORK_RECEIPT_KEY_SEED must be 64 hex chars (32 bytes)")
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return nil, fmt.Errorf("network: derive ML-DSA-65 mesh receipt key: %w", err)
	}
	return NewMeshReceiptSigner(sk, keyID)
}

// PublicKey returns the signer's FIPS 204 ML-DSA-65 public key.
func (s *MeshReceiptSigner) PublicKey() *mldsa.PublicKey {
	if s == nil {
		return nil
	}
	return s.pub
}

// KeyID returns the signer's deterministic key identifier.
func (s *MeshReceiptSigner) KeyID() string {
	if s == nil {
		return ""
	}
	return s.keyID
}

// Sign signs env with ML-DSA-65 and immediately verifies the produced signature
// against s.pub so no malformed or unverifiable receipt can ever be persisted.
func (s *MeshReceiptSigner) Sign(env *MeshReceiptEnvelope) error {
	if s == nil || s.sk == nil {
		return fmt.Errorf("%w: nil mesh receipt signer", ErrMeshReceiptSignatureInvalid)
	}
	if env == nil {
		return fmt.Errorf("%w: nil receipt envelope", ErrInvalidMeshReceipt)
	}
	if err := env.SignMLDSA65(s.sk, s.keyID); err != nil {
		return err
	}
	return env.VerifyMLDSA65(s.pub)
}

// ReplayedMeshPlacement is the deterministically replayed replica state for one app.
type ReplayedMeshPlacement struct {
	OrgID          string                           `json:"org_id"`
	App            string                           `json:"app"`
	Revision       int64                            `json:"revision"`
	ManifestDigest string                           `json:"manifest_digest,omitempty"`
	FencingToken   uint64                           `json:"fencing_token"`
	ActiveNodes    map[string]MeshPlacementEvidence `json:"active_nodes"`
	Evictions      int                              `json:"evictions"`
	LastSeq        int64                            `json:"last_seq"`
}

// MeshReplayState is the full deterministic placement state rebuilt solely from
// a sequence of cryptographically verified ML-DSA-65 MeshReceiptEnvelope records.
type MeshReplayState struct {
	TotalReceipts     int                               `json:"total_receipts"`
	UniqueReceipts    int                               `json:"unique_receipts"`
	DuplicatesSkipped int                               `json:"duplicates_skipped"`
	Placements        map[string]*ReplayedMeshPlacement `json:"placements"`
	HighWaterFence    map[string]uint64                 `json:"high_water_fence"`
	StateHash         string                            `json:"state_hash"`
}

// ReplayMeshReceipts verifies every receipt's FIPS 204 ML-DSA-65 signature
// offline against expectedPub (failing closed on nil/wrong key or tampered
// Finality/payload), enforces optional tenant OrgID scoping, skips exact
// duplicate ReceiptIDs idempotently with zero duplicate state transitions,
// rejects duplicate or lower fencing tokens on distinct transitions
// (ErrMeshStaleFencingToken), and computes a deterministic SHA3-256 StateHash.
func ReplayMeshReceipts(receipts []MeshReceiptEnvelope, expectedPub *mldsa.PublicKey, expectedOrg string) (*MeshReplayState, error) {
	if expectedPub == nil {
		return nil, fmt.Errorf("%w: trusted expected public key is required (fail-closed)", ErrMeshReceiptSignatureInvalid)
	}
	wantOrg := strings.TrimSpace(expectedOrg)

	st := &MeshReplayState{
		TotalReceipts:  len(receipts),
		Placements:     make(map[string]*ReplayedMeshPlacement),
		HighWaterFence: make(map[string]uint64),
	}
	seen := make(map[string]string, len(receipts))

	for i, r := range receipts {
		if err := r.VerifyMLDSA65(expectedPub); err != nil {
			return nil, fmt.Errorf("replay[%d] %s: %w", i, r.ReceiptID, err)
		}
		if wantOrg != "" && strings.TrimSpace(r.OrgID) != wantOrg {
			return nil, fmt.Errorf("replay[%d] %s: %w: got org %q, want %q", i, r.ReceiptID, ErrMeshOrgMismatch, r.OrgID, wantOrg)
		}

		body, err := r.canonicalBodyBytes()
		if err != nil {
			return nil, err
		}
		bodyDigest := MeshSHA3Commitment(body)
		if prevDigest, dup := seen[r.ReceiptID]; dup {
			if prevDigest != bodyDigest {
				return nil, fmt.Errorf("replay[%d] %s: %w", i, r.ReceiptID, ErrMeshReceiptConflict)
			}
			st.DuplicatesSkipped++
			continue
		}
		seen[r.ReceiptID] = bodyDigest
		st.UniqueReceipts++

		if r.FencingToken == 0 {
			return nil, fmt.Errorf("replay[%d] %s: %w: zero fencing token", i, r.ReceiptID, ErrMeshStaleFencingToken)
		}
		leaseKey := strings.TrimSpace(r.LeaseKey)
		if hi, exists := st.HighWaterFence[leaseKey]; exists && r.FencingToken <= hi {
			return nil, fmt.Errorf("replay[%d] %s: %w: lease=%s token=%d <= high_water=%d",
				i, r.ReceiptID, ErrMeshStaleFencingToken, leaseKey, r.FencingToken, hi)
		}
		st.HighWaterFence[leaseKey] = r.FencingToken

		if pl := r.Verification.Placement; pl != nil && strings.TrimSpace(pl.App) != "" {
			orgID := strings.TrimSpace(r.OrgID)
			appName := strings.TrimSpace(pl.App)
			appKey := orgID + "/" + appName
			rp, ok := st.Placements[appKey]
			if !ok {
				rp = &ReplayedMeshPlacement{
					OrgID:       orgID,
					App:         appName,
					ActiveNodes: make(map[string]MeshPlacementEvidence),
				}
				st.Placements[appKey] = rp
			}
			if pl.Revision > rp.Revision {
				rp.Revision = pl.Revision
			}
			if pl.ManifestDigest != "" {
				rp.ManifestDigest = pl.ManifestDigest
			}
			if pl.Seq > rp.LastSeq {
				rp.LastSeq = pl.Seq
			}
			if r.FencingToken > rp.FencingToken {
				rp.FencingToken = r.FencingToken
			}
			switch r.ServiceKind {
			case MeshReceiptKindPlacement, MeshReceiptKindDeployment:
				node := strings.TrimSpace(pl.NodeID)
				if node == "" {
					node = strings.TrimSpace(pl.ReplacementNode)
				}
				if node != "" {
					ev := *pl
					ev.NodeID = node
					rp.ActiveNodes[node] = ev
				}
			case MeshReceiptKindFailover, MeshReceiptKindMigration:
				if evicted := strings.TrimSpace(pl.EvictedNode); evicted != "" {
					delete(rp.ActiveNodes, evicted)
					rp.Evictions++
				}
				if repl := strings.TrimSpace(pl.ReplacementNode); repl != "" {
					ev := *pl
					ev.NodeID = repl
					rp.ActiveNodes[repl] = ev
				}
			case MeshReceiptKindCancellation:
				if node := strings.TrimSpace(pl.NodeID); node != "" {
					delete(rp.ActiveNodes, node)
				}
			}
		}
	}

	st.StateHash = computeMeshReplayStateHash(st)
	return st, nil
}

func computeMeshReplayStateHash(st *MeshReplayState) string {
	placeKeys := slices.Sorted(maps.Keys(st.Placements))
	fenceKeys := slices.Sorted(maps.Keys(st.HighWaterFence))

	h := sha3.New256()
	_, _ = h.Write([]byte("hanzo.network.mesh.receipt.replay.v1\x00"))
	for _, k := range placeKeys {
		p := st.Placements[k]
		b, _ := json.Marshal(p)
		_, _ = h.Write([]byte("P:"))
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
	for _, k := range fenceKeys {
		_, _ = fmt.Fprintf(h, "F:%s=%d\n", k, st.HighWaterFence[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}
