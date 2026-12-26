package network

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"hanzo.ai/cloud/apps/entitlement"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type communityKeypair struct {
	pubB64 string
	pub    *mldsa65.PublicKey
	priv   *mldsa65.PrivateKey
}

func newCommunityKeypair(t *testing.T) communityKeypair {
	t.Helper()
	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("mldsa65 keygen: %v", err)
	}
	pubB64, err := entitlement.EncodeMLDSA65PublicKey(pub)
	if err != nil {
		t.Fatalf("EncodeMLDSA65PublicKey: %v", err)
	}
	return communityKeypair{
		pubB64: pubB64,
		pub:    pub,
		priv:   priv,
	}
}

// mountCommunityApp mounts apps/network backed by a dedicated SQLite dataDir
// and controllable UTC clock, returning an explicit close func to simulate a
// full daemon/pod stop and restart against the same disk state.
func mountCommunityApp(t *testing.T, dir string, clk *meshClock) (*zip.App, func()) {
	t.Helper()
	t.Setenv(env.DataDirKey, dir)
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	b := cloud.NewBase(cloud.Deps{}, "network")
	st := newState(newClient(b.Log), b.Coord)
	st.mesh = cloud.NewOrgStore[*meshStore](b, "network", openMeshStore)
	if clk != nil {
		st.now = clk.Now
	} else {
		st.now = time.Now
	}
	st.community = newCommunityHolder(b.DataDir, b.Log, func() time.Time { return st.now().UTC() })
	var once sync.Once
	closeFn := func() {
		once.Do(func() {
			_ = st.community.Close()
			_ = st.mesh.CloseAll()
		})
	}
	t.Cleanup(closeFn)
	svc := &cloud.Service[state]{Base: b, State: st}
	routes(app, svc)
	return app, closeFn
}

func asSuper() meshCaller {
	return meshCaller{org: "admin", user: "admin/z", owner: "admin", super: true, orgAdmin: true}
}

func makeHeartbeatRange(deviceID string, start, end time.Time, step time.Duration) []CommunityHeartbeatSample {
	var out []CommunityHeartbeatSample
	for ts := start.UTC(); !ts.After(end.UTC()); ts = ts.Add(step) {
		out = append(out, CommunityHeartbeatSample{
			DeviceID:  deviceID,
			Timestamp: ts,
			OptedIn:   true,
			Idle:      true,
			Signed:    true,
		})
	}
	return out
}

func signCommunityReceipt(t *testing.T, priv *mldsa65.PrivateKey, p CommunityReceiptPayloadIn) (string, string) {
	t.Helper()
	id, sig, err := entitlement.SignReceipt(priv, entitlement.ReceiptPayload{
		LeaseID:          p.LeaseID,
		TaskID:           p.TaskID,
		TaskKind:         entitlement.TaskKind(p.TaskKind),
		DeviceID:         p.DeviceID,
		EpochDate:        p.EpochDate,
		Nonce:            p.Nonce,
		OutputDigest:     p.OutputDigest,
		VerifierPassed:   p.VerifierPassed,
		VerifierPassRate: p.VerifierPassRate,
		FrobeniusNorm:    p.FrobeniusNorm,
		CosineSimilarity: p.CosineSimilarity,
		IssuedAt:         p.IssuedAt,
	})
	if err != nil {
		t.Fatalf("SignReceipt: %v", err)
	}
	return id, sig
}

func sendHeartbeatChunks(t *testing.T, app *zip.App, who meshCaller, samples []CommunityHeartbeatSample) CommunityHeartbeatOut {
	t.Helper()
	var last CommunityHeartbeatOut
	const chunk = 1500
	for i := 0; i < len(samples); i += chunk {
		end := i + chunk
		if end > len(samples) {
			end = len(samples)
		}
		code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/heartbeat", who, CommunityHeartbeatBatchIn{
			Heartbeats: samples[i:end],
		})
		if code != http.StatusOK {
			t.Fatalf("POST /v1/network/nodes/heartbeat chunk %d = %d: %s", i, code, raw)
		}
		if err := json.Unmarshal(raw, &last); err != nil {
			t.Fatalf("decode heartbeat out: %v", err)
		}
	}
	return last
}

func TestCommunityAuthAndCrossOrgIsolation(t *testing.T) {
	dir := t.TempDir()
	clk := newMeshClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	app, _ := mountCommunityApp(t, dir, clk)

	kpA := newCommunityKeypair(t)
	kpB := newCommunityKeypair(t)

	// 1. Unauthenticated callers are rejected 401 across all community endpoints.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/v1/network/nodes/register", CommunityNodeRegisterIn{DeviceID: "d1", ShareScope: "network", PublicKey: kpA.pubB64, Backend: "metal", MemoryGB: 32}},
		{http.MethodPost, "/v1/network/nodes/heartbeat", CommunityHeartbeatBatchIn{}},
		{http.MethodPost, "/v1/network/tasks/enqueue", CommunityTaskEnqueueIn{TaskID: "t1", Kind: "verifier_eval", PayloadHash: "aaa"}},
		{http.MethodPost, "/v1/network/tasks/lease", CommunityTaskLeaseIn{DeviceID: "d1"}},
		{http.MethodPost, "/v1/network/tasks/submit", CommunityTaskSubmitIn{}},
		{http.MethodGet, "/v1/network/cohort", nil},
		{http.MethodGet, "/v1/network/settlements", nil},
	} {
		code, _ := meshReq(t, app, tc.method, tc.path, meshCaller{}, tc.body)
		if code != http.StatusUnauthorized {
			t.Errorf("anon %s %s = %d, want 401", tc.method, tc.path, code)
		}
	}

	// 2. share_scope != "network" and invalid Ed25519 key fail closed.
	code, _ := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID: "dev-priv", ShareScope: "private", PublicKey: kpA.pubB64, Backend: "metal", MemoryGB: 32,
	})
	if code != http.StatusForbidden {
		t.Fatalf("register share_scope=private = %d, want 403", code)
	}
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID: "dev-badkey", ShareScope: "network", PublicKey: "not-a-valid-ed25519-key", Backend: "metal", MemoryGB: 32,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("register bad ed25519 key = %d, want 400", code)
	}

	// 3. Non-super cannot register a node for another org.
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID: "dev-acme", OrgID: "globex", ShareScope: "network", PublicKey: kpA.pubB64, Backend: "metal", MemoryGB: 32,
	})
	if code != http.StatusForbidden {
		t.Fatalf("register cross-org OrgID = %d, want 403", code)
	}

	// 4. Org acme registers its own node (OrgID omitted -> bound to validated org "acme").
	code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID: "dev-acme", ShareScope: "network", PublicKey: kpA.pubB64, Backend: "metal", MemoryGB: 32,
		OptedIn: true, ConsentSigned: true, BaseComputeScore: 10, StakeAmount: 2000,
	})
	if code != http.StatusCreated {
		t.Fatalf("register dev-acme = %d: %s", code, raw)
	}
	var regView CommunityNodeView
	if err := json.Unmarshal(raw, &regView); err != nil {
		t.Fatalf("decode register view: %v", err)
	}
	if regView.OrgID != "acme" || regView.Tier != string(entitlement.Tier2GPU) || regView.ChainID != DefaultSettlementChainID {
		t.Fatalf("unexpected register view: %+v", regView)
	}

	// 5. Org globex cannot overwrite, heartbeat, lease, or submit for acme's node (403).
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("globex"), CommunityNodeRegisterIn{
		DeviceID: "dev-acme", ShareScope: "network", PublicKey: kpB.pubB64, Backend: "metal", MemoryGB: 32,
	})
	if code != http.StatusForbidden {
		t.Fatalf("globex takeover register = %d, want 403", code)
	}
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/nodes/heartbeat", asMember("globex"), CommunityHeartbeatBatchIn{
		Heartbeats: []CommunityHeartbeatSample{{DeviceID: "dev-acme", Timestamp: clk.Now(), OptedIn: true, Idle: true, Signed: true}},
	})
	if code != http.StatusForbidden {
		t.Fatalf("globex heartbeat acme node = %d, want 403", code)
	}
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", asMember("globex"), CommunityTaskLeaseIn{DeviceID: "dev-acme"})
	if code != http.StatusForbidden {
		t.Fatalf("globex lease acme node = %d, want 403", code)
	}
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/tasks/submit", asMember("globex"), CommunityTaskSubmitIn{
		Payload: CommunityReceiptPayloadIn{DeviceID: "dev-acme", LeaseID: "clse_1", TaskID: "t1", TaskKind: "verifier_eval", Nonce: "n1", IssuedAt: clk.Now()},
	})
	if code != http.StatusForbidden {
		t.Fatalf("globex submit acme node = %d, want 403", code)
	}

	// 6. Non-super cannot query another org's settlements (403).
	code, _ = meshReq(t, app, http.MethodGet, "/v1/network/settlements?org_id=acme", asMember("globex"), nil)
	if code != http.StatusForbidden {
		t.Fatalf("globex query acme settlements = %d, want 403", code)
	}

	// 7. Non-super (even orgAdmin) rejected 403 on tasks/enqueue and admin settlements/ack.
	for _, who := range []meshCaller{asMember("acme"), asOrgAdmin("acme")} {
		code, _ = meshReq(t, app, http.MethodPost, "/v1/network/tasks/enqueue", who, CommunityTaskEnqueueIn{
			TaskID: "t-unauth", Kind: "verifier_eval", ModelID: "zen-2b", ModelParamsB: 2, PayloadHash: "abc",
		})
		if code != http.StatusForbidden {
			t.Fatalf("non-super %s enqueue = %d, want 403", who.user, code)
		}
		code, _ = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", who, NetworkSettlementAckIn{
			SettlementID: "stl-0000000000000000",
			TxHash:       "0x" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		})
		if code != http.StatusForbidden {
			t.Fatalf("non-super %s ack = %d, want 403", who.user, code)
		}
	}

	// 8. SuperAdmin enqueue rejects shell/exec and blind_holdout tasks fail-closed (403).
	for _, bad := range []CommunityTaskEnqueueIn{
		{TaskID: "bad-shell", Kind: "shell", PayloadHash: "deadbeef"},
		{TaskID: "bad-exec", Kind: "exec", PayloadHash: "deadbeef"},
		{TaskID: "bad-holdout-kind", Kind: "blind_holdout", PayloadHash: "deadbeef"},
		{TaskID: "bad-holdout-flag", Kind: "verifier_eval", ModelID: "zen-35b", ModelParamsB: 35, BlindHoldout: true, PayloadHash: "deadbeef"},
	} {
		code, _ = meshReq(t, app, http.MethodPost, "/v1/network/tasks/enqueue", asSuper(), bad)
		if code != http.StatusForbidden {
			t.Fatalf("enqueue %s = %d, want 403", bad.TaskID, code)
		}
	}
}

func TestCommunityEndToEndLifecycleSettlementAndTierCaps(t *testing.T) {
	dir := t.TempDir()
	// Day 0 = 2026-03-01 00:00 UTC
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	clk := newMeshClock(t0)
	app, _ := mountCommunityApp(t, dir, clk)

	kpGPU := newCommunityKeypair(t)
	kpEdge := newCommunityKeypair(t)

	// Register Tier 2 GPU (32GB Metal) for org acme with stake=3000 -> concave log1p multiplier.
	code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID: "gpu-acme-1", ShareScope: "network", PublicKey: kpGPU.pubB64,
		Backend: "metal", MemoryGB: 32, OptedIn: true, ConsentSigned: true,
		BaseComputeScore: 10.0, StakeAmount: 3000.0, ChainID: DefaultSettlementChainID,
	})
	if code != http.StatusCreated {
		t.Fatalf("register gpu-acme-1 = %d: %s", code, raw)
	}

	// Register Tier 0 Edge (iPhone ios-metal 8GB) for org acme to verify 35B cap enforcement.
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), CommunityNodeRegisterIn{
		DeviceID: "iphone-acme-1", ShareScope: "network", PublicKey: kpEdge.pubB64,
		Backend: "ios-metal", MemoryGB: 8, OptedIn: true, ConsentSigned: true,
		BaseComputeScore: 2.0, StakeAmount: 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("register iphone-acme-1 = %d: %s", code, raw)
	}

	// Stage 1: 24h continuous >99% heartbeats ending at 2026-03-02 00:00 UTC -> qualified on Day 1,
	// locked for UTC D+1 (2026-03-03).
	tStage1End := t0.Add(24 * time.Hour)
	clk.Advance(24 * time.Hour)
	hbOut := sendHeartbeatChunks(t, app, asMember("acme"), makeHeartbeatRange("gpu-acme-1", t0, tStage1End, 60*time.Second))
	if len(hbOut.Evaluations) != 1 || hbOut.Evaluations[0].State != string(entitlement.EligibleNextDay) {
		t.Fatalf("after 24h expected eligible_next_day, got %+v", hbOut.Evaluations)
	}
	if hbOut.Evaluations[0].EarliestCohortDate != "2026-03-03" || hbOut.Evaluations[0].Zen8BetaUnlocked {
		t.Fatalf("expected D+1 2026-03-03 and zen8_beta_unlocked=false, got %+v", hbOut.Evaluations[0])
	}

	// SuperAdmin enqueues a 35B lora_step task (Tier 2+ only) and a 2B inference_shard task (Tier 0+ eligible).
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/enqueue", asSuper(), CommunityTaskEnqueueIn{
		TaskID: "task-35b-lora", Kind: "lora_step", ModelID: "zen-35b-a3b",
		ModelParamsB: 35.0, RequiredMemoryGB: 24, PayloadHash: "sha256:35b", Priority: 10,
	})
	if code != http.StatusCreated {
		t.Fatalf("enqueue task-35b-lora = %d: %s", code, raw)
	}

	// Mid-epoch pop-on MUST be refused 403 before UTC D+1 opens.
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", asMember("acme"), CommunityTaskLeaseIn{DeviceID: "gpu-acme-1"})
	if code != http.StatusForbidden {
		t.Fatalf("lease before UTC D+1 cohort open = %d, want 403", code)
	}

	// Advance into UTC D+1 (2026-03-03 12:00 UTC) with continuous heartbeats for both devices.
	tCohortMid := time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC)
	clk.Advance(tCohortMid.Sub(clk.Now()))
	sendHeartbeatChunks(t, app, asMember("acme"), makeHeartbeatRange("gpu-acme-1", tStage1End.Add(60*time.Second), tCohortMid, 60*time.Second))
	sendHeartbeatChunks(t, app, asMember("acme"), makeHeartbeatRange("iphone-acme-1", t0, tCohortMid, 60*time.Second))

	// Tier 0 Edge (iPhone 8GB) MUST NEVER receive the 35B task -> 404 ErrNoMatchingTask.
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", asMember("acme"), CommunityTaskLeaseIn{DeviceID: "iphone-acme-1"})
	if code != http.StatusNotFound {
		t.Fatalf("tier0_edge lease when only 35B task queued = %d, want 404", code)
	}

	// Tier 2 GPU leases the 35B lora_step task.
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", asMember("acme"), CommunityTaskLeaseIn{DeviceID: "gpu-acme-1"})
	if code != http.StatusOK {
		t.Fatalf("tier2_gpu lease = %d: %s", code, raw)
	}
	var lease1 CommunityTaskLeaseView
	if err := json.Unmarshal(raw, &lease1); err != nil {
		t.Fatalf("decode lease1: %v", err)
	}
	if lease1.TaskID != "task-35b-lora" || lease1.EpochDate != "2026-03-03" || lease1.Nonce == "" {
		t.Fatalf("unexpected lease1: %+v", lease1)
	}

	// Submit valid Ed25519 hanzo-community-receipt/1 work receipt during committed epoch 2026-03-03.
	payload1 := CommunityReceiptPayloadIn{
		LeaseID:          lease1.LeaseID,
		TaskID:           lease1.TaskID,
		TaskKind:         lease1.TaskKind,
		DeviceID:         lease1.DeviceID,
		EpochDate:        lease1.EpochDate,
		Nonce:            lease1.Nonce,
		OutputDigest:     "sha256:out1",
		VerifierPassed:   true,
		VerifierPassRate: 0.99,
		FrobeniusNorm:    1.25,
		CosineSimilarity: 0.92,
		IssuedAt:         clk.Now(),
	}
	rcptID1, sig1 := signCommunityReceipt(t, kpGPU.priv, payload1)
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/submit", asMember("acme"), CommunityTaskSubmitIn{
		ReceiptID: rcptID1, Payload: payload1, Signature: sig1,
	})
	if code != http.StatusOK {
		t.Fatalf("submit receipt1 = %d: %s", code, raw)
	}
	var sub1 CommunityTaskSubmitOut
	if err := json.Unmarshal(raw, &sub1); err != nil {
		t.Fatalf("decode sub1: %v", err)
	}
	if !sub1.Accepted || sub1.Slashed || sub1.ReceiptID != rcptID1 || len(sub1.ReceiptSHA256) != 64 {
		t.Fatalf("unexpected sub1: %+v", sub1)
	}
	if sub1.Evaluation.State != string(entitlement.CommittedEpoch) || sub1.Zen8BetaUnlocked {
		t.Fatalf("mid-epoch should remain committed_epoch & locked, got %+v", sub1)
	}

	// Complete the full 24h committed epoch (advance to 2026-03-04 00:00:30 UTC at 100% >99% availability).
	tEpochClose := time.Date(2026, 3, 4, 0, 0, 30, 0, time.UTC)
	clk.Advance(tEpochClose.Sub(clk.Now()))
	closeOut := sendHeartbeatChunks(t, app, asMember("acme"), makeHeartbeatRange("gpu-acme-1", tCohortMid.Add(60*time.Second), tEpochClose, 60*time.Second))
	if len(closeOut.Evaluations) != 1 || closeOut.Evaluations[0].State != string(entitlement.ActiveCredited) || !closeOut.Evaluations[0].Zen8BetaUnlocked {
		t.Fatalf("expected active_credited + zen8_beta_unlocked after 48h, got %+v", closeOut.Evaluations)
	}
	if len(closeOut.Settlements) != 1 {
		t.Fatalf("expected 1 emitted epoch_credit settlement on epoch close, got %d", len(closeOut.Settlements))
	}
	stl1 := closeOut.Settlements[0]
	wantSI := entitlement.ComputeSIWeight(10.0, 1.0, 3000.0)
	wantMult := entitlement.StakeMultiplier(3000.0)
	if stl1.Kind != SettlementKindEpochCredit || stl1.Status != SettlementStatusPending || stl1.ChainID != DefaultSettlementChainID {
		t.Fatalf("unexpected settlement1 metadata: %+v", stl1)
	}
	if math.Abs(stl1.SICredit-wantSI) > 1e-6 || math.Abs(stl1.StakeMultiplier-wantMult) > 1e-6 {
		t.Fatalf("settlement1 SI/mult = (%f, %f), want (%f, %f)", stl1.SICredit, stl1.StakeMultiplier, wantSI, wantMult)
	}
	if len(stl1.ReceiptSHA256) != 64 || stl1.ReceiptID != rcptID1 {
		t.Fatalf("settlement1 receipt linkage invalid: %+v", stl1)
	}

	// Enqueue a second task and submit while already ActiveCredited -> submit itself immediately
	// unlocks zen8-beta and enqueues a new epoch_credit settlement (on Lux chain 96369).
	code, _ = meshReq(t, app, http.MethodPost, "/v1/network/tasks/enqueue", asSuper(), CommunityTaskEnqueueIn{
		TaskID: "task-35b-eval-2", Kind: "verifier_eval", ModelID: "zen-35b-a3b",
		ModelParamsB: 35.0, RequiredMemoryGB: 24, PayloadHash: "sha256:eval2", Priority: 5,
	})
	if code != http.StatusCreated {
		t.Fatalf("enqueue task-35b-eval-2 = %d", code)
	}
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", asMember("acme"), CommunityTaskLeaseIn{DeviceID: "gpu-acme-1"})
	if code != http.StatusOK {
		t.Fatalf("lease2 = %d: %s", code, raw)
	}
	var lease2 CommunityTaskLeaseView
	_ = json.Unmarshal(raw, &lease2)
	payload2 := CommunityReceiptPayloadIn{
		LeaseID: lease2.LeaseID, TaskID: lease2.TaskID, TaskKind: lease2.TaskKind,
		DeviceID: lease2.DeviceID, EpochDate: lease2.EpochDate, Nonce: lease2.Nonce,
		OutputDigest: "sha256:out2", VerifierPassed: true, VerifierPassRate: 1.0,
		FrobeniusNorm: 0.9, CosineSimilarity: 0.95, IssuedAt: clk.Now(),
	}
	rcptID2, sig2 := signCommunityReceipt(t, kpGPU.priv, payload2)
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/submit", asMember("acme"), CommunityTaskSubmitIn{
		ReceiptID: rcptID2, Payload: payload2, Signature: sig2, ChainID: LuxSettlementChainID,
	})
	if code != http.StatusOK {
		t.Fatalf("submit2 = %d: %s", code, raw)
	}
	var sub2 CommunityTaskSubmitOut
	_ = json.Unmarshal(raw, &sub2)
	if !sub2.Accepted || !sub2.Zen8BetaUnlocked || sub2.Settlement == nil || sub2.Settlement.ChainID != LuxSettlementChainID {
		t.Fatalf("expected active submit2 settlement on chain 96369, got %+v", sub2)
	}

	// GET /v1/network/cohort reflects live nodes, tiers, and completed tasks.
	code, raw = meshReq(t, app, http.MethodGet, "/v1/network/cohort", asMember("acme"), nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/network/cohort = %d: %s", code, raw)
	}
	var cohort CommunityCohortView
	_ = json.Unmarshal(raw, &cohort)
	if cohort.TotalNodes != 2 || cohort.ActiveCredited != 1 || cohort.CompletedTasks != 2 || cohort.PendingTasks != 0 {
		t.Fatalf("unexpected cohort snapshot: %+v", cohort)
	}
	if cohort.ByTier[string(entitlement.Tier2GPU)].ActiveCredited != 1 || cohort.ByTier[string(entitlement.Tier0Edge)].Total != 1 {
		t.Fatalf("unexpected cohort by_tier: %+v", cohort.ByTier)
	}

	// GET /v1/network/settlements returns acme's 2 pending records, and globex sees 0.
	code, raw = meshReq(t, app, http.MethodGet, "/v1/network/settlements", asMember("acme"), nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/network/settlements (acme) = %d: %s", code, raw)
	}
	var stlList NetworkSettlementList
	_ = json.Unmarshal(raw, &stlList)
	if len(stlList.Settlements) != 2 {
		t.Fatalf("acme expected 2 settlements, got %d", len(stlList.Settlements))
	}
	code, raw = meshReq(t, app, http.MethodGet, "/v1/network/settlements", asMember("globex"), nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/network/settlements (globex) = %d: %s", code, raw)
	}
	var globexList NetworkSettlementList
	_ = json.Unmarshal(raw, &globexList)
	if len(globexList.Settlements) != 0 {
		t.Fatalf("globex expected 0 settlements, got %d", len(globexList.Settlements))
	}

	// POST /v1/admin/network/settlements/ack:
	// - fail-closed on malformed tx_hash or finality_proof
	// - bare unconfirmed tx_hash (finalized_block=0 or missing finality_proof) remains PENDING (never settled!)
	// - verified finality (finalized_block > 0 + valid finality_proof) transitions to SETTLED
	// - idempotent on matching finality, 409 Conflict on mismatch
	for _, badHash := range []string{"", "0x1234", "not-hex", "0x" + "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"} {
		code, _ = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", asSuper(), NetworkSettlementAckIn{
			SettlementID: stl1.SettlementID, TxHash: badHash,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("ack malformed tx_hash %q = %d, want 400", badHash, code)
		}
	}
	txHash1 := "0xABCDEF0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	finalityProof1 := "0x9999888877776666555544443333222211110000aaaabbbbccccddddeeeeffff"

	// Bare unconfirmed tx_hash MUST stay pending (SettledAt == nil, FinalizedBlock == 0).
	code, raw = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", asSuper(), NetworkSettlementAckIn{
		SettlementID: stl1.SettlementID, TxHash: txHash1,
	})
	if code != http.StatusOK {
		t.Fatalf("ack bare tx_hash = %d: %s", code, raw)
	}
	var pendingAck NetworkSettlementView
	_ = json.Unmarshal(raw, &pendingAck)
	if pendingAck.Status != SettlementStatusPending || pendingAck.SettledAt != nil || pendingAck.FinalizedBlock != 0 ||
		pendingAck.TxHash != "0xabcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789" {
		t.Fatalf("bare unconfirmed tx_hash must remain pending, got %+v", pendingAck)
	}

	// Malformed finality_proof fails closed with 400.
	code, _ = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", asSuper(), NetworkSettlementAckIn{
		SettlementID: stl1.SettlementID, TxHash: txHash1, FinalizedBlock: 10042, FinalityProof: "not-a-proof",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("ack malformed finality_proof = %d, want 400", code)
	}

	// Confirmed finality (FinalizedBlock > 0 + valid FinalityProof) transitions to settled.
	code, raw = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", asSuper(), NetworkSettlementAckIn{
		SettlementID: stl1.SettlementID, TxHash: txHash1, FinalizedBlock: 10042, FinalityProof: finalityProof1,
	})
	if code != http.StatusOK {
		t.Fatalf("ack finalized settlement1 = %d: %s", code, raw)
	}
	var acked NetworkSettlementView
	_ = json.Unmarshal(raw, &acked)
	if acked.Status != SettlementStatusSettled ||
		acked.TxHash != "0xabcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789" ||
		acked.FinalizedBlock != 10042 || acked.FinalityProof != finalityProof1 || acked.SettledAt == nil {
		t.Fatalf("unexpected acked view: %+v", acked)
	}
	// Idempotent replay with same tx_hash + finality returns 200.
	code, _ = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", asSuper(), NetworkSettlementAckIn{
		SettlementID: stl1.SettlementID, TxHash: txHash1, FinalizedBlock: 10042, FinalityProof: finalityProof1,
	})
	if code != http.StatusOK {
		t.Fatalf("idempotent ack = %d, want 200", code)
	}
	// Conflicting tx_hash returns 409 Conflict.
	code, _ = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", asSuper(), NetworkSettlementAckIn{
		SettlementID: stl1.SettlementID, TxHash: "0x1111111111111111111111111111111111111111111111111111111111111111",
		FinalizedBlock: 10042, FinalityProof: finalityProof1,
	})
	if code != http.StatusConflict {
		t.Fatalf("conflicting tx_hash ack = %d, want 409", code)
	}
	// Conflicting finality block returns 409 Conflict.
	code, _ = meshReq(t, app, http.MethodPost, "/v1/admin/network/settlements/ack", asSuper(), NetworkSettlementAckIn{
		SettlementID: stl1.SettlementID, TxHash: txHash1, FinalizedBlock: 99999, FinalityProof: finalityProof1,
	})
	if code != http.StatusConflict {
		t.Fatalf("conflicting finalized_block ack = %d, want 409", code)
	}
}

func TestCommunityByzantineSlashAndRestartDurability(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	clk := newMeshClock(t0)

	// ── Boot 1: register honest node + malicious node, qualify, submit, slash, hold active lease ──
	app1, close1 := mountCommunityApp(t, dir, clk)

	kpHonest := newCommunityKeypair(t)
	kpEvil := newCommunityKeypair(t)
	kpAttacker := newCommunityKeypair(t)

	for _, reg := range []struct {
		who meshCaller
		in  CommunityNodeRegisterIn
	}{
		{
			who: asMember("acme"),
			in: CommunityNodeRegisterIn{
				DeviceID: "honest-1", ShareScope: "network", PublicKey: kpHonest.pubB64,
				Backend: "cuda", MemoryGB: 48, OptedIn: true, ConsentSigned: true,
				BaseComputeScore: 12.0, StakeAmount: 5000.0,
			},
		},
		{
			who: asMember("globex"),
			in: CommunityNodeRegisterIn{
				DeviceID: "evil-1", ShareScope: "network", PublicKey: kpEvil.pubB64,
				Backend: "cuda", MemoryGB: 48, OptedIn: true, ConsentSigned: true,
				BaseComputeScore: 12.0, StakeAmount: 4000.0,
			},
		},
	} {
		code, raw := meshReq(t, app1, http.MethodPost, "/v1/network/nodes/register", reg.who, reg.in)
		if code != http.StatusCreated {
			t.Fatalf("register %s = %d: %s", reg.in.DeviceID, code, raw)
		}
	}

	// Qualify both nodes through full 48h+ so they are inside UTC D+1 committed epoch (2026-04-03).
	tEpoch := time.Date(2026, 4, 3, 6, 0, 0, 0, time.UTC)
	clk.Advance(tEpoch.Sub(clk.Now()))
	sendHeartbeatChunks(t, app1, asMember("acme"), makeHeartbeatRange("honest-1", t0, tEpoch, 60*time.Second))
	sendHeartbeatChunks(t, app1, asMember("globex"), makeHeartbeatRange("evil-1", t0, tEpoch, 60*time.Second))

	// Enqueue 3 tasks: task-1 (completed before restart), task-2 (slashed before restart, released),
	// task-3 (leased before restart, submitted AFTER restart!).
	for i, tid := range []string{"task-1", "task-2", "task-3"} {
		code, raw := meshReq(t, app1, http.MethodPost, "/v1/network/tasks/enqueue", asSuper(), CommunityTaskEnqueueIn{
			TaskID: tid, Kind: "verifier_eval", ModelID: "zen-35b-a3b",
			ModelParamsB: 35.0, RequiredMemoryGB: 24, PayloadHash: "sha256:" + tid, Priority: 10 - i,
		})
		if code != http.StatusCreated {
			t.Fatalf("enqueue %s = %d: %s", tid, code, raw)
		}
	}

	// Honest node leases and completes task-1 (consumes nonce1).
	code, raw := meshReq(t, app1, http.MethodPost, "/v1/network/tasks/lease", asMember("acme"), CommunityTaskLeaseIn{DeviceID: "honest-1"})
	if code != http.StatusOK {
		t.Fatalf("lease task-1 = %d: %s", code, raw)
	}
	var lease1 CommunityTaskLeaseView
	_ = json.Unmarshal(raw, &lease1)

	p1 := CommunityReceiptPayloadIn{
		LeaseID: lease1.LeaseID, TaskID: lease1.TaskID, TaskKind: lease1.TaskKind,
		DeviceID: lease1.DeviceID, EpochDate: lease1.EpochDate, Nonce: lease1.Nonce,
		OutputDigest: "sha256:honest1", VerifierPassed: true, VerifierPassRate: 1.0,
		FrobeniusNorm: 1.1, CosineSimilarity: 0.94, IssuedAt: clk.Now(),
	}
	rcpt1, sig1 := signCommunityReceipt(t, kpHonest.priv, p1)
	code, raw = meshReq(t, app1, http.MethodPost, "/v1/network/tasks/submit", asMember("acme"), CommunityTaskSubmitIn{
		ReceiptID: rcpt1, Payload: p1, Signature: sig1,
	})
	if code != http.StatusOK {
		t.Fatalf("submit task-1 = %d: %s", code, raw)
	}

	// Evil node leases task-2 and submits a FORGED Ed25519 signature (signed by wrong key) -> 25% fraud slash!
	code, raw = meshReq(t, app1, http.MethodPost, "/v1/network/tasks/lease", asMember("globex"), CommunityTaskLeaseIn{DeviceID: "evil-1"})
	if code != http.StatusOK {
		t.Fatalf("lease task-2 = %d: %s", code, raw)
	}
	var leaseEvil CommunityTaskLeaseView
	_ = json.Unmarshal(raw, &leaseEvil)
	pEvil := CommunityReceiptPayloadIn{
		LeaseID: leaseEvil.LeaseID, TaskID: leaseEvil.TaskID, TaskKind: leaseEvil.TaskKind,
		DeviceID: leaseEvil.DeviceID, EpochDate: leaseEvil.EpochDate, Nonce: leaseEvil.Nonce,
		OutputDigest: "sha256:forged", VerifierPassed: true, VerifierPassRate: 1.0,
		FrobeniusNorm: 1.0, CosineSimilarity: 0.95, IssuedAt: clk.Now(),
	}
	rcptEvil, badSig := signCommunityReceipt(t, kpAttacker.priv, pEvil)
	code, raw = meshReq(t, app1, http.MethodPost, "/v1/network/tasks/submit", asMember("globex"), CommunityTaskSubmitIn{
		ReceiptID: rcptEvil, Payload: pEvil, Signature: badSig,
	})
	if code != http.StatusOK {
		t.Fatalf("submit forged receipt = %d: %s", code, raw)
	}
	var evilOut CommunityTaskSubmitOut
	_ = json.Unmarshal(raw, &evilOut)
	if evilOut.Accepted || !evilOut.Slashed || evilOut.SlashDecision == nil || evilOut.SlashDecision.SlashBPS != entitlement.Zen8SlashBpsFraud {
		t.Fatalf("expected 2500 bps fraud slash, got %+v", evilOut)
	}
	if evilOut.Settlement == nil || evilOut.Settlement.Kind != SettlementKindSlash || evilOut.Settlement.SlashBPS != 2500 || evilOut.Settlement.SlashedAmount != 1000.0 || len(evilOut.Settlement.FaultProofSHA256) != 64 {
		t.Fatalf("expected persistent 25%% slash settlement (1000 of 4000) with 64-hex fault_proof_sha256, got %+v", evilOut.Settlement)
	}

	// Honest node leases the next task (task-2, released when evil-1 was slashed!) BEFORE restart.
	code, raw = meshReq(t, app1, http.MethodPost, "/v1/network/tasks/lease", asMember("acme"), CommunityTaskLeaseIn{DeviceID: "honest-1"})
	if code != http.StatusOK {
		t.Fatalf("honest lease before restart = %d: %s", code, raw)
	}
	var leaseAcrossRestart CommunityTaskLeaseView
	_ = json.Unmarshal(raw, &leaseAcrossRestart)
	if leaseAcrossRestart.TaskID != "task-2" {
		t.Fatalf("expected released task-2, got %s", leaseAcrossRestart.TaskID)
	}

	// Simulate full daemon/pod shutdown!
	close1()

	// ── Boot 2: reopen brand-new app & SQL store from same dataDir ──
	clk.Advance(30 * time.Second)
	app2, close2 := mountCommunityApp(t, dir, clk)
	defer close2()

	// 1. Slashed evil-1 state survived restart -> lease still refused 403.
	code, _ = meshReq(t, app2, http.MethodPost, "/v1/network/tasks/lease", asMember("globex"), CommunityTaskLeaseIn{DeviceID: "evil-1"})
	if code != http.StatusForbidden {
		t.Fatalf("slashed evil-1 lease after restart = %d, want 403", code)
	}

	// 2. Slash settlement outbox survived restart; SuperAdmin sees it across orgs and globex sees it for globex.
	code, raw = meshReq(t, app2, http.MethodGet, "/v1/network/settlements", asMember("globex"), nil)
	if code != http.StatusOK {
		t.Fatalf("globex settlements after restart = %d: %s", code, raw)
	}
	var globexStl NetworkSettlementList
	_ = json.Unmarshal(raw, &globexStl)
	if len(globexStl.Settlements) != 1 || globexStl.Settlements[0].SettlementID != evilOut.Settlement.SettlementID || globexStl.Settlements[0].SlashBPS != 2500 {
		t.Fatalf("globex slash settlement did not survive restart: %+v", globexStl)
	}
	code, raw = meshReq(t, app2, http.MethodGet, "/v1/network/settlements?kind=slash", asSuper(), nil)
	if code != http.StatusOK {
		t.Fatalf("super settlements after restart = %d: %s", code, raw)
	}
	var superSlash NetworkSettlementList
	_ = json.Unmarshal(raw, &superSlash)
	if len(superSlash.Settlements) != 1 {
		t.Fatalf("super expected 1 slash settlement after restart, got %d", len(superSlash.Settlements))
	}

	// 3. Active lease from before restart survived and accepts a valid signed receipt after restart!
	p2 := CommunityReceiptPayloadIn{
		LeaseID: leaseAcrossRestart.LeaseID, TaskID: leaseAcrossRestart.TaskID, TaskKind: leaseAcrossRestart.TaskKind,
		DeviceID: leaseAcrossRestart.DeviceID, EpochDate: leaseAcrossRestart.EpochDate, Nonce: leaseAcrossRestart.Nonce,
		OutputDigest: "sha256:honest2", VerifierPassed: true, VerifierPassRate: 0.98,
		FrobeniusNorm: 1.5, CosineSimilarity: 0.91, IssuedAt: clk.Now(),
	}
	rcpt2, sig2 := signCommunityReceipt(t, kpHonest.priv, p2)
	code, raw = meshReq(t, app2, http.MethodPost, "/v1/network/tasks/submit", asMember("acme"), CommunityTaskSubmitIn{
		ReceiptID: rcpt2, Payload: p2, Signature: sig2,
	})
	if code != http.StatusOK {
		t.Fatalf("submit active lease after restart = %d: %s", code, raw)
	}
	var subAfterRestart CommunityTaskSubmitOut
	_ = json.Unmarshal(raw, &subAfterRestart)
	if !subAfterRestart.Accepted || subAfterRestart.Slashed {
		t.Fatalf("expected accepted receipt after restart, got %+v", subAfterRestart)
	}

	// 4. Cohort summary after restart preserves nodes, completed tasks, pending task-3, and slash count.
	code, raw = meshReq(t, app2, http.MethodGet, "/v1/network/cohort", asSuper(), nil)
	if code != http.StatusOK {
		t.Fatalf("cohort after restart = %d: %s", code, raw)
	}
	var cohort2 CommunityCohortView
	_ = json.Unmarshal(raw, &cohort2)
	if cohort2.TotalNodes != 2 || cohort2.Slashed != 1 || cohort2.CompletedTasks != 2 || cohort2.PendingTasks != 1 || cohort2.SlashEvents != 1 {
		t.Fatalf("unexpected cohort after restart: %+v", cohort2)
	}

	// 5. Consumed replay nonce from BEFORE restart (lease1.Nonce) survives restart and triggers
	// a 25% replay_fraud slash if replayed!
	code, raw = meshReq(t, app2, http.MethodPost, "/v1/network/tasks/submit", asMember("acme"), CommunityTaskSubmitIn{
		ReceiptID: rcpt1, Payload: p1, Signature: sig1,
	})
	if code != http.StatusOK {
		t.Fatalf("replay nonce submit after restart = %d: %s", code, raw)
	}
	var replayOut CommunityTaskSubmitOut
	_ = json.Unmarshal(raw, &replayOut)
	if replayOut.Accepted || !replayOut.Slashed || replayOut.SlashDecision == nil ||
		replayOut.SlashDecision.Reason != string(entitlement.SlashReasonReplayFraud) ||
		replayOut.SlashDecision.SlashBPS != entitlement.Zen8SlashBpsFraud {
		t.Fatalf("expected replay_fraud 2500 bps slash after restart, got %+v", replayOut)
	}
	if replayOut.Settlement == nil || replayOut.Settlement.Kind != SettlementKindSlash || replayOut.Settlement.SlashReason != string(entitlement.SlashReasonReplayFraud) {
		t.Fatalf("expected persisted replay_fraud slash settlement, got %+v", replayOut.Settlement)
	}
}

func TestCommunityNormTamperingSlashAndAntiWhaleForfeit(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	clk := newMeshClock(t0)
	app, _ := mountCommunityApp(t, dir, clk)

	kpTamper := newCommunityKeypair(t)
	kpWhale := newCommunityKeypair(t)

	// Register tampering node (stake=2000) and whale node (stake=1_000_000).
	for _, in := range []CommunityNodeRegisterIn{
		{
			DeviceID: "tamper-1", ShareScope: "network", PublicKey: kpTamper.pubB64,
			Backend: "metal", MemoryGB: 32, OptedIn: true, ConsentSigned: true,
			BaseComputeScore: 5.0, StakeAmount: 2000.0,
		},
		{
			DeviceID: "whale-1", ShareScope: "network", PublicKey: kpWhale.pubB64,
			Backend: "metal", MemoryGB: 32, OptedIn: true, ConsentSigned: true,
			BaseComputeScore: 5.0, StakeAmount: 1_000_000.0,
		},
	} {
		code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asMember("acme"), in)
		if code != http.StatusCreated {
			t.Fatalf("register %s = %d: %s", in.DeviceID, code, raw)
		}
	}

	// Qualify both through Stage 1 (Day 0 -> Day 1) and into UTC D+1 (2026-05-03 06:00).
	tEpochMid := time.Date(2026, 5, 3, 6, 0, 0, 0, time.UTC)
	clk.Advance(tEpochMid.Sub(clk.Now()))
	sendHeartbeatChunks(t, app, asMember("acme"), makeHeartbeatRange("tamper-1", t0, tEpochMid, 60*time.Second))
	sendHeartbeatChunks(t, app, asMember("acme"), makeHeartbeatRange("whale-1", t0, tEpochMid, 60*time.Second))

	// Enqueue task and lease on tamper-1, then submit Frobenius norm exceeding cap (10% slash = 1000 bps).
	code, _ := meshReq(t, app, http.MethodPost, "/v1/network/tasks/enqueue", asSuper(), CommunityTaskEnqueueIn{
		TaskID: "task-tamper", Kind: "lora_step", ModelID: "zen-35b-a3b",
		ModelParamsB: 35.0, RequiredMemoryGB: 24, PayloadHash: "sha256:tamper", MaxFrobeniusNorm: 5.0,
	})
	if code != http.StatusCreated {
		t.Fatalf("enqueue task-tamper = %d", code)
	}
	code, raw := meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", asMember("acme"), CommunityTaskLeaseIn{DeviceID: "tamper-1"})
	if code != http.StatusOK {
		t.Fatalf("lease tamper-1 = %d: %s", code, raw)
	}
	var lTamper CommunityTaskLeaseView
	_ = json.Unmarshal(raw, &lTamper)
	pTamper := CommunityReceiptPayloadIn{
		LeaseID: lTamper.LeaseID, TaskID: lTamper.TaskID, TaskKind: lTamper.TaskKind,
		DeviceID: lTamper.DeviceID, EpochDate: lTamper.EpochDate, Nonce: lTamper.Nonce,
		OutputDigest: "sha256:poison", VerifierPassed: true, VerifierPassRate: 1.0,
		FrobeniusNorm: 25.0, CosineSimilarity: 0.90, IssuedAt: clk.Now(),
	}
	rID, sig := signCommunityReceipt(t, kpTamper.priv, pTamper)
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/submit", asMember("acme"), CommunityTaskSubmitIn{
		ReceiptID: rID, Payload: pTamper, Signature: sig,
	})
	if code != http.StatusOK {
		t.Fatalf("submit tamper-1 = %d: %s", code, raw)
	}
	var outTamper CommunityTaskSubmitOut
	_ = json.Unmarshal(raw, &outTamper)
	if outTamper.Accepted || !outTamper.Slashed || outTamper.SlashDecision == nil ||
		outTamper.SlashDecision.SlashBPS != entitlement.Zen8SlashBpsTampering ||
		outTamper.Settlement == nil || outTamper.Settlement.SlashBPS != 1000 || outTamper.Settlement.SlashedAmount != 200.0 {
		t.Fatalf("expected 1000 bps (10%% = 200) norm tampering slash settlement, got %+v", outTamper)
	}

	// Whale node drops offline for 20 minutes during committed epoch 2026-05-03 (<=99% availability)
	// and never earns SI credit or epoch_credit settlement despite 1,000,000 stake.
	tWhaleDrop := tEpochMid.Add(20 * time.Minute)
	tEpochClose := time.Date(2026, 5, 4, 0, 0, 30, 0, time.UTC)
	clk.Advance(tEpochClose.Sub(clk.Now()))
	whaleOut := sendHeartbeatChunks(t, app, asMember("acme"), makeHeartbeatRange("whale-1", tWhaleDrop, tEpochClose, 60*time.Second))
	if len(whaleOut.Evaluations) != 1 || whaleOut.Evaluations[0].State != string(entitlement.EpochForfeited) ||
		whaleOut.Evaluations[0].CreditEarned != 0 || whaleOut.Evaluations[0].Zen8BetaUnlocked {
		t.Fatalf("expected whale epoch_forfeited with 0 credit, got %+v", whaleOut.Evaluations)
	}
	if len(whaleOut.Settlements) != 0 {
		t.Fatalf("forfeited whale must emit 0 settlements, got %d", len(whaleOut.Settlements))
	}
}

// TestSettlementIdempotentReceiptIDsAndFaultProofRequired proves:
// 1. Duplicate (kind, receipt_id) settlements are structurally idempotent even under a different settlement_id.
// 2. Conflicting receipt_sha256 for the same receipt_id fails closed with conflict.
// 3. Slash settlements without a cryptographic fault_proof_sha256 fail closed.
func TestSettlementIdempotentReceiptIDsAndFaultProofRequired(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	holder := newCommunityHolder(t.TempDir(), luxlog.New("test"), func() time.Time { return now })
	t.Cleanup(func() { _ = holder.Close() })
	st, err := holder.Get()
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	ctx := context.Background()
	tx, err := st.d.BeginWrite(ctx, st.db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Slash without FaultProofSHA256 MUST fail closed.
	_, _, err = insertSettlementTx(ctx, tx, SettlementRecord{
		SettlementID: "stl-bad-slash", Kind: SettlementKindSlash, OrgID: "acme",
		DeviceID: "dev-1", ChainID: DefaultSettlementChainID, SlashBPS: 2500,
		ReceiptID: "rcpt-aaaaaaaaaaaaaaaa", ReceiptSHA256: "aaaa", Status: SettlementStatusPending, CreatedAt: now,
	})
	if !errors.Is(err, errMissingFaultProof) {
		t.Fatalf("slash without fault proof = %v, want errMissingFaultProof", err)
	}

	// 2. Insert epoch_credit settlement for rcpt-1111111111111111.
	first, inserted, err := insertSettlementTx(ctx, tx, SettlementRecord{
		SettlementID: "stl-credit-1", Kind: SettlementKindEpochCredit, OrgID: "acme",
		DeviceID: "dev-1", ChainID: DefaultSettlementChainID, SICredit: 12.5,
		ReceiptID: "rcpt-1111111111111111", ReceiptSHA256: "1111111111111111111111111111111111111111111111111111111111111111",
		Status: SettlementStatusPending, CreatedAt: now,
	})
	if err != nil || !inserted {
		t.Fatalf("first insert = (%+v, %v, %v)", first, inserted, err)
	}

	// 3. Re-inserting same receipt_id under a different settlement_id returns existing idempotently.
	dup, inserted2, err := insertSettlementTx(ctx, tx, SettlementRecord{
		SettlementID: "stl-credit-2-dup", Kind: SettlementKindEpochCredit, OrgID: "acme",
		DeviceID: "dev-1", ChainID: DefaultSettlementChainID, SICredit: 12.5,
		ReceiptID: "rcpt-1111111111111111", ReceiptSHA256: "1111111111111111111111111111111111111111111111111111111111111111",
		Status: SettlementStatusPending, CreatedAt: now,
	})
	if err != nil || inserted2 || dup.SettlementID != first.SettlementID {
		t.Fatalf("duplicate receipt_id must be idempotent: got (%+v, %v, %v)", dup, inserted2, err)
	}

	// 4. Conflicting receipt_sha256 for the same receipt_id fails closed.
	_, _, err = insertSettlementTx(ctx, tx, SettlementRecord{
		SettlementID: "stl-credit-3-conflict", Kind: SettlementKindEpochCredit, OrgID: "acme",
		DeviceID: "dev-1", ChainID: DefaultSettlementChainID, SICredit: 12.5,
		ReceiptID: "rcpt-1111111111111111", ReceiptSHA256: "2222222222222222222222222222222222222222222222222222222222222222",
		Status: SettlementStatusPending, CreatedAt: now,
	})
	if !errors.Is(err, errSettlementConflict) {
		t.Fatalf("conflicting receipt digest = %v, want errSettlementConflict", err)
	}
}
