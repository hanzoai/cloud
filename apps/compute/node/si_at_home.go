// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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

package node

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// Canonical HIP-0310 / ZIP-0095 Mainnet constants (Hanzo L1, chainID 36963).
const (
	// PouiSettlementMainnet is the canonical Hanzo Mainnet PouiSettlement contract address.
	PouiSettlementMainnet = "0xc591B82e48bFeCC1c649925FCD11ae90018fd66F"
	// EvoEpochRegistryMainnet is the canonical Hanzo Mainnet EvoEpochRegistry contract address.
	EvoEpochRegistryMainnet = "0xb5A54Dd0488906Ea8214822d2110d29bB3a348Ac"
	// SafeSingletonFactory is the deterministic CREATE2 factory used for Mainnet deployments.
	SafeSingletonFactory = "0x914d7Fec6aaC8cd542e72Bca78B30650d45643d7"
	// HanzoMainnetChainID is the EIP-155 chain ID of Hanzo Mainnet L1.
	HanzoMainnetChainID uint64 = 36963

	// PouiReceiptDomain is the exact 33-byte domain prefix matching
	// PouiSettlement.sol::POUI_RECEIPT_DOMAIN and si_at_home.rs::POUI_RECEIPT_DOMAIN.
	PouiReceiptDomain = "hanzo:si-at-home:poui-receipt:v1\x00"
	// EvoContributionDomain is the exact 35-byte domain prefix matching
	// EvoEpochRegistry.sol::CONTRIBUTION_DOMAIN.
	EvoContributionDomain = "hanzo:evo:subspace-contribution:v1\x00"

	// SiAtHomeProtocol is the canonical HIP/ZIP protocol version label.
	SiAtHomeProtocol = "HIP-0310/ZIP-0095"
	// SiAtHomeMarketRatesSchema is the HIP-0310 §6.1 market-rate schedule identifier.
	SiAtHomeMarketRatesSchema = "hanzo-open-ai-market-rates/v1"
	// SiAtHomeSubspaceHierarchy describes the orthogonal uniform-subspace decomposition.
	SiAtHomeSubspaceHierarchy = "Base ⊕ Global ⊕ P⊥(Project) ⊕ P⊥(User)"

	// SiAtHomeSubspaceTensorCount is the number of trainable dense tensors in the L24..35 subspace.
	SiAtHomeSubspaceTensorCount = 57
	// MaxReceiptRewardMicroUnits caps a single PoUI receipt at 100 $AI (1 AI = 1_000_000 micro-units).
	MaxReceiptRewardMicroUnits uint64 = 100_000_000
	// MaxSiAtHomeNodeIDLen matches PouiSettlement.MAX_NODE_ID_LEN and si_at_home.rs.
	MaxSiAtHomeNodeIDLen = 128
	// MaxEvoOrthoLeakPPM bounds orthogonal subspace leakage to <= 10 ppm (1e-5).
	MaxEvoOrthoLeakPPM uint32 = 10
	// MaxEvoL2NormMicro bounds contribution L2 norm to <= 1.0 (1_000_000 micro-units).
	MaxEvoL2NormMicro uint32 = 1_000_000
	// MinEvoCosineTrustBPS is the relay Byzantine filter threshold (+0.2500).
	MinEvoCosineTrustBPS int16 = 2500
	// MaxEvoCosineTrustBPS is the upper cosine similarity bound (+1.0000).
	MaxEvoCosineTrustBPS int16 = 10_000

	// Bounded in-memory table limits so relay memory stays strictly capped.
	maxRelayBindings      = 16_384
	maxRelayReceipts      = 65_536
	maxRelayContributions = 65_536
)

// PoUI open work class constants matching PouiSettlement.sol::WorkClass and si_at_home.rs::WorkClass.
const (
	WorkClassOpenInference      = 0
	WorkClassRlvrRolloutVerify  = 1
	WorkClassBlindEval          = 2
	WorkClassNullspaceDeltaStep = 3
)

// PouiReceiptPayload is the canonical input for computing a PoUI receipt digest and reward.
type PouiReceiptPayload struct {
	NodeID                 string
	WalletAddress          string
	WorkClass              int
	ModelSHA256            [32]byte
	InputDigest            [32]byte
	OutputDigest           [32]byte
	VerifiedTokens         uint64
	VerifiedRolloutsPassed uint32
	SpotCheckSeed          [32]byte
	SpotCheckPassed        bool
}

// EvoContributionPayload is the canonical input for computing a 241+N byte Evo contribution digest.
type EvoContributionPayload struct {
	NodeID              string
	Recipient           [20]byte
	ParentEpochID       uint64
	BaseBackboneSHA256  [32]byte
	ParentDeltaSHA256   [32]byte
	DeltaSHA256         [32]byte
	ExpertDiffCount     uint32
	L2NormMicro         uint32
	CosineTrustBPS      int16
	OrthoLeakPPM        uint32
	VerifierReceiptHash [32]byte
	PQAttestationHash   [32]byte
}

type nodeWalletBinding struct {
	WalletAddress string
	BoundAt       time.Time
}

// fifoRing is a bounded O(1) FIFO ring buffer that grows lazily up to limit
// and overwrites in place once full, avoiding slice-shift backing-array leaks.
type fifoRing[T any] struct {
	ring  []T
	head  int
	count int
}

func (q *fifoRing[T]) push(v T, limit int) (evicted T, didEvict bool) {
	if limit <= 0 {
		return evicted, false
	}
	if q.count < limit {
		if len(q.ring) < limit {
			if q.count == cap(q.ring) {
				newCap := cap(q.ring) * 2
				if newCap < 16 {
					newCap = 16
				}
				if newCap > limit {
					newCap = limit
				}
				grown := make([]T, q.count, newCap)
				copy(grown, q.ring)
				q.ring = grown
			}
			q.ring = append(q.ring, v)
		} else {
			idx := q.head + q.count
			if idx >= len(q.ring) {
				idx -= len(q.ring)
			}
			q.ring[idx] = v
		}
		q.count++
		return evicted, false
	}
	evicted = q.ring[q.head]
	q.ring[q.head] = v
	q.head++
	if q.head == len(q.ring) {
		q.head = 0
	}
	return evicted, true
}

// SiAtHomeRelay holds bounded, thread-safe in-memory state for the HIP-0310 / ZIP-0095 relay.
type SiAtHomeRelay struct {
	mu sync.RWMutex

	maxBindings      int
	maxReceipts      int
	maxContributions int

	bindings      map[string]nodeWalletBinding
	bindingRing   fifoRing[string]
	receipts      map[[32]byte]uint64
	receiptRing   fifoRing[[32]byte]
	contributions map[[32]byte]struct{}
	contribRing   fifoRing[[32]byte]

	// Atomic seqlock counters for lock-free, linearizable snapshot() reads.
	// Writers always hold mu.Lock() and bracket updates with snapSeq increments.
	snapSeq               atomic.Uint64
	boundNodes            atomic.Uint64
	settledReceipts       atomic.Uint64
	evoContributions      atomic.Uint64
	totalRewardMicroUnits atomic.Uint64
}

// NewSiAtHomeRelay creates a new bounded in-memory SI @ Home relay store.
func NewSiAtHomeRelay() *SiAtHomeRelay {
	return newSiAtHomeRelayWithCaps(maxRelayBindings, maxRelayReceipts, maxRelayContributions)
}

func newSiAtHomeRelayWithCaps(maxBindings, maxReceipts, maxContributions int) *SiAtHomeRelay {
	return &SiAtHomeRelay{
		maxBindings:      maxBindings,
		maxReceipts:      maxReceipts,
		maxContributions: maxContributions,
		bindings:         make(map[string]nodeWalletBinding),
		receipts:         make(map[[32]byte]uint64),
		contributions:    make(map[[32]byte]struct{}),
	}
}

func (r *SiAtHomeRelay) recordBinding(nodeID, wallet string, now time.Time) {
	r.mu.Lock()
	if _, exists := r.bindings[nodeID]; !exists {
		if oldest, evicted := r.bindingRing.push(nodeID, r.maxBindings); evicted {
			delete(r.bindings, oldest)
		}
	}
	r.bindings[nodeID] = nodeWalletBinding{
		WalletAddress: wallet,
		BoundAt:       now,
	}
	newBound := uint64(len(r.bindings))
	if r.boundNodes.Load() != newBound {
		r.snapSeq.Add(1)
		r.boundNodes.Store(newBound)
		r.snapSeq.Add(1)
	}
	r.mu.Unlock()
}

func (r *SiAtHomeRelay) recordReceipt(digest [32]byte, rewardMicro uint64) bool {
	r.mu.Lock()
	if _, exists := r.receipts[digest]; exists {
		r.mu.Unlock()
		return false
	}
	if oldest, evicted := r.receiptRing.push(digest, r.maxReceipts); evicted {
		delete(r.receipts, oldest)
	}
	r.receipts[digest] = rewardMicro
	r.snapSeq.Add(1)
	r.settledReceipts.Add(1)
	r.totalRewardMicroUnits.Add(rewardMicro)
	r.snapSeq.Add(1)
	r.mu.Unlock()
	return true
}

func (r *SiAtHomeRelay) recordContribution(digest [32]byte) bool {
	r.mu.Lock()
	if _, exists := r.contributions[digest]; exists {
		r.mu.Unlock()
		return false
	}
	if oldest, evicted := r.contribRing.push(digest, r.maxContributions); evicted {
		delete(r.contributions, oldest)
	}
	r.contributions[digest] = struct{}{}
	r.snapSeq.Add(1)
	r.evoContributions.Add(1)
	r.snapSeq.Add(1)
	r.mu.Unlock()
	return true
}

func (r *SiAtHomeRelay) snapshot() (boundNodes, settledReceipts, evoContributions, totalReward uint64) {
	for {
		s1 := r.snapSeq.Load()
		if s1&1 != 0 {
			runtime.Gosched()
			continue
		}
		boundNodes = r.boundNodes.Load()
		settledReceipts = r.settledReceipts.Load()
		evoContributions = r.evoContributions.Load()
		totalReward = r.totalRewardMicroUnits.Load()
		if r.snapSeq.Load() == s1 {
			return boundNodes, settledReceipts, evoContributions, totalReward
		}
	}
}

// ---------------------------------------------------------------------------
// Canonical validation, SHA-256 digests, and deterministic $AI reward math
// ---------------------------------------------------------------------------

// WorkClassDomainTag returns the exact ASCII tag matching PouiSettlement.sol and si_at_home.rs.
func WorkClassDomainTag(workClass int) (string, bool) {
	switch workClass {
	case WorkClassOpenInference:
		return "open_inference", true
	case WorkClassRlvrRolloutVerify:
		return "rlvr_rollout_verify", true
	case WorkClassBlindEval:
		return "blind_eval", true
	case WorkClassNullspaceDeltaStep:
		return "nullspace_delta_step", true
	default:
		return "", false
	}
}

// ValidateSiAtHomeNodeID enforces [A-Za-z0-9._-]{1,128} matching PouiSettlement._isValidNodeId.
func ValidateSiAtHomeNodeID(nodeID string) error {
	if len(nodeID) == 0 || len(nodeID) > MaxSiAtHomeNodeIDLen {
		return errors.New("node_id must be 1-128 characters of [A-Za-z0-9._-]")
	}
	for i := 0; i < len(nodeID); i++ {
		c := nodeID[i]
		ok := (c >= '0' && c <= '9') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			c == '-' || c == '_' || c == '.'
		if !ok {
			return errors.New("node_id must be 1-128 characters of [A-Za-z0-9._-]")
		}
	}
	return nil
}

var forbiddenWalletTokens = []string{
	"/", "\\", "..", "~", "://",
	"sk-", "ghp_", "gho_", "nsec1", "xprv", "tprv",
	"private", "secret", "bearer", "mnemonic", "seed",
}

// ValidatePublicWalletAddress validates a public EVM (0x + 40 hex) or hanzo1... Bech32 address
// while rejecting whitespace, mnemonics, filesystem paths, zero addresses, and private-key material.
func ValidatePublicWalletAddress(addr string) error {
	if len(addr) < 16 || len(addr) > 128 {
		return errors.New("wallet_address must be a valid public 0x EVM or hanzo1... Bech32 address")
	}
	for i := 0; i < len(addr); i++ {
		c := addr[i]
		if c <= 0x20 || c >= 0x7f {
			return errors.New("wallet_address must not contain whitespace or control characters")
		}
	}
	lower := strings.ToLower(addr)
	for _, tok := range forbiddenWalletTokens {
		if strings.Contains(lower, tok) {
			return errors.New("wallet_address must be a public address without paths or secret material")
		}
	}

	// Format 1: EVM 0x + 40 ASCII hex characters (rejects 64-hex private keys and zero address).
	if strings.HasPrefix(addr, "0x") || strings.HasPrefix(addr, "0X") {
		parsed, err := parseEVMAddress(addr)
		if err != nil {
			return err
		}
		if parsed == ([20]byte{}) {
			return errors.New("wallet_address must not be the zero EVM address")
		}
		return nil
	}

	// Format 2: Bech32 public address (hanzo1...).
	if strings.HasPrefix(lower, "hanzo1") && len(addr) >= 20 {
		// Reject mixed-case Bech32 per BIP-173 while requiring lowercase/uppercase ASCII alphanumeric.
		isLower := addr == lower
		isUpper := addr == strings.ToUpper(addr)
		if !isLower && !isUpper {
			return errors.New("hanzo1 Bech32 wallet_address must not mix case")
		}
		for i := 6; i < len(addr); i++ {
			c := lower[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')) {
				return errors.New("hanzo1 Bech32 wallet_address contains invalid characters")
			}
		}
		return nil
	}

	return errors.New("wallet_address must be a 0x 40-hex EVM address or hanzo1... Bech32 address")
}

func parseEVMAddress(s string) ([20]byte, error) {
	var out [20]byte
	if len(s) != 42 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
		return out, errors.New("recipient must be a 0x-prefixed 40-character hex EVM address")
	}
	b, err := hex.DecodeString(s[2:])
	if err != nil || len(b) != 20 {
		return out, errors.New("recipient must be a 0x-prefixed 40-character hex EVM address")
	}
	copy(out[:], b)
	return out, nil
}

func parseBytes32Hex(s, field string, allowZero, allowEmpty bool) ([32]byte, error) {
	var out [32]byte
	if s == "" {
		if allowEmpty {
			return out, nil
		}
		return out, fmt.Errorf("%s must be a 64-character hex SHA-256 digest", field)
	}
	raw := s
	if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
		raw = raw[2:]
	}
	if len(raw) != 64 {
		return out, fmt.Errorf("%s must be a 64-character hex SHA-256 digest", field)
	}
	b, err := hex.DecodeString(raw)
	if err != nil || len(b) != 32 {
		return out, fmt.Errorf("%s must be a 64-character hex SHA-256 digest", field)
	}
	copy(out[:], b)
	if !allowZero && out == ([32]byte{}) {
		return out, fmt.Errorf("%s must not be all zeros", field)
	}
	return out, nil
}

const (
	// pouiDigestFixedLen is the fixed byte length of a PoUI receipt digest preimage
	// excluding NodeID, WalletAddress, and work-class tag bytes:
	// domain(33) + 3*len(12) + 4*(4+64)(272) + tokens(8) + rollouts(4) + passed(1) = 330.
	pouiDigestFixedLen = len(PouiReceiptDomain) + 3*4 + 4*(4+64) + 8 + 4 + 1

	// evoDigestFixedLen is the fixed 241-byte portion of an Evo contribution preimage
	// excluding NodeID bytes.
	evoDigestFixedLen = 241
)

// ComputePouiReceiptDigest computes the exact SHA-256 receipt digest matching
// PouiSettlement.sol::computeReceiptDigest and si_at_home.rs::PouiWorkReceipt::compute_digest.
func ComputePouiReceiptDigest(p PouiReceiptPayload) ([32]byte, error) {
	tag, ok := WorkClassDomainTag(p.WorkClass)
	if !ok {
		return [32]byte{}, errors.New("work_class must be 0..=3")
	}

	totalLen := pouiDigestFixedLen + len(p.NodeID) + len(p.WalletAddress) + len(tag)
	var stackBuf [512]byte
	var buf []byte
	if len(p.NodeID) <= MaxSiAtHomeNodeIDLen && totalLen <= len(stackBuf) {
		buf = stackBuf[:totalLen]
	} else {
		buf = make([]byte, totalLen)
	}

	pos := copy(buf, PouiReceiptDomain)
	binary.BigEndian.PutUint32(buf[pos:], uint32(len(p.NodeID)))
	pos += 4
	pos += copy(buf[pos:], p.NodeID)
	binary.BigEndian.PutUint32(buf[pos:], uint32(len(p.WalletAddress)))
	pos += 4
	pos += copy(buf[pos:], p.WalletAddress)
	binary.BigEndian.PutUint32(buf[pos:], uint32(len(tag)))
	pos += 4
	pos += copy(buf[pos:], tag)

	binary.BigEndian.PutUint32(buf[pos:], 64)
	pos += 4
	hex.Encode(buf[pos:pos+64], p.ModelSHA256[:])
	pos += 64

	binary.BigEndian.PutUint32(buf[pos:], 64)
	pos += 4
	hex.Encode(buf[pos:pos+64], p.InputDigest[:])
	pos += 64

	binary.BigEndian.PutUint32(buf[pos:], 64)
	pos += 4
	hex.Encode(buf[pos:pos+64], p.OutputDigest[:])
	pos += 64

	binary.BigEndian.PutUint64(buf[pos:], p.VerifiedTokens)
	pos += 8
	binary.BigEndian.PutUint32(buf[pos:], p.VerifiedRolloutsPassed)
	pos += 4

	binary.BigEndian.PutUint32(buf[pos:], 64)
	pos += 4
	hex.Encode(buf[pos:pos+64], p.SpotCheckSeed[:])
	pos += 64

	if p.SpotCheckPassed {
		buf[pos] = 1
	} else {
		buf[pos] = 0
	}

	return sha256.Sum256(buf), nil
}

func satMul(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return ^uint64(0)
	}
	return lo
}

func satAdd(a, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return ^uint64(0)
	}
	return sum
}

// ComputePouiRewardMicroUnits computes deterministic, fail-closed $AI micro-units
// (1 AI = 1_000_000 micro-units, capped at 100 AI = 100_000_000) matching PouiSettlement.sol.
func ComputePouiRewardMicroUnits(p PouiReceiptPayload) uint64 {
	if !p.SpotCheckPassed {
		return 0
	}
	if p.ModelSHA256 == ([32]byte{}) || p.InputDigest == ([32]byte{}) || p.OutputDigest == ([32]byte{}) {
		return 0
	}
	if ValidateSiAtHomeNodeID(p.NodeID) != nil {
		return 0
	}

	tokens := p.VerifiedTokens
	rollouts := uint64(p.VerifiedRolloutsPassed)
	var raw uint64

	switch p.WorkClass {
	case WorkClassOpenInference:
		if tokens == 0 {
			return 0
		}
		raw = satMul(tokens, 2)
	case WorkClassRlvrRolloutVerify:
		if rollouts == 0 {
			return 0
		}
		raw = satAdd(tokens, satMul(rollouts, 5_000))
	case WorkClassBlindEval:
		if tokens == 0 && rollouts == 0 {
			return 0
		}
		raw = satAdd(satMul(tokens, 3), satMul(rollouts, 2_500))
	case WorkClassNullspaceDeltaStep:
		if tokens == 0 && rollouts == 0 {
			return 0
		}
		raw = satAdd(satMul(tokens, 4), satMul(rollouts, 10_000))
	default:
		return 0
	}

	if raw > MaxReceiptRewardMicroUnits {
		return MaxReceiptRewardMicroUnits
	}
	return raw
}

// ComputeEvoContributionDigest computes the exact 241+len(nodeId) byte SHA-256 digest
// matching EvoEpochRegistry.sol::computeContributionDigest and hanzod byte-for-byte.
func ComputeEvoContributionDigest(c EvoContributionPayload) [32]byte {
	totalLen := evoDigestFixedLen + len(c.NodeID)
	var stackBuf [512]byte
	var buf []byte
	if len(c.NodeID) <= MaxSiAtHomeNodeIDLen && totalLen <= len(stackBuf) {
		buf = stackBuf[:totalLen]
	} else {
		buf = make([]byte, totalLen)
	}

	pos := copy(buf, EvoContributionDomain)
	binary.BigEndian.PutUint32(buf[pos:], uint32(len(c.NodeID)))
	pos += 4
	pos += copy(buf[pos:], c.NodeID)
	pos += copy(buf[pos:], c.Recipient[:])
	binary.BigEndian.PutUint64(buf[pos:], c.ParentEpochID)
	pos += 8
	pos += copy(buf[pos:], c.BaseBackboneSHA256[:])
	pos += copy(buf[pos:], c.ParentDeltaSHA256[:])
	pos += copy(buf[pos:], c.DeltaSHA256[:])
	binary.BigEndian.PutUint32(buf[pos:], c.ExpertDiffCount)
	pos += 4
	binary.BigEndian.PutUint32(buf[pos:], c.L2NormMicro)
	pos += 4
	binary.BigEndian.PutUint16(buf[pos:], uint16(c.CosineTrustBPS))
	pos += 2
	binary.BigEndian.PutUint32(buf[pos:], c.OrthoLeakPPM)
	pos += 4
	pos += copy(buf[pos:], c.VerifierReceiptHash[:])
	copy(buf[pos:], c.PQAttestationHash[:])
	return sha256.Sum256(buf)
}

func formatBytes32Hex(b [32]byte) string {
	return "0x" + hex.EncodeToString(b[:])
}

// ---------------------------------------------------------------------------
// Typed HTTP/OpenAPI/MCP operations mounted under /v1/node/si-at-home/*
// ---------------------------------------------------------------------------

// siAtHomeStatusIn is the empty request input for GET /v1/node/si-at-home/status.
type siAtHomeStatusIn struct{}

// siAtHomeContractsView reports the canonical Hanzo Mainnet L1 contract addresses.
type siAtHomeContractsView struct {
	// PouiSettlement is the Hanzo Mainnet PouiSettlement contract address.
	PouiSettlement string `json:"poui_settlement"`
	// EvoEpochRegistry is the Hanzo Mainnet EvoEpochRegistry contract address.
	EvoEpochRegistry string `json:"evo_epoch_registry"`
	// SafeSingletonFactory is the deterministic CREATE2 singleton factory address.
	SafeSingletonFactory string `json:"safe_singleton_factory"`
}

// siAtHomeSubspaceView reports the HIP-0310 / ZIP-0095 uniform-subspace invariants.
type siAtHomeSubspaceView struct {
	// TensorCount is the number of trainable dense tensors in the L24..35 subspace (57).
	TensorCount int `json:"tensor_count"`
	// ExpertDiffsAllowed is the maximum allowed routed-expert diffs (0; backbone is frozen).
	ExpertDiffsAllowed int `json:"expert_diffs_allowed"`
	// MaxOrthoLeakPPM is the maximum allowed orthogonal subspace leakage in parts per million (10).
	MaxOrthoLeakPPM uint32 `json:"max_ortho_leak_ppm"`
	// Hierarchy is the orthogonal weight-delta decomposition hierarchy.
	Hierarchy string `json:"hierarchy"`
}

// siAtHomeStatusOut is the public status view for the SI @ Home & Evo relay.
type siAtHomeStatusOut struct {
	// Protocol is the canonical HIP/ZIP protocol identifier (HIP-0310/ZIP-0095).
	Protocol string `json:"protocol"`
	// ChainID is the Hanzo Mainnet L1 EIP-155 chain ID (36963).
	ChainID uint64 `json:"chain_id"`
	// Contracts lists the canonical Mainnet settlement and Evo registry contracts.
	Contracts siAtHomeContractsView `json:"contracts"`
	// Subspace describes the uniform-subspace Evo constraints enforced by the relay.
	Subspace siAtHomeSubspaceView `json:"subspace"`
	// BoundNodes is the count of nodes currently bound to public payout wallets on this relay.
	BoundNodes uint64 `json:"bound_nodes"`
	// SettledReceipts is the total count of verified PoUI work receipts accepted by this relay.
	SettledReceipts uint64 `json:"settled_receipts"`
	// EvoContributions is the total count of verified subspace Evo contributions accepted by this relay.
	EvoContributions uint64 `json:"evo_contributions"`
	// TotalRewardMicroUnits is the cumulative $AI micro-units accounted across accepted receipts.
	TotalRewardMicroUnits uint64 `json:"total_reward_micro_units"`
}

// siAtHomeStatus returns the HIP-0310 / ZIP-0095 SI @ Home & Uniform-Subspace Evo
// public relay status, canonical Hanzo Mainnet (chainID 36963) contract addresses,
// uniform-subspace invariants, and live aggregate counters. Safe for anonymous read.
func (o ops) siAtHomeStatus(_ context.Context, _ *siAtHomeStatusIn) (*siAtHomeStatusOut, error) {
	bound, receipts, contribs, rewards := o.s.State.relay.snapshot()
	return &siAtHomeStatusOut{
		Protocol: SiAtHomeProtocol,
		ChainID:  HanzoMainnetChainID,
		Contracts: siAtHomeContractsView{
			PouiSettlement:       PouiSettlementMainnet,
			EvoEpochRegistry:     EvoEpochRegistryMainnet,
			SafeSingletonFactory: SafeSingletonFactory,
		},
		Subspace: siAtHomeSubspaceView{
			TensorCount:        SiAtHomeSubspaceTensorCount,
			ExpertDiffsAllowed: 0,
			MaxOrthoLeakPPM:    MaxEvoOrthoLeakPPM,
			Hierarchy:          SiAtHomeSubspaceHierarchy,
		},
		BoundNodes:            bound,
		SettledReceipts:       receipts,
		EvoContributions:      contribs,
		TotalRewardMicroUnits: rewards,
	}, nil
}

// siAtHomeMarketRatesIn is the empty request input for GET /v1/node/si-at-home/market-rates.
type siAtHomeMarketRatesIn struct{}

// siAtHomeMarketRatesOut is the canonical HIP-0310 §6.1 7-resource open AI market rate schedule.
type siAtHomeMarketRatesOut struct {
	// Schema is the canonical schedule identifier (hanzo-open-ai-market-rates/v1).
	Schema string `json:"schema"`
	// Protocol is the canonical HIP/ZIP protocol identifier (HIP-0310/ZIP-0095).
	Protocol string `json:"protocol"`
	// ChainID is the Hanzo Mainnet L1 EIP-155 chain ID (36963).
	ChainID uint64 `json:"chain_id"`
	// GPUUSDPerVRAMGBHr is the reference GPU rate in USD per GiB VRAM per hour (0.025).
	GPUUSDPerVRAMGBHr float64 `json:"gpu_usd_per_vram_gb_hr"`
	// CPUUSDPerCoreHr is the reference CPU rate in USD per logical core per hour (0.012).
	CPUUSDPerCoreHr float64 `json:"cpu_usd_per_core_hr"`
	// NPUUSDPerDeviceHr is the reference NPU accelerator rate in USD per device per hour (0.080).
	NPUUSDPerDeviceHr float64 `json:"npu_usd_per_device_hr"`
	// RAMUSDPerGBHr is the reference system RAM rate in USD per GiB per hour (0.0025).
	RAMUSDPerGBHr float64 `json:"ram_usd_per_gb_hr"`
	// StorageUSDPerGBDay is the reference NVMe/disk storage rate in USD per GiB per day (0.0008).
	StorageUSDPerGBDay float64 `json:"storage_usd_per_gb_day"`
	// DiskIOUSDPerTB is the reference disk I/O rate in USD per TB transferred (0.050).
	DiskIOUSDPerTB float64 `json:"disk_io_usd_per_tb"`
	// BandwidthUSDPerGB is the reference network egress rate in USD per GB transferred (0.015).
	BandwidthUSDPerGB float64 `json:"bandwidth_usd_per_gb"`
	// FalsificationToDiscoveryRatio is the reward parity ratio between verification and discovery (1.0).
	FalsificationToDiscoveryRatio float64 `json:"falsification_to_discovery_ratio"`
}

// siAtHomeMarketRates returns the canonical HIP-0310 §6.1 hanzo-open-ai-market-rates/v1
// 7-resource reference rate schedule used by SI @ Home nodes and PoUI verifiers.
// Safe for anonymous read.
func (o ops) siAtHomeMarketRates(_ context.Context, _ *siAtHomeMarketRatesIn) (*siAtHomeMarketRatesOut, error) {
	return &siAtHomeMarketRatesOut{
		Schema:                        SiAtHomeMarketRatesSchema,
		Protocol:                      SiAtHomeProtocol,
		ChainID:                       HanzoMainnetChainID,
		GPUUSDPerVRAMGBHr:             0.025,
		CPUUSDPerCoreHr:               0.012,
		NPUUSDPerDeviceHr:             0.080,
		RAMUSDPerGBHr:                 0.0025,
		StorageUSDPerGBDay:            0.0008,
		DiskIOUSDPerTB:                0.050,
		BandwidthUSDPerGB:             0.015,
		FalsificationToDiscoveryRatio: 1.0,
	}, nil
}

// siAtHomeBindIn binds a node identifier to a public payout wallet address.
type siAtHomeBindIn struct {
	// NodeID is the node identifier (1-128 chars of [A-Za-z0-9._-]).
	NodeID string `json:"node_id"`
	// WalletAddress is the public payout address (0x 40-hex EVM or hanzo1... Bech32).
	WalletAddress string `json:"wallet_address"`
}

// siAtHomeBindOut confirms a node-to-wallet binding and returns its QR pairing URI.
type siAtHomeBindOut struct {
	// NodeID is the bound node identifier.
	NodeID string `json:"node_id"`
	// WalletAddress is the validated public payout wallet address.
	WalletAddress string `json:"wallet_address"`
	// PairingURI is the hanzo://si-at-home/bind QR deep link for mobile wallet confirmation.
	PairingURI string `json:"pairing_uri"`
	// SettlementContract is the canonical Mainnet PouiSettlement contract address.
	SettlementContract string `json:"settlement_contract"`
	// ChainID is the Hanzo Mainnet L1 EIP-155 chain ID (36963).
	ChainID uint64 `json:"chain_id"`
	// BoundAt is the RFC3339 UTC timestamp when the binding was recorded.
	BoundAt string `json:"bound_at"`
}

// siAtHomeBind validates a node identifier and public payout wallet address (0x 40-hex
// EVM or hanzo1... Bech32, rejecting private keys, mnemonics, and whitespace), records
// the binding on the relay, and returns a QR pairing URI for PouiSettlement.
func (o ops) siAtHomeBind(ctx context.Context, in *siAtHomeBindIn) (*siAtHomeBindOut, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("bind payload is required")
	}
	if err := ValidateSiAtHomeNodeID(in.NodeID); err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if err := ValidatePublicWalletAddress(in.WalletAddress); err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}

	now := time.Now().UTC()
	o.s.State.relay.recordBinding(in.NodeID, in.WalletAddress, now)

	q := url.Values{}
	q.Set("node_id", in.NodeID)
	q.Set("wallet", in.WalletAddress)
	q.Set("chain_id", fmt.Sprintf("%d", HanzoMainnetChainID))
	q.Set("contract", PouiSettlementMainnet)

	return &siAtHomeBindOut{
		NodeID:             in.NodeID,
		WalletAddress:      in.WalletAddress,
		PairingURI:         "hanzo://si-at-home/bind?" + q.Encode(),
		SettlementContract: PouiSettlementMainnet,
		ChainID:            HanzoMainnetChainID,
		BoundAt:            now.Format(time.RFC3339),
	}, nil
}

// siAtHomeReceiptIn submits a Proof-of-Useful-Intelligence (PoUI) work receipt for relay verification.
type siAtHomeReceiptIn struct {
	// NodeID is the worker node identifier (1-128 chars of [A-Za-z0-9._-]).
	NodeID string `json:"node_id"`
	// Recipient is an optional 0x 40-hex EVM payout address (used as canonical lowercase wallet when wallet_address is empty).
	Recipient string `json:"recipient,omitempty"`
	// WalletAddress is the public payout wallet string (0x 40-hex or hanzo1... Bech32) included in the receipt digest preimage.
	WalletAddress string `json:"wallet_address,omitempty"`
	// WorkClass is the PoUI work class enum (0=open_inference, 1=rlvr_rollout_verify, 2=blind_eval, 3=nullspace_delta_step).
	WorkClass int `json:"work_class"`
	// ModelSHA256 is the non-zero 64-char hex SHA-256 digest of the model weights.
	ModelSHA256 string `json:"model_sha256"`
	// InputDigest is the non-zero 64-char hex SHA-256 digest of the verified work input.
	InputDigest string `json:"input_digest"`
	// OutputDigest is the non-zero 64-char hex SHA-256 digest of the verified work output.
	OutputDigest string `json:"output_digest"`
	// VerifiedTokens is the count of verified output tokens accounted in this receipt.
	VerifiedTokens uint64 `json:"verified_tokens"`
	// VerifiedRolloutsPassed is the count of verified RLVR/eval rollouts passed in this receipt.
	VerifiedRolloutsPassed uint32 `json:"verified_rollouts_passed"`
	// SpotCheckSeed is the 64-char hex SHA-256 spot-check challenge seed (defaults to zero bytes32 when omitted).
	SpotCheckSeed string `json:"spot_check_seed,omitempty"`
	// SpotCheckPassed must be true for the receipt to be accepted.
	SpotCheckPassed bool `json:"spot_check_passed"`
	// PQAttestationHash is an optional 64-char hex post-quantum attestation transcript hash.
	PQAttestationHash string `json:"pq_attestation_hash,omitempty"`
	// ExpectedDigest is an optional caller-computed 64-char hex SHA-256 receipt digest checked in constant time.
	ExpectedDigest string `json:"expected_digest,omitempty"`
}

// siAtHomeReceiptOut reports the verified PoUI receipt digest and capped $AI micro-unit reward.
type siAtHomeReceiptOut struct {
	// ReceiptDigest is the canonical 0x-prefixed SHA-256 receipt digest matching PouiSettlement.sol and hanzod.
	ReceiptDigest string `json:"receipt_digest"`
	// RewardMicroUnits is the deterministic $AI micro-unit reward (1 AI = 1_000_000, capped at 100_000_000).
	RewardMicroUnits uint64 `json:"reward_micro_units"`
	// WorkClass is the numeric PoUI work class (0..=3).
	WorkClass int `json:"work_class"`
	// WorkClassTag is the ASCII domain tag for the PoUI work class.
	WorkClassTag string `json:"work_class_tag"`
	// SettlementContract is the canonical Mainnet PouiSettlement contract address.
	SettlementContract string `json:"settlement_contract"`
	// Accepted is true when the receipt passed verification and replay protection.
	Accepted bool `json:"accepted"`
}

// siAtHomeSubmitReceipt validates a Proof-of-Useful-Intelligence (PoUI) work receipt,
// computes its canonical SHA-256 PouiReceiptDomain digest matching PouiSettlement.sol
// and hanzod byte-for-byte, rejects duplicate replays with 409 Conflict, and accounts
// the deterministic capped $AI micro-unit reward.
func (o ops) siAtHomeSubmitReceipt(ctx context.Context, in *siAtHomeReceiptIn) (*siAtHomeReceiptOut, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("receipt payload is required")
	}
	if err := ValidateSiAtHomeNodeID(in.NodeID); err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if !in.SpotCheckPassed {
		return nil, zip.ErrBadRequest("spot_check_passed must be true")
	}
	tag, ok := WorkClassDomainTag(in.WorkClass)
	if !ok {
		return nil, zip.ErrBadRequest("work_class must be 0..=3")
	}

	// Resolve canonical wallet string matching PouiSettlement._canonicalWalletBytes.
	walletStr := in.WalletAddress
	if in.Recipient != "" {
		recBytes, err := parseEVMAddress(in.Recipient)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
		if recBytes == ([20]byte{}) {
			return nil, zip.ErrBadRequest("recipient must not be the zero EVM address")
		}
		if walletStr == "" {
			walletStr = "0x" + hex.EncodeToString(recBytes[:])
		} else if strings.HasPrefix(walletStr, "0x") || strings.HasPrefix(walletStr, "0X") {
			wBytes, err := parseEVMAddress(walletStr)
			if err != nil {
				return nil, zip.ErrBadRequest(err.Error())
			}
			if wBytes != recBytes {
				return nil, zip.ErrBadRequest("wallet_address does not match recipient")
			}
		}
	}
	if err := ValidatePublicWalletAddress(walletStr); err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}

	modelHash, err := parseBytes32Hex(in.ModelSHA256, "model_sha256", false, false)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	inputHash, err := parseBytes32Hex(in.InputDigest, "input_digest", false, false)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	outputHash, err := parseBytes32Hex(in.OutputDigest, "output_digest", false, false)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	spotSeed, err := parseBytes32Hex(in.SpotCheckSeed, "spot_check_seed", true, true)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if in.PQAttestationHash != "" {
		if _, err := parseBytes32Hex(in.PQAttestationHash, "pq_attestation_hash", true, false); err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
	}

	payload := PouiReceiptPayload{
		NodeID:                 in.NodeID,
		WalletAddress:          walletStr,
		WorkClass:              in.WorkClass,
		ModelSHA256:            modelHash,
		InputDigest:            inputHash,
		OutputDigest:           outputHash,
		VerifiedTokens:         in.VerifiedTokens,
		VerifiedRolloutsPassed: in.VerifiedRolloutsPassed,
		SpotCheckSeed:          spotSeed,
		SpotCheckPassed:        in.SpotCheckPassed,
	}

	rewardMicro := ComputePouiRewardMicroUnits(payload)
	if rewardMicro == 0 {
		return nil, zip.ErrBadRequest("receipt reports zero verified work for work_class")
	}

	digest, err := ComputePouiReceiptDigest(payload)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if in.ExpectedDigest != "" {
		exp, err := parseBytes32Hex(in.ExpectedDigest, "expected_digest", false, false)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
		if subtle.ConstantTimeCompare(digest[:], exp[:]) != 1 {
			return nil, zip.ErrBadRequest("expected_digest does not match computed receipt_digest")
		}
	}

	digestHex := formatBytes32Hex(digest)
	if !o.s.State.relay.recordReceipt(digest, rewardMicro) {
		return nil, zip.Errorf(http.StatusConflict, "duplicate PoUI work receipt digest: %s", digestHex)
	}

	return &siAtHomeReceiptOut{
		ReceiptDigest:      digestHex,
		RewardMicroUnits:   rewardMicro,
		WorkClass:          in.WorkClass,
		WorkClassTag:       tag,
		SettlementContract: PouiSettlementMainnet,
		Accepted:           true,
	}, nil
}

// siAtHomeEvoCommitIn submits a Uniform-Subspace Evo contribution for relay verification.
type siAtHomeEvoCommitIn struct {
	// NodeID is the contributing node identifier (1-128 chars of [A-Za-z0-9._-]).
	NodeID string `json:"node_id"`
	// Recipient is the non-zero 0x-prefixed 40-hex EVM payout address (20 raw bytes in digest).
	Recipient string `json:"recipient"`
	// ParentEpochID is the certified global epoch ID this subspace delta builds upon.
	ParentEpochID uint64 `json:"parent_epoch_id"`
	// BaseBackboneSHA256 is the non-zero 64-char hex SHA-256 digest of the frozen base backbone.
	BaseBackboneSHA256 string `json:"base_backbone_sha256"`
	// ParentDeltaSHA256 is the 64-char hex SHA-256 digest of the parent epoch delta (zero bytes32 for epoch 0).
	ParentDeltaSHA256 string `json:"parent_delta_sha256,omitempty"`
	// DeltaSHA256 is the non-zero 64-char hex SHA-256 digest of the dense-subspace delta tensor bundle.
	DeltaSHA256 string `json:"delta_sha256"`
	// ExpertDiffCount is the count of mutated routed-expert tensors (must be 0).
	ExpertDiffCount uint32 `json:"expert_diff_count"`
	// L2NormMicro is the contribution L2 norm in micro-units (1..=1_000_000).
	L2NormMicro uint32 `json:"l2_norm_micro"`
	// CosineTrustBPS is the signed cosine trust score in basis points (must be 2500..=10000).
	CosineTrustBPS int16 `json:"cosine_trust_bps"`
	// OrthoLeakPPM is the orthogonal subspace leak in parts per million (must be <= 10).
	OrthoLeakPPM uint32 `json:"ortho_leak_ppm"`
	// VerifierReceiptHash is the non-zero 64-char hex SHA-256 hash of the paired PoUI verification receipt.
	VerifierReceiptHash string `json:"verifier_receipt_hash"`
	// PQAttestationHash is the non-zero 64-char hex SHA-256 post-quantum attestation transcript hash.
	PQAttestationHash string `json:"pq_attestation_hash"`
	// ExpectedDigest is an optional caller-computed 64-char hex SHA-256 contribution digest checked in constant time.
	ExpectedDigest string `json:"expected_digest,omitempty"`
}

// siAtHomeEvoCommitOut confirms acceptance of a verified Uniform-Subspace Evo contribution.
type siAtHomeEvoCommitOut struct {
	// ContributionDigest is the canonical 0x-prefixed 241+N byte SHA-256 digest matching EvoEpochRegistry.sol.
	ContributionDigest string `json:"contribution_digest"`
	// RegistryContract is the canonical Mainnet EvoEpochRegistry contract address.
	RegistryContract string `json:"registry_contract"`
	// ParentEpochID is the parent epoch ID the contribution targets.
	ParentEpochID uint64 `json:"parent_epoch_id"`
	// Accepted is true when the contribution passed all Byzantine and subspace guards.
	Accepted bool `json:"accepted"`
}

// siAtHomeCommitEvo validates a Uniform-Subspace Evo contribution (zero routed-expert
// diffs, orthogonal leak <= 10 ppm, cosine trust >= 2500 bps, valid node ID, 20-byte
// EVM recipient, non-zero hashes), computes its exact 241+N byte SHA-256 digest
// matching EvoEpochRegistry.sol and hanzod byte-for-byte, and rejects duplicate
// replays with 409 Conflict.
func (o ops) siAtHomeCommitEvo(ctx context.Context, in *siAtHomeEvoCommitIn) (*siAtHomeEvoCommitOut, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("evo contribution payload is required")
	}
	if err := ValidateSiAtHomeNodeID(in.NodeID); err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	recipient, err := parseEVMAddress(in.Recipient)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if recipient == ([20]byte{}) {
		return nil, zip.ErrBadRequest("recipient must not be the zero EVM address")
	}
	if in.ExpertDiffCount != 0 {
		return nil, zip.ErrBadRequest("expert_diff_count must be 0 (routed-expert backbone is frozen)")
	}
	if in.OrthoLeakPPM > MaxEvoOrthoLeakPPM {
		return nil, zip.ErrBadRequest("ortho_leak_ppm must be <= 10")
	}
	if in.L2NormMicro == 0 || in.L2NormMicro > MaxEvoL2NormMicro {
		return nil, zip.ErrBadRequest("l2_norm_micro must be in 1..=1000000")
	}
	if in.CosineTrustBPS < MinEvoCosineTrustBPS || in.CosineTrustBPS > MaxEvoCosineTrustBPS {
		return nil, zip.ErrBadRequest("cosine_trust_bps must be in 2500..=10000")
	}

	baseBackbone, err := parseBytes32Hex(in.BaseBackboneSHA256, "base_backbone_sha256", false, false)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	parentDelta, err := parseBytes32Hex(in.ParentDeltaSHA256, "parent_delta_sha256", true, true)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	deltaHash, err := parseBytes32Hex(in.DeltaSHA256, "delta_sha256", false, false)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	verifierHash, err := parseBytes32Hex(in.VerifierReceiptHash, "verifier_receipt_hash", false, false)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	pqHash, err := parseBytes32Hex(in.PQAttestationHash, "pq_attestation_hash", false, false)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}

	digest := ComputeEvoContributionDigest(EvoContributionPayload{
		NodeID:              in.NodeID,
		Recipient:           recipient,
		ParentEpochID:       in.ParentEpochID,
		BaseBackboneSHA256:  baseBackbone,
		ParentDeltaSHA256:   parentDelta,
		DeltaSHA256:         deltaHash,
		ExpertDiffCount:     in.ExpertDiffCount,
		L2NormMicro:         in.L2NormMicro,
		CosineTrustBPS:      in.CosineTrustBPS,
		OrthoLeakPPM:        in.OrthoLeakPPM,
		VerifierReceiptHash: verifierHash,
		PQAttestationHash:   pqHash,
	})

	if in.ExpectedDigest != "" {
		exp, err := parseBytes32Hex(in.ExpectedDigest, "expected_digest", false, false)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
		if subtle.ConstantTimeCompare(digest[:], exp[:]) != 1 {
			return nil, zip.ErrBadRequest("expected_digest does not match computed contribution_digest")
		}
	}

	digestHex := formatBytes32Hex(digest)
	if !o.s.State.relay.recordContribution(digest) {
		return nil, zip.Errorf(http.StatusConflict, "duplicate Evo contribution digest: %s", digestHex)
	}

	return &siAtHomeEvoCommitOut{
		ContributionDigest: digestHex,
		RegistryContract:   EvoEpochRegistryMainnet,
		ParentEpochID:      in.ParentEpochID,
		Accepted:           true,
	}, nil
}
