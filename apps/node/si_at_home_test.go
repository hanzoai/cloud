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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func repeatBytes32(b byte) [32]byte {
	var out [32]byte
	for i := range out {
		out[i] = b
	}
	return out
}

func repeatHex32(b byte) string {
	v := repeatBytes32(b)
	return hex.EncodeToString(v[:])
}

func mustEVM20(t *testing.T, addr string) [20]byte {
	t.Helper()
	out, err := parseEVMAddress(addr)
	if err != nil {
		t.Fatalf("parseEVMAddress(%q): %v", addr, err)
	}
	return out
}

// TestEvoContributionDigestCrossLanguageVectors verifies 100.00% byte-for-byte
// parity against EvoEpochRegistry.t.sol (VEC_POSITIVE and VEC_NEGATIVE) and hanzod.
func TestEvoContributionDigestCrossLanguageVectors(t *testing.T) {
	const (
		vecPositive = "0xd8770d6efcaa5f66b84f1e06d65b1df1528f99f852ca968e53a5feb35d1b7b94"
		vecNegative = "0x78d0e2dcf633c1316fa5cb16172b31e1fcbd70e5203eac6cbe1390c6378d073a"
		nodeWallet1 = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
		nodeWallet2 = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"
	)

	c1 := EvoContributionPayload{
		NodeID:              "bc250-home-01",
		Recipient:           mustEVM20(t, nodeWallet1),
		ParentEpochID:       0,
		BaseBackboneSHA256:  repeatBytes32(0x11),
		ParentDeltaSHA256:   [32]byte{},
		DeltaSHA256:         repeatBytes32(0x22),
		ExpertDiffCount:     0,
		L2NormMicro:         125_000,
		CosineTrustBPS:      8420,
		OrthoLeakPPM:        3,
		VerifierReceiptHash: repeatBytes32(0x33),
		PQAttestationHash:   repeatBytes32(0x44),
	}
	got1 := formatBytes32Hex(ComputeEvoContributionDigest(c1))
	if got1 != vecPositive {
		t.Fatalf("VEC_POSITIVE mismatch:\ngot:  %s\nwant: %s", got1, vecPositive)
	}

	c2 := EvoContributionPayload{
		NodeID:              "byzantine-node-99",
		Recipient:           mustEVM20(t, nodeWallet2),
		ParentEpochID:       7,
		BaseBackboneSHA256:  repeatBytes32(0x11),
		ParentDeltaSHA256:   repeatBytes32(0xaa),
		DeltaSHA256:         repeatBytes32(0xbb),
		ExpertDiffCount:     0,
		L2NormMicro:         250_000,
		CosineTrustBPS:      -3500,
		OrthoLeakPPM:        10,
		VerifierReceiptHash: repeatBytes32(0xcc),
		PQAttestationHash:   repeatBytes32(0xdd),
	}
	got2 := formatBytes32Hex(ComputeEvoContributionDigest(c2))
	if got2 != vecNegative {
		t.Fatalf("VEC_NEGATIVE mismatch:\ngot:  %s\nwant: %s", got2, vecNegative)
	}

	// Mutating any single field must change the digest.
	c1.OrthoLeakPPM = 4
	if formatBytes32Hex(ComputeEvoContributionDigest(c1)) == vecPositive {
		t.Fatal("mutating OrthoLeakPPM did not change contribution digest")
	}
}

// TestPouiReceiptDigestCrossLanguageVectors verifies 100.00% byte-for-byte
// parity against all 4 vectors in PouiSettlement.t.sol and si_at_home.rs.
func TestPouiReceiptDigestCrossLanguageVectors(t *testing.T) {
	cases := []struct {
		name       string
		payload    PouiReceiptPayload
		wantDigest string
		wantReward uint64
	}{
		{
			name: "OpenInference",
			payload: PouiReceiptPayload{
				NodeID:                 "bc250-home-01",
				WalletAddress:          "0x70997970c51812dc3a010c7d01b50e0d17dc79c8",
				WorkClass:              WorkClassOpenInference,
				ModelSHA256:            repeatBytes32(0x11),
				InputDigest:            repeatBytes32(0x22),
				OutputDigest:           repeatBytes32(0x33),
				VerifiedTokens:         12_500,
				VerifiedRolloutsPassed: 0,
				SpotCheckSeed:          repeatBytes32(0x44),
				SpotCheckPassed:        true,
			},
			wantDigest: "0x0d7a80c2c9ca9bc98ecee564d222fd3b08c5b0d7eadaaf2cd5d9d366dc2a8b79",
			wantReward: 25_000,
		},
		{
			name: "RlvrRolloutVerify",
			payload: PouiReceiptPayload{
				NodeID:                 "xbox-sx-dev-01",
				WalletAddress:          "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc",
				WorkClass:              WorkClassRlvrRolloutVerify,
				ModelSHA256:            repeatBytes32(0xaa),
				InputDigest:            repeatBytes32(0xbb),
				OutputDigest:           repeatBytes32(0xcc),
				VerifiedTokens:         4000,
				VerifiedRolloutsPassed: 12,
				SpotCheckSeed:          repeatBytes32(0xdd),
				SpotCheckPassed:        true,
			},
			wantDigest: "0x162e99975afd8d12c87382b38f6769da7aa5cdd17f2cfda71c998d7c4876d7db",
			wantReward: 64_000,
		},
		{
			name: "BlindEval",
			payload: PouiReceiptPayload{
				NodeID:                 "rog-ally-x-07",
				WalletAddress:          "0x90f79bf6eb2c4f870365e785982e1f101e93b906",
				WorkClass:              WorkClassBlindEval,
				ModelSHA256:            repeatBytes32(0x01),
				InputDigest:            repeatBytes32(0x02),
				OutputDigest:           repeatBytes32(0x03),
				VerifiedTokens:         1000,
				VerifiedRolloutsPassed: 4,
				SpotCheckSeed:          [32]byte{},
				SpotCheckPassed:        true,
			},
			wantDigest: "0xd382f29818c43acb3d0a39682644570e6e357ec2054e806025b46c00e9a1672a",
			wantReward: 13_000,
		},
		{
			name: "NullspaceDeltaStep_Bech32",
			payload: PouiReceiptPayload{
				NodeID:                 "mac-m4-max-99",
				WalletAddress:          "hanzo1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq9a8b7c",
				WorkClass:              WorkClassNullspaceDeltaStep,
				ModelSHA256:            repeatBytes32(0xfe),
				InputDigest:            repeatBytes32(0xdc),
				OutputDigest:           repeatBytes32(0xba),
				VerifiedTokens:         50_000,
				VerifiedRolloutsPassed: 8,
				SpotCheckSeed:          repeatBytes32(0x98),
				SpotCheckPassed:        true,
			},
			wantDigest: "0x1ef46c8f887d0c200af4e2d3b67aba7e9f223607923303c7b85b85297db2b0e1",
			wantReward: 280_000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := ComputePouiReceiptDigest(tc.payload)
			if err != nil {
				t.Fatalf("ComputePouiReceiptDigest: %v", err)
			}
			if got := formatBytes32Hex(d); got != tc.wantDigest {
				t.Fatalf("digest mismatch:\ngot:  %s\nwant: %s", got, tc.wantDigest)
			}
			if gotReward := ComputePouiRewardMicroUnits(tc.payload); gotReward != tc.wantReward {
				t.Fatalf("reward mismatch: got %d, want %d", gotReward, tc.wantReward)
			}
		})
	}
}

func TestSiAtHomePublicStatusAndMarketRates(t *testing.T) {
	app := mount(t, gated())

	// Public read endpoints work anonymously (no X-Org-Id / X-User-Id).
	code, body := call(t, app, http.MethodGet, "/v1/node/si-at-home/status", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET status: %d (%s)", code, body)
	}
	var st siAtHomeStatusOut
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("decode status: %v (%s)", err, body)
	}
	if st.Protocol != "HIP-0310/ZIP-0095" || st.ChainID != 36963 {
		t.Fatalf("unexpected status header: %+v", st)
	}
	if st.Contracts.PouiSettlement != PouiSettlementMainnet ||
		st.Contracts.EvoEpochRegistry != EvoEpochRegistryMainnet ||
		st.Contracts.SafeSingletonFactory != SafeSingletonFactory {
		t.Fatalf("unexpected contracts: %+v", st.Contracts)
	}
	if st.Subspace.TensorCount != 57 || st.Subspace.ExpertDiffsAllowed != 0 ||
		st.Subspace.MaxOrthoLeakPPM != 10 || st.Subspace.Hierarchy != "Base ⊕ Global ⊕ P⊥(Project) ⊕ P⊥(User)" {
		t.Fatalf("unexpected subspace: %+v", st.Subspace)
	}

	code, body = call(t, app, http.MethodGet, "/v1/node/si-at-home/market-rates", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET market-rates: %d (%s)", code, body)
	}
	var mr siAtHomeMarketRatesOut
	if err := json.Unmarshal(body, &mr); err != nil {
		t.Fatalf("decode market-rates: %v (%s)", err, body)
	}
	if mr.Schema != "hanzo-open-ai-market-rates/v1" ||
		mr.GPUUSDPerVRAMGBHr != 0.025 ||
		mr.CPUUSDPerCoreHr != 0.012 ||
		mr.NPUUSDPerDeviceHr != 0.080 ||
		mr.RAMUSDPerGBHr != 0.0025 ||
		mr.StorageUSDPerGBDay != 0.0008 ||
		mr.DiskIOUSDPerTB != 0.050 ||
		mr.BandwidthUSDPerGB != 0.015 ||
		mr.FalsificationToDiscoveryRatio != 1.0 {
		t.Fatalf("unexpected market rates: %+v", mr)
	}
}

func TestSiAtHomeBindValidationAndRoundTrip(t *testing.T) {
	app := mount(t, gated())

	// Unauthenticated POST is refused with 401.
	if code, _ := call(t, app, http.MethodPost, "/v1/node/si-at-home/bind", "", map[string]any{
		"node_id":        "bc250-home-01",
		"wallet_address": "0x70997970C51812dc3A010C7d01b50e0d17dc79C8",
	}); code != http.StatusUnauthorized {
		t.Fatalf("unauth bind = %d, want 401", code)
	}

	// Valid EVM 0x address.
	code, body := call(t, app, http.MethodPost, "/v1/node/si-at-home/bind", "acme", map[string]any{
		"node_id":        "bc250-home-01",
		"wallet_address": "0x70997970C51812dc3A010C7d01b50e0d17dc79C8",
	})
	if code != http.StatusOK {
		t.Fatalf("bind EVM: %d (%s)", code, body)
	}
	var out siAtHomeBindOut
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode bind: %v", err)
	}
	if !strings.HasPrefix(out.PairingURI, "hanzo://si-at-home/bind?") ||
		out.SettlementContract != PouiSettlementMainnet ||
		out.ChainID != HanzoMainnetChainID {
		t.Fatalf("unexpected bind out: %+v", out)
	}

	// Valid Bech32 hanzo1... address.
	code, body = call(t, app, http.MethodPost, "/v1/node/si-at-home/bind", "acme", map[string]any{
		"node_id":        "mac-m4-max.01",
		"wallet_address": "hanzo1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq9a8b7c",
	})
	if code != http.StatusOK {
		t.Fatalf("bind Bech32: %d (%s)", code, body)
	}

	// Invalid payloads: private key (64-hex), mnemonic (whitespace), bad node_id, zero address, path.
	badCases := []struct {
		name   string
		nodeID string
		wallet string
	}{
		{"64-hex private key", "n1", "0x" + strings.Repeat("ab", 32)},
		{"bip39 mnemonic", "n1", "abandon ability able about above absent absorb abstract absurd abuse access accident"},
		{"whitespace in wallet", "n1", " 0x70997970C51812dc3A010C7d01b50e0d17dc79C8 "},
		{"zero evm address", "n1", "0x0000000000000000000000000000000000000000"},
		{"nsec private key", "n1", "nsec1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq9a8b7c"},
		{"filesystem path", "n1", "/etc/passwd/hanzo1qqqqqqqqqqqqqqq"},
		{"invalid node_id slash", "bad/node", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"},
		{"empty node_id", "", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"},
		{"oversize node_id", strings.Repeat("a", 129), "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"},
	}
	for _, tc := range badCases {
		code, body := call(t, app, http.MethodPost, "/v1/node/si-at-home/bind", "acme", map[string]any{
			"node_id":        tc.nodeID,
			"wallet_address": tc.wallet,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("bind %s: got %d (%s), want 400", tc.name, code, body)
		}
	}

	// Status counter reflects 2 bound nodes.
	_, body = call(t, app, http.MethodGet, "/v1/node/si-at-home/status", "", nil)
	var st siAtHomeStatusOut
	_ = json.Unmarshal(body, &st)
	if st.BoundNodes != 2 {
		t.Fatalf("bound_nodes = %d, want 2", st.BoundNodes)
	}
}

func TestSiAtHomeReceiptsAcceptReplayAndValidation(t *testing.T) {
	app := mount(t, gated())

	validReq := map[string]any{
		"node_id":                  "bc250-home-01",
		"recipient":                "0x70997970C51812dc3A010C7d01b50e0d17dc79C8",
		"work_class":               WorkClassOpenInference,
		"model_sha256":             repeatHex32(0x11),
		"input_digest":             repeatHex32(0x22),
		"output_digest":            repeatHex32(0x33),
		"verified_tokens":          12_500,
		"verified_rollouts_passed": 0,
		"spot_check_seed":          repeatHex32(0x44),
		"spot_check_passed":        true,
	}

	// Accept valid receipt & match PouiSettlement.t.sol VEC_OPEN_INFERENCE.
	code, body := call(t, app, http.MethodPost, "/v1/node/si-at-home/receipts", "acme", validReq)
	if code != http.StatusOK {
		t.Fatalf("POST receipts accept: %d (%s)", code, body)
	}
	var out siAtHomeReceiptOut
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode receipt out: %v", err)
	}
	const wantVec = "0x0d7a80c2c9ca9bc98ecee564d222fd3b08c5b0d7eadaaf2cd5d9d366dc2a8b79"
	if out.ReceiptDigest != wantVec || out.RewardMicroUnits != 25_000 || !out.Accepted {
		t.Fatalf("unexpected receipt out: %+v", out)
	}

	// Replay same receipt -> 409 Conflict.
	code, body = call(t, app, http.MethodPost, "/v1/node/si-at-home/receipts", "acme", validReq)
	if code != http.StatusConflict {
		t.Fatalf("POST receipts replay: got %d (%s), want 409", code, body)
	}

	// Spot check failed -> 400 Bad Request.
	spotFail := map[string]any{
		"node_id":           "bc250-home-01",
		"wallet_address":    "0x70997970c51812dc3a010c7d01b50e0d17dc79c8",
		"work_class":        WorkClassOpenInference,
		"model_sha256":      repeatHex32(0x11),
		"input_digest":      repeatHex32(0x22),
		"output_digest":     repeatHex32(0x33),
		"verified_tokens":   1000,
		"spot_check_seed":   repeatHex32(0x44),
		"spot_check_passed": false,
	}
	if code, body := call(t, app, http.MethodPost, "/v1/node/si-at-home/receipts", "acme", spotFail); code != http.StatusBadRequest {
		t.Fatalf("spot_check_passed=false: got %d (%s), want 400", code, body)
	}

	// Invalid work_class -> 400.
	badClass := map[string]any{
		"node_id":           "bc250-home-01",
		"wallet_address":    "0x70997970c51812dc3a010c7d01b50e0d17dc79c8",
		"work_class":        4,
		"model_sha256":      repeatHex32(0x11),
		"input_digest":      repeatHex32(0x22),
		"output_digest":     repeatHex32(0x33),
		"verified_tokens":   1000,
		"spot_check_passed": true,
	}
	if code, _ := call(t, app, http.MethodPost, "/v1/node/si-at-home/receipts", "acme", badClass); code != http.StatusBadRequest {
		t.Fatalf("work_class=4: got %d, want 400", code)
	}

	// Reward cap: huge token count caps cleanly at 100_000_000 micro-units without overflow.
	hugeReq := map[string]any{
		"node_id":           "bc250-home-01",
		"wallet_address":    "0x70997970c51812dc3a010c7d01b50e0d17dc79c8",
		"work_class":        WorkClassNullspaceDeltaStep,
		"model_sha256":      repeatHex32(0x55),
		"input_digest":      repeatHex32(0x66),
		"output_digest":     repeatHex32(0x77),
		"verified_tokens":   uint64(900_000_000_000),
		"spot_check_seed":   repeatHex32(0x88),
		"spot_check_passed": true,
	}
	code, body = call(t, app, http.MethodPost, "/v1/node/si-at-home/receipts", "acme", hugeReq)
	if code != http.StatusOK {
		t.Fatalf("capped receipt: %d (%s)", code, body)
	}
	var cappedOut siAtHomeReceiptOut
	_ = json.Unmarshal(body, &cappedOut)
	if cappedOut.RewardMicroUnits != MaxReceiptRewardMicroUnits {
		t.Fatalf("capped reward = %d, want %d", cappedOut.RewardMicroUnits, MaxReceiptRewardMicroUnits)
	}

	// Live status counters reflect both accepted receipts.
	_, body = call(t, app, http.MethodGet, "/v1/node/si-at-home/status", "", nil)
	var st siAtHomeStatusOut
	_ = json.Unmarshal(body, &st)
	if st.SettledReceipts != 2 || st.TotalRewardMicroUnits != 25_000+MaxReceiptRewardMicroUnits {
		t.Fatalf("unexpected status counters: %+v", st)
	}
}

func TestSiAtHomeEvoCommitAcceptReplayAndByzantineGuards(t *testing.T) {
	app := mount(t, gated())

	validEvo := map[string]any{
		"node_id":               "bc250-home-01",
		"recipient":             "0x70997970C51812dc3A010C7d01b50e0d17dc79C8",
		"parent_epoch_id":       0,
		"base_backbone_sha256":  repeatHex32(0x11),
		"parent_delta_sha256":   repeatHex32(0x00),
		"delta_sha256":          repeatHex32(0x22),
		"expert_diff_count":     0,
		"l2_norm_micro":         125_000,
		"cosine_trust_bps":      8420,
		"ortho_leak_ppm":        3,
		"verifier_receipt_hash": repeatHex32(0x33),
		"pq_attestation_hash":   repeatHex32(0x44),
	}

	// Accept valid contribution and verify exact VEC_POSITIVE digest.
	code, body := call(t, app, http.MethodPost, "/v1/node/si-at-home/evo/commit", "acme", validEvo)
	if code != http.StatusOK {
		t.Fatalf("POST evo/commit accept: %d (%s)", code, body)
	}
	var out siAtHomeEvoCommitOut
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode evo out: %v", err)
	}
	const vecPositive = "0xd8770d6efcaa5f66b84f1e06d65b1df1528f99f852ca968e53a5feb35d1b7b94"
	if out.ContributionDigest != vecPositive || !out.Accepted || out.RegistryContract != EvoEpochRegistryMainnet {
		t.Fatalf("unexpected evo out: %+v", out)
	}

	// Replay -> 409 Conflict.
	code, body = call(t, app, http.MethodPost, "/v1/node/si-at-home/evo/commit", "acme", validEvo)
	if code != http.StatusConflict {
		t.Fatalf("POST evo/commit replay: got %d (%s), want 409", code, body)
	}

	// Byzantine / invariant violations -> 400 Bad Request.
	cloneWith := func(k string, v any) map[string]any {
		m := make(map[string]any, len(validEvo))
		for kk, vv := range validEvo {
			m[kk] = vv
		}
		m[k] = v
		return m
	}

	rejections := []struct {
		name string
		body map[string]any
	}{
		{"expert_diff_count=1", cloneWith("expert_diff_count", 1)},
		{"ortho_leak_ppm=11", cloneWith("ortho_leak_ppm", 11)},
		{"cosine_trust_bps=-5000", cloneWith("cosine_trust_bps", -5000)},
		{"cosine_trust_bps=2499", cloneWith("cosine_trust_bps", 2499)},
		{"cosine_trust_bps=10001", cloneWith("cosine_trust_bps", 10001)},
		{"l2_norm_micro=0", cloneWith("l2_norm_micro", 0)},
		{"zero_delta_sha256", cloneWith("delta_sha256", repeatHex32(0x00))},
		{"zero_recipient", cloneWith("recipient", "0x0000000000000000000000000000000000000000")},
	}
	for _, tc := range rejections {
		code, body := call(t, app, http.MethodPost, "/v1/node/si-at-home/evo/commit", "acme", tc.body)
		if code != http.StatusBadRequest {
			t.Fatalf("evo %s: got %d (%s), want 400", tc.name, code, body)
		}
	}

	// Status counter reflects 1 accepted Evo contribution.
	_, body = call(t, app, http.MethodGet, "/v1/node/si-at-home/status", "", nil)
	var st siAtHomeStatusOut
	_ = json.Unmarshal(body, &st)
	if st.EvoContributions != 1 {
		t.Fatalf("evo_contributions = %d, want 1", st.EvoContributions)
	}
}

func TestSiAtHomeRelayBoundedMemoryAndConcurrency(t *testing.T) {
	relay := newSiAtHomeRelayWithCaps(4, 4, 4)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				nodeID := fmt.Sprintf("node-%d-%d", worker, i)
				relay.recordBinding(nodeID, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", time.Now().UTC())
				var d [32]byte
				d[0] = byte(worker)
				d[1] = byte(i)
				relay.recordReceipt(d, 100)
				relay.recordContribution(d)
				_, _, _, _ = relay.snapshot()
			}
		}(g)
	}
	wg.Wait()

	relay.mu.RLock()
	defer relay.mu.RUnlock()
	if len(relay.bindings) > 4 || len(relay.receipts) > 4 || len(relay.contributions) > 4 {
		t.Fatalf("bounded caps exceeded: bindings=%d receipts=%d contributions=%d",
			len(relay.bindings), len(relay.receipts), len(relay.contributions))
	}
}

func TestSiAtHomeRelayExactFIFOEvictionOrder(t *testing.T) {
	const capSize = 3
	relay := newSiAtHomeRelayWithCaps(capSize, capSize, capSize)
	now := time.Now().UTC()

	// Bindings: insert n0, n1, n2; update n0 (must not evict); insert n3 (evicts n0); insert n4 (evicts n1).
	relay.recordBinding("n0", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", now)
	relay.recordBinding("n1", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", now)
	relay.recordBinding("n2", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", now)
	relay.recordBinding("n0", "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC", now)
	if len(relay.bindings) != 3 {
		t.Fatalf("update existing binding changed len: got %d, want 3", len(relay.bindings))
	}
	relay.recordBinding("n3", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", now)
	if _, ok := relay.bindings["n0"]; ok {
		t.Fatal("expected oldest binding n0 to be evicted")
	}
	for _, id := range []string{"n1", "n2", "n3"} {
		if _, ok := relay.bindings[id]; !ok {
			t.Fatalf("expected binding %s to remain present", id)
		}
	}
	relay.recordBinding("n4", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", now)
	if _, ok := relay.bindings["n1"]; ok {
		t.Fatal("expected second-oldest binding n1 to be evicted after wrap-around")
	}

	// Receipts & contributions: insert 0..7 across multiple ring wraps and verify exact FIFO window [5,6,7].
	makeDigest := func(v byte) [32]byte {
		var d [32]byte
		d[0] = v
		return d
	}
	for i := byte(0); i < 8; i++ {
		if !relay.recordReceipt(makeDigest(i), 100) {
			t.Fatalf("receipt %d unexpectedly rejected", i)
		}
		if !relay.recordContribution(makeDigest(i)) {
			t.Fatalf("contribution %d unexpectedly rejected", i)
		}
	}
	// Duplicates within the active FIFO window [5,6,7] must still be rejected.
	for i := byte(5); i < 8; i++ {
		if relay.recordReceipt(makeDigest(i), 100) {
			t.Fatalf("active receipt %d should be rejected as duplicate", i)
		}
		if relay.recordContribution(makeDigest(i)) {
			t.Fatalf("active contribution %d should be rejected as duplicate", i)
		}
	}
	// Evicted oldest digest 0 must be accepted again (and evicts 5).
	if !relay.recordReceipt(makeDigest(0), 100) {
		t.Fatal("evicted receipt 0 should be accepted again")
	}
	if _, ok := relay.receipts[makeDigest(5)]; ok {
		t.Fatal("expected receipt 5 to be evicted next in FIFO order")
	}
	if !relay.recordContribution(makeDigest(0)) {
		t.Fatal("evicted contribution 0 should be accepted again")
	}
	if _, ok := relay.contributions[makeDigest(5)]; ok {
		t.Fatal("expected contribution 5 to be evicted next in FIFO order")
	}
	bn, sr, ec, tr := relay.snapshot()
	if bn != 3 || sr != 9 || ec != 9 || tr != 900 {
		t.Fatalf("unexpected snapshot after FIFO evictions: bound=%d settled=%d evo=%d reward=%d", bn, sr, ec, tr)
	}
}

func TestSiAtHomeDigestOversizedHeapFallbackParity(t *testing.T) {
	longNodeID := strings.Repeat("n", MaxSiAtHomeNodeIDLen+64)
	longWallet := "hanzo1" + strings.Repeat("q", 160)

	poui := PouiReceiptPayload{
		NodeID:                 longNodeID,
		WalletAddress:          longWallet,
		WorkClass:              WorkClassNullspaceDeltaStep,
		ModelSHA256:            repeatBytes32(0x11),
		InputDigest:            repeatBytes32(0x22),
		OutputDigest:           repeatBytes32(0x33),
		VerifiedTokens:         99_999,
		VerifiedRolloutsPassed: 7,
		SpotCheckSeed:          repeatBytes32(0x44),
		SpotCheckPassed:        false,
	}
	gotPoui, err := ComputePouiReceiptDigest(poui)
	if err != nil {
		t.Fatalf("ComputePouiReceiptDigest oversized: %v", err)
	}
	h := sha256.New()
	writeLP := func(b []byte) {
		var lb [4]byte
		binary.BigEndian.PutUint32(lb[:], uint32(len(b)))
		h.Write(lb[:])
		h.Write(b)
	}
	h.Write([]byte(PouiReceiptDomain))
	writeLP([]byte(poui.NodeID))
	writeLP([]byte(poui.WalletAddress))
	writeLP([]byte("nullspace_delta_step"))
	writeLP([]byte(hex.EncodeToString(poui.ModelSHA256[:])))
	writeLP([]byte(hex.EncodeToString(poui.InputDigest[:])))
	writeLP([]byte(hex.EncodeToString(poui.OutputDigest[:])))
	var u64 [8]byte
	binary.BigEndian.PutUint64(u64[:], poui.VerifiedTokens)
	h.Write(u64[:])
	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], poui.VerifiedRolloutsPassed)
	h.Write(u32[:])
	writeLP([]byte(hex.EncodeToString(poui.SpotCheckSeed[:])))
	h.Write([]byte{0})
	var wantPoui [32]byte
	h.Sum(wantPoui[:0])
	if gotPoui != wantPoui {
		t.Fatalf("oversized PoUI digest mismatch:\ngot:  %x\nwant: %x", gotPoui, wantPoui)
	}

	evo := EvoContributionPayload{
		NodeID:              longNodeID,
		Recipient:           mustEVM20(t, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"),
		ParentEpochID:       42,
		BaseBackboneSHA256:  repeatBytes32(0x11),
		ParentDeltaSHA256:   repeatBytes32(0x22),
		DeltaSHA256:         repeatBytes32(0x33),
		ExpertDiffCount:     0,
		L2NormMicro:         500_000,
		CosineTrustBPS:      -1234,
		OrthoLeakPPM:        9,
		VerifierReceiptHash: repeatBytes32(0x44),
		PQAttestationHash:   repeatBytes32(0x55),
	}
	gotEvo := ComputeEvoContributionDigest(evo)
	var raw []byte
	raw = append(raw, EvoContributionDomain...)
	raw = binary.BigEndian.AppendUint32(raw, uint32(len(evo.NodeID)))
	raw = append(raw, evo.NodeID...)
	raw = append(raw, evo.Recipient[:]...)
	raw = binary.BigEndian.AppendUint64(raw, evo.ParentEpochID)
	raw = append(raw, evo.BaseBackboneSHA256[:]...)
	raw = append(raw, evo.ParentDeltaSHA256[:]...)
	raw = append(raw, evo.DeltaSHA256[:]...)
	raw = binary.BigEndian.AppendUint32(raw, evo.ExpertDiffCount)
	raw = binary.BigEndian.AppendUint32(raw, evo.L2NormMicro)
	raw = binary.BigEndian.AppendUint16(raw, uint16(evo.CosineTrustBPS))
	raw = binary.BigEndian.AppendUint32(raw, evo.OrthoLeakPPM)
	raw = append(raw, evo.VerifierReceiptHash[:]...)
	raw = append(raw, evo.PQAttestationHash[:]...)
	wantEvo := sha256.Sum256(raw)
	if gotEvo != wantEvo {
		t.Fatalf("oversized Evo digest mismatch:\ngot:  %x\nwant: %x", gotEvo, wantEvo)
	}
}

var (
	benchSinkDigest [32]byte
	benchSinkU64    uint64
)

func BenchmarkSiAtHomePouiDigest(b *testing.B) {
	payload := PouiReceiptPayload{
		NodeID:                 "bc250-home-01",
		WalletAddress:          "0x70997970c51812dc3a010c7d01b50e0d17dc79c8",
		WorkClass:              WorkClassOpenInference,
		ModelSHA256:            repeatBytes32(0x11),
		InputDigest:            repeatBytes32(0x22),
		OutputDigest:           repeatBytes32(0x33),
		VerifiedTokens:         12_500,
		VerifiedRolloutsPassed: 0,
		SpotCheckSeed:          repeatBytes32(0x44),
		SpotCheckPassed:        true,
	}
	b.ReportAllocs()
	b.ResetTimer()
	var d [32]byte
	for i := 0; i < b.N; i++ {
		var err error
		d, err = ComputePouiReceiptDigest(payload)
		if err != nil {
			b.Fatal(err)
		}
	}
	benchSinkDigest = d
}

func BenchmarkSiAtHomeEvoDigest(b *testing.B) {
	rec, err := parseEVMAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
	if err != nil {
		b.Fatal(err)
	}
	payload := EvoContributionPayload{
		NodeID:              "bc250-home-01",
		Recipient:           rec,
		ParentEpochID:       7,
		BaseBackboneSHA256:  repeatBytes32(0x11),
		ParentDeltaSHA256:   repeatBytes32(0xaa),
		DeltaSHA256:         repeatBytes32(0x22),
		ExpertDiffCount:     0,
		L2NormMicro:         125_000,
		CosineTrustBPS:      8420,
		OrthoLeakPPM:        3,
		VerifierReceiptHash: repeatBytes32(0x33),
		PQAttestationHash:   repeatBytes32(0x44),
	}
	b.ReportAllocs()
	b.ResetTimer()
	var d [32]byte
	for i := 0; i < b.N; i++ {
		d = ComputeEvoContributionDigest(payload)
	}
	benchSinkDigest = d
}

func BenchmarkSiAtHomeRelayRecordReceiptEvict(b *testing.B) {
	const capSize = 1024
	relay := newSiAtHomeRelayWithCaps(capSize, capSize, capSize)
	for i := uint64(0); i < capSize; i++ {
		var d [32]byte
		binary.LittleEndian.PutUint64(d[:8], i)
		relay.recordReceipt(d, 25_000)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var accepted uint64
	for i := 0; i < b.N; i++ {
		var d [32]byte
		binary.LittleEndian.PutUint64(d[:8], capSize+uint64(i))
		if relay.recordReceipt(d, 25_000) {
			accepted++
		}
	}
	atomic.AddUint64(&benchSinkU64, accepted)
}

func BenchmarkSiAtHomeRelayRecordContributionEvict(b *testing.B) {
	const capSize = 1024
	relay := newSiAtHomeRelayWithCaps(capSize, capSize, capSize)
	for i := uint64(0); i < capSize; i++ {
		var d [32]byte
		binary.LittleEndian.PutUint64(d[:8], i)
		relay.recordContribution(d)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var accepted uint64
	for i := 0; i < b.N; i++ {
		var d [32]byte
		binary.LittleEndian.PutUint64(d[:8], capSize+uint64(i))
		if relay.recordContribution(d) {
			accepted++
		}
	}
	atomic.AddUint64(&benchSinkU64, accepted)
}

func BenchmarkSiAtHomeRelaySnapshotParallel(b *testing.B) {
	relay := NewSiAtHomeRelay()
	now := time.Now().UTC()
	for i := 0; i < 64; i++ {
		relay.recordBinding(fmt.Sprintf("node-%d", i), "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", now)
		var d [32]byte
		binary.LittleEndian.PutUint64(d[:8], uint64(i))
		relay.recordReceipt(d, 25_000)
		relay.recordContribution(d)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var sum uint64
		for pb.Next() {
			bn, sr, ec, tr := relay.snapshot()
			sum += bn + sr + ec + tr
		}
		atomic.AddUint64(&benchSinkU64, sum)
	})
}
