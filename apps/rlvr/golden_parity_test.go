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

package rlvr_test

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"

	"hanzo.ai/cloud/apps/rlvr"
)

// Immutable cross-boundary golden vectors cross-verified against:
//   - Foundry `cast abi-encode` + `cast keccak` matching PoAIMerkleDistributorV1.sol
//     (`keccak256(bytes.concat(keccak256(abi.encode(block.chainid, address(this), epochId, recipient, amount))))`)
//     and OpenZeppelin `MerkleProof.verifyCalldata` sorted-pair Keccak-256 trees.
//   - Rust `hanzod::public_rlvr` (`RlvrTaskLease`, `RlvrSubmitRequest`, `RlvrSubmitResponse`,
//     and `canonical_submit_payload_v2` under `hanzo-rlvr-submit-v2` with FIPS 204 ML-DSA-65).
const (
	goldenChainID            uint64 = 36963
	goldenSettlementContract        = "0x11223344556677889900aAbBcCdDeEfF12345678"

	goldenAddrBob     = "0x0000000000000000000000000000000000000b0b"
	goldenAddrCharlie = "0x000000000000000000000000000000000000c0c0"
	goldenAddrDave    = "0x000000000000000000000000000000000000dade"
	goldenAddrAlice   = "0x00000000000000000000000000000000000a11ce"
	goldenAddrErin    = "0xabcdef0123456789abcdef0123456789abcdef01"
	goldenAddrErinMix = "0xAbCdEf0123456789aBcDeF0123456789AbCdEf01"

	// Audited historical public user PoAI replay allocation (Epoch 0): 64,353.8 AI.
	goldenHistoricalUserReplayWei = "64353800000000000000000"

	// 1-leaf Epoch 0 (64,353.8 AI historical replay) — verified via cast abi-encode + cast keccak.
	golden1LeafABIHex = "0000000000000000000000000000000000000000000000000000000000009063" +
		"00000000000000000000000011223344556677889900aabbccddeeff12345678" +
		"0000000000000000000000000000000000000000000000000000000000000000" +
		"000000000000000000000000abcdef0123456789abcdef0123456789abcdef01" +
		"000000000000000000000000000000000000000000000da0a0618af465340000"
	golden1Leaf0 = "0xc826db2f371f219946a552c47880a12e53ab8dc8e6268befc002590babb3af40"

	// 2-leaf Epoch 0 (40,000 AI + 24,353.8 AI = 64,353.8 AI) — exercises swapped sorted-pair (L1 < L0).
	golden2Leaf0Bob   = "0xd9fc92e15ffe014777b63ec3104c0e3ceef72d277a12f6a835280d78449795df"
	golden2Leaf1Alice = "0xbeccef096a5d705a683caddc7d382d56159f28e1a2dc576420839812920ce49a"
	golden2Root       = "0x7f372827eba272b13a1df6e1f78999fc0d7e656035361ba0bd7ce4ed7c596065"

	// 3-leaf Epoch 0 (20,000 + 4,353.8 + 40,000 = 64,353.8 AI) — matches PoAIMerkleDistributorV1.t.sol
	// amounts and exercises odd-node promotion without self-duplication.
	golden3Leaf0Bob     = "0x73361d68dd9a27181e0a2289e14db575ffb1d12f9b4d1c8fa089626b82e1cc63"
	golden3Leaf1Charlie = "0xcc6fa58fb2150a6742520f5710d3886e0c77ce6227652724ed132d005a593669"
	golden3Leaf2Alice   = "0xa5e3863f6d9af241029ddc968deb147633073563ada42bd20a705efc098865e9"
	golden3Pair01       = "0x3b5ca563cfd8db81d3f400d28387fa84fee0fba267f208719f93c57cd00dde55"
	golden3Root         = "0x7d2b83579d96b1e52f45f04879d73ce9c9d41a9fc07fc09479ca47becb6539a2"

	// 5-leaf Epoch 1 — exercises depth-3 tree with mixed sorted-pair orderings and multi-level odd promotion.
	golden5Leaf0Bob     = "0x2585402f083205c073c12d5f03cb6814ebbd3ba6de49d312b2789ca909a45792"
	golden5Leaf1Charlie = "0xd6a9cb7ed0aa17dd4754f4016c10ed21f803617728fa2b3b32413758946aec92"
	golden5Leaf2Dave    = "0x950f39392c1f338043ce9a0b428fa2f2ade8cbb248963015cdefa5eeaaf029a5"
	golden5Leaf3Alice   = "0x60e52bd1f6a534e67a64df186e83ebfe2f07a5bf98959fb5cb250e8b903816a1"
	golden5Leaf4Erin    = "0xa400407b8c527325a060c659bd3418424b357ef5ca18c6182b370a589fa2f78c"
	golden5Pair01       = "0x17be6cad6562df87a3cc01ddb501c3e699342e957865969128334e4e7ed0819c"
	golden5Pair23       = "0x69ef1efe8d4b99b85491205913c63296f6be2a4641b3e034c8c7344ec0a7dc86"
	golden5Pair0123     = "0x9cdcaf634d3d7be654a33b8fa12fd7b91965e88741eeed540402bed6cb16c6d6"
	golden5Root         = "0x68e2100e3a677dddd4addc915b2ac0baf7e41127adcb87fdf7fde5b2aa21c64b"

	// Rust `hanzod::public_rlvr` <-> Go `apps/rlvr` `hanzo-rlvr-submit-v2` golden vector.
	goldenLeaseID        = "rlvr_lease_0123456789abcdef0123456789abcdef"
	goldenTaskID         = "rlvr-math-001"
	goldenNodeID         = "node-0123456789abcdef"
	goldenModelSHA       = "8a4f2c91d7e0b53a6c19f4d8e2b7a05c3f1d8e9a4b6c2d7e5f0a1b3c4d5e6f70"
	goldenFinalAnswer    = `\boxed{625}`
	goldenReasoningTrace = "Sum of first n odd numbers equals n^2 = 25^2 = 625."
	goldenAnswerSHA256   = "49b230bba90a405aac1651fcb6ae57b3b6c99da2e95edd0cb61fc748ccef6b6b"
	goldenTraceSHA256    = "ba24810b541d2a44ae14166df9aad580778f89c0c0bf6ee565574591b6b1fcf5"
	goldenWitness        = "sha256:f7b1f0c48033642027fcd708a71b19d39d4d7f2ad1491595fd788f2f4387bc37"
	goldenWitnessSHA256  = "99786cdf5e72ad0c2fe8ac4105064c6a4ba2df44bc27c94a87549f23d5cbe25f"

	goldenPreimageEmptyWalletSHA256 = "884d700fd95060dab0c1268628b617dfeeb735c67e09c085b5531a44555c7317"
	goldenPreimageEmptyWalletBytes  = 361
	goldenPreimageWithWalletSHA256  = "61926e4d1f5b80839b47d361187f052fe1bc2663117589f592b9b105ca3da6f4"
	goldenPreimageWithWalletBytes   = 403
)

func mustBigInt(t *testing.T, dec string) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(dec, 10)
	if !ok {
		t.Fatalf("invalid decimal big.Int %q", dec)
	}
	return n
}

func TestGoldenSolidityPoAIMerkleDistributorParity(t *testing.T) {
	if rlvr.HanzoMainnetChainID != goldenChainID {
		t.Fatalf("HanzoMainnetChainID = %d, want %d", rlvr.HanzoMainnetChainID, goldenChainID)
	}

	// Verify exact 160-byte ABI encoding for the Epoch 0 historical 64,353.8 AI replay leaf.
	enc, err := rlvr.EncodePoAIMerkleLeaf(
		goldenChainID,
		goldenSettlementContract,
		0,
		goldenAddrErinMix,
		mustBigInt(t, goldenHistoricalUserReplayWei),
	)
	if err != nil {
		t.Fatalf("EncodePoAIMerkleLeaf: %v", err)
	}
	if len(enc) != 160 {
		t.Fatalf("ABI encoded length = %d, want 160", len(enc))
	}
	if got := hex.EncodeToString(enc); got != golden1LeafABIHex {
		t.Fatalf("EncodePoAIMerkleLeaf hex mismatch:\n got: %s\nwant: %s", got, golden1LeafABIHex)
	}

	leaf1Hash, err := rlvr.HashPoAIMerkleLeaf(
		goldenChainID,
		goldenSettlementContract,
		0,
		goldenAddrErin,
		mustBigInt(t, goldenHistoricalUserReplayWei),
	)
	if err != nil {
		t.Fatalf("HashPoAIMerkleLeaf: %v", err)
	}
	if got := "0x" + hex.EncodeToString(leaf1Hash[:]); got != golden1Leaf0 {
		t.Fatalf("1-leaf HashPoAIMerkleLeaf = %s, want %s", got, golden1Leaf0)
	}

	type wantLeaf struct {
		recipient string
		amountWei string
		leafHex   string
		proofHex  []string
	}
	cases := []struct {
		name     string
		epochID  uint64
		inputs   []rlvr.MerkleLeafInput // intentionally unsorted to prove canonical address sorting
		wantRoot string
		want     []wantLeaf
	}{
		{
			name:    "1-leaf-epoch0-historical-replay-64353.8-AI",
			epochID: 0,
			inputs: []rlvr.MerkleLeafInput{
				{ContributorID: "erin", RecipientAddress: goldenAddrErinMix, AmountWei: mustBigInt(t, goldenHistoricalUserReplayWei)},
			},
			wantRoot: golden1Leaf0,
			want: []wantLeaf{
				{
					recipient: goldenAddrErin,
					amountWei: goldenHistoricalUserReplayWei,
					leafHex:   golden1Leaf0,
					proofHex:  []string{},
				},
			},
		},
		{
			name:    "2-leaf-epoch0-split-64353.8-AI",
			epochID: 0,
			inputs: []rlvr.MerkleLeafInput{
				{ContributorID: "alice", RecipientAddress: goldenAddrAlice, AmountWei: mustBigInt(t, "24353800000000000000000")},
				{ContributorID: "bob", RecipientAddress: goldenAddrBob, AmountWei: mustBigInt(t, "40000000000000000000000")},
			},
			wantRoot: golden2Root,
			want: []wantLeaf{
				{
					recipient: goldenAddrBob,
					amountWei: "40000000000000000000000",
					leafHex:   golden2Leaf0Bob,
					proofHex:  []string{golden2Leaf1Alice},
				},
				{
					recipient: goldenAddrAlice,
					amountWei: "24353800000000000000000",
					leafHex:   golden2Leaf1Alice,
					proofHex:  []string{golden2Leaf0Bob},
				},
			},
		},
		{
			name:    "3-leaf-epoch0-historical-replay-odd-promotion",
			epochID: 0,
			inputs: []rlvr.MerkleLeafInput{
				{ContributorID: "alice", RecipientAddress: goldenAddrAlice, AmountWei: mustBigInt(t, "40000000000000000000000")},
				{ContributorID: "charlie", RecipientAddress: goldenAddrCharlie, AmountWei: mustBigInt(t, "4353800000000000000000")},
				{ContributorID: "bob", RecipientAddress: goldenAddrBob, AmountWei: mustBigInt(t, "20000000000000000000000")},
			},
			wantRoot: golden3Root,
			want: []wantLeaf{
				{
					recipient: goldenAddrBob,
					amountWei: "20000000000000000000000",
					leafHex:   golden3Leaf0Bob,
					proofHex:  []string{golden3Leaf1Charlie, golden3Leaf2Alice},
				},
				{
					recipient: goldenAddrCharlie,
					amountWei: "4353800000000000000000",
					leafHex:   golden3Leaf1Charlie,
					proofHex:  []string{golden3Leaf0Bob, golden3Leaf2Alice},
				},
				{
					recipient: goldenAddrAlice,
					amountWei: "40000000000000000000000",
					leafHex:   golden3Leaf2Alice,
					proofHex:  []string{golden3Pair01},
				},
			},
		},
		{
			name:    "5-leaf-epoch1-rlvr-multi-level-odd-promotion",
			epochID: 1,
			inputs: []rlvr.MerkleLeafInput{
				{ContributorID: "erin", RecipientAddress: goldenAddrErinMix, AmountWei: mustBigInt(t, goldenHistoricalUserReplayWei)},
				{ContributorID: "dave", RecipientAddress: goldenAddrDave, AmountWei: mustBigInt(t, "3750000000000000000")},
				{ContributorID: "bob", RecipientAddress: goldenAddrBob, AmountWei: mustBigInt(t, "1000000000000000000")},
				{ContributorID: "alice", RecipientAddress: goldenAddrAlice, AmountWei: mustBigInt(t, "10000000000000000000")},
				{ContributorID: "charlie", RecipientAddress: goldenAddrCharlie, AmountWei: mustBigInt(t, "2500000000000000000")},
			},
			wantRoot: golden5Root,
			want: []wantLeaf{
				{
					recipient: goldenAddrBob,
					amountWei: "1000000000000000000",
					leafHex:   golden5Leaf0Bob,
					proofHex:  []string{golden5Leaf1Charlie, golden5Pair23, golden5Leaf4Erin},
				},
				{
					recipient: goldenAddrCharlie,
					amountWei: "2500000000000000000",
					leafHex:   golden5Leaf1Charlie,
					proofHex:  []string{golden5Leaf0Bob, golden5Pair23, golden5Leaf4Erin},
				},
				{
					recipient: goldenAddrDave,
					amountWei: "3750000000000000000",
					leafHex:   golden5Leaf2Dave,
					proofHex:  []string{golden5Leaf3Alice, golden5Pair01, golden5Leaf4Erin},
				},
				{
					recipient: goldenAddrAlice,
					amountWei: "10000000000000000000",
					leafHex:   golden5Leaf3Alice,
					proofHex:  []string{golden5Leaf2Dave, golden5Pair01, golden5Leaf4Erin},
				},
				{
					recipient: goldenAddrErin,
					amountWei: goldenHistoricalUserReplayWei,
					leafHex:   golden5Leaf4Erin,
					proofHex:  []string{golden5Pair0123},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := rlvr.BuildMerkleTree(goldenChainID, goldenSettlementContract, tc.epochID, tc.inputs)
			if err != nil {
				t.Fatalf("BuildMerkleTree: %v", err)
			}
			if tree.RootHex != tc.wantRoot {
				t.Fatalf("root mismatch:\n got: %s\nwant: %s", tree.RootHex, tc.wantRoot)
			}
			if len(tree.Leaves) != len(tc.want) {
				t.Fatalf("leaf count = %d, want %d", len(tree.Leaves), len(tc.want))
			}

			for i, w := range tc.want {
				got := tree.Leaves[i]
				if got.LeafIndex != i {
					t.Errorf("leaf[%d].LeafIndex = %d, want %d", i, got.LeafIndex, i)
				}
				if got.RecipientAddress != w.recipient {
					t.Errorf("leaf[%d].RecipientAddress = %s, want %s", i, got.RecipientAddress, w.recipient)
				}
				if got.AmountWei != w.amountWei {
					t.Errorf("leaf[%d].AmountWei = %s, want %s", i, got.AmountWei, w.amountWei)
				}
				if got.LeafHex != w.leafHex {
					t.Errorf("leaf[%d].LeafHex = %s, want %s", i, got.LeafHex, w.leafHex)
				}
				if !slices.Equal(got.ProofHex, w.proofHex) {
					t.Errorf("leaf[%d].ProofHex = %v, want %v", i, got.ProofHex, w.proofHex)
				}

				ok, err := rlvr.VerifyMerkleProof(got.LeafHex, got.ProofHex, tree.RootHex)
				if err != nil || !ok {
					t.Fatalf("VerifyMerkleProof(leaf %d) = (%v, %v), want (true, nil)", i, ok, err)
				}

				// Cross-domain negative check: changing chainId or epochId MUST break the proof.
				wrongChainLeaf, err := rlvr.HashPoAIMerkleLeaf(goldenChainID+1, goldenSettlementContract, tc.epochID, got.RecipientAddress, mustBigInt(t, got.AmountWei))
				if err != nil {
					t.Fatalf("HashPoAIMerkleLeaf wrong chain: %v", err)
				}
				okWrong, err := rlvr.VerifyMerkleProof("0x"+hex.EncodeToString(wrongChainLeaf[:]), got.ProofHex, tree.RootHex)
				if err != nil || okWrong {
					t.Fatalf("wrong-chain leaf verified = (%v, %v), want (false, nil)", okWrong, err)
				}

				wrongEpochLeaf, err := rlvr.HashPoAIMerkleLeaf(goldenChainID, goldenSettlementContract, tc.epochID+1, got.RecipientAddress, mustBigInt(t, got.AmountWei))
				if err != nil {
					t.Fatalf("HashPoAIMerkleLeaf wrong epoch: %v", err)
				}
				okWrongEpoch, err := rlvr.VerifyMerkleProof("0x"+hex.EncodeToString(wrongEpochLeaf[:]), got.ProofHex, tree.RootHex)
				if err != nil || okWrongEpoch {
					t.Fatalf("wrong-epoch leaf verified = (%v, %v), want (false, nil)", okWrongEpoch, err)
				}
			}

			// Reversed input order MUST produce identical root, leaf hashes, and proofs.
			rev := slices.Clone(tc.inputs)
			slices.Reverse(rev)
			treeRev, err := rlvr.BuildMerkleTree(goldenChainID, goldenSettlementContract, tc.epochID, rev)
			if err != nil {
				t.Fatalf("BuildMerkleTree reversed: %v", err)
			}
			if treeRev.RootHex != tree.RootHex {
				t.Fatalf("reversed input order changed root: %s != %s", treeRev.RootHex, tree.RootHex)
			}
			for i := range tree.Leaves {
				if treeRev.Leaves[i].LeafHex != tree.Leaves[i].LeafHex || !slices.Equal(treeRev.Leaves[i].ProofHex, tree.Leaves[i].ProofHex) {
					t.Fatalf("reversed input order changed leaf[%d] proof", i)
				}
			}
		})
	}
}

func TestGoldenRustLeaseTaskOutExactTenKeys(t *testing.T) {
	// Rust `hanzod::public_rlvr::RlvrTaskLease` captures ANY unknown field into
	// `#[serde(flatten)] extra: BTreeMap<String, Value>` and hard-rejects the lease
	// whenever `extra` is non-empty. Cloud `LeaseTaskOut` MUST emit these exact 10 keys.
	wantKeys := []string{
		"domain",
		"epoch_id",
		"expires_at",
		"issued_at",
		"lease_id",
		"pinned_model_id",
		"pinned_model_sha",
		"prompt",
		"signing_domain",
		"task_id",
	}

	assertExactLeaseJSON := func(t *testing.T, raw []byte) {
		t.Helper()
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal LeaseTaskOut JSON: %v (raw=%s)", err, raw)
		}
		gotKeys := make([]string, 0, len(obj))
		for k := range obj {
			gotKeys = append(gotKeys, k)
		}
		slices.Sort(gotKeys)
		if !slices.Equal(gotKeys, wantKeys) {
			t.Fatalf("LeaseTaskOut JSON keys drifted from Rust RlvrTaskLease exact 10-key schema:\n got (%d): %v\nwant (%d): %v",
				len(gotKeys), gotKeys, len(wantKeys), wantKeys)
		}

		// Validate field types & invariants required by Rust `validate_rlvr_lease`.
		if sd, ok := obj["signing_domain"].(string); !ok || sd != rlvr.RolloutSigningDomain {
			t.Fatalf("signing_domain = %#v, want %q", obj["signing_domain"], rlvr.RolloutSigningDomain)
		}
		if dom, ok := obj["domain"].(string); !ok || !rlvr.IsValidDomain(dom) {
			t.Fatalf("domain = %#v not in math|code|tool|reasoning", obj["domain"])
		}
		if sha, ok := obj["pinned_model_sha"].(string); !ok || len(sha) != 64 || sha != strings.ToLower(sha) {
			t.Fatalf("pinned_model_sha = %#v, want 64 lowercase hex chars", obj["pinned_model_sha"])
		}
		if _, ok := obj["epoch_id"].(float64); !ok {
			t.Fatalf("epoch_id = %#v, want JSON number", obj["epoch_id"])
		}
		issuedStr, ok1 := obj["issued_at"].(string)
		expiresStr, ok2 := obj["expires_at"].(string)
		if !ok1 || !ok2 {
			t.Fatalf("issued_at/expires_at must be RFC3339 strings: %#v / %#v", obj["issued_at"], obj["expires_at"])
		}
		issuedAt, err := time.Parse(time.RFC3339, issuedStr)
		if err != nil {
			t.Fatalf("issued_at not RFC3339: %v", err)
		}
		expiresAt, err := time.Parse(time.RFC3339, expiresStr)
		if err != nil {
			t.Fatalf("expires_at not RFC3339: %v", err)
		}
		if !expiresAt.After(issuedAt) {
			t.Fatalf("expires_at (%s) must be strictly after issued_at (%s)", expiresStr, issuedStr)
		}
	}

	// (a) Direct struct marshaling check.
	directRaw, err := json.Marshal(rlvr.LeaseTaskOut{
		LeaseID:        goldenLeaseID,
		TaskID:         goldenTaskID,
		Domain:         rlvr.DomainMath,
		Prompt:         "Compute the sum of the first 25 positive odd integers.",
		PinnedModelID:  "zenlm/zen8",
		PinnedModelSHA: goldenModelSHA,
		EpochID:        1,
		IssuedAt:       "2026-12-30T06:00:00Z",
		ExpiresAt:      "2026-12-30T06:15:00Z",
		SigningDomain:  rlvr.RolloutSigningDomain,
	})
	if err != nil {
		t.Fatalf("marshal direct LeaseTaskOut: %v", err)
	}
	assertExactLeaseJSON(t, directRaw)

	// (b) Live HTTP POST /v1/rlvr/tasks/lease response check.
	h := newTestHarness(t, rlvr.Options{})
	_, nodeID := newNodeKey(t)
	code, liveRaw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", map[string]any{
		"node_id":            nodeID,
		"preferred_model_id": "zenlm/zen8",
		"domain":             rlvr.DomainMath,
		"wallet_address":     goldenAddrErin,
	}, contribHeaders("rust-worker", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("POST /v1/rlvr/tasks/lease = %d %s, want 200", code, liveRaw)
	}
	assertExactLeaseJSON(t, liveRaw)
}

func TestGoldenRustCanonicalRolloutPayloadV2AndMLDSA65Parity(t *testing.T) {
	// Verify component SHA-256 hashes match Rust `sha256_hex` and `compute_verifier_witness`.
	ansSum := sha256.Sum256([]byte(goldenFinalAnswer))
	if got := hex.EncodeToString(ansSum[:]); got != goldenAnswerSHA256 {
		t.Fatalf("answer sha256 = %s, want %s", got, goldenAnswerSHA256)
	}
	traceSum := sha256.Sum256([]byte(goldenReasoningTrace))
	if got := hex.EncodeToString(traceSum[:]); got != goldenTraceSHA256 {
		t.Fatalf("trace sha256 = %s, want %s", got, goldenTraceSHA256)
	}
	witnessPreimage := "hanzo-rlvr-witness-v2\n" +
		goldenLeaseID + "\n" +
		goldenTaskID + "\n" +
		goldenModelSHA + "\n" +
		goldenAnswerSHA256 + "\n" +
		goldenTraceSHA256
	witPreSum := sha256.Sum256([]byte(witnessPreimage))
	if got := "sha256:" + hex.EncodeToString(witPreSum[:]); got != goldenWitness {
		t.Fatalf("computed verifier_witness = %s, want %s", got, goldenWitness)
	}
	witSum := sha256.Sum256([]byte(goldenWitness))
	if got := hex.EncodeToString(witSum[:]); got != goldenWitnessSHA256 {
		t.Fatalf("witness sha256 = %s, want %s", got, goldenWitnessSHA256)
	}

	// Case 1: Empty wallet (9 lines, 8 '\n', trailing empty 9th line, NO extra trailing '\n').
	pEmpty := rlvr.RolloutSigningPayload{
		LeaseID:         goldenLeaseID,
		TaskID:          goldenTaskID,
		NodeID:          goldenNodeID,
		ModelSHA:        strings.ToUpper(goldenModelSHA),
		ReasoningTrace:  goldenReasoningTrace,
		FinalAnswer:     goldenFinalAnswer,
		VerifierWitness: goldenWitness,
		WalletAddress:   "",
	}
	rawEmpty := rlvr.CanonicalRolloutPayload(pEmpty)
	wantEmptyStr := "hanzo-rlvr-submit-v2\n" +
		goldenLeaseID + "\n" +
		goldenTaskID + "\n" +
		goldenNodeID + "\n" +
		goldenModelSHA + "\n" +
		goldenAnswerSHA256 + "\n" +
		goldenTraceSHA256 + "\n" +
		goldenWitnessSHA256 + "\n"

	if string(rawEmpty) != wantEmptyStr {
		t.Fatalf("empty-wallet canonical payload mismatch:\n got: %q\nwant: %q", string(rawEmpty), wantEmptyStr)
	}
	if len(rawEmpty) != goldenPreimageEmptyWalletBytes {
		t.Fatalf("empty-wallet payload bytes = %d, want %d", len(rawEmpty), goldenPreimageEmptyWalletBytes)
	}
	if nl := bytes.Count(rawEmpty, []byte{'\n'}); nl != 8 {
		t.Fatalf("empty-wallet newline count = %d, want 8", nl)
	}
	if lines := strings.Split(string(rawEmpty), "\n"); len(lines) != 9 || lines[8] != "" {
		t.Fatalf("empty-wallet split lines = %d (last=%q), want 9 with empty 9th line", len(lines), lines[len(lines)-1])
	}
	sumEmpty := sha256.Sum256(rawEmpty)
	if got := hex.EncodeToString(sumEmpty[:]); got != goldenPreimageEmptyWalletSHA256 {
		t.Fatalf("empty-wallet canonical preimage SHA-256 = %s, want %s", got, goldenPreimageEmptyWalletSHA256)
	}

	// Case 2: Non-zero lowercase 0x wallet (9 lines, 8 '\n', NO trailing '\n'; mixed-case & whitespace normalize identically).
	pWallet := rlvr.RolloutSigningPayload{
		LeaseID:         goldenLeaseID,
		TaskID:          goldenTaskID,
		NodeID:          goldenNodeID,
		ModelSHA:        goldenModelSHA,
		ReasoningTrace:  goldenReasoningTrace,
		FinalAnswer:     goldenFinalAnswer,
		VerifierWitness: goldenWitness,
		WalletAddress:   "  " + goldenAddrErinMix + "  ",
	}
	rawWallet := rlvr.CanonicalRolloutPayload(pWallet)
	wantWalletStr := wantEmptyStr + goldenAddrErin

	if string(rawWallet) != wantWalletStr {
		t.Fatalf("with-wallet canonical payload mismatch:\n got: %q\nwant: %q", string(rawWallet), wantWalletStr)
	}
	if len(rawWallet) != goldenPreimageWithWalletBytes {
		t.Fatalf("with-wallet payload bytes = %d, want %d", len(rawWallet), goldenPreimageWithWalletBytes)
	}
	if nl := bytes.Count(rawWallet, []byte{'\n'}); nl != 8 {
		t.Fatalf("with-wallet newline count = %d, want 8", nl)
	}
	if strings.HasSuffix(string(rawWallet), "\n") {
		t.Fatalf("with-wallet canonical payload must NOT have trailing newline")
	}
	if lines := strings.Split(string(rawWallet), "\n"); len(lines) != 9 || lines[8] != goldenAddrErin {
		t.Fatalf("with-wallet split lines = %d (last=%q), want 9 with %q", len(lines), lines[len(lines)-1], goldenAddrErin)
	}
	sumWallet := sha256.Sum256(rawWallet)
	if got := hex.EncodeToString(sumWallet[:]); got != goldenPreimageWithWalletSHA256 {
		t.Fatalf("with-wallet canonical preimage SHA-256 = %s, want %s", got, goldenPreimageWithWalletSHA256)
	}

	// Verify FIPS 204 ML-DSA-65 deterministic seed -> keypair -> signature cross-verified
	// by BOTH Go stdlib crypto/mldsa and independent Cloudflare CIRCL mldsa65 with empty context.
	var seed [32]byte
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed[:])
	if err != nil {
		t.Fatalf("mldsa.NewPrivateKey: %v", err)
	}
	derivedNode := rlvr.DeriveNodeID(sk.PublicKey().Bytes())
	pSigned := pWallet
	pSigned.NodeID = derivedNode
	pSigned.WalletAddress = goldenAddrErin

	sigB64, pubB64, err := rlvr.SignRolloutReceipt(sk, pSigned)
	if err != nil {
		t.Fatalf("SignRolloutReceipt: %v", err)
	}
	pubRaw, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(pubRaw) != 1952 {
		t.Fatalf("ML-DSA-65 public key decoded len = %d (err=%v), want 1952", len(pubRaw), err)
	}
	sigRaw, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sigRaw) != 3309 {
		t.Fatalf("ML-DSA-65 signature decoded len = %d (err=%v), want 3309", len(sigRaw), err)
	}

	_, _, receiptDigest, err := rlvr.VerifyRolloutSignature(pubB64, sigB64, pSigned)
	if err != nil {
		t.Fatalf("VerifyRolloutSignature: %v", err)
	}
	wantSignedSum := sha256.Sum256(rlvr.CanonicalRolloutPayload(pSigned))
	if receiptDigest != hex.EncodeToString(wantSignedSum[:]) {
		t.Fatalf("receiptDigest = %s, want %s", receiptDigest, hex.EncodeToString(wantSignedSum[:]))
	}

	var circlPK mldsa65.PublicKey
	if err := circlPK.UnmarshalBinary(pubRaw); err != nil {
		t.Fatalf("circl mldsa65 pubkey unmarshal: %v", err)
	}
	if !mldsa65.Verify(&circlPK, rlvr.CanonicalRolloutPayload(pSigned), nil, sigRaw) {
		t.Fatalf("independent CIRCL FIPS 204 ML-DSA-65 empty-context verification failed")
	}
}

func TestGoldenRustSubmitWireJSONRoundtripAndResponseParity(t *testing.T) {
	// Fields deserialized by Rust `hanzod::public_rlvr::RlvrSubmitResponse`.
	rustResponseFields := []string{
		"verified",
		"rollout_id",
		"epoch_id",
		"promotion_state",
		"recipient_address",
		"credit_awarded_wei",
		"spot_check_required",
		"spot_check_seed",
		"receipt_digest",
		"witness_sha256",
	}

	assertSubmitResponseParity := func(t *testing.T, raw []byte, wantRecipient string) {
		t.Helper()
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal SubmitRolloutOut JSON: %v (raw=%s)", err, raw)
		}
		for _, field := range rustResponseFields {
			if _, ok := obj[field]; !ok {
				t.Errorf("SubmitRolloutOut missing field %q required by Rust RlvrSubmitResponse (raw=%s)", field, raw)
			}
		}
		if verified, ok := obj["verified"].(bool); !ok || !verified {
			t.Fatalf("verified = %#v, want true", obj["verified"])
		}
		if _, ok := obj["rollout_id"].(string); !ok {
			t.Fatalf("rollout_id = %#v, want string", obj["rollout_id"])
		}
		if _, ok := obj["epoch_id"].(float64); !ok {
			t.Fatalf("epoch_id = %#v, want JSON integer", obj["epoch_id"])
		}
		if ps, ok := obj["promotion_state"].(string); !ok || ps != rlvr.PromotionStateQuarantined {
			t.Fatalf("promotion_state = %#v, want %q", obj["promotion_state"], rlvr.PromotionStateQuarantined)
		}
		if recip, ok := obj["recipient_address"].(string); !ok || recip != wantRecipient {
			t.Fatalf("recipient_address = %#v, want %q", obj["recipient_address"], wantRecipient)
		}
		if _, ok := obj["credit_awarded_wei"].(string); !ok {
			t.Fatalf("credit_awarded_wei = %#v, want decimal string", obj["credit_awarded_wei"])
		}
		if _, ok := obj["spot_check_required"].(bool); !ok {
			t.Fatalf("spot_check_required = %#v, want bool", obj["spot_check_required"])
		}
		if _, ok := obj["spot_check_seed"].(string); !ok {
			t.Fatalf("spot_check_seed = %#v, want string", obj["spot_check_seed"])
		}
		if _, ok := obj["receipt_digest"].(string); !ok {
			t.Fatalf("receipt_digest = %#v, want string", obj["receipt_digest"])
		}
		if _, ok := obj["witness_sha256"].(string); !ok {
			t.Fatalf("witness_sha256 = %#v, want string", obj["witness_sha256"])
		}
	}

	h := newTestHarness(t, rlvr.Options{
		SettlementContract: goldenSettlementContract,
	})

	wireCases := []struct {
		name          string
		contributor   string
		includeTaskID bool
		includeWallet bool
		wallet        string
	}{
		{
			name:          "rust-wire-with-task_id-and-wallet_address",
			contributor:   "rust-alice",
			includeTaskID: true,
			includeWallet: true,
			wallet:        goldenAddrErin,
		},
		{
			name:          "rust-wire-with-task_id-and-no-wallet_address",
			contributor:   "rust-bob",
			includeTaskID: true,
			includeWallet: false,
		},
		{
			name:          "go-wire-without-task_id-and-with-wallet_address",
			contributor:   "go-charlie",
			includeTaskID: false,
			includeWallet: true,
			wallet:        goldenAddrAlice,
		},
		{
			name:          "go-wire-without-task_id-and-no-wallet_address",
			contributor:   "go-dave",
			includeTaskID: false,
			includeWallet: false,
		},
	}

	for _, tc := range wireCases {
		t.Run(tc.name, func(t *testing.T) {
			sk, nodeID := newNodeKey(t)

			leaseBody := map[string]any{
				"node_id":            nodeID,
				"preferred_model_id": "zenlm/zen8",
				"domain":             rlvr.DomainMath,
			}
			if tc.includeWallet {
				leaseBody["wallet_address"] = tc.wallet
			}
			code, leaseRaw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", leaseBody, contribHeaders(tc.contributor, "hanzo"))
			if code != http.StatusOK {
				t.Fatalf("lease = %d %s, want 200", code, leaseRaw)
			}
			var lease rlvr.LeaseTaskOut
			if err := json.Unmarshal(leaseRaw, &lease); err != nil {
				t.Fatalf("unmarshal lease: %v", err)
			}

			trace, answer, _ := answerForTask(lease.TaskID)
			// Build verifier_witness using Rust's exact `compute_verifier_witness` formula.
			witPre := "hanzo-rlvr-witness-v2\n" +
				lease.LeaseID + "\n" +
				lease.TaskID + "\n" +
				lease.PinnedModelSHA + "\n" +
				sha256Hex(answer) + "\n" +
				sha256Hex(trace)
			witness := "sha256:" + sha256Hex(witPre)

			sigB64, pubB64, err := rlvr.SignRolloutReceipt(sk, rlvr.RolloutSigningPayload{
				LeaseID:         lease.LeaseID,
				TaskID:          lease.TaskID,
				NodeID:          nodeID,
				ModelSHA:        lease.PinnedModelSHA,
				ReasoningTrace:  trace,
				FinalAnswer:     answer,
				VerifierWitness: witness,
				WalletAddress:   tc.wallet,
			})
			if err != nil {
				t.Fatalf("SignRolloutReceipt: %v", err)
			}

			// Exact JSON object emitted by Rust `RlvrSubmitRequest` (with/without task_id & wallet_address).
			wireObj := map[string]any{
				"lease_id":         lease.LeaseID,
				"node_id":          nodeID,
				"public_key_b64":   pubB64,
				"signature_alg":    rlvr.SignatureAlgMLDSA65,
				"signature_b64":    sigB64,
				"model_sha":        lease.PinnedModelSHA,
				"reasoning_trace":  trace,
				"final_answer":     answer,
				"verifier_witness": witness,
			}
			if tc.includeTaskID {
				wireObj["task_id"] = lease.TaskID
			}
			if tc.includeWallet {
				wireObj["wallet_address"] = tc.wallet
			}
			wireBytes, err := json.Marshal(wireObj)
			if err != nil {
				t.Fatalf("marshal wire submit JSON: %v", err)
			}

			// 1. Direct Go `SubmitRolloutIn` JSON unmarshaling must cleanly accept the wire JSON.
			var decoded rlvr.SubmitRolloutIn
			if err := json.Unmarshal(wireBytes, &decoded); err != nil {
				t.Fatalf("json.Unmarshal into SubmitRolloutIn failed: %v", err)
			}
			if decoded.LeaseID != lease.LeaseID || decoded.NodeID != nodeID || decoded.SignatureAlg != rlvr.SignatureAlgMLDSA65 || decoded.WalletAddress != tc.wallet {
				t.Fatalf("decoded SubmitRolloutIn mismatch: %+v", decoded)
			}

			// 2. Live HTTP POST /v1/rlvr/tasks/submit must accept the exact wire JSON and return
			//    every field deserialized by Rust `RlvrSubmitResponse`.
			code, submitRaw := h.doRaw(t, http.MethodPost, "/v1/rlvr/tasks/submit", bytes.NewReader(wireBytes), contribHeaders(tc.contributor, "hanzo"))
			if code != http.StatusOK {
				t.Fatalf("POST /v1/rlvr/tasks/submit = %d %s, want 200", code, submitRaw)
			}

			wantRecipient := tc.wallet
			if wantRecipient == "" {
				wantRecipient = rlvr.DeriveRecipientAddress(sk.PublicKey().Bytes())
			}
			assertSubmitResponseParity(t, submitRaw, wantRecipient)
		})
	}
}
