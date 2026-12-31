// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// receipt_envelope.go implements the canonical Signed Execution Receipt Envelope v1
// (hanzo.receipt/v1) shared across compute, inference, storage, network placement,
// failover, reservation, and billing settlement.
//
// Every receipt carries:
//   - a closed service-kind taxonomy covering all 16 platform service classes;
//   - protocol version, network/org/provider/worker/job/attempt IDs;
//   - Quasar lease key + monotonic fencing token;
//   - SHA3-256 input, output, and workload commitments;
//   - measured consumption, outcome, exact decimal pricing, and verification evidence;
//   - FIPS 204 ML-DSA-65 signature bytes;
//   - deterministic ReceiptID for strictly-once economic ledger settlement;
//   - deterministic ReplayReceipts that rebuilds exact billing and placement state
//     solely from the authoritative receipt log.
package billing

import (
	"bytes"
	"context"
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
	"sync"
	"time"

	credit "hanzo.ai/cloud/money"
)

const (
	// ReceiptProtocolVersionV1 is the canonical wire version for ReceiptEnvelopeV1.
	ReceiptProtocolVersionV1 = "hanzo.receipt/v1"
	// ReceiptSignatureAlgMLDSA65 is the FIPS 204 ML-DSA-65 signature algorithm identifier.
	ReceiptSignatureAlgMLDSA65 = "ML-DSA-65"

	receiptSignDomain = "hanzo.receipt.v1\x00"
	receiptIDDomain   = "hanzo.receipt.id.v1\x00"
)

// ReceiptServiceKind is the closed taxonomy of billable and auditable Hanzo Cloud
// execution and coordination services.
type ReceiptServiceKind string

const (
	ServiceCompute      ReceiptServiceKind = "compute"
	ServiceInference    ReceiptServiceKind = "inference"
	ServiceTraining     ReceiptServiceKind = "training"
	ServiceStorage      ReceiptServiceKind = "storage"
	ServiceBandwidth    ReceiptServiceKind = "bandwidth"
	ServiceModelHosting ReceiptServiceKind = "model_hosting"
	ServiceDatabase     ReceiptServiceKind = "database"
	ServiceBuild        ReceiptServiceKind = "build"
	ServiceAgent        ReceiptServiceKind = "agent"
	ServiceScience      ReceiptServiceKind = "science"
	ServiceReservation  ReceiptServiceKind = "reservation"
	ServiceCancellation ReceiptServiceKind = "cancellation"
	ServicePlacement    ReceiptServiceKind = "placement"
	ServiceFailover     ReceiptServiceKind = "failover"
	ServiceDeployment   ReceiptServiceKind = "deployment"
	ServiceMigration    ReceiptServiceKind = "migration"
)

var validServiceKinds = map[ReceiptServiceKind]struct{}{
	ServiceCompute:      {},
	ServiceInference:    {},
	ServiceTraining:     {},
	ServiceStorage:      {},
	ServiceBandwidth:    {},
	ServiceModelHosting: {},
	ServiceDatabase:     {},
	ServiceBuild:        {},
	ServiceAgent:        {},
	ServiceScience:      {},
	ServiceReservation:  {},
	ServiceCancellation: {},
	ServicePlacement:    {},
	ServiceFailover:     {},
	ServiceDeployment:   {},
	ServiceMigration:    {},
}

// AllReceiptServiceKinds returns all 16 canonical service kinds in deterministic order.
func AllReceiptServiceKinds() []ReceiptServiceKind {
	return []ReceiptServiceKind{
		ServiceCompute,
		ServiceInference,
		ServiceTraining,
		ServiceStorage,
		ServiceBandwidth,
		ServiceModelHosting,
		ServiceDatabase,
		ServiceBuild,
		ServiceAgent,
		ServiceScience,
		ServiceReservation,
		ServiceCancellation,
		ServicePlacement,
		ServiceFailover,
		ServiceDeployment,
		ServiceMigration,
	}
}

// ValidServiceKind reports whether k is one of the 16 canonical service kinds.
func ValidServiceKind(k ReceiptServiceKind) bool {
	_, ok := validServiceKinds[k]
	return ok
}

// ReceiptOutcome is the closed terminal execution or coordination outcome.
type ReceiptOutcome string

const (
	OutcomeSucceeded  ReceiptOutcome = "succeeded"
	OutcomeFailed     ReceiptOutcome = "failed"
	OutcomeCanceled   ReceiptOutcome = "canceled"
	OutcomePreempted  ReceiptOutcome = "preempted"
	OutcomeExpired    ReceiptOutcome = "expired"
	OutcomeReplaced   ReceiptOutcome = "replaced"
	OutcomeUnreplaced ReceiptOutcome = "unreplaced"
	OutcomePlaced     ReceiptOutcome = "placed"
)

// ReceiptFinality tracks settlement finality of a canonical execution receipt.
type ReceiptFinality string

const (
	FinalityPending  ReceiptFinality = "pending"
	FinalityRecorded ReceiptFinality = "recorded"
	FinalityVerified ReceiptFinality = "verified"
	FinalitySettled  ReceiptFinality = "settled"
	FinalityDisputed ReceiptFinality = "disputed"
	FinalityReverted ReceiptFinality = "reverted"
)

var (
	// ErrInvalidReceipt indicates a malformed receipt envelope or invalid field.
	ErrInvalidReceipt = errors.New("billing: invalid receipt envelope")
	// ErrReceiptSignatureInvalid indicates a missing, malformed, or failing ML-DSA-65 signature.
	ErrReceiptSignatureInvalid = errors.New("billing: receipt ML-DSA-65 signature invalid")
	// ErrReceiptConflict indicates a receipt ID collided with a different canonical payload.
	ErrReceiptConflict = errors.New("billing: receipt id conflict with different payload")
	// ErrStaleReceiptFence indicates a receipt presented a fencing token older than
	// the highest committed fencing token observed for its lease key.
	ErrStaleReceiptFence = errors.New("billing: stale receipt fencing token")
	// ErrReceiptOrgMismatch indicates a receipt's org_id does not match the
	// authenticated/expected tenant organization (cross-tenant injection blocked).
	ErrReceiptOrgMismatch = errors.New("billing: receipt org_id does not match expected org")
)

// ReceiptConsumption captures measured resource consumption for an execution.
type ReceiptConsumption struct {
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

// ReceiptPricing carries exact decimal economic pricing and account attribution.
type ReceiptPricing struct {
	Currency         string `json:"currency,omitempty"`
	AmountDecimal    string `json:"amount_decimal,omitempty"`
	UnitPriceDecimal string `json:"unit_price_decimal,omitempty"`
	PayerAccount     string `json:"payer_account,omitempty"`
	PayeeAccount     string `json:"payee_account,omitempty"`
	Model            string `json:"model,omitempty"`
	Project          string `json:"project,omitempty"`
}

// PlacementEvidence binds mesh placement and failover transitions into the
// canonical receipt log so placement state can be deterministically replayed.
type PlacementEvidence struct {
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

// ReceiptVerification records hardware attestation, Quasar epoch, or placement
// verification metadata supporting the receipt.
type ReceiptVerification struct {
	Method          string             `json:"method,omitempty"`
	AttestationRoot string             `json:"attestation_root,omitempty"`
	QuasarEpoch     uint64             `json:"quasar_epoch,omitempty"`
	VerifierID      string             `json:"verifier_id,omitempty"`
	EvidenceDigest  string             `json:"evidence_digest,omitempty"`
	Placement       *PlacementEvidence `json:"placement,omitempty"`
}

// ReceiptEnvelopeV1 is the canonical signed execution receipt envelope v1.
type ReceiptEnvelopeV1 struct {
	ProtocolVersion    string              `json:"protocol_version"`
	ReceiptID          string              `json:"receipt_id"`
	ServiceKind        ReceiptServiceKind  `json:"service_kind"`
	NetworkID          string              `json:"network_id"`
	OrgID              string              `json:"org_id"`
	ProviderID         string              `json:"provider_id"`
	WorkerID           string              `json:"worker_id,omitempty"`
	DeviceID           string              `json:"device_id,omitempty"`
	JobID              string              `json:"job_id,omitempty"`
	AttemptID          string              `json:"attempt_id,omitempty"`
	LeaseID            string              `json:"lease_id,omitempty"`
	LeaseKey           string              `json:"lease_key,omitempty"`
	FencingToken       uint64              `json:"fencing_token,omitempty"`
	InputCommitment    string              `json:"input_commitment"`
	OutputCommitment   string              `json:"output_commitment"`
	WorkloadCommitment string              `json:"workload_commitment"`
	Consumption        ReceiptConsumption  `json:"consumption"`
	Outcome            ReceiptOutcome      `json:"outcome"`
	Pricing            ReceiptPricing      `json:"pricing"`
	Verification       ReceiptVerification `json:"verification"`
	SignerKeyID        string              `json:"signer_key_id,omitempty"`
	SignerPublicKey    []byte              `json:"signer_public_key,omitempty"`
	SignatureAlg       string              `json:"signature_alg,omitempty"`
	Signature          []byte              `json:"signature,omitempty"`
	SettlementRef      string              `json:"settlement_ref,omitempty"`
	Finality           ReceiptFinality     `json:"finality,omitempty"`
	IssuedAt           time.Time           `json:"issued_at"`
}

// SHA3Commitment returns the canonical 64-char lowercase hex SHA3-256 digest of data.
func SHA3Commitment(data []byte) string {
	sum := sha3.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isHexSHA3(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// canonicalUnsignedReceipt captures every field covered by the deterministic
// ReceiptID and ML-DSA-65 signature (excluding ReceiptID, Signature, and
// SettlementRef which are assigned during signing/settlement). Wire-identical to
// apps/compute.canonicalUnsignedComputeReceipt (hanzo.receipt/v1).
type canonicalUnsignedReceipt struct {
	ProtocolVersion    string              `json:"protocol_version"`
	ServiceKind        ReceiptServiceKind  `json:"service_kind"`
	NetworkID          string              `json:"network_id"`
	OrgID              string              `json:"org_id"`
	ProviderID         string              `json:"provider_id"`
	WorkerID           string              `json:"worker_id,omitempty"`
	DeviceID           string              `json:"device_id,omitempty"`
	JobID              string              `json:"job_id,omitempty"`
	AttemptID          string              `json:"attempt_id,omitempty"`
	LeaseID            string              `json:"lease_id,omitempty"`
	LeaseKey           string              `json:"lease_key,omitempty"`
	FencingToken       uint64              `json:"fencing_token,omitempty"`
	InputCommitment    string              `json:"input_commitment"`
	OutputCommitment   string              `json:"output_commitment"`
	WorkloadCommitment string              `json:"workload_commitment"`
	Consumption        ReceiptConsumption  `json:"consumption"`
	Outcome            ReceiptOutcome      `json:"outcome"`
	Pricing            ReceiptPricing      `json:"pricing"`
	Verification       ReceiptVerification `json:"verification"`
	SignerKeyID        string              `json:"signer_key_id,omitempty"`
	SignerPublicKey    []byte              `json:"signer_public_key,omitempty"`
	SignatureAlg       string              `json:"signature_alg,omitempty"`
	Finality           ReceiptFinality     `json:"finality,omitempty"`
	IssuedAt           string              `json:"issued_at"`
}

func (r ReceiptEnvelopeV1) canonicalBodyBytes() ([]byte, error) {
	ver := r.ProtocolVersion
	if ver == "" {
		ver = ReceiptProtocolVersionV1
	}
	issued := ""
	if !r.IssuedAt.IsZero() {
		issued = r.IssuedAt.UTC().Format(time.RFC3339Nano)
	}
	u := canonicalUnsignedReceipt{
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
func (r ReceiptEnvelopeV1) ComputeReceiptID() (string, error) {
	body, err := r.canonicalBodyBytes()
	if err != nil {
		return "", err
	}
	h := sha3.New256()
	_, _ = h.Write([]byte(receiptIDDomain))
	_, _ = h.Write(body)
	return "rcpt-" + hex.EncodeToString(h.Sum(nil))[:32], nil
}

// CanonicalSignBytes returns the exact domain-separated bytes signed by ML-DSA-65.
func (r ReceiptEnvelopeV1) CanonicalSignBytes() ([]byte, error) {
	body, err := r.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(receiptSignDomain)+len(body))
	out = append(out, receiptSignDomain...)
	out = append(out, body...)
	return out, nil
}

// Validate checks structural, taxonomy, SHA3-256 commitment, and decimal pricing
// invariants on the receipt envelope.
func (r ReceiptEnvelopeV1) Validate() error {
	if r.ProtocolVersion != ReceiptProtocolVersionV1 {
		return fmt.Errorf("%w: unsupported protocol_version %q (want %q)", ErrInvalidReceipt, r.ProtocolVersion, ReceiptProtocolVersionV1)
	}
	if !ValidServiceKind(r.ServiceKind) {
		return fmt.Errorf("%w: unsupported service_kind %q", ErrInvalidReceipt, r.ServiceKind)
	}
	if strings.TrimSpace(r.OrgID) == "" {
		return fmt.Errorf("%w: org_id is required", ErrInvalidReceipt)
	}
	if strings.TrimSpace(r.ProviderID) == "" {
		return fmt.Errorf("%w: provider_id is required", ErrInvalidReceipt)
	}
	if !isHexSHA3(strings.ToLower(strings.TrimSpace(r.InputCommitment))) {
		return fmt.Errorf("%w: input_commitment must be 64-hex SHA3-256", ErrInvalidReceipt)
	}
	if !isHexSHA3(strings.ToLower(strings.TrimSpace(r.OutputCommitment))) {
		return fmt.Errorf("%w: output_commitment must be 64-hex SHA3-256", ErrInvalidReceipt)
	}
	if !isHexSHA3(strings.ToLower(strings.TrimSpace(r.WorkloadCommitment))) {
		return fmt.Errorf("%w: workload_commitment must be 64-hex SHA3-256", ErrInvalidReceipt)
	}
	if r.Pricing.AmountDecimal != "" {
		amt, err := credit.ParseUSD(r.Pricing.AmountDecimal)
		if err != nil {
			return fmt.Errorf("%w: pricing.amount_decimal: %v", ErrInvalidReceipt, err)
		}
		if amt.Sign() < 0 {
			return fmt.Errorf("%w: pricing.amount_decimal must be non-negative", ErrInvalidReceipt)
		}
	}
	switch r.Finality {
	case "", FinalityPending, FinalityRecorded, FinalityVerified, FinalitySettled, FinalityDisputed, FinalityReverted:
	default:
		return fmt.Errorf("%w: unsupported finality %q", ErrInvalidReceipt, r.Finality)
	}
	expectedID, err := r.ComputeReceiptID()
	if err != nil {
		return fmt.Errorf("%w: compute receipt id: %v", ErrInvalidReceipt, err)
	}
	if strings.TrimSpace(r.ReceiptID) == "" {
		return fmt.Errorf("%w: receipt_id is required", ErrInvalidReceipt)
	}
	if r.ReceiptID != expectedID {
		return fmt.Errorf("%w: receipt_id %q does not match canonical digest %q", ErrInvalidReceipt, r.ReceiptID, expectedID)
	}
	return nil
}

// GenerateReceiptSignerKey mints a fresh FIPS 204 ML-DSA-65 private key for
// signing ReceiptEnvelopeV1 envelopes.
func GenerateReceiptSignerKey() (*mldsa.PrivateKey, error) {
	return mldsa.GenerateKey(mldsa.MLDSA65())
}

// LoadTrustedReceiptPublicKeyFromEnv loads the trusted FIPS 204 ML-DSA-65 public
// key used to verify signed execution receipts during billing settlement.
//
// Resolution order:
//  1. HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY: hex-encoded raw ML-DSA-65 public key;
//  2. HANZO_COMPUTE_RECEIPT_KEY_SEED: 64-hex (32-byte) ML-DSA-65 seed (matching
//     apps/compute receipt signer derivation).
//
// Returns (nil, nil) when neither env var is configured (callers fail closed when
// verifying signed receipts). Returns an error if an env var is set but malformed.
func LoadTrustedReceiptPublicKeyFromEnv() (*mldsa.PublicKey, error) {
	if rawHex := strings.TrimSpace(os.Getenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY")); rawHex != "" {
		pubBytes, err := hex.DecodeString(strings.TrimPrefix(rawHex, "0x"))
		if err != nil {
			return nil, fmt.Errorf("billing: HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY invalid hex: %w", err)
		}
		pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pubBytes)
		if err != nil {
			return nil, fmt.Errorf("billing: HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY invalid ML-DSA-65 key: %w", err)
		}
		return pub, nil
	}
	if seedHex := strings.TrimSpace(os.Getenv("HANZO_COMPUTE_RECEIPT_KEY_SEED")); seedHex != "" {
		seed, err := hex.DecodeString(strings.TrimPrefix(seedHex, "0x"))
		if err != nil || len(seed) != 32 {
			return nil, errors.New("billing: HANZO_COMPUTE_RECEIPT_KEY_SEED must be 64 hex chars (32 bytes)")
		}
		sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
		if err != nil {
			return nil, fmt.Errorf("billing: derive ML-DSA-65 receipt key: %w", err)
		}
		return sk.PublicKey(), nil
	}
	return nil, nil
}

// SignMLDSA65 normalizes protocol metadata, binds the signer's ML-DSA-65 public
// key, computes the deterministic ReceiptID, and attaches a FIPS 204 ML-DSA-65
// signature over CanonicalSignBytes.
func (r *ReceiptEnvelopeV1) SignMLDSA65(sk *mldsa.PrivateKey, keyID string) error {
	if sk == nil || sk.PublicKey().Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: private key must be ML-DSA-65", ErrReceiptSignatureInvalid)
	}
	if r.ProtocolVersion == "" {
		r.ProtocolVersion = ReceiptProtocolVersionV1
	}
	if r.IssuedAt.IsZero() {
		r.IssuedAt = time.Now().UTC()
	} else {
		r.IssuedAt = r.IssuedAt.UTC()
	}
	if r.Finality == "" {
		r.Finality = FinalityPending
	}
	r.SignatureAlg = ReceiptSignatureAlgMLDSA65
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
		return fmt.Errorf("%w: %v", ErrReceiptSignatureInvalid, err)
	}
	r.Signature = sig
	return nil
}

// VerifyMLDSA65 validates the receipt envelope and cryptographically verifies its
// FIPS 204 ML-DSA-65 signature completely offline against an explicitly trusted
// expectedPub key. Passing nil fails closed.
func (r ReceiptEnvelopeV1) VerifyMLDSA65(expectedPub *mldsa.PublicKey) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.SignatureAlg != ReceiptSignatureAlgMLDSA65 {
		return fmt.Errorf("%w: unsupported signature_alg %q", ErrReceiptSignatureInvalid, r.SignatureAlg)
	}
	if len(r.Signature) != mldsa.MLDSA65SignatureSize {
		return fmt.Errorf("%w: invalid ML-DSA-65 signature length %d (want %d)", ErrReceiptSignatureInvalid, len(r.Signature), mldsa.MLDSA65SignatureSize)
	}
	if expectedPub == nil {
		return fmt.Errorf("%w: trusted expected public key is required (fail-closed)", ErrReceiptSignatureInvalid)
	}
	if expectedPub.Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: expected public key must be ML-DSA-65", ErrReceiptSignatureInvalid)
	}
	if len(r.SignerPublicKey) == 0 || !bytes.Equal(r.SignerPublicKey, expectedPub.Bytes()) {
		return fmt.Errorf("%w: signer_public_key does not match trusted key", ErrReceiptSignatureInvalid)
	}

	msg, err := r.CanonicalSignBytes()
	if err != nil {
		return err
	}
	if err := mldsa.Verify(expectedPub, msg, r.Signature, nil); err != nil {
		return fmt.Errorf("%w: %v", ErrReceiptSignatureInvalid, err)
	}
	return nil
}

// VerifySelfSignedForTest verifies a receipt against its own embedded
// SignerPublicKey. For unit tests ONLY — production settlement MUST call
// VerifyMLDSA65 with an externally anchored trusted public key.
func (r ReceiptEnvelopeV1) VerifySelfSignedForTest() error {
	if len(r.SignerPublicKey) == 0 {
		return fmt.Errorf("%w: missing signer_public_key", ErrReceiptSignatureInvalid)
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), r.SignerPublicKey)
	if err != nil {
		return fmt.Errorf("%w: invalid signer_public_key: %v", ErrReceiptSignatureInvalid, err)
	}
	return r.VerifyMLDSA65(pk)
}

// ReceiptLedgerWriter executes the single authoritative economic ledger entry
// (debit/credit) for a newly admitted, deduplicated ReceiptEnvelopeV1.
type ReceiptLedgerWriter interface {
	ApplyReceipt(ctx context.Context, env ReceiptEnvelopeV1) (settlementRef string, err error)
}

// ReceiptLedgerWriterFunc adapts a plain function to ReceiptLedgerWriter.
type ReceiptLedgerWriterFunc func(ctx context.Context, env ReceiptEnvelopeV1) (string, error)

func (f ReceiptLedgerWriterFunc) ApplyReceipt(ctx context.Context, env ReceiptEnvelopeV1) (string, error) {
	return f(ctx, env)
}

// ReceiptIngestOptions controls signature, tenant org, and fencing checks during
// receipt ingestion.
type ReceiptIngestOptions struct {
	RequireSignature bool
	TrustedPublicKey *mldsa.PublicKey
	EnforceFencing   bool
	// ExpectedOrg, when non-empty, requires env.OrgID to match ExpectedOrg exactly
	// (fail-closed with ErrReceiptOrgMismatch to prevent cross-tenant injection).
	ExpectedOrg string
}

// ReceiptIngestResult reports the outcome of idempotent receipt ingestion.
type ReceiptIngestResult struct {
	ReceiptID     string            `json:"receipt_id"`
	Duplicate     bool              `json:"duplicate"`
	SettlementRef string            `json:"settlement_ref,omitempty"`
	Finality      ReceiptFinality   `json:"finality"`
	Envelope      ReceiptEnvelopeV1 `json:"envelope"`
}

type storedReceipt struct {
	bodyDigest         string
	settlementFinality ReceiptFinality
	env                ReceiptEnvelopeV1
}

// ReceiptLog is a concurrency-safe, idempotent authoritative receipt log.
// Duplicate receipt submissions with the same deterministic ReceiptID produce
// strictly ONE economic ledger write and return the original settlement ref.
type ReceiptLog struct {
	mu       sync.Mutex
	writer   ReceiptLedgerWriter
	byID     map[string]storedReceipt
	ordered  []ReceiptEnvelopeV1
	maxFence map[string]uint64
}

// NewReceiptLog creates an empty ReceiptLog wired to writer (which may be nil for
// non-economic / placement-only receipt logs).
func NewReceiptLog(writer ReceiptLedgerWriter) *ReceiptLog {
	return &ReceiptLog{
		writer:   writer,
		byID:     make(map[string]storedReceipt),
		maxFence: make(map[string]uint64),
	}
}

// Ingest validates, optionally verifies ML-DSA-65 signature and fencing token
// monotonicity, deduplicates by deterministic ReceiptID, and applies the economic
// ledger writer strictly once per unique receipt.
func (l *ReceiptLog) Ingest(ctx context.Context, env ReceiptEnvelopeV1, opts ReceiptIngestOptions) (ReceiptIngestResult, error) {
	return l.IngestWithWriter(ctx, env, opts, l.writer)
}

// SettleVerifiedReceipt enforces fail-closed ML-DSA-65 verification against
// expectedPub, non-empty canonical ReceiptID, strict tenant org isolation
// (expectedOrg), monotonic fencing (when LeaseKey is present), and exact-once
// atomic ReceiptID deduplication.
func (l *ReceiptLog) SettleVerifiedReceipt(
	ctx context.Context,
	expectedOrg string,
	env ReceiptEnvelopeV1,
	expectedPub *mldsa.PublicKey,
	writer ReceiptLedgerWriter,
) (ReceiptIngestResult, error) {
	if strings.TrimSpace(expectedOrg) == "" {
		return ReceiptIngestResult{}, fmt.Errorf("%w: expected org is required", ErrReceiptOrgMismatch)
	}
	if writer == nil {
		writer = l.writer
	}
	return l.IngestWithWriter(ctx, env, ReceiptIngestOptions{
		RequireSignature: true,
		TrustedPublicKey: expectedPub,
		EnforceFencing:   strings.TrimSpace(env.LeaseKey) != "",
		ExpectedOrg:      expectedOrg,
	}, writer)
}

// IngestWithWriter behaves like Ingest but uses an explicit per-call writer
// (for example, binding the authenticated request's payer wallet on POST /v1/billing/usage).
func (l *ReceiptLog) IngestWithWriter(ctx context.Context, env ReceiptEnvelopeV1, opts ReceiptIngestOptions, writer ReceiptLedgerWriter) (ReceiptIngestResult, error) {
	if strings.TrimSpace(env.ReceiptID) == "" {
		return ReceiptIngestResult{}, fmt.Errorf("%w: receipt_id is required", ErrInvalidReceipt)
	}
	if wantOrg := strings.TrimSpace(opts.ExpectedOrg); wantOrg != "" {
		gotOrg := strings.TrimSpace(env.OrgID)
		if gotOrg == "" || gotOrg != wantOrg {
			return ReceiptIngestResult{}, fmt.Errorf("%w: receipt org %q != expected org %q", ErrReceiptOrgMismatch, gotOrg, wantOrg)
		}
	}
	if !env.IssuedAt.IsZero() {
		env.IssuedAt = env.IssuedAt.UTC()
	}

	if opts.RequireSignature || len(env.Signature) > 0 {
		if err := env.VerifyMLDSA65(opts.TrustedPublicKey); err != nil {
			return ReceiptIngestResult{}, err
		}
	} else if err := env.Validate(); err != nil {
		return ReceiptIngestResult{}, err
	}

	body, err := env.canonicalBodyBytes()
	if err != nil {
		return ReceiptIngestResult{}, err
	}
	bodyDigest := SHA3Commitment(body)
	normOrg := strings.TrimSpace(env.OrgID)

	l.mu.Lock()
	defer l.mu.Unlock()

	if prev, exists := l.byID[env.ReceiptID]; exists {
		if strings.TrimSpace(prev.env.OrgID) != normOrg {
			return ReceiptIngestResult{}, fmt.Errorf("%w: receipt %s belongs to org %q, not %q", ErrReceiptOrgMismatch, env.ReceiptID, prev.env.OrgID, normOrg)
		}
		if prev.bodyDigest != bodyDigest {
			return ReceiptIngestResult{}, fmt.Errorf("%w: receipt %s", ErrReceiptConflict, env.ReceiptID)
		}
		return ReceiptIngestResult{
			ReceiptID:     prev.env.ReceiptID,
			Duplicate:     true,
			SettlementRef: prev.env.SettlementRef,
			Finality:      prev.settlementFinality,
			Envelope:      cloneReceipt(prev.env),
		}, nil
	}

	fenceKey := ""
	if lk := strings.TrimSpace(env.LeaseKey); lk != "" {
		fenceKey = normOrg + "\x00" + lk
	}
	if opts.EnforceFencing && fenceKey != "" {
		if env.FencingToken == 0 {
			return ReceiptIngestResult{}, fmt.Errorf("%w: zero fencing token for %s", ErrStaleReceiptFence, env.LeaseKey)
		}
		if hi := l.maxFence[fenceKey]; env.FencingToken < hi {
			return ReceiptIngestResult{}, fmt.Errorf("%w: lease %s presented=%d < high_water=%d", ErrStaleReceiptFence, env.LeaseKey, env.FencingToken, hi)
		}
	}

	settlementRef := env.SettlementRef
	if writer != nil {
		ref, err := writer.ApplyReceipt(ctx, env)
		if err != nil {
			return ReceiptIngestResult{}, err
		}
		if ref != "" {
			settlementRef = ref
		}
	}
	env.SettlementRef = settlementRef
	settlementFinality := env.Finality
	if settlementFinality == "" || settlementFinality == FinalityPending {
		if settlementRef != "" {
			settlementFinality = FinalitySettled
		} else {
			settlementFinality = FinalityRecorded
		}
	}

	if fenceKey != "" && env.FencingToken > l.maxFence[fenceKey] {
		l.maxFence[fenceKey] = env.FencingToken
	}

	// Preserve signed env.Finality verbatim so stored receipts remain
	// cryptographically verifiable offline and deterministically replayable.
	stored := cloneReceipt(env)
	l.byID[env.ReceiptID] = storedReceipt{
		bodyDigest:         bodyDigest,
		settlementFinality: settlementFinality,
		env:                stored,
	}
	l.ordered = append(l.ordered, stored)

	return ReceiptIngestResult{
		ReceiptID:     stored.ReceiptID,
		Duplicate:     false,
		SettlementRef: stored.SettlementRef,
		Finality:      settlementFinality,
		Envelope:      cloneReceipt(stored),
	}, nil
}

// Receipts returns an ordered snapshot of all committed unique receipts.
func (l *ReceiptLog) Receipts() []ReceiptEnvelopeV1 {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ReceiptEnvelopeV1, len(l.ordered))
	for i, r := range l.ordered {
		out[i] = cloneReceipt(r)
	}
	return out
}

// HighWaterFence returns the highest committed fencing token observed for (org, leaseKey).
func (l *ReceiptLog) HighWaterFence(org, leaseKey string) uint64 {
	key := strings.TrimSpace(org) + "\x00" + strings.TrimSpace(leaseKey)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.maxFence[key]
}

func cloneReceipt(r ReceiptEnvelopeV1) ReceiptEnvelopeV1 {
	if r.SignerPublicKey != nil {
		r.SignerPublicKey = bytes.Clone(r.SignerPublicKey)
	}
	if r.Signature != nil {
		r.Signature = bytes.Clone(r.Signature)
	}
	if r.Consumption.Metrics != nil {
		r.Consumption.Metrics = maps.Clone(r.Consumption.Metrics)
	}
	if r.Verification.Placement != nil {
		cp := *r.Verification.Placement
		r.Verification.Placement = &cp
	}
	return r
}

// ReplayAccountLedger is the exact replayed billing balance for one account.
type ReplayAccountLedger struct {
	OrgID         string                              `json:"org_id"`
	Account       string                              `json:"account"`
	TotalDebited  credit.Amount                       `json:"-"`
	TotalCredited credit.Amount                       `json:"-"`
	DebitedUSD    string                              `json:"debited_usd"`
	CreditedUSD   string                              `json:"credited_usd"`
	ReceiptCount  int                                 `json:"receipt_count"`
	ByService     map[ReceiptServiceKind]credit.Amount `json:"-"`
	ByServiceUSD  map[ReceiptServiceKind]string       `json:"by_service_usd"`
}

// ReplayedPlacement is the deterministically replayed replica state for one app.
type ReplayedPlacement struct {
	OrgID          string                       `json:"org_id"`
	App            string                       `json:"app"`
	Revision       int64                        `json:"revision"`
	ManifestDigest string                       `json:"manifest_digest,omitempty"`
	ActiveNodes    map[string]PlacementEvidence `json:"active_nodes"`
	Evictions      int                          `json:"evictions"`
	LastSeq        int64                        `json:"last_seq"`
}

// ReplayState is the full deterministic billing + placement state rebuilt solely
// from an authoritative sequence of ReceiptEnvelopeV1 records.
type ReplayState struct {
	TotalReceipts     int                             `json:"total_receipts"`
	UniqueReceipts    int                             `json:"unique_receipts"`
	DuplicatesSkipped int                             `json:"duplicates_skipped"`
	Accounts          map[string]*ReplayAccountLedger `json:"accounts"`
	Placements        map[string]*ReplayedPlacement   `json:"placements"`
	HighWaterFence    map[string]uint64               `json:"high_water_fence"`
	StateHash         string                          `json:"state_hash"`
}

// ReplayVerifiedReceipts verifies every receipt's FIPS 204 ML-DSA-65 signature
// against expectedPub (failing closed if expectedPub == nil) before replaying
// the exact deterministic billing and placement state.
func ReplayVerifiedReceipts(receipts []ReceiptEnvelopeV1, expectedPub *mldsa.PublicKey) (*ReplayState, error) {
	if expectedPub == nil {
		return nil, fmt.Errorf("%w: trusted expected public key is required (fail-closed)", ErrReceiptSignatureInvalid)
	}
	for i, r := range receipts {
		if err := r.VerifyMLDSA65(expectedPub); err != nil {
			return nil, fmt.Errorf("replay[%d] %s: %w", i, r.ReceiptID, err)
		}
	}
	return ReplayReceipts(receipts)
}

// ReplayVerifiedReceiptsWithKeys verifies every receipt's FIPS 204 ML-DSA-65
// signature offline against an explicit trusted keyring keyed by SignerKeyID
// before deterministically reconstructing billing and placement state.
// Fails closed when trustedKeys is empty, when a receipt's SignerKeyID is not
// trusted (or maps to nil), when expectedOrg is non-empty and differs from
// receipt.OrgID, or when any signature, Finality, or ReceiptID check fails.
func ReplayVerifiedReceiptsWithKeys(
	receipts []ReceiptEnvelopeV1,
	trustedKeys map[string]*mldsa.PublicKey,
	expectedOrg string,
) (*ReplayState, error) {
	if len(trustedKeys) == 0 {
		return nil, fmt.Errorf("%w: trusted keyring is required (fail-closed)", ErrReceiptSignatureInvalid)
	}
	wantOrg := strings.TrimSpace(expectedOrg)
	for i, r := range receipts {
		if wantOrg != "" && strings.TrimSpace(r.OrgID) != wantOrg {
			return nil, fmt.Errorf("replay[%d] %s: %w: got org %q, want %q", i, r.ReceiptID, ErrReceiptOrgMismatch, r.OrgID, wantOrg)
		}
		kid := strings.TrimSpace(r.SignerKeyID)
		pub := trustedKeys[kid]
		if pub == nil {
			return nil, fmt.Errorf("replay[%d] %s: %w: untrusted signer_key_id %q", i, r.ReceiptID, ErrReceiptSignatureInvalid, kid)
		}
		if err := r.VerifyMLDSA65(pub); err != nil {
			return nil, fmt.Errorf("replay[%d] %s: %w", i, r.ReceiptID, err)
		}
	}
	return ReplayReceipts(receipts)
}

func receiptPlacementSeq(r ReceiptEnvelopeV1) int64 {
	if r.Verification.Placement != nil {
		return r.Verification.Placement.Seq
	}
	return 0
}

func compareReceiptsCanonical(a, b ReceiptEnvelopeV1) int {
	if a.FencingToken != b.FencingToken {
		if a.FencingToken < b.FencingToken {
			return -1
		}
		return 1
	}
	if sa, sb := receiptPlacementSeq(a), receiptPlacementSeq(b); sa != sb {
		if sa < sb {
			return -1
		}
		return 1
	}
	if cmpTime := a.IssuedAt.UTC().Compare(b.IssuedAt.UTC()); cmpTime != 0 {
		return cmpTime
	}
	return strings.Compare(a.ReceiptID, b.ReceiptID)
}

// ReplayReceipts deterministically rebuilds query, billing, and placement state
// solely from the authoritative receipt log. Duplicate ReceiptIDs are skipped
// idempotently and unique receipts are canonically ordered before applying state
// transitions, so out-of-order delivery and retries yield the exact identical
// state and StateHash.
func ReplayReceipts(receipts []ReceiptEnvelopeV1) (*ReplayState, error) {
	st := &ReplayState{
		TotalReceipts:  len(receipts),
		Accounts:       make(map[string]*ReplayAccountLedger),
		Placements:     make(map[string]*ReplayedPlacement),
		HighWaterFence: make(map[string]uint64),
	}
	seen := make(map[string]string, len(receipts))
	unique := make([]ReceiptEnvelopeV1, 0, len(receipts))

	getAcct := func(org, acct string) *ReplayAccountLedger {
		key := org + ":" + acct
		row, ok := st.Accounts[key]
		if !ok {
			row = &ReplayAccountLedger{
				OrgID:        org,
				Account:      acct,
				ByService:    make(map[ReceiptServiceKind]credit.Amount),
				ByServiceUSD: make(map[ReceiptServiceKind]string),
			}
			st.Accounts[key] = row
		}
		return row
	}

	// Pass 1: validate, detect ReceiptID conflicts, and deduplicate idempotently.
	for _, r := range receipts {
		if r.ProtocolVersion == "" {
			r.ProtocolVersion = ReceiptProtocolVersionV1
		}
		id, err := r.ComputeReceiptID()
		if err != nil {
			return nil, fmt.Errorf("replay: compute id: %w", err)
		}
		if r.ReceiptID != "" && r.ReceiptID != id {
			return nil, fmt.Errorf("%w: replay receipt_id mismatch %q vs %q", ErrInvalidReceipt, r.ReceiptID, id)
		}
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("replay %s: %w", id, err)
		}
		body, err := r.canonicalBodyBytes()
		if err != nil {
			return nil, err
		}
		bodyDigest := SHA3Commitment(body)
		if prevDigest, dup := seen[id]; dup {
			if prevDigest != bodyDigest {
				return nil, fmt.Errorf("%w: replay conflict on %s", ErrReceiptConflict, id)
			}
			st.DuplicatesSkipped++
			continue
		}
		seen[id] = bodyDigest
		st.UniqueReceipts++
		unique = append(unique, cloneReceipt(r))
	}

	// Canonically order unique receipts so out-of-order delivery across restarts
	// or partitioned log shards reconstructs the exact same causal state.
	slices.SortFunc(unique, compareReceiptsCanonical)

	// Pass 2: apply economic ledger, high-water fencing, and placement transitions.
	for _, r := range unique {
		if strings.TrimSpace(r.LeaseKey) != "" && r.FencingToken > st.HighWaterFence[r.LeaseKey] {
			st.HighWaterFence[r.LeaseKey] = r.FencingToken
		}

		// 1. Rebuild exact economic ledger state (debited payer, credited payee).
		if r.Pricing.AmountDecimal != "" {
			amt, err := credit.ParseUSD(r.Pricing.AmountDecimal)
			if err != nil {
				return nil, fmt.Errorf("replay %s amount: %w", r.ReceiptID, err)
			}
			if amt.Sign() > 0 {
				payer := strings.TrimSpace(r.Pricing.PayerAccount)
				if payer == "" {
					payer = r.OrgID
				}
				pa := getAcct(r.OrgID, payer)
				pa.TotalDebited = pa.TotalDebited.Add(amt)
				pa.ByService[r.ServiceKind] = pa.ByService[r.ServiceKind].Add(amt)
				pa.ReceiptCount++

				if payee := strings.TrimSpace(r.Pricing.PayeeAccount); payee != "" {
					pe := getAcct(r.OrgID, payee)
					pe.TotalCredited = pe.TotalCredited.Add(amt)
					pe.ReceiptCount++
				}
			}
		}

		// 2. Rebuild exact placement / failover state.
		if pl := r.Verification.Placement; pl != nil && strings.TrimSpace(pl.App) != "" {
			appKey := r.OrgID + "/" + pl.App
			rp, ok := st.Placements[appKey]
			if !ok {
				rp = &ReplayedPlacement{
					OrgID:       r.OrgID,
					App:         pl.App,
					ActiveNodes: make(map[string]PlacementEvidence),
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
			switch r.ServiceKind {
			case ServicePlacement, ServiceDeployment:
				node := strings.TrimSpace(pl.NodeID)
				if node == "" {
					node = strings.TrimSpace(pl.ReplacementNode)
				}
				if node != "" {
					ev := *pl
					ev.NodeID = node
					rp.ActiveNodes[node] = ev
				}
			case ServiceFailover, ServiceMigration:
				if evicted := strings.TrimSpace(pl.EvictedNode); evicted != "" {
					delete(rp.ActiveNodes, evicted)
					rp.Evictions++
				}
				if repl := strings.TrimSpace(pl.ReplacementNode); repl != "" {
					ev := *pl
					ev.NodeID = repl
					rp.ActiveNodes[repl] = ev
				}
			case ServiceCancellation:
				if node := strings.TrimSpace(pl.NodeID); node != "" {
					delete(rp.ActiveNodes, node)
				}
			}
		}
	}

	// Render exact decimal strings on every account before hashing.
	for _, a := range st.Accounts {
		a.DebitedUSD = a.TotalDebited.String()
		a.CreditedUSD = a.TotalCredited.String()
		for svc, amt := range a.ByService {
			a.ByServiceUSD[svc] = amt.String()
		}
	}

	st.StateHash = computeReplayStateHash(st)
	return st, nil
}

func computeReplayStateHash(st *ReplayState) string {
	// Serialize sorted canonical view so StateHash is 100% deterministic.
	acctKeys := slices.Sorted(maps.Keys(st.Accounts))
	placeKeys := slices.Sorted(maps.Keys(st.Placements))
	fenceKeys := slices.Sorted(maps.Keys(st.HighWaterFence))

	h := sha3.New256()
	_, _ = h.Write([]byte("hanzo.receipt.replay.v1\x00"))
	for _, k := range acctKeys {
		a := st.Accounts[k]
		b, _ := json.Marshal(a)
		_, _ = h.Write([]byte("A:"))
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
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
