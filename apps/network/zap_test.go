// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package network

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/coder/websocket"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/apps/entitlement"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/zap"
	iam "hanzo.ai/iam/pkg/model"
)

type stubNetVerifier struct {
	tokens map[string]cloud.VerifiedIdentity
}

func (s stubNetVerifier) Validate(raw string) (cloud.VerifiedIdentity, error) {
	id, ok := s.tokens[raw]
	if !ok {
		return cloud.VerifiedIdentity{}, context.DeadlineExceeded
	}
	return id, nil
}

func TestNetworkZapInstantPushAndSubmit(t *testing.T) {
	pub, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("mldsa65.GenerateKey: %v", err)
	}
	pubB64, err := entitlement.EncodeMLDSA65PublicKey(pub)
	if err != nil {
		t.Fatalf("EncodeMLDSA65PublicKey: %v", err)
	}

	baseTime := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	now := baseTime.Add(49 * time.Hour)

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	st := newState(newClient(luxlog.New("test")), nil)
	st.now = func() time.Time { return now }
	st.community = newCommunityHolder(t.TempDir(), luxlog.New("test"), func() time.Time { return now })
	st.hub = newCommunityZapHub()
	t.Cleanup(func() { _ = st.community.Close() })

	svc := &cloud.Service[state]{Base: cloud.Base{Log: luxlog.New("test")}, State: st}
	o := ops{s: svc}
	mux := zap.New()
	mux.SetVerifier(stubNetVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"alice-tok": {Subject: "usr-alice", User: "usr-alice", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	})
	o.registerOnZapMux(mux)
	mux.Mount(app)

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })

	// 48h+ signed heartbeats at 60s intervals so node qualifies for D+1 cohort (>99% uptime).
	hbs := makeHeartbeatRange("dev_zap_node_1", baseTime, now, 60*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws://" + ln.Addr().String() + zap.WSPath
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", wsURL, err)
	}
	defer conn.CloseNow()

	// 1. Send zero-JSON binary MethodNetAttach with IAM bearer in Cap.
	attachPayload := EncodeNetAttachBin(CommunityNodeRegisterIn{
		DeviceID:         "dev_zap_node_1",
		ShareScope:       entitlement.CommunityShareScope,
		PublicKey:        pubB64,
		Backend:          string(entitlement.BackendMetal),
		MemoryGB:         128,
		OptedIn:          true,
		ConsentSigned:    true,
		BaseComputeScore: 10,
		Heartbeats:       hbs,
	})
	attachFrame := rpc.BuildRequest(rpc.Call{Method: MethodNetAttach, PromiseID: 1, Cap: []byte("alice-tok"), Payload: attachPayload})
	if err := conn.Write(ctx, websocket.MessageBinary, attachFrame); err != nil {
		t.Fatalf("write attach: %v", err)
	}

	typ, ackRaw, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("read attach ack: typ=%v err=%v", typ, err)
	}
	ack, err := rpc.ParseResponse(ackRaw)
	if err != nil || ack.Status != http.StatusOK || ack.PromiseID != 1 || len(ack.Body) == 0 || ack.Body[0] != netZapWireVersion {
		t.Fatalf("attach ack = %+v err=%v", ack, err)
	}

	// 2. Enqueue a task on server -> verify INSTANT zero-JSON binary push over ZAP.
	cs, err := o.openCommunity()
	if err != nil {
		t.Fatalf("openCommunity: %v", err)
	}
	_, err = cs.EnqueueTask(ctx, entitlement.CommunityTask{
		TaskID:           "task-zap-push-1",
		Kind:             entitlement.TaskVerifierEval,
		ModelID:          "zen7-35b-a3b",
		ModelParamsB:     35,
		RequiredMemoryGB: 24,
		MinTier:          entitlement.Tier2GPU,
		AllowedBackends:  []entitlement.ComputeBackend{entitlement.BackendMetal},
		PayloadHash:      "sha256:abc123",
		Priority:         10,
	}, now)
	if err != nil {
		t.Fatalf("EnqueueTask: %v", err)
	}
	if pushed := st.hub.PushMatching(ctx, cs, now); pushed != 1 {
		t.Fatalf("PushMatching = %d, want 1", pushed)
	}

	typ, pushRaw, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("read push: typ=%v err=%v", typ, err)
	}
	pushRes, err := rpc.ParseResponse(pushRaw)
	if err != nil || pushRes.Status != http.StatusOK || pushRes.PromiseID != 1 {
		t.Fatalf("push response = %+v err=%v", pushRes, err)
	}
	if len(pushRes.Body) < 5 || binary.LittleEndian.Uint32(pushRes.Body[:4]) != MethodNetTaskPush {
		t.Fatalf("unexpected push opcode: %x", pushRes.Body[:min(4, len(pushRes.Body))])
	}
	lease, err := DecodeNetTaskPushBin(pushRes.Body[4:])
	if err != nil {
		t.Fatalf("DecodeNetTaskPushBin: %v", err)
	}
	if lease.TaskID != "task-zap-push-1" || lease.DeviceID != "dev_zap_node_1" || lease.ModelID != "zen7-35b-a3b" {
		t.Fatalf("unexpected lease: %+v", lease)
	}

	// 3. Submit signed Ed25519 receipt directly back in pure binary ZAP (zero JSON).
	rcptPayload := entitlement.ReceiptPayload{
		LeaseID:          lease.LeaseID,
		TaskID:           lease.TaskID,
		TaskKind:         entitlement.TaskVerifierEval,
		DeviceID:         "dev_zap_node_1",
		EpochDate:        lease.EpochDate,
		Nonce:            lease.Nonce,
		OutputDigest:     "sha256:out999",
		VerifierPassed:   true,
		VerifierPassRate: 1.0,
		FrobeniusNorm:    1.25,
		CosineSimilarity: 0.92,
		IssuedAt:         now,
	}
	rcptID, sig, err := entitlement.SignReceipt(priv, rcptPayload)
	if err != nil {
		t.Fatalf("SignReceipt: %v", err)
	}
	submitIn := EncodeNetSubmitBin(CommunityTaskSubmitIn{
		ReceiptID: rcptID,
		Payload: CommunityReceiptPayloadIn{
			LeaseID:          rcptPayload.LeaseID,
			TaskID:           rcptPayload.TaskID,
			TaskKind:         string(rcptPayload.TaskKind),
			DeviceID:         rcptPayload.DeviceID,
			EpochDate:        rcptPayload.EpochDate,
			Nonce:            rcptPayload.Nonce,
			OutputDigest:     rcptPayload.OutputDigest,
			VerifierPassed:   rcptPayload.VerifierPassed,
			VerifierPassRate: rcptPayload.VerifierPassRate,
			FrobeniusNorm:    rcptPayload.FrobeniusNorm,
			CosineSimilarity: rcptPayload.CosineSimilarity,
			IssuedAt:         rcptPayload.IssuedAt,
		},
		Signature: sig,
	})
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodNetSubmit, PromiseID: 2, Payload: submitIn})); err != nil {
		t.Fatalf("write submit: %v", err)
	}

	typ, subRaw, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("read submit ack: typ=%v err=%v", typ, err)
	}
	subRes, err := rpc.ParseResponse(subRaw)
	if err != nil || subRes.Status != http.StatusOK || subRes.PromiseID != 2 {
		t.Fatalf("submit ack = %+v err=%v", subRes, err)
	}
	accepted, slashed, _, gotID, gotSHA, gotState, err := DecodeNetSubmitAckBin(subRes.Body)
	if err != nil {
		t.Fatalf("DecodeNetSubmitAckBin: %v", err)
	}
	if !accepted || slashed || gotID != rcptID || len(gotSHA) != 64 || gotState != "committed_epoch" {
		t.Fatalf("unexpected binary submit ack: accepted=%v slashed=%v id=%s sha=%d state=%s", accepted, slashed, gotID, len(gotSHA), gotState)
	}

	// 4. Verify forged ML-DSA-65 signature over binary ZAP 0x0203 triggers fault-proof slash!
	_, wrongPriv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("mldsa65 wrong key: %v", err)
	}
	_, err = cs.EnqueueTask(ctx, entitlement.CommunityTask{
		TaskID:           "task-zap-push-2-forged",
		Kind:             entitlement.TaskVerifierEval,
		ModelID:          "zen7-35b-a3b",
		ModelParamsB:     35,
		RequiredMemoryGB: 24,
		MinTier:          entitlement.Tier2GPU,
		AllowedBackends:  []entitlement.ComputeBackend{entitlement.BackendMetal},
		PayloadHash:      "sha256:def456",
		Priority:         5,
	}, now)
	if err != nil {
		t.Fatalf("EnqueueTask 2: %v", err)
	}
	if pushed := st.hub.PushMatching(ctx, cs, now); pushed != 1 {
		t.Fatalf("PushMatching 2 = %d, want 1", pushed)
	}
	_, push2Raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read push 2: %v", err)
	}
	push2Res, err := rpc.ParseResponse(push2Raw)
	if err != nil || len(push2Res.Body) < 5 || binary.LittleEndian.Uint32(push2Res.Body[:4]) != MethodNetTaskPush {
		t.Fatalf("push 2 response = %+v err=%v", push2Res, err)
	}
	lease2, err := DecodeNetTaskPushBin(push2Res.Body[4:])
	if err != nil {
		t.Fatalf("DecodeNetTaskPushBin 2: %v", err)
	}
	forgedPayload := entitlement.ReceiptPayload{
		LeaseID:          lease2.LeaseID,
		TaskID:           lease2.TaskID,
		TaskKind:         entitlement.TaskVerifierEval,
		DeviceID:         "dev_zap_node_1",
		EpochDate:        lease2.EpochDate,
		Nonce:            lease2.Nonce,
		OutputDigest:     "sha256:forged999",
		VerifierPassed:   true,
		VerifierPassRate: 1.0,
		FrobeniusNorm:    1.25,
		CosineSimilarity: 0.92,
		IssuedAt:         now,
	}
	forgedID, forgedSig, err := entitlement.SignReceipt(wrongPriv, forgedPayload)
	if err != nil {
		t.Fatalf("SignReceipt forged: %v", err)
	}
	forgedSubmit := EncodeNetSubmitBin(CommunityTaskSubmitIn{
		ReceiptID: forgedID,
		Payload: CommunityReceiptPayloadIn{
			LeaseID:          forgedPayload.LeaseID,
			TaskID:           forgedPayload.TaskID,
			TaskKind:         string(forgedPayload.TaskKind),
			DeviceID:         forgedPayload.DeviceID,
			EpochDate:        forgedPayload.EpochDate,
			Nonce:            forgedPayload.Nonce,
			OutputDigest:     forgedPayload.OutputDigest,
			VerifierPassed:   forgedPayload.VerifierPassed,
			VerifierPassRate: forgedPayload.VerifierPassRate,
			FrobeniusNorm:    forgedPayload.FrobeniusNorm,
			CosineSimilarity: forgedPayload.CosineSimilarity,
			IssuedAt:         forgedPayload.IssuedAt,
		},
		Signature: forgedSig,
	})
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodNetSubmit, PromiseID: 3, Payload: forgedSubmit})); err != nil {
		t.Fatalf("write forged submit: %v", err)
	}
	_, forgedRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read forged submit ack: %v", err)
	}
	forgedRes, err := rpc.ParseResponse(forgedRaw)
	if err != nil || forgedRes.Status != http.StatusOK || forgedRes.PromiseID != 3 {
		t.Fatalf("forged submit ack = %+v err=%v", forgedRes, err)
	}
	acc2, slash2, _, _, _, state2, err := DecodeNetSubmitAckBin(forgedRes.Body)
	if err != nil || acc2 || !slash2 || state2 != "slashed" {
		t.Fatalf("forged ML-DSA-65 over ZAP 0x0203 must slash: acc=%v slash=%v state=%s err=%v", acc2, slash2, state2, err)
	}
	stls, err := cs.ListSettlements(ctx, "hanzo", SettlementStatusPending, SettlementKindSlash, 10)
	if err != nil || len(stls) != 1 || len(stls[0].FaultProofSHA256) != 64 {
		t.Fatalf("expected 1 slash settlement with 64-hex fault_proof_sha256, got %+v err=%v", stls, err)
	}
}

// TestRed2ZapCommunityNodeHijackAndRBACBypassBlocked proves that over binary
// ZAP MethodNetAttach (0x0200):
//  1. hanzo/bob CANNOT hijack hanzo/alice's device_id (403) or a legacy
//     OwnerSubject == "" device (403, fail closed);
//  2. hanzo/bob CANNOT spoof OwnerSubject (403);
//  3. hanzo/bob CANNOT bypass production-network (mainnet/testnet/devnet),
//     validator/hanzod role, workload_tier, or workload_classes RBAC (403);
//  4. hanzo/alice CAN still attach and re-attach her own oss-free node (200).
func TestRed2ZapCommunityNodeHijackAndRBACBypassBlocked(t *testing.T) {
	kpAlice := newCommunityKeypair(t)
	kpBob := newCommunityKeypair(t)
	kpLegacy := newCommunityKeypair(t)

	baseTime := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	now := baseTime.Add(49 * time.Hour)

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	st := newState(newClient(luxlog.New("test")), nil)
	st.now = func() time.Time { return now }
	st.community = newCommunityHolder(t.TempDir(), luxlog.New("test"), func() time.Time { return now })
	st.hub = newCommunityZapHub()
	t.Cleanup(func() { _ = st.community.Close() })

	svc := &cloud.Service[state]{Base: cloud.Base{Log: luxlog.New("test")}, State: st}
	o := ops{s: svc}
	mux := zap.New()
	mux.SetVerifier(stubNetVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"alice-tok": {Subject: "hanzo/alice", User: "hanzo/alice", Owner: HanzoOrg, Orgs: []iam.OrgRef{{Org: HanzoOrg, Role: "member"}}},
			"bob-tok":   {Subject: "hanzo/bob", User: "hanzo/bob", Owner: HanzoOrg, Orgs: []iam.OrgRef{{Org: HanzoOrg, Role: "member"}}},
			"nosub-tok": {Subject: "", User: "", Owner: HanzoOrg, Orgs: []iam.OrgRef{{Org: HanzoOrg, Role: "member"}}},
			"admin-tok": {Subject: "hanzo/admin", User: "hanzo/admin", Owner: HanzoOrg, Orgs: []iam.OrgRef{{Org: HanzoOrg, Role: "admin"}}},
			"super-tok": {Subject: "admin/z", User: "admin/z", Owner: "admin", Super: true, Orgs: []iam.OrgRef{{Org: "admin", Role: "owner"}}},
		},
	})
	o.registerOnZapMux(mux)
	mux.Mount(app)

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })

	wsURL := "ws://" + ln.Addr().String() + zap.WSPath

	dialAttach := func(token string, in CommunityNodeRegisterIn) (uint32, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial %s: %v", wsURL, err)
		}
		defer conn.CloseNow()
		frame := rpc.BuildRequest(rpc.Call{
			Method:    MethodNetAttach,
			PromiseID: 1,
			Cap:       []byte(token),
			Payload:   EncodeNetAttachBin(in),
		})
		if err := conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatalf("write attach: %v", err)
		}
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read attach ack: %v", err)
		}
		res, err := rpc.ParseResponse(raw)
		if err != nil {
			t.Fatalf("ParseResponse: %v", err)
		}
		return res.Status, string(res.Body)
	}

	// 1. Alice attaches her own oss-free community node -> 200 OK.
	status, body := dialAttach("alice-tok", CommunityNodeRegisterIn{
		DeviceID:         "dev_zap_alice_1",
		ShareScope:       entitlement.CommunityShareScope,
		PublicKey:        kpAlice.pubB64,
		Backend:          string(entitlement.BackendMetal),
		MemoryGB:         64,
		OptedIn:          true,
		ConsentSigned:    true,
		BaseComputeScore: 10,
	})
	if status != http.StatusOK {
		t.Fatalf("alice ZAP attach = %d (%s), want 200", status, body)
	}

	// Seed a legacy hanzo device with empty OwnerSubject == "".
	cs, err := o.openCommunity()
	if err != nil {
		t.Fatalf("openCommunity: %v", err)
	}
	if _, _, _, err := cs.RegisterNode(context.Background(), entitlement.CommunityNode{
		Device: entitlement.Zen8ContributorDevice{
			DeviceID:      "dev_zap_legacy_empty",
			OwnerSubject:  "",
			OrgID:         HanzoOrg,
			OptedIn:       true,
			ConsentSigned: true,
		},
		ShareScope: entitlement.CommunityShareScope,
		PublicKey:  kpLegacy.pubB64,
		Backend:    entitlement.BackendMetal,
		MemoryGB:   64,
	}, 0, now); err != nil {
		t.Fatalf("seed legacy empty-owner ZAP node: %v", err)
	}

	// 2. Bob MUST fail closed (403) on hijack, legacy empty-owner hijack, OwnerSubject spoofing, and RBAC bypass attempts.
	for _, tc := range []struct {
		name       string
		token      string
		in         CommunityNodeRegisterIn
		wantStatus uint32
	}{
		{
			name:       "bob hijack alice device_id",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_alice_1", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob hijack legacy empty owner_subject device",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_legacy_empty", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob spoof owner_subject as alice",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_spoof", OwnerSubject: "hanzo/alice", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass mainnet via ZAP",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_main", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, Network: MeshNetworkMainnet, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass testnet via ZAP",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_test", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, Network: MeshNetworkTestnet, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass devnet via ZAP",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_dev", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, Network: MeshNetworkDevnet, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass validator role via ZAP",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_val", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, NodeRole: NodeRoleValidator, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass hanzod role via ZAP",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_hanzod", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, NodeRole: NodeRoleHanzod, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass production workload_tier via ZAP",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_prod", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, WorkloadTier: WorkloadTierProduction, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass org workload_tier via ZAP",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_org", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, WorkloadTier: WorkloadTierOrg, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "bob bypass trusted-enterprise via workload_classes",
			token:      "bob-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_bob_te", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, WorkloadClasses: []string{ExecClassTrustedEnterprise}, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "hanzo org admin bypass validator via ZAP",
			token:      "admin-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_adm_val", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "cuda", MemoryGB: 80, NodeRole: NodeRoleValidator, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "empty subject token refused at ZAP auth boundary",
			token:      "nosub-tok",
			in:         CommunityNodeRegisterIn{DeviceID: "dev_zap_nosub", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64, OptedIn: true, ConsentSigned: true},
			wantStatus: http.StatusUnauthorized,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stCode, msg := dialAttach(tc.token, tc.in)
			if stCode != tc.wantStatus {
				t.Fatalf("ZAP attach (%s) = %d (%s), want %d", tc.name, stCode, msg, tc.wantStatus)
			}
		})
	}

	// Verify Alice's device key and owner are completely intact after Bob's hijack attempts.
	gotAlice, _, ok := cs.GetNode("dev_zap_alice_1")
	if !ok || gotAlice.PublicKey != kpAlice.pubB64 || gotAlice.Device.OwnerSubject != "hanzo/alice" {
		t.Fatalf("alice node corrupted after hijack attempts: ok=%v owner=%q", ok, gotAlice.Device.OwnerSubject)
	}

	// 3. Alice CAN still re-attach her own oss-free community node over ZAP -> 200 OK.
	status, body = dialAttach("alice-tok", CommunityNodeRegisterIn{
		DeviceID:         "dev_zap_alice_1",
		ShareScope:       entitlement.CommunityShareScope,
		PublicKey:        kpAlice.pubB64,
		Backend:          string(entitlement.BackendMetal),
		MemoryGB:         64,
		WorkloadTier:     WorkloadTierOSSFree,
		NodeRole:         NodeRoleOSS,
		Network:          MeshNetworkOSS,
		OptedIn:          true,
		ConsentSigned:    true,
		BaseComputeScore: 10,
	})
	if status != http.StatusOK {
		t.Fatalf("alice ZAP re-attach own oss-free node = %d (%s), want 200", status, body)
	}
}
