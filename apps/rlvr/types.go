// Copyright 2026 Hanzo AI, Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package rlvr

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"time"
)

const (
	// SignatureAlgMLDSA65 is the sole accepted post-quantum signature algorithm
	// for contributor rollout receipts and server credit attestations.
	SignatureAlgMLDSA65 = "ML-DSA-65"

	// RolloutSigningDomain is the canonical domain prefix for ML-DSA-65
	// contributor rollout receipt signatures matching Blue RLVR-Node (hanzod):
	//   "hanzo-rlvr-submit-v2\n" + lease_id + "\n" + task_id + "\n" +
	//   node_id + "\n" + model_sha + "\n" + sha256_hex(final_answer) + "\n" +
	//   sha256_hex(reasoning_trace) + "\n" + sha256_hex(verifier_witness) + "\n" +
	//   normalized_lowercase_0x_wallet_or_empty
	RolloutSigningDomain = "hanzo-rlvr-submit-v2"

	// CreditAttestationDomain is the FIPS 204 ML-DSA context string and binary
	// domain separator for server-signed PoAI credit balance responses.
	CreditAttestationDomain = "hanzo:rlvr:credit-balance:v1"

	// PromotionStateQuarantined is the immutable quarantine state applied to
	// every verified rollout. Rollouts in apps/rlvr are never auto-merged into
	// model checkpoints; offline promotion requires independent hanzo-gate review.
	PromotionStateQuarantined = "quarantined_for_gate"

	// HanzoMainnetChainID is the canonical EIP-155 chain ID for Hanzo L1.
	HanzoMainnetChainID uint64 = 36963

	// DefaultSettlementContract is the placeholder settlement contract address.
	// Production SealActiveEpoch fails closed until RLVR_SETTLEMENT_CONTRACT is
	// configured to a real non-placeholder deployed address.
	DefaultSettlementContract = "0xc591B82e48bFeCC1c649925FCD11ae90018fd66F"

	// MaxStake is the hard cap applied inside the concave Stake-for-SI
	// multiplier so large holders cannot dominate PoAI credit issuance.
	MaxStake float64 = 100_000.0

	// StakeMultiplierCoeff scales the logarithmic Stake-for-SI bonus.
	StakeMultiplierCoeff float64 = 0.25

	// DefaultBaseRewardMicroAI is 1.0 AI (1_000_000 micro-AI = 1e18 wei) per
	// verified rollout before applying the Stake-for-SI multiplier.
	DefaultBaseRewardMicroAI uint64 = 1_000_000

	// DefaultLeaseTTL bounds how long a contributor holds a pulled task lease.
	DefaultLeaseTTL = 15 * time.Minute

	// DefaultMaxConcurrentLeasesPerContributor caps active open leases per
	// authenticated (org_id, contributor_id).
	DefaultMaxConcurrentLeasesPerContributor = 4

	// DefaultMaxLeasesPerWindow caps lease requests per (org_id, contributor_id)
	// per sliding rate window.
	DefaultMaxLeasesPerWindow = 30

	// DefaultRateWindow is the sliding window duration for contributor lease limits.
	DefaultRateWindow = time.Minute

	// DefaultMaxNodesPerContributor caps distinct registered nodes per
	// authenticated (org_id, contributor_id).
	DefaultMaxNodesPerContributor = 16

	// DefaultMaxRejectedAttemptsPerTask caps rejected submissions per
	// (org_id, contributor_id, epoch_id, task_id) to prevent ground-truth grinding.
	DefaultMaxRejectedAttemptsPerTask = 2

	// DefaultSpotCheckRateBPS schedules 10% (1000 / 10000) of verified rollouts
	// for independent anti-cheat logprob auditing.
	DefaultSpotCheckRateBPS uint16 = 1000

	// Strict pre-decode input caps to prevent unbounded memory/CPU exhaustion.
	MaxTaskBodyBytes      = 256 * 1024
	MaxLeaseIDLen         = 64
	MaxNodeIDLen          = 128
	MaxPublicKeyB64Len    = 2624
	MaxSignatureB64Len    = 4432
	MaxReasoningTraceSize = 64 * 1024
	MaxFinalAnswerSize    = 16 * 1024
	MaxVerifierWitness    = 32 * 1024
)

// Domain enumerates the verifiable RLVR task domains.
const (
	DomainMath      = "math"
	DomainCode      = "code"
	DomainTool      = "tool"
	DomainReasoning = "reasoning"
)

// Epoch status values.
const (
	EpochStatusOpen   = "open"
	EpochStatusSealed = "sealed"
)

// Lease status values.
const (
	LeaseStatusActive   = "active"
	LeaseStatusVerified = "verified"
	LeaseStatusRejected = "rejected"
)

// StakeOracle supplies verified server-side stake balances for the Stake-for-SI
// reward multiplier. Caller-supplied stake_amount is never trusted.
type StakeOracle interface {
	EffectiveStake(ctx context.Context, contributorID, orgID, recipientAddr string) (float64, error)
}

// ZeroStakeOracle is the fail-safe default StakeOracle that returns 0 stake
// (multiplier = 1.0) until wired to verified on-chain staking snapshots.
type ZeroStakeOracle struct{}

// EffectiveStake returns 0.0 so unverified callers cannot inflate rewards.
func (ZeroStakeOracle) EffectiveStake(_ context.Context, _, _, _ string) (float64, error) {
	return 0, nil
}

// PinnedCheckpoint describes an approved public Zen model checkpoint that
// contributors must run to earn PoAI credit.
type PinnedCheckpoint struct {
	ModelID  string `json:"model_id"`
	ModelSHA string `json:"model_sha"`
	Format   string `json:"format"`
}

// DefaultPinnedCheckpoints returns the pinned public Zen 8 RLVR checkpoints.
func DefaultPinnedCheckpoints() []PinnedCheckpoint {
	return []PinnedCheckpoint{
		{
			ModelID:  "zenlm/zen8",
			ModelSHA: "8a4f2c91d7e0b53a6c19f4d8e2b7a05c3f1d8e9a4b6c2d7e5f0a1b3c4d5e6f70",
			Format:   "bf16",
		},
		{
			ModelID:  "zenlm/zen8-mlx-4bit",
			ModelSHA: "3e7b1d4a9c2f8056e1a3b7c9d2f4e6a8b0c1d3e5f7a9b2c4d6e8f0a1b3c5d7e9",
			Format:   "mlx-4bit",
		},
	}
}

// VerifierPolicy publishes the active broker verification, quarantine, and
// PoAI settlement rules.
type VerifierPolicy struct {
	SignatureAlg               string  `json:"signature_alg"`
	SignatureDomain            string  `json:"signature_domain"`
	PromotionState             string  `json:"promotion_state"`
	AutoMergeEnabled           bool    `json:"auto_merge_enabled"`
	PullOnly                   bool    `json:"pull_only"`
	SpotCheckRateBPS           uint16  `json:"spot_check_rate_bps"`
	MaxConcurrentPerContrib    int     `json:"max_concurrent_leases_per_contributor"`
	MaxLeasesPerWindow         int     `json:"max_leases_per_window"`
	MaxNodesPerContributor     int     `json:"max_nodes_per_contributor"`
	MaxRejectedAttemptsPerTask int     `json:"max_rejected_attempts_per_task"`
	LeaseTTLSeconds            int64   `json:"lease_ttl_seconds"`
	MaxStake                   float64 `json:"max_stake"`
	StakeMultiplierFormula     string  `json:"stake_multiplier_formula"`
	StakeSource                string  `json:"stake_source"`
	MerkleChainID              uint64  `json:"merkle_chain_id"`
	SettlementContract         string  `json:"settlement_contract"`
	MerkleLeafEncodingSchema   string  `json:"merkle_leaf_encoding"`
}

// Options configures UseWithOptions for production overrides and deterministic
// unit/adversarial tests.
type Options struct {
	DB                         *sql.DB
	DataDir                    string
	MemoryOnly                 bool
	Now                        func() time.Time
	LeaseTTL                   time.Duration
	MaxConcurrentLeasesPerNode int // Alias for per-contributor cap for compatibility with tests
	MaxLeasesPerWindow         int
	RateWindow                 time.Duration
	MaxNodesPerContributor     int
	MaxRejectedAttemptsPerTask int
	SpotCheckRateBPS           *uint16
	ChainID                    uint64
	SettlementContract         string
	AllowPlaceholderContract   bool
	PinnedCheckpoints          []PinnedCheckpoint
	Tasks                      []TaskSpec
	LedgerKey                  *mldsa.PrivateKey
	StakeOracle                StakeOracle
}

type noIn struct{}

// HealthOut is returned by GET /v1/rlvr/health.
type HealthOut struct {
	OK        bool   `json:"ok"`
	Subsystem string `json:"subsystem"`
	Status    string `json:"status"`
}

// StatusOut is returned by GET /v1/rlvr/status.
type StatusOut struct {
	OK                   bool               `json:"ok"`
	Status               string             `json:"status"`
	Subsystem            string             `json:"subsystem"`
	ActiveEpochID        uint64             `json:"active_epoch_id"`
	PinnedCheckpoints    []PinnedCheckpoint `json:"pinned_checkpoints"`
	VerifierPolicy       VerifierPolicy     `json:"verifier_policy"`
	ActiveContributors   int64              `json:"active_contributors"`
	VerifiedRollouts     int64              `json:"verified_rollouts"`
	ActiveLeases         int64              `json:"active_leases"`
	SealedEpochs         int64              `json:"sealed_epochs"`
	TaskPoolSize         int                `json:"task_pool_size"`
	StakeOracleMode      string             `json:"stake_oracle_mode"`
	StakeContract        string             `json:"stake_contract"`
	SettlementConfigured bool               `json:"settlement_configured"`
	TotalCreditsWei      string             `json:"total_credits_wei"`
}

// LeaseTaskIn is the request body for POST /v1/rlvr/tasks/lease.
type LeaseTaskIn struct {
	// NodeID uniquely identifies the contributor worker node ("node-" + hex(sha256(pubKey)[:8])).
	NodeID string `json:"node_id" url:"-"`
	// Domain optionally filters the pulled task to math, code, tool, or reasoning.
	Domain string `json:"domain,omitempty" url:"-"`
	// PreferredModelID optionally selects a specific pinned checkpoint model_id.
	PreferredModelID string `json:"preferred_model_id,omitempty" url:"-"`
	// WalletAddress optionally binds a non-zero 20-byte 0x-prefixed EVM address for PoAI Merkle claims.
	WalletAddress string `json:"wallet_address,omitempty" url:"-"`
}

// LeaseTaskOut is returned by POST /v1/rlvr/tasks/lease.
type LeaseTaskOut struct {
	LeaseID        string `json:"lease_id"`
	TaskID         string `json:"task_id"`
	Domain         string `json:"domain"`
	Prompt         string `json:"prompt"`
	PinnedModelID  string `json:"pinned_model_id"`
	PinnedModelSHA string `json:"pinned_model_sha"`
	EpochID        uint64 `json:"epoch_id"`
	IssuedAt       string `json:"issued_at"`
	ExpiresAt      string `json:"expires_at"`
	SigningDomain  string `json:"signing_domain"`
}

// SubmitRolloutIn is the request body for POST /v1/rlvr/tasks/submit.
type SubmitRolloutIn struct {
	// LeaseID is the active lease issued by POST /v1/rlvr/tasks/lease.
	LeaseID string `json:"lease_id" url:"-"`
	// NodeID must match the lease's node_id and equal "node-" + hex(sha256(pubKey)[:8]).
	NodeID string `json:"node_id" url:"-"`
	// PublicKeyB64 is the standard base64-encoded 1952-byte FIPS 204 ML-DSA-65 public key.
	PublicKeyB64 string `json:"public_key_b64" url:"-"`
	// SignatureAlg must be "ML-DSA-65".
	SignatureAlg string `json:"signature_alg" url:"-"`
	// SignatureB64 is the standard base64-encoded 3309-byte FIPS 204 ML-DSA-65 signature.
	SignatureB64 string `json:"signature_b64" url:"-"`
	// ModelSHA must exactly match the lease's pinned_model_sha (64 hex chars).
	ModelSHA string `json:"model_sha" url:"-"`
	// ReasoningTrace is the contributor's chain-of-thought rollout trace.
	ReasoningTrace string `json:"reasoning_trace" url:"-"`
	// FinalAnswer is the final answer checked deterministically by the server verifier.
	FinalAnswer string `json:"final_answer" url:"-"`
	// VerifierWitness is the deterministic witness payload ("sha256:<64-hex>" or JSON object).
	VerifierWitness string `json:"verifier_witness" url:"-"`
	// StakeAmount is ignored for reward issuance; server-side StakeOracle determines effective stake.
	StakeAmount float64 `json:"stake_amount,omitempty" url:"-"`
	// WalletAddress is the optional non-zero 20-byte 0x EVM recipient committed in the v2 signature.
	WalletAddress string `json:"wallet_address,omitempty" url:"-"`
}

// SubmitRolloutOut is returned by POST /v1/rlvr/tasks/submit when a rollout is
// verified and quarantined.
type SubmitRolloutOut struct {
	RolloutID         string  `json:"rollout_id"`
	LeaseID           string  `json:"lease_id"`
	TaskID            string  `json:"task_id"`
	EpochID           uint64  `json:"epoch_id"`
	Verified          bool    `json:"verified"`
	PromotionState    string  `json:"promotion_state"`
	SpotCheckRequired bool    `json:"spot_check_required"`
	SpotCheckSeed     string  `json:"spot_check_seed"`
	ReceiptDigest     string  `json:"receipt_digest"`
	WitnessSHA256     string  `json:"witness_sha256"`
	RecipientAddress  string  `json:"recipient_address"`
	StakeEffective    float64 `json:"stake_effective"`
	StakeMultiplier   float64 `json:"stake_multiplier"`
	CreditAwardedWei  string  `json:"credit_awarded_wei"`
	VerifiedAt        string  `json:"verified_at"`
}

// EpochCreditBreakdown reports a contributor's PoAI credit within one epoch.
type EpochCreditBreakdown struct {
	EpochID          uint64 `json:"epoch_id"`
	Status           string `json:"status"`
	RecipientAddress string `json:"recipient_address"`
	VerifiedRollouts int64  `json:"verified_rollouts"`
	CreditWei        string `json:"credit_wei"`
	MerkleRoot       string `json:"merkle_root,omitempty"`
}

// CreditsOut is returned by GET /v1/rlvr/credits.
type CreditsOut struct {
	ContributorID        string                 `json:"contributor_id"`
	OrgID                string                 `json:"org_id"`
	RecipientAddress     string                 `json:"recipient_address"`
	TotalCreditWei       string                 `json:"total_credit_wei"`
	PendingCreditWei     string                 `json:"pending_credit_wei"`
	FinalizedCreditWei   string                 `json:"finalized_credit_wei"`
	VerifiedRolloutCount int64                  `json:"verified_rollout_count"`
	SpotCheckedCount     int64                  `json:"spot_checked_count"`
	Epochs               []EpochCreditBreakdown `json:"epochs"`
	SignedAt             string                 `json:"signed_at"`
	SignatureAlg         string                 `json:"signature_alg"`
	SignatureDomain      string                 `json:"signature_domain"`
	LedgerPublicKeyB64   string                 `json:"ledger_public_key_b64"`
	LedgerSignatureB64   string                 `json:"ledger_signature_b64"`
}

// EpochSummary describes one PoAI accounting epoch.
type EpochSummary struct {
	EpochID             uint64 `json:"epoch_id"`
	Status              string `json:"status"`
	ChainID             uint64 `json:"chain_id"`
	ContractPlaceholder string `json:"contract_placeholder"`
	MerkleRoot          string `json:"merkle_root,omitempty"`
	LeafCount           int64  `json:"leaf_count"`
	TotalCreditWei      string `json:"total_credit_wei"`
	OpenedAt            string `json:"opened_at"`
	SealedAt            string `json:"sealed_at,omitempty"`
}

// EpochsOut is returned by GET /v1/rlvr/epochs.
type EpochsOut struct {
	ActiveEpochID uint64         `json:"active_epoch_id"`
	Data          []EpochSummary `json:"data"`
	Total         int            `json:"total"`
}

// EpochProofIn binds path and query parameters for GET /v1/rlvr/epochs/:id/proof.
type EpochProofIn struct {
	// ID is the numeric epoch ID (0 or positive integer).
	ID string `json:"id" path:"id"`
	// Recipient is an optional non-zero 0x-prefixed 20-byte EVM address to look up in the sealed epoch.
	Recipient string `json:"recipient,omitempty" query:"recipient"`
}

// EpochProofOut is returned by GET /v1/rlvr/epochs/:id/proof.
type EpochProofOut struct {
	EpochID             uint64   `json:"epoch_id"`
	ChainID             uint64   `json:"chain_id"`
	ContractPlaceholder string   `json:"contract_placeholder"`
	RecipientAddress    string   `json:"recipient_address"`
	AmountWei           string   `json:"amount_wei"`
	LeafIndex           int      `json:"leaf_index"`
	Leaf                string   `json:"leaf"`
	Proof               []string `json:"proof"`
	Root                string   `json:"root"`
}

// SealEpochOut is returned by POST /v1/rlvr/epochs/seal.
type SealEpochOut struct {
	SealedEpoch EpochSummary `json:"sealed_epoch"`
	NextEpochID uint64       `json:"next_epoch_id"`
}
