package network

// community.go — Zen 8 Open Network zero-trust community compute endpoints and
// on-chain Stake-for-SI / Slashing settlement outbox under /v1/network and
// /v1/admin/network (HIP-0139).
//
// Composes directly onto apps/entitlement's 48h >99% availability / UTC D+1
// cohort state machine, Two-Path "zen8-beta" gate, concave log1p Stake-for-SI
// weighting, 10-25% Byzantine slashing, and zero-trust typed task pull-queue
// (CommunityScheduler), backed by durable SQL persistence (community_store.go).
//
// Security:
//   - All /v1/network community endpoints require a validated principal
//     (principal.Acting, which enforces principal.ValidatedFrom + validated org).
//   - Node ownership is strictly isolated by org: a non-SuperAdmin caller can
//     only register nodes for its own org, heartbeat/lease/submit for nodes
//     belonging to its own org, and list settlements for its own org (403
//     otherwise).
//   - POST /v1/network/tasks/enqueue and POST /v1/admin/network/settlements/ack
//     require platform SuperAdmin authority (principal.SuperFrom).

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/entitlement"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	ackSettlementAction = "network.settlements.ack"
	maxHeartbeatBatch   = 4096
)

// ---- Wire Types (every field documented for zipdoc / OpenAPI / MCP) ----

// CommunityHeartbeatSample is one signed device availability heartbeat submitted
// for 48-hour >99% availability and UTC D+1 cohort qualification accounting.
type CommunityHeartbeatSample struct {
	// DeviceID is the registered community node identifier reporting this heartbeat.
	DeviceID string `json:"device_id"`
	// Timestamp is the UTC timestamp when the heartbeat was emitted.
	Timestamp time.Time `json:"timestamp"`
	// OptedIn reports whether the device remained actively opted into the network
	// compute cohort at Timestamp.
	OptedIn bool `json:"opted_in"`
	// Idle reports whether the device was idle and available for community tasks.
	Idle bool `json:"idle"`
	// Signed indicates whether the heartbeat carried a verified device signature.
	Signed bool `json:"signed"`
}

// CommunityNodeRegisterIn registers or updates a contributor device's public
// compute profile on the Zen 8 Open Network.
type CommunityNodeRegisterIn struct {
	// DeviceID is the unique identifier for the contributor device.
	DeviceID string `json:"device_id"`
	// OrgID optionally names the owning organization; non-SuperAdmin callers are
	// strictly bound to their validated organization (cross-org requests are 403).
	OrgID string `json:"org_id,omitempty"`
	// OwnerSubject optionally identifies the IAM subject owning the device;
	// defaults to the caller's validated IAM subject.
	OwnerSubject string `json:"owner_subject,omitempty"`
	// ShareScope declares the device's sharing scope and MUST equal "network".
	ShareScope string `json:"share_scope"`
	// PublicKey is the device's 1952-byte FIPS 204 ML-DSA-65 public key encoded
	// as base64url or base64, used to verify hanzo-receipt-v1 work receipts.
	PublicKey string `json:"public_key"`
	// Backend is the device's compute backend: metal, cuda, rocm, wgpu,
	// ios-metal, or cpu.
	Backend string `json:"backend"`
	// MemoryGB is the device's available accelerator or host memory in gigabytes,
	// used to deterministically classify its hardware tier.
	MemoryGB int `json:"memory_gb"`
	// OptedIn records explicit contributor opt-in to the community compute pool.
	OptedIn bool `json:"opted_in"`
	// ConsentSigned records that the contributor signed the network consent terms.
	ConsentSigned bool `json:"consent_signed"`
	// BaseComputeScore is the device's baseline verified compute score weight
	// (>= 0; zero or negative compute always yields 0 SI credit).
	BaseComputeScore float64 `json:"base_compute_score,omitempty"`
	// StakeAmount is the contributor's staked token amount (>= 0) applied to the
	// concave log1p Stake-for-SI multiplier (capped at +150%).
	StakeAmount float64 `json:"stake_amount,omitempty"`
	// ChainID selects the target L1 settlement chain: 36963 (Hanzo L1, default)
	// or 96369 (Lux Mainnet).
	ChainID int64 `json:"chain_id,omitempty"`
	// Heartbeats optionally supplies initial signed heartbeat samples for the
	// newly registered device.
	Heartbeats []CommunityHeartbeatSample `json:"heartbeats,omitempty"`
	// TeeTier optionally declares the node's hardware confidential-computing tier:
	// confidential-tee-io, confidential-cc, confidential-cpu, public, or unattested.
	TeeTier string `json:"tee_tier,omitempty"`
	// AttestationReady optionally reports whether the node holds a verified
	// hardware attestation quote ready for confidential workloads.
	AttestationReady bool `json:"attestation_ready,omitempty"`
	// CompositeAttestationRoot optionally carries the 64-hex (32-byte) composite
	// hardware attestation root per LP-5626.
	CompositeAttestationRoot string `json:"composite_attestation_root,omitempty"`
	// WorkloadClasses optionally lists supported workload classes (e.g.
	// confidential_inference, tee_training, tier0_edge).
	WorkloadClasses []string `json:"workload_classes,omitempty"`
	// WorkloadTier optionally declares the node's workload eligibility tier:
	// oss-free (default for community nodes), org, paid, or production.
	// Non-admin callers are restricted to oss-free community workloads.
	WorkloadTier string `json:"workload_tier,omitempty"`
	// NodeRole optionally declares the node's operational role: compute, oss,
	// validator, or hanzod. Roles validator and hanzod are restricted strictly
	// to admin org owners.
	NodeRole string `json:"node_role,omitempty"`
	// Network optionally declares the target network: oss, mainnet, testnet, or
	// devnet. Production networks (mainnet, testnet, devnet) are restricted
	// strictly to admin org owners.
	Network string `json:"network,omitempty"`
}

// CommunityNodeView is the registered contributor node profile and current
// qualification state returned by POST /v1/network/nodes/register.
type CommunityNodeView struct {
	// DeviceID is the unique identifier of the registered contributor device.
	DeviceID string `json:"device_id"`
	// OrgID is the validated organization owning this device registration.
	OrgID string `json:"org_id"`
	// OwnerSubject is the IAM subject owning this contributor device.
	OwnerSubject string `json:"owner_subject"`
	// ShareScope is the validated sharing scope ("network").
	ShareScope string `json:"share_scope"`
	// PublicKey is the device's FIPS 204 ML-DSA-65 public key.
	PublicKey string `json:"public_key"`
	// Backend is the normalized compute backend (metal, cuda, rocm, wgpu,
	// ios-metal, or cpu).
	Backend string `json:"backend"`
	// MemoryGB is the device's declared memory capacity in gigabytes.
	MemoryGB int `json:"memory_gb"`
	// Tier is the deterministically classified hardware tier: tier0_edge,
	// tier1_cpu, tier2_gpu, or tier3_high_vram.
	Tier string `json:"tier"`
	// ChainID is the target L1 settlement chain (36963 Hanzo L1 or 96369 Lux).
	ChainID int64 `json:"chain_id"`
	// OptedIn reports whether the device is currently opted into the cohort.
	OptedIn bool `json:"opted_in"`
	// ConsentSigned reports whether signed contributor consent is recorded.
	ConsentSigned bool `json:"consent_signed"`
	// BaseComputeScore is the device's baseline compute weight.
	BaseComputeScore float64 `json:"base_compute_score"`
	// StakeAmount is the device's staked amount used for the Stake-for-SI boost.
	StakeAmount float64 `json:"stake_amount"`
	// Slashed reports whether this device has been slashed for a Byzantine fault.
	Slashed bool `json:"slashed"`
	// State is the server-authoritative 48h cohort lifecycle state.
	State string `json:"state"`
	// Stage is the numeric lifecycle stage (0=inactive, 1=24h qualify,
	// 2=24h committed epoch, 3=48h+ active credited).
	Stage int `json:"stage"`
	// Zen8BetaUnlocked reports whether this device currently unlocks "zen8-beta".
	Zen8BetaUnlocked bool `json:"zen8_beta_unlocked"`
	// TeeTier classifies the node's hardware confidential-computing attestation
	// tier: confidential-tee-io, confidential-cc, confidential-cpu, public, or
	// unattested.
	TeeTier string `json:"tee_tier,omitempty"`
	// AttestationReady reports whether the node holds a verified hardware
	// attestation quote ready for confidential workloads.
	AttestationReady bool `json:"attestation_ready,omitempty"`
	// CompositeAttestationRoot is the 64-hex (32-byte) composite hardware
	// attestation root per LP-5626.
	CompositeAttestationRoot string `json:"composite_attestation_root,omitempty"`
	// WorkloadClasses lists supported workload classes advertised by the node.
	WorkloadClasses []string `json:"workload_classes,omitempty"`
	// WorkloadTier records the enforced community workload tier policy
	// (oss-free for community contributor nodes).
	WorkloadTier string `json:"workload_tier,omitempty"`
	// NodeRole records the node's operational role when specified.
	NodeRole string `json:"node_role,omitempty"`
	// Network records the node's target network when specified.
	Network string `json:"network,omitempty"`
}

// CommunityNodeEvaluation is the server-authoritative evaluation of one
// contributor device under the 48h >99% availability and UTC D+1 cohort rules.
type CommunityNodeEvaluation struct {
	// DeviceID is the evaluated contributor device identifier.
	DeviceID string `json:"device_id"`
	// State is the current contributor state (opted_out, qualifying_24h,
	// eligible_next_day, committed_epoch, active_credited, epoch_forfeited,
	// suspended, or slashed).
	State string `json:"state"`
	// Stage is the numeric qualification stage (0..3).
	Stage int `json:"stage"`
	// ContinuousUptimeSeconds is the device's measured continuous opted-in span in seconds.
	ContinuousUptimeSeconds int64 `json:"continuous_uptime_seconds"`
	// Stage1AvailabilityRatio is the measured availability ratio over the 24h Stage-1 window.
	Stage1AvailabilityRatio float64 `json:"stage1_availability_ratio"`
	// EpochAvailabilityRatio is the measured availability ratio over the active or
	// most recently closed UTC committed epoch, when applicable.
	EpochAvailabilityRatio *float64 `json:"epoch_availability_ratio,omitempty"`
	// MaxObservedGapSeconds is the largest heartbeat gap observed in seconds.
	MaxObservedGapSeconds int64 `json:"max_observed_gap_seconds"`
	// ValidHeartbeatCount is the number of valid signed heartbeats accepted.
	ValidHeartbeatCount int `json:"valid_heartbeat_count"`
	// RejectedHeartbeatCount is the number of unsigned, mismatched, or future-skewed heartbeats ignored.
	RejectedHeartbeatCount int `json:"rejected_heartbeat_count"`
	// QualifiedAt is the UTC timestamp when Stage 1 (24h >99%) first passed.
	QualifiedAt *time.Time `json:"qualified_at,omitempty"`
	// EarliestCohortDate is the strict UTC D+1 cohort date (YYYY-MM-DD) unlocked by Stage 1.
	EarliestCohortDate string `json:"earliest_cohort_date,omitempty"`
	// CompletedCommittedEpochs lists completed 24h UTC epochs (YYYY-MM-DD) with
	// >99% availability and verified signed work receipts.
	CompletedCommittedEpochs []string `json:"completed_committed_epochs,omitempty"`
	// VerifiedEpochReceipts is the verified signed work receipt count for the latest closed epoch.
	VerifiedEpochReceipts int `json:"verified_epoch_receipts"`
	// CreditEarned is the earned SI credit for the active credited state (0 until 48h complete).
	CreditEarned float64 `json:"credit_earned"`
	// SIWeight is the effective Stake-for-SI priority weight (0 if compute=0 or availability<=99%).
	SIWeight float64 `json:"si_weight"`
	// Zen8BetaUnlocked reports whether the device satisfies Path B for "zen8-beta".
	Zen8BetaUnlocked bool `json:"zen8_beta_unlocked"`
	// EpochForfeited reports whether the most recently closed committed epoch forfeited credit.
	EpochForfeited bool `json:"epoch_forfeited"`
	// Reason is a deterministic machine-readable explanation of the evaluated state.
	Reason string `json:"reason"`
}

// CommunityHeartbeatBatchIn submits one or more signed device heartbeats to
// advance 48h >99% availability and UTC D+1 cohort evaluation.
type CommunityHeartbeatBatchIn struct {
	// Heartbeats is the non-empty batch of signed device heartbeats (max 4096).
	Heartbeats []CommunityHeartbeatSample `json:"heartbeats"`
}

// CommunityHeartbeatOut reports recorded heartbeats, updated evaluations, and
// any newly emitted epoch_credit settlement records.
type CommunityHeartbeatOut struct {
	// Recorded is the number of heartbeats durably persisted.
	Recorded int `json:"recorded"`
	// Evaluations lists the updated 48h cohort evaluation for each affected device.
	Evaluations []CommunityNodeEvaluation `json:"evaluations"`
	// Settlements lists any immutable epoch_credit outbox records newly enqueued
	// when a committed 24h UTC epoch closed at >99% availability.
	Settlements []NetworkSettlementView `json:"settlements,omitempty"`
}

// CommunityTaskEnqueueIn enqueues one sandboxed typed compute task onto the
// Zen 8 Open Network pull-queue. SuperAdmin only.
type CommunityTaskEnqueueIn struct {
	// TaskID is the unique identifier for this queued task.
	TaskID string `json:"task_id"`
	// Kind is one of the five permitted typed workload classes: inference_shard,
	// verifier_eval, lora_step, data_synthesis, or hmem_embed. Shell/exec and
	// blind_holdout kinds are unconditionally rejected.
	Kind string `json:"kind"`
	// ModelID identifies the target model artifact for the task.
	ModelID string `json:"model_id"`
	// ModelParamsB is the model parameter count in billions, enforced against
	// device tier limits (Tier 0 Edge never receives 35B tasks).
	ModelParamsB float64 `json:"model_params_b"`
	// RequiredMemoryGB is the minimum device memory in gigabytes required to run the task.
	RequiredMemoryGB int `json:"required_memory_gb,omitempty"`
	// MinTier optionally constrains assignment to at least the named device tier.
	MinTier string `json:"min_tier,omitempty"`
	// AllowedBackends optionally restricts execution to specific compute backends.
	AllowedBackends []string `json:"allowed_backends,omitempty"`
	// RequiresFullPrecision marks tasks requiring BF16/F16 precision (Tier 3 only).
	RequiresFullPrecision bool `json:"requires_full_precision,omitempty"`
	// ConsolidationShard marks full 35B consolidation shards (Tier 3 only).
	ConsolidationShard bool `json:"consolidation_shard,omitempty"`
	// OrthogonalComposition marks orthogonal adapter composition tasks (Tier 3 only).
	OrthogonalComposition bool `json:"orthogonal_composition,omitempty"`
	// BlindHoldout MUST be false; blind holdout tasks are strictly forbidden on
	// community nodes and rejected fail-closed with 403.
	BlindHoldout bool `json:"blind_holdout,omitempty"`
	// PayloadHash is the content-addressed digest of the task input payload.
	PayloadHash string `json:"payload_hash"`
	// MaxFrobeniusNorm optionally overrides the maximum allowed update Frobenius norm.
	MaxFrobeniusNorm float64 `json:"max_frobenius_norm,omitempty"`
	// MinCosineSimilarity optionally overrides the minimum allowed cosine similarity.
	MinCosineSimilarity float64 `json:"min_cosine_similarity,omitempty"`
	// MinVerifierPassRate optionally overrides the minimum verifier pass rate.
	MinVerifierPassRate float64 `json:"min_verifier_pass_rate,omitempty"`
	// Priority sets higher-first scheduling priority (FIFO within equal priority).
	Priority int `json:"priority,omitempty"`
}

// CommunityTaskView summarizes a queued typed community task.
type CommunityTaskView struct {
	// TaskID is the unique task identifier.
	TaskID string `json:"task_id"`
	// Kind is the normalized typed workload class.
	Kind string `json:"kind"`
	// ModelID identifies the task's model artifact.
	ModelID string `json:"model_id"`
	// ModelParamsB is the model parameter count in billions.
	ModelParamsB float64 `json:"model_params_b"`
	// RequiredMemoryGB is the minimum required device memory in gigabytes.
	RequiredMemoryGB int `json:"required_memory_gb,omitempty"`
	// MinTier is the optional minimum device tier.
	MinTier string `json:"min_tier,omitempty"`
	// PayloadHash is the content-addressed digest of the task input payload.
	PayloadHash string `json:"payload_hash"`
	// Priority is the task's scheduling priority.
	Priority int `json:"priority"`
	// Status is the current queue state ("queued").
	Status string `json:"status"`
}

// CommunityTaskLeaseIn requests a time-bounded, nonce-bound typed task lease
// for a registered community device owned by the caller's organization.
type CommunityTaskLeaseIn struct {
	// DeviceID is the registered contributor device requesting a task lease.
	DeviceID string `json:"device_id"`
	// ShareScope optionally reiterates the device's sharing scope (must be "network" if set).
	ShareScope string `json:"share_scope,omitempty"`
	// Backend optionally asserts the compute backend (must match the registered device).
	Backend string `json:"backend,omitempty"`
}

// CommunityTaskLeaseView is an active, nonce-bound typed task assignment issued
// to a qualified contributor device.
type CommunityTaskLeaseView struct {
	// LeaseID is the unique lease identifier (`clse_<hex>`).
	LeaseID string `json:"lease_id"`
	// TaskID is the leased task identifier.
	TaskID string `json:"task_id"`
	// TaskKind is the typed workload class of the leased task.
	TaskKind string `json:"task_kind"`
	// DeviceID is the contributor device holding this lease.
	DeviceID string `json:"device_id"`
	// EpochDate is the UTC epoch date (YYYY-MM-DD) associated with this lease.
	EpochDate string `json:"epoch_date"`
	// Tier is the hardware tier of the leasing device.
	Tier string `json:"tier"`
	// Backend is the compute backend of the leasing device.
	Backend string `json:"backend"`
	// ModelID is the model artifact identifier for the leased task.
	ModelID string `json:"model_id"`
	// ModelParamsB is the model parameter count in billions.
	ModelParamsB float64 `json:"model_params_b"`
	// PayloadHash is the content-addressed digest of the task payload.
	PayloadHash string `json:"payload_hash"`
	// RequiresFullPrecision indicates whether BF16/F16 precision is required.
	RequiresFullPrecision bool `json:"requires_full_precision,omitempty"`
	// ConsolidationShard indicates whether this is a consolidation shard.
	ConsolidationShard bool `json:"consolidation_shard,omitempty"`
	// OrthogonalComposition indicates whether this is an orthogonal composition task.
	OrthogonalComposition bool `json:"orthogonal_composition,omitempty"`
	// Nonce is the single-use anti-replay nonce that must be signed into the receipt.
	Nonce string `json:"nonce"`
	// IssuedAt is the UTC timestamp when the lease was issued.
	IssuedAt time.Time `json:"issued_at"`
	// ExpiresAt is the UTC deadline by which the signed receipt must be submitted.
	ExpiresAt time.Time `json:"expires_at"`
}

// CommunityReceiptPayloadIn is the canonical signed payload covered by the
// device's FIPS 204 ML-DSA-65 hanzo-receipt-v1 signature.
type CommunityReceiptPayloadIn struct {
	// LeaseID is the active lease identifier being fulfilled.
	LeaseID string `json:"lease_id"`
	// TaskID is the leased task identifier.
	TaskID string `json:"task_id"`
	// TaskKind is the typed workload class of the leased task.
	TaskKind string `json:"task_kind"`
	// DeviceID is the contributor device submitting this receipt.
	DeviceID string `json:"device_id"`
	// EpochDate is the UTC epoch date (YYYY-MM-DD) from the issued lease.
	EpochDate string `json:"epoch_date"`
	// Nonce is the single-use anti-replay nonce from the issued lease.
	Nonce string `json:"nonce"`
	// OutputDigest is the content-addressed digest of the computed task output.
	OutputDigest string `json:"output_digest"`
	// VerifierPassed reports whether the deterministic verifier passed.
	VerifierPassed bool `json:"verifier_passed"`
	// VerifierPassRate is the fraction of deterministic verifier checks passed (0..1).
	VerifierPassRate float64 `json:"verifier_pass_rate"`
	// FrobeniusNorm is the claimed Frobenius norm of the produced gradient/update.
	FrobeniusNorm float64 `json:"frobenius_norm"`
	// CosineSimilarity is the cosine similarity against the reference direction (-1..1).
	CosineSimilarity float64 `json:"cosine_similarity"`
	// IssuedAt is the UTC timestamp when the device signed the receipt.
	IssuedAt time.Time `json:"issued_at"`
}

// CommunityTaskSubmitIn submits a FIPS 204 ML-DSA-65 signed work receipt
// for an active task lease.
type CommunityTaskSubmitIn struct {
	// ReceiptID is the canonical receipt identifier `rcpt-<sha256[:16]>`.
	ReceiptID string `json:"receipt_id"`
	// Payload is the canonical receipt structure signed by the device's ML-DSA-65 key.
	Payload CommunityReceiptPayloadIn `json:"payload"`
	// Signature is the base64url/base64 FIPS 204 ML-DSA-65 signature over
	// "hanzo-receipt-v1:" + sha256(canonical(Payload)).
	Signature string `json:"signature"`
	// ObservedFrobeniusNorm optionally carries an independent verifier norm
	// measurement to detect norm spoofing.
	ObservedFrobeniusNorm *float64 `json:"observed_frobenius_norm,omitempty"`
	// ChainID optionally overrides the target settlement chain (36963 or 96369).
	ChainID int64 `json:"chain_id,omitempty"`
}

// CommunitySlashDecisionView summarizes the deterministic Byzantine slashing
// consequence applied to a fraudulent or tampered receipt submission.
type CommunitySlashDecisionView struct {
	// Reason is the deterministic Byzantine violation category.
	Reason string `json:"reason"`
	// NewState is the resulting node state ("slashed").
	NewState string `json:"new_state"`
	// EpochCreditForfeited reports that epoch compute credit was forfeited.
	EpochCreditForfeited bool `json:"epoch_credit_forfeited"`
	// Zen8BetaRevoked reports that "zen8-beta" entitlement was revoked.
	Zen8BetaRevoked bool `json:"zen8_beta_revoked"`
	// RevokedProduct is the revoked entitlement product slug ("zen8-beta").
	RevokedProduct string `json:"revoked_product"`
	// StakeQuarantined reports that the contributor's stake is quarantined for slashing.
	StakeQuarantined bool `json:"stake_quarantined"`
	// SlashBPS is the deterministic slash penalty in basis points (1000=10%, 2500=25%).
	SlashBPS int `json:"slash_bps"`
	// SlashFraction is the decimal slash fraction (0.10 or 0.25).
	SlashFraction float64 `json:"slash_fraction"`
	// SlashedAmount is the exact stake amount slashed for this violation.
	SlashedAmount float64 `json:"slashed_amount"`
	// FaultProofSHA256 is the 64-hex SHA-256 commitment to the verifiable
	// cryptographic fault evidence supporting this slash.
	FaultProofSHA256 string `json:"fault_proof_sha256"`
}

// CommunityTaskSubmitOut is the server-authoritative outcome of submitting a
// signed community work receipt.
type CommunityTaskSubmitOut struct {
	// Accepted is true when the receipt signature, nonce, lease, and bounds all passed.
	Accepted bool `json:"accepted"`
	// Slashed is true when a Byzantine violation triggered deterministic slashing.
	Slashed bool `json:"slashed"`
	// ReceiptID is the canonical receipt identifier (`rcpt-<sha256[:16]>`).
	ReceiptID string `json:"receipt_id"`
	// ReceiptSHA256 is the full 64-hex-character SHA-256 digest of the canonical receipt payload.
	ReceiptSHA256 string `json:"receipt_sha256"`
	// Evaluation is the updated 48h cohort evaluation for the submitting device.
	Evaluation CommunityNodeEvaluation `json:"evaluation"`
	// Zen8BetaUnlocked reports whether this device currently unlocks "zen8-beta".
	Zen8BetaUnlocked bool `json:"zen8_beta_unlocked"`
	// SIWeight is the contributor's computed Stake-for-SI weight.
	SIWeight float64 `json:"si_weight"`
	// CreditEarned is the SI credit earned on this evaluation.
	CreditEarned float64 `json:"credit_earned"`
	// StakeMultiplier is the concave log1p Stake-for-SI boost applied (0.0 .. +1.50).
	StakeMultiplier float64 `json:"stake_multiplier"`
	// SlashDecision is populated when a Byzantine violation slashed the device.
	SlashDecision *CommunitySlashDecisionView `json:"slash_decision,omitempty"`
	// Settlement is the immutable on-chain outbox record enqueued for this
	// submission (kind "epoch_credit" when credited, or "slash" when slashed).
	Settlement *NetworkSettlementView `json:"settlement,omitempty"`
}

// CommunityCohortBucket summarizes live contributor counts within one device
// tier or compute backend.
type CommunityCohortBucket struct {
	// Total is the total number of network-scoped nodes in this bucket.
	Total int `json:"total"`
	// Qualifying is the count of nodes in Stage 1 (0h..24h) qualification.
	Qualifying int `json:"qualifying"`
	// ScheduledDPlus1 is the count of nodes locked into or running their UTC D+1 cohort.
	ScheduledDPlus1 int `json:"scheduled_d_plus_1"`
	// EligibleNextDay is the count of nodes that passed Stage 1 and await UTC D+1 start.
	EligibleNextDay int `json:"eligible_next_day"`
	// CommittedEpoch is the count of nodes currently executing their 24h UTC committed epoch.
	CommittedEpoch int `json:"committed_epoch"`
	// ActiveCredited is the count of 48h-verified active credited nodes.
	ActiveCredited int `json:"active_credited"`
	// EpochForfeited is the count of nodes whose latest committed epoch forfeited credit.
	EpochForfeited int `json:"epoch_forfeited"`
	// Suspended is the count of nodes suspended for strikes or reboot grace timeout.
	Suspended int `json:"suspended"`
	// Slashed is the count of nodes permanently slashed for Byzantine violations.
	Slashed int `json:"slashed"`
	// OptedOut is the count of nodes currently opted out or lacking signed consent.
	OptedOut int `json:"opted_out"`
}

// CommunityCohortView is the live Zen 8 Open Network cohort summary returned by
// GET /v1/network/cohort.
type CommunityCohortView struct {
	// Timestamp is the UTC timestamp when this cohort snapshot was computed.
	Timestamp time.Time `json:"timestamp"`
	// TotalNodes is the total number of registered network-scoped community nodes.
	TotalNodes int `json:"total_nodes"`
	// Qualifying is the count of nodes currently in Stage 1 (0h..24h).
	Qualifying int `json:"qualifying"`
	// ScheduledDPlus1 is the count of nodes scheduled for or executing a UTC D+1 cohort.
	ScheduledDPlus1 int `json:"scheduled_d_plus_1"`
	// EligibleNextDay is the count of nodes awaiting UTC D+1 cohort open.
	EligibleNextDay int `json:"eligible_next_day"`
	// CommittedEpoch is the count of nodes executing a committed 24h UTC epoch.
	CommittedEpoch int `json:"committed_epoch"`
	// ActiveCredited is the count of 48h-verified active credited nodes.
	ActiveCredited int `json:"active_credited"`
	// EpochForfeited is the count of nodes that forfeited their latest committed epoch.
	EpochForfeited int `json:"epoch_forfeited"`
	// Suspended is the count of suspended nodes.
	Suspended int `json:"suspended"`
	// Slashed is the count of slashed nodes.
	Slashed int `json:"slashed"`
	// OptedOut is the count of opted-out nodes.
	OptedOut int `json:"opted_out"`
	// ByTier breaks down live cohort counts by device tier.
	ByTier map[string]CommunityCohortBucket `json:"by_tier"`
	// ByBackend breaks down live cohort counts by compute backend.
	ByBackend map[string]CommunityCohortBucket `json:"by_backend"`
	// ByTeeTier breaks down live cohort counts by hardware confidential-computing
	// attestation tier (confidential-tee-io, confidential-cc, confidential-cpu,
	// public, unattested).
	ByTeeTier map[string]CommunityCohortBucket `json:"by_tee_tier,omitempty"`
	// PendingTasks is the count of queued typed tasks awaiting lease.
	PendingTasks int `json:"pending_tasks"`
	// ActiveLeases is the count of non-expired active task leases.
	ActiveLeases int `json:"active_leases"`
	// CompletedTasks is the count of verified completed tasks.
	CompletedTasks int `json:"completed_tasks"`
	// SlashEvents is the total count of recorded Byzantine slash events.
	SlashEvents int `json:"slash_events"`
}

// NetworkSettlementQuery filters GET /v1/network/settlements.
type NetworkSettlementQuery struct {
	// OrgID optionally filters by organization; only honored for SuperAdmins
	// (non-SuperAdmins always see only their own organization and receive 403 if
	// naming another org).
	OrgID string `json:"org_id,omitempty"`
	// Status optionally filters by settlement status: "pending" or "settled".
	Status string `json:"status,omitempty"`
	// Kind optionally filters by settlement kind: "epoch_credit" or "slash".
	Kind string `json:"kind,omitempty"`
	// Limit bounds the maximum number of records returned (default 100, max 500).
	Limit int `json:"limit,omitempty"`
}

// NetworkSettlementView is one immutable Stake-for-SI credit or Byzantine
// slashing settlement record in the on-chain relay outbox.
type NetworkSettlementView struct {
	// SettlementID is the deterministic immutable settlement identifier (`stl-<sha256[:16]>`).
	SettlementID string `json:"settlement_id"`
	// Kind is the settlement type: "epoch_credit" or "slash".
	Kind string `json:"kind"`
	// OrgID is the organization owning the settled contributor node.
	OrgID string `json:"org_id"`
	// OwnerSubject is the IAM subject owning the settled contributor node.
	OwnerSubject string `json:"owner_subject,omitempty"`
	// DeviceID is the contributor device identifier.
	DeviceID string `json:"device_id"`
	// TaskID is the associated task identifier, when applicable.
	TaskID string `json:"task_id,omitempty"`
	// LeaseID is the associated lease identifier, when applicable.
	LeaseID string `json:"lease_id,omitempty"`
	// EpochDate is the UTC epoch date (YYYY-MM-DD) for this settlement.
	EpochDate string `json:"epoch_date,omitempty"`
	// ChainID is the target EVM settlement chain (36963 Hanzo L1 or 96369 Lux).
	ChainID int64 `json:"chain_id"`
	// SICredit is the earned Stake-for-SI compute credit (0 for slash records).
	SICredit float64 `json:"si_credit"`
	// BaseCompute is the baseline compute score used to derive SICredit.
	BaseCompute float64 `json:"base_compute,omitempty"`
	// Availability is the measured >99% availability ratio used to derive SICredit.
	Availability float64 `json:"availability,omitempty"`
	// StakeAmount is the contributor stake amount observed at settlement time.
	StakeAmount float64 `json:"stake_amount,omitempty"`
	// StakeMultiplier is the concave log1p Stake-for-SI multiplier applied (0..1.50).
	StakeMultiplier float64 `json:"stake_multiplier,omitempty"`
	// SlashBPS is the deterministic Byzantine slash penalty in basis points (1000..2500).
	SlashBPS int `json:"slash_bps"`
	// SlashedAmount is the exact stake amount slashed (0 for epoch_credit records).
	SlashedAmount float64 `json:"slashed_amount,omitempty"`
	// SlashReason is the deterministic Byzantine violation category for slash records.
	SlashReason string `json:"slash_reason,omitempty"`
	// FaultProofSHA256 is the 64-hex SHA-256 commitment to verifiable
	// cryptographic fault evidence (required for all slash records).
	FaultProofSHA256 string `json:"fault_proof_sha256,omitempty"`
	// ReceiptID is the canonical work receipt identifier (`rcpt-<sha256[:16]>`).
	ReceiptID string `json:"receipt_id,omitempty"`
	// ReceiptSHA256 is the full 64-hex-character SHA-256 digest of the canonical receipt payload.
	ReceiptSHA256 string `json:"receipt_sha256"`
	// Status is the outbox relay state: "pending" or "settled".
	Status string `json:"status"`
	// TxHash is the on-chain settlement transaction hash once observed or finalized.
	TxHash string `json:"tx_hash,omitempty"`
	// FinalizedBlock is the confirmed L1 finalized block height (> 0 required for "settled").
	FinalizedBlock uint64 `json:"finalized_block,omitempty"`
	// FinalityProof is the 0x-prefixed 64-hex finalized block hash or finality proof digest.
	FinalityProof string `json:"finality_proof,omitempty"`
	// AckedBy is the SuperAdmin subject that acknowledged on-chain settlement.
	AckedBy string `json:"acked_by,omitempty"`
	// CreatedAt is the UTC timestamp when the settlement record was enqueued.
	CreatedAt time.Time `json:"created_at"`
	// SettledAt is the UTC timestamp when the settlement was acknowledged on-chain.
	SettledAt *time.Time `json:"settled_at,omitempty"`
}

// NetworkSettlementList is the GET /v1/network/settlements response envelope.
type NetworkSettlementList struct {
	// Settlements holds the matching on-chain settlement outbox records, newest
	// first. Never null.
	Settlements []NetworkSettlementView `json:"settlements"`
}

// NetworkSettlementAckIn acknowledges on-chain relay of a pending settlement
// record. Transitioning status to "settled" requires verified on-chain finality
// (`finalized_block > 0` and a valid 0x-prefixed 64-hex `finality_proof`); bare
// unconfirmed transaction hashes are recorded as "pending". SuperAdmin only.
type NetworkSettlementAckIn struct {
	// SettlementID is the deterministic settlement identifier (`stl-<hex>`) to update.
	SettlementID string `json:"settlement_id"`
	// TxHash is the 0x-prefixed 64-hex-character on-chain transaction hash.
	TxHash string `json:"tx_hash"`
	// FinalizedBlock is the confirmed L1 finalized block height (> 0 required to mark settled).
	FinalizedBlock uint64 `json:"finalized_block,omitempty"`
	// FinalityProof is the 0x-prefixed 64-hex finalized block hash or finality proof digest.
	FinalityProof string `json:"finality_proof,omitempty"`
}

// ---- Authorization & Helpers ----

func communityAccess(ctx context.Context) (org string, isSuper bool, err error) {
	org, err = principal.Acting(ctx)
	if err != nil {
		return "", false, err
	}
	return org, principal.SuperFrom(ctx), nil
}

func communityCallerSubject(ctx context.Context) string {
	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		return strings.TrimSpace(sub)
	}
	return strings.TrimSpace(cloud.Who(ctx).User)
}

// canManageCommunityNode reports whether the HTTP caller may register/update,
// heartbeat, lease tasks for, or submit receipts on existingDevice.
//
// Fail-closed ownership rules:
//   - Platform SuperAdmin (principal.SuperFrom): allowed.
//   - Organization admin (meshOrgAdmin) acting in existingDevice.OrgID: allowed.
//   - Plain member (including hanzo OSS/free-tier members and non-admin members
//     of any org): MUST match existingDevice.OrgID AND hold a non-empty
//     callerSubject matching a non-empty existingDevice.OwnerSubject (fails
//     closed when existingDevice.OwnerSubject == "").
func canManageCommunityNode(ctx context.Context, callerOrg, callerSubject string, existingDevice entitlement.Zen8ContributorDevice) bool {
	if principal.SuperFrom(ctx) {
		return true
	}
	return canManageCommunityNodeIdentity(false, meshOrgAdmin(ctx), callerOrg, callerSubject, existingDevice)
}

// canManageCommunityNodeIdentity is the shared fail-closed ownership check
// enforced across both HTTP REST handlers and binary ZAP session handlers.
func canManageCommunityNodeIdentity(isSuper, isOrgAdmin bool, callerOrg, callerSubject string, existingDevice entitlement.Zen8ContributorDevice) bool {
	if isSuper {
		return true
	}
	if callerOrg == "" || existingDevice.OrgID != callerOrg {
		return false
	}
	if isOrgAdmin {
		return true
	}
	callerSubject = strings.TrimSpace(callerSubject)
	ownerSubject := strings.TrimSpace(existingDevice.OwnerSubject)
	return callerSubject != "" && ownerSubject != "" && ownerSubject == callerSubject
}

// validateCommunityNodeRBAC enforces identical production core/validator,
// workload tier, and hanzo OSS/free-tier RBAC across REST and binary ZAP.
func validateCommunityNodeRBAC(isSuper, isOrgAdmin bool, callerOrg string, in *CommunityNodeRegisterIn) (workloadTier, nodeRole, netName string, workloads []string, err error) {
	workloadTier = strings.ToLower(strings.TrimSpace(in.WorkloadTier))
	if !validWorkloadTier(workloadTier) {
		return "", "", "", nil, zip.ErrBadRequest("workload_tier must be one of oss-free, org, paid, production")
	}
	nodeRole = strings.ToLower(strings.TrimSpace(in.NodeRole))
	if !validNodeRole(nodeRole) {
		return "", "", "", nil, zip.ErrBadRequest("node_role must be one of compute, oss, validator, hanzod")
	}
	netName = strings.ToLower(strings.TrimSpace(in.Network))
	if !validMeshNetwork(netName) {
		return "", "", "", nil, zip.ErrBadRequest("network must be one of oss, mainnet, testnet, devnet")
	}

	// Enforce production core/validator RBAC: only admin org owners
	// (SuperAdmin) may register mainnet/testnet/devnet or validator/hanzod nodes.
	if isProductionCoreNode(nodeRole, netName) && !isSuper {
		return "", "", "", nil, zip.ErrForbidden("only admin org owners may register mainnet, testnet, devnet, validator, or hanzod core nodes")
	}

	// Community pool enforces oss-free tier policy for non-admin callers
	// (including hanzo org members opting into OSS/free-tier compute).
	if !isSuper {
		if callerOrg == HanzoOrg && !isOrgAdmin {
			if workloadTier == "" {
				workloadTier = WorkloadTierOSSFree
			} else if workloadTier != WorkloadTierOSSFree {
				return "", "", "", nil, zip.ErrForbidden("hanzo org members may only register oss-free community nodes")
			}
		} else {
			if workloadTier == WorkloadTierProduction || workloadTier == WorkloadTierPaid {
				return "", "", "", nil, zip.ErrForbidden("community node pool does not permit paid or production workload tiers for non-admin callers")
			}
			if workloadTier == "" {
				workloadTier = WorkloadTierOSSFree
			}
		}
	} else if workloadTier == "" {
		workloadTier = WorkloadTierOSSFree
	}

	workloads, werr := normalizeCommunityWorkloadClasses(in.WorkloadClasses)
	if werr != nil {
		return "", "", "", nil, zip.ErrBadRequest(werr.Error())
	}
	if !isSuper {
		for _, wc := range workloads {
			if isProductionCoreNode(wc, wc) || wc == ExecClassTrustedEnterprise {
				return "", "", "", nil, zip.ErrForbidden("non-admin callers cannot claim validator, hanzod, mainnet/testnet/devnet, or trusted-enterprise workload classes")
			}
		}
	}
	return workloadTier, nodeRole, netName, workloads, nil
}

func communitySuperAccess(ctx context.Context) (string, error) {
	if !principal.ValidatedFrom(ctx) {
		return "", principal.RefusedFrom(ctx)
	}
	if !principal.SuperFrom(ctx) {
		return "", cloud.Super.Refusal()
	}
	return strings.TrimSpace(cloud.Who(ctx).User), nil
}

func (o ops) openCommunity() (*communityStore, error) {
	if o.s.State.community == nil {
		o.s.State.community = newCommunityHolder(o.s.Base.DataDir, o.s.Log, o.meshNow)
	}
	st, err := o.s.State.community.Get()
	if err != nil {
		o.s.Log.Error("network: community store open failed", "err", err)
		return nil, zip.Errorf(http.StatusServiceUnavailable, "community scheduler store unavailable")
	}
	return st, nil
}

func communityZipError(err error) error {
	switch {
	case errors.Is(err, entitlement.ErrShellTaskForbidden),
		errors.Is(err, entitlement.ErrBlindHoldoutForbidden),
		errors.Is(err, entitlement.ErrNotNetworkScoped),
		errors.Is(err, entitlement.ErrNodeNotOptedIn),
		errors.Is(err, entitlement.ErrNodeSlashed),
		errors.Is(err, entitlement.ErrStage1Unqualified),
		errors.Is(err, entitlement.ErrCohortNotOpen):
		return zip.ErrForbidden(err.Error())
	case errors.Is(err, entitlement.ErrNodeNotFound),
		errors.Is(err, entitlement.ErrLeaseNotFound),
		errors.Is(err, entitlement.ErrNoMatchingTask),
		errors.Is(err, errSettlementNotFound):
		return zip.ErrNotFound(err.Error())
	case errors.Is(err, entitlement.ErrLeaseExpired),
		errors.Is(err, entitlement.ErrReplayNonce),
		errors.Is(err, errSettlementConflict):
		return zip.ErrConflict(err.Error())
	case errors.Is(err, entitlement.ErrInvalidSignature):
		return zip.ErrUnauthorized(err.Error())
	case errors.Is(err, errMissingFaultProof),
		errors.Is(err, errInvalidFinalityProof):
		return zip.ErrBadRequest(err.Error())
	case strings.Contains(err.Error(), "duplicate task_id"):
		return zip.ErrConflict(err.Error())
	default:
		return zip.ErrBadRequest(err.Error())
	}
}

func toEvaluationView(e entitlement.Zen8ContributorEvaluation) CommunityNodeEvaluation {
	return CommunityNodeEvaluation{
		DeviceID:                 e.DeviceID,
		State:                    string(e.State),
		Stage:                    e.Stage,
		ContinuousUptimeSeconds:  int64(e.ContinuousUptime.Seconds()),
		Stage1AvailabilityRatio:  e.Stage1AvailabilityRatio,
		EpochAvailabilityRatio:   e.EpochAvailabilityRatio,
		MaxObservedGapSeconds:    int64(e.MaxObservedGap.Seconds()),
		ValidHeartbeatCount:      e.ValidHeartbeatCount,
		RejectedHeartbeatCount:   e.RejectedHeartbeatCount,
		QualifiedAt:              e.QualifiedAt,
		EarliestCohortDate:       e.EarliestCohortDate,
		CompletedCommittedEpochs: e.CompletedCommittedEpochs,
		VerifiedEpochReceipts:    e.VerifiedEpochReceipts,
		CreditEarned:             e.CreditEarned,
		SIWeight:                 e.SIWeight,
		Zen8BetaUnlocked:         e.Zen8BetaUnlocked,
		EpochForfeited:           e.EpochForfeited,
		Reason:                   e.Reason,
	}
}

func toSettlementView(r SettlementRecord) NetworkSettlementView {
	return NetworkSettlementView{
		SettlementID:    r.SettlementID,
		Kind:            r.Kind,
		OrgID:           r.OrgID,
		OwnerSubject:    r.OwnerSubject,
		DeviceID:        r.DeviceID,
		TaskID:          r.TaskID,
		LeaseID:         r.LeaseID,
		EpochDate:       r.EpochDate,
		ChainID:         r.ChainID,
		SICredit:        r.SICredit,
		BaseCompute:     r.BaseCompute,
		Availability:    r.Availability,
		StakeAmount:     r.StakeAmount,
		StakeMultiplier: r.StakeMultiplier,
		SlashBPS:         r.SlashBPS,
		SlashedAmount:    r.SlashedAmount,
		SlashReason:      r.SlashReason,
		FaultProofSHA256: r.FaultProofSHA256,
		ReceiptID:        r.ReceiptID,
		ReceiptSHA256:    r.ReceiptSHA256,
		Status:           r.Status,
		TxHash:           r.TxHash,
		FinalizedBlock:   r.FinalizedBlock,
		FinalityProof:    r.FinalityProof,
		AckedBy:          r.AckedBy,
		CreatedAt:       r.CreatedAt,
		SettledAt:       r.SettledAt,
	}
}

func toCohortBucket(b entitlement.CohortBucket) CommunityCohortBucket {
	return CommunityCohortBucket{
		Total:           b.Total,
		Qualifying:      b.Qualifying,
		ScheduledDPlus1: b.ScheduledDPlus1,
		EligibleNextDay: b.EligibleNextDay,
		CommittedEpoch:  b.CommittedEpoch,
		ActiveCredited:  b.ActiveCredited,
		EpochForfeited:  b.EpochForfeited,
		Suspended:       b.Suspended,
		Slashed:         b.Slashed,
		OptedOut:        b.OptedOut,
	}
}

func finiteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// ---- Typed Handlers ----

// registerCommunityNode registers or updates a contributor node on the Zen 8
// Open Network pull-queue.
//
// Requires a validated principal and binds Org to the caller's validated
// organization (unless SuperAdmin). Enforces share_scope == "network", a valid
// 32-byte unpadded base64url Ed25519 public key, and deterministic hardware tier
// classification across supported backends (metal, cuda, rocm, wgpu, ios-metal,
// cpu). Prevents cross-organization takeover of an already-registered device.
func (o ops) registerCommunityNode(ctx context.Context, in *CommunityNodeRegisterIn) (*CommunityNodeView, error) {
	callerOrg, isSuper, err := communityAccess(ctx)
	if err != nil {
		return nil, err
	}
	deviceID := strings.TrimSpace(in.DeviceID)
	if deviceID == "" {
		return nil, zip.ErrBadRequest("device_id is required")
	}
	if !finiteNonNeg(in.BaseComputeScore) || !finiteNonNeg(in.StakeAmount) {
		return nil, zip.ErrBadRequest("base_compute_score and stake_amount must be finite and non-negative")
	}
	if len(in.Heartbeats) > maxHeartbeatBatch {
		return nil, zip.ErrBadRequest("too many heartbeats in a single request")
	}

	workloadTier, nodeRole, netName, workloads, err := validateCommunityNodeRBAC(isSuper, meshOrgAdmin(ctx), callerOrg, in)
	if err != nil {
		return nil, err
	}

	reqOrg := strings.TrimSpace(in.OrgID)
	orgID := callerOrg
	if isSuper {
		if reqOrg != "" {
			orgID = reqOrg
		}
	} else if reqOrg != "" && reqOrg != callerOrg {
		return nil, zip.ErrForbidden("cannot register a community node for another organization")
	}

	callerSubject := communityCallerSubject(ctx)
	if !isSuper && !meshOrgAdmin(ctx) && callerSubject == "" {
		return nil, zip.ErrForbidden("a validated IAM subject is required to register a community node")
	}

	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}

	if existing, _, ok := st.GetNode(deviceID); ok && !canManageCommunityNode(ctx, callerOrg, callerSubject, existing.Device) {
		if existing.Device.OrgID != callerOrg {
			return nil, zip.ErrForbidden("device belongs to another organization")
		}
		return nil, zip.ErrForbidden("caller does not own this community node")
	}

	ownerSubject := strings.TrimSpace(in.OwnerSubject)
	if ownerSubject == "" {
		ownerSubject = callerSubject
	} else if !isSuper && !meshOrgAdmin(ctx) && ownerSubject != callerSubject {
		return nil, zip.ErrForbidden("non-admin callers cannot register a node for another owner_subject")
	}

	hbs := make([]entitlement.Zen8Heartbeat, 0, len(in.Heartbeats))
	for _, h := range in.Heartbeats {
		hbDev := strings.TrimSpace(h.DeviceID)
		if hbDev == "" {
			hbDev = deviceID
		}
		if hbDev != deviceID {
			return nil, zip.ErrBadRequest("initial heartbeat device_id must match node device_id")
		}
		hbs = append(hbs, entitlement.Zen8Heartbeat{
			DeviceID:  hbDev,
			Timestamp: h.Timestamp.UTC(),
			OptedIn:   h.OptedIn,
			Idle:      h.Idle,
			Signed:    h.Signed,
		})
	}

	teeTier, err := normalizeCommunityTeeTier(in.TeeTier)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	attRoot, err := normalizeCommunityAttestationRoot(in.CompositeAttestationRoot)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}

	node := entitlement.CommunityNode{
		Device: entitlement.Zen8ContributorDevice{
			DeviceID:         deviceID,
			OwnerSubject:     ownerSubject,
			OrgID:            orgID,
			OptedIn:          in.OptedIn,
			ConsentSigned:    in.ConsentSigned,
			BaseComputeScore: in.BaseComputeScore,
			StakeAmount:      in.StakeAmount,
		},
		ShareScope:               in.ShareScope,
		PublicKey:                strings.TrimSpace(in.PublicKey),
		Backend:                  entitlement.ComputeBackend(in.Backend),
		MemoryGB:                 in.MemoryGB,
		TeeTier:                  teeTier,
		AttestationReady:         in.AttestationReady,
		CompositeAttestationRoot: attRoot,
		WorkloadClasses:          workloads,
		Heartbeats:               hbs,
	}

	saved, cid, eval, err := st.RegisterNode(ctx, node, in.ChainID, o.meshNow())
	if err != nil {
		return nil, communityZipError(err)
	}

	return &CommunityNodeView{
		DeviceID:                 saved.Device.DeviceID,
		OrgID:                    saved.Device.OrgID,
		OwnerSubject:             saved.Device.OwnerSubject,
		ShareScope:               saved.ShareScope,
		PublicKey:                saved.PublicKey,
		Backend:                  string(saved.Backend),
		MemoryGB:                 saved.MemoryGB,
		Tier:                     string(saved.Tier),
		ChainID:                  cid,
		OptedIn:                  saved.Device.OptedIn,
		ConsentSigned:            saved.Device.ConsentSigned,
		BaseComputeScore:         saved.Device.BaseComputeScore,
		StakeAmount:              saved.Device.StakeAmount,
		Slashed:                  saved.Device.Slashed,
		State:                    string(eval.State),
		Stage:                    eval.Stage,
		Zen8BetaUnlocked:         eval.Zen8BetaUnlocked,
		TeeTier:                  saved.TeeTier,
		AttestationReady:         saved.AttestationReady,
		CompositeAttestationRoot: saved.CompositeAttestationRoot,
		WorkloadClasses:          saved.WorkloadClasses,
		WorkloadTier:             workloadTier,
		NodeRole:                 nodeRole,
		Network:                  netName,
	}, nil
}

// heartbeatCommunityNodes records signed device heartbeats and evaluates 48h
// >99% availability qualification and UTC D+1 cohort lock status.
//
// Requires a validated principal and enforces that the caller owns every
// referenced node's organization (or holds SuperAdmin authority). When a node
// completes a full 24h committed UTC epoch at >99% availability with verified
// work receipts, any newly earned epoch_credit settlement record is durably
// enqueued in the outbox.
func (o ops) heartbeatCommunityNodes(ctx context.Context, in *CommunityHeartbeatBatchIn) (*CommunityHeartbeatOut, error) {
	callerOrg, _, err := communityAccess(ctx)
	if err != nil {
		return nil, err
	}
	callerSubject := communityCallerSubject(ctx)
	if len(in.Heartbeats) == 0 {
		return nil, zip.ErrBadRequest("heartbeats must contain at least one sample")
	}
	if len(in.Heartbeats) > maxHeartbeatBatch {
		return nil, zip.ErrBadRequest("heartbeats batch exceeds maximum size")
	}

	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}

	hbs := make([]entitlement.Zen8Heartbeat, 0, len(in.Heartbeats))
	for _, h := range in.Heartbeats {
		devID := strings.TrimSpace(h.DeviceID)
		if devID == "" {
			return nil, zip.ErrBadRequest("every heartbeat must specify device_id")
		}
		node, _, ok := st.GetNode(devID)
		if !ok {
			return nil, zip.ErrNotFound(entitlement.ErrNodeNotFound.Error())
		}
		if !canManageCommunityNode(ctx, callerOrg, callerSubject, node.Device) {
			return nil, zip.ErrForbidden("caller does not own this community node")
		}
		hbs = append(hbs, entitlement.Zen8Heartbeat{
			DeviceID:  devID,
			Timestamp: h.Timestamp.UTC(),
			OptedIn:   h.OptedIn,
			Idle:      h.Idle,
			Signed:    h.Signed,
		})
	}

	evals, emitted, err := st.RecordHeartbeats(ctx, hbs, o.meshNow())
	if err != nil {
		return nil, communityZipError(err)
	}

	outEvals := make([]CommunityNodeEvaluation, 0, len(evals))
	for _, e := range evals {
		outEvals = append(outEvals, toEvaluationView(e))
	}
	var outSettlements []NetworkSettlementView
	for _, s := range emitted {
		outSettlements = append(outSettlements, toSettlementView(s))
	}

	return &CommunityHeartbeatOut{
		Recorded:    len(hbs),
		Evaluations: outEvals,
		Settlements: outSettlements,
	}, nil
}

// enqueueCommunityTask adds a sandboxed typed compute task to the Zen 8 Open
// Network pull-queue.
//
// SuperAdmin only: non-SuperAdmin callers are refused 403. Fail-closed rejects
// arbitrary shell/exec/command workloads and blind_holdout tasks, permitting
// only the five typed workload classes (inference_shard, verifier_eval,
// lora_step, data_synthesis, hmem_embed).
func (o ops) enqueueCommunityTask(ctx context.Context, in *CommunityTaskEnqueueIn) (*CommunityTaskView, error) {
	if _, err := communitySuperAccess(ctx); err != nil {
		return nil, err
	}
	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}

	backends := make([]entitlement.ComputeBackend, 0, len(in.AllowedBackends))
	for _, b := range in.AllowedBackends {
		backends = append(backends, entitlement.ComputeBackend(b))
	}
	task := entitlement.CommunityTask{
		TaskID:                strings.TrimSpace(in.TaskID),
		Kind:                  entitlement.TaskKind(in.Kind),
		ModelID:               strings.TrimSpace(in.ModelID),
		ModelParamsB:          in.ModelParamsB,
		RequiredMemoryGB:      in.RequiredMemoryGB,
		MinTier:               entitlement.DeviceTier(strings.TrimSpace(in.MinTier)),
		AllowedBackends:       backends,
		RequiresFullPrecision: in.RequiresFullPrecision,
		ConsolidationShard:    in.ConsolidationShard,
		OrthogonalComposition: in.OrthogonalComposition,
		BlindHoldout:          in.BlindHoldout,
		PayloadHash:           strings.TrimSpace(in.PayloadHash),
		MaxFrobeniusNorm:      in.MaxFrobeniusNorm,
		MinCosineSimilarity:   in.MinCosineSimilarity,
		MinVerifierPassRate:   in.MinVerifierPassRate,
		Priority:              in.Priority,
	}

	saved, err := st.EnqueueTask(ctx, task, o.meshNow())
	if err != nil {
		return nil, communityZipError(err)
	}
	if o.s != nil && o.s.State.hub != nil {
		o.s.State.hub.PushMatching(ctx, st, o.meshNow())
	}

	return &CommunityTaskView{
		TaskID:           saved.TaskID,
		Kind:             string(saved.Kind),
		ModelID:          saved.ModelID,
		ModelParamsB:     saved.ModelParamsB,
		RequiredMemoryGB: saved.RequiredMemoryGB,
		MinTier:          string(saved.MinTier),
		PayloadHash:      saved.PayloadHash,
		Priority:         saved.Priority,
		Status:           "queued",
	}, nil
}

// leaseCommunityTask leases the highest-priority pending typed task matching
// the contributor device's tier and backend.
//
// Requires a validated principal owning the node's organization (or SuperAdmin).
// Enforces share_scope == "network", Stage-1 24h >99% availability, strict UTC
// D+1 cohort lock (no mid-epoch pop-on), and hardware tier/memory/model caps
// (never assigning 35B tasks to Tier 0 Edge devices).
func (o ops) leaseCommunityTask(ctx context.Context, in *CommunityTaskLeaseIn) (*CommunityTaskLeaseView, error) {
	callerOrg, _, err := communityAccess(ctx)
	if err != nil {
		return nil, err
	}
	callerSubject := communityCallerSubject(ctx)
	deviceID := strings.TrimSpace(in.DeviceID)
	if deviceID == "" {
		return nil, zip.ErrBadRequest("device_id is required")
	}

	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}
	node, _, ok := st.GetNode(deviceID)
	if !ok {
		return nil, zip.ErrNotFound(entitlement.ErrNodeNotFound.Error())
	}
	if !canManageCommunityNode(ctx, callerOrg, callerSubject, node.Device) {
		return nil, zip.ErrForbidden("caller does not own this community node")
	}

	lease, err := st.LeaseTask(ctx, entitlement.LeaseRequest{
		DeviceID:   deviceID,
		ShareScope: strings.TrimSpace(in.ShareScope),
		Backend:    entitlement.ComputeBackend(strings.TrimSpace(in.Backend)),
		Now:        o.meshNow(),
	})
	if err != nil {
		return nil, communityZipError(err)
	}

	return &CommunityTaskLeaseView{
		LeaseID:               lease.LeaseID,
		TaskID:                lease.TaskID,
		TaskKind:              string(lease.TaskKind),
		DeviceID:              lease.DeviceID,
		EpochDate:             lease.EpochDate,
		Tier:                  string(lease.Tier),
		Backend:               string(lease.Backend),
		ModelID:               lease.ModelID,
		ModelParamsB:          lease.ModelParamsB,
		PayloadHash:           lease.PayloadHash,
		RequiresFullPrecision: lease.RequiresFullPrecision,
		ConsolidationShard:    lease.ConsolidationShard,
		OrthogonalComposition: lease.OrthogonalComposition,
		Nonce:                 lease.Nonce,
		IssuedAt:              lease.IssuedAt,
		ExpiresAt:             lease.ExpiresAt,
	}, nil
}

// submitCommunityTask verifies an Ed25519-signed hanzo-community-receipt/1 work
// receipt against the active lease, anti-replay nonce, and norm/cosine bounds.
//
// Requires a validated principal owning the node's organization (or SuperAdmin).
// On a valid submission after 48h >99% availability, unlocks "zen8-beta" and
// durably enqueues an immutable epoch_credit settlement record carrying the
// Stake-for-SI credit and multiplier. On any Byzantine fault (forged signature,
// replay fraud, norm/cosine outlier, norm spoofing, or low verifier pass rate),
// marks the node slashed, revokes "zen8-beta", and durably enqueues a 10-25%
// slash settlement record.
func (o ops) submitCommunityTask(ctx context.Context, in *CommunityTaskSubmitIn) (*CommunityTaskSubmitOut, error) {
	callerOrg, _, err := communityAccess(ctx)
	if err != nil {
		return nil, err
	}
	callerSubject := communityCallerSubject(ctx)
	deviceID := strings.TrimSpace(in.Payload.DeviceID)
	if deviceID == "" {
		return nil, zip.ErrBadRequest("payload.device_id is required")
	}

	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}
	node, _, ok := st.GetNode(deviceID)
	if !ok {
		return nil, zip.ErrNotFound(entitlement.ErrNodeNotFound.Error())
	}
	if !canManageCommunityNode(ctx, callerOrg, callerSubject, node.Device) {
		return nil, zip.ErrForbidden("caller does not own this community node")
	}

	req := entitlement.SubmitReceiptRequest{
		ReceiptID: strings.TrimSpace(in.ReceiptID),
		Payload: entitlement.ReceiptPayload{
			LeaseID:          strings.TrimSpace(in.Payload.LeaseID),
			TaskID:           strings.TrimSpace(in.Payload.TaskID),
			TaskKind:         entitlement.TaskKind(strings.TrimSpace(in.Payload.TaskKind)),
			DeviceID:         deviceID,
			EpochDate:        strings.TrimSpace(in.Payload.EpochDate),
			Nonce:            strings.TrimSpace(in.Payload.Nonce),
			OutputDigest:     strings.TrimSpace(in.Payload.OutputDigest),
			VerifierPassed:   in.Payload.VerifierPassed,
			VerifierPassRate: in.Payload.VerifierPassRate,
			FrobeniusNorm:    in.Payload.FrobeniusNorm,
			CosineSimilarity: in.Payload.CosineSimilarity,
			IssuedAt:         in.Payload.IssuedAt.UTC(),
		},
		Signature:             strings.TrimSpace(in.Signature),
		ObservedFrobeniusNorm: in.ObservedFrobeniusNorm,
	}

	outcome, settlement, receiptSHA, err := st.SubmitReceipt(ctx, req, in.ChainID, o.meshNow())
	if err != nil {
		return nil, communityZipError(err)
	}

	out := &CommunityTaskSubmitOut{
		Accepted:         outcome.Accepted,
		Slashed:          outcome.Slashed,
		ReceiptID:        outcome.ReceiptID,
		ReceiptSHA256:    receiptSHA,
		Evaluation:       toEvaluationView(outcome.Evaluation),
		Zen8BetaUnlocked: outcome.Zen8BetaUnlocked,
		SIWeight:         outcome.SIWeight,
		CreditEarned:     outcome.CreditEarned,
		StakeMultiplier:  entitlement.StakeMultiplier(node.Device.StakeAmount),
	}
	if outcome.SlashDecision != nil {
		slashedAmt := 0.0
		faultProof := ""
		if outcome.SlashEvent != nil {
			slashedAmt = outcome.SlashEvent.SlashedAmount
			faultProof = outcome.SlashEvent.FaultProofSHA256
		}
		out.SlashDecision = &CommunitySlashDecisionView{
			Reason:               string(outcome.SlashDecision.Reason),
			NewState:             string(outcome.SlashDecision.NewState),
			EpochCreditForfeited: outcome.SlashDecision.EpochCreditForfeited,
			Zen8BetaRevoked:      outcome.SlashDecision.Zen8BetaRevoked,
			RevokedProduct:       outcome.SlashDecision.RevokedProduct,
			StakeQuarantined:     outcome.SlashDecision.StakeQuarantined,
			SlashBPS:             outcome.SlashDecision.SlashBPS,
			SlashFraction:        outcome.SlashDecision.SlashFraction,
			SlashedAmount:        slashedAmt,
			FaultProofSHA256:     faultProof,
		}
	}
	if settlement != nil {
		sv := toSettlementView(*settlement)
		out.Settlement = &sv
		if o.s != nil && o.s.State.hub != nil {
			o.s.State.hub.PushSettlement(deviceID, sv)
		}
	}
	return out, nil
}

// getCommunityCohort returns the live Zen 8 Open Network cohort summary:
// active nodes by hardware tier and compute backend, queued/leased/completed
// tasks, and qualifying, UTC D+1 committed, active credited, and slashed counts.
func (o ops) getCommunityCohort(ctx context.Context, _ *noIn) (*CommunityCohortView, error) {
	if _, _, err := communityAccess(ctx); err != nil {
		return nil, err
	}
	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}
	snap := st.CohortSnapshot(o.meshNow())
	byTier := make(map[string]CommunityCohortBucket, len(snap.ByTier))
	for k, v := range snap.ByTier {
		byTier[string(k)] = toCohortBucket(v)
	}
	byBackend := make(map[string]CommunityCohortBucket, len(snap.ByBackend))
	for k, v := range snap.ByBackend {
		byBackend[string(k)] = toCohortBucket(v)
	}
	var byTeeTier map[string]CommunityCohortBucket
	if len(snap.ByTeeTier) > 0 {
		byTeeTier = make(map[string]CommunityCohortBucket, len(snap.ByTeeTier))
		for k, v := range snap.ByTeeTier {
			byTeeTier[k] = toCohortBucket(v)
		}
	}
	return &CommunityCohortView{
		Timestamp:       snap.Timestamp,
		TotalNodes:      snap.TotalNodes,
		Qualifying:      snap.Qualifying,
		ScheduledDPlus1: snap.ScheduledDPlus1,
		EligibleNextDay: snap.EligibleNextDay,
		CommittedEpoch:  snap.CommittedEpoch,
		ActiveCredited:  snap.ActiveCredited,
		EpochForfeited:  snap.EpochForfeited,
		Suspended:       snap.Suspended,
		Slashed:         snap.Slashed,
		OptedOut:        snap.OptedOut,
		ByTier:          byTier,
		ByBackend:       byBackend,
		ByTeeTier:       byTeeTier,
		PendingTasks:    snap.PendingTasks,
		ActiveLeases:    snap.ActiveLeases,
		CompletedTasks:  snap.CompletedTasks,
		SlashEvents:     snap.SlashEvents,
	}, nil
}

// listNetworkSettlements returns pending and settled Stake-for-SI epoch credit
// and Byzantine slash records from the immutable settlement outbox.
//
// Regular callers see only their own validated organization's records (naming
// another org_id is refused 403). SuperAdmins see all organizations' records
// and may optionally filter by org_id, status, or kind.
func (o ops) listNetworkSettlements(ctx context.Context, in *NetworkSettlementQuery) (*NetworkSettlementList, error) {
	callerOrg, isSuper, err := communityAccess(ctx)
	if err != nil {
		return nil, err
	}

	reqOrg := strings.TrimSpace(in.OrgID)
	orgFilter := callerOrg
	if isSuper {
		orgFilter = reqOrg
	} else if reqOrg != "" && reqOrg != callerOrg {
		return nil, zip.ErrForbidden("cannot list settlements for another organization")
	}

	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status != "" && status != SettlementStatusPending && status != SettlementStatusSettled {
		return nil, zip.ErrBadRequest("status must be pending or settled")
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind != "" && kind != SettlementKindEpochCredit && kind != SettlementKindSlash {
		return nil, zip.ErrBadRequest("kind must be epoch_credit or slash")
	}

	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}
	rows, err := st.ListSettlements(ctx, orgFilter, status, kind, in.Limit)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to list settlements")
	}

	out := make([]NetworkSettlementView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toSettlementView(r))
	}
	return &NetworkSettlementList{Settlements: out}, nil
}

// ackNetworkSettlement records an on-chain transaction hash and verified
// finality proof for a pending settlement record.
//
// SuperAdmin only: gated both by the /v1/admin/network route group and inside
// the op via principal.SuperFrom. Fail-closed on empty or malformed tx_hash
// (requires 0x + 64 hex chars). Transitioning to "settled" requires verified
// finality (`finalized_block > 0` and valid 0x + 64 hex `finality_proof`); bare
// unconfirmed tx hashes remain "pending". Idempotent on matching finality and
// returns 409 Conflict if already acknowledged with conflicting tx/finality data.
func (o ops) ackNetworkSettlement(ctx context.Context, in *NetworkSettlementAckIn) (*NetworkSettlementView, error) {
	who := cloud.Who(ctx)
	if !principal.SuperFrom(ctx) {
		if o.s.State.trail != nil {
			org, _ := principal.OrgFrom(ctx)
			_ = o.audit(ctx, ackSettlementAction, strings.TrimSpace(in.SettlementID), org, strings.TrimSpace(who.User), false,
				audit.Outcome{Result: "deny", Status: http.StatusForbidden, Reason: "SuperAdmin required"}, in)
		}
		return nil, cloud.Super.Refusal()
	}

	settlementID := strings.TrimSpace(in.SettlementID)
	if settlementID == "" {
		return nil, zip.ErrBadRequest("settlement_id is required")
	}
	if _, err := normalizeTxHash(in.TxHash); err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}

	st, err := o.openCommunity()
	if err != nil {
		return nil, err
	}

	actor := strings.TrimSpace(who.User)
	rec, err := st.AckSettlement(ctx, settlementID, in.TxHash, in.FinalizedBlock, in.FinalityProof, actor, o.meshNow())
	if err != nil {
		return nil, communityZipError(err)
	}

	if o.s.State.trail != nil {
		_ = o.audit(ctx, ackSettlementAction, rec.SettlementID, rec.OrgID, actor, true,
			audit.Outcome{Result: "allow", Status: http.StatusOK}, map[string]any{
				"settlement_id":   rec.SettlementID,
				"tx_hash":         rec.TxHash,
				"finalized_block": rec.FinalizedBlock,
				"finality_proof":  rec.FinalityProof,
				"status":          rec.Status,
				"chain_id":        rec.ChainID,
				"kind":            rec.Kind,
			})
	}

	view := toSettlementView(rec)
	return &view, nil
}
