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
	"crypto/subtle"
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
// contributor's FIPS 204 ML-DSA-65 key under hanzo-rlvr-submit-v2.
type RolloutSigningPayload struct {
	LeaseID         string
	TaskID          string
	NodeID          string
	ModelSHA        string
	ReasoningTrace  string
	FinalAnswer     string
	VerifierWitness string
	WalletAddress   string
}

// DeriveNodeID computes the canonical node identifier bound to a raw 1952-byte
// FIPS 204 ML-DSA-65 public key: "node-" + hex(sha256(pubKeyRaw)[:8]).
func DeriveNodeID(pubKeyRaw []byte) string {
	sum := sha256.Sum256(pubKeyRaw)
	return "node-" + hex.EncodeToString(sum[:8])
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

// StakeMultiplierMicro returns the StakeMultiplier quantized to 1e-6 precision.
func StakeMultiplierMicro(stake float64) uint64 {
	return uint64(math.Round(StakeMultiplier(stake) * 1_000_000.0))
}

// BaseRewardWei converts micro-AI (1e-6 AI) to wei (1e-18 AI).
func BaseRewardWei(microAI uint64) *big.Int {
	unit := big.NewInt(1_000_000_000_000)
	return new(big.Int).Mul(new(big.Int).SetUint64(microAI), unit)
}

// ComputeRewardWei multiplies baseWei by the deterministic Stake-for-SI
// multiplier quantized to 1e-6 precision so integer wei totals never drift.
func ComputeRewardWei(baseWei *big.Int, stake float64) (*big.Int, float64) {
	mult := StakeMultiplier(stake)
	multMicro := StakeMultiplierMicro(stake)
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

// CanonicalRolloutPayload constructs the exact domain-separated v2 signing
// payload aligned byte-for-byte with Blue RLVR-Node (hanzod):
//
//	hanzo-rlvr-submit-v2\n<lease_id>\n<task_id>\n<node_id>\n<model_sha>\n<sha256_hex(final_answer)>\n<sha256_hex(reasoning_trace)>\n<sha256_hex(verifier_witness)>\n<normalized_lowercase_0x_wallet_or_empty>
func CanonicalRolloutPayload(p RolloutSigningPayload) []byte {
	ansSum := sha256.Sum256([]byte(p.FinalAnswer))
	traceSum := sha256.Sum256([]byte(p.ReasoningTrace))
	witSum := sha256.Sum256([]byte(p.VerifierWitness))

	wallet := strings.ToLower(strings.TrimSpace(p.WalletAddress))
	msg := RolloutSigningDomain + "\n" +
		strings.TrimSpace(p.LeaseID) + "\n" +
		strings.TrimSpace(p.TaskID) + "\n" +
		strings.TrimSpace(p.NodeID) + "\n" +
		strings.ToLower(strings.TrimSpace(p.ModelSHA)) + "\n" +
		hex.EncodeToString(ansSum[:]) + "\n" +
		hex.EncodeToString(traceSum[:]) + "\n" +
		hex.EncodeToString(witSum[:]) + "\n" +
		wallet
	return []byte(msg)
}

// SignRolloutReceipt signs the canonical hanzo-rlvr-submit-v2 rollout payload
// with a FIPS 204 ML-DSA-65 private key (empty FIPS 204 context, standard
// padded Base64).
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

// VerifyRolloutSignature verifies:
//  1. Pre-decode base64 size caps (<= 2624B pubkey, <= 4432B signature),
//  2. Valid 1952-byte FIPS 204 ML-DSA-65 public key & 3309-byte signature,
//  3. Cryptographic node_id binding: node_id == "node-" + hex(sha256(pubRaw)[:8]),
//  4. FIPS 204 ML-DSA-65 signature over CanonicalRolloutPayload with empty context.
func VerifyRolloutSignature(pubKeyB64, sigB64 string, p RolloutSigningPayload) (pubRaw []byte, pubSHA256Hex string, receiptDigestHex string, err error) {
	pkTrim := strings.TrimSpace(pubKeyB64)
	if len(pkTrim) == 0 || len(pkTrim) > MaxPublicKeyB64Len {
		return nil, "", "", fmt.Errorf("public_key_b64 length %d exceeds bound %d", len(pkTrim), MaxPublicKeyB64Len)
	}
	sigTrim := strings.TrimSpace(sigB64)
	if len(sigTrim) == 0 || len(sigTrim) > MaxSignatureB64Len {
		return nil, "", "", fmt.Errorf("signature_b64 length %d exceeds bound %d", len(sigTrim), MaxSignatureB64Len)
	}

	pubRaw, err = base64.StdEncoding.DecodeString(pkTrim)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid public_key_b64: %w", err)
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pubRaw)
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid ML-DSA-65 public key: %w", err)
	}
	derivedNodeID := DeriveNodeID(pubRaw)
	gotNodeID := strings.TrimSpace(p.NodeID)
	if len(gotNodeID) != len(derivedNodeID) || subtle.ConstantTimeCompare([]byte(gotNodeID), []byte(derivedNodeID)) != 1 {
		return nil, "", "", fmt.Errorf("node_id %q does not match ML-DSA-65 public key binding %q", gotNodeID, derivedNodeID)
	}

	sigRaw, err := base64.StdEncoding.DecodeString(sigTrim)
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

var zeroEVMAddress [20]byte

// ParseEVMAddress parses and validates a non-zero 20-byte 0x-prefixed EVM address.
// The zero address (0x0000000000000000000000000000000000000000) is rejected so
// unclaimable Merkle leaves can never be minted.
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
	if addr == zeroEVMAddress {
		return [20]byte{}, "", errors.New("zero address 0x0000000000000000000000000000000000000000 is forbidden")
	}
	return addr, "0x" + strings.ToLower(hex.EncodeToString(addr[:])), nil
}

// DeriveRecipientAddress deterministically derives a non-zero 20-byte 0x EVM
// recipient address from an ML-DSA-65 public key via Keccak256(pubKey)[12:32].
func DeriveRecipientAddress(pubKeyRaw []byte) string {
	h := Keccak256(pubKeyRaw)
	for bytes.Equal(h[12:32], zeroEVMAddress[:]) {
		h = Keccak256(h[:])
	}
	return "0x" + hex.EncodeToString(h[12:32])
}

// EncodePoAIMerkleLeaf produces the exact 160-byte ABI encoding matching
// Solidity PoAISettlementV1.sol:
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
	if amountWei == nil || amountWei.Sign() <= 0 {
		return nil, errors.New("amountWei must be strictly positive")
	}
	if amountWei.BitLen() > 256 {
		return nil, errors.New("amountWei exceeds uint256")
	}

	out := make([]byte, 160)
	binary.BigEndian.PutUint64(out[24:32], chainID)
	copy(out[44:64], contractAddr[:])
	binary.BigEndian.PutUint64(out[88:96], epochID)
	copy(out[108:128], recipientAddr[:])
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
// with OpenZeppelin MerkleProof.verifyCalldata(proof, root, leaf).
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

// BuildMerkleTree deterministically sorts unique non-zero recipients with
// positive AmountWei, encodes every leaf using double-hashed Solidity
// abi.encode + Keccak-256, builds the sorted-pair Merkle tree (with odd-node
// promotion to avoid duplicate-tail malleability), and computes all inclusion
// proofs.
func BuildMerkleTree(chainID uint64, settlementContract string, epochID uint64, inputs []MerkleLeafInput) (*MerkleTree, error) {
	if len(inputs) == 0 {
		return nil, errors.New("cannot build Merkle tree with zero leaves")
	}

	sorted := make([]MerkleLeafInput, len(inputs))
	copy(sorted, inputs)
	seen := make(map[string]struct{}, len(sorted))
	for i := range sorted {
		_, norm, err := ParseEVMAddress(sorted[i].RecipientAddress)
		if err != nil {
			return nil, fmt.Errorf("leaf %d recipient: %w", i, err)
		}
		if sorted[i].AmountWei == nil || sorted[i].AmountWei.Sign() <= 0 {
			return nil, fmt.Errorf("leaf %d amountWei must be strictly positive", i)
		}
		if _, dup := seen[norm]; dup {
			return nil, fmt.Errorf("duplicate recipient address %s in Merkle tree", norm)
		}
		seen[norm] = struct{}{}
		sorted[i].RecipientAddress = norm
	}
	slices.SortFunc(sorted, func(a, b MerkleLeafInput) int {
		return strings.Compare(a.RecipientAddress, b.RecipientAddress)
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
// using the exact algorithm of OpenZeppelin MerkleProof.verifyCalldata(proof, root, leaf).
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
