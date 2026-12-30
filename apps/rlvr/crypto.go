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
	"bytes"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"

	"golang.org/x/crypto/sha3"
)

// RolloutSigningPayload carries the exact canonical fields signed by a
// contributor's FIPS 204 ML-DSA-65 key.
type RolloutSigningPayload struct {
	LeaseID         string
	TaskID          string
	NodeID          string
	ModelSHA        string
	ReasoningTrace  string
	FinalAnswer     string
	VerifierWitness string
	StakeMicro      uint64
}

// StakeToMicro converts a finite non-negative stake float to canonical
// micro-units (1e-6 precision), eliminating -0.0 and representation ambiguity.
func StakeToMicro(stake float64) (uint64, error) {
	if math.IsNaN(stake) || math.IsInf(stake, 0) || stake < 0 {
		return 0, errors.New("stake_amount must be a finite non-negative number")
	}
	// Cap raw conversion at 1e12 so stake * 1e6 never overflows uint64.
	capped := stake
	if capped > 1e12 {
		capped = 1e12
	}
	return uint64(math.Round(capped * 1_000_000.0)), nil
}

// EffectiveStake returns min(stake, MaxStake) clamped to [0, MaxStake].
func EffectiveStake(stake float64) float64 {
	if math.IsNaN(stake) || math.IsInf(stake, 0) || stake <= 0 {
		return 0
	}
	if stake > MaxStake {
		return MaxStake
	}
	return stake
}

// StakeMultiplier computes the concave, strictly capped Stake-for-SI reward
// multiplier:
//
//	weight = 1.0 + 0.25 * ln(1 + min(stake, MAX_STAKE))
func StakeMultiplier(stake float64) float64 {
	eff := EffectiveStake(stake)
	return 1.0 + StakeMultiplierCoeff*math.Log(1.0+eff)
}

// BaseRewardWei converts micro-AI (1e-6 AI) to wei (1e-18 AI).
func BaseRewardWei(microAI uint64) *big.Int {
	// 1 micro-AI = 10^12 wei.
	unit := big.NewInt(1_000_000_000_000)
	return new(big.Int).Mul(new(big.Int).SetUint64(microAI), unit)
}

// ComputeRewardWei multiplies baseWei by the deterministic Stake-for-SI
// multiplier quantized to 1e-6 precision so integer wei totals never drift.
func ComputeRewardWei(baseWei *big.Int, stake float64) (*big.Int, float64) {
	mult := StakeMultiplier(stake)
	multMicro := uint64(math.Round(mult * 1_000_000.0))
	num := new(big.Int).Mul(baseWei, new(big.Int).SetUint64(multMicro))
	reward := new(big.Int).Quo(num, big.NewInt(1_000_000))
	return reward, mult
}

func appendLenBytes(dst []byte, b []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(b)))
	dst = append(dst, lenBuf[:]...)
	return append(dst, b...)
}

// CanonicalRolloutPayload constructs the exact domain-separated signing
// payload aligned byte-for-byte with Blue RLVR-Node:
//
//	"hanzo-rlvr-submit-v1\n" + lease_id + "\n" + task_id + "\n" +
//	node_id + "\n" + model_sha + "\n" + sha256_hex(final_answer)
func CanonicalRolloutPayload(p RolloutSigningPayload) []byte {
	ansHash := sha256.Sum256([]byte(p.FinalAnswer))
	ansHex := hex.EncodeToString(ansHash[:])
	msg := RolloutSigningDomain + "\n" +
		strings.TrimSpace(p.LeaseID) + "\n" +
		strings.TrimSpace(p.TaskID) + "\n" +
		strings.TrimSpace(p.NodeID) + "\n" +
		strings.ToLower(strings.TrimSpace(p.ModelSHA)) + "\n" +
		ansHex
	return []byte(msg)
}

// SignRolloutReceipt signs the canonical rollout payload with a FIPS 204
// ML-DSA-65 private key (empty FIPS 204 context, domain separated in payload).
func SignRolloutReceipt(sk *mldsa.PrivateKey, p RolloutSigningPayload) (sigB64, pubB64 string, err error) {
	if sk == nil {
		return "", "", errors.New("nil ML-DSA-65 private key")
	}
	payload := CanonicalRolloutPayload(p)
	sig, err := sk.Sign(nil, payload, nil)
	if err != nil {
		return "", "", fmt.Errorf("sign ML-DSA-65 rollout: %w", err)
	}
	return base64.StdEncoding.EncodeToString(sig), base64.StdEncoding.EncodeToString(sk.PublicKey().Bytes()), nil
}

// VerifyRolloutSignature verifies a FIPS 204 ML-DSA-65 signature over the
// canonical domain-separated rollout payload and returns the raw public key
// bytes, its SHA-256 fingerprint, and the receipt digest.
func VerifyRolloutSignature(pubKeyB64, sigB64 string, p RolloutSigningPayload) (pubRaw []byte, pubSHA256Hex string, receiptDigestHex string, err error) {
	pubRaw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(pubKeyB64))
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid public_key_b64: %w", err)
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pubRaw)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid ML-DSA-65 public key: %w", err)
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid signature_b64: %w", err)
	}
	payload := CanonicalRolloutPayload(p)
	if err := mldsa.Verify(pk, payload, sigRaw, nil); err != nil {
		return nil, "", "", fmt.Errorf("ML-DSA-65 signature verification failed: %w", err)
	}
	pubSum := sha256.Sum256(pubRaw)
	recSum := sha256.Sum256(payload)
	return pubRaw, hex.EncodeToString(pubSum[:]), hex.EncodeToString(recSum[:]), nil
}

// CanonicalCreditPayload constructs the canonical binary statement signed by
// the broker's ML-DSA-65 ledger attestation key for GET /v1/rlvr/credits.
func CanonicalCreditPayload(out *CreditsOut) []byte {
	buf := make([]byte, 0, 256)
	buf = append(buf, []byte(CreditAttestationDomain)...)
	buf = append(buf, 0x00)
	buf = appendLenBytes(buf, []byte(out.ContributorID))
	buf = appendLenBytes(buf, []byte(out.OrgID))
	buf = appendLenBytes(buf, []byte(strings.ToLower(out.RecipientAddress)))
	buf = appendLenBytes(buf, []byte(out.TotalCreditWei))
	buf = appendLenBytes(buf, []byte(out.PendingCreditWei))
	buf = appendLenBytes(buf, []byte(out.FinalizedCreditWei))
	var cntBuf [16]byte
	binary.BigEndian.PutUint64(cntBuf[0:8], uint64(out.VerifiedRolloutCount))
	binary.BigEndian.PutUint64(cntBuf[8:16], uint64(out.SpotCheckedCount))
	buf = append(buf, cntBuf[:]...)
	buf = appendLenBytes(buf, []byte(out.SignedAt))
	for _, ep := range out.Epochs {
		var epBuf [16]byte
		binary.BigEndian.PutUint64(epBuf[0:8], ep.EpochID)
		binary.BigEndian.PutUint64(epBuf[8:16], uint64(ep.VerifiedRollouts))
		buf = append(buf, epBuf[:]...)
		buf = appendLenBytes(buf, []byte(ep.Status))
		buf = appendLenBytes(buf, []byte(ep.CreditWei))
		buf = appendLenBytes(buf, []byte(ep.MerkleRoot))
	}
	return buf
}

// VerifyCreditAttestation verifies the ML-DSA-65 ledger signature on a
// CreditsOut response.
func VerifyCreditAttestation(out *CreditsOut) error {
	if out == nil {
		return errors.New("nil credits response")
	}
	if out.SignatureAlg != SignatureAlgMLDSA65 {
		return fmt.Errorf("unexpected signature_alg %q", out.SignatureAlg)
	}
	pubRaw, err := base64.StdEncoding.DecodeString(out.LedgerPublicKeyB64)
	if err != nil {
		return fmt.Errorf("decode ledger_public_key_b64: %w", err)
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pubRaw)
	if err != nil {
		return fmt.Errorf("parse ledger ML-DSA-65 public key: %w", err)
	}
	sigRaw, err := base64.StdEncoding.DecodeString(out.LedgerSignatureB64)
	if err != nil {
		return fmt.Errorf("decode ledger_signature_b64: %w", err)
	}
	return mldsa.Verify(pk, CanonicalCreditPayload(out), sigRaw, &mldsa.Options{Context: CreditAttestationDomain})
}

// ShouldSpotCheck deterministically derives a per-receipt spot-check decision
// and seed using HMAC-SHA256 keyed by the epoch's server-side salt.
func ShouldSpotCheck(epochSalt []byte, leaseID, taskID, nodeID, receiptDigest string, rateBPS uint16) (required bool, seedHex string) {
	mac := hmac.New(sha256.New, epochSalt)
	_, _ = mac.Write([]byte("hanzo:rlvr:spot-check:v1\x00"))
	_, _ = mac.Write([]byte(leaseID))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(taskID))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(nodeID))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(receiptDigest))
	sum := mac.Sum(nil)
	seedHex = hex.EncodeToString(sum)
	if rateBPS == 0 {
		return false, seedHex
	}
	if rateBPS >= 10000 {
		return true, seedHex
	}
	draw := binary.BigEndian.Uint16(sum[:2]) % 10000
	return draw < rateBPS, seedHex
}

// Keccak256 computes the Ethereum/Solidity legacy Keccak-256 digest using
// golang.org/x/crypto/sha3.
func Keccak256(parts ...[]byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// ParseEVMAddress parses and validates a 20-byte 0x-prefixed EVM address.
func ParseEVMAddress(s string) ([20]byte, string, error) {
	var addr [20]byte
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "0x") && !strings.HasPrefix(trimmed, "0X") {
		return addr, "", errors.New("address must start with 0x")
	}
	raw, err := hex.DecodeString(trimmed[2:])
	if err != nil || len(raw) != 20 {
		return addr, "", errors.New("address must be 20 bytes (40 hex chars)")
	}
	copy(addr[:], raw)
	return addr, "0x" + strings.ToLower(hex.EncodeToString(addr[:])), nil
}

// DeriveRecipientAddress deterministically derives a valid 20-byte 0x EVM
// recipient address from an ML-DSA-65 public key via Keccak256(pubKey)[12:32].
func DeriveRecipientAddress(pubKeyRaw []byte) string {
	h := Keccak256(pubKeyRaw)
	return "0x" + hex.EncodeToString(h[12:32])
}

// EncodePoAIMerkleLeaf produces the exact 160-byte ABI encoding matching
// Solidity:
//
//	abi.encode(uint256(chainId), address(settlementContract), uint256(epochId), address(recipientAddress), uint256(amountWei))
func EncodePoAIMerkleLeaf(chainID uint64, settlementContract string, epochID uint64, recipientAddress string, amountWei *big.Int) ([]byte, error) {
	contractAddr, _, err := ParseEVMAddress(settlementContract)
	if err != nil {
		return nil, fmt.Errorf("settlement contract: %w", err)
	}
	recipientAddr, _, err := ParseEVMAddress(recipientAddress)
	if err != nil {
		return nil, fmt.Errorf("recipient address: %w", err)
	}
	if amountWei == nil || amountWei.Sign() < 0 {
		return nil, errors.New("amountWei must be non-negative")
	}
	if amountWei.BitLen() > 256 {
		return nil, errors.New("amountWei exceeds uint256")
	}

	out := make([]byte, 160)
	// Word 0: uint256(chainId)
	binary.BigEndian.PutUint64(out[24:32], chainID)
	// Word 1: address(settlementContract) left-padded with 12 zero bytes
	copy(out[44:64], contractAddr[:])
	// Word 2: uint256(epochId)
	binary.BigEndian.PutUint64(out[88:96], epochID)
	// Word 3: address(recipientAddress) left-padded with 12 zero bytes
	copy(out[108:128], recipientAddr[:])
	// Word 4: uint256(amountWei) right-aligned in 32 bytes
	amountWei.FillBytes(out[128:160])
	return out, nil
}

// HashPoAIMerkleLeaf computes the double-hashed leaf matching PoAISettlementV1.sol:
//
//	h1   = keccak256(abi.encode(chainId, settlementContract, epochId, recipientAddress, amountWei))
//	leaf = keccak256(h1)
//
// Double-hashing the 32-byte inner digest defeats second-preimage attacks
// against 64-byte internal Merkle nodes.
func HashPoAIMerkleLeaf(chainID uint64, settlementContract string, epochID uint64, recipientAddress string, amountWei *big.Int) ([32]byte, error) {
	encoded, err := EncodePoAIMerkleLeaf(chainID, settlementContract, epochID, recipientAddress, amountWei)
	if err != nil {
		return [32]byte{}, err
	}
	h1 := Keccak256(encoded)
	return Keccak256(h1[:]), nil
}

// MerkleLeafInput represents one settled recipient payout in an epoch.
type MerkleLeafInput struct {
	ContributorID    string
	RecipientAddress string
	AmountWei        *big.Int
}

// MerkleLeafProof holds the leaf hash, position, and sibling proof for one
// recipient in a sealed epoch.
type MerkleLeafProof struct {
	ContributorID    string
	RecipientAddress string
	AmountWei        string
	LeafIndex        int
	LeafHex          string
	ProofHex         []string
}

// MerkleTree is a deterministic sorted-pair Keccak-256 Merkle tree compatible
// with OpenZeppelin MerkleProof.verify(proof, root, leaf).
type MerkleTree struct {
	RootHex string
	Leaves  []MerkleLeafProof
}

func hashMerklePair(a, b [32]byte) [32]byte {
	if bytes.Compare(a[:], b[:]) < 0 {
		return Keccak256(a[:], b[:])
	}
	return Keccak256(b[:], a[:])
}

// BuildMerkleTree deterministically sorts recipients, encodes every leaf using
// Solidity abi.encode + Keccak-256, builds the sorted-pair Merkle tree (with
// odd-node promotion to avoid duplicate-tail malleability), and computes all
// inclusion proofs.
func BuildMerkleTree(chainID uint64, settlementContract string, epochID uint64, inputs []MerkleLeafInput) (*MerkleTree, error) {
	if len(inputs) == 0 {
		zero := [32]byte{}
		return &MerkleTree{
			RootHex: "0x" + hex.EncodeToString(zero[:]),
			Leaves:  nil,
		}, nil
	}

	sorted := make([]MerkleLeafInput, len(inputs))
	copy(sorted, inputs)
	for i := range sorted {
		_, norm, err := ParseEVMAddress(sorted[i].RecipientAddress)
		if err != nil {
			return nil, fmt.Errorf("leaf %d recipient: %w", i, err)
		}
		sorted[i].RecipientAddress = norm
	}
	slices.SortFunc(sorted, func(a, b MerkleLeafInput) int {
		if c := strings.Compare(a.RecipientAddress, b.RecipientAddress); c != 0 {
			return c
		}
		return a.AmountWei.Cmp(b.AmountWei)
	})

	level := make([][32]byte, len(sorted))
	for i, item := range sorted {
		h, err := HashPoAIMerkleLeaf(chainID, settlementContract, epochID, item.RecipientAddress, item.AmountWei)
		if err != nil {
			return nil, fmt.Errorf("hash leaf %d: %w", i, err)
		}
		level[i] = h
	}

	levels := [][][32]byte{level}
	cur := level
	for len(cur) > 1 {
		next := make([][32]byte, 0, (len(cur)+1)/2)
		for i := 0; i < len(cur); i += 2 {
			if i+1 < len(cur) {
				next = append(next, hashMerklePair(cur[i], cur[i+1]))
			} else {
				// Promote odd node without duplicating to avoid second-preimage/tail malleability.
				next = append(next, cur[i])
			}
		}
		levels = append(levels, next)
		cur = next
	}

	root := levels[len(levels)-1][0]
	proofs := make([]MerkleLeafProof, len(sorted))
	for idx, item := range sorted {
		pos := idx
		p := make([]string, 0, len(levels)-1)
		for lvl := 0; lvl < len(levels)-1; lvl++ {
			nodes := levels[lvl]
			if pos%2 == 0 {
				if pos+1 < len(nodes) {
					p = append(p, "0x"+hex.EncodeToString(nodes[pos+1][:]))
				}
			} else {
				p = append(p, "0x"+hex.EncodeToString(nodes[pos-1][:]))
			}
			pos /= 2
		}
		proofs[idx] = MerkleLeafProof{
			ContributorID:    item.ContributorID,
			RecipientAddress: item.RecipientAddress,
			AmountWei:        item.AmountWei.String(),
			LeafIndex:        idx,
			LeafHex:          "0x" + hex.EncodeToString(levels[0][idx][:]),
			ProofHex:         p,
		}
	}

	return &MerkleTree{
		RootHex: "0x" + hex.EncodeToString(root[:]),
		Leaves:  proofs,
	}, nil
}

func parseHex32(s string) ([32]byte, error) {
	var out [32]byte
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	raw, err := hex.DecodeString(trimmed)
	if err != nil || len(raw) != 32 {
		return out, errors.New("expected 32-byte 0x-prefixed hex hash")
	}
	copy(out[:], raw)
	return out, nil
}

// VerifyMerkleProof verifies a sorted-pair Keccak-256 Merkle inclusion proof
// using the exact algorithm of OpenZeppelin MerkleProof.verify(proof, root, leaf).
func VerifyMerkleProof(leafHex string, proofHex []string, rootHex string) (bool, error) {
	computed, err := parseHex32(leafHex)
	if err != nil {
		return false, fmt.Errorf("leaf: %w", err)
	}
	root, err := parseHex32(rootHex)
	if err != nil {
		return false, fmt.Errorf("root: %w", err)
	}
	for i, stepHex := range proofHex {
		sib, err := parseHex32(stepHex)
		if err != nil {
			return false, fmt.Errorf("proof[%d]: %w", i, err)
		}
		computed = hashMerklePair(computed, sib)
	}
	return bytes.Equal(computed[:], root[:]), nil
}
