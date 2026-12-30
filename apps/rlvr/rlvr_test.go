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
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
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

func answerForTask(taskID string) (trace, answer, witness string) {
	switch taskID {
	case "rlvr-math-001":
		return "Sum of first n odd numbers equals n^2 = 25^2 = 625.", `\boxed{625}`, `{"steps_checked":true,"formula":"n^2"}`
	case "rlvr-math-002":
		return "7x = 110 - 19 = 91, therefore x = 91 / 7 = 13.", "13", `{"steps_checked":true}`
	case "rlvr-math-003":
		return "Antiderivative of 3x^2 is x^3; evaluated from 0 to 4 gives 64.", "64.0", `{"steps_checked":true}`
	case "rlvr-code-001":
		return "Sorted unique elements of [5,2,9,1,5,6] are [1,2,5,6,9].", `[ 1, 2, 5, 6, 9 ]`, `{"tests_passed":5}`
	case "rlvr-code-002":
		return "Fibonacci sequence F(0..10): 0,1,1,2,3,5,8,13,21,34,55.", "55", `{"tests_passed":10}`
	case "rlvr-tool-001":
		return "Constructing canonical chain_status call with Hanzo mainnet ID 36963.", `{"args":{"finalized":true,"chain_id":36963},"tool":"chain_status"}`, `{"schema_valid":true}`
	case "rlvr-tool-002":
		return "Constructing canonical verify_epoch call for epoch 1 with keccak256.", `{"args":{"alg":"keccak256","epoch_id":1},"tool":"verify_epoch"}`, `{"schema_valid":true}`
	case "rlvr-reasoning-001":
		return "By universal instantiation, Zen 8 rollouts are quarantined before gating and never auto-merged.", "NO.", `{"logic_digest":"syllogism-valid"}`
	case "rlvr-reasoning-002":
		return "A tree on n vertices always has n - 1 edges; 6 - 1 = 5.", "5", `{"logic_digest":"tree-edges"}`
	default:
		return "Default verified trace for custom task.", "42", `{"steps_checked":true}`
	}
}

func signedSubmission(t *testing.T, sk *mldsa.PrivateKey, lease rlvr.LeaseTaskOut, nodeID, trace, answer, witness string, stake float64) rlvr.SubmitRolloutIn {
	t.Helper()
	stakeMicro, err := rlvr.StakeToMicro(stake)
	if err != nil {
		t.Fatalf("StakeToMicro: %v", err)
	}
	sigB64, pubB64, err := rlvr.SignRolloutReceipt(sk, rlvr.RolloutSigningPayload{
		LeaseID:         lease.LeaseID,
		TaskID:          lease.TaskID,
		NodeID:          nodeID,
		ModelSHA:        lease.PinnedModelSHA,
		ReasoningTrace:  trace,
		FinalAnswer:     answer,
		VerifierWitness: witness,
		StakeMicro:      stakeMicro,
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
	}
}

func TestFullRLVRLifecycleAndMerkleRoundTrip(t *testing.T) {
	h := newTestHarness(t, rlvr.Options{})

	// 1. Public GET /v1/rlvr/status (no auth headers required).
	code, raw := h.doJSON(t, http.MethodGet, "/v1/rlvr/status", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/rlvr/status = %d %s", code, raw)
	}
	var st rlvr.StatusOut
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.OK || st.ActiveEpochID != 1 || st.VerifierPolicy.SignatureAlg != rlvr.SignatureAlgMLDSA65 {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.VerifierPolicy.PromotionState != rlvr.PromotionStateQuarantined || st.VerifierPolicy.AutoMergeEnabled || !st.VerifierPolicy.PullOnly {
		t.Fatalf("quarantine/pull-only invariants violated in policy: %+v", st.VerifierPolicy)
	}
	if len(st.PinnedCheckpoints) < 2 || st.PinnedCheckpoints[0].ModelID != "zenlm/zen8" || st.PinnedCheckpoints[1].ModelID != "zenlm/zen8-mlx-4bit" {
		t.Fatalf("unexpected pinned checkpoints: %+v", st.PinnedCheckpoints)
	}

	// 2. Three distinct contributors across all four domains so Merkle tree exercises odd-leaf promotion.
	type actor struct {
		user, org, node, wallet, domain string
		stake                           float64
		sk                              *mldsa.PrivateKey
		awarded                         *big.Int
	}
	actors := []*actor{
		{user: "alice", org: "hanzo", node: "node-alice-m4", wallet: "0x1111111111111111111111111111111111111111", domain: rlvr.DomainMath, stake: 100.0},
		{user: "bob", org: "hanzo", node: "node-bob-rtx", wallet: "0x2222222222222222222222222222222222222222", domain: rlvr.DomainTool, stake: 2500.0},
		{user: "carol", org: "zoo", node: "node-carol-dgx", wallet: "0x3333333333333333333333333333333333333333", domain: rlvr.DomainReasoning, stake: 0.0},
	}
	for _, a := range actors {
		sk, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey: %v", err)
		}
		a.sk = sk

		// Lease task.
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
		if lease.Domain != a.domain || lease.PinnedModelID != "zenlm/zen8-mlx-4bit" || lease.EpochID != 1 {
			t.Fatalf("unexpected lease: %+v", lease)
		}

		// Sign and submit rollout.
		trace, ans, wit := answerForTask(lease.TaskID)
		sub := signedSubmission(t, a.sk, lease, a.node, trace, ans, wit, a.stake)

		// Also cross-verify our FIPS 204 ML-DSA-65 signature with cloudflare/circl/sign/mldsa/mldsa65!
		pubBytes, _ := base64.StdEncoding.DecodeString(sub.PublicKeyB64)
		sigBytes, _ := base64.StdEncoding.DecodeString(sub.SignatureB64)
		var circlPK mldsa65.PublicKey
		if err := circlPK.UnmarshalBinary(pubBytes); err != nil {
			t.Fatalf("circl UnmarshalBinary: %v", err)
		}
		stakeMicro, _ := rlvr.StakeToMicro(a.stake)
		canonPayload := rlvr.CanonicalRolloutPayload(rlvr.RolloutSigningPayload{
			LeaseID:         lease.LeaseID,
			TaskID:          lease.TaskID,
			NodeID:          a.node,
			ModelSHA:        lease.PinnedModelSHA,
			ReasoningTrace:  trace,
			FinalAnswer:     ans,
			VerifierWitness: wit,
			StakeMicro:      stakeMicro,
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
		if subOut.SpotCheckSeed == "" || subOut.ReceiptDigest == "" || subOut.WitnessSHA256 == "" {
			t.Fatalf("expected non-empty digests/seeds: %+v", subOut)
		}
		amt, ok := new(big.Int).SetString(subOut.CreditAwardedWei, 10)
		if !ok || amt.Sign() <= 0 {
			t.Fatalf("invalid credit_awarded_wei %q", subOut.CreditAwardedWei)
		}
		a.awarded = amt
	}

	// Verify quarantine table invariant: every single verified rollout is quarantined_for_gate.
	qCounts, err := h.svc.Store().QuarantineStateCount(context.Background())
	if err != nil {
		t.Fatalf("QuarantineStateCount: %v", err)
	}
	if len(qCounts) != 1 || qCounts[rlvr.PromotionStateQuarantined] != 3 {
		t.Fatalf("quarantine states = %v, want only quarantined_for_gate=3", qCounts)
	}

	// 3. Check GET /v1/rlvr/credits before seal (pending > 0, finalized == 0, ML-DSA-65 ledger sig valid).
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/credits", nil, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("GET /v1/rlvr/credits = %d %s", code, raw)
	}
	var aliceCredits rlvr.CreditsOut
	if err := json.Unmarshal(raw, &aliceCredits); err != nil {
		t.Fatalf("decode credits: %v", err)
	}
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

	// 4. Proof before sealing must fail with 409 Conflict.
	code, _ = h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/1/proof?recipient="+actors[0].wallet, nil, nil)
	if code != http.StatusConflict {
		t.Fatalf("proof on open epoch = %d, want 409", code)
	}

	// Non-admin cannot seal epoch.
	code, _ = h.doJSON(t, http.MethodPost, "/v1/rlvr/epochs/seal", nil, contribHeaders("alice", "hanzo"))
	if code != http.StatusForbidden && code != http.StatusUnauthorized {
		t.Fatalf("non-admin seal = %d, want 401/403", code)
	}

	// 5. SuperAdmin seals epoch 1 -> epoch 2 opens.
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/epochs/seal", nil, superHeaders("ops", "admin"))
	if code != http.StatusOK {
		t.Fatalf("POST /v1/rlvr/epochs/seal = %d %s", code, raw)
	}
	var sealOut rlvr.SealEpochOut
	if err := json.Unmarshal(raw, &sealOut); err != nil {
		t.Fatalf("decode seal: %v", err)
	}
	if sealOut.SealedEpoch.EpochID != 1 || sealOut.SealedEpoch.Status != rlvr.EpochStatusSealed || sealOut.NextEpochID != 2 || sealOut.SealedEpoch.LeafCount != 3 {
		t.Fatalf("unexpected seal output: %+v", sealOut)
	}

	// 6. Post-seal credits show pending=0, finalized=awarded.
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/credits", nil, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("post-seal credits = %d %s", code, raw)
	}
	if err := json.Unmarshal(raw, &aliceCredits); err != nil {
		t.Fatalf("decode post-seal credits: %v", err)
	}
	if aliceCredits.PendingCreditWei != "0" || aliceCredits.FinalizedCreditWei != actors[0].awarded.String() {
		t.Fatalf("unexpected post-seal credits: %+v", aliceCredits)
	}
	if err := rlvr.VerifyCreditAttestation(&aliceCredits); err != nil {
		t.Fatalf("post-seal VerifyCreditAttestation failed: %v", err)
	}

	// 7. GET /v1/rlvr/epochs lists epoch 2 (open) and epoch 1 (sealed).
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/rlvr/epochs = %d %s", code, raw)
	}
	var epList rlvr.EpochsOut
	if err := json.Unmarshal(raw, &epList); err != nil {
		t.Fatalf("decode epochs: %v", err)
	}
	if epList.ActiveEpochID != 2 || epList.Total != 2 {
		t.Fatalf("unexpected epoch list: %+v", epList)
	}

	// 8. Verify Keccak-256 Merkle proof for EVERY actor independently using raw Solidity ABI encoding!
	for _, a := range actors {
		code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/1/proof?recipient="+a.wallet, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("proof for %s = %d %s", a.user, code, raw)
		}
		var pr rlvr.EpochProofOut
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatalf("decode proof: %v", err)
		}
		if pr.ChainID != rlvr.HanzoMainnetChainID || pr.EpochID != 1 || pr.Root != sealOut.SealedEpoch.MerkleRoot {
			t.Fatalf("unexpected proof header: %+v", pr)
		}
		if pr.AmountWei != a.awarded.String() {
			t.Fatalf("%s proof amount = %s, want %s", a.user, pr.AmountWei, a.awarded.String())
		}

		// Independent Solidity abi.encode(uint256,address,uint256,address,uint256) + Keccak-256 check.
		expectedLeaf := solidityABIKeccakLeaf(t, rlvr.HanzoMainnetChainID, pr.ContractPlaceholder, 1, a.wallet, a.awarded)
		if pr.Leaf != expectedLeaf {
			t.Fatalf("%s leaf = %s, want exact Solidity abi.encode keccak256 %s", a.user, pr.Leaf, expectedLeaf)
		}

		ok, err := rlvr.VerifyMerkleProof(pr.Leaf, pr.Proof, pr.Root)
		if err != nil || !ok {
			t.Fatalf("%s Merkle proof failed: ok=%v err=%v", a.user, ok, err)
		}

		// Authenticated contributor can also query proof without explicit ?recipient= param.
		authCode, authRaw := h.doJSON(t, http.MethodGet, "/v1/rlvr/epochs/1/proof", nil, contribHeaders(a.user, a.org))
		if authCode != http.StatusOK {
			t.Fatalf("authenticated self-proof for %s = %d %s", a.user, authCode, authRaw)
		}
		var selfProof rlvr.EpochProofOut
		if err := json.Unmarshal(authRaw, &selfProof); err != nil || selfProof.Leaf != pr.Leaf || selfProof.Root != pr.Root {
			t.Fatalf("self-proof mismatch for %s: got %+v, want leaf %s", a.user, selfProof, pr.Leaf)
		}

		// Wrong chain ID or tampered amount must NOT verify against root.
		wrongChainLeaf := solidityABIKeccakLeaf(t, 1, pr.ContractPlaceholder, 1, a.wallet, a.awarded)
		if ok, _ := rlvr.VerifyMerkleProof(wrongChainLeaf, pr.Proof, pr.Root); ok {
			t.Fatalf("Merkle proof accepted wrong chainId!")
		}
		wrongAmt := new(big.Int).Add(a.awarded, big.NewInt(1))
		wrongAmtLeaf := solidityABIKeccakLeaf(t, rlvr.HanzoMainnetChainID, pr.ContractPlaceholder, 1, a.wallet, wrongAmt)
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

func TestAdversarialRejectionCases(t *testing.T) {
	h := newTestHarness(t, rlvr.Options{
		LeaseTTL:                   2 * time.Minute,
		MaxConcurrentLeasesPerNode: 2,
		MaxLeasesPerWindow:         10,
	})
	sk, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	otherSK, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("GenerateKey other: %v", err)
	}

	// Unauthenticated lease / submit / credits must fail closed.
	if code, _ := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: "anon-node"}, nil); code != http.StatusUnauthorized && code != http.StatusForbidden {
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
		NodeID: "node-adv-1",
		Domain: rlvr.DomainMath,
	}, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("lease = %d %s", code, raw)
	}
	var lease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &lease)
	trace, ans, wit := answerForTask(lease.TaskID)

	// (a) Wrong node_id -> 403 Forbidden (must not consume lease).
	wrongNodeSub := signedSubmission(t, sk, lease, "node-imposter", trace, ans, wit, 10)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", wrongNodeSub, contribHeaders("alice", "hanzo")); code != http.StatusForbidden {
		t.Fatalf("wrong node_id = %d %s, want 403", code, raw)
	}

	// (b) Stolen lease by another contributor -> 403 Forbidden (must not consume lease).
	validSub := signedSubmission(t, sk, lease, "node-adv-1", trace, ans, wit, 10)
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

	// (f) Mismatched ML-DSA-65 public key (signed by sk, presented with otherSK pubkey) -> 401 Unauthorized.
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

	// (h) Original valid submission STILL succeeds after all unauthenticated/invalid probes, and then replay fails with 409!
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", validSub, contribHeaders("alice", "hanzo")); code != http.StatusOK {
		t.Fatalf("valid submit after probes = %d %s, want 200", code, raw)
	}
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", validSub, contribHeaders("alice", "hanzo")); code != http.StatusConflict {
		t.Fatalf("replay submit = %d %s, want 409", code, raw)
	}

	// (i) Wrong answer rejected with 422, awards 0 credit, and consumes lease (no brute force).
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: "node-wrong-ans",
		Domain: rlvr.DomainMath,
	}, contribHeaders("dave", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("dave lease = %d %s", code, raw)
	}
	var daveLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &daveLease)
	wrongAnsSub := signedSubmission(t, sk, daveLease, "node-wrong-ans", "I guessed a wrong number here.", "999999", `{"steps_checked":true}`, 50)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", wrongAnsSub, contribHeaders("dave", "hanzo")); code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong answer = %d %s, want 422", code, raw)
	}
	// Dave must have 0 credit and 0 verified rollouts.
	code, raw = h.doJSON(t, http.MethodGet, "/v1/rlvr/credits", nil, contribHeaders("dave", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("dave credits = %d %s", code, raw)
	}
	var daveCredits rlvr.CreditsOut
	_ = json.Unmarshal(raw, &daveCredits)
	if daveCredits.TotalCreditWei != "0" || daveCredits.VerifiedRolloutCount != 0 {
		t.Fatalf("wrong answer awarded non-zero credit: %+v", daveCredits)
	}
	// Retrying same lease with right answer must fail with 409 (lease already consumed/rejected).
	t2, a2, w2 := answerForTask(daveLease.TaskID)
	retrySub := signedSubmission(t, sk, daveLease, "node-wrong-ans", t2, a2, w2, 50)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", retrySub, contribHeaders("dave", "hanzo")); code != http.StatusConflict {
		t.Fatalf("retry on rejected lease = %d %s, want 409", code, raw)
	}

	// (j) Expired lease rejected with 410 Gone and 0 credit.
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: "node-expiring",
		Domain: rlvr.DomainCode,
	}, contribHeaders("eve", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("eve lease = %d %s", code, raw)
	}
	var eveLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &eveLease)
	h.advance(3 * time.Minute)
	te, ae, we := answerForTask(eveLease.TaskID)
	expSub := signedSubmission(t, sk, eveLease, "node-expiring", te, ae, we, 0)
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", expSub, contribHeaders("eve", "hanzo")); code != http.StatusGone {
		t.Fatalf("expired lease = %d %s, want 410", code, raw)
	}

	// Verify exact byte-for-byte alignment with Blue RLVR-Node signing format.
	wantPayload := "hanzo-rlvr-submit-v1\nlease-1\ntask-1\nnode-1\n" + strings.Repeat("a", 64) + "\n" +
		"73475cb40a568e8da8a045ced110137e159f890ac4da883b6b17dc651b3a8049" // sha256("42")
	gotPayload := string(rlvr.CanonicalRolloutPayload(rlvr.RolloutSigningPayload{
		LeaseID:     "lease-1",
		TaskID:      "task-1",
		NodeID:      "node-1",
		ModelSHA:    strings.Repeat("a", 64),
		FinalAnswer: "42",
	}))
	if gotPayload != wantPayload {
		t.Fatalf("CanonicalRolloutPayload mismatch:\ngot:  %q\nwant: %q", gotPayload, wantPayload)
	}

	// (k) Per-node concurrency cap enforced (cap = 2).
	for i := 0; i < 2; i++ {
		if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: "node-cap"}, contribHeaders("frank", "hanzo")); code != http.StatusOK {
			t.Fatalf("cap lease %d = %d %s", i, code, raw)
		}
	}
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: "node-cap"}, contribHeaders("frank", "hanzo")); code != http.StatusTooManyRequests {
		t.Fatalf("exceeding concurrency cap = %d %s, want 429", code, raw)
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
	// Strictly concave: marginal gain from 100->200 < marginal gain from 0->100.
	if (w200 - w100) >= (w100 - w0) {
		t.Fatalf("multiplier not concave: d1=%v d2=%v", w100-w0, w200-w100)
	}

	// Whale cap at MaxStake: 100k, 1M, and 1B all produce identical multiplier & wei payout.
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
	sk, _ := mldsa.GenerateKey(mldsa.MLDSA65())

	// First two leases succeed; 3rd within window hits 429 rate limit.
	var lease1 rlvr.LeaseTaskOut
	for i := 0; i < 2; i++ {
		code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: "node-rate"}, contribHeaders("grace", "hanzo"))
		if code != http.StatusOK {
			t.Fatalf("lease %d = %d %s", i, code, raw)
		}
		if i == 0 {
			_ = json.Unmarshal(raw, &lease1)
		}
	}
	if code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{NodeID: "node-rate"}, contribHeaders("grace", "hanzo")); code != http.StatusTooManyRequests {
		t.Fatalf("rate limit 3rd lease = %d %s, want 429", code, raw)
	}

	// With SpotCheckRateBPS=10000, verified submission MUST be flagged spot_check_required=true.
	tr, an, wi := answerForTask(lease1.TaskID)
	sub := signedSubmission(t, sk, lease1, "node-rate", tr, an, wi, 10)
	code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", sub, contribHeaders("grace", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("submit = %d %s", code, raw)
	}
	var out rlvr.SubmitRolloutOut
	_ = json.Unmarshal(raw, &out)
	if !out.SpotCheckRequired {
		t.Fatalf("expected spot_check_required=true with 10000 bps, got false")
	}

	// Determinism check on ShouldSpotCheck helper.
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
	sk, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	// Part 1: 8 goroutines simultaneously race to submit the EXACT SAME lease_id.
	// Exactly 1 MUST succeed (200) and 7 MUST fail with 409 Conflict.
	code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID: "node-race-replay",
		Domain: rlvr.DomainMath,
	}, contribHeaders("racer", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("lease = %d %s", code, raw)
	}
	var sharedLease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &sharedLease)
	tr, an, wi := answerForTask(sharedLease.TaskID)
	sub := signedSubmission(t, sk, sharedLease, "node-race-replay", tr, an, wi, 500)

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

	// Part 2: 12 independent nodes concurrently lease + sign + submit rollouts.
	const workers = 12
	var workerOK atomic.Int64
	var wg2 sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg2.Add(1)
		go func(idx int) {
			defer wg2.Done()
			user := fmt.Sprintf("worker-%d", idx)
			node := fmt.Sprintf("node-worker-%d", idx)
			wsk, err := mldsa.GenerateKey(mldsa.MLDSA65())
			if err != nil {
				t.Errorf("worker %d keygen: %v", idx, err)
				return
			}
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
			lsub := signedSubmission(t, wsk, l, node, ltr, lan, lwi, float64(idx*10))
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
