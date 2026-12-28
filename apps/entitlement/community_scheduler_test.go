// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package entitlement

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	cloud "hanzo.ai/cloud/sdk"
)

type testKeypair struct {
	pubB64 string
	pub    *mldsa65.PublicKey
	priv   *mldsa65.PrivateKey
}

func newTestKeypair(t *testing.T) testKeypair {
	t.Helper()
	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("mldsa65 keygen: %v", err)
	}
	pubB64, err := EncodeMLDSA65PublicKey(pub)
	if err != nil {
		t.Fatalf("EncodeMLDSA65PublicKey: %v", err)
	}
	return testKeypair{
		pubB64: pubB64,
		pub:    pub,
		priv:   priv,
	}
}

func makeQualifiedCommunityNode(
	t *testing.T,
	deviceID, subject, org string,
	backend ComputeBackend,
	memGB int,
	baseScore, stake float64,
	kp testKeypair,
	start, end time.Time,
) CommunityNode {
	t.Helper()
	return CommunityNode{
		Device: Zen8ContributorDevice{
			DeviceID:         deviceID,
			OwnerSubject:     subject,
			OrgID:            org,
			OptedIn:          true,
			ConsentSigned:    true,
			BaseComputeScore: baseScore,
			StakeAmount:      stake,
		},
		ShareScope: CommunityShareScope,
		PublicKey:  kp.pubB64,
		Backend:    backend,
		MemoryGB:   memGB,
		Heartbeats: makeContinuousBeats(deviceID, start, end, Zen8HeartbeatInterval),
	}
}

func TestTypedWorkloadsOnlyRejectsShellAndBlindHoldout(t *testing.T) {
	sched := NewCommunityScheduler(CommunitySchedulerConfig{})

	// All 5 allowed typed workloads enqueue cleanly.
	allowed := []TaskKind{
		TaskInferenceShard,
		TaskVerifierEval,
		TaskLoraStep,
		TaskDataSynthesis,
		TaskHmemEmbed,
	}
	for i, k := range allowed {
		if err := sched.EnqueueTask(CommunityTask{
			TaskID:       "ok-" + string(k),
			Kind:         k,
			ModelID:      "zen-2b",
			ModelParamsB: 2.0,
			PayloadHash:  "deadbeef",
			Priority:     i,
		}); err != nil {
			t.Fatalf("EnqueueTask(%s) failed: %v", k, err)
		}
	}

	// Shell/exec/command tasks MUST be rejected with ErrShellTaskForbidden.
	for _, bad := range []TaskKind{"shell", "exec", "command", "bash", "sh", "cmd", "script", "exec_arbitrary", "shell_job"} {
		err := sched.EnqueueTask(CommunityTask{
			TaskID:      "bad-" + string(bad),
			Kind:        bad,
			PayloadHash: "deadbeef",
		})
		if !errors.Is(err, ErrShellTaskForbidden) {
			t.Fatalf("EnqueueTask(%q): want ErrShellTaskForbidden, got %v", bad, err)
		}
	}

	// blind_holdout MUST be rejected both by TaskKind and by BlindHoldout=true flag.
	if err := sched.EnqueueTask(CommunityTask{
		TaskID:      "bad-holdout-kind",
		Kind:        "blind_holdout",
		PayloadHash: "deadbeef",
	}); !errors.Is(err, ErrBlindHoldoutForbidden) {
		t.Fatalf("EnqueueTask(blind_holdout kind): want ErrBlindHoldoutForbidden, got %v", err)
	}
	if err := sched.EnqueueTask(CommunityTask{
		TaskID:       "bad-holdout-flag",
		Kind:         TaskVerifierEval,
		ModelID:      "zen-35b-a3b",
		ModelParamsB: 35.0,
		BlindHoldout: true,
		PayloadHash:  "deadbeef",
	}); !errors.Is(err, ErrBlindHoldoutForbidden) {
		t.Fatalf("EnqueueTask(BlindHoldout=true): want ErrBlindHoldoutForbidden, got %v", err)
	}

	// Unknown task kinds fail closed.
	if err := sched.EnqueueTask(CommunityTask{
		TaskID:      "bad-unknown",
		Kind:        "arbitrary_python_blob",
		PayloadHash: "deadbeef",
	}); !errors.Is(err, ErrUnsupportedTaskKind) {
		t.Fatalf("EnqueueTask(unknown): want ErrUnsupportedTaskKind, got %v", err)
	}
}

func TestDeviceTierClassificationAndTaskMatching(t *testing.T) {
	cases := []struct {
		backend ComputeBackend
		memGB   int
		want    DeviceTier
	}{
		{BackendIOSMetal, 8, Tier0Edge},
		{BackendIOSMetal, 6, Tier0Edge},
		{BackendWGPU, 4, Tier0Edge},
		{BackendWGPU, 8, Tier0Edge},
		{BackendCPU, 16, Tier1CPU},
		{BackendMetal, 32, Tier2GPU},
		{BackendCUDA, 24, Tier2GPU},
		{BackendROCm, 64, Tier2GPU},
		{BackendWGPU, 48, Tier2GPU},
		{BackendCUDA, 128, Tier3HighVRAM},
		{BackendMetal, 192, Tier3HighVRAM},
		{BackendROCm, 96, Tier3HighVRAM},
	}
	for _, tc := range cases {
		got, err := ClassifyDeviceTier(tc.backend, tc.memGB)
		if err != nil || got != tc.want {
			t.Fatalf("ClassifyDeviceTier(%s, %d) = (%s, %v), want %s", tc.backend, tc.memGB, got, err, tc.want)
		}
	}
	if _, err := ClassifyDeviceTier("tpu", 64); !errors.Is(err, ErrUnsupportedBackend) {
		t.Fatalf("unsupported backend: want ErrUnsupportedBackend, got %v", err)
	}

	task35BInference := CommunityTask{TaskID: "t35-inf", Kind: TaskInferenceShard, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, RequiredMemoryGB: 24, PayloadHash: "aaa"}
	task35BLora := CommunityTask{TaskID: "t35-lora", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, RequiredMemoryGB: 24, PayloadHash: "bbb"}
	task4BInference := CommunityTask{TaskID: "t4-inf", Kind: TaskInferenceShard, ModelID: "zen-4b", ModelParamsB: 4.0, RequiredMemoryGB: 4, PayloadHash: "ccc"}
	task2BLora := CommunityTask{TaskID: "t2-lora", Kind: TaskLoraStep, ModelID: "zen-2b", ModelParamsB: 2.0, RequiredMemoryGB: 4, PayloadHash: "ddd"}
	task4BLora := CommunityTask{TaskID: "t4-lora", Kind: TaskLoraStep, ModelID: "zen-4b", ModelParamsB: 4.0, RequiredMemoryGB: 6, PayloadHash: "eee"}
	taskEmbed := CommunityTask{TaskID: "t-emb", Kind: TaskHmemEmbed, ModelID: "zen-embed-1b", ModelParamsB: 1.0, RequiredMemoryGB: 2, PayloadHash: "fff"}
	taskSynth := CommunityTask{TaskID: "t-syn", Kind: TaskDataSynthesis, ModelID: "zen-4b", ModelParamsB: 4.0, RequiredMemoryGB: 4, PayloadHash: "ggg"}
	taskVerify := CommunityTask{TaskID: "t-ver", Kind: TaskVerifierEval, ModelID: "zen-4b", ModelParamsB: 4.0, RequiredMemoryGB: 4, PayloadHash: "hhh"}
	taskConsolidate := CommunityTask{TaskID: "t-con", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, RequiredMemoryGB: 96, ConsolidationShard: true, PayloadHash: "iii"}
	taskBF16Fusion := CommunityTask{TaskID: "t-bf16", Kind: TaskVerifierEval, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, RequiredMemoryGB: 96, RequiresFullPrecision: true, PayloadHash: "jjj"}
	taskOrtho := CommunityTask{TaskID: "t-orth", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, RequiredMemoryGB: 96, OrthogonalComposition: true, PayloadHash: "kkk"}

	// Tier0Edge (iPhone ios-metal & Browser wgpu):
	// Allowed: <=4B inference_shard, hmem_embed, verifier_eval, data_synthesis, <=2B lora_step.
	// NEVER assigned 35B tasks or >2B lora_step or Tier-3 consolidation!
	for _, b := range []ComputeBackend{BackendIOSMetal, BackendWGPU} {
		for _, okTask := range []CommunityTask{task4BInference, task2BLora, taskEmbed, taskSynth, taskVerify} {
			if err := TierAllowsTask(Tier0Edge, b, 8, okTask); err != nil {
				t.Errorf("Tier0Edge(%s) should allow %s: %v", b, okTask.TaskID, err)
			}
		}
		for _, badTask := range []CommunityTask{task35BInference, task35BLora, task4BLora, taskConsolidate, taskBF16Fusion, taskOrtho} {
			if err := TierAllowsTask(Tier0Edge, b, 8, badTask); !errors.Is(err, ErrModelTooLargeForTier) {
				t.Errorf("Tier0Edge(%s) MUST reject %s with ErrModelTooLargeForTier, got %v", b, badTask.TaskID, err)
			}
		}
	}

	// Tier1CPU (8-16 GB CPU): verifier_eval, data_synthesis, hmem_embed ONLY.
	for _, okTask := range []CommunityTask{taskVerify, taskSynth, taskEmbed} {
		if err := TierAllowsTask(Tier1CPU, BackendCPU, 16, okTask); err != nil {
			t.Errorf("Tier1CPU should allow %s: %v", okTask.TaskID, err)
		}
	}
	for _, badTask := range []CommunityTask{task4BInference, task2BLora, task35BInference, task35BLora, taskConsolidate} {
		if err := TierAllowsTask(Tier1CPU, BackendCPU, 16, badTask); !errors.Is(err, ErrModelTooLargeForTier) {
			t.Errorf("Tier1CPU MUST reject %s, got %v", badTask.TaskID, err)
		}
	}

	// Tier2GPU (24-64 GB): lora_step (35B shard), inference_shard, verifier_eval; NOT Tier-3 consolidation/BF16/ortho.
	for _, okTask := range []CommunityTask{task35BLora, task35BInference, taskVerify} {
		if err := TierAllowsTask(Tier2GPU, BackendCUDA, 48, okTask); err != nil {
			t.Errorf("Tier2GPU should allow %s: %v", okTask.TaskID, err)
		}
	}
	for _, badTask := range []CommunityTask{taskConsolidate, taskBF16Fusion, taskOrtho, taskSynth, taskEmbed} {
		if err := TierAllowsTask(Tier2GPU, BackendCUDA, 48, badTask); !errors.Is(err, ErrModelTooLargeForTier) {
			t.Errorf("Tier2GPU MUST reject %s, got %v", badTask.TaskID, err)
		}
	}

	// Tier3HighVRAM (96-128 GB+): full 35B-A3B consolidation shards, BF16/F16 fusion evals, orthogonal composition.
	for _, okTask := range []CommunityTask{taskConsolidate, taskBF16Fusion, taskOrtho, task35BInference, task35BLora, taskVerify} {
		if err := TierAllowsTask(Tier3HighVRAM, BackendCUDA, 128, okTask); err != nil {
			t.Errorf("Tier3HighVRAM should allow %s: %v", okTask.TaskID, err)
		}
	}
}

func TestCommunityPullQueue48hLifecycleAndZen8Unlock(t *testing.T) {
	day0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day1Hour24 := day0.Add(24 * time.Hour)                      // 2026-12-21 12:00 UTC -> Stage 1 done (EligibleNextDay for 2026-12-22)
	day2Mid := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)   // Inside D+1 committed epoch (2026-12-22)
	day3Close := time.Date(2026, 12, 23, 0, 0, 30, 0, time.UTC) // D+1 epoch closed -> 48h+ ActiveCredited!

	sched := NewCommunityScheduler(CommunitySchedulerConfig{})

	kpPhone := newTestKeypair(t)
	kpGPU := newTestKeypair(t)
	kpPrivate := newTestKeypair(t)

	// Non-"network" device MUST be refused at registration.
	nonNet := makeQualifiedCommunityNode(t, "dev-priv", "alice", "acme", BackendCUDA, 48, 20, 1000, kpPrivate, day0, day3Close)
	nonNet.ShareScope = "team"
	if err := sched.RegisterNode(nonNet); !errors.Is(err, ErrNotNetworkScoped) {
		t.Fatalf("RegisterNode(share_scope=team): want ErrNotNetworkScoped, got %v", err)
	}

	// Register iPhone (Tier0Edge, ios-metal, 8GB) with only 12h of beats initially.
	phoneNode := makeQualifiedCommunityNode(t, "dev-iphone", "alice", "acme", BackendIOSMetal, 8, 10, 500, kpPhone, day0, day0.Add(12*time.Hour))
	if err := sched.RegisterNode(phoneNode); err != nil {
		t.Fatalf("register iPhone: %v", err)
	}

	// Register GPU node (Tier2GPU, cuda, 48GB) with continuous beats across Day 0..Day 3.
	gpuNode := makeQualifiedCommunityNode(t, "dev-gpu", "bob", "acme", BackendCUDA, 48, 50, 1000, kpGPU, day0, day3Close)
	if err := sched.RegisterNode(gpuNode); err != nil {
		t.Fatalf("register GPU: %v", err)
	}

	// Enqueue both a 35B lora_step and a 2B lora_step.
	if err := sched.EnqueueTask(CommunityTask{
		TaskID: "lora-35b-01", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0,
		RequiredMemoryGB: 24, PayloadHash: "sha256-35b", Priority: 10,
	}); err != nil {
		t.Fatalf("enqueue 35b: %v", err)
	}
	if err := sched.EnqueueTask(CommunityTask{
		TaskID: "lora-2b-01", Kind: TaskLoraStep, ModelID: "zen-2b", ModelParamsB: 2.0,
		RequiredMemoryGB: 4, PayloadHash: "sha256-2b", Priority: 1,
	}); err != nil {
		t.Fatalf("enqueue 2b: %v", err)
	}

	// At hour 12: iPhone is still Qualifying24h -> LeaseTask MUST fail with ErrStage1Unqualified.
	if _, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-iphone", Now: day0.Add(12 * time.Hour)}); !errors.Is(err, ErrStage1Unqualified) {
		t.Fatalf("lease at 12h: want ErrStage1Unqualified, got %v", err)
	}

	// At hour 24 (Day 1 12:00 UTC): GPU node passed Stage 1 -> EligibleNextDay for 2026-12-22.
	// Strict D+1 lock: LeaseTask on Day 1 MUST fail with ErrCohortNotOpen (no mid-epoch pop-on).
	if _, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-gpu", Now: day1Hour24}); !errors.Is(err, ErrCohortNotOpen) {
		t.Fatalf("lease on Day D before D+1: want ErrCohortNotOpen, got %v", err)
	}

	// Advance iPhone beats through Day 3 as well.
	moreBeats := makeContinuousBeats("dev-iphone", day0.Add(12*time.Hour+Zen8HeartbeatInterval), day3Close, Zen8HeartbeatInterval)
	if err := sched.RecordHeartbeats(moreBeats); err != nil {
		t.Fatalf("record iPhone beats: %v", err)
	}

	// Inside UTC D+1 (2026-12-22 12:00 UTC):
	// iPhone (Tier0Edge) MUST receive ONLY the 2B lora_step (NEVER the higher-priority 35B task!).
	phoneLease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-iphone", Backend: BackendIOSMetal, Now: day2Mid})
	if err != nil {
		t.Fatalf("iPhone lease on D+1: %v", err)
	}
	if phoneLease.TaskID != "lora-2b-01" || phoneLease.Tier != Tier0Edge || phoneLease.EpochDate != "2026-12-22" || phoneLease.Nonce == "" {
		t.Fatalf("unexpected iPhone lease: %+v", phoneLease)
	}

	// GPU node (Tier2GPU) receives the 35B lora_step.
	gpuLease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-gpu", Backend: BackendCUDA, Now: day2Mid})
	if err != nil {
		t.Fatalf("GPU lease on D+1: %v", err)
	}
	if gpuLease.TaskID != "lora-35b-01" || gpuLease.Tier != Tier2GPU {
		t.Fatalf("unexpected GPU lease: %+v", gpuLease)
	}

	// Submit verified signed receipt from GPU node during D+1.
	payload := ReceiptPayload{
		LeaseID:          gpuLease.LeaseID,
		TaskID:           gpuLease.TaskID,
		TaskKind:         gpuLease.TaskKind,
		DeviceID:         "dev-gpu",
		EpochDate:        gpuLease.EpochDate,
		Nonce:            gpuLease.Nonce,
		OutputDigest:     "abcd1234",
		VerifierPassed:   true,
		VerifierPassRate: 1.0,
		FrobeniusNorm:    1.25,
		CosineSimilarity: 0.96,
		IssuedAt:         day2Mid.Add(2 * time.Minute),
	}
	rcptID, sig, err := SignReceipt(kpGPU.priv, payload)
	if err != nil {
		t.Fatalf("SignReceipt: %v", err)
	}
	if !strings.HasPrefix(rcptID, "rcpt-") || len(rcptID) != len("rcpt-")+16 {
		t.Fatalf("receipt_id format wrong: %q", rcptID)
	}

	outcome, err := sched.SubmitReceipt(SubmitReceiptRequest{
		ReceiptID: rcptID,
		Payload:   payload,
		Signature: sig,
		Now:       day2Mid.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("SubmitReceipt: %v", err)
	}
	if !outcome.Accepted || outcome.Slashed || outcome.ReceiptID != rcptID {
		t.Fatalf("expected accepted receipt, got %+v", outcome)
	}
	// Mid-epoch D+1 (36h): still CommittedEpoch, Zen 8 Beta still LOCKED until full 24h epoch closes!
	if outcome.Evaluation.State != CommittedEpoch || outcome.Zen8BetaUnlocked {
		t.Fatalf("mid-epoch should be CommittedEpoch locked, got state=%s unlocked=%v", outcome.Evaluation.State, outcome.Zen8BetaUnlocked)
	}

	// Once UTC D+1 closes (day3Close = 48h+): GPU node unlocks "zen8-beta" + ComputeSIWeight credit!
	eval, access, err := sched.EvaluateNode("dev-gpu", day3Close)
	if err != nil {
		t.Fatalf("EvaluateNode: %v", err)
	}
	wantSI := ComputeSIWeight(50, eval.EpochAvailabilityRatioValue(), 1000)
	if eval.State != ActiveCredited || !eval.Zen8BetaUnlocked || eval.SIWeight != wantSI || eval.SIWeight <= 0 {
		t.Fatalf("48h close: want ActiveCredited+unlocked+SI=%v, got %+v", wantSI, eval)
	}
	if !access.Allowed || access.Path != Zen8PathVerified48hContributor {
		t.Fatalf("Two-Path access gate should grant Path B, got %+v", access)
	}

	// Switching device back to share_scope="private" immediately blocks future leasing.
	if err := sched.UpdateNodeShareScope("dev-gpu", "private"); err != nil {
		t.Fatalf("UpdateNodeShareScope: %v", err)
	}
	if _, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-gpu", Now: day3Close}); !errors.Is(err, ErrNotNetworkScoped) {
		t.Fatalf("lease after reverting to private: want ErrNotNetworkScoped, got %v", err)
	}
}

func (e Zen8ContributorEvaluation) EpochAvailabilityRatioValue() float64 {
	if e.EpochAvailabilityRatio == nil {
		return 0
	}
	return *e.EpochAvailabilityRatio
}

func TestCommunitySlashingOnTamperPoisonReplayAndForgedSig(t *testing.T) {
	day0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day2Mid := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name         string
		mutate       func(kp, other testKeypair, lease *TaskLease) SubmitReceiptRequest
		wantReason   Zen8SlashReason
		wantSlashBPS int
	}{
		{
			name: "forged_signature_wrong_key",
			mutate: func(_, other testKeypair, lease *TaskLease) SubmitReceiptRequest {
				p := ReceiptPayload{
					LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
					DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
					OutputDigest: "abc", VerifierPassed: true, VerifierPassRate: 1.0,
					FrobeniusNorm: 1.0, CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
				}
				id, sig, _ := SignReceipt(other.priv, p)
				return SubmitReceiptRequest{ReceiptID: id, Payload: p, Signature: sig, Now: day2Mid.Add(time.Minute)}
			},
			wantReason:   SlashReasonForgedSignature,
			wantSlashBPS: Zen8SlashBpsFraud, // 25%
		},
		{
			name: "forged_receipt_id_tamper",
			mutate: func(kp, _ testKeypair, lease *TaskLease) SubmitReceiptRequest {
				p := ReceiptPayload{
					LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
					DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
					OutputDigest: "abc", VerifierPassed: true, VerifierPassRate: 1.0,
					FrobeniusNorm: 1.0, CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
				}
				_, sig, _ := SignReceipt(kp.priv, p)
				return SubmitReceiptRequest{ReceiptID: "rcpt-0000000000000000", Payload: p, Signature: sig, Now: day2Mid.Add(time.Minute)}
			},
			wantReason:   SlashReasonForgedReceipt,
			wantSlashBPS: Zen8SlashBpsFraud, // 25%
		},
		{
			name: "frobenius_norm_exceeds_cap",
			mutate: func(kp, _ testKeypair, lease *TaskLease) SubmitReceiptRequest {
				p := ReceiptPayload{
					LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
					DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
					OutputDigest: "abc", VerifierPassed: true, VerifierPassRate: 1.0,
					FrobeniusNorm: 25.0, CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
				}
				id, sig, _ := SignReceipt(kp.priv, p)
				return SubmitReceiptRequest{ReceiptID: id, Payload: p, Signature: sig, Now: day2Mid.Add(time.Minute)}
			},
			wantReason:   SlashReasonNormExceedsCap,
			wantSlashBPS: Zen8SlashBpsTampering, // 10%
		},
		{
			name: "cosine_poisoning_outlier",
			mutate: func(kp, _ testKeypair, lease *TaskLease) SubmitReceiptRequest {
				p := ReceiptPayload{
					LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
					DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
					OutputDigest: "abc", VerifierPassed: true, VerifierPassRate: 1.0,
					FrobeniusNorm: 1.0, CosineSimilarity: -0.85, IssuedAt: day2Mid.Add(time.Minute),
				}
				id, sig, _ := SignReceipt(kp.priv, p)
				return SubmitReceiptRequest{ReceiptID: id, Payload: p, Signature: sig, Now: day2Mid.Add(time.Minute)}
			},
			wantReason:   SlashReasonCosineOutlier,
			wantSlashBPS: Zen8SlashBpsTampering, // 10%
		},
		{
			name: "verifier_failed",
			mutate: func(kp, _ testKeypair, lease *TaskLease) SubmitReceiptRequest {
				p := ReceiptPayload{
					LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
					DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
					OutputDigest: "abc", VerifierPassed: false, VerifierPassRate: 0.40,
					FrobeniusNorm: 1.0, CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
				}
				id, sig, _ := SignReceipt(kp.priv, p)
				return SubmitReceiptRequest{ReceiptID: id, Payload: p, Signature: sig, Now: day2Mid.Add(time.Minute)}
			},
			wantReason:   SlashReasonLowVerifierPassRate,
			wantSlashBPS: Zen8SlashBpsTampering, // 10%
		},
		{
			name: "nan_poisoning",
			mutate: func(kp, _ testKeypair, lease *TaskLease) SubmitReceiptRequest {
				p := ReceiptPayload{
					LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
					DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
					OutputDigest: "abc", VerifierPassed: true, VerifierPassRate: 1.0,
					FrobeniusNorm: math.NaN(), CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
				}
				return SubmitReceiptRequest{ReceiptID: "rcpt-nan", Payload: p, Signature: "bad", Now: day2Mid.Add(time.Minute)}
			},
			wantReason:   SlashReasonNaNInfPoisoning,
			wantSlashBPS: Zen8SlashBpsFraud, // 25%
		},
		{
			name: "norm_spoofing",
			mutate: func(kp, _ testKeypair, lease *TaskLease) SubmitReceiptRequest {
				p := ReceiptPayload{
					LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
					DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
					OutputDigest: "abc", VerifierPassed: true, VerifierPassRate: 1.0,
					FrobeniusNorm: 1.0, CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
				}
				id, sig, _ := SignReceipt(kp.priv, p)
				obs := 4.5
				return SubmitReceiptRequest{ReceiptID: id, Payload: p, Signature: sig, ObservedFrobeniusNorm: &obs, Now: day2Mid.Add(time.Minute)}
			},
			wantReason:   SlashReasonNormSpoofing,
			wantSlashBPS: Zen8SlashBpsFraud, // 25%
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sched := NewCommunityScheduler(CommunitySchedulerConfig{})
			kp := newTestKeypair(t)
			other := newTestKeypair(t)
			node := makeQualifiedCommunityNode(t, "dev-byz", "mallory", "acme", BackendCUDA, 48, 30, 2000, kp, day0, day2Mid.Add(5*time.Minute))
			if err := sched.RegisterNode(node); err != nil {
				t.Fatalf("register: %v", err)
			}
			if err := sched.EnqueueTask(CommunityTask{
				TaskID: "t-1", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, PayloadHash: "h1",
			}); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			lease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-byz", Now: day2Mid})
			if err != nil {
				t.Fatalf("lease: %v", err)
			}

			out, err := sched.SubmitReceipt(tc.mutate(kp, other, lease))
			if err != nil {
				t.Fatalf("SubmitReceipt error: %v", err)
			}
			if out.Accepted || !out.Slashed || out.Zen8BetaUnlocked || out.CreditEarned != 0 || out.SIWeight != 0 {
				t.Fatalf("expected slashed outcome, got %+v", out)
			}
			if out.SlashDecision == nil || out.SlashDecision.Reason != tc.wantReason || out.SlashDecision.SlashBPS != tc.wantSlashBPS {
				t.Fatalf("slash decision = %+v, want reason=%s bps=%d", out.SlashDecision, tc.wantReason, tc.wantSlashBPS)
			}
			if !out.SlashDecision.Zen8BetaRevoked || !out.SlashDecision.EpochCreditForfeited || out.SlashDecision.RevokedProduct != Zen8BetaProduct {
				t.Fatalf("slash must forfeit epoch credit & revoke zen8-beta: %+v", out.SlashDecision)
			}
			wantSlashedAmt := 2000.0 * float64(tc.wantSlashBPS) / 10000.0
			if out.SlashEvent == nil || out.SlashEvent.SlashedAmount != wantSlashedAmt || len(out.SlashEvent.FaultProofSHA256) != 64 {
				t.Fatalf("slashed event invalid (amount or missing fault proof): %+v, want amount=%v", out.SlashEvent, wantSlashedAmt)
			}
			if out.AccessDecision == nil || out.AccessDecision.Allowed {
				t.Fatalf("slashed node must be denied zen8-beta access: %+v", out.AccessDecision)
			}
			// Subsequent lease attempt MUST fail with ErrNodeSlashed.
			if _, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-byz", Now: day2Mid.Add(2 * time.Minute)}); !errors.Is(err, ErrNodeSlashed) {
				t.Fatalf("post-slash lease: want ErrNodeSlashed, got %v", err)
			}
		})
	}

	// Explicit replay fraud test: submit valid receipt once, then replay the exact same signed receipt -> 25% SlashReasonReplayFraud!
	t.Run("replay_nonce_fraud", func(t *testing.T) {
		sched := NewCommunityScheduler(CommunitySchedulerConfig{})
		kp := newTestKeypair(t)
		node := makeQualifiedCommunityNode(t, "dev-replay", "eve", "acme", BackendMetal, 32, 20, 1000, kp, day0, day2Mid.Add(5*time.Minute))
		_ = sched.RegisterNode(node)
		_ = sched.EnqueueTask(CommunityTask{TaskID: "t-r1", Kind: TaskInferenceShard, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, PayloadHash: "h1"})
		lease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-replay", Now: day2Mid})
		if err != nil {
			t.Fatalf("lease: %v", err)
		}
		p := ReceiptPayload{
			LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
			DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
			OutputDigest: "ok", VerifierPassed: true, VerifierPassRate: 1.0,
			FrobeniusNorm: 1.0, CosineSimilarity: 0.99, IssuedAt: day2Mid.Add(time.Minute),
		}
		id, sig, _ := SignReceipt(kp.priv, p)
		req := SubmitReceiptRequest{ReceiptID: id, Payload: p, Signature: sig, Now: day2Mid.Add(time.Minute)}
		out1, err := sched.SubmitReceipt(req)
		if err != nil || !out1.Accepted {
			t.Fatalf("first submit should pass: %+v %v", out1, err)
		}
		// Replay same receipt/nonce!
		req.Now = day2Mid.Add(2 * time.Minute)
		out2, err := sched.SubmitReceipt(req)
		if err != nil {
			t.Fatalf("replay submit err: %v", err)
		}
		if out2.Accepted || !out2.Slashed || out2.SlashDecision == nil || out2.SlashDecision.Reason != SlashReasonReplayFraud || out2.SlashDecision.SlashBPS != Zen8SlashBpsFraud || out2.SlashEvent == nil || len(out2.SlashEvent.FaultProofSHA256) != 64 {
			t.Fatalf("replay should trigger 25%% SlashReasonReplayFraud with fault proof, got %+v", out2)
		}
	})

	// Fault-proof slashing invariant: network partition / expired or reclaimed lease MUST NEVER slash.
	t.Run("network_partition_expired_lease_never_slashes", func(t *testing.T) {
		sched := NewCommunityScheduler(CommunitySchedulerConfig{LeaseTTL: 5 * time.Minute})
		kp := newTestKeypair(t)
		node := makeQualifiedCommunityNode(t, "dev-honest-part", "alice", "acme", BackendMetal, 32, 20, 1000, kp, day0, day2Mid.Add(20*time.Minute))
		_ = sched.RegisterNode(node)
		_ = sched.EnqueueTask(CommunityTask{TaskID: "t-p1", Kind: TaskInferenceShard, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, PayloadHash: "hp1"})
		lease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-honest-part", Now: day2Mid})
		if err != nil {
			t.Fatalf("lease: %v", err)
		}
		// Simulate partition exceeding LeaseTTL AND another scheduler pass reclaiming the expired lease.
		afterPartition := day2Mid.Add(10 * time.Minute)
		sched.reclaimExpiredLocked(afterPartition)

		p := ReceiptPayload{
			LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
			DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
			OutputDigest: "ok-late", VerifierPassed: true, VerifierPassRate: 1.0,
			FrobeniusNorm: 1.0, CosineSimilarity: 0.99, IssuedAt: day2Mid.Add(4 * time.Minute),
		}
		id, sig, err := SignReceipt(kp.priv, p)
		if err != nil {
			t.Fatalf("SignReceipt: %v", err)
		}
		out, err := sched.SubmitReceipt(SubmitReceiptRequest{ReceiptID: id, Payload: p, Signature: sig, Now: afterPartition})
		if !errors.Is(err, ErrLeaseExpired) || out != nil {
			t.Fatalf("expected ErrLeaseExpired with no slash after partition, got out=%+v err=%v", out, err)
		}
		got, ok := sched.GetNode("dev-honest-part")
		if !ok || got.Device.Slashed {
			t.Fatalf("honest node MUST NOT be slashed on network partition / expired lease: %+v", got.Device)
		}
		if len(sched.SlashEvents()) != 0 {
			t.Fatalf("expected 0 slash events after network partition, got %d", len(sched.SlashEvents()))
		}
	})
}

func TestCohortSnapshotAndHTTPHandlers(t *testing.T) {
	day0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day3Close := time.Date(2026, 12, 23, 0, 0, 30, 0, time.UTC)

	sched := NewCommunityScheduler(CommunitySchedulerConfig{
		Now: func() time.Time { return day3Close },
	})
	handler := NewCommunityHTTPHandler(sched)

	postJSON := func(path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Qualifying node (only 12h of beats at day3Close) -> Browser wgpu (Tier0Edge).
	kpWeb := newTestKeypair(t)
	webNode := makeQualifiedCommunityNode(t, "dev-web", "u1", "org1", BackendWGPU, 4, 5, 0, kpWeb, day3Close.Add(-12*time.Hour), day3Close)
	if rec := postJSON("/v1/network/nodes/register", webNode); rec.Code != http.StatusCreated {
		t.Fatalf("register web node: %d %s", rec.Code, rec.Body.String())
	}

	// 2. D+1 scheduled node (qualified on 2026-12-22, currently inside 2026-12-23 CommittedEpoch) -> CPU (Tier1CPU).
	kpCPU := newTestKeypair(t)
	cpuNode := makeQualifiedCommunityNode(t, "dev-cpu", "u2", "org1", BackendCPU, 16, 10, 0, kpCPU, time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC), day3Close)
	if rec := postJSON("/v1/network/nodes/register", cpuNode); rec.Code != http.StatusCreated {
		t.Fatalf("register cpu node: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Active 48h-credited node -> Tier3HighVRAM CUDA (128GB) with verified receipt from 2026-12-22.
	kpH100 := newTestKeypair(t)
	h100Node := makeQualifiedCommunityNode(t, "dev-h100", "u3", "org1", BackendCUDA, 128, 100, 1000, kpH100, day0, day3Close)
	h100Node.Receipts = []Zen8WorkReceipt{{
		ReceiptID: "rcpt-0123456789abcdef",
		DeviceID:  "dev-h100",
		EpochDate: "2026-12-22",
		IssuedAt:  time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC),
		Verified:  true,
	}}
	if rec := postJSON("/v1/network/nodes/register", h100Node); rec.Code != http.StatusCreated {
		t.Fatalf("register h100 node: %d %s", rec.Code, rec.Body.String())
	}

	// HTTP enqueue rejects shell and blind_holdout with 403.
	if rec := postJSON("/v1/network/tasks/enqueue", CommunityTask{TaskID: "sh1", Kind: "shell", PayloadHash: "x"}); rec.Code != http.StatusForbidden {
		t.Fatalf("HTTP shell enqueue: want 403, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/v1/network/tasks/enqueue", CommunityTask{TaskID: "bh1", Kind: TaskVerifierEval, BlindHoldout: true, PayloadHash: "x"}); rec.Code != http.StatusForbidden {
		t.Fatalf("HTTP blind_holdout enqueue: want 403, got %d %s", rec.Code, rec.Body.String())
	}

	// Enqueue valid CPU verifier_eval task, lease via HTTP, submit valid receipt via HTTP.
	if rec := postJSON("/v1/network/tasks/enqueue", CommunityTask{
		TaskID: "cpu-ver-1", Kind: TaskVerifierEval, ModelID: "zen-4b", ModelParamsB: 4.0, PayloadHash: "p1",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("HTTP enqueue verifier_eval: %d %s", rec.Code, rec.Body.String())
	}
	leaseRec := postJSON("/v1/network/tasks/lease", LeaseRequest{DeviceID: "dev-cpu", Now: day3Close})
	if leaseRec.Code != http.StatusOK {
		t.Fatalf("HTTP lease: %d %s", leaseRec.Code, leaseRec.Body.String())
	}
	var lease TaskLease
	_ = json.Unmarshal(leaseRec.Body.Bytes(), &lease)
	if lease.TaskID != "cpu-ver-1" || lease.Tier != Tier1CPU {
		t.Fatalf("unexpected HTTP lease: %+v", lease)
	}

	p := ReceiptPayload{
		LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
		DeviceID: "dev-cpu", EpochDate: lease.EpochDate, Nonce: lease.Nonce,
		OutputDigest: "dig1", VerifierPassed: true, VerifierPassRate: 1.0,
		FrobeniusNorm: 0.5, CosineSimilarity: 0.98, IssuedAt: day3Close.Add(time.Minute),
	}
	rcptID, sig, _ := SignReceipt(kpCPU.priv, p)
	subRec := postJSON("/v1/network/tasks/submit", SubmitReceiptRequest{
		ReceiptID: rcptID, Payload: p, Signature: sig, Now: day3Close.Add(time.Minute),
	})
	if subRec.Code != http.StatusOK {
		t.Fatalf("HTTP submit: %d %s", subRec.Code, subRec.Body.String())
	}

	// GET /v1/network/cohort returns accurate counts by tier & backend.
	req := httptest.NewRequest(http.MethodGet, "/v1/network/cohort?at="+day3Close.Format(time.RFC3339), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/network/cohort: %d %s", rec.Code, rec.Body.String())
	}
	var snap CohortSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode cohort snapshot: %v", err)
	}
	if snap.TotalNodes != 3 || snap.Qualifying != 1 || snap.ScheduledDPlus1 != 1 || snap.ActiveCredited != 1 || snap.CompletedTasks != 1 {
		t.Fatalf("unexpected cohort snapshot: %+v", snap)
	}
	if snap.ByTier[Tier0Edge].Qualifying != 1 || snap.ByTier[Tier1CPU].ScheduledDPlus1 != 1 || snap.ByTier[Tier3HighVRAM].ActiveCredited != 1 {
		t.Fatalf("unexpected ByTier breakdown: %+v", snap.ByTier)
	}
	if snap.ByBackend[BackendWGPU].Qualifying != 1 || snap.ByBackend[BackendCPU].ScheduledDPlus1 != 1 || snap.ByBackend[BackendCUDA].ActiveCredited != 1 {
		t.Fatalf("unexpected ByBackend breakdown: %+v", snap.ByBackend)
	}
}

func TestCommunitySubmitReceiptMLDSA65AndPoAISinkForwarding(t *testing.T) {
	day0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day2Mid := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	day3Close := time.Date(2026, 12, 23, 0, 0, 30, 0, time.UTC)

	prevSink := cloud.CurrentPoAIReceiptSink()
	gotCh := make(chan cloud.ComputeOpReceipt, 8)
	cloud.SetPoAIReceiptSink(func(_ context.Context, r cloud.ComputeOpReceipt) {
		gotCh <- r
	})
	t.Cleanup(func() { cloud.SetPoAIReceiptSink(prevSink) })

	t.Run("valid ml-dsa-65 community receipt accepted and forwarded to PoAI sink", func(t *testing.T) {
		sched := NewCommunityScheduler(CommunitySchedulerConfig{})
		kp := newTestKeypair(t)
		node := makeQualifiedCommunityNode(t, "dev-mldsa-ok", "bob", "acme", BackendCUDA, 48, 50, 1000, kp, day0, day3Close)
		if err := sched.RegisterNode(node); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}
		if err := sched.EnqueueTask(CommunityTask{
			TaskID: "lora-mldsa-01", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0,
			RequiredMemoryGB: 24, PayloadHash: "sha256-mldsa-01",
		}); err != nil {
			t.Fatalf("EnqueueTask: %v", err)
		}
		lease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-mldsa-ok", Backend: BackendCUDA, Now: day2Mid})
		if err != nil {
			t.Fatalf("LeaseTask: %v", err)
		}

		issuedAt := day2Mid.Add(2 * time.Minute)
		payload := ReceiptPayload{
			LeaseID:          lease.LeaseID,
			TaskID:           lease.TaskID,
			TaskKind:         lease.TaskKind,
			DeviceID:         lease.DeviceID,
			EpochDate:        lease.EpochDate,
			Nonce:            lease.Nonce,
			OutputDigest:     "digest-mldsa-ok",
			VerifierPassed:   true,
			VerifierPassRate: 1.0,
			FrobeniusNorm:    1.2,
			CosineSimilarity: 0.97,
			IssuedAt:         issuedAt,
		}
		rcptID, sig, err := SignReceipt(kp.priv, payload)
		if err != nil {
			t.Fatalf("SignReceipt: %v", err)
		}

		out, err := sched.SubmitReceipt(SubmitReceiptRequest{
			ReceiptID: rcptID,
			SigAlg:    ReceiptSigAlgMLDSA65,
			Payload:   payload,
			Signature: sig,
			Now:       issuedAt,
		})
		if err != nil {
			t.Fatalf("SubmitReceipt: %v", err)
		}
		if !out.Accepted || out.Slashed || out.ReceiptID != rcptID {
			t.Fatalf("expected accepted outcome, got %+v", out)
		}

		select {
		case forwarded := <-gotCh:
			if !forwarded.Verified || forwarded.SigAlg != ReceiptSigAlgMLDSA65 {
				t.Fatalf("forwarded receipt not verified ml-dsa-65: %+v", forwarded)
			}
			if forwarded.ReceiptID != rcptID || forwarded.Network != CommunityPoAINetwork {
				t.Fatalf("unexpected receipt_id/network: %+v", forwarded)
			}
			if forwarded.WorkloadID != lease.LeaseID || forwarded.Model != "lora_step:lora-mldsa-01" || forwarded.Nonce != lease.Nonce {
				t.Fatalf("unexpected workload/model/nonce: %+v", forwarded)
			}
			if forwarded.Org != "acme" || forwarded.Actor != "bob" || !strings.HasPrefix(forwarded.NodeID, "node-") {
				t.Fatalf("unexpected org/actor/node: %+v", forwarded)
			}
			if len(forwarded.PayloadSHA256) != 64 || len(forwarded.ModelHash) != 64 || forwarded.Epoch != 20261222 {
				t.Fatalf("unexpected digests/epoch: %+v", forwarded)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for verified community receipt in sdk PoAI sink")
		}
	})

	t.Run("unsupported sig_alg rejected fail-closed and never forwarded", func(t *testing.T) {
		sched := NewCommunityScheduler(CommunitySchedulerConfig{})
		kp := newTestKeypair(t)
		node := makeQualifiedCommunityNode(t, "dev-mldsa-alg", "carol", "acme", BackendCUDA, 48, 50, 1000, kp, day0, day3Close)
		_ = sched.RegisterNode(node)
		_ = sched.EnqueueTask(CommunityTask{
			TaskID: "lora-mldsa-alg", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, PayloadHash: "h-alg",
		})
		lease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-mldsa-alg", Now: day2Mid})
		if err != nil {
			t.Fatalf("LeaseTask: %v", err)
		}
		payload := ReceiptPayload{
			LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
			DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
			OutputDigest: "d", VerifierPassed: true, VerifierPassRate: 1.0,
			FrobeniusNorm: 1.0, CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
		}
		rcptID, sig, _ := SignReceipt(kp.priv, payload)
		out, err := sched.SubmitReceipt(SubmitReceiptRequest{
			ReceiptID: rcptID,
			SigAlg:    "ed25519",
			Payload:   payload,
			Signature: sig,
			Now:       day2Mid.Add(time.Minute),
		})
		if !errors.Is(err, ErrInvalidSignature) || out != nil {
			t.Fatalf("unsupported sig_alg: want ErrInvalidSignature, got out=%+v err=%v", out, err)
		}
		select {
		case extra := <-gotCh:
			t.Fatalf("rejected unsupported sig_alg must not forward to PoAI sink: %+v", extra)
		case <-time.After(150 * time.Millisecond):
		}
	})

	t.Run("forged or tampered ml-dsa-65 signature rejected fail-closed and never forwarded", func(t *testing.T) {
		sched := NewCommunityScheduler(CommunitySchedulerConfig{})
		kp := newTestKeypair(t)
		node := makeQualifiedCommunityNode(t, "dev-mldsa-bad", "mallory", "acme", BackendCUDA, 48, 50, 1000, kp, day0, day3Close)
		_ = sched.RegisterNode(node)
		_ = sched.EnqueueTask(CommunityTask{
			TaskID: "lora-mldsa-bad", Kind: TaskLoraStep, ModelID: "zen-35b-a3b", ModelParamsB: 35.0, PayloadHash: "h-bad",
		})
		lease, err := sched.LeaseTask(LeaseRequest{DeviceID: "dev-mldsa-bad", Now: day2Mid})
		if err != nil {
			t.Fatalf("LeaseTask: %v", err)
		}
		payload := ReceiptPayload{
			LeaseID: lease.LeaseID, TaskID: lease.TaskID, TaskKind: lease.TaskKind,
			DeviceID: lease.DeviceID, EpochDate: lease.EpochDate, Nonce: lease.Nonce,
			OutputDigest: "digest-original", VerifierPassed: true, VerifierPassRate: 1.0,
			FrobeniusNorm: 1.0, CosineSimilarity: 0.95, IssuedAt: day2Mid.Add(time.Minute),
		}
		rcptID, sig, err := SignReceipt(kp.priv, payload)
		if err != nil {
			t.Fatalf("SignReceipt: %v", err)
		}
		// Flip a byte in the ML-DSA-65 signature to forge/tamper it.
		sigRaw, err := base64.RawURLEncoding.DecodeString(sig)
		if err != nil {
			t.Fatalf("decode sig: %v", err)
		}
		sigRaw[0] ^= 0xff
		forgedSig := base64.RawURLEncoding.EncodeToString(sigRaw)

		out, err := sched.SubmitReceipt(SubmitReceiptRequest{
			ReceiptID: rcptID,
			SigAlg:    ReceiptSigAlgMLDSA65,
			Payload:   payload,
			Signature: forgedSig,
			Now:       day2Mid.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("SubmitReceipt forged sig returned error: %v", err)
		}
		if out.Accepted || !out.Slashed || out.SlashDecision == nil || out.SlashDecision.Reason != SlashReasonForgedSignature {
			t.Fatalf("forged ml-dsa-65 signature must be rejected and slashed, got %+v", out)
		}
		select {
		case extra := <-gotCh:
			t.Fatalf("forged ml-dsa-65 receipt must not forward to PoAI sink: %+v", extra)
		case <-time.After(150 * time.Millisecond):
		}
	})
}
