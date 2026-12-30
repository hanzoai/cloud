// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// receipts.go implements idempotent, deterministically serializable, FIPS 204
// ML-DSA-65 cryptographically signed execution receipts for apps/compute
// (reservation grants/renewals/releases, GPU job claims, execution completions,
// and cancellations).
//
// Wire format is byte-compatible with the platform canonical Signed Execution
// Receipt Envelope v1 (`hanzo.receipt/v1`):
//   - SHA3-256 input, output, and workload commitments;
//   - domain-separated deterministic ReceiptID (`hanzo.receipt.id.v1\x00`);
//   - domain-separated ML-DSA-65 signature (`hanzo.receipt.v1\x00`);
//   - independently verifiable with VerifyMLDSA65 without SQL or Quasar access;
//   - deterministic ReplayComputeReceipts rebuilds reservation, job, and
//     high-water fencing state directly from the signed receipt log.
package compute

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
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
)

const (
	// ComputeReceiptProtocolVersionV1 is the canonical wire version for signed
	// compute execution receipts (identical to hanzo.receipt/v1).
	ComputeReceiptProtocolVersionV1 = "hanzo.receipt/v1"
	// ComputeReceiptSignatureAlgMLDSA65 is the FIPS 204 ML-DSA-65 signature algorithm.
	ComputeReceiptSignatureAlgMLDSA65 = "ML-DSA-65"

	computeReceiptSignDomain = "hanzo.receipt.v1\x00"
	computeReceiptIDDomain   = "hanzo.receipt.id.v1\x00"

	computeReceiptNetworkID  = "hanzo-compute"
	computeReceiptProviderID = "hanzo-cloud-compute"
)

// ComputeReceiptServiceKind names the canonical service class for compute receipts.
type ComputeReceiptServiceKind string

const (
	ReceiptKindCompute      ComputeReceiptServiceKind = "compute"
	ReceiptKindReservation  ComputeReceiptServiceKind = "reservation"
	ReceiptKindCancellation ComputeReceiptServiceKind = "cancellation"
)

// ComputeReceiptOutcome names the closed outcome of a compute lease or execution receipt.
type ComputeReceiptOutcome string

const (
	ReceiptOutcomePlaced    ComputeReceiptOutcome = "placed"
	ReceiptOutcomeSucceeded ComputeReceiptOutcome = "succeeded"
	ReceiptOutcomeFailed    ComputeReceiptOutcome = "failed"
	ReceiptOutcomeCanceled  ComputeReceiptOutcome = "canceled"
	ReceiptOutcomeExpired   ComputeReceiptOutcome = "expired"
)

// ComputeReceiptFinality names the settlement finality state of a signed receipt.
type ComputeReceiptFinality string

const (
	ReceiptFinalityPending  ComputeReceiptFinality = "pending"
	ReceiptFinalityRecorded ComputeReceiptFinality = "recorded"
	ReceiptFinalityVerified ComputeReceiptFinality = "verified"
)

var (
	// ErrInvalidComputeReceipt indicates a malformed receipt envelope or invalid commitment.
	ErrInvalidComputeReceipt = errors.New("compute: invalid execution receipt")
	// ErrComputeReceiptSignatureInvalid indicates a missing, malformed, or failing ML-DSA-65 signature.
	ErrComputeReceiptSignatureInvalid = errors.New("compute: receipt ML-DSA-65 signature invalid")
	// ErrComputeReceiptConflict indicates a receipt ID collided with a different canonical payload.
	ErrComputeReceiptConflict = errors.New("compute: receipt id conflict with different payload")
)

// ComputeReceiptConsumption captures measured compute resource consumption for an execution receipt.
type ComputeReceiptConsumption struct {
	// DurationMS is the measured wall-clock execution or lease duration in milliseconds.
	DurationMS int64 `json:"duration_ms,omitempty"`
	// GPUSeconds is the measured accelerator runtime in GPU-seconds.
	GPUSeconds float64 `json:"gpu_seconds,omitempty"`
	// Units is the resource unit quantity accounted by this receipt (e.g. target device count).
	Units float64 `json:"units,omitempty"`
	// UnitName labels Units (e.g. "device", "job_attempt").
	UnitName string `json:"unit_name,omitempty"`
	// Metrics carries optional structured scalar telemetry bound into the receipt digest.
	Metrics map[string]float64 `json:"metrics,omitempty"`
}

// ComputeReceiptPricing carries optional account attribution for downstream settlement.
type ComputeReceiptPricing struct {
	// Currency is the ISO/unit currency code when priced (omitted for unpriced coordination receipts).
	Currency string `json:"currency,omitempty"`
	// AmountDecimal is the exact non-negative decimal USD amount when priced.
	AmountDecimal string `json:"amount_decimal,omitempty"`
	// PayerAccount identifies the org or holder account billed for the execution.
	PayerAccount string `json:"payer_account,omitempty"`
	// PayeeAccount identifies the provider or worker account credited for the execution.
	PayeeAccount string `json:"payee_account,omitempty"`
}

// ComputeReceiptVerification records the Quasar consensus epoch and verification
// method attesting to this execution receipt.
type ComputeReceiptVerification struct {
	// Method names the consensus and cryptographic verification mechanism (e.g. "quasar-fenced-mldsa65").
	Method string `json:"method,omitempty"`
	// QuasarEpoch is the authoritative monotonic Quasar lease epoch verified at emission.
	QuasarEpoch uint64 `json:"quasar_epoch,omitempty"`
	// VerifierID identifies the compute authority node that certified the Quasar transition.
	VerifierID string `json:"verifier_id,omitempty"`
	// EvidenceDigest is the 64-hex SHA3-256 commitment over the underlying transition metadata.
	EvidenceDigest string `json:"evidence_digest,omitempty"`
}

// ComputeReceiptEnvelope is an idempotent, deterministically serializable,
// FIPS 204 ML-DSA-65 signed execution receipt wire-compatible with hanzo.receipt/v1.
// Any verifier holding SignerPublicKey can validate it offline with zero SQL access.
type ComputeReceiptEnvelope struct {
	// ProtocolVersion is the canonical receipt schema version ("hanzo.receipt/v1").
	ProtocolVersion string `json:"protocol_version"`
	// ReceiptID is the deterministic content-addressed identifier ("rcpt-" + 32 hex chars of SHA3-256).
	ReceiptID string `json:"receipt_id"`
	// ServiceKind classifies the compute transition ("reservation", "compute", or "cancellation").
	ServiceKind ComputeReceiptServiceKind `json:"service_kind"`
	// NetworkID identifies the compute coordination network ("hanzo-compute").
	NetworkID string `json:"network_id"`
	// OrgID is the owning IAM organization slug.
	OrgID string `json:"org_id"`
	// ProviderID identifies the issuing compute control plane ("hanzo-cloud-compute").
	ProviderID string `json:"provider_id"`
	// WorkerID identifies the claiming worker or reservation holder.
	WorkerID string `json:"worker_id,omitempty"`
	// DeviceID identifies the targeted compute device (or primary device for multi-device leases).
	DeviceID string `json:"device_id,omitempty"`
	// JobID identifies the GPU job when this receipt attests to a job claim, completion, or cancellation.
	JobID string `json:"job_id,omitempty"`
	// AttemptID identifies the job attempt number or reservation transition sequence.
	AttemptID string `json:"attempt_id,omitempty"`
	// LeaseID identifies the reservation or job lease identifier.
	LeaseID string `json:"lease_id,omitempty"`
	// LeaseKey is the canonical Quasar consensus key ("/hanzo/ha/compute/...").
	LeaseKey string `json:"lease_key,omitempty"`
	// FencingToken is the strictly monotonic Quasar fencing epoch authorizing this transition.
	FencingToken uint64 `json:"fencing_token,omitempty"`
	// InputCommitment is the 64-hex SHA3-256 digest of the canonical transition request inputs.
	InputCommitment string `json:"input_commitment"`
	// OutputCommitment is the 64-hex SHA3-256 digest of the canonical grant or execution result.
	OutputCommitment string `json:"output_commitment"`
	// WorkloadCommitment is the 64-hex SHA3-256 digest binding targets, reservation, or job identity.
	WorkloadCommitment string `json:"workload_commitment"`
	// Consumption records measured execution or lease resource usage.
	Consumption ComputeReceiptConsumption `json:"consumption"`
	// Outcome is the transition outcome ("placed", "succeeded", "failed", "canceled", or "expired").
	Outcome ComputeReceiptOutcome `json:"outcome"`
	// Pricing records optional account attribution for economic settlement.
	Pricing ComputeReceiptPricing `json:"pricing"`
	// Verification records the Quasar epoch, verifier id, and evidence digest.
	Verification ComputeReceiptVerification `json:"verification"`
	// SignerKeyID is the deterministic identifier of the ML-DSA-65 signing key.
	SignerKeyID string `json:"signer_key_id,omitempty"`
	// SignerPublicKey is the raw FIPS 204 ML-DSA-65 public key bytes verifying Signature.
	SignerPublicKey []byte `json:"signer_public_key,omitempty"`
	// SignatureAlg is always "ML-DSA-65" (FIPS 204).
	SignatureAlg string `json:"signature_alg,omitempty"`
	// Signature is the FIPS 204 ML-DSA-65 signature over CanonicalSignBytes.
	Signature []byte `json:"signature,omitempty"`
	// Finality is the current receipt finality state ("pending", "recorded", or "verified").
	Finality ComputeReceiptFinality `json:"finality,omitempty"`
	// IssuedAt is the UTC timestamp derived from the authoritative Quasar transition.
	IssuedAt time.Time `json:"issued_at"`
}

// ComputeSHA3Commitment returns the canonical 64-char lowercase hex SHA3-256 digest of data.
func ComputeSHA3Commitment(data []byte) string {
	sum := sha3.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isComputeHexSHA3(s string) bool {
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

// canonicalUnsignedComputeReceipt mirrors apps/billing.canonicalUnsignedReceipt
// field-for-field so JSON serialization, ReceiptID, and ML-DSA-65 signatures are
// byte-identical across compute and billing.
type canonicalUnsignedComputeReceipt struct {
	ProtocolVersion    string                     `json:"protocol_version"`
	ServiceKind        ComputeReceiptServiceKind  `json:"service_kind"`
	NetworkID          string                     `json:"network_id"`
	OrgID              string                     `json:"org_id"`
	ProviderID         string                     `json:"provider_id"`
	WorkerID           string                     `json:"worker_id,omitempty"`
	DeviceID           string                     `json:"device_id,omitempty"`
	JobID              string                     `json:"job_id,omitempty"`
	AttemptID          string                     `json:"attempt_id,omitempty"`
	LeaseID            string                     `json:"lease_id,omitempty"`
	LeaseKey           string                     `json:"lease_key,omitempty"`
	FencingToken       uint64                     `json:"fencing_token,omitempty"`
	InputCommitment    string                     `json:"input_commitment"`
	OutputCommitment   string                     `json:"output_commitment"`
	WorkloadCommitment string                     `json:"workload_commitment"`
	Consumption        ComputeReceiptConsumption  `json:"consumption"`
	Outcome            ComputeReceiptOutcome      `json:"outcome"`
	Pricing            ComputeReceiptPricing      `json:"pricing"`
	Verification       ComputeReceiptVerification `json:"verification"`
	SignerKeyID        string                     `json:"signer_key_id,omitempty"`
	SignerPublicKey    []byte                     `json:"signer_public_key,omitempty"`
	SignatureAlg       string                     `json:"signature_alg,omitempty"`
	Finality           ComputeReceiptFinality     `json:"finality,omitempty"`
	IssuedAt           string                     `json:"issued_at"`
}

func (r ComputeReceiptEnvelope) canonicalBodyBytes() ([]byte, error) {
	ver := r.ProtocolVersion
	if ver == "" {
		ver = ComputeReceiptProtocolVersionV1
	}
	issued := ""
	if !r.IssuedAt.IsZero() {
		issued = r.IssuedAt.UTC().Format(time.RFC3339Nano)
	}
	u := canonicalUnsignedComputeReceipt{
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
func (r ComputeReceiptEnvelope) ComputeReceiptID() (string, error) {
	body, err := r.canonicalBodyBytes()
	if err != nil {
		return "", err
	}
	h := sha3.New256()
	_, _ = h.Write([]byte(computeReceiptIDDomain))
	_, _ = h.Write(body)
	return "rcpt-" + hex.EncodeToString(h.Sum(nil))[:32], nil
}

// CanonicalSignBytes returns the exact domain-separated bytes signed by ML-DSA-65.
func (r ComputeReceiptEnvelope) CanonicalSignBytes() ([]byte, error) {
	body, err := r.canonicalBodyBytes()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(computeReceiptSignDomain)+len(body))
	out = append(out, computeReceiptSignDomain...)
	out = append(out, body...)
	return out, nil
}

// Validate checks structural, commitment, and deterministic ReceiptID invariants.
func (r ComputeReceiptEnvelope) Validate() error {
	if r.ProtocolVersion != ComputeReceiptProtocolVersionV1 {
		return fmt.Errorf("%w: unsupported protocol_version %q", ErrInvalidComputeReceipt, r.ProtocolVersion)
	}
	switch r.ServiceKind {
	case ReceiptKindCompute, ReceiptKindReservation, ReceiptKindCancellation:
	default:
		return fmt.Errorf("%w: unsupported service_kind %q", ErrInvalidComputeReceipt, r.ServiceKind)
	}
	if strings.TrimSpace(r.OrgID) == "" {
		return fmt.Errorf("%w: org_id is required", ErrInvalidComputeReceipt)
	}
	if strings.TrimSpace(r.ProviderID) == "" {
		return fmt.Errorf("%w: provider_id is required", ErrInvalidComputeReceipt)
	}
	if r.FencingToken == 0 {
		return fmt.Errorf("%w: fencing_token must be positive", ErrInvalidComputeReceipt)
	}
	if strings.TrimSpace(r.LeaseKey) == "" {
		return fmt.Errorf("%w: lease_key is required", ErrInvalidComputeReceipt)
	}
	if !isComputeHexSHA3(strings.ToLower(strings.TrimSpace(r.InputCommitment))) {
		return fmt.Errorf("%w: input_commitment must be 64-hex SHA3-256", ErrInvalidComputeReceipt)
	}
	if !isComputeHexSHA3(strings.ToLower(strings.TrimSpace(r.OutputCommitment))) {
		return fmt.Errorf("%w: output_commitment must be 64-hex SHA3-256", ErrInvalidComputeReceipt)
	}
	if !isComputeHexSHA3(strings.ToLower(strings.TrimSpace(r.WorkloadCommitment))) {
		return fmt.Errorf("%w: workload_commitment must be 64-hex SHA3-256", ErrInvalidComputeReceipt)
	}
	switch r.Finality {
	case "", ReceiptFinalityPending, ReceiptFinalityRecorded, ReceiptFinalityVerified:
	default:
		return fmt.Errorf("%w: unsupported finality %q", ErrInvalidComputeReceipt, r.Finality)
	}
	expectedID, err := r.ComputeReceiptID()
	if err != nil {
		return fmt.Errorf("%w: compute receipt id: %v", ErrInvalidComputeReceipt, err)
	}
	if strings.TrimSpace(r.ReceiptID) == "" {
		return fmt.Errorf("%w: receipt_id is required", ErrInvalidComputeReceipt)
	}
	if r.ReceiptID != expectedID {
		return fmt.Errorf("%w: receipt_id %q does not match canonical digest %q", ErrInvalidComputeReceipt, r.ReceiptID, expectedID)
	}
	return nil
}

// SignMLDSA65 normalizes metadata, binds the signer's ML-DSA-65 public key,
// computes the deterministic ReceiptID, and attaches a FIPS 204 ML-DSA-65 signature.
func (r *ComputeReceiptEnvelope) SignMLDSA65(sk *mldsa.PrivateKey, keyID string) error {
	if sk == nil || sk.PublicKey().Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: private key must be ML-DSA-65", ErrComputeReceiptSignatureInvalid)
	}
	if r.ProtocolVersion == "" {
		r.ProtocolVersion = ComputeReceiptProtocolVersionV1
	}
	if r.IssuedAt.IsZero() {
		r.IssuedAt = time.Now().UTC()
	} else {
		r.IssuedAt = r.IssuedAt.UTC()
	}
	if r.Finality == "" {
		r.Finality = ReceiptFinalityRecorded
	}
	r.SignatureAlg = ComputeReceiptSignatureAlgMLDSA65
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
		return fmt.Errorf("%w: %v", ErrComputeReceiptSignatureInvalid, err)
	}
	r.Signature = sig
	return nil
}

// VerifyMLDSA65 validates the receipt envelope and cryptographically verifies its
// FIPS 204 ML-DSA-65 signature completely offline (zero SQL or Quasar access)
// against an explicitly trusted expectedPub key. Passing nil fails closed.
func (r ComputeReceiptEnvelope) VerifyMLDSA65(expectedPub *mldsa.PublicKey) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.SignatureAlg != ComputeReceiptSignatureAlgMLDSA65 {
		return fmt.Errorf("%w: unsupported signature_alg %q", ErrComputeReceiptSignatureInvalid, r.SignatureAlg)
	}
	if len(r.Signature) != mldsa.MLDSA65SignatureSize {
		return fmt.Errorf("%w: invalid ML-DSA-65 signature length %d (want %d)", ErrComputeReceiptSignatureInvalid, len(r.Signature), mldsa.MLDSA65SignatureSize)
	}
	if expectedPub == nil {
		return fmt.Errorf("%w: trusted expected public key is required (fail-closed)", ErrComputeReceiptSignatureInvalid)
	}
	if expectedPub.Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: expected public key must be ML-DSA-65", ErrComputeReceiptSignatureInvalid)
	}
	if len(r.SignerPublicKey) == 0 || !bytes.Equal(r.SignerPublicKey, expectedPub.Bytes()) {
		return fmt.Errorf("%w: signer_public_key does not match trusted key", ErrComputeReceiptSignatureInvalid)
	}
	msg, err := r.CanonicalSignBytes()
	if err != nil {
		return err
	}
	if err := mldsa.Verify(expectedPub, msg, r.Signature, nil); err != nil {
		return fmt.Errorf("%w: %v", ErrComputeReceiptSignatureInvalid, err)
	}
	return nil
}

// VerifySelfSignedForTest verifies a receipt against its own embedded
// SignerPublicKey. For unit tests ONLY — production verifiers MUST call
// VerifyMLDSA65 with an externally anchored trusted public key.
func (r ComputeReceiptEnvelope) VerifySelfSignedForTest() error {
	if len(r.SignerPublicKey) == 0 {
		return fmt.Errorf("%w: missing signer_public_key", ErrComputeReceiptSignatureInvalid)
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), r.SignerPublicKey)
	if err != nil {
		return fmt.Errorf("%w: invalid signer_public_key: %v", ErrComputeReceiptSignatureInvalid, err)
	}
	return r.VerifyMLDSA65(pk)
}

type storedComputeReceipt struct {
	bodyDigest string
	env        ComputeReceiptEnvelope
}

// ComputeReceiptSigner signs, deduplicates, and dispatches canonical ML-DSA-65
// compute execution receipts. Thread-safe for concurrent reservation and GPU job ops.
type ComputeReceiptSigner struct {
	sk    *mldsa.PrivateKey
	pub   *mldsa.PublicKey
	keyID string

	mu   sync.Mutex
	byID map[string]storedComputeReceipt
	log  []ComputeReceiptEnvelope
}

// NewComputeReceiptSigner builds a receipt signer using sk (generating an ephemeral
// FIPS 204 ML-DSA-65 key when sk is nil).
func NewComputeReceiptSigner(sk *mldsa.PrivateKey, keyID string) (*ComputeReceiptSigner, error) {
	if sk == nil {
		var err error
		sk, err = mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			return nil, fmt.Errorf("compute: generate ML-DSA-65 receipt key: %w", err)
		}
	}
	pub := sk.PublicKey()
	if pub.Parameters() != mldsa.MLDSA65() {
		return nil, fmt.Errorf("%w: signer key must be ML-DSA-65", ErrComputeReceiptSignatureInvalid)
	}
	kid := strings.TrimSpace(keyID)
	if kid == "" {
		kid = "compute-mldsa65-" + ComputeSHA3Commitment(pub.Bytes())[:16]
	}
	return &ComputeReceiptSigner{
		sk:    sk,
		pub:   pub,
		keyID: kid,
		byID:  make(map[string]storedComputeReceipt),
	}, nil
}

// NewComputeReceiptSignerFromEnv loads a deterministic FIPS 204 ML-DSA-65 key from
// HANZO_COMPUTE_RECEIPT_KEY_SEED (64-hex / 32-byte seed) when configured, or mints
// a fresh ephemeral ML-DSA-65 key for dev/test processes. Fails closed if the env
// seed is set but malformed.
func NewComputeReceiptSignerFromEnv() (*ComputeReceiptSigner, error) {
	keyID := strings.TrimSpace(os.Getenv("HANZO_COMPUTE_RECEIPT_KEY_ID"))
	seedHex := strings.TrimSpace(os.Getenv("HANZO_COMPUTE_RECEIPT_KEY_SEED"))
	if seedHex == "" {
		return NewComputeReceiptSigner(nil, keyID)
	}
	seed, err := hex.DecodeString(strings.TrimPrefix(seedHex, "0x"))
	if err != nil || len(seed) != 32 {
		return nil, errors.New("compute: HANZO_COMPUTE_RECEIPT_KEY_SEED must be 64 hex chars (32 bytes)")
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return nil, fmt.Errorf("compute: derive ML-DSA-65 receipt key: %w", err)
	}
	return NewComputeReceiptSigner(sk, keyID)
}

// PublicKey returns the ML-DSA-65 public key corresponding to this signer.
func (s *ComputeReceiptSigner) PublicKey() *mldsa.PublicKey {
	if s == nil {
		return nil
	}
	return s.pub
}

// KeyID returns the deterministic signer key identifier.
func (s *ComputeReceiptSigner) KeyID() string {
	if s == nil {
		return ""
	}
	return s.keyID
}

// Emit deterministically normalizes, signs (ML-DSA-65), deduplicates by canonical
// ReceiptID, and forwards the receipt to the process-wide PoAI receipt sink.
// Identical retries return (existing, true, nil) without double-emitting.
func (s *ComputeReceiptSigner) Emit(ctx context.Context, env ComputeReceiptEnvelope) (ComputeReceiptEnvelope, bool, error) {
	if s == nil || s.sk == nil {
		return ComputeReceiptEnvelope{}, false, fmt.Errorf("%w: nil receipt signer", ErrComputeReceiptSignatureInvalid)
	}
	if env.ProtocolVersion == "" {
		env.ProtocolVersion = ComputeReceiptProtocolVersionV1
	}
	if env.NetworkID == "" {
		env.NetworkID = computeReceiptNetworkID
	}
	if env.ProviderID == "" {
		env.ProviderID = computeReceiptProviderID
	}
	if env.Finality == "" {
		env.Finality = ReceiptFinalityRecorded
	}
	if env.Verification.Method == "" {
		env.Verification.Method = "quasar-fenced-mldsa65"
	}
	if env.Verification.QuasarEpoch == 0 {
		env.Verification.QuasarEpoch = env.FencingToken
	}

	// Bind signer metadata BEFORE computing deterministic ReceiptID so retries of
	// the same canonical transition produce the exact same ReceiptID.
	env.SignatureAlg = ComputeReceiptSignatureAlgMLDSA65
	env.SignerKeyID = s.keyID
	env.SignerPublicKey = s.pub.Bytes()

	id, err := env.ComputeReceiptID()
	if err != nil {
		return ComputeReceiptEnvelope{}, false, err
	}
	env.ReceiptID = id
	body, err := env.canonicalBodyBytes()
	if err != nil {
		return ComputeReceiptEnvelope{}, false, err
	}
	bodyDigest := ComputeSHA3Commitment(body)

	s.mu.Lock()
	if prev, ok := s.byID[id]; ok {
		s.mu.Unlock()
		if prev.bodyDigest != bodyDigest {
			return ComputeReceiptEnvelope{}, false, fmt.Errorf("%w: %s", ErrComputeReceiptConflict, id)
		}
		return cloneComputeReceipt(prev.env), true, nil
	}
	s.mu.Unlock()

	if err := env.SignMLDSA65(s.sk, s.keyID); err != nil {
		return ComputeReceiptEnvelope{}, false, err
	}
	if err := env.VerifyMLDSA65(s.pub); err != nil {
		return ComputeReceiptEnvelope{}, false, err
	}

	s.mu.Lock()
	if prev, ok := s.byID[env.ReceiptID]; ok {
		s.mu.Unlock()
		if prev.bodyDigest != bodyDigest {
			return ComputeReceiptEnvelope{}, false, fmt.Errorf("%w: %s", ErrComputeReceiptConflict, env.ReceiptID)
		}
		return cloneComputeReceipt(prev.env), true, nil
	}
	stored := cloneComputeReceipt(env)
	s.byID[env.ReceiptID] = storedComputeReceipt{bodyDigest: bodyDigest, env: stored}
	s.log = append(s.log, stored)
	s.mu.Unlock()

	// Non-blocking forward to the canonical SDK PoAI receipt sink (zero overhead when unset).
	cloud.DispatchPoAIReceipt(ctx, cloud.ComputeOpReceipt{
		OperationID:   "compute." + string(stored.ServiceKind) + "." + string(stored.Outcome),
		Org:           stored.OrgID,
		Actor:         stored.WorkerID,
		DurationMs:    stored.Consumption.DurationMS,
		Status:        string(stored.Outcome),
		EmittedAt:     stored.IssuedAt,
		ReceiptID:     stored.ReceiptID,
		NodeID:        stored.DeviceID,
		Network:       stored.NetworkID,
		WorkloadID:    stored.JobID,
		PayloadSHA256: bodyDigest,
		SigAlg:        stored.SignatureAlg,
		Verified:      true,
	})

	return cloneComputeReceipt(stored), false, nil
}

// Receipts returns an ordered defensive copy of all receipts signed by this signer.
func (s *ComputeReceiptSigner) Receipts() []ComputeReceiptEnvelope {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ComputeReceiptEnvelope, len(s.log))
	for i, r := range s.log {
		out[i] = cloneComputeReceipt(r)
	}
	return out
}

func cloneComputeReceipt(r ComputeReceiptEnvelope) ComputeReceiptEnvelope {
	if r.SignerPublicKey != nil {
		r.SignerPublicKey = bytes.Clone(r.SignerPublicKey)
	}
	if r.Signature != nil {
		r.Signature = bytes.Clone(r.Signature)
	}
	if r.Consumption.Metrics != nil {
		r.Consumption.Metrics = maps.Clone(r.Consumption.Metrics)
	}
	return r
}

// ── Canonical receipt builders for compute lease & job transitions ────────────

func buildReservationGrantReceipt(verifierID, org, holder, resID, leaseKey string, targets []string, exclusive bool, token uint64, acquiredAt, expiresAt time.Time, reason string) ComputeReceiptEnvelope {
	sorted := slices.Clone(targets)
	slices.Sort(sorted)
	primaryDev := ""
	if len(sorted) > 0 {
		primaryDev = sorted[0]
	}
	inBytes, _ := json.Marshal(struct {
		Action    string   `json:"action"`
		Org       string   `json:"org"`
		Holder    string   `json:"holder"`
		Targets   []string `json:"targets"`
		Exclusive bool     `json:"exclusive"`
		Reason    string   `json:"reason,omitempty"`
	}{
		Action:    "reservation.grant",
		Org:       org,
		Holder:    holder,
		Targets:   sorted,
		Exclusive: exclusive,
		Reason:    reason,
	})
	outBytes, _ := json.Marshal(struct {
		ReservationID string `json:"reservation_id"`
		LeaseKey      string `json:"lease_key"`
		FencingToken  uint64 `json:"fencing_token"`
		AcquiredAt    string `json:"acquired_at"`
		ExpiresAt     string `json:"expires_at"`
	}{
		ReservationID: resID,
		LeaseKey:      leaseKey,
		FencingToken:  token,
		AcquiredAt:    acquiredAt.UTC().Format(time.RFC3339Nano),
		ExpiresAt:     expiresAt.UTC().Format(time.RFC3339Nano),
	})
	workBytes, _ := json.Marshal(struct {
		ReservationID string   `json:"reservation_id"`
		Targets       []string `json:"targets"`
		Exclusive     bool     `json:"exclusive"`
	}{
		ReservationID: resID,
		Targets:       sorted,
		Exclusive:     exclusive,
	})
	return ComputeReceiptEnvelope{
		ProtocolVersion:    ComputeReceiptProtocolVersionV1,
		ServiceKind:        ReceiptKindReservation,
		NetworkID:          computeReceiptNetworkID,
		OrgID:              org,
		ProviderID:         computeReceiptProviderID,
		WorkerID:           holder,
		DeviceID:           primaryDev,
		AttemptID:          "grant:" + strconv.FormatUint(token, 10),
		LeaseID:            resID,
		LeaseKey:           leaseKey,
		FencingToken:       token,
		InputCommitment:    ComputeSHA3Commitment(inBytes),
		OutputCommitment:   ComputeSHA3Commitment(outBytes),
		WorkloadCommitment: ComputeSHA3Commitment(workBytes),
		Consumption: ComputeReceiptConsumption{
			DurationMS: max(expiresAt.Sub(acquiredAt).Milliseconds(), 0),
			Units:      float64(len(sorted)),
			UnitName:   "device",
		},
		Outcome: ReceiptOutcomePlaced,
		Pricing: ComputeReceiptPricing{
			PayerAccount: org,
		},
		Verification: ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    token,
			VerifierID:     verifierID,
			EvidenceDigest: ComputeSHA3Commitment(append(inBytes, outBytes...)),
		},
		Finality: ReceiptFinalityRecorded,
		IssuedAt: acquiredAt.UTC(),
	}
}

func buildReservationRenewReceipt(verifierID, org, holder, resID, leaseKey string, targets []string, exclusive bool, token uint64, renewedAt, expiresAt time.Time) ComputeReceiptEnvelope {
	sorted := slices.Clone(targets)
	slices.Sort(sorted)
	primaryDev := ""
	if len(sorted) > 0 {
		primaryDev = sorted[0]
	}
	inBytes, _ := json.Marshal(struct {
		Action        string   `json:"action"`
		Org           string   `json:"org"`
		Holder        string   `json:"holder"`
		ReservationID string   `json:"reservation_id"`
		Targets       []string `json:"targets"`
	}{
		Action:        "reservation.renew",
		Org:           org,
		Holder:        holder,
		ReservationID: resID,
		Targets:       sorted,
	})
	outBytes, _ := json.Marshal(struct {
		ReservationID string `json:"reservation_id"`
		LeaseKey      string `json:"lease_key"`
		FencingToken  uint64 `json:"fencing_token"`
		RenewedAt     string `json:"renewed_at"`
		ExpiresAt     string `json:"expires_at"`
	}{
		ReservationID: resID,
		LeaseKey:      leaseKey,
		FencingToken:  token,
		RenewedAt:     renewedAt.UTC().Format(time.RFC3339Nano),
		ExpiresAt:     expiresAt.UTC().Format(time.RFC3339Nano),
	})
	workBytes, _ := json.Marshal(struct {
		ReservationID string   `json:"reservation_id"`
		Targets       []string `json:"targets"`
		Exclusive     bool     `json:"exclusive"`
	}{
		ReservationID: resID,
		Targets:       sorted,
		Exclusive:     exclusive,
	})
	return ComputeReceiptEnvelope{
		ProtocolVersion:    ComputeReceiptProtocolVersionV1,
		ServiceKind:        ReceiptKindReservation,
		NetworkID:          computeReceiptNetworkID,
		OrgID:              org,
		ProviderID:         computeReceiptProviderID,
		WorkerID:           holder,
		DeviceID:           primaryDev,
		AttemptID:          "renew:" + strconv.FormatUint(token, 10),
		LeaseID:            resID,
		LeaseKey:           leaseKey,
		FencingToken:       token,
		InputCommitment:    ComputeSHA3Commitment(inBytes),
		OutputCommitment:   ComputeSHA3Commitment(outBytes),
		WorkloadCommitment: ComputeSHA3Commitment(workBytes),
		Consumption: ComputeReceiptConsumption{
			DurationMS: max(expiresAt.Sub(renewedAt).Milliseconds(), 0),
			Units:      float64(len(sorted)),
			UnitName:   "device",
		},
		Outcome: ReceiptOutcomePlaced,
		Pricing: ComputeReceiptPricing{
			PayerAccount: org,
		},
		Verification: ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    token,
			VerifierID:     verifierID,
			EvidenceDigest: ComputeSHA3Commitment(append(inBytes, outBytes...)),
		},
		Finality: ReceiptFinalityRecorded,
		IssuedAt: renewedAt.UTC(),
	}
}

func buildReservationReleaseReceipt(verifierID, org, holder, resID, leaseKey string, targets []string, token uint64, releasedAt time.Time) ComputeReceiptEnvelope {
	sorted := slices.Clone(targets)
	slices.Sort(sorted)
	primaryDev := ""
	if len(sorted) > 0 {
		primaryDev = sorted[0]
	}
	inBytes, _ := json.Marshal(struct {
		Action        string   `json:"action"`
		Org           string   `json:"org"`
		Holder        string   `json:"holder"`
		ReservationID string   `json:"reservation_id"`
		Targets       []string `json:"targets"`
	}{
		Action:        "reservation.release",
		Org:           org,
		Holder:        holder,
		ReservationID: resID,
		Targets:       sorted,
	})
	outBytes, _ := json.Marshal(struct {
		ReservationID string `json:"reservation_id"`
		LeaseKey      string `json:"lease_key"`
		FencingToken  uint64 `json:"fencing_token"`
		ReleasedAt    string `json:"released_at"`
	}{
		ReservationID: resID,
		LeaseKey:      leaseKey,
		FencingToken:  token,
		ReleasedAt:    releasedAt.UTC().Format(time.RFC3339Nano),
	})
	workBytes, _ := json.Marshal(struct {
		ReservationID string   `json:"reservation_id"`
		Targets       []string `json:"targets"`
	}{
		ReservationID: resID,
		Targets:       sorted,
	})
	return ComputeReceiptEnvelope{
		ProtocolVersion:    ComputeReceiptProtocolVersionV1,
		ServiceKind:        ReceiptKindCancellation,
		NetworkID:          computeReceiptNetworkID,
		OrgID:              org,
		ProviderID:         computeReceiptProviderID,
		WorkerID:           holder,
		DeviceID:           primaryDev,
		AttemptID:          "release:" + strconv.FormatUint(token, 10),
		LeaseID:            resID,
		LeaseKey:           leaseKey,
		FencingToken:       token,
		InputCommitment:    ComputeSHA3Commitment(inBytes),
		OutputCommitment:   ComputeSHA3Commitment(outBytes),
		WorkloadCommitment: ComputeSHA3Commitment(workBytes),
		Consumption: ComputeReceiptConsumption{
			Units:    float64(len(sorted)),
			UnitName: "device",
		},
		Outcome: ReceiptOutcomeCanceled,
		Pricing: ComputeReceiptPricing{
			PayerAccount: org,
		},
		Verification: ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    token,
			VerifierID:     verifierID,
			EvidenceDigest: ComputeSHA3Commitment(append(inBytes, outBytes...)),
		},
		Finality: ReceiptFinalityRecorded,
		IssuedAt: releasedAt.UTC(),
	}
}

func buildJobClaimReceipt(verifierID string, jl JobLease) ComputeReceiptEnvelope {
	inBytes, _ := json.Marshal(struct {
		Action             string `json:"action"`
		Org                string `json:"org"`
		JobID              string `json:"job_id"`
		RunID              string `json:"run_id,omitempty"`
		WorkerID           string `json:"worker_id"`
		DeviceID           string `json:"device_id,omitempty"`
		ReservationID      string `json:"reservation_id,omitempty"`
		DeviceFencingToken uint64 `json:"device_fencing_token,omitempty"`
	}{
		Action:             "gpu.job.claim",
		Org:                jl.Org,
		JobID:              jl.JobID,
		RunID:              jl.RunID,
		WorkerID:           jl.WorkerID,
		DeviceID:           jl.DeviceID,
		ReservationID:      jl.ReservationID,
		DeviceFencingToken: jl.DeviceFencingToken,
	})
	outBytes, _ := json.Marshal(struct {
		LeaseKey     string `json:"lease_key"`
		FencingToken uint64 `json:"fencing_token"`
		Attempt      int    `json:"attempt"`
		ClaimedAt    string `json:"claimed_at"`
		ExpiresAt    string `json:"expires_at"`
	}{
		LeaseKey:     jl.LeaseKey,
		FencingToken: jl.FencingToken,
		Attempt:      jl.Attempt,
		ClaimedAt:    jl.ClaimedAt.UTC().Format(time.RFC3339Nano),
		ExpiresAt:    jl.ExpiresAt.UTC().Format(time.RFC3339Nano),
	})
	workBytes, _ := json.Marshal(struct {
		JobID    string `json:"job_id"`
		RunID    string `json:"run_id,omitempty"`
		DeviceID string `json:"device_id,omitempty"`
	}{
		JobID:    jl.JobID,
		RunID:    jl.RunID,
		DeviceID: jl.DeviceID,
	})
	return ComputeReceiptEnvelope{
		ProtocolVersion:    ComputeReceiptProtocolVersionV1,
		ServiceKind:        ReceiptKindCompute,
		NetworkID:          computeReceiptNetworkID,
		OrgID:              jl.Org,
		ProviderID:         computeReceiptProviderID,
		WorkerID:           jl.WorkerID,
		DeviceID:           jl.DeviceID,
		JobID:              jl.JobID,
		AttemptID:          "claim:" + strconv.Itoa(jl.Attempt) + ":" + strconv.FormatUint(jl.FencingToken, 10),
		LeaseID:            jl.JobID,
		LeaseKey:           jl.LeaseKey,
		FencingToken:       jl.FencingToken,
		InputCommitment:    ComputeSHA3Commitment(inBytes),
		OutputCommitment:   ComputeSHA3Commitment(outBytes),
		WorkloadCommitment: ComputeSHA3Commitment(workBytes),
		Consumption: ComputeReceiptConsumption{
			DurationMS: max(jl.ExpiresAt.Sub(jl.ClaimedAt).Milliseconds(), 0),
			Units:      1,
			UnitName:   "job_claim",
		},
		Outcome: ReceiptOutcomePlaced,
		Pricing: ComputeReceiptPricing{
			PayerAccount: jl.Org,
			PayeeAccount: jl.WorkerID,
		},
		Verification: ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    jl.FencingToken,
			VerifierID:     verifierID,
			EvidenceDigest: ComputeSHA3Commitment(append(inBytes, outBytes...)),
		},
		Finality: ReceiptFinalityRecorded,
		IssuedAt: jl.ClaimedAt.UTC(),
	}
}

func buildJobCompleteReceipt(verifierID string, jl JobLease, durationMS int64, gpuSeconds float64, outputBytes []byte) ComputeReceiptEnvelope {
	outcome := ReceiptOutcomeSucceeded
	if jl.State == JobLeaseFailed {
		outcome = ReceiptOutcomeFailed
	}
	inBytes, _ := json.Marshal(struct {
		Action         string `json:"action"`
		Org            string `json:"org"`
		JobID          string `json:"job_id"`
		RunID          string `json:"run_id,omitempty"`
		WorkerID       string `json:"worker_id"`
		DeviceID       string `json:"device_id,omitempty"`
		Attempt        int    `json:"attempt"`
		CommittedToken uint64 `json:"committed_token"`
	}{
		Action:         "gpu.job.complete",
		Org:            jl.Org,
		JobID:          jl.JobID,
		RunID:          jl.RunID,
		WorkerID:       jl.WorkerID,
		DeviceID:       jl.DeviceID,
		Attempt:        jl.Attempt,
		CommittedToken: jl.CommittedToken,
	})
	outCommit := jl.ResultDigest
	if !isComputeHexSHA3(outCommit) {
		if len(outputBytes) == 0 {
			outputBytes = []byte("{}")
		}
		outCommit = ComputeSHA3Commitment(outputBytes)
	}
	workBytes, _ := json.Marshal(struct {
		JobID    string `json:"job_id"`
		RunID    string `json:"run_id,omitempty"`
		DeviceID string `json:"device_id,omitempty"`
		Outcome  string `json:"outcome"`
	}{
		JobID:    jl.JobID,
		RunID:    jl.RunID,
		DeviceID: jl.DeviceID,
		Outcome:  string(outcome),
	})
	issued := jl.CompletedAt.UTC()
	if issued.IsZero() {
		issued = jl.ClaimedAt.UTC()
	}
	return ComputeReceiptEnvelope{
		ProtocolVersion:    ComputeReceiptProtocolVersionV1,
		ServiceKind:        ReceiptKindCompute,
		NetworkID:          computeReceiptNetworkID,
		OrgID:              jl.Org,
		ProviderID:         computeReceiptProviderID,
		WorkerID:           jl.WorkerID,
		DeviceID:           jl.DeviceID,
		JobID:              jl.JobID,
		AttemptID:          "complete:" + strconv.Itoa(jl.Attempt) + ":" + strconv.FormatUint(jl.FencingToken, 10),
		LeaseID:            jl.JobID,
		LeaseKey:           jl.LeaseKey,
		FencingToken:       jl.FencingToken,
		InputCommitment:    ComputeSHA3Commitment(inBytes),
		OutputCommitment:   outCommit,
		WorkloadCommitment: ComputeSHA3Commitment(workBytes),
		Consumption: ComputeReceiptConsumption{
			DurationMS: max(durationMS, 0),
			GPUSeconds: max(gpuSeconds, 0),
			Units:      1,
			UnitName:   "job_execution",
		},
		Outcome: outcome,
		Pricing: ComputeReceiptPricing{
			PayerAccount: jl.Org,
			PayeeAccount: jl.WorkerID,
		},
		Verification: ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    jl.FencingToken,
			VerifierID:     verifierID,
			EvidenceDigest: ComputeSHA3Commitment(append(inBytes, []byte(outCommit)...)),
		},
		Finality: ReceiptFinalityRecorded,
		IssuedAt: issued,
	}
}

func buildJobCancelReceipt(verifierID, org, jobID, runID, deviceID, workerID, leaseKey string, token uint64, reason string, canceledAt time.Time) ComputeReceiptEnvelope {
	inBytes, _ := json.Marshal(struct {
		Action   string `json:"action"`
		Org      string `json:"org"`
		JobID    string `json:"job_id"`
		RunID    string `json:"run_id,omitempty"`
		DeviceID string `json:"device_id,omitempty"`
		Reason   string `json:"reason,omitempty"`
	}{
		Action:   "gpu.job.cancel",
		Org:      org,
		JobID:    jobID,
		RunID:    runID,
		DeviceID: deviceID,
		Reason:   reason,
	})
	outBytes, _ := json.Marshal(struct {
		LeaseKey     string `json:"lease_key"`
		FencingToken uint64 `json:"fencing_token"`
		CanceledAt   string `json:"canceled_at"`
	}{
		LeaseKey:     leaseKey,
		FencingToken: token,
		CanceledAt:   canceledAt.UTC().Format(time.RFC3339Nano),
	})
	workBytes, _ := json.Marshal(struct {
		JobID    string `json:"job_id"`
		RunID    string `json:"run_id,omitempty"`
		DeviceID string `json:"device_id,omitempty"`
	}{
		JobID:    jobID,
		RunID:    runID,
		DeviceID: deviceID,
	})
	return ComputeReceiptEnvelope{
		ProtocolVersion:    ComputeReceiptProtocolVersionV1,
		ServiceKind:        ReceiptKindCancellation,
		NetworkID:          computeReceiptNetworkID,
		OrgID:              org,
		ProviderID:         computeReceiptProviderID,
		WorkerID:           workerID,
		DeviceID:           deviceID,
		JobID:              jobID,
		AttemptID:          "cancel:" + strconv.FormatUint(token, 10),
		LeaseID:            jobID,
		LeaseKey:           leaseKey,
		FencingToken:       token,
		InputCommitment:    ComputeSHA3Commitment(inBytes),
		OutputCommitment:   ComputeSHA3Commitment(outBytes),
		WorkloadCommitment: ComputeSHA3Commitment(workBytes),
		Consumption: ComputeReceiptConsumption{
			Units:    1,
			UnitName: "job_cancel",
		},
		Outcome: ReceiptOutcomeCanceled,
		Pricing: ComputeReceiptPricing{
			PayerAccount: org,
		},
		Verification: ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    token,
			VerifierID:     verifierID,
			EvidenceDigest: ComputeSHA3Commitment(append(inBytes, outBytes...)),
		},
		Finality: ReceiptFinalityRecorded,
		IssuedAt: canceledAt.UTC(),
	}
}

// ── SQL-independent deterministic receipt replay ──────────────────────────────

// ReplayedComputeLease is the lease state reconstructed strictly from signed receipts.
type ReplayedComputeLease struct {
	LeaseID      string                `json:"lease_id"`
	LeaseKey     string                `json:"lease_key"`
	OrgID        string                `json:"org_id"`
	ServiceKind  ComputeReceiptServiceKind `json:"service_kind"`
	Holder       string                `json:"holder,omitempty"`
	DeviceID     string                `json:"device_id,omitempty"`
	JobID        string                `json:"job_id,omitempty"`
	Outcome      ComputeReceiptOutcome `json:"outcome"`
	FencingToken uint64                `json:"fencing_token"`
	LastReceipt  string                `json:"last_receipt"`
}

// ComputeReplayState is the full deterministic compute lease/execution state
// reconstructed purely from verified ML-DSA-65 receipts without SQL access.
type ComputeReplayState struct {
	TotalReceipts     int                              `json:"total_receipts"`
	UniqueReceipts    int                              `json:"unique_receipts"`
	DuplicatesSkipped int                              `json:"duplicates_skipped"`
	Leases            map[string]*ReplayedComputeLease `json:"leases"`
	HighWaterFence    map[string]uint64                `json:"high_water_fence"`
	StateHash         string                           `json:"state_hash"`
}

// ReplayComputeReceipts verifies every receipt's ML-DSA-65 signature offline
// against trustedPub (fail-closed on nil), deduplicates idempotently by ReceiptID,
// enforces strict monotonic fencing per LeaseKey, and computes a deterministic
// SHA3-256 StateHash without touching SQL.
func ReplayComputeReceipts(receipts []ComputeReceiptEnvelope, trustedPub *mldsa.PublicKey) (*ComputeReplayState, error) {
	if trustedPub == nil {
		return nil, fmt.Errorf("%w: trusted expected public key is required (fail-closed)", ErrComputeReceiptSignatureInvalid)
	}
	st := &ComputeReplayState{
		TotalReceipts:  len(receipts),
		Leases:         make(map[string]*ReplayedComputeLease),
		HighWaterFence: make(map[string]uint64),
	}
	seen := make(map[string]string, len(receipts))
	for _, r := range receipts {
		if err := r.VerifyMLDSA65(trustedPub); err != nil {
			return nil, fmt.Errorf("replay %s: %w", r.ReceiptID, err)
		}
		body, err := r.canonicalBodyBytes()
		if err != nil {
			return nil, err
		}
		digest := ComputeSHA3Commitment(body)
		if prev, dup := seen[r.ReceiptID]; dup {
			if prev != digest {
				return nil, fmt.Errorf("%w: replay conflict on %s", ErrComputeReceiptConflict, r.ReceiptID)
			}
			st.DuplicatesSkipped++
			continue
		}
		seen[r.ReceiptID] = digest
		st.UniqueReceipts++

		if hi, exists := st.HighWaterFence[r.LeaseKey]; exists && r.FencingToken <= hi {
			return nil, fmt.Errorf("%w: replay non-monotonic receipt %s lease=%s token=%d <= high_water=%d",
				ErrStaleFencingToken, r.ReceiptID, r.LeaseKey, r.FencingToken, hi)
		}
		st.HighWaterFence[r.LeaseKey] = r.FencingToken
		st.Leases[r.LeaseKey] = &ReplayedComputeLease{
			LeaseID:      r.LeaseID,
			LeaseKey:     r.LeaseKey,
			OrgID:        r.OrgID,
			ServiceKind:  r.ServiceKind,
			Holder:       r.WorkerID,
			DeviceID:     r.DeviceID,
			JobID:        r.JobID,
			Outcome:      r.Outcome,
			FencingToken: r.FencingToken,
			LastReceipt:  r.ReceiptID,
		}
	}

	keys := slices.Sorted(maps.Keys(st.Leases))
	h := sha3.New256()
	_, _ = h.Write([]byte("hanzo.compute.receipt.replay.v1\x00"))
	for _, k := range keys {
		b, _ := json.Marshal(st.Leases[k])
		_, _ = h.Write([]byte("L:"))
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
	st.StateHash = hex.EncodeToString(h.Sum(nil))
	return st, nil
}
