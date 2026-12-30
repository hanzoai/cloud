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
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"golang.org/x/crypto/sha3"

	"hanzo.ai/cloud/apps/rlvr"
	cloud "hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const testDeployedSettlementContract = "0x9999999999999999999999999999999999999999"

type mockStakeOracle struct {
	byContributor map[string]float64
}

func (m mockStakeOracle) EffectiveStake(_ context.Context, contributorID, _, _ string) (float64, error) {
	return m.byContributor[contributorID], nil
}

type testHarness struct {
	app   *zip.App
	svc   *rlvr.Service
	nowMu sync.Mutex
	now   time.Time
}

func newTestHarness(t *testing.T, opt rlvr.Options) *testHarness {
	t.Helper()
	h := &testHarness{
		now: time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC),
	}
	opt.MemoryOnly = true
	if opt.SettlementContract == "" && !opt.AllowPlaceholderContract {
		opt.SettlementContract = testDeployedSettlementContract
	}
	if opt.Now == nil {
		opt.Now = func() time.Time {
			h.nowMu.Lock()
			defer h.nowMu.Unlock()
			return h.now
		}
	}

	app := zip.New(zip.Config{AppName: "rlvr-test", DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	svc, err := rlvr.UseWithOptions(app, cloud.Deps{}, opt)
	if err != nil {
		t.Fatalf("UseWithOptions: %v", err)
	}
	h.app = app
	h.svc = svc
	t.Cleanup(func() {
		_ = svc.Store().Close()
	})
	return h
}

func (h *testHarness) advance(d time.Duration) {
	h.nowMu.Lock()
	h.now = h.now.Add(d)
	h.nowMu.Unlock()
}

func (h *testHarness) doJSON(t *testing.T, method, path string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		reader = bytes.NewReader(raw)
	}
	return h.doRaw(t, method, path, reader, headers)
}

func (h *testHarness) doRaw(t *testing.T, method, path string, reader io.Reader, headers map[string]string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, reader)
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, out
}

func contribHeaders(user, org string) map[string]string {
	return map[string]string{
		"X-User-Id": user,
		"X-Org-Id":  org,
	}
}

func superHeaders(user, org string) map[string]string {
	return map[string]string{
		"X-User-Id":      user,
		"X-Org-Id":       org,
		"X-User-IsAdmin": "true",
	}
}

func newNodeKey(t *testing.T) (*mldsa.PrivateKey, string) {
	t.Helper()
	sk, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey: %v", err)
	}
	return sk, rlvr.DeriveNodeID(sk.PublicKey().Bytes())
}

func answerForTask(taskID string) (trace, answer, witness string) {
	switch taskID {
	case "rlvr-math-001":
		return "Sum of first n odd numbers equals n^2 = 25^2 = 625.", `\boxed{625}`, `{"steps_checked":true,"formula":"n^2"}`
	case "rlvr-math-002":
		return "7x = 110 - 19 = 91, therefore x = 91 / 7 = 13.", "13", "sha256:" + sha256Hex("math-002-witness")
	case "rlvr-math-003":
		return "Antiderivative of 3x^2 is x^3; evaluated from 0 to 4 gives 64.", "64.0", `{"steps_checked":true}`
	case "rlvr-code-001":
		return "Sorted unique elements of [5,2,9,1,5,6] are [1,2,5,6,9].", `[ 1, 2, 5, 6, 9 ]`, "sha256:" + sha256Hex("code-001-witness")
	case "rlvr-code-002":
		return "Fibonacci sequence F(0..10): 0,1,1,2,3,5,8,13,21,34,55.", "55", `{"tests_passed":10}`
	case "rlvr-tool-001":
		return "Constructing canonical chain_status call with Hanzo mainnet ID 36963.", `{"args":{"finalized":true,"chain_id":36963},"tool":"chain_status"}`, "sha256:" + sha256Hex("tool-001-witness")
	case "rlvr-tool-002":
		return "Constructing canonical verify_epoch call for epoch 1 with keccak256.", `{"args":{"alg":"keccak256","epoch_id":1},"tool":"verify_epoch"}`, `{"schema_valid":true}`
	case "rlvr-reasoning-001":
		return "By universal instantiation, Zen 8 rollouts are quarantined before gating and never auto-merged.", "NO.", "sha256:" + sha256Hex("reasoning-001-witness")
	case "rlvr-reasoning-002":
		return "A tree on n vertices always has n - 1 edges; 6 - 1 = 5.", "5", `{"logic_digest":"tree-edges"}`
	default:
		return "Default verified trace for custom task.", "42", "sha256:" + sha256Hex("custom-witness")
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func signedSubmission(t *testing.T, sk *mldsa.PrivateKey, lease rlvr.LeaseTaskOut, nodeID, trace, answer, witness, wallet string, stake float64) rlvr.SubmitRolloutIn {
	t.Helper()
	sigB64, pubB64, err := rlvr.SignRolloutReceipt(sk, rlvr.RolloutSigningPayload{
		LeaseID:         lease.LeaseID,
		TaskID:          lease.TaskID,
		NodeID:          nodeID,
		ModelSHA:        lease.PinnedModelSHA,
		ReasoningTrace:  trace,
		FinalAnswer:     answer,
		VerifierWitness: witness,
		WalletAddress:   wallet,
	})
	if err != nil {
		t.Fatalf("SignRolloutReceipt: %v", err)
	}
	return rlvr.SubmitRolloutIn{
		LeaseID:         lease.LeaseID,
		NodeID:          nodeID,
		PublicKeyB64:    pubB64,
		SignatureAlg:    rlvr.SignatureAlgMLDSA65,
		SignatureB64:    sigB64,
		ModelSHA:        lease.PinnedModelSHA,
		ReasoningTrace:  trace,
		FinalAnswer:     answer,
		VerifierWitness: witness,
		StakeAmount:     stake,
		WalletAddress:   wallet,
	}
}

func TestFullRLVRLifecycleAndMerkleRoundTrip(t *testing.T) {
	oracle := mockStakeOracle{
		byContributor: map[string]float64{
			"alice": 100.0,
			"bob":   2500.0,
			"carol": 0.0,
		},
	}
	h := newTestHarness(t, rlvr.Options{StakeOracle: oracle})

	// 1. Public GET /v1/rlvr/status (no auth headers required).
	code, raw := h.doJSON(t, http.MethodGet, "/v1/rlvr/status", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/rlvr/status = %d %s", code, raw)
	}
	var st rlvr.StatusOut
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.OK || st.ActiveEpochID != 1 || st.VerifierPolicy.SignatureAlg != rlvr.SignatureAlgMLDSA65 || st.VerifierPolicy.SignatureDomain != "hanzo-rlvr-submit-v2" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.VerifierPolicy.PromotionState != rlvr.PromotionStateQuarantined || st.VerifierPolicy.AutoMergeEnabled || !st.VerifierPolicy.PullOnly {
		t.Fatalf("quarantine/pull-only invariants violated in policy: %+v", st.VerifierPolicy)
	}
	if len(st.PinnedCheckpoints) < 2 || st.PinnedCheckpoints[0].ModelID != "zenlm/zen8" || st.PinnedCheckpoints[1].ModelID != "zenlm/zen8-mlx-4bit" {
		t.Fatalf("unexpected pinned checkpoints: %+v", st.PinnedCheckpoints)
	}

	// 2. Three distinct contributors across domains so Merkle tree exercises odd-leaf promotion.
	type actor struct {
		user, org, node, wallet, domain string
		oracleStake                     float64
		sk                              *mldsa.PrivateKey
		awarded                         *big.Int
	}
	actors := []*actor{
		{user: "alice", org: "hanzo", wallet: "0x1111111111111111111111111111111111111111", domain: rlvr.DomainMath, oracleStake: 100.0},
		{user: "bob", org: "hanzo", wallet: "0x2222222222222222222222222222222222222222", domain: rlvr.DomainTool, oracleStake: 2500.0},
		{user: "carol", org: "zoo", wallet: "0x3333333333333333333333333333333333333333", domain: rlvr.DomainReasoning, oracleStake: 0.0},
	}
	for _, a := range actors {
		a.sk, a.node = newNodeKey(t)

		code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
			NodeID:           a.node,
			Domain:           a.domain,
			PreferredModelID: "zenlm/zen8-mlx-4bit",
			WalletAddress:    a.wallet,
		}, contribHeaders(a.user, a.org))
		if code != http.StatusOK {
			t.Fatalf("%s lease = %d %s", a.user, code, raw)
		}
		var lease rlvr.LeaseTaskOut
		if err := json.Unmarshal(raw, &lease); err != nil {
			t.Fatalf("decode lease: %v", err)
		}
		if lease.Domain != a.domain || lease.PinnedModelID != "zenlm/zen8-mlx-4bit" || lease.EpochID != 1 || lease.SigningDomain != "hanzo-rlvr-submit-v2" {
			t.Fatalf("unexpected lease: %+v", lease)
		}

		// Sign and submit rollout using hanzo-rlvr-submit-v2.
		trace, ans, wit := answerForTask(lease.TaskID)
		sub := signedSubmission(t, a.sk, lease, a.node, trace, ans, wit, a.wallet, 0)

		// Cross-verify FIPS 204 ML-DSA-65 signature with cloudflare/circl/sign/mldsa/mldsa65!
		pubBytes, _ := base64.StdEncoding.DecodeString(sub.PublicKeyB64)
		sigBytes, _ := base64.StdEncoding.DecodeString(sub.SignatureB64)
		var circlPK mldsa65.PublicKey
		if err := circlPK.UnmarshalBinary(pubBytes); err != nil {
			t.Fatalf("circl UnmarshalBinary: %v", err)
		}
		canonPayload := rlvr.CanonicalRolloutPayload(rlvr.RolloutSigningPayload{
			LeaseID:         lease.LeaseID,
			TaskID:          lease.TaskID,
			NodeID:          a.node,
			ModelSHA:        lease.PinnedModelSHA,
			ReasoningTrace:  trace,
			FinalAnswer:     ans,
			VerifierWitness: wit,
			WalletAddress:   a.wallet,
		})
		if !mldsa65.Verify(&circlPK, canonPayload, nil, sigBytes) {
			t.Fatalf("cloudflare/circl ML-DSA-65 cross-verification failed for %s", a.user)
		}

		code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", sub, contribHeaders(a.user, a.org))
		if code != http.StatusOK {
			t.Fatalf("%s submit = %d %s", a.user, code, raw)
		}
		var subOut rlvr.SubmitRolloutOut
		if err := json.Unmarshal(raw, &subOut); err != nil {
			t.Fatalf("decode submit: %v", err)
		}
		if !subOut.Verified || subOut.PromotionState != rlvr.PromotionStateQuarantined {
			t.Fatalf("expected verified + quarantined_for_gate, got %+v", subOut)
		}
		wantWei, _ := rlvr.ComputeRewardWei(rlvr.BaseRewardWei(rlvr.DefaultBaseRewardMicroAI), a.oracleStake)
		if subOut.CreditAwardedWei != wantWei.String() {
			t.Fatalf("%s reward = %s, want oracle-backed %s", a.user, subOut.CreditAwardedWei, wantWei.String())
		}
		a.awarded = wantWei
	}

	// Verify quarantine table invariant.
	qCounts, err := h.svc.Store().QuarantineStateCount(context.Background())
	if err != nil {
		t.Fatalf("QuarantineStateCount: %v", err)
	}
	if len(qCounts) != 1 || qCounts[rlvr.PromotionStateQuarantined] != 3 {
		t.Fatalf("quarantine states = %v, want only quarantined_for_gate=3", qCounts)
	}

	// 3. Check GET /v1/rlvr/credits before seal + verify ML-DSA-65 ledger attestation.
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/credits", nil, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("GET /v1/rlvr/credits = %d %s", code, raw)
	}
	var aliceCredits rlvr.CreditsOut
	_ = json.Unmarshal(raw, &aliceCredits)
	if aliceCredits.PendingCreditWei != actors[0].awarded.String() || aliceCredits.FinalizedCreditWei != "0" || aliceCredits.VerifiedRolloutCount != 1 {
		t.Fatalf("unexpected pre-seal credits: %+v", aliceCredits)
	}
	if err := rlvr.VerifyCreditAttestation(&aliceCredits); err != nil {
		t.Fatalf("VerifyCreditAttestation failed: %v", err)
	}
	tampered := aliceCredits
	tampered.TotalCreditWei = "999999999999999999999999"
	if err := rlvr.VerifyCreditAttestation(&tampered); err == nil {
		t.Fatal("expected VerifyCreditAttestation to fail on tampered balance")
	}

	// 4. Proof before sealing must fail with 409 Conflict; non-admin seal refused.
	if code, _ := h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/1/proof?recipient="+actors[0].wallet, nil, nil); code != http.StatusConflict {
		t.Fatalf("proof on open epoch = %d, want 409", code)
	}
	if code, _ := h.doJSON(t, http.MethodPost, "/v1/rlvr/epochs/seal", nil, contribHeaders("alice", "hanzo")); code != http.StatusForbidden && code != http.StatusUnauthorized {
		t.Fatalf("non-admin seal = %d, want 401/403", code)
	}

	// 5. SuperAdmin seals epoch 1 -> epoch 2 opens.
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/epochs/seal", nil, superHeaders("ops", "admin"))
	if code != http.StatusOK {
		t.Fatalf("POST /v1/rlvr/epochs/seal = %d %s", code, raw)
	}
	var sealOut rlvr.SealEpochOut
	_ = json.Unmarshal(raw, &sealOut)
	if sealOut.SealedEpoch.EpochID != 1 || sealOut.SealedEpoch.Status != rlvr.EpochStatusSealed || sealOut.NextEpochID != 2 || sealOut.SealedEpoch.LeafCount != 3 {
		t.Fatalf("unexpected seal output: %+v", sealOut)
	}

	// 6. Post-seal credits show pending=0, finalized=awarded.
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/credits", nil, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("post-seal credits = %d %s", code, raw)
	}
	_ = json.Unmarshal(raw, &aliceCredits)
	if aliceCredits.PendingCreditWei != "0" || aliceCredits.FinalizedCreditWei != actors[0].awarded.String() {
		t.Fatalf("unexpected post-seal credits: %+v", aliceCredits)
	}

	// 7. Verify double-hashed Keccak-256 Merkle proof for EVERY actor against PoAISettlementV1.sol formula.
	for _, a := range actors {
		code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/1/proof?recipient="+a.wallet, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("proof for %s = %d %s", a.user, code, raw)
		}
		var pr rlvr.EpochProofOut
		_ = json.Unmarshal(raw, &pr)
		if pr.ChainID != rlvr.HanzoMainnetChainID || pr.EpochID != 1 || pr.Root != sealOut.SealedEpoch.MerkleRoot || pr.AmountWei != a.awarded.String() {
			t.Fatalf("unexpected proof: %+v", pr)
		}

		expectedLeaf := solidityABIKeccakLeaf(t, rlvr.HanzoMainnetChainID, pr.ContractPlaceholder, 1, a.wallet, a.awarded)
		if pr.Leaf != expectedLeaf {
			t.Fatalf("%s leaf = %s, want PoAISettlementV1 double-hashed %s", a.user, pr.Leaf, expectedLeaf)
		}
		ok, err := rlvr.VerifyMerkleProof(pr.Leaf, pr.Proof, pr.Root)
		if err != nil || !ok {
			t.Fatalf("%s Merkle proof failed: ok=%v err=%v", a.user, ok, err)
		}

		// Authenticated contributor can also query proof without explicit ?recipient=.
		authCode, authRaw := h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/1/proof", nil, contribHeaders(a.user, a.org))
		if authCode != http.StatusOK {
			t.Fatalf("authenticated self-proof for %s = %d %s", a.user, authCode, authRaw)
		}
		var selfProof rlvr.EpochProofOut
		if err := json.Unmarshal(authRaw, &selfProof); err != nil || selfProof.Leaf != pr.Leaf || selfProof.Root != pr.Root {
			t.Fatalf("self-proof mismatch for %s: got %+v", a.user, selfProof)
		}

		// Tampered chainId or amount must NOT verify against root.
		wrongChainLeaf := solidityABIKeccakLeaf(t, 1, pr.ContractPlaceholder, 1, a.wallet, a.awarded)
		if ok, _ := rlvr.VerifyMerkleProof(wrongChainLeaf, pr.Proof, pr.Root); ok {
			t.Fatalf("Merkle proof accepted wrong chainId!")
		}
		wrongAmtLeaf := solidityABIKeccakLeaf(t, rlvr.HanzoMainnetChainID, pr.ContractPlaceholder, 1, a.wallet, new(big.Int).Add(a.awarded, big.NewInt(1)))
		if ok, _ := rlvr.VerifyMerkleProof(wrongAmtLeaf, pr.Proof, pr.Root); ok {
			t.Fatalf("Merkle proof accepted tampered amountWei!")
		}
	}
}

func solidityABIKeccakLeaf(t *testing.T, chainID uint64, contractHex string, epochID uint64, recipientHex string, amountWei *big.Int) string {
	t.Helper()
	var buf [160]byte
	binary.BigEndian.PutUint64(buf[24:32], chainID)
	cRaw, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(contractHex), "0x"))
	if err != nil || len(cRaw) != 20 {
		t.Fatalf("bad contract hex %q", contractHex)
	}
	copy(buf[44:64], cRaw)
	binary.BigEndian.PutUint64(buf[88:96], epochID)
	rRaw, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(recipientHex), "0x"))
	if err != nil || len(rRaw) != 20 {
		t.Fatalf("bad recipient hex %q", recipientHex)
	}
	copy(buf[108:128], rRaw)
	amountWei.FillBytes(buf[128:160])

	h1 := sha3.NewLegacyKeccak256()
	_, _ = h1.Write(buf[:])
	inner := h1.Sum(nil)

	h2 := sha3.NewLegacyKeccak256()
	_, _ = h2.Write(inner)
	return "0x" + hex.EncodeToString(h2.Sum(nil))
}

func TestP0SecurityControls(t *testing.T) {
	// Single-task domain makes Sybil re-mining and 204 exhaustion deterministic.
	oneTask := []rlvr.TaskSpec{
		{
			TaskID:             "rlvr-math-only",
			Domain:             rlvr.DomainMath,
			Prompt:             "Compute 6 * 7.",
			Mode:               rlvr.VerifyNumeric,
			ExpectedAnswer:     "42",
			NumericTolerance:   1e-9,
			RequiredWitnessKey: "steps_checked",
			MinTraceLen:        8,
			BaseRewardMicroAI:  rlvr.DefaultBaseRewardMicroAI,
		},
	}
	h := newTestHarness(t, rlvr.Options{
		Tasks:                      oneTask,
		MaxConcurrentLeasesPerNode: 2,
		MaxNodesPerContributor:     2,
		MaxLeasesPerWindow:         20,
		// Default StakeOracle = ZeroStakeOracle{} (P0-1).
	})

	// P0-1: Self-reported stake_amount=100000 MUST NOT inflate reward under ZeroStakeOracle.
	aliceSK1, aliceNode1 := newNodeKey(t)
	aliceWallet := "0x1111111111111111111111111111111111111111"
	code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID:        aliceNode1,
		Domain:        rlvr.DomainMath,
		WalletAddress: aliceWallet,
	}, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("alice lease = %d %s", code, raw)
	}
	var aliceLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &aliceLease)
	sub := signedSubmission(t, aliceSK1, aliceLease, aliceNode1, "Six times seven equals forty-two.", "42", "sha256:"+sha256Hex("w1"), aliceWallet, 100_000.0)
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", sub, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("alice submit = %d %s", code, raw)
	}
	var aliceOut rlvr.SubmitRolloutOut
	_ = json.Unmarshal(raw, &aliceOut)
	baseWei := rlvr.BaseRewardWei(rlvr.DefaultBaseRewardMicroAI)
	if aliceOut.StakeEffective != 0 || aliceOut.StakeMultiplier != 1.0 || aliceOut.CreditAwardedWei != baseWei.String() {
		t.Fatalf("P0-1 FAILED: self-reported stake inflated reward: %+v", aliceOut)
	}

	// P0-2: Rotating node_id under the SAME contributor CANNOT re-mine the same task -> 204 No Content!
	_, aliceNode2 := newNodeKey(t)
	code, _ = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: aliceNode2,
		Domain: rlvr.DomainMath,
	}, contribHeaders("alice", "hanzo"))
	if code != http.StatusNoContent {
		t.Fatalf("P0-2 FAILED: Sybil node_id rotation got %d, want 204 No Content", code)
	}

	// P0-3: Mallory using Alice's wallet_address CANNOT lock Alice out, AND cannot squat Alice's node_id!
	// Even if Mallory leases with Alice's wallet, both accrue cleanly and aggregate into one unique Merkle leaf on seal.
	mallorySK, malloryNode := newNodeKey(t)
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID:        malloryNode,
		Domain:        rlvr.DomainMath,
		WalletAddress: aliceWallet, // Attempting to collide with Alice's wallet!
	}, contribHeaders("mallory", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("mallory lease = %d %s", code, raw)
	}
	var malLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &malLease)
	malSub := signedSubmission(t, mallorySK, malLease, malloryNode, "Six times seven equals forty-two.", "42", "sha256:"+sha256Hex("w2"), aliceWallet, 0)
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", malSub, contribHeaders("mallory", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("P0-3 FAILED: cross-contributor shared wallet caused error: %d %s", code, raw)
	}
	// Seal epoch and verify Alice's wallet receives a SINGLE aggregated Merkle leaf equal to 2 * baseWei.
	sealOut, err := h.svc.SealActiveEpoch(context.Background())
	if err != nil {
		t.Fatalf("SealActiveEpoch: %v", err)
	}
	if sealOut.SealedEpoch.LeafCount != 1 {
		t.Fatalf("P0-3 FAILED: expected 1 aggregated leaf for shared wallet, got %d", sealOut.SealedEpoch.LeafCount)
	}
	wantSum := new(big.Int).Mul(baseWei, big.NewInt(2))
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/1/proof?recipient="+aliceWallet, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("proof = %d %s", code, raw)
	}
	var pr rlvr.EpochProofOut
	_ = json.Unmarshal(raw, &pr)
	if pr.AmountWei != wantSum.String() {
		t.Fatalf("aggregated leaf amount = %s, want %s", pr.AmountWei, wantSum.String())
	}
	if ok, err := rlvr.VerifyMerkleProof(pr.Leaf, pr.Proof, pr.Root); err != nil || !ok {
		t.Fatalf("aggregated Merkle proof failed: ok=%v err=%v", ok, err)
	}

	// P0-2 (distinct node cap): Contributor with MaxNodesPerContributor=2 cannot register a 3rd node.
	hNodes := newTestHarness(t, rlvr.Options{
		MaxConcurrentLeasesPerNode: 5,
		MaxNodesPerContributor:     2,
		MaxLeasesPerWindow:         20,
	})
	for i := 0; i < 2; i++ {
		_, nid := newNodeKey(t)
		if c, b := hNodes.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: nid}, contribHeaders("sybil", "hanzo")); c != http.StatusOK {
			t.Fatalf("node %d lease = %d %s", i, c, b)
		}
	}
	_, nid3 := newNodeKey(t)
	if c, b := hNodes.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: nid3}, contribHeaders("sybil", "hanzo")); c != http.StatusTooManyRequests {
		t.Fatalf("P0-2 FAILED: 3rd distinct node_id got %d %s, want 429", c, b)
	}

	// P0-4: Scientific-notation exponent bomb in numeric & JSON verifiers rejects instantly (< 50ms, zero OOM).
	mathTask := rlvr.TaskSpec{TaskID: "bomb-math", Domain: rlvr.DomainMath, Mode: rlvr.VerifyNumeric, ExpectedAnswer: "42", MinTraceLen: 8}
	jsonTask := rlvr.TaskSpec{TaskID: "bomb-json", Domain: rlvr.DomainTool, Mode: rlvr.VerifyCanonicalJSON, ExpectedAnswer: `[1,2]`, MinTraceLen: 8}
	t0 := time.Now()
	for _, bomb := range []string{
		"1e100000000",
		"-1E999999999",
		"1e-99999999",
		"0x1p100000000",
		"0x1p1000000000",
		"0b1p100000000",
		"0o1p100000000",
		strings.Repeat("9", 100),
	} {
		if res := rlvr.VerifyRollout(mathTask, "valid trace here", bomb, "sha256:"+sha256Hex("b")); res.Passed {
			t.Fatalf("P0-4 FAILED: numeric bomb %q passed", bomb)
		}
		if res := rlvr.VerifyRollout(jsonTask, "valid trace here", `[`+bomb+`]`, "sha256:"+sha256Hex("b")); res.Passed {
			t.Fatalf("P0-4 FAILED: JSON numeric bomb %q passed", bomb)
		}
	}
	if elapsed := time.Since(t0); elapsed > 50*time.Millisecond {
		t.Fatalf("P0-4 FAILED: exponent bomb check took %v (> 50ms)", elapsed)
	}

	// P0-5: Zero address 0x0000...0000 rejected everywhere.
	zeroAddr := "0x0000000000000000000000000000000000000000"
	if _, _, err := rlvr.ParseEVMAddress(zeroAddr); err == nil {
		t.Fatal("P0-5 FAILED: ParseEVMAddress accepted zero address")
	}
	if _, err := rlvr.EncodePoAIMerkleLeaf(36963, testDeployedSettlementContract, 1, zeroAddr, big.NewInt(1)); err == nil {
		t.Fatal("P0-5 FAILED: EncodePoAIMerkleLeaf accepted zero recipient")
	}
	if _, err := rlvr.EncodePoAIMerkleLeaf(36963, zeroAddr, 1, aliceWallet, big.NewInt(1)); err == nil {
		t.Fatal("P0-5 FAILED: EncodePoAIMerkleLeaf accepted zero contract")
	}
	if _, err := rlvr.BuildMerkleTree(36963, testDeployedSettlementContract, 1, []rlvr.MerkleLeafInput{
		{RecipientAddress: aliceWallet, AmountWei: big.NewInt(10)},
		{RecipientAddress: aliceWallet, AmountWei: big.NewInt(20)},
	}); err == nil {
		t.Fatal("P0-5 FAILED: BuildMerkleTree accepted duplicate recipient")
	}
	if _, err := rlvr.BuildMerkleTree(36963, testDeployedSettlementContract, 1, []rlvr.MerkleLeafInput{
		{RecipientAddress: aliceWallet, AmountWei: big.NewInt(0)},
	}); err == nil {
		t.Fatal("P0-5 FAILED: BuildMerkleTree accepted zero amountWei")
	}
	_, zNode := newNodeKey(t)
	if c, b := hNodes.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID:        zNode,
		WalletAddress: zeroAddr,
	}, contribHeaders("zero-user", "hanzo")); c != http.StatusBadRequest {
		t.Fatalf("P0-5 FAILED: zero wallet on lease = %d %s, want 400", c, b)
	}
}

func TestP1WireParityAndHardening(t *testing.T) {
	// Verify exact byte-for-byte hanzo-rlvr-submit-v2 canonical signing payload.
	trace := "step 1: 6 * 7 = 42"
	ans := "42"
	wit := "sha256:" + sha256Hex("witness-data")
	modelSHA := strings.Repeat("a", 64)
	wallet := "0xAbCdEf0123456789012345678901234567890123"
	wantPayload := "hanzo-rlvr-submit-v2\nlease-1\ntask-1\nnode-0123456789abcdef\n" +
		modelSHA + "\n" +
		sha256Hex(ans) + "\n" +
		sha256Hex(trace) + "\n" +
		sha256Hex(wit) + "\n" +
		strings.ToLower(wallet)
	gotPayload := string(rlvr.CanonicalRolloutPayload(rlvr.RolloutSigningPayload{
		LeaseID:         "lease-1",
		TaskID:          "task-1",
		NodeID:          "node-0123456789abcdef",
		ModelSHA:        modelSHA,
		ReasoningTrace:  trace,
		FinalAnswer:     ans,
		VerifierWitness: wit,
		WalletAddress:   wallet,
	}))
	if gotPayload != wantPayload {
		t.Fatalf("hanzo-rlvr-submit-v2 payload mismatch:\ngot:  %q\nwant: %q", gotPayload, wantPayload)
	}

	// P1-3: Placeholder contract MUST fail closed on SealActiveEpoch; empty epoch MUST return 409 ErrEmptyEpoch.
	hPlaceholder := newTestHarness(t, rlvr.Options{
		SettlementContract:       rlvr.DefaultSettlementContract,
		AllowPlaceholderContract: false,
	})
	if code, raw := hPlaceholder.doJSON(t, http.MethodPost, "/v1/rlvr/epochs/seal", nil, superHeaders("ops", "admin")); code != http.StatusPreconditionFailed {
		t.Fatalf("P1-3 FAILED: placeholder contract seal = %d %s, want 412", code, raw)
	}

	hEmpty := newTestHarness(t, rlvr.Options{
		SettlementContract: testDeployedSettlementContract,
	})
	if code, raw := hEmpty.doJSON(t, http.MethodPost, "/v1/rlvr/epochs/seal", nil, superHeaders("ops", "admin")); code != http.StatusConflict {
		t.Fatalf("P1-3 FAILED: empty epoch seal = %d %s, want 409", code, raw)
	}

	// P2: epoch_id == 0 is accepted as a valid numeric epoch ID (returns 404 when absent, NOT 400).
	if code, raw := hEmpty.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/0/proof?recipient=0x1111111111111111111111111111111111111111", nil, nil); code != http.StatusNotFound {
		t.Fatalf("P2 FAILED: epoch 0 proof = %d %s, want 404", code, raw)
	}

	// P1-2: > 256 KiB request body rejected with 413 Request Entity Too Large before decode.
	hugeBody := bytes.Repeat([]byte("a"), rlvr.MaxTaskBodyBytes+1024)
	if code, _ := hEmpty.doRaw(t, http.MethodPost, "/v1/rlvr/tasks/submit", bytes.NewReader(hugeBody), contribHeaders("alice", "hanzo")); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("P1-2 FAILED: oversized body = %d, want 413", code)
	}

	// P1-2: Pre-decode base64 / lease_id / model_sha bounds.
	oversizedPub := rlvr.SubmitRolloutIn{
		LeaseID:         "rlvr_lease_1234",
		NodeID:          "node-0123456789abcdef",
		SignatureAlg:    rlvr.SignatureAlgMLDSA65,
		PublicKeyB64:    strings.Repeat("A", rlvr.MaxPublicKeyB64Len+1),
		SignatureB64:    "AAAA",
		ModelSHA:        strings.Repeat("a", 64),
		ReasoningTrace:  "trace ok",
		FinalAnswer:     "42",
		VerifierWitness: "sha256:" + sha256Hex("w"),
	}
	if code, raw := hEmpty.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", oversizedPub, contribHeaders("alice", "hanzo")); code != http.StatusBadRequest {
		t.Fatalf("P1-2 FAILED: oversized pubkey_b64 = %d %s, want 400", code, raw)
	}

	// P1-1: Cryptographic node_id mismatch (valid ML-DSA-65 sig, wrong node_id != "node-" + sha256(pk)[:8]).
	sk, _ := newNodeKey(t)
	wrongNodeID := "node-deadbeef00000000"
	code, raw := hEmpty.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: wrongNodeID,
		Domain: rlvr.DomainMath,
	}, contribHeaders("bob", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("lease = %d %s", code, raw)
	}
	var badNodeLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &badNodeLease)
	tr, an, wi := answerForTask(badNodeLease.TaskID)
	badBindSub := signedSubmission(t, sk, badNodeLease, wrongNodeID, tr, an, wi, "", 0)
	if code, raw := hEmpty.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", badBindSub, contribHeaders("bob", "hanzo")); code != http.StatusUnauthorized {
		t.Fatalf("P1-1 FAILED: mismatched node_id<->pubkey = %d %s, want 401", code, raw)
	}

	// P1-5: Ground-truth grinding cap (MaxRejectedAttemptsPerTask = 2).
	singleTask := []rlvr.TaskSpec{
		{
			TaskID:            "rlvr-grind-1",
			Domain:            rlvr.DomainMath,
			Prompt:            "Compute 2+2.",
			Mode:              rlvr.VerifyNumeric,
			ExpectedAnswer:    "4",
			MinTraceLen:       8,
			BaseRewardMicroAI: rlvr.DefaultBaseRewardMicroAI,
		},
	}
	hGrind := newTestHarness(t, rlvr.Options{
		Tasks:                      singleTask,
		MaxRejectedAttemptsPerTask: 2,
	})
	gsk, gnode := newNodeKey(t)
	for attempt := 0; attempt < 2; attempt++ {
		c, b := hGrind.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: gnode, Domain: rlvr.DomainMath}, contribHeaders("grinder", "hanzo"))
		if c != http.StatusOK {
			t.Fatalf("grind attempt %d lease = %d %s", attempt, c, b)
		}
		var l rlvr.LeaseTaskOut
		_ = json.Unmarshal(b, &l)
		wrong := signedSubmission(t, gsk, l, gnode, "guessing wrong answer", "999", "sha256:"+sha256Hex("g"), "", 0)
		if c2, b2 := hGrind.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", wrong, contribHeaders("grinder", "hanzo")); c2 != http.StatusUnprocessableEntity {
			t.Fatalf("grind attempt %d submit = %d %s, want 422", attempt, c2, b2)
		}
	}
	// 3rd attempt must receive 204 No Content (task exhausted for grinder in this epoch).
	if c, b := hGrind.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: gnode, Domain: rlvr.DomainMath}, contribHeaders("grinder", "hanzo")); c != http.StatusNoContent {
		t.Fatalf("P1-5 FAILED: 3rd attempt after 2 rejections = %d %s, want 204", c, b)
	}

	// P2: Multi-org isolation (same user "alice" in org "hanzo" vs org "zoo" do not collide).
	ask1, anode1 := newNodeKey(t)
	ask2, anode2 := newNodeKey(t)
	for _, tc := range []struct {
		org string
		sk  *mldsa.PrivateKey
		nid string
	}{
		{"hanzo", ask1, anode1},
		{"zoo", ask2, anode2},
	} {
		c, b := hGrind.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: tc.nid, Domain: rlvr.DomainMath}, contribHeaders("alice", tc.org))
		if c != http.StatusOK {
			t.Fatalf("multi-org lease (%s) = %d %s", tc.org, c, b)
		}
		var l rlvr.LeaseTaskOut
		_ = json.Unmarshal(b, &l)
		okSub := signedSubmission(t, tc.sk, l, tc.nid, "two plus two equals four", "4", "sha256:"+sha256Hex("ok"), "", 0)
		if c2, b2 := hGrind.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", okSub, contribHeaders("alice", tc.org)); c2 != http.StatusOK {
			t.Fatalf("multi-org submit (%s) = %d %s", tc.org, c2, b2)
		}
	}
}

func TestAdversarialRejectionCases(t *testing.T) {
	h := newTestHarness(t, rlvr.Options{
		LeaseTTL:                   2 * time.Minute,
		MaxConcurrentLeasesPerNode: 2,
		MaxLeasesPerWindow:         10,
	})
	sk, nodeID := newNodeKey(t)
	otherSK, otherNodeID := newNodeKey(t)

	// Unauthenticated lease / submit / credits must fail closed.
	if code, _ := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: nodeID}, nil); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("unauthenticated lease = %d, want 401/403", code)
	}
	if code, _ := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", map[string]any{"bad": true}, nil); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("unauthenticated submit = %d, want 401/403", code)
	}
	if code, _ := h.doJSON(t, http.MethodGet, "/v1/rlvr/credits", nil, nil); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("unauthenticated credits = %d, want 401/403", code)
	}

	// Lease a valid math task for alice.
	code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: nodeID,
		Domain: rlvr.DomainMath,
	}, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("lease = %d %s", code, raw)
	}
	var lease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &lease)
	trace, ans, wit := answerForTask(lease.TaskID)

	// (a) Wrong node_id -> 403 Forbidden (must not consume lease).
	wrongNodeSub := signedSubmission(t, otherSK, lease, otherNodeID, trace, ans, wit, "", 0)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", wrongNodeSub, contribHeaders("alice", "hanzo")); code != http.StatusForbidden {
		t.Fatalf("wrong node_id = %d %s, want 403", code, raw)
	}

	// (b) Stolen lease by another contributor -> 403 Forbidden (must not consume lease).
	validSub := signedSubmission(t, sk, lease, nodeID, trace, ans, wit, "", 0)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", validSub, contribHeaders("mallory", "hanzo")); code != http.StatusForbidden {
		t.Fatalf("stolen lease = %d %s, want 403", code, raw)
	}

	// (c) Wrong model_sha -> 422 Unprocessable Entity (must not consume lease).
	badModelSub := validSub
	badModelSub.ModelSHA = strings.Repeat("f", 64)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", badModelSub, contribHeaders("alice", "hanzo")); code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong model_sha = %d %s, want 422", code, raw)
	}

	// (d) Wrong signature_alg -> 400 Bad Request.
	badAlgSub := validSub
	badAlgSub.SignatureAlg = "Ed25519"
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", badAlgSub, contribHeaders("alice", "hanzo")); code != http.StatusBadRequest {
		t.Fatalf("wrong signature_alg = %d %s, want 400", code, raw)
	}

	// (e) Corrupted ML-DSA-65 signature -> 401 Unauthorized (must not consume lease).
	sigBytes, _ := base64.StdEncoding.DecodeString(validSub.SignatureB64)
	sigBytes[0] ^= 0xff
	corruptedSub := validSub
	corruptedSub.SignatureB64 = base64.StdEncoding.EncodeToString(sigBytes)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", corruptedSub, contribHeaders("alice", "hanzo")); code != http.StatusUnauthorized {
		t.Fatalf("corrupted ML-DSA-65 sig = %d %s, want 401", code, raw)
	}

	// (f) Mismatched ML-DSA-65 public key -> 401 Unauthorized.
	wrongPubSub := validSub
	wrongPubSub.PublicKeyB64 = base64.StdEncoding.EncodeToString(otherSK.PublicKey().Bytes())
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", wrongPubSub, contribHeaders("alice", "hanzo")); code != http.StatusUnauthorized {
		t.Fatalf("mismatched pubkey = %d %s, want 401", code, raw)
	}

	// (g) Negative stake -> 400 Bad Request.
	negStakeSub := validSub
	negStakeSub.StakeAmount = -5
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", negStakeSub, contribHeaders("alice", "hanzo")); code != http.StatusBadRequest {
		t.Fatalf("negative stake = %d %s, want 400", code, raw)
	}

	// (h) Original valid submission STILL succeeds after all invalid probes, and replay fails with 409!
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", validSub, contribHeaders("alice", "hanzo")); code != http.StatusOK {
		t.Fatalf("valid submit after probes = %d %s, want 200", code, raw)
	}
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", validSub, contribHeaders("alice", "hanzo")); code != http.StatusConflict {
		t.Fatalf("replay submit = %d %s, want 409", code, raw)
	}

	// (i) Wrong answer rejected with 422, awards 0 credit, and consumes lease.
	dsk, dnode := newNodeKey(t)
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: dnode,
		Domain: rlvr.DomainMath,
	}, contribHeaders("dave", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("dave lease = %d %s", code, raw)
	}
	var daveLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &daveLease)
	wrongAnsSub := signedSubmission(t, dsk, daveLease, dnode, "I guessed a wrong number here.", "999999", `{"steps_checked":true}`, "", 0)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", wrongAnsSub, contribHeaders("dave", "hanzo")); code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong answer = %d %s, want 422", code, raw)
	}
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/credits", nil, contribHeaders("dave", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("dave credits = %d %s", code, raw)
	}
	var daveCredits rlvr.CreditsOut
	_ = json.Unmarshal(raw, &daveCredits)
	if daveCredits.TotalCreditWei != "0" || daveCredits.VerifiedRolloutCount != 0 {
		t.Fatalf("wrong answer awarded non-zero credit: %+v", daveCredits)
	}
	t2, a2, w2 := answerForTask(daveLease.TaskID)
	retrySub := signedSubmission(t, dsk, daveLease, dnode, t2, a2, w2, "", 0)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", retrySub, contribHeaders("dave", "hanzo")); code != http.StatusConflict {
		t.Fatalf("retry on rejected lease = %d %s, want 409", code, raw)
	}

	// (j) Expired lease rejected with 410 Gone and 0 credit.
	esk, enode := newNodeKey(t)
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: enode,
		Domain: rlvr.DomainCode,
	}, contribHeaders("eve", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("eve lease = %d %s", code, raw)
	}
	var eveLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &eveLease)
	h.advance(3 * time.Minute)
	te, ae, we := answerForTask(eveLease.TaskID)
	expSub := signedSubmission(t, esk, eveLease, enode, te, ae, we, "", 0)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", expSub, contribHeaders("eve", "hanzo")); code != http.StatusGone {
		t.Fatalf("expired lease = %d %s, want 410", code, raw)
	}

	// (k) Per-contributor concurrency cap enforced across distinct node_ids (cap = 2).
	_, fn1 := newNodeKey(t)
	_, fn2 := newNodeKey(t)
	_, fn3 := newNodeKey(t)
	for i, fn := range []string{fn1, fn2} {
		if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: fn}, contribHeaders("frank", "hanzo")); code != http.StatusOK {
			t.Fatalf("cap lease %d = %d %s", i, code, raw)
		}
	}
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: fn3}, contribHeaders("frank", "hanzo")); code != http.StatusTooManyRequests {
		t.Fatalf("exceeding per-contributor concurrency cap with 3rd node_id = %d %s, want 429", code, raw)
	}
}

func TestStakeWhaleCapAndConcavity(t *testing.T) {
	w0 := rlvr.StakeMultiplier(0)
	if math.Abs(w0-1.0) > 1e-12 {
		t.Fatalf("StakeMultiplier(0) = %v, want 1.0", w0)
	}
	w100 := rlvr.StakeMultiplier(100)
	w200 := rlvr.StakeMultiplier(200)
	want100 := 1.0 + 0.25*math.Log(101.0)
	if math.Abs(w100-want100) > 1e-12 {
		t.Fatalf("StakeMultiplier(100) = %v, want %v", w100, want100)
	}
	if (w200 - w100) >= (w100 - w0) {
		t.Fatalf("multiplier not concave: d1=%v d2=%v", w100-w0, w200-w100)
	}
	if rlvr.StakeMultiplierMicro(0) != 1_000_000 {
		t.Fatalf("StakeMultiplierMicro(0) = %d, want 1000000", rlvr.StakeMultiplierMicro(0))
	}

	base := rlvr.BaseRewardWei(rlvr.DefaultBaseRewardMicroAI)
	rCap, mCap := rlvr.ComputeRewardWei(base, rlvr.MaxStake)
	for _, whale := range []float64{rlvr.MaxStake * 2, rlvr.MaxStake * 100, 1e12} {
		rWhale, mWhale := rlvr.ComputeRewardWei(base, whale)
		if mWhale != mCap {
			t.Fatalf("whale stake %v multiplier = %v, want capped %v", whale, mWhale, mCap)
		}
		if rWhale.Cmp(rCap) != 0 {
			t.Fatalf("whale stake %v reward = %s, want capped %s", whale, rWhale, rCap)
		}
	}
}

func TestRateLimitAndDeterministicSpotCheck(t *testing.T) {
	alwaysSpot := uint16(10000)
	h := newTestHarness(t, rlvr.Options{
		MaxConcurrentLeasesPerNode: 10,
		MaxLeasesPerWindow:         2,
		RateWindow:                 time.Minute,
		SpotCheckRateBPS:           &alwaysSpot,
	})
	sk, nodeID := newNodeKey(t)

	// First two leases succeed; 3rd within window hits 429 rate limit even with a rotated node_id.
	var lease1 rlvr.LeaseTaskOut
	for i := 0; i < 2; i++ {
		code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: nodeID}, contribHeaders("grace", "hanzo"))
		if code != http.StatusOK {
			t.Fatalf("lease %d = %d %s", i, code, raw)
		}
		if i == 0 {
			_ = json.Unmarshal(raw, &lease1)
		}
	}
	_, rotatedNode := newNodeKey(t)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: rotatedNode}, contribHeaders("grace", "hanzo")); code != http.StatusTooManyRequests {
		t.Fatalf("rate limit 3rd lease (rotated node) = %d %s, want 429", code, raw)
	}

	// With SpotCheckRateBPS=10000, verified submission MUST be flagged spot_check_required=true.
	tr, an, wi := answerForTask(lease1.TaskID)
	sub := signedSubmission(t, sk, lease1, nodeID, tr, an, wi, "", 0)
	code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", sub, contribHeaders("grace", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("submit = %d %s", code, raw)
	}
	var out rlvr.SubmitRolloutOut
	_ = json.Unmarshal(raw, &out)
	if !out.SpotCheckRequired {
		t.Fatalf("expected spot_check_required=true with 10000 bps, got false")
	}

	salt := []byte("0123456789abcdef0123456789abcdef")
	reqA, seedA := rlvr.ShouldSpotCheck(salt, "l1", "t1", "n1", "d1", 1000)
	reqB, seedB := rlvr.ShouldSpotCheck(salt, "l1", "t1", "n1", "d1", 1000)
	if reqA != reqB || seedA != seedB {
		t.Fatalf("ShouldSpotCheck non-deterministic: (%v,%s) vs (%v,%s)", reqA, seedA, reqB, seedB)
	}
}

func TestConcurrentLeaseAndDoubleSubmitRace(t *testing.T) {
	h := newTestHarness(t, rlvr.Options{
		MaxConcurrentLeasesPerNode: 10,
		MaxLeasesPerWindow:         100,
	})
	sk, raceNode := newNodeKey(t)

	// Part 1: 8 goroutines simultaneously race to submit the EXACT SAME lease_id.
	// Exactly 1 MUST succeed (200) and 7 MUST fail with 409 Conflict.
	code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: raceNode,
		Domain: rlvr.DomainMath,
	}, contribHeaders("racer", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("lease = %d %s", code, raw)
	}
	var sharedLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &sharedLease)
	tr, an, wi := answerForTask(sharedLease.TaskID)
	sub := signedSubmission(t, sk, sharedLease, raceNode, tr, an, wi, "", 0)

	var okCount, conflictCount, otherCount atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", sub, contribHeaders("racer", "hanzo"))
			switch c {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusConflict:
				conflictCount.Add(1)
			default:
				otherCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 1 || conflictCount.Load() != 7 || otherCount.Load() != 0 {
		t.Fatalf("concurrent replay race: ok=%d conflict=%d other=%d, want 1/7/0", okCount.Load(), conflictCount.Load(), otherCount.Load())
	}

	// Part 2: 12 independent contributors concurrently lease + sign + submit rollouts.
	const workers = 12
	var workerOK atomic.Int64
	var wg2 sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg2.Add(1)
		go func(idx int) {
			defer wg2.Done()
			user := fmt.Sprintf("worker-%d", idx)
			wsk, err := mldsa.GenerateKey(mldsa.MLDSA65())
			if err != nil {
				t.Errorf("worker %d keygen: %v", idx, err)
				return
			}
			node := rlvr.DeriveNodeID(wsk.PublicKey().Bytes())
			c, b := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
				NodeID: node,
			}, contribHeaders(user, "hanzo"))
			if c != http.StatusOK {
				t.Errorf("worker %d lease = %d %s", idx, c, b)
				return
			}
			var l rlvr.LeaseTaskOut
			_ = json.Unmarshal(b, &l)
			ltr, lan, lwi := answerForTask(l.TaskID)
			lsub := signedSubmission(t, wsk, l, node, ltr, lan, lwi, "", 0)
			c2, b2 := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", lsub, contribHeaders(user, "hanzo"))
			if c2 != http.StatusOK {
				t.Errorf("worker %d submit = %d %s", idx, c2, b2)
				return
			}
			workerOK.Add(1)
		}(i)
	}
	wg2.Wait()
	if workerOK.Load() != workers {
		t.Fatalf("concurrent workers succeeded = %d, want %d", workerOK.Load(), workers)
	}

	// Seal epoch and verify every leaf in the sealed Merkle tree.
	sealOut, err := h.svc.SealActiveEpoch(context.Background())
	if err != nil {
		t.Fatalf("SealActiveEpoch: %v", err)
	}
	if sealOut.SealedEpoch.LeafCount != workers+1 {
		t.Fatalf("sealed leaf count = %d, want %d", sealOut.SealedEpoch.LeafCount, workers+1)
	}
}

func TestZeroIsolationFromComputeFleet(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob apps/rlvr/*.go: %v", err)
	}
	forbidden := []string{
		"hanzo.ai/cloud/apps/compute",
		"hanzo.ai/cloud/fleet",
		"hanzo.ai/cloud/apps/train",
		"k8s.io/",
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, imp := range parsed.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			for _, bad := range forbidden {
				if strings.HasPrefix(p, bad) {
					t.Errorf("%s imports forbidden package %q — apps/rlvr must remain isolated from private compute/fleet/k8s", f, p)
				}
			}
		}
	}
}
