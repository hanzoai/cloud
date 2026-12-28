// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package entitlement

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/o11y/pkg/poaireceipt"
	"zap-proto.io/zip"
)

// CommunityShareScope is the sole device share_scope value that opts a device's
// public compute capability into the sandboxed typed community pull-queue.
const CommunityShareScope = "network"

// Default scheduler thresholds and TTLs.
const (
	DefaultCommunityLeaseTTL       = 10 * time.Minute
	DefaultMaxFrobeniusNorm        = 5.0
	DefaultMinCosineSimilarity     = 0.50
	DefaultMinVerifierPassRate     = 0.95
	DefaultNormSpoofTolerance      = 0.25
	DefaultTier0MaxModelParamsB    = 4.0
	DefaultTier0MaxLoraParamsB     = 2.0
	DefaultTier1CPUMaxModelParamsB = 8.0
	DefaultTier2GPUMaxModelParamsB = 35.0
	receiptSigDomain               = "hanzo-community-receipt/1"
	// CommunityPoAINetwork is the canonical network tag in poaireceipt.ComputeReceipt v1.
	CommunityPoAINetwork = "hanzo-community"
	// ReceiptSigAlgMLDSA65 aliases poaireceipt.SigAlgMLDSA65 ("ml-dsa-65").
	ReceiptSigAlgMLDSA65 = poaireceipt.SigAlgMLDSA65
)

// Sentinel errors returned by the community task scheduler.
var (
	ErrUnsupportedTaskKind   = errors.New("community: unsupported task kind")
	ErrShellTaskForbidden    = errors.New("community: arbitrary shell/exec tasks are strictly forbidden on community nodes")
	ErrBlindHoldoutForbidden = errors.New("community: blind_holdout tasks are strictly restricted to attested Tier-3 lab nodes")
	ErrNotNetworkScoped      = errors.New("community: device share_scope must be \"network\"")
	ErrNodeNotFound          = errors.New("community: node not registered")
	ErrNodeNotOptedIn        = errors.New("community: node is not opted in with signed consent")
	ErrNodeSlashed           = errors.New("community: node is slashed or suspended")
	ErrStage1Unqualified     = errors.New("community: node has not completed >=24h >99% Stage-1 qualification")
	ErrCohortNotOpen         = errors.New("community: node is locked for UTC D+1 cohort; no mid-epoch pop-on")
	ErrNoMatchingTask        = errors.New("community: no pending typed task matches device tier and backend")
	ErrUnsupportedBackend    = errors.New("community: unsupported compute backend")
	ErrInvalidPublicKey      = errors.New("community: invalid ml-dsa-65 public key")
	ErrModelTooLargeForTier  = errors.New("community: task model or memory exceeds device tier limit")
	ErrLeaseNotFound         = errors.New("community: active lease not found")
	ErrLeaseExpired          = errors.New("community: task lease expired")
	ErrLeaseMismatch         = errors.New("community: receipt does not match active lease")
	ErrReplayNonce           = errors.New("community: replay nonce detected")
	ErrInvalidSignature      = errors.New("community: invalid ml-dsa-65 receipt signature")
	ErrInvalidReceiptID      = errors.New("community: receipt_id does not match canonical payload digest")
)

// TaskKind enumerates the ONLY typed workload classes permitted on community nodes.
// Arbitrary shell, exec, command, and blind_holdout workloads are unconditionally rejected.
type TaskKind string

const (
	TaskInferenceShard TaskKind = "inference_shard"
	TaskVerifierEval   TaskKind = "verifier_eval"
	TaskLoraStep       TaskKind = "lora_step"
	TaskDataSynthesis  TaskKind = "data_synthesis"
	TaskHmemEmbed      TaskKind = "hmem_embed"
)

// ComputeBackend enumerates supported community execution backends, including
// iPhone native Metal (ios-metal) and Browser WebGPU (wgpu).
type ComputeBackend string

const (
	BackendMetal    ComputeBackend = "metal"
	BackendCUDA     ComputeBackend = "cuda"
	BackendROCm     ComputeBackend = "rocm"
	BackendWGPU     ComputeBackend = "wgpu"
	BackendIOSMetal ComputeBackend = "ios-metal"
	BackendCPU      ComputeBackend = "cpu"
)

// DeviceTier classifies community devices by safe memory envelope and backend.
type DeviceTier string

const (
	// Tier0Edge: iPhone native Metal (ios-metal) or Browser wgpu/WGSL (<= 8 GB safe RAM).
	// Allowed: inference_shard (<=4B), hmem_embed, verifier_eval, data_synthesis, lora_step (<=2B).
	// NEVER assigned 35B tasks.
	Tier0Edge DeviceTier = "tier0_edge"

	// Tier1CPU: Desktop/laptop CPU (8-16 GB).
	// Allowed: verifier_eval, data_synthesis, hmem_embed.
	Tier1CPU DeviceTier = "tier1_cpu"

	// Tier2GPU: 24-64 GB Metal/CUDA/ROCm/WGPU.
	// Allowed: lora_step (35B shard), inference_shard, verifier_eval.
	Tier2GPU DeviceTier = "tier2_gpu"

	// Tier3HighVRAM: 96-128 GB+ high-VRAM nodes.
	// Allowed: full 35B-A3B consolidation shards, BF16/F16 fusion evals, orthogonal composition.
	Tier3HighVRAM DeviceTier = "tier3_high_vram"
)

func tierRank(t DeviceTier) int {
	switch t {
	case Tier0Edge:
		return 0
	case Tier1CPU:
		return 1
	case Tier2GPU:
		return 2
	case Tier3HighVRAM:
		return 3
	default:
		return -1
	}
}

// IsValidBackend reports whether b is one of the 6 supported community backends.
func IsValidBackend(b ComputeBackend) bool {
	switch ComputeBackend(strings.ToLower(strings.TrimSpace(string(b)))) {
	case BackendMetal, BackendCUDA, BackendROCm, BackendWGPU, BackendIOSMetal, BackendCPU:
		return true
	default:
		return false
	}
}

func normalizeBackend(b ComputeBackend) ComputeBackend {
	return ComputeBackend(strings.ToLower(strings.TrimSpace(string(b))))
}

// ClassifyDeviceTier deterministically maps (backend, memoryGB) to a DeviceTier.
// Fail-closed: unknown backends or negative memory return ErrUnsupportedBackend.
func ClassifyDeviceTier(backend ComputeBackend, memoryGB int) (DeviceTier, error) {
	b := normalizeBackend(backend)
	if !IsValidBackend(b) || memoryGB < 0 {
		return "", ErrUnsupportedBackend
	}
	switch b {
	case BackendIOSMetal:
		// iPhone native Metal always runs in the safe edge tier (<= 8 GB envelope).
		return Tier0Edge, nil
	case BackendWGPU:
		// Browser WGSL (<= 8 GB safe RAM) is Tier0Edge; high-VRAM WebGPU workstations
		// with 24-64 GB map to Tier2GPU, 96+ GB to Tier3HighVRAM.
		if memoryGB >= 96 {
			return Tier3HighVRAM, nil
		}
		if memoryGB >= 24 {
			return Tier2GPU, nil
		}
		return Tier0Edge, nil
	case BackendCPU:
		return Tier1CPU, nil
	case BackendMetal, BackendCUDA, BackendROCm:
		if memoryGB >= 96 {
			return Tier3HighVRAM, nil
		}
		if memoryGB >= 24 {
			return Tier2GPU, nil
		}
		if memoryGB > 8 {
			return Tier1CPU, nil
		}
		return Tier0Edge, nil
	default:
		return "", ErrUnsupportedBackend
	}
}

// ValidateTaskKind strictly enforces the 5 typed community workload classes.
// Shell/exec/command workloads and blind_holdout workloads return explicit sentinel errors.
func ValidateTaskKind(kind TaskKind) error {
	norm := strings.ToLower(strings.TrimSpace(string(kind)))
	if norm == "" {
		return ErrUnsupportedTaskKind
	}
	if strings.Contains(norm, "blind_holdout") || strings.Contains(norm, "holdout") {
		return ErrBlindHoldoutForbidden
	}
	switch norm {
	case "shell", "exec", "command", "cmd", "bash", "sh", "zsh", "script", "eval_shell", "run_command", "arbitrary_shell":
		return ErrShellTaskForbidden
	}
	if strings.HasPrefix(norm, "shell") || strings.HasPrefix(norm, "exec") || strings.HasPrefix(norm, "cmd") {
		return ErrShellTaskForbidden
	}
	switch TaskKind(norm) {
	case TaskInferenceShard, TaskVerifierEval, TaskLoraStep, TaskDataSynthesis, TaskHmemEmbed:
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedTaskKind, kind)
	}
}

// CommunityTask is a typed, sandboxed compute unit queued for community nodes.
// There is intentionally no shell command, script, or arbitrary executable field.
type CommunityTask struct {
	TaskID                string           `json:"task_id"`
	Kind                  TaskKind         `json:"kind"`
	ModelID               string           `json:"model_id"`
	ModelParamsB          float64          `json:"model_params_b"`
	RequiredMemoryGB      int              `json:"required_memory_gb,omitempty"`
	MinTier               DeviceTier       `json:"min_tier,omitempty"`
	AllowedBackends       []ComputeBackend `json:"allowed_backends,omitempty"`
	RequiresFullPrecision bool             `json:"requires_full_precision,omitempty"`
	ConsolidationShard    bool             `json:"consolidation_shard,omitempty"`
	OrthogonalComposition bool             `json:"orthogonal_composition,omitempty"`
	BlindHoldout          bool             `json:"blind_holdout,omitempty"`
	PayloadHash           string           `json:"payload_hash"`
	MaxFrobeniusNorm      float64          `json:"max_frobenius_norm,omitempty"`
	MinCosineSimilarity   float64          `json:"min_cosine_similarity,omitempty"`
	MinVerifierPassRate   float64          `json:"min_verifier_pass_rate,omitempty"`
	Priority              int              `json:"priority,omitempty"`
}

// ValidateCommunityTask checks that task is a valid typed community workload.
func ValidateCommunityTask(task CommunityTask) error {
	if task.BlindHoldout {
		return ErrBlindHoldoutForbidden
	}
	if err := ValidateTaskKind(task.Kind); err != nil {
		return err
	}
	if strings.TrimSpace(task.TaskID) == "" {
		return errors.New("community: task_id is required")
	}
	if !isFinite(task.ModelParamsB) || task.ModelParamsB < 0 {
		return errors.New("community: model_params_b must be a finite non-negative number")
	}
	if task.RequiredMemoryGB < 0 {
		return errors.New("community: required_memory_gb must be non-negative")
	}
	if task.MinTier != "" && tierRank(task.MinTier) < 0 {
		return fmt.Errorf("community: invalid min_tier %q", task.MinTier)
	}
	for _, b := range task.AllowedBackends {
		if !IsValidBackend(b) {
			return fmt.Errorf("%w: %q", ErrUnsupportedBackend, b)
		}
	}
	return nil
}

// TierAllowsTask enforces fail-closed hardware/tier matching for community tasks.
func TierAllowsTask(tier DeviceTier, backend ComputeBackend, memoryGB int, task CommunityTask) error {
	if err := ValidateCommunityTask(task); err != nil {
		return err
	}
	b := normalizeBackend(backend)
	if !IsValidBackend(b) {
		return ErrUnsupportedBackend
	}
	if len(task.AllowedBackends) > 0 {
		matched := false
		for _, ab := range task.AllowedBackends {
			if normalizeBackend(ab) == b {
				matched = true
				break
			}
		}
		if !matched {
			return ErrUnsupportedBackend
		}
	}
	if task.MinTier != "" && tierRank(tier) < tierRank(task.MinTier) {
		return ErrModelTooLargeForTier
	}
	if task.RequiredMemoryGB > 0 && memoryGB > 0 && memoryGB < task.RequiredMemoryGB {
		return ErrModelTooLargeForTier
	}

	requiresTier3 := task.ConsolidationShard || task.RequiresFullPrecision || task.OrthogonalComposition
	if requiresTier3 && tier != Tier3HighVRAM {
		return ErrModelTooLargeForTier
	}

	switch tier {
	case Tier0Edge:
		// iPhone native Metal (ios-metal) or Browser wgpu/WGSL (<= 8 GB safe RAM):
		// allowed inference_shard (<=4B), hmem_embed, verifier_eval, data_synthesis, lora_step (<=2B).
		// NEVER assigned 35B tasks.
		if task.RequiredMemoryGB > 8 {
			return ErrModelTooLargeForTier
		}
		switch task.Kind {
		case TaskLoraStep:
			if task.ModelParamsB > DefaultTier0MaxLoraParamsB {
				return ErrModelTooLargeForTier
			}
			return nil
		case TaskInferenceShard, TaskHmemEmbed, TaskVerifierEval, TaskDataSynthesis:
			if task.ModelParamsB > DefaultTier0MaxModelParamsB {
				return ErrModelTooLargeForTier
			}
			return nil
		default:
			return ErrUnsupportedTaskKind
		}

	case Tier1CPU:
		// Desktop/laptop CPU (8-16 GB): verifier_eval, data_synthesis, hmem_embed.
		if task.RequiredMemoryGB > 16 || task.ModelParamsB > DefaultTier1CPUMaxModelParamsB {
			return ErrModelTooLargeForTier
		}
		switch task.Kind {
		case TaskVerifierEval, TaskDataSynthesis, TaskHmemEmbed:
			return nil
		default:
			return ErrModelTooLargeForTier
		}

	case Tier2GPU:
		// 24-64 GB Metal/CUDA/ROCm/WGPU: lora_step (35B shard), inference_shard, verifier_eval.
		if task.RequiredMemoryGB > 64 || task.ModelParamsB > DefaultTier2GPUMaxModelParamsB {
			return ErrModelTooLargeForTier
		}
		switch task.Kind {
		case TaskLoraStep, TaskInferenceShard, TaskVerifierEval:
			return nil
		default:
			return ErrModelTooLargeForTier
		}

	case Tier3HighVRAM:
		// 96-128 GB+: full 35B-A3B consolidation shards, BF16/F16 fusion evals,
		// orthogonal composition, and all 5 typed workload classes (never blind_holdout or shell).
		return nil

	default:
		return ErrModelTooLargeForTier
	}
}

// CommunityNode is a community contributor device registered with the pull-queue.
// It exposes ONLY its public compute capability and FIPS 204 ML-DSA-65 public key —
// never any personal provider accounts, org fleet handles, or shell endpoints.
type CommunityNode struct {
	Device                   Zen8ContributorDevice `json:"device"`
	ShareScope               string                `json:"share_scope"`
	PublicKey                string                `json:"public_key"` // 1952-byte FIPS 204 ML-DSA-65 key, base64url/base64
	Backend                  ComputeBackend        `json:"backend"`
	MemoryGB                 int                   `json:"memory_gb"`
	Tier                     DeviceTier            `json:"tier,omitempty"`
	TeeTier                  string                `json:"tee_tier,omitempty"`
	AttestationReady         bool                  `json:"attestation_ready,omitempty"`
	CompositeAttestationRoot string                `json:"composite_attestation_root,omitempty"`
	WorkloadClasses          []string              `json:"workload_classes,omitempty"`
	Heartbeats               []Zen8Heartbeat       `json:"heartbeats,omitempty"`
	Receipts                 []Zen8WorkReceipt     `json:"receipts,omitempty"`
}

// LeaseRequest asks the scheduler for a matching typed task lease for DeviceID.
type LeaseRequest struct {
	DeviceID   string         `json:"device_id"`
	ShareScope string         `json:"share_scope,omitempty"`
	Backend    ComputeBackend `json:"backend,omitempty"`
	Now        time.Time      `json:"now,omitempty"`
}

// TaskLease is a time-bounded, nonce-bound assignment of one typed task.
type TaskLease struct {
	LeaseID               string         `json:"lease_id"`
	TaskID                string         `json:"task_id"`
	TaskKind              TaskKind       `json:"task_kind"`
	DeviceID              string         `json:"device_id"`
	EpochDate             string         `json:"epoch_date"` // UTC YYYY-MM-DD
	Tier                  DeviceTier     `json:"tier"`
	Backend               ComputeBackend `json:"backend"`
	ModelID               string         `json:"model_id"`
	ModelParamsB          float64        `json:"model_params_b"`
	PayloadHash           string         `json:"payload_hash"`
	RequiresFullPrecision bool           `json:"requires_full_precision,omitempty"`
	ConsolidationShard    bool           `json:"consolidation_shard,omitempty"`
	OrthogonalComposition bool           `json:"orthogonal_composition,omitempty"`
	Nonce                 string         `json:"nonce"`
	IssuedAt              time.Time      `json:"issued_at"`
	ExpiresAt             time.Time      `json:"expires_at"`
}

// ReceiptPayload is the canonical signed structure a community node commits to
// when returning verified work for a leased task.
type ReceiptPayload struct {
	LeaseID          string    `json:"lease_id"`
	TaskID           string    `json:"task_id"`
	TaskKind         TaskKind  `json:"task_kind"`
	DeviceID         string    `json:"device_id"`
	EpochDate        string    `json:"epoch_date"`
	Nonce            string    `json:"nonce"`
	OutputDigest     string    `json:"output_digest"`
	VerifierPassed   bool      `json:"verifier_passed"`
	VerifierPassRate float64   `json:"verifier_pass_rate"`
	FrobeniusNorm    float64   `json:"frobenius_norm"`
	CosineSimilarity float64   `json:"cosine_similarity"`
	IssuedAt         time.Time `json:"issued_at"`
}

// CanonicalReceiptPayload serializes p into a deterministic byte string covered
// by both the FIPS 204 ML-DSA-65 device signature (via poaireceipt ModelHash)
// and the rcpt-<sha256[:16]> identifier.
func CanonicalReceiptPayload(p ReceiptPayload) ([]byte, error) {
	if !isFinite(p.VerifierPassRate) || !isFinite(p.FrobeniusNorm) || !isFinite(p.CosineSimilarity) {
		return nil, errors.New("community: non-finite metric in receipt payload")
	}
	issued := p.IssuedAt.UTC().Format(time.RFC3339Nano)
	var b strings.Builder
	b.Grow(256)
	b.WriteString(receiptSigDomain)
	b.WriteByte('\n')
	b.WriteString("lease_id=" + strings.TrimSpace(p.LeaseID) + "\n")
	b.WriteString("task_id=" + strings.TrimSpace(p.TaskID) + "\n")
	b.WriteString("task_kind=" + strings.ToLower(strings.TrimSpace(string(p.TaskKind))) + "\n")
	b.WriteString("device_id=" + strings.TrimSpace(p.DeviceID) + "\n")
	b.WriteString("epoch_date=" + strings.TrimSpace(p.EpochDate) + "\n")
	b.WriteString("nonce=" + strings.TrimSpace(p.Nonce) + "\n")
	b.WriteString("output_digest=" + strings.TrimSpace(p.OutputDigest) + "\n")
	b.WriteString("verifier_passed=" + strconv.FormatBool(p.VerifierPassed) + "\n")
	b.WriteString("verifier_pass_rate=" + strconv.FormatFloat(p.VerifierPassRate, 'f', 6, 64) + "\n")
	b.WriteString("frobenius_norm=" + strconv.FormatFloat(p.FrobeniusNorm, 'f', 6, 64) + "\n")
	b.WriteString("cosine_similarity=" + strconv.FormatFloat(p.CosineSimilarity, 'f', 6, 64) + "\n")
	b.WriteString("issued_at=" + issued + "\n")
	return []byte(b.String()), nil
}

func parseEpochUint32(epochDate string) uint32 {
	digits := strings.ReplaceAll(strings.TrimSpace(epochDate), "-", "")
	if v, err := strconv.ParseUint(digits, 10, 32); err == nil && v > 0 {
		return uint32(v)
	}
	return 1
}

func derivePoAINodeID(pubRaw []byte) string {
	d := sha256.Sum256(pubRaw)
	return "node-" + hex.EncodeToString(d[:8])
}

// BuildPoAIReceipt projects a community work receipt onto the single canonical
// hanzo.ai/o11y/pkg/poaireceipt.ComputeReceipt v1 wire schema (version=1,
// sig_alg="ml-dsa-65", preimage + "hanzo-receipt-v1:" + payload_sha256).
// ModelHash carries the 64-hex SHA-256 of CanonicalReceiptPayload(p) so every
// scheduler field is cryptographically bound under poaireceipt.Verify.
func BuildPoAIReceipt(pubKeyB64 string, p ReceiptPayload) (poaireceipt.ComputeReceipt, string, error) {
	canonical, err := CanonicalReceiptPayload(p)
	if err != nil {
		return poaireceipt.ComputeReceipt{}, "", err
	}
	pubRaw, err := decodeBase64KeyOrSig(pubKeyB64, mldsa65.PublicKeySize)
	if err != nil {
		return poaireceipt.ComputeReceipt{}, "", ErrInvalidPublicKey
	}
	payloadSum := sha256.Sum256(canonical)
	modelHash := hex.EncodeToString(payloadSum[:])

	workloadID := strings.TrimSpace(p.LeaseID)
	if workloadID == "" {
		workloadID = "lease-unknown"
	}
	model := strings.ToLower(strings.TrimSpace(string(p.TaskKind))) + ":" + strings.TrimSpace(p.TaskID)
	if strings.Trim(model, ":") == "" {
		model = "community:task"
	}
	r := poaireceipt.ComputeReceipt{
		Version:      poaireceipt.ReceiptVersion,
		SigAlg:       poaireceipt.SigAlgMLDSA65,
		NodeID:       derivePoAINodeID(pubRaw),
		PublicKeyB64: base64.StdEncoding.EncodeToString(pubRaw),
		Network:      CommunityPoAINetwork,
		WorkloadID:   workloadID,
		Model:        model,
		ModelHash:    modelHash,
		InputTokens:  1,
		OutputTokens: 1,
		ComputeMs:    1,
		Epoch:        parseEpochUint32(p.EpochDate),
		IssuedAtUnix: p.IssuedAt.UTC().Unix(),
		Nonce:        strings.TrimSpace(p.Nonce),
	}
	return r, modelHash, nil
}

// ComputeReceiptID returns the canonical v1 receipt identifier `rcpt-<sha256[:16]>`.
func ComputeReceiptID(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return "rcpt-" + hex.EncodeToString(sum[:])[:16]
}

// EncodeMLDSA65PublicKey encodes a FIPS 204 ML-DSA-65 public key as unpadded base64url.
func EncodeMLDSA65PublicKey(pk *mldsa65.PublicKey) (string, error) {
	if pk == nil {
		return "", ErrInvalidPublicKey
	}
	raw, err := pk.MarshalBinary()
	if err != nil || len(raw) != mldsa65.PublicKeySize {
		return "", ErrInvalidPublicKey
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeBase64KeyOrSig(b64 string, wantLen int) ([]byte, error) {
	s := strings.TrimSpace(b64)
	if s == "" {
		return nil, errors.New("empty")
	}
	if raw, err := base64.RawURLEncoding.DecodeString(s); err == nil && len(raw) == wantLen && base64.RawURLEncoding.EncodeToString(raw) == s {
		return raw, nil
	}
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil && len(raw) == wantLen && base64.StdEncoding.EncodeToString(raw) == s {
		return raw, nil
	}
	return nil, errors.New("invalid base64 length")
}

// DecodeMLDSA65PublicKey decodes a 1952-byte FIPS 204 ML-DSA-65 public key
// (unpadded base64url or standard base64 matching hanzo.ai/o11y/pkg/poaireceipt).
func DecodeMLDSA65PublicKey(b64 string) (*mldsa65.PublicKey, error) {
	raw, err := decodeBase64KeyOrSig(b64, mldsa65.PublicKeySize)
	if err != nil {
		return nil, ErrInvalidPublicKey
	}
	var pk mldsa65.PublicKey
	if err := pk.UnmarshalBinary(raw); err != nil {
		return nil, ErrInvalidPublicKey
	}
	return &pk, nil
}

// DecodeMLDSA65Signature decodes a 3309-byte FIPS 204 ML-DSA-65 signature.
func DecodeMLDSA65Signature(b64 string) ([]byte, error) {
	raw, err := decodeBase64KeyOrSig(b64, mldsa65.SignatureSize)
	if err != nil {
		return nil, ErrInvalidSignature
	}
	return raw, nil
}

// SignReceipt signs p via the single canonical hanzo.ai/o11y/pkg/poaireceipt.Sign
// (FIPS 204 ML-DSA-65 over preimage + "hanzo-receipt-v1:" + payload_sha256)
// and returns the canonical v1 ReceiptID and base64url ML-DSA-65 signature.
func SignReceipt(priv *mldsa65.PrivateKey, p ReceiptPayload) (receiptID string, sigB64 string, err error) {
	if priv == nil {
		return "", "", ErrInvalidSignature
	}
	pk, ok := priv.Public().(*mldsa65.PublicKey)
	if !ok || pk == nil {
		return "", "", ErrInvalidPublicKey
	}
	pubB64, err := EncodeMLDSA65PublicKey(pk)
	if err != nil {
		return "", "", err
	}
	r, _, err := BuildPoAIReceipt(pubB64, p)
	if err != nil {
		return "", "", err
	}
	if err := poaireceipt.Sign(priv, pk, &r); err != nil {
		return "", "", ErrInvalidSignature
	}
	sigRaw, err := base64.StdEncoding.DecodeString(r.SignatureB64)
	if err != nil {
		return "", "", ErrInvalidSignature
	}
	return r.ReceiptID, base64.RawURLEncoding.EncodeToString(sigRaw), nil
}

// VerifyPoAIReceipt is the single canonical receipt verifier delegating
// directly to hanzo.ai/o11y/pkg/poaireceipt.Verify (zero duplicate verifier
// logic across apps/o11y and apps/network).
func VerifyPoAIReceipt(pubKeyB64 string, p ReceiptPayload, receiptID, sigB64 string) (poaireceipt.ComputeReceipt, error) {
	r, _, err := BuildPoAIReceipt(pubKeyB64, p)
	if err != nil {
		return poaireceipt.ComputeReceipt{}, err
	}
	sigRaw, err := DecodeMLDSA65Signature(sigB64)
	if err != nil {
		return poaireceipt.ComputeReceipt{}, ErrInvalidSignature
	}
	// Populate the deterministic v1 preimage digest & signature in standard base64
	// so poaireceipt.Verify independently re-hashes preimage and verifies ML-DSA-65.
	preimage := strings.Join([]string{
		"hanzo-receipt-v1",
		r.SigAlg,
		r.NodeID,
		r.Network,
		r.WorkloadID,
		r.Model,
		r.ModelHash,
		strconv.FormatUint(r.InputTokens, 10),
		strconv.FormatUint(r.OutputTokens, 10),
		strconv.FormatUint(r.ComputeMs, 10),
		strconv.FormatUint(uint64(r.Epoch), 10),
		strconv.FormatInt(r.IssuedAtUnix, 10),
		r.Nonce,
	}, "\n")
	sum := sha256.Sum256([]byte(preimage))
	r.PayloadSHA256 = hex.EncodeToString(sum[:])
	expectedID := "rcpt-" + r.PayloadSHA256[:16]
	if strings.TrimSpace(receiptID) == "" {
		r.ReceiptID = expectedID
	} else {
		r.ReceiptID = strings.TrimSpace(receiptID)
	}
	r.SignatureB64 = base64.StdEncoding.EncodeToString(sigRaw)

	allowedNodes := map[string]string{r.NodeID: r.PublicKeyB64}
	if err := poaireceipt.Verify(&r, CommunityPoAINetwork, 0, 0, allowedNodes, nil); err != nil {
		if errors.Is(err, poaireceipt.ErrTampered) && r.ReceiptID != expectedID {
			return r, ErrInvalidReceiptID
		}
		return r, ErrInvalidSignature
	}
	return r, nil
}

// ComputeFaultProofSHA256 commits to verifiable cryptographic fault evidence
// (reason, offending identity, lease, payload digest, signature, and public key)
// required before any stake slash is recorded.
func ComputeFaultProofSHA256(reason Zen8SlashReason, deviceID, leaseID, taskID, receiptID, payloadSHA256, sigB64, pubKeyB64 string) string {
	h := sha256.New()
	for _, part := range []string{
		"hanzo-fault-proof-v1",
		string(reason),
		strings.TrimSpace(deviceID),
		strings.TrimSpace(leaseID),
		strings.TrimSpace(taskID),
		strings.TrimSpace(receiptID),
		strings.TrimSpace(payloadSHA256),
		strings.TrimSpace(sigB64),
		strings.TrimSpace(pubKeyB64),
	} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SubmitReceiptRequest submits a signed receipt for a leased community task.
type SubmitReceiptRequest struct {
	ReceiptID             string         `json:"receipt_id"`
	SigAlg                string         `json:"sig_alg,omitempty"` // canonical "ml-dsa-65" (default when omitted; any other value fails closed)
	Payload               ReceiptPayload `json:"payload"`
	Signature             string         `json:"signature"` // FIPS 204 ML-DSA-65 sig, base64url/base64
	ObservedFrobeniusNorm *float64       `json:"observed_frobenius_norm,omitempty"`
	Now                   time.Time      `json:"now,omitempty"`
}

// SlashEvent records an emitted deterministic Byzantine slash (10%-25%) backed
// by verifiable cryptographic fault evidence.
type SlashEvent struct {
	DeviceID         string            `json:"device_id"`
	OwnerSubject     string            `json:"owner_subject"`
	OrgID            string            `json:"org_id"`
	LeaseID          string            `json:"lease_id,omitempty"`
	TaskID           string            `json:"task_id,omitempty"`
	ReceiptID        string            `json:"receipt_id,omitempty"`
	FaultProofSHA256 string            `json:"fault_proof_sha256"`
	Decision         Zen8SlashDecision `json:"decision"`
	StakeAmount      float64           `json:"stake_amount"`
	SlashedAmount    float64           `json:"slashed_amount"`
	OccurredAt       time.Time         `json:"occurred_at"`
	DiagnosticNote   string            `json:"diagnostic_note,omitempty"`
}

// SubmitOutcome is the server-authoritative result of SubmitReceipt.
type SubmitOutcome struct {
	Accepted         bool                      `json:"accepted"`
	Slashed          bool                      `json:"slashed"`
	ReceiptID        string                    `json:"receipt_id"`
	Evaluation       Zen8ContributorEvaluation `json:"evaluation"`
	Zen8BetaUnlocked bool                      `json:"zen8_beta_unlocked"`
	SIWeight         float64                   `json:"si_weight"`
	CreditEarned     float64                   `json:"credit_earned"`
	SlashDecision    *Zen8SlashDecision        `json:"slash_decision,omitempty"`
	SlashEvent       *SlashEvent               `json:"slash_event,omitempty"`
	AccessDecision   *Zen8BetaAccessDecision   `json:"access_decision,omitempty"`
}

// CohortBucket summarizes live node counts within a single tier or backend.
type CohortBucket struct {
	Total           int `json:"total"`
	Qualifying      int `json:"qualifying"`
	ScheduledDPlus1 int `json:"scheduled_d_plus_1"`
	EligibleNextDay int `json:"eligible_next_day"`
	CommittedEpoch  int `json:"committed_epoch"`
	ActiveCredited  int `json:"active_credited"`
	EpochForfeited  int `json:"epoch_forfeited"`
	Suspended       int `json:"suspended"`
	Slashed         int `json:"slashed"`
	OptedOut        int `json:"opted_out"`
}

// CohortSummary is the point-in-time snapshot returned by CohortSnapshot.
type CohortSummary struct {
	Timestamp       time.Time                       `json:"timestamp"`
	TotalNodes      int                             `json:"total_nodes"`
	Qualifying      int                             `json:"qualifying"`
	ScheduledDPlus1 int                             `json:"scheduled_d_plus_1"`
	EligibleNextDay int                             `json:"eligible_next_day"`
	CommittedEpoch  int                             `json:"committed_epoch"`
	ActiveCredited  int                             `json:"active_credited"`
	EpochForfeited  int                             `json:"epoch_forfeited"`
	Suspended       int                             `json:"suspended"`
	Slashed         int                             `json:"slashed"`
	OptedOut        int                             `json:"opted_out"`
	ByTier          map[DeviceTier]CohortBucket     `json:"by_tier"`
	ByBackend       map[ComputeBackend]CohortBucket `json:"by_backend"`
	ByTeeTier       map[string]CohortBucket         `json:"by_tee_tier,omitempty"`
	PendingTasks    int                             `json:"pending_tasks"`
	ActiveLeases    int                             `json:"active_leases"`
	CompletedTasks  int                             `json:"completed_tasks"`
	SlashEvents     int                             `json:"slash_events"`
}

// CommunitySchedulerConfig configures bounds and defaults for CommunityScheduler.
type CommunitySchedulerConfig struct {
	LeaseTTL            time.Duration
	MaxFrobeniusNorm    float64
	MinCosineSimilarity float64
	MinVerifierPassRate float64
	NormSpoofTolerance  float64
	Now                 func() time.Time
}

type queuedTask struct {
	task       CommunityTask
	enqueuedAt int64
	leasedBy   string // lease_id when leased
	completed  bool
}

type activeLease struct {
	lease TaskLease
	task  CommunityTask
}

// CommunityScheduler implements the zero-trust typed community pull-queue
// composed directly on top of Zen 8 Beta's 48h / >99% availability / D+1 cohort
// state machine (EvaluateZen8Contributor), ComputeSIWeight, and EvaluateSlash.
type CommunityScheduler struct {
	mu  sync.Mutex
	cfg CommunitySchedulerConfig

	nodes          map[string]*CommunityNode
	tasks          map[string]*queuedTask
	taskOrder      []string
	leases         map[string]*activeLease
	expiredLeases  map[string]string // leaseID -> deviceID (expired leases never slash)
	consumedNonces map[string]string // nonce -> deviceID
	slashLog       []SlashEvent
	seq            int64
}

// NewCommunityScheduler constructs an initialized CommunityScheduler with safe defaults.
func NewCommunityScheduler(cfg CommunitySchedulerConfig) *CommunityScheduler {
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = DefaultCommunityLeaseTTL
	}
	if cfg.MaxFrobeniusNorm <= 0 {
		cfg.MaxFrobeniusNorm = DefaultMaxFrobeniusNorm
	}
	if cfg.MinCosineSimilarity == 0 {
		cfg.MinCosineSimilarity = DefaultMinCosineSimilarity
	}
	if cfg.MinVerifierPassRate <= 0 {
		cfg.MinVerifierPassRate = DefaultMinVerifierPassRate
	}
	if cfg.NormSpoofTolerance <= 0 {
		cfg.NormSpoofTolerance = DefaultNormSpoofTolerance
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &CommunityScheduler{
		cfg:            cfg,
		nodes:          make(map[string]*CommunityNode),
		tasks:          make(map[string]*queuedTask),
		leases:         make(map[string]*activeLease),
		expiredLeases:  make(map[string]string),
		consumedNonces: make(map[string]string),
	}
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// RegisterNode registers or updates a community node's public compute profile.
// Fail-closed: rejects any device whose share_scope != "network", invalid
// FIPS 204 ML-DSA-65 public key, or unsupported backend.
func (s *CommunityScheduler) RegisterNode(node CommunityNode) error {
	deviceID := strings.TrimSpace(node.Device.DeviceID)
	if deviceID == "" {
		return errors.New("community: device_id is required")
	}
	scope := strings.ToLower(strings.TrimSpace(node.ShareScope))
	if scope != CommunityShareScope {
		return ErrNotNetworkScoped
	}
	if _, err := DecodeMLDSA65PublicKey(node.PublicKey); err != nil {
		return err
	}
	backend := normalizeBackend(node.Backend)
	tier, err := ClassifyDeviceTier(backend, node.MemoryGB)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	node.Device.DeviceID = deviceID
	node.ShareScope = scope
	node.Backend = backend
	node.Tier = tier
	node.TeeTier = strings.ToLower(strings.TrimSpace(node.TeeTier))
	node.CompositeAttestationRoot = strings.ToLower(strings.TrimSpace(node.CompositeAttestationRoot))
	node.WorkloadClasses = slices.Clone(node.WorkloadClasses)

	if existing, ok := s.nodes[deviceID]; ok {
		// Preserve server-authoritative slash state, heartbeats, and verified receipts.
		node.Device.Slashed = existing.Device.Slashed || node.Device.Slashed
		node.Device.PreviouslyActive = existing.Device.PreviouslyActive || node.Device.PreviouslyActive
		if len(node.Heartbeats) == 0 {
			node.Heartbeats = slices.Clone(existing.Heartbeats)
		}
		if len(node.Receipts) == 0 {
			node.Receipts = slices.Clone(existing.Receipts)
		}
	} else {
		node.Heartbeats = slices.Clone(node.Heartbeats)
		node.Receipts = slices.Clone(node.Receipts)
	}
	cp := node
	s.nodes[deviceID] = &cp
	return nil
}

// UpdateNodeShareScope updates a registered node's share_scope. Moving a device
// away from "network" (e.g. back to "private") immediately stops community leasing.
func (s *CommunityScheduler) UpdateNodeShareScope(deviceID, shareScope string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	node, ok := s.nodes[strings.TrimSpace(deviceID)]
	if !ok {
		return ErrNodeNotFound
	}
	node.ShareScope = strings.ToLower(strings.TrimSpace(shareScope))
	return nil
}

// RecordHeartbeats appends signed heartbeat samples for availability accounting.
func (s *CommunityScheduler) RecordHeartbeats(hbs []Zen8Heartbeat) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, hb := range hbs {
		node, ok := s.nodes[strings.TrimSpace(hb.DeviceID)]
		if !ok {
			return fmt.Errorf("%w: %s", ErrNodeNotFound, hb.DeviceID)
		}
		node.Heartbeats = append(node.Heartbeats, hb)
	}
	return nil
}

// EnqueueTask adds a typed compute task to the community pull-queue.
// Unconditionally rejects shell/exec/command workloads and blind_holdout tasks.
func (s *CommunityScheduler) EnqueueTask(task CommunityTask) error {
	if err := ValidateCommunityTask(task); err != nil {
		return err
	}
	task.TaskID = strings.TrimSpace(task.TaskID)
	task.Kind = TaskKind(strings.ToLower(strings.TrimSpace(string(task.Kind))))
	for i := range task.AllowedBackends {
		task.AllowedBackends[i] = normalizeBackend(task.AllowedBackends[i])
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.tasks[task.TaskID]; dup {
		return fmt.Errorf("community: duplicate task_id %q", task.TaskID)
	}
	s.seq++
	s.tasks[task.TaskID] = &queuedTask{task: task, enqueuedAt: s.seq}
	s.taskOrder = append(s.taskOrder, task.TaskID)
	return nil
}

func (s *CommunityScheduler) reclaimExpiredLocked(now time.Time) {
	if s.expiredLeases == nil {
		s.expiredLeases = make(map[string]string)
	}
	for leaseID, al := range s.leases {
		if !now.Before(al.lease.ExpiresAt) {
			if qt, ok := s.tasks[al.lease.TaskID]; ok && qt.leasedBy == leaseID && !qt.completed {
				qt.leasedBy = ""
			}
			s.expiredLeases[leaseID] = al.lease.DeviceID
			delete(s.leases, leaseID)
		}
	}
}

// LeaseTask verifies device opt-in, share_scope == "network", >=24h >99% Stage-1
// qualification, strict UTC D+1 cohort open status, and tier/backend compatibility,
// then issues a time-bounded, nonce-bound TaskLease.
func (s *CommunityScheduler) LeaseTask(req LeaseRequest) (*TaskLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := req.Now.UTC()
	if now.IsZero() {
		now = s.cfg.Now().UTC()
	}

	deviceID := strings.TrimSpace(req.DeviceID)
	node, ok := s.nodes[deviceID]
	if !ok {
		return nil, ErrNodeNotFound
	}
	if req.ShareScope != "" && strings.ToLower(strings.TrimSpace(req.ShareScope)) != CommunityShareScope {
		return nil, ErrNotNetworkScoped
	}
	if node.ShareScope != CommunityShareScope {
		return nil, ErrNotNetworkScoped
	}
	if node.Device.Slashed || node.Device.Strikes > 0 {
		return nil, ErrNodeSlashed
	}
	if !node.Device.OptedIn || !node.Device.ConsentSigned {
		return nil, ErrNodeNotOptedIn
	}

	backend := node.Backend
	if req.Backend != "" {
		b := normalizeBackend(req.Backend)
		if !IsValidBackend(b) || b != node.Backend {
			return nil, ErrUnsupportedBackend
		}
		backend = b
	}

	// Evaluate strict 48h / >99% / D+1 cohort state machine.
	eval := EvaluateZen8Contributor(node.Device, node.Heartbeats, node.Receipts, now)
	switch eval.State {
	case Slashed, Suspended:
		return nil, ErrNodeSlashed
	case OptedOut:
		return nil, ErrNodeNotOptedIn
	case Qualifying24h:
		return nil, ErrStage1Unqualified
	case EligibleNextDay:
		// Stage 1 qualified on UTC Day D -> locked for UTC Day D+1 (no mid-epoch pop-on).
		return nil, ErrCohortNotOpen
	case EpochForfeited:
		return nil, ErrStage1Unqualified
	case CommittedEpoch, ActiveCredited:
		// Eligible to lease tasks for the live UTC epoch.
	default:
		return nil, ErrStage1Unqualified
	}

	s.reclaimExpiredLocked(now)

	// Pick highest-priority (tie-break FIFO) pending task matching this device's tier/backend.
	var best *queuedTask
	for _, tid := range s.taskOrder {
		qt := s.tasks[tid]
		if qt == nil || qt.completed || qt.leasedBy != "" {
			continue
		}
		if err := TierAllowsTask(node.Tier, backend, node.MemoryGB, qt.task); err != nil {
			continue
		}
		if best == nil || qt.task.Priority > best.task.Priority ||
			(qt.task.Priority == best.task.Priority && qt.enqueuedAt < best.enqueuedAt) {
			best = qt
		}
	}
	if best == nil {
		return nil, ErrNoMatchingTask
	}

	leaseHex, err := randomHex(12)
	if err != nil {
		return nil, fmt.Errorf("community: mint lease id: %w", err)
	}
	nonce, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("community: mint nonce: %w", err)
	}

	lease := TaskLease{
		LeaseID:               "clse_" + leaseHex,
		TaskID:                best.task.TaskID,
		TaskKind:              best.task.Kind,
		DeviceID:              node.Device.DeviceID,
		EpochDate:             now.Format("2006-01-02"),
		Tier:                  node.Tier,
		Backend:               backend,
		ModelID:               best.task.ModelID,
		ModelParamsB:          best.task.ModelParamsB,
		PayloadHash:           best.task.PayloadHash,
		RequiresFullPrecision: best.task.RequiresFullPrecision,
		ConsolidationShard:    best.task.ConsolidationShard,
		OrthogonalComposition: best.task.OrthogonalComposition,
		Nonce:                 nonce,
		IssuedAt:              now,
		ExpiresAt:             now.Add(s.cfg.LeaseTTL),
	}
	best.leasedBy = lease.LeaseID
	s.leases[lease.LeaseID] = &activeLease{lease: lease, task: best.task}
	return &lease, nil
}

func (s *CommunityScheduler) applySlashLocked(
	node *CommunityNode,
	reason Zen8SlashReason,
	leaseID, taskID, receiptID, faultProofSHA256, note string,
	now time.Time,
) *SubmitOutcome {
	decision := EvaluateSlash(reason)
	node.Device.Slashed = true

	// Release active lease if held by this slashed node so honest nodes can take the task.
	if al, ok := s.leases[leaseID]; ok && al.lease.DeviceID == node.Device.DeviceID {
		if qt, ok := s.tasks[al.lease.TaskID]; ok && qt.leasedBy == leaseID && !qt.completed {
			qt.leasedBy = ""
		}
		delete(s.leases, leaseID)
	}

	ev := SlashEvent{
		DeviceID:         node.Device.DeviceID,
		OwnerSubject:     node.Device.OwnerSubject,
		OrgID:            node.Device.OrgID,
		LeaseID:          leaseID,
		TaskID:           taskID,
		ReceiptID:        receiptID,
		FaultProofSHA256: faultProofSHA256,
		Decision:         decision,
		StakeAmount:      node.Device.StakeAmount,
		SlashedAmount:    decision.SlashedAmount(node.Device.StakeAmount),
		OccurredAt:       now,
		DiagnosticNote:   note,
	}
	s.slashLog = append(s.slashLog, ev)

	eval := EvaluateZen8Contributor(node.Device, node.Heartbeats, node.Receipts, now)
	access := CheckZen8BetaAccess(context.Background(), Zen8BetaAccessRequest{
		Subject:     node.Device.OwnerSubject,
		OrgID:       node.Device.OrgID,
		Now:         now,
		Devices:     []Zen8ContributorDevice{node.Device},
		Evaluations: map[string]Zen8ContributorEvaluation{node.Device.DeviceID: eval},
	})

	return &SubmitOutcome{
		Accepted:         false,
		Slashed:          true,
		ReceiptID:        receiptID,
		Evaluation:       eval,
		Zen8BetaUnlocked: false,
		SIWeight:         0,
		CreditEarned:     0,
		SlashDecision:    &decision,
		SlashEvent:       &ev,
		AccessDecision:   &access,
	}
}

// SubmitReceipt verifies the canonical FIPS 204 ML-DSA-65 signed receipt
// (`rcpt-<sha256[:16]>` under `"hanzo-receipt-v1:" + payloadSHA256`), non-replay
// nonce, active lease match, deterministic verifier pass, and Frobenius norm /
// cosine poisoning bounds.
//
// Fault-proof slashing invariant: network partitions, transient timeouts, and
// expired or evicted leases NEVER slash a node (returning ErrLeaseExpired or
// ErrLeaseNotFound). Every slash requires verifiable cryptographic fault
// evidence committed to FaultProofSHA256.
func (s *CommunityScheduler) SubmitReceipt(req SubmitReceiptRequest) (*SubmitOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := req.Now.UTC()
	if now.IsZero() {
		now = s.cfg.Now().UTC()
	}

	if alg := strings.ToLower(strings.TrimSpace(req.SigAlg)); alg != "" && alg != ReceiptSigAlgMLDSA65 {
		return nil, fmt.Errorf("%w: unsupported sig_alg %q (require %q)", ErrInvalidSignature, req.SigAlg, ReceiptSigAlgMLDSA65)
	}

	deviceID := strings.TrimSpace(req.Payload.DeviceID)
	node, ok := s.nodes[deviceID]
	if !ok {
		return nil, ErrNodeNotFound
	}
	if node.Device.Slashed {
		return nil, ErrNodeSlashed
	}

	nonce := strings.TrimSpace(req.Payload.Nonce)
	leaseID := strings.TrimSpace(req.Payload.LeaseID)

	// 1. Replay fraud check: a cryptographically valid poaireceipt v1 ML-DSA-65
	// receipt reusing an already-consumed nonce is irrefutable fault evidence.
	if nonce != "" {
		if _, replayed := s.consumedNonces[nonce]; replayed {
			vr, err := VerifyPoAIReceipt(node.PublicKey, req.Payload, req.ReceiptID, req.Signature)
			if err != nil {
				return nil, err
			}
			proof := ComputeFaultProofSHA256(SlashReasonReplayFraud, deviceID, leaseID, req.Payload.TaskID, vr.ReceiptID, vr.PayloadSHA256, req.Signature, node.PublicKey)
			return s.applySlashLocked(node, SlashReasonReplayFraud, leaseID, req.Payload.TaskID, vr.ReceiptID, proof, "replayed lease nonce signed by device key", now), nil
		}
	}

	// 2. Active lease check BEFORE slashing: expired or missing/evicted leases
	// (e.g. network partition or transient timeout) NEVER trigger a stake slash.
	al, ok := s.leases[leaseID]
	if !ok {
		if _, expired := s.expiredLeases[leaseID]; expired {
			return nil, ErrLeaseExpired
		}
		return nil, ErrLeaseNotFound
	}
	if now.After(al.lease.ExpiresAt) {
		if qt, ok := s.tasks[al.lease.TaskID]; ok && qt.leasedBy == al.lease.LeaseID && !qt.completed {
			qt.leasedBy = ""
		}
		if s.expiredLeases == nil {
			s.expiredLeases = make(map[string]string)
		}
		s.expiredLeases[al.lease.LeaseID] = al.lease.DeviceID
		delete(s.leases, al.lease.LeaseID)
		return nil, ErrLeaseExpired
	}
	if al.lease.DeviceID != node.Device.DeviceID {
		return nil, ErrLeaseMismatch
	}

	// 3. NaN/Inf poisoning on an active lease bound to this device.
	if !isFinite(req.Payload.FrobeniusNorm) || !isFinite(req.Payload.CosineSimilarity) || !isFinite(req.Payload.VerifierPassRate) {
		rawSum := sha256.Sum256([]byte(fmt.Sprintf("%+v", req.Payload)))
		proof := ComputeFaultProofSHA256(SlashReasonNaNInfPoisoning, deviceID, al.lease.LeaseID, al.lease.TaskID, req.ReceiptID, hex.EncodeToString(rawSum[:]), req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonNaNInfPoisoning, al.lease.LeaseID, al.lease.TaskID, req.ReceiptID, proof, "non-finite metric in receipt", now), nil
	}
	if req.ObservedFrobeniusNorm != nil && !isFinite(*req.ObservedFrobeniusNorm) {
		rawSum := sha256.Sum256([]byte(fmt.Sprintf("%+v", req.Payload)))
		proof := ComputeFaultProofSHA256(SlashReasonNaNInfPoisoning, deviceID, al.lease.LeaseID, al.lease.TaskID, req.ReceiptID, hex.EncodeToString(rawSum[:]), req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonNaNInfPoisoning, al.lease.LeaseID, al.lease.TaskID, req.ReceiptID, proof, "non-finite observed frobenius norm", now), nil
	}

	// 4. Canonical v1 receipt verification via hanzo.ai/o11y/pkg/poaireceipt.Verify.
	vr, err := VerifyPoAIReceipt(node.PublicKey, req.Payload, req.ReceiptID, req.Signature)
	if err != nil {
		if errors.Is(err, ErrInvalidPublicKey) {
			return nil, err
		}
		if errors.Is(err, ErrInvalidReceiptID) {
			// Verify the underlying signature over the expected receipt_id first so
			// receipt_id tampering is distinguished cleanly from forged signature.
			if vrSig, serr := VerifyPoAIReceipt(node.PublicKey, req.Payload, "", req.Signature); serr == nil {
				proof := ComputeFaultProofSHA256(SlashReasonForgedReceipt, deviceID, al.lease.LeaseID, al.lease.TaskID, req.ReceiptID, vrSig.PayloadSHA256, req.Signature, node.PublicKey)
				return s.applySlashLocked(node, SlashReasonForgedReceipt, al.lease.LeaseID, al.lease.TaskID, req.ReceiptID, proof, "receipt_id mismatch with canonical v1 digest", now), nil
			}
		}
		payloadSHA := vr.PayloadSHA256
		if payloadSHA == "" {
			rawSum := sha256.Sum256([]byte(fmt.Sprintf("%+v", req.Payload)))
			payloadSHA = hex.EncodeToString(rawSum[:])
		}
		rcptID := vr.ReceiptID
		if rcptID == "" {
			rcptID = req.ReceiptID
		}
		proof := ComputeFaultProofSHA256(SlashReasonForgedSignature, deviceID, al.lease.LeaseID, al.lease.TaskID, rcptID, payloadSHA, req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonForgedSignature, al.lease.LeaseID, al.lease.TaskID, rcptID, proof, "poaireceipt.Verify ml-dsa-65 verification failed", now), nil
	}
	expectedID := vr.ReceiptID
	payloadSHA := vr.PayloadSHA256

	// Signature is cryptographically bound to node's ML-DSA-65 private key via poaireceipt.Verify.
	if nonce == "" ||
		al.lease.TaskID != req.Payload.TaskID ||
		al.lease.TaskKind != req.Payload.TaskKind ||
		al.lease.Nonce != nonce ||
		al.lease.EpochDate != req.Payload.EpochDate {
		proof := ComputeFaultProofSHA256(SlashReasonForgedReceipt, deviceID, al.lease.LeaseID, al.lease.TaskID, expectedID, payloadSHA, req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonForgedReceipt, al.lease.LeaseID, al.lease.TaskID, expectedID, proof, "signed receipt fields do not match issued lease", now), nil
	}

	// 5. Norm spoofing, Frobenius norm cap, cosine poisoning, and deterministic verifier checks.
	if req.Payload.FrobeniusNorm < 0 {
		proof := ComputeFaultProofSHA256(SlashReasonNormSpoofing, deviceID, al.lease.LeaseID, al.lease.TaskID, expectedID, payloadSHA, req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonNormSpoofing, al.lease.LeaseID, al.lease.TaskID, expectedID, proof, "negative frobenius norm", now), nil
	}
	if req.ObservedFrobeniusNorm != nil {
		if *req.ObservedFrobeniusNorm < 0 || math.Abs(*req.ObservedFrobeniusNorm-req.Payload.FrobeniusNorm) > s.cfg.NormSpoofTolerance {
			proof := ComputeFaultProofSHA256(SlashReasonNormSpoofing, deviceID, al.lease.LeaseID, al.lease.TaskID, expectedID, payloadSHA, req.Signature, node.PublicKey)
			return s.applySlashLocked(node, SlashReasonNormSpoofing, al.lease.LeaseID, al.lease.TaskID, expectedID, proof, "claimed frobenius norm diverges from verifier measurement", now), nil
		}
	}
	maxNorm := al.task.MaxFrobeniusNorm
	if maxNorm <= 0 {
		maxNorm = s.cfg.MaxFrobeniusNorm
	}
	if req.Payload.FrobeniusNorm > maxNorm {
		proof := ComputeFaultProofSHA256(SlashReasonNormExceedsCap, deviceID, al.lease.LeaseID, al.lease.TaskID, expectedID, payloadSHA, req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonNormExceedsCap, al.lease.LeaseID, al.lease.TaskID, expectedID, proof, fmt.Sprintf("frobenius_norm %.4f > %.4f", req.Payload.FrobeniusNorm, maxNorm), now), nil
	}

	minCos := al.task.MinCosineSimilarity
	if minCos == 0 {
		minCos = s.cfg.MinCosineSimilarity
	}
	if req.Payload.CosineSimilarity < minCos || req.Payload.CosineSimilarity > 1.0001 || req.Payload.CosineSimilarity < -1.0001 {
		proof := ComputeFaultProofSHA256(SlashReasonCosineOutlier, deviceID, al.lease.LeaseID, al.lease.TaskID, expectedID, payloadSHA, req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonCosineOutlier, al.lease.LeaseID, al.lease.TaskID, expectedID, proof, fmt.Sprintf("cosine_similarity %.4f outside [%.4f, 1.0]", req.Payload.CosineSimilarity, minCos), now), nil
	}

	minPass := al.task.MinVerifierPassRate
	if minPass <= 0 {
		minPass = s.cfg.MinVerifierPassRate
	}
	if !req.Payload.VerifierPassed || req.Payload.VerifierPassRate < minPass {
		proof := ComputeFaultProofSHA256(SlashReasonLowVerifierPassRate, deviceID, al.lease.LeaseID, al.lease.TaskID, expectedID, payloadSHA, req.Signature, node.PublicKey)
		return s.applySlashLocked(node, SlashReasonLowVerifierPassRate, al.lease.LeaseID, al.lease.TaskID, expectedID, proof, fmt.Sprintf("verifier_passed=%v pass_rate=%.4f < %.4f", req.Payload.VerifierPassed, req.Payload.VerifierPassRate, minPass), now), nil
	}

	// 6. Verified pass: consume nonce, close lease, mark task complete, append Zen8WorkReceipt.
	s.consumedNonces[nonce] = node.Device.DeviceID
	delete(s.leases, al.lease.LeaseID)
	if qt, ok := s.tasks[al.lease.TaskID]; ok {
		qt.completed = true
		qt.leasedBy = ""
	}

	issuedAt := req.Payload.IssuedAt.UTC()
	if issuedAt.IsZero() {
		issuedAt = now
	}
	node.Receipts = append(node.Receipts, Zen8WorkReceipt{
		ReceiptID: expectedID,
		DeviceID:  node.Device.DeviceID,
		EpochDate: al.lease.EpochDate,
		IssuedAt:  issuedAt,
		Verified:  true,
	})

	forwardVerifiedCommunityPoAIReceipt(node, al.lease, vr, issuedAt)

	eval := EvaluateZen8Contributor(node.Device, node.Heartbeats, node.Receipts, now)
	if eval.State == ActiveCredited {
		node.Device.PreviouslyActive = true
	}
	access := CheckZen8BetaAccess(context.Background(), Zen8BetaAccessRequest{
		Subject:     node.Device.OwnerSubject,
		OrgID:       node.Device.OrgID,
		Now:         now,
		Devices:     []Zen8ContributorDevice{node.Device},
		Evaluations: map[string]Zen8ContributorEvaluation{node.Device.DeviceID: eval},
	})

	return &SubmitOutcome{
		Accepted:         true,
		Slashed:          false,
		ReceiptID:        expectedID,
		Evaluation:       eval,
		Zen8BetaUnlocked: eval.Zen8BetaUnlocked,
		SIWeight:         eval.SIWeight,
		CreditEarned:     eval.CreditEarned,
		AccessDecision:   &access,
	}, nil
}

// forwardVerifiedCommunityPoAIReceipt dispatches an independently verified
// canonical FIPS 204 ML-DSA-65 community receipt to cloud's process-wide PoAI
// receipt sink when configured (zero-overhead when unset, strictly non-blocking).
func forwardVerifiedCommunityPoAIReceipt(
	node *CommunityNode,
	lease TaskLease,
	vr poaireceipt.ComputeReceipt,
	issuedAt time.Time,
) {
	if cloud.CurrentPoAIReceiptSink() == nil {
		return
	}
	op := zip.Op{
		Method:      http.MethodPost,
		Path:        "/v1/network/tasks/submit",
		OperationID: "community_task_submit",
	}
	var durationMs int64
	if !lease.IssuedAt.IsZero() && !issuedAt.Before(lease.IssuedAt) {
		durationMs = issuedAt.Sub(lease.IssuedAt).Milliseconds()
	}
	if durationMs <= 0 {
		durationMs = int64(vr.ComputeMs)
	}
	cloud.DispatchPoAIReceipt(context.Background(), cloud.ComputeOpReceipt{
		OperationID:   op.OperationID,
		Method:        op.Method,
		Path:          op.Path,
		SchemaHash:    cloud.ComputeOpSchemaHash(op),
		Org:           node.Device.OrgID,
		Actor:         node.Device.OwnerSubject,
		DurationMs:    durationMs,
		Status:        "ok",
		EmittedAt:     issuedAt.UTC(),
		ReceiptID:     vr.ReceiptID,
		NodeID:        vr.NodeID,
		Network:       vr.Network,
		WorkloadID:    vr.WorkloadID,
		Model:         vr.Model,
		ModelHash:     vr.ModelHash,
		InputTokens:   vr.InputTokens,
		OutputTokens:  vr.OutputTokens,
		Epoch:         vr.Epoch,
		Nonce:         vr.Nonce,
		PayloadSHA256: vr.PayloadSHA256,
		SigAlg:        vr.SigAlg,
		Verified:      true,
	})
}

// EvaluateNode evaluates a registered community node at now and returns both its
// Zen8ContributorEvaluation and Two-Path Zen8BetaAccessDecision.
func (s *CommunityScheduler) EvaluateNode(deviceID string, now time.Time) (Zen8ContributorEvaluation, Zen8BetaAccessDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.IsZero() {
		now = s.cfg.Now().UTC()
	}
	node, ok := s.nodes[strings.TrimSpace(deviceID)]
	if !ok {
		return Zen8ContributorEvaluation{}, Zen8BetaAccessDecision{}, ErrNodeNotFound
	}
	eval := EvaluateZen8Contributor(node.Device, node.Heartbeats, node.Receipts, now)
	if eval.State == ActiveCredited {
		node.Device.PreviouslyActive = true
	}
	access := CheckZen8BetaAccess(context.Background(), Zen8BetaAccessRequest{
		Subject:     node.Device.OwnerSubject,
		OrgID:       node.Device.OrgID,
		Now:         now,
		Devices:     []Zen8ContributorDevice{node.Device},
		Evaluations: map[string]Zen8ContributorEvaluation{node.Device.DeviceID: eval},
	})
	return eval, access, nil
}

// SlashEvents returns a copy of all deterministic Byzantine slash events recorded.
func (s *CommunityScheduler) SlashEvents() []SlashEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.slashLog)
}

func addToBucket(b *CohortBucket, st Zen8ContributorState) {
	b.Total++
	switch st {
	case Qualifying24h:
		b.Qualifying++
	case EligibleNextDay:
		b.EligibleNextDay++
		b.ScheduledDPlus1++
	case CommittedEpoch:
		b.CommittedEpoch++
		b.ScheduledDPlus1++
	case ActiveCredited:
		b.ActiveCredited++
	case EpochForfeited:
		b.EpochForfeited++
	case Suspended:
		b.Suspended++
	case Slashed:
		b.Slashed++
	case OptedOut:
		b.OptedOut++
	}
}

// CohortSnapshot returns live counts of qualifying, D+1 scheduled, and active
// 48h-credited community nodes broken down by device tier and compute backend.
func (s *CommunityScheduler) CohortSnapshot(now time.Time) CohortSummary {
	s.mu.Lock()
	defer s.mu.Unlock()

	if now.IsZero() {
		now = s.cfg.Now().UTC()
	} else {
		now = now.UTC()
	}
	s.reclaimExpiredLocked(now)

	summary := CohortSummary{
		Timestamp:    now,
		ByTier:       make(map[DeviceTier]CohortBucket),
		ByBackend:    make(map[ComputeBackend]CohortBucket),
		ByTeeTier:    make(map[string]CohortBucket),
		ActiveLeases: len(s.leases),
		SlashEvents:  len(s.slashLog),
	}

	for _, qt := range s.tasks {
		if qt.completed {
			summary.CompletedTasks++
		} else if qt.leasedBy == "" {
			summary.PendingTasks++
		}
	}

	ids := make([]string, 0, len(s.nodes))
	for id := range s.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		node := s.nodes[id]
		if node.ShareScope != CommunityShareScope {
			continue
		}
		eval := EvaluateZen8Contributor(node.Device, node.Heartbeats, node.Receipts, now)
		summary.TotalNodes++
		switch eval.State {
		case Qualifying24h:
			summary.Qualifying++
		case EligibleNextDay:
			summary.EligibleNextDay++
			summary.ScheduledDPlus1++
		case CommittedEpoch:
			summary.CommittedEpoch++
			summary.ScheduledDPlus1++
		case ActiveCredited:
			summary.ActiveCredited++
		case EpochForfeited:
			summary.EpochForfeited++
		case Suspended:
			summary.Suspended++
		case Slashed:
			summary.Slashed++
		case OptedOut:
			summary.OptedOut++
		}

		tb := summary.ByTier[node.Tier]
		addToBucket(&tb, eval.State)
		summary.ByTier[node.Tier] = tb

		bb := summary.ByBackend[node.Backend]
		addToBucket(&bb, eval.State)
		summary.ByBackend[node.Backend] = bb

		if tt := strings.ToLower(strings.TrimSpace(node.TeeTier)); tt != "" {
			teeb := summary.ByTeeTier[tt]
			addToBucket(&teeb, eval.State)
			summary.ByTeeTier[tt] = teeb
		}
	}
	return summary
}

// CommunityQueuedTask is the durable snapshot representation of a queued task.
type CommunityQueuedTask struct {
	Task       CommunityTask `json:"task"`
	EnqueuedAt int64         `json:"enqueued_at"`
	LeasedBy   string        `json:"leased_by,omitempty"`
	Completed  bool          `json:"completed,omitempty"`
}

// CommunityActiveLease is the durable snapshot representation of an active task lease.
type CommunityActiveLease struct {
	Lease TaskLease     `json:"lease"`
	Task  CommunityTask `json:"task"`
}

// CommunitySnapshot captures the complete durable state of a CommunityScheduler
// for persistence across daemon/pod restarts.
type CommunitySnapshot struct {
	Nodes          []CommunityNode        `json:"nodes"`
	Tasks          []CommunityQueuedTask  `json:"tasks"`
	Leases         []CommunityActiveLease `json:"leases"`
	ConsumedNonces map[string]string      `json:"consumed_nonces"`
	SlashLog       []SlashEvent           `json:"slash_log"`
	Seq            int64                  `json:"seq"`
}

// GetNode returns a deep copy of the registered community node for deviceID.
func (s *CommunityScheduler) GetNode(deviceID string) (CommunityNode, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	node, ok := s.nodes[strings.TrimSpace(deviceID)]
	if !ok {
		return CommunityNode{}, false
	}
	cp := *node
	cp.Heartbeats = slices.Clone(node.Heartbeats)
	cp.Receipts = slices.Clone(node.Receipts)
	return cp, true
}

// GetLease returns a copy of an active task lease by leaseID.
func (s *CommunityScheduler) GetLease(leaseID string) (TaskLease, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	al, ok := s.leases[strings.TrimSpace(leaseID)]
	if !ok {
		return TaskLease{}, false
	}
	return al.lease, true
}

// ExportSnapshot returns a deterministic deep copy of all scheduler state for
// durable SQL persistence.
func (s *CommunityScheduler) ExportSnapshot() CommunitySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	nodeIDs := make([]string, 0, len(s.nodes))
	for id := range s.nodes {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Strings(nodeIDs)
	nodes := make([]CommunityNode, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		n := *s.nodes[id]
		n.Heartbeats = slices.Clone(n.Heartbeats)
		n.Receipts = slices.Clone(n.Receipts)
		nodes = append(nodes, n)
	}

	tasks := make([]CommunityQueuedTask, 0, len(s.taskOrder))
	for _, tid := range s.taskOrder {
		qt := s.tasks[tid]
		if qt == nil {
			continue
		}
		t := qt.task
		t.AllowedBackends = slices.Clone(qt.task.AllowedBackends)
		tasks = append(tasks, CommunityQueuedTask{
			Task:       t,
			EnqueuedAt: qt.enqueuedAt,
			LeasedBy:   qt.leasedBy,
			Completed:  qt.completed,
		})
	}

	leaseIDs := make([]string, 0, len(s.leases))
	for id := range s.leases {
		leaseIDs = append(leaseIDs, id)
	}
	sort.Strings(leaseIDs)
	leases := make([]CommunityActiveLease, 0, len(leaseIDs))
	for _, id := range leaseIDs {
		al := s.leases[id]
		t := al.task
		t.AllowedBackends = slices.Clone(al.task.AllowedBackends)
		leases = append(leases, CommunityActiveLease{
			Lease: al.lease,
			Task:  t,
		})
	}

	nonces := make(map[string]string, len(s.consumedNonces))
	for k, v := range s.consumedNonces {
		nonces[k] = v
	}

	return CommunitySnapshot{
		Nodes:          nodes,
		Tasks:          tasks,
		Leases:         leases,
		ConsumedNonces: nonces,
		SlashLog:       slices.Clone(s.slashLog),
		Seq:            s.seq,
	}
}

// RestoreSnapshot replaces the scheduler's in-memory state from a persisted
// snapshot (used when hydrating from durable SQL on startup).
func (s *CommunityScheduler) RestoreSnapshot(snap CommunitySnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.nodes = make(map[string]*CommunityNode, len(snap.Nodes))
	for _, n := range snap.Nodes {
		cp := n
		cp.Heartbeats = slices.Clone(n.Heartbeats)
		cp.Receipts = slices.Clone(n.Receipts)
		s.nodes[cp.Device.DeviceID] = &cp
	}

	s.tasks = make(map[string]*queuedTask, len(snap.Tasks))
	s.taskOrder = make([]string, 0, len(snap.Tasks))
	var maxSeq int64
	for _, qt := range snap.Tasks {
		t := qt.Task
		t.AllowedBackends = slices.Clone(qt.Task.AllowedBackends)
		s.tasks[t.TaskID] = &queuedTask{
			task:       t,
			enqueuedAt: qt.EnqueuedAt,
			leasedBy:   qt.LeasedBy,
			completed:  qt.Completed,
		}
		s.taskOrder = append(s.taskOrder, t.TaskID)
		if qt.EnqueuedAt > maxSeq {
			maxSeq = qt.EnqueuedAt
		}
	}

	s.leases = make(map[string]*activeLease, len(snap.Leases))
	s.expiredLeases = make(map[string]string)
	for _, al := range snap.Leases {
		t := al.Task
		t.AllowedBackends = slices.Clone(al.Task.AllowedBackends)
		s.leases[al.Lease.LeaseID] = &activeLease{
			lease: al.Lease,
			task:  t,
		}
	}

	s.consumedNonces = make(map[string]string, len(snap.ConsumedNonces))
	for k, v := range snap.ConsumedNonces {
		s.consumedNonces[k] = v
	}

	s.slashLog = slices.Clone(snap.SlashLog)
	if snap.Seq > maxSeq {
		maxSeq = snap.Seq
	}
	s.seq = maxSeq
}

// ── HTTP/JSON surface ────────────────────────────────────────────────────────

const maxCommunityBodyBytes = 1 << 20 // 1 MiB

// NewCommunityHTTPHandler returns a self-contained JSON HTTP handler for the
// zero-trust community scheduler pull-queue:
//
//	POST /v1/network/nodes/register
//	POST /v1/network/nodes/heartbeat
//	POST /v1/network/tasks/enqueue
//	POST /v1/network/tasks/lease
//	POST /v1/network/tasks/submit
//	GET  /v1/network/cohort
func NewCommunityHTTPHandler(sched *CommunityScheduler) http.Handler {
	mux := http.NewServeMux()
	RegisterCommunityHTTP(mux, "", sched)
	return mux
}

// RegisterCommunityHTTP mounts the community scheduler JSON endpoints on mux.
func RegisterCommunityHTTP(mux *http.ServeMux, prefix string, sched *CommunityScheduler) {
	p := strings.TrimRight(prefix, "/")
	mux.HandleFunc(p+"/v1/network/nodes/register", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeCommunityErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var node CommunityNode
		if err := decodeStrictJSON(r.Body, &node); err != nil {
			writeCommunityErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := sched.RegisterNode(node); err != nil {
			writeCommunityErr(w, communityErrorStatus(err), err.Error())
			return
		}
		tier, _ := ClassifyDeviceTier(node.Backend, node.MemoryGB)
		writeCommunityJSON(w, http.StatusCreated, map[string]any{
			"device_id":   node.Device.DeviceID,
			"share_scope": CommunityShareScope,
			"backend":     normalizeBackend(node.Backend),
			"tier":        tier,
		})
	})

	mux.HandleFunc(p+"/v1/network/nodes/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeCommunityErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var body struct {
			Heartbeats []Zen8Heartbeat `json:"heartbeats"`
		}
		if err := decodeStrictJSON(r.Body, &body); err != nil {
			writeCommunityErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := sched.RecordHeartbeats(body.Heartbeats); err != nil {
			writeCommunityErr(w, communityErrorStatus(err), err.Error())
			return
		}
		writeCommunityJSON(w, http.StatusOK, map[string]int{"recorded": len(body.Heartbeats)})
	})

	mux.HandleFunc(p+"/v1/network/tasks/enqueue", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeCommunityErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var task CommunityTask
		if err := decodeStrictJSON(r.Body, &task); err != nil {
			writeCommunityErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := sched.EnqueueTask(task); err != nil {
			writeCommunityErr(w, communityErrorStatus(err), err.Error())
			return
		}
		writeCommunityJSON(w, http.StatusCreated, map[string]any{
			"task_id": task.TaskID,
			"kind":    strings.ToLower(strings.TrimSpace(string(task.Kind))),
		})
	})

	mux.HandleFunc(p+"/v1/network/tasks/lease", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeCommunityErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req LeaseRequest
		if err := decodeStrictJSON(r.Body, &req); err != nil {
			writeCommunityErr(w, http.StatusBadRequest, err.Error())
			return
		}
		lease, err := sched.LeaseTask(req)
		if err != nil {
			writeCommunityErr(w, communityErrorStatus(err), err.Error())
			return
		}
		writeCommunityJSON(w, http.StatusOK, lease)
	})

	mux.HandleFunc(p+"/v1/network/tasks/submit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeCommunityErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req SubmitReceiptRequest
		if err := decodeStrictJSON(r.Body, &req); err != nil {
			writeCommunityErr(w, http.StatusBadRequest, err.Error())
			return
		}
		outcome, err := sched.SubmitReceipt(req)
		if err != nil {
			writeCommunityErr(w, communityErrorStatus(err), err.Error())
			return
		}
		status := http.StatusOK
		if outcome.Slashed {
			status = http.StatusForbidden
		}
		writeCommunityJSON(w, status, outcome)
	})

	mux.HandleFunc(p+"/v1/network/cohort", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeCommunityErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var at time.Time
		if raw := strings.TrimSpace(r.URL.Query().Get("at")); raw != "" {
			parsed, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				writeCommunityErr(w, http.StatusBadRequest, "at must be RFC 3339")
				return
			}
			at = parsed.UTC()
		}
		writeCommunityJSON(w, http.StatusOK, sched.CohortSnapshot(at))
	})
}

func decodeStrictJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r, maxCommunityBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func communityErrorStatus(err error) int {
	switch {
	case errors.Is(err, ErrShellTaskForbidden),
		errors.Is(err, ErrBlindHoldoutForbidden),
		errors.Is(err, ErrNotNetworkScoped),
		errors.Is(err, ErrNodeNotOptedIn),
		errors.Is(err, ErrNodeSlashed),
		errors.Is(err, ErrStage1Unqualified),
		errors.Is(err, ErrCohortNotOpen):
		return http.StatusForbidden
	case errors.Is(err, ErrNodeNotFound),
		errors.Is(err, ErrLeaseNotFound),
		errors.Is(err, ErrNoMatchingTask):
		return http.StatusNotFound
	case errors.Is(err, ErrLeaseExpired),
		errors.Is(err, ErrReplayNonce):
		return http.StatusConflict
	case errors.Is(err, ErrInvalidSignature):
		return http.StatusUnauthorized
	default:
		return http.StatusBadRequest
	}
}

func writeCommunityJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeCommunityErr(w http.ResponseWriter, status int, msg string) {
	writeCommunityJSON(w, status, map[string]string{"error": msg})
}
