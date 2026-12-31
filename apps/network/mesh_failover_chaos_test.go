// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package network

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/topology"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// meshChaosFaultStore wraps any hanzo.ai/ha/lease.Store with deterministic,
// thread-safe fault injection for quorum loss and deadline tests.
type meshChaosFaultStore struct {
	base lease.Store

	mu        sync.Mutex
	globalErr error
}

func newMeshChaosFaultStore(base lease.Store) *meshChaosFaultStore {
	if base == nil {
		base = lease.NewMemoryStore("mesh-chaos")
	}
	return &meshChaosFaultStore{base: base}
}

func (s *meshChaosFaultStore) SetGlobalFault(err error) {
	s.mu.Lock()
	s.globalErr = err
	s.mu.Unlock()
}

func (s *meshChaosFaultStore) checkFault(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	err := s.globalErr
	s.mu.Unlock()
	return err
}

func (s *meshChaosFaultStore) Get(ctx context.Context, key string) (lease.Record, error) {
	if err := s.checkFault(ctx); err != nil {
		return lease.Record{}, err
	}
	return s.base.Get(ctx, key)
}

func (s *meshChaosFaultStore) Create(ctx context.Context, key string, next lease.WriterLease) (bool, lease.Record, error) {
	if err := s.checkFault(ctx); err != nil {
		return false, lease.Record{}, err
	}
	return s.base.Create(ctx, key, next)
}

func (s *meshChaosFaultStore) CompareAndSwap(ctx context.Context, key string, expectedModRev int64, next lease.WriterLease) (bool, lease.Record, error) {
	if err := s.checkFault(ctx); err != nil {
		return false, lease.Record{}, err
	}
	return s.base.CompareAndSwap(ctx, key, expectedModRev, next)
}

type meshChaosHandle struct {
	app     *zip.App
	svc     *cloud.Service[state]
	fencing *MeshFencingAuthority
	signer  *MeshReceiptSigner
	closeFn func()
}

func (h *meshChaosHandle) storeFor(t *testing.T, org string) *meshStore {
	t.Helper()
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		t.Fatalf("OrgNamespace(%s): %v", org, err)
	}
	st, err := h.svc.State.mesh.For(ns)
	if err != nil {
		t.Fatalf("mesh.For(%s): %v", org, err)
	}
	st.SetSigner(h.signer)
	return st
}

func mountMeshChaosApp(t *testing.T, dir string, clk *meshClock, leaseStore lease.Store, signer *MeshReceiptSigner) *meshChaosHandle {
	t.Helper()
	t.Setenv(env.DataDirKey, dir)
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	app := zip.New(zip.Config{Logger: luxlog.New("mesh-chaos")})
	compose(app)
	b := cloud.NewBase(cloud.Deps{}, "network")
	st := newState(newClient(b.Log), b.Coord)
	st.mesh = cloud.NewOrgStore[*meshStore](b, "network", openMeshStore)
	if clk != nil {
		st.now = clk.Now
	} else {
		st.now = time.Now
	}
	if signer == nil {
		var err error
		signer, err = NewMeshReceiptSigner(nil, "chaos-mesh-signer")
		if err != nil {
			t.Fatalf("NewMeshReceiptSigner: %v", err)
		}
	}
	st.meshReceipts = signer
	st.meshFencing = NewMeshFencingAuthority(leaseStore, "mesh-chaos-authority", st.now)

	var once sync.Once
	closeFn := func() { once.Do(func() { _ = st.mesh.CloseAll() }) }
	t.Cleanup(closeFn)

	svc := &cloud.Service[state]{Base: b, State: st}
	routes(app, svc)
	return &meshChaosHandle{
		app:     app,
		svc:     svc,
		fencing: st.meshFencing,
		signer:  signer,
		closeFn: closeFn,
	}
}

func validMeshPublishBody(minReplicas int, extra map[string]any) map[string]any {
	body := map[string]any{
		"version":        "2.0.0",
		"artifactDigest": "sha256:cafebabe",
		"storageGB":      50,
		"policy": map[string]any{
			"mode": PublishModePrivateMesh,
			"replication": map[string]any{
				"min":            minReplicas,
				"failureDomains": FailureDomainsIndependent,
			},
			"execution": map[string]any{
				"classes":        []string{ExecClassServer},
				"checkpointable": true,
				"migratable":     true,
			},
			"data": map[string]any{
				"publicArtifacts": PublicArtifactsPermitted,
				"privateRecords":  PrivateRecordsAuthorizedNodesOnly,
				"credentials":     CredentialsNeverReplicate,
			},
		},
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// 1. Concurrent Placement Contention (N=16 goroutines under -race):
// Proves strictly 1 winner per slot/epoch across:
//   - N=16 concurrent HTTP initial placements (expectedFencingToken=0);
//   - N=16 concurrent HTTP failover reconciles (expectedFencingToken=T1);
//   - N=16 concurrent exclusive slot claims on MeshFencingAuthority;
// with strictly monotonic fencing tokens and zero races.
func TestMeshChaosConcurrentPlacementContention16(t *testing.T) {
	clk := newMeshClock(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))
	h := mountMeshChaosApp(t, t.TempDir(), clk, nil, nil)
	adm := asOrgAdmin("acme")

	// Seed 2 healthy nodes in independent failure domains.
	for _, n := range []struct{ id, domain string }{
		{"primary-node", "us-west-1"},
		{"standby-node", "us-east-1"},
	} {
		registerNode(t, h.app, adm, n.id, map[string]any{
			"failureDomain":        n.domain,
			"executionClasses":     []string{ExecClassServer},
			"storageGB":            200,
			"availableHoursPerDay": 24,
			"trustTier":            TrustTierOrg,
			"status":               NodeStatusOnline,
		})
	}

	const contenders = 16

	// (a) N=16 concurrent initial placements contending for epoch 0 -> 1.
	var (
		wg        sync.WaitGroup
		winners   atomic.Int32
		conflicts atomic.Int32
		otherErrs atomic.Int32
		winMu     sync.Mutex
		winView   MeshPublishView
	)
	start := make(chan struct{})
	for i := range contenders {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			caller := meshCaller{
				org:      "acme",
				user:     fmt.Sprintf("admin-contender-%02d", idx),
				owner:    "id",
				orgAdmin: true,
			}
			code, raw := meshReq(t, h.app, http.MethodPut, "/v1/network/publish/fenced-app", caller,
				validMeshPublishBody(1, map[string]any{"expectedFencingToken": uint64(0)}))
			switch code {
			case http.StatusOK:
				var v MeshPublishView
				if err := json.Unmarshal(raw, &v); err != nil {
					otherErrs.Add(1)
					return
				}
				winners.Add(1)
				winMu.Lock()
				winView = v
				winMu.Unlock()
			case http.StatusConflict:
				conflicts.Add(1)
			default:
				otherErrs.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || conflicts.Load() != contenders-1 || otherErrs.Load() != 0 {
		t.Fatalf("concurrent initial placement: winners=%d conflicts=%d other=%d, want 1/%d/0",
			winners.Load(), conflicts.Load(), otherErrs.Load(), contenders-1)
	}
	if winView.FencingToken == 0 || len(winView.Placements) != 1 {
		t.Fatalf("unexpected winning publish view: %+v", winView)
	}
	t1 := winView.FencingToken
	primaryID := winView.Placements[0].NodeID
	primaryDomain := winView.Placements[0].FailureDomain

	// (b) Mark winning primary offline, then race N=16 concurrent failover reconciles for T1 -> T2.
	registerNode(t, h.app, adm, primaryID, map[string]any{
		"failureDomain":        primaryDomain,
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            200,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"status":               NodeStatusOffline,
	})
	clk.Advance(5 * time.Second)

	var (
		failWinners   atomic.Int32
		failConflicts atomic.Int32
		failOther     atomic.Int32
		failMu        sync.Mutex
		failView      MeshReconcileView
	)
	start2 := make(chan struct{})
	for i := range contenders {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start2
			caller := meshCaller{
				org:      "acme",
				user:     fmt.Sprintf("reconciler-%02d", idx),
				owner:    "id",
				orgAdmin: true,
			}
			code, raw := meshReq(t, h.app, http.MethodPost, "/v1/network/publish/fenced-app/reconcile", caller,
				map[string]any{"expectedFencingToken": t1})
			switch code {
			case http.StatusOK:
				var v MeshReconcileView
				if err := json.Unmarshal(raw, &v); err != nil {
					failOther.Add(1)
					return
				}
				failWinners.Add(1)
				failMu.Lock()
				failView = v
				failMu.Unlock()
			case http.StatusConflict:
				failConflicts.Add(1)
			default:
				failOther.Add(1)
			}
		}(i)
	}
	close(start2)
	wg.Wait()

	if failWinners.Load() != 1 || failConflicts.Load() != contenders-1 || failOther.Load() != 0 {
		t.Fatalf("concurrent failover: winners=%d conflicts=%d other=%d, want 1/%d/0",
			failWinners.Load(), failConflicts.Load(), failOther.Load(), contenders-1)
	}
	if failView.FencingToken <= t1 || len(failView.Receipts) != 1 || failView.Receipts[0].FencingToken <= t1 {
		t.Fatalf("failover fencing token did not advance monotonically: t1=%d failView=%+v", t1, failView)
	}

	// (c) N=16 concurrent exclusive slot claims on MeshFencingAuthority across 2 epochs.
	var (
		slotWins      atomic.Int32
		slotConflicts atomic.Int32
		slotOther     atomic.Int32
		slotMu        sync.Mutex
		slotGrant1    MeshFenceGrant
	)
	start3 := make(chan struct{})
	for i := range contenders {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start3
			g, err := h.fencing.ClaimPlacementSlot(context.Background(), "acme", "fenced-app", "slot-0",
				fmt.Sprintf("node-%02d", idx), false, 30*time.Second)
			if err == nil {
				slotWins.Add(1)
				slotMu.Lock()
				slotGrant1 = g
				slotMu.Unlock()
				return
			}
			if errors.Is(err, ErrMeshPlacementConflict) {
				slotConflicts.Add(1)
				return
			}
			slotOther.Add(1)
		}(i)
	}
	close(start3)
	wg.Wait()

	if slotWins.Load() != 1 || slotConflicts.Load() != contenders-1 || slotOther.Load() != 0 {
		t.Fatalf("slot claim epoch 1: wins=%d conflicts=%d other=%d, want 1/%d/0",
			slotWins.Load(), slotConflicts.Load(), slotOther.Load(), contenders-1)
	}
	if slotGrant1.Base != 1 || slotGrant1.Top != 1 {
		t.Fatalf("unexpected slotGrant1: %+v", slotGrant1)
	}

	// Advance past slot TTL and race N=16 contenders for epoch 2.
	clk.Advance(31 * time.Second)
	var (
		slotWins2      atomic.Int32
		slotConflicts2 atomic.Int32
		slotOther2     atomic.Int32
		slotGrant2     MeshFenceGrant
	)
	start4 := make(chan struct{})
	for i := range contenders {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start4
			g, err := h.fencing.ClaimPlacementSlot(context.Background(), "acme", "fenced-app", "slot-0",
				fmt.Sprintf("node-%02d", idx), false, 30*time.Second)
			if err == nil {
				slotWins2.Add(1)
				slotMu.Lock()
				slotGrant2 = g
				slotMu.Unlock()
				return
			}
			if errors.Is(err, ErrMeshPlacementConflict) {
				slotConflicts2.Add(1)
				return
			}
			slotOther2.Add(1)
		}(i)
	}
	close(start4)
	wg.Wait()

	if slotWins2.Load() != 1 || slotConflicts2.Load() != contenders-1 || slotOther2.Load() != 0 {
		t.Fatalf("slot claim epoch 2: wins=%d conflicts=%d other=%d, want 1/%d/0",
			slotWins2.Load(), slotConflicts2.Load(), slotOther2.Load(), contenders-1)
	}
	if slotGrant2.Base <= slotGrant1.Top {
		t.Fatalf("slot epoch 2 (%d) must be strictly > epoch 1 (%d)", slotGrant2.Base, slotGrant1.Top)
	}

	// Former slot holder presenting T1 must be rejected fail-closed.
	if _, err := h.fencing.RenewPlacementSlot(context.Background(), "acme", "fenced-app", "slot-0",
		slotGrant1.Holder, slotGrant1.Base, 30*time.Second); !errors.Is(err, ErrMeshStaleFencingToken) {
		t.Fatalf("stale slot renewal err = %v, want ErrMeshStaleFencingToken", err)
	}
}

// 2. Primary Failure, Signed ML-DSA-65 Failover Receipt & Stale Partitioned
// Former-Primary Rejection:
//   - Primary fails -> deterministic failover to healthy surviving replica with T2 > T1.
//   - Signed ML-DSA-65 failover receipt verified completely offline against expectedPub.
//   - Stale partitioned former primary attempting heartbeat, placement, failover,
//     or slot renewal with T1 is rejected fail-closed (409 / ErrMeshStaleFencingToken).
func TestMeshChaosPrimaryFailureFailoverReceiptAndStalePrimaryRejection(t *testing.T) {
	clk := newMeshClock(time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC))
	h := mountMeshChaosApp(t, t.TempDir(), clk, nil, nil)
	adm := asOrgAdmin("acme")
	expectedPub := h.signer.PublicKey()

	// Register 2 nodes across independent failure domains.
	nodes := map[string]string{
		"node-alpha": "us-west-1",
		"node-beta":  "eu-west-1",
	}
	for id, dom := range nodes {
		registerNode(t, h.app, adm, id, map[string]any{
			"failureDomain":        dom,
			"executionClasses":     []string{ExecClassServer},
			"storageGB":            250,
			"availableHoursPerDay": 24,
			"trustTier":            TrustTierOrg,
			"status":               NodeStatusOnline,
		})
	}

	// Publish app (min=1) -> placed on deterministic primary with T1.
	code, raw := meshReq(t, h.app, http.MethodPut, "/v1/network/publish/payments", adm, validMeshPublishBody(1, nil))
	if code != http.StatusOK {
		t.Fatalf("initial publish = %d (%s), want 200", code, raw)
	}
	var pub MeshPublishView
	if err := json.Unmarshal(raw, &pub); err != nil {
		t.Fatalf("decode publish: %v", err)
	}
	if len(pub.Placements) != 1 || pub.FencingToken == 0 {
		t.Fatalf("unexpected initial publish: %+v", pub)
	}
	primary := pub.Placements[0]
	t1 := primary.FencingToken
	if t1 != pub.FencingToken {
		t.Fatalf("placement fence %d != manifest fence %d", t1, pub.FencingToken)
	}
	var survivorID, survivorDomain string
	for id, dom := range nodes {
		if id != primary.NodeID {
			survivorID, survivorDomain = id, dom
		}
	}

	// Claim exclusive primary slot at T1 for slot-level verification too.
	slot1, err := h.fencing.ClaimPlacementSlot(context.Background(), "acme", "payments", "primary", primary.NodeID, false, 60*time.Second)
	if err != nil {
		t.Fatalf("ClaimPlacementSlot T1: %v", err)
	}

	// Primary node fails (heartbeat TTL expires while survivor keeps heartbeating).
	clk.Advance(2 * time.Minute)
	registerNode(t, h.app, adm, survivorID, map[string]any{
		"failureDomain":        survivorDomain,
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            250,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"status":               NodeStatusOnline,
	})

	// Failover reconcile promotes healthy survivor with T2 > T1.
	code, raw = meshReq(t, h.app, http.MethodPost, "/v1/network/publish/payments/reconcile", adm, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("reconcile = %d (%s), want 200", code, raw)
	}
	var rec MeshReconcileView
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode reconcile: %v", err)
	}
	if rec.Status != PlacementStatusHealthy || len(rec.Placements) != 1 || rec.Placements[0].NodeID != survivorID {
		t.Fatalf("failover did not promote survivor %s: %+v", survivorID, rec)
	}
	if len(rec.Receipts) != 1 {
		t.Fatalf("want 1 failover receipt, got %+v", rec.Receipts)
	}
	fr := rec.Receipts[0]
	t2 := fr.FencingToken
	if t2 <= t1 || rec.FencingToken < t2 || rec.Placements[0].FencingToken != t2 {
		t.Fatalf("expected strictly higher failover token T2 > T1: t1=%d t2=%d viewFence=%d plFence=%d",
			t1, t2, rec.FencingToken, rec.Placements[0].FencingToken)
	}
	if fr.EvictedNode != primary.NodeID || fr.ReplacementNode != survivorID ||
		fr.Reason != ReplicaStateHeartbeatExpired || fr.ReceiptID == "" {
		t.Fatalf("unexpected failover receipt: %+v", fr)
	}

	// Survivor takes over exclusive slot at slot T2 > slot T1.
	slot2, err := h.fencing.ClaimPlacementSlot(context.Background(), "acme", "payments", "primary", survivorID, false, 60*time.Second)
	if err != nil || slot2.Base <= slot1.Base {
		t.Fatalf("survivor slot takeover failed: grant=%+v err=%v", slot2, err)
	}

	// Verify signed ML-DSA-65 failover receipt completely offline against expectedPub.
	st := h.storeFor(t, "acme")
	envelopes, err := st.ListReceiptEnvelopes(context.Background(), "payments")
	if err != nil {
		t.Fatalf("ListReceiptEnvelopes: %v", err)
	}
	if len(envelopes) != 2 {
		t.Fatalf("want 2 signed envelopes (1 placement + 1 failover), got %d", len(envelopes))
	}
	failoverEnv := envelopes[1]
	if failoverEnv.ProtocolVersion != MeshReceiptProtocolVersionV1 ||
		failoverEnv.ServiceKind != MeshReceiptKindFailover ||
		failoverEnv.ReceiptID != fr.ReceiptID ||
		failoverEnv.FencingToken != t2 ||
		failoverEnv.SignatureAlg != MeshReceiptSignatureAlgMLDSA65 ||
		len(failoverEnv.Signature) != mldsa.MLDSA65SignatureSize ||
		failoverEnv.Finality != MeshReceiptFinalityRecorded {
		t.Fatalf("unexpected failover envelope metadata: %+v", failoverEnv)
	}
	if err := failoverEnv.VerifyMLDSA65(expectedPub); err != nil {
		t.Fatalf("offline VerifyMLDSA65(expectedPub) failed: %v", err)
	}
	// Fail-closed on nil expectedPub and wrong expectedPub.
	if err := failoverEnv.VerifyMLDSA65(nil); !errors.Is(err, ErrMeshReceiptSignatureInvalid) {
		t.Fatalf("VerifyMLDSA65(nil) = %v, want ErrMeshReceiptSignatureInvalid", err)
	}
	wrongSigner, err := NewMeshReceiptSigner(nil, "wrong-key")
	if err != nil {
		t.Fatalf("wrong signer: %v", err)
	}
	if err := failoverEnv.VerifyMLDSA65(wrongSigner.PublicKey()); !errors.Is(err, ErrMeshReceiptSignatureInvalid) {
		t.Fatalf("VerifyMLDSA65(wrongPub) = %v, want ErrMeshReceiptSignatureInvalid", err)
	}

	// Stale partitioned former-primary attempting heartbeat, placement, failover, and slot renewal with T1:
	// (a) Stale heartbeat with T1 -> 409 Conflict (fail-closed).
	if code, body := meshReq(t, h.app, http.MethodPut, "/v1/network/mesh/nodes/"+primary.NodeID, adm, map[string]any{
		"failureDomain":        primary.FailureDomain,
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            250,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"status":               NodeStatusOnline,
		"fencingToken":         t1,
	}); code != http.StatusConflict {
		t.Fatalf("stale former-primary heartbeat with T1 = %d (%s), want 409", code, body)
	}

	// (b) Stale placement publish with T1 -> 409 Conflict (fail-closed).
	if code, body := meshReq(t, h.app, http.MethodPut, "/v1/network/publish/payments", adm,
		validMeshPublishBody(1, map[string]any{"fencingToken": t1})); code != http.StatusConflict {
		t.Fatalf("stale former-primary placement with T1 = %d (%s), want 409", code, body)
	}

	// (c) Stale failover reconcile with T1 -> 409 Conflict (fail-closed).
	if code, body := meshReq(t, h.app, http.MethodPost, "/v1/network/publish/payments/reconcile", adm,
		map[string]any{"fencingToken": t1}); code != http.StatusConflict {
		t.Fatalf("stale former-primary reconcile with T1 = %d (%s), want 409", code, body)
	}

	// (d) Stale slot renewal with slot T1 -> ErrMeshStaleFencingToken.
	if _, err := h.fencing.RenewPlacementSlot(context.Background(), "acme", "payments", "primary",
		primary.NodeID, slot1.Base, 60*time.Second); !errors.Is(err, ErrMeshStaleFencingToken) {
		t.Fatalf("stale former-primary slot renewal err = %v, want ErrMeshStaleFencingToken", err)
	}

	// Verify zero extra receipts were emitted and survivor remains the sole active replica.
	afterEnvs, err := st.ListReceiptEnvelopes(context.Background(), "payments")
	if err != nil {
		t.Fatalf("ListReceiptEnvelopes after stale attempts: %v", err)
	}
	if len(afterEnvs) != len(envelopes) {
		t.Fatalf("stale former-primary emitted spurious receipts: %d -> %d", len(envelopes), len(afterEnvs))
	}
	code, raw = meshReq(t, h.app, http.MethodGet, "/v1/network/publish/payments", adm, nil)
	if code != http.StatusOK {
		t.Fatalf("GET payments = %d (%s)", code, raw)
	}
	var inspected MeshPublishView
	_ = json.Unmarshal(raw, &inspected)
	if len(inspected.Placements) != 1 || inspected.Placements[0].NodeID != survivorID || inspected.FencingToken != t2 {
		t.Fatalf("stale former-primary corrupted placement state: %+v", inspected)
	}
}

// 3. Quorum Loss, Store Unavailability (503) & Cross-Tenant Org Mismatch Fail-Closed:
// Uses a real 3-peer CFT QuorumStore wrapped in a fault-injecting lease.Store to
// prove quorum loss and store outage fail closed with HTTP 503, emit zero receipts,
// preserve state, and resume cleanly with monotonic tokens once quorum recovers.
func TestMeshChaosQuorumLossStoreOutageAndOrgMismatchFailClosed(t *testing.T) {
	clk := newMeshClock(time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC))
	p1 := lease.NewMemoryStore("mesh-q1")
	p2 := lease.NewMemoryStore("mesh-q2")
	p3 := lease.NewMemoryStore("mesh-q3")
	qs, err := lease.NewQuorumStore(topology.ProfileCFT3, p1, p2, p3)
	if err != nil {
		t.Fatalf("NewQuorumStore: %v", err)
	}
	faults := newMeshChaosFaultStore(qs)
	h := mountMeshChaosApp(t, t.TempDir(), clk, faults, nil)
	adm := asOrgAdmin("acme")

	for _, n := range []struct{ id, dom string }{
		{"q-node-1", "us-west-1"},
		{"q-node-2", "us-east-1"},
		{"q-node-3", "eu-west-1"},
	} {
		registerNode(t, h.app, adm, n.id, map[string]any{
			"failureDomain":        n.dom,
			"executionClasses":     []string{ExecClassServer},
			"storageGB":            200,
			"availableHoursPerDay": 24,
			"trustTier":            TrustTierOrg,
			"status":               NodeStatusOnline,
		})
	}

	// Publish cleanly with 3/3 quorum healthy.
	code, raw := meshReq(t, h.app, http.MethodPut, "/v1/network/publish/quorum-app", adm, validMeshPublishBody(2, nil))
	if code != http.StatusOK {
		t.Fatalf("publish under healthy quorum = %d (%s), want 200", code, raw)
	}
	var pub MeshPublishView
	_ = json.Unmarshal(raw, &pub)
	t1 := pub.FencingToken
	victim := pub.Placements[0]

	// Mark victim offline so reconcile wants to fail over.
	registerNode(t, h.app, adm, victim.NodeID, map[string]any{
		"failureDomain":        victim.FailureDomain,
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            200,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"status":               NodeStatusOffline,
	})

	// Drop 2 of 3 CFT peers -> quorum lost! Both publish and reconcile MUST fail closed with 503.
	p2.SetAvailable(false)
	p3.SetAvailable(false)

	if code, body := meshReq(t, h.app, http.MethodPost, "/v1/network/publish/quorum-app/reconcile", adm, map[string]any{}); code != http.StatusServiceUnavailable {
		t.Fatalf("reconcile under CFT quorum loss = %d (%s), want 503", code, body)
	}
	if code, body := meshReq(t, h.app, http.MethodPut, "/v1/network/publish/quorum-app", adm, validMeshPublishBody(2, nil)); code != http.StatusServiceUnavailable {
		t.Fatalf("publish under CFT quorum loss = %d (%s), want 503", code, body)
	}

	// Restore peers, inject context.DeadlineExceeded -> still 503 fail-closed.
	p2.SetAvailable(true)
	p3.SetAvailable(true)
	faults.SetGlobalFault(context.DeadlineExceeded)
	if code, body := meshReq(t, h.app, http.MethodPost, "/v1/network/publish/quorum-app/reconcile", adm, map[string]any{}); code != http.StatusServiceUnavailable {
		t.Fatalf("reconcile under deadline exceeded = %d (%s), want 503", code, body)
	}
	faults.SetGlobalFault(nil)

	// Verify ZERO receipts were emitted during quorum loss.
	st := h.storeFor(t, "acme")
	envsBefore, err := st.ListReceiptEnvelopes(context.Background(), "quorum-app")
	if err != nil {
		t.Fatalf("ListReceiptEnvelopes: %v", err)
	}
	if len(envsBefore) != 2 {
		t.Fatalf("quorum loss emitted unexpected receipts: got %d, want 2", len(envsBefore))
	}

	// Cross-tenant org mismatch checks at store layer (fail-closed ErrMeshOrgMismatch).
	if _, err := st.UpsertNode(context.Background(), meshNodeRow{
		NodeID: victim.NodeID, Org: "evil-org", FailureDomain: "xx",
		ExecutionClasses: []string{ExecClassServer}, TrustTier: TrustTierOrg,
		Status: NodeStatusOnline, LastHeartbeatAt: clk.Now(), UpdatedAt: clk.Now(),
	}); !errors.Is(err, ErrMeshOrgMismatch) {
		t.Fatalf("cross-tenant UpsertNode err = %v, want ErrMeshOrgMismatch", err)
	}
	if _, _, _, err := st.ReconcileFenced(context.Background(), "evil-org", "quorum-app", clk.Now(), defaultHeartbeatTTL, MeshReconcileOptions{}); !errors.Is(err, ErrMeshOrgMismatch) {
		t.Fatalf("cross-tenant ReconcileFenced err = %v, want ErrMeshOrgMismatch", err)
	}
	if _, _, _, _, err := st.AppFenceAndTarget(context.Background(), "quorum-app", "evil-org"); !errors.Is(err, ErrMeshOrgMismatch) {
		t.Fatalf("cross-tenant AppFenceAndTarget err = %v, want ErrMeshOrgMismatch", err)
	}

	// Quorum recovered -> failover now succeeds with strictly higher token T2 > T1!
	clk.Advance(5 * time.Second)
	code, raw = meshReq(t, h.app, http.MethodPost, "/v1/network/publish/quorum-app/reconcile", adm, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("reconcile after quorum recovery = %d (%s), want 200", code, raw)
	}
	var rec MeshReconcileView
	_ = json.Unmarshal(raw, &rec)
	if rec.Status != PlacementStatusHealthy || rec.FencingToken <= t1 || len(rec.Receipts) != 1 || rec.Receipts[0].FencingToken <= t1 {
		t.Fatalf("unexpected recovery reconcile: t1=%d rec=%+v", t1, rec)
	}

	// Uninitialized store -> HTTP 503 fail-closed.
	appNoStore := zip.New(zip.Config{Logger: luxlog.New("no-store")})
	compose(appNoStore)
	b := cloud.NewBase(cloud.Deps{}, "network")
	noStoreState := newState(newClient(b.Log), b.Coord)
	routes(appNoStore, &cloud.Service[state]{Base: b, State: noStoreState})
	if code, body := meshReq(t, appNoStore, http.MethodPut, "/v1/network/publish/quorum-app", adm, validMeshPublishBody(1, nil)); code != http.StatusServiceUnavailable {
		t.Fatalf("publish with nil store = %d (%s), want 503", code, body)
	}
	if code, body := meshReq(t, appNoStore, http.MethodPost, "/v1/network/publish/quorum-app/reconcile", adm, map[string]any{}); code != http.StatusServiceUnavailable {
		t.Fatalf("reconcile with nil store = %d (%s), want 503", code, body)
	}
}

// 4. Cold Crash-Restart Deterministic Replay & Tamper Rejection:
//   - Runs initial placement + failover on process 1 with deterministic ML-DSA-65 key.
//   - Stops process 1 (flushes & closes SQLite, drops all in-memory state).
//   - Starts cold process 2 on the same DataDir with empty in-memory lease store.
//   - Verifies deterministic replay matches SQL state & StateHash across duplicate
//     replay with zero duplicate transitions.
//   - Verifies fail-closed rejection on: nil expectedPub, wrong expectedPub,
//     tampered Finality (both raw and with recomputed ReceiptID), tampered
//     signature, cross-tenant OrgID, duplicate fencing token (==), and lower
//     fencing token (<).
//   - Verifies post-cold-restart failover still produces strictly monotonic token > T_pre.
func TestMeshChaosColdRestartDeterministicReplayAndTamperRejection(t *testing.T) {
	dir := t.TempDir()
	clk := newMeshClock(time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC))

	// Deterministic ML-DSA-65 signer key surviving cold restart.
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(0xA0 + i)
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}
	expectedPub := sk.PublicKey()

	signer1, err := NewMeshReceiptSigner(sk, "mesh-prod-key-1")
	if err != nil {
		t.Fatalf("signer1: %v", err)
	}
	h1 := mountMeshChaosApp(t, dir, clk, nil, signer1)
	adm := asOrgAdmin("acme")

	for _, n := range []struct{ id, dom string }{
		{"n-west", "us-west-1"},
		{"n-east", "us-east-1"},
		{"n-eu", "eu-west-1"},
		{"n-ap", "ap-south-1"},
	} {
		registerNode(t, h1.app, adm, n.id, map[string]any{
			"failureDomain":        n.dom,
			"executionClasses":     []string{ExecClassServer},
			"storageGB":            200,
			"availableHoursPerDay": 24,
			"trustTier":            TrustTierOrg,
			"status":               NodeStatusOnline,
		})
	}

	code, raw := meshReq(t, h1.app, http.MethodPut, "/v1/network/publish/ledger-core", adm, validMeshPublishBody(2, nil))
	if code != http.StatusOK {
		t.Fatalf("publish = %d (%s)", code, raw)
	}
	var pub MeshPublishView
	_ = json.Unmarshal(raw, &pub)
	victim1 := pub.Placements[0]

	// Fail victim1 -> reconcile -> signed failover receipt emitted.
	registerNode(t, h1.app, adm, victim1.NodeID, map[string]any{
		"failureDomain":        victim1.FailureDomain,
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            200,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"status":               NodeStatusOffline,
	})
	clk.Advance(10 * time.Second)
	code, raw = meshReq(t, h1.app, http.MethodPost, "/v1/network/publish/ledger-core/reconcile", adm, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("reconcile #1 = %d (%s)", code, raw)
	}
	var rec1 MeshReconcileView
	_ = json.Unmarshal(raw, &rec1)
	preRestartFence := rec1.FencingToken

	// Capture live pre-crash replay hash, then simulate cold crash-restart!
	st1 := h1.storeFor(t, "acme")
	preReplay, err := st1.ReplayVerifiedFromReceipts(context.Background(), "ledger-core", expectedPub, "acme")
	if err != nil {
		t.Fatalf("pre-crash ReplayVerifiedFromReceipts: %v", err)
	}
	h1.closeFn()

	// Cold process 2 on same DataDir with brand-new empty lease.MemoryStore!
	signer2, err := NewMeshReceiptSigner(sk, "mesh-prod-key-1")
	if err != nil {
		t.Fatalf("signer2: %v", err)
	}
	h2 := mountMeshChaosApp(t, dir, clk, nil, signer2)
	st2 := h2.storeFor(t, "acme")

	// 1. Cold-restart replay matches pre-crash StateHash and live SQL placements byte-for-byte.
	postReplay, err := st2.ReplayVerifiedFromReceipts(context.Background(), "ledger-core", expectedPub, "acme")
	if err != nil {
		t.Fatalf("cold-restart ReplayVerifiedFromReceipts: %v", err)
	}
	if postReplay.StateHash != preReplay.StateHash {
		t.Fatalf("cold-restart StateHash diverged: %q != %q", postReplay.StateHash, preReplay.StateHash)
	}
	pl := postReplay.Placements["acme/ledger-core"]
	if pl == nil || len(pl.ActiveNodes) != 2 || pl.Evictions != 1 {
		t.Fatalf("unexpected cold-replayed placement: %+v", pl)
	}
	if _, evictedPresent := pl.ActiveNodes[victim1.NodeID]; evictedPresent {
		t.Fatalf("evicted node %s still active after cold replay", victim1.NodeID)
	}
	for _, live := range rec1.Placements {
		if _, ok := pl.ActiveNodes[live.NodeID]; !ok {
			t.Fatalf("live node %s missing from cold-replayed state %+v", live.NodeID, pl.ActiveNodes)
		}
	}

	// 2. Duplicate replay produces ZERO duplicate state transitions and identical StateHash!
	envelopes, err := st2.ListReceiptEnvelopes(context.Background(), "ledger-core")
	if err != nil {
		t.Fatalf("ListReceiptEnvelopes: %v", err)
	}
	duplicated := append(slices.Clone(envelopes), envelopes...)
	dupReplay, err := ReplayMeshReceipts(duplicated, expectedPub, "acme")
	if err != nil {
		t.Fatalf("duplicate ReplayMeshReceipts: %v", err)
	}
	if dupReplay.DuplicatesSkipped != len(envelopes) ||
		dupReplay.UniqueReceipts != len(envelopes) ||
		dupReplay.Placements["acme/ledger-core"].Evictions != 1 ||
		dupReplay.StateHash != postReplay.StateHash {
		t.Fatalf("duplicate replay caused drift: dup=%+v wantHash=%s", dupReplay, postReplay.StateHash)
	}

	// 3. Fail-closed tamper & trust rejections:
	// (a) nil expectedPub
	if _, err := ReplayMeshReceipts(envelopes, nil, "acme"); !errors.Is(err, ErrMeshReceiptSignatureInvalid) {
		t.Fatalf("replay nil expectedPub err = %v, want ErrMeshReceiptSignatureInvalid", err)
	}
	// (b) wrong expectedPub
	wrongSigner, _ := NewMeshReceiptSigner(nil, "attacker")
	if _, err := ReplayMeshReceipts(envelopes, wrongSigner.PublicKey(), "acme"); !errors.Is(err, ErrMeshReceiptSignatureInvalid) {
		t.Fatalf("replay wrong expectedPub err = %v, want ErrMeshReceiptSignatureInvalid", err)
	}
	// (c) cross-tenant expectedOrg mismatch
	if _, err := ReplayMeshReceipts(envelopes, expectedPub, "other-org"); !errors.Is(err, ErrMeshOrgMismatch) {
		t.Fatalf("replay org mismatch err = %v, want ErrMeshOrgMismatch", err)
	}
	// (d) tampered Finality (raw mutation)
	tamperedFinality := slices.Clone(envelopes)
	tamperedFinality[len(tamperedFinality)-1].Finality = MeshReceiptFinalitySettled
	if _, err := ReplayMeshReceipts(tamperedFinality, expectedPub, "acme"); !errors.Is(err, ErrInvalidMeshReceipt) {
		t.Fatalf("replay tampered Finality err = %v, want ErrInvalidMeshReceipt", err)
	}
	// (e) tampered Finality WITH recomputed ReceiptID (must STILL fail ML-DSA-65 verification!)
	tamperedFinalityReID := slices.Clone(envelopes)
	lastIdx := len(tamperedFinalityReID) - 1
	tamperedFinalityReID[lastIdx].Finality = MeshReceiptFinalityVerified
	reID, err := tamperedFinalityReID[lastIdx].ComputeReceiptID()
	if err != nil {
		t.Fatalf("ComputeReceiptID: %v", err)
	}
	tamperedFinalityReID[lastIdx].ReceiptID = reID
	if _, err := ReplayMeshReceipts(tamperedFinalityReID, expectedPub, "acme"); !errors.Is(err, ErrMeshReceiptSignatureInvalid) {
		t.Fatalf("replay tampered Finality+ReceiptID err = %v, want ErrMeshReceiptSignatureInvalid", err)
	}
	// (f) tampered ML-DSA-65 signature bitflip
	tamperedSig := slices.Clone(envelopes)
	tamperedSig[lastIdx].Signature = slices.Clone(envelopes[lastIdx].Signature)
	tamperedSig[lastIdx].Signature[0] ^= 0xff
	if _, err := ReplayMeshReceipts(tamperedSig, expectedPub, "acme"); !errors.Is(err, ErrMeshReceiptSignatureInvalid) {
		t.Fatalf("replay tampered signature err = %v, want ErrMeshReceiptSignatureInvalid", err)
	}

	// (g) Distinct properly signed receipt with DUPLICATE fencing token (==) rejected fail-closed!
	hiFence := postReplay.HighWaterFence[envelopes[lastIdx].LeaseKey]
	sameFenceEnv := buildMeshFailoverReceiptEnvelope(
		meshManifestRow{App: "ledger-core", Org: "acme", Revision: 1, ManifestDigest: pub.ManifestDigest, Manifest: pub.Manifest},
		MeshFailoverReceipt{
			ID: "fr-dup-fence", App: "ledger-core", EvictedNode: rec1.Placements[0].NodeID,
			ReplacementNode: "n-ap", FailureDomain: "ap-south-1", Reason: "node_offline", Status: FailoverStatusReplaced,
		},
		hiFence, 99, clk.Now().Add(time.Second),
	)
	if err := signer2.Sign(&sameFenceEnv); err != nil {
		t.Fatalf("sign sameFenceEnv: %v", err)
	}
	if _, err := ReplayMeshReceipts(append(slices.Clone(envelopes), sameFenceEnv), expectedPub, "acme"); !errors.Is(err, ErrMeshStaleFencingToken) {
		t.Fatalf("replay duplicate fencing token (==) err = %v, want ErrMeshStaleFencingToken", err)
	}

	// (h) Distinct properly signed receipt with LOWER fencing token (<) rejected fail-closed!
	lowerFenceEnv := buildMeshFailoverReceiptEnvelope(
		meshManifestRow{App: "ledger-core", Org: "acme", Revision: 1, ManifestDigest: pub.ManifestDigest, Manifest: pub.Manifest},
		MeshFailoverReceipt{
			ID: "fr-low-fence", App: "ledger-core", EvictedNode: rec1.Placements[0].NodeID,
			ReplacementNode: "n-ap", FailureDomain: "ap-south-1", Reason: "node_offline", Status: FailoverStatusReplaced,
		},
		hiFence-1, 100, clk.Now().Add(2*time.Second),
	)
	if err := signer2.Sign(&lowerFenceEnv); err != nil {
		t.Fatalf("sign lowerFenceEnv: %v", err)
	}
	if _, err := ReplayMeshReceipts(append(slices.Clone(envelopes), lowerFenceEnv), expectedPub, "acme"); !errors.Is(err, ErrMeshStaleFencingToken) {
		t.Fatalf("replay lower fencing token (<) err = %v, want ErrMeshStaleFencingToken", err)
	}

	// 4. Post-cold-restart failover continues strictly monotonically above preRestartFence!
	victim2 := rec1.Placements[0]
	registerNode(t, h2.app, adm, victim2.NodeID, map[string]any{
		"failureDomain":        victim2.FailureDomain,
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            200,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"status":               NodeStatusOffline,
	})
	clk.Advance(10 * time.Second)
	code, raw = meshReq(t, h2.app, http.MethodPost, "/v1/network/publish/ledger-core/reconcile", adm, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("post-restart reconcile = %d (%s)", code, raw)
	}
	var rec2 MeshReconcileView
	_ = json.Unmarshal(raw, &rec2)
	if rec2.FencingToken <= preRestartFence || len(rec2.Receipts) != 1 || rec2.Receipts[0].FencingToken <= preRestartFence {
		t.Fatalf("post-restart fence regressed: pre=%d post=%+v", preRestartFence, rec2)
	}

	// Full replay across BOTH pre-restart and post-restart receipts succeeds and matches live state!
	finalReplay, err := st2.ReplayVerifiedFromReceipts(context.Background(), "ledger-core", expectedPub, "acme")
	if err != nil {
		t.Fatalf("finalReplay: %v", err)
	}
	if finalReplay.Placements["acme/ledger-core"].Evictions != 2 {
		t.Fatalf("want 2 evictions across pre+post restart, got %+v", finalReplay.Placements["acme/ledger-core"])
	}

	// Verify SQLite closed-DB failure returns 503 cleanly.
	dbClosed, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	closedStore, err := openMeshStore(dbClosed)
	if err != nil {
		t.Fatalf("openMeshStore: %v", err)
	}
	_ = closedStore.Close()
	if _, _, _, _, err := closedStore.AppFenceAndTarget(context.Background(), "ledger-core", "acme"); err == nil {
		t.Fatal("expected error from closed meshStore")
	}
}

// 5. Red-3 Adversarial Regression Tests:
//   - Whitespace-mutated LeaseKey / OrgID / signed string fields and non-canonical
//     hex commitments fail closed in Validate(), VerifyMLDSA65(), and ReplayMeshReceipts();
//     SignMLDSA65 normalizes inputs before signing.
//   - Evicted/fenced node heartbeating with omitted fencingToken (0) fails closed
//     with 409 Conflict and stays evicted/fenced, while non-evicted nodes remain
//     backwards-compatible when omitting fencingToken.
//   - RenewPlacementSlot with fabricated future token (cur + 999) fails closed.
//   - PublishAndPlaceFenced and ReconcileFenced exceeding opts.FenceTop fail closed
//     with ErrMeshPlacementConflict and emit zero receipts.
func TestMeshChaosRed3AdversarialRegressions(t *testing.T) {
	t.Run("whitespace_and_hex_canonicalization_fail_closed", func(t *testing.T) {
		signer, err := NewMeshReceiptSigner(nil, " red3-signer ")
		if err != nil {
			t.Fatalf("NewMeshReceiptSigner: %v", err)
		}
		pub := signer.PublicKey()

		// SignMLDSA65 normalizes untrimmed strings and uppercase hex commitments before signing.
		inHex := strings.ToUpper(MeshSHA3Commitment([]byte("input")))
		outHex := strings.ToUpper(MeshSHA3Commitment([]byte("output")))
		workHex := strings.ToUpper(MeshSHA3Commitment([]byte("workload")))
		env := MeshReceiptEnvelope{
			ProtocolVersion:    " " + MeshReceiptProtocolVersionV1 + " ",
			ServiceKind:        MeshReceiptKindPlacement,
			NetworkID:          " hanzo-mesh ",
			OrgID:              " acme ",
			ProviderID:         " hanzo-network-mesh ",
			WorkerID:           " node-1 ",
			DeviceID:           " dev-1 ",
			JobID:              " job-1 ",
			AttemptID:          " 1 ",
			LeaseID:            " lease-1 ",
			LeaseKey:           " /hanzo/network/mesh/acme/pay ",
			FencingToken:       1,
			InputCommitment:    " " + inHex + " ",
			OutputCommitment:   " " + outHex + " ",
			WorkloadCommitment: " " + workHex + " ",
			Outcome:            MeshReceiptOutcomePlaced,
			Verification: MeshReceiptVerification{
				Placement: &MeshPlacementEvidence{
					App:    " pay ",
					NodeID: "node-1",
				},
			},
			Finality: MeshReceiptFinalityRecorded,
			IssuedAt: time.Date(2026, 12, 31, 5, 0, 0, 0, time.UTC),
		}
		if err := signer.Sign(&env); err != nil {
			t.Fatalf("Sign normalized envelope: %v", err)
		}
		if env.OrgID != "acme" || env.LeaseKey != "/hanzo/network/mesh/acme/pay" ||
			env.InputCommitment != strings.ToLower(inHex) ||
			env.Verification.Placement.App != "pay" {
			t.Fatalf("SignMLDSA65 did not normalize fields in place: %+v", env)
		}
		if err := env.Validate(); err != nil {
			t.Fatalf("Validate canonical envelope: %v", err)
		}
		if err := env.VerifyMLDSA65(pub); err != nil {
			t.Fatalf("VerifyMLDSA65 canonical envelope: %v", err)
		}
		if _, err := ReplayMeshReceipts([]MeshReceiptEnvelope{env}, pub, "acme"); err != nil {
			t.Fatalf("ReplayMeshReceipts canonical envelope: %v", err)
		}

		// Post-signing whitespace & uppercase hex mutations must ALL fail closed
		// in Validate(), VerifyMLDSA65(pub), AND ReplayMeshReceipts().
		mutations := []struct {
			name   string
			mutate func(*MeshReceiptEnvelope)
		}{
			{"padded_lease_key", func(e *MeshReceiptEnvelope) { e.LeaseKey = " " + e.LeaseKey + " " }},
			{"padded_org_id", func(e *MeshReceiptEnvelope) { e.OrgID = " " + e.OrgID + " " }},
			{"padded_provider_id", func(e *MeshReceiptEnvelope) { e.ProviderID = " " + e.ProviderID }},
			{"padded_network_id", func(e *MeshReceiptEnvelope) { e.NetworkID = e.NetworkID + "\t" }},
			{"padded_worker_id", func(e *MeshReceiptEnvelope) { e.WorkerID = " " + e.WorkerID }},
			{"padded_device_id", func(e *MeshReceiptEnvelope) { e.DeviceID = e.DeviceID + " " }},
			{"padded_job_id", func(e *MeshReceiptEnvelope) { e.JobID = " " + e.JobID }},
			{"padded_attempt_id", func(e *MeshReceiptEnvelope) { e.AttemptID = e.AttemptID + " " }},
			{"padded_lease_id", func(e *MeshReceiptEnvelope) { e.LeaseID = " " + e.LeaseID }},
			{"padded_signer_key_id", func(e *MeshReceiptEnvelope) { e.SignerKeyID = " " + e.SignerKeyID }},
			{"padded_signature_alg", func(e *MeshReceiptEnvelope) { e.SignatureAlg = e.SignatureAlg + " " }},
			{"uppercase_input_commitment", func(e *MeshReceiptEnvelope) { e.InputCommitment = strings.ToUpper(e.InputCommitment) }},
			{"uppercase_output_commitment", func(e *MeshReceiptEnvelope) { e.OutputCommitment = strings.ToUpper(e.OutputCommitment) }},
			{"uppercase_workload_commitment", func(e *MeshReceiptEnvelope) { e.WorkloadCommitment = strings.ToUpper(e.WorkloadCommitment) }},
		}
		for _, tc := range mutations {
			t.Run(tc.name, func(t *testing.T) {
				bad := env
				if env.Verification.Placement != nil {
					plCopy := *env.Verification.Placement
					bad.Verification.Placement = &plCopy
				}
				tc.mutate(&bad)

				if err := bad.Validate(); !errors.Is(err, ErrInvalidMeshReceipt) {
					t.Fatalf("Validate(%s) = %v, want ErrInvalidMeshReceipt", tc.name, err)
				}
				if err := bad.VerifyMLDSA65(pub); !errors.Is(err, ErrInvalidMeshReceipt) {
					t.Fatalf("VerifyMLDSA65(%s) = %v, want ErrInvalidMeshReceipt", tc.name, err)
				}
				if _, err := ReplayMeshReceipts([]MeshReceiptEnvelope{env, bad}, pub, "acme"); !errors.Is(err, ErrInvalidMeshReceipt) {
					t.Fatalf("ReplayMeshReceipts(%s) = %v, want ErrInvalidMeshReceipt", tc.name, err)
				}
			})
		}
	})

	t.Run("evicted_node_omitted_fencing_token_zero_rejected_409", func(t *testing.T) {
		clk := newMeshClock(time.Date(2026, 12, 31, 5, 10, 0, 0, time.UTC))
		h := mountMeshChaosApp(t, t.TempDir(), clk, nil, nil)
		adm := asOrgAdmin("acme")

		registerNode(t, h.app, adm, "evict-n1", map[string]any{
			"failureDomain": "us-west-1", "executionClasses": []string{ExecClassServer},
			"storageGB": 200, "availableHoursPerDay": 24, "trustTier": TrustTierOrg, "status": NodeStatusOnline,
		})
		registerNode(t, h.app, adm, "evict-n2", map[string]any{
			"failureDomain": "us-east-1", "executionClasses": []string{ExecClassServer},
			"storageGB": 200, "availableHoursPerDay": 24, "trustTier": TrustTierOrg, "status": NodeStatusOnline,
		})

		code, raw := meshReq(t, h.app, http.MethodPut, "/v1/network/publish/evict-app", adm, validMeshPublishBody(1, nil))
		if code != http.StatusOK {
			t.Fatalf("publish = %d (%s)", code, raw)
		}
		var pub MeshPublishView
		_ = json.Unmarshal(raw, &pub)
		evictedID := pub.Placements[0].NodeID
		evictedDom := pub.Placements[0].FailureDomain
		survivorID, survivorDom := "evict-n2", "us-east-1"
		if evictedID == "evict-n2" {
			survivorID, survivorDom = "evict-n1", "us-west-1"
		}

		// Expire primary heartbeat while survivor refreshes (omitting fencingToken is allowed for non-evicted node).
		clk.Advance(2 * time.Minute)
		registerNode(t, h.app, adm, survivorID, map[string]any{
			"failureDomain": survivorDom, "executionClasses": []string{ExecClassServer},
			"storageGB": 200, "availableHoursPerDay": 24, "trustTier": TrustTierOrg, "status": NodeStatusOnline,
		})

		// Reconcile evicts primary and sets its MinFencingToken to T2 > 0.
		code, raw = meshReq(t, h.app, http.MethodPost, "/v1/network/publish/evict-app/reconcile", adm, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("reconcile = %d (%s)", code, raw)
		}
		var rec MeshReconcileView
		_ = json.Unmarshal(raw, &rec)
		if len(rec.Receipts) != 1 || rec.Receipts[0].EvictedNode != evictedID {
			t.Fatalf("expected %s to be evicted, got %+v", evictedID, rec.Receipts)
		}

		// Evicted node heartbeating with OMITTED fencingToken (0) MUST fail closed with 409 Conflict!
		if code, body := meshReq(t, h.app, http.MethodPut, "/v1/network/mesh/nodes/"+evictedID, adm, map[string]any{
			"failureDomain":        evictedDom,
			"executionClasses":     []string{ExecClassServer},
			"storageGB":            200,
			"availableHoursPerDay": 24,
			"trustTier":            TrustTierOrg,
			"status":               NodeStatusOnline,
		}); code != http.StatusConflict {
			t.Fatalf("evicted node heartbeat with omitted fencingToken = %d (%s), want 409", code, body)
		}

		// Verify evicted node stayed evicted/fenced (still expired/unhealthy with MinFencingToken intact).
		st := h.storeFor(t, "acme")
		nodes, err := st.ListNodes(context.Background())
		if err != nil {
			t.Fatalf("ListNodes: %v", err)
		}
		var foundEvicted bool
		for _, n := range nodes {
			if n.NodeID == evictedID {
				foundEvicted = true
				if n.MinFencingToken == 0 || n.MinFencingToken != rec.Receipts[0].FencingToken {
					t.Fatalf("evicted node MinFencingToken = %d, want %d", n.MinFencingToken, rec.Receipts[0].FencingToken)
				}
				eff, _ := effectiveNodeStatus(n, clk.Now(), defaultHeartbeatTTL)
				if eff == NodeStatusOnline {
					t.Fatalf("evicted node should not have become online after rejected heartbeat")
				}
			}
		}
		if !foundEvicted {
			t.Fatalf("evicted node %s missing from store", evictedID)
		}

		// Non-evicted survivor (MinFencingToken == 0) omitting fencingToken remains backwards-compatible (200 OK).
		v := registerNode(t, h.app, adm, survivorID, map[string]any{
			"failureDomain": survivorDom, "executionClasses": []string{ExecClassServer},
			"storageGB": 200, "availableHoursPerDay": 24, "trustTier": TrustTierOrg, "status": NodeStatusOnline,
		})
		if !v.Healthy || v.FencingToken != rec.Receipts[0].FencingToken {
			t.Fatalf("non-evicted survivor heartbeat view unexpected: %+v", v)
		}
	})

	t.Run("renew_placement_slot_rejects_future_token", func(t *testing.T) {
		clk := newMeshClock(time.Date(2026, 12, 31, 5, 20, 0, 0, time.UTC))
		auth := NewMeshFencingAuthority(nil, "slot-auth", clk.Now)
		ctx := context.Background()

		grant, err := auth.ClaimPlacementSlot(ctx, "acme", "slot-app", "slot-0", "node-1", false, 60*time.Second)
		if err != nil {
			t.Fatalf("ClaimPlacementSlot: %v", err)
		}
		cur := grant.Base

		// Fabricated future token (cur + 999) and (cur + 1) must fail closed.
		if _, err := auth.RenewPlacementSlot(ctx, "acme", "slot-app", "slot-0", "node-1", cur+999, 60*time.Second); !errors.Is(err, ErrMeshStaleFencingToken) {
			t.Fatalf("RenewPlacementSlot(cur+999) err = %v, want ErrMeshStaleFencingToken", err)
		}
		if _, err := auth.RenewPlacementSlot(ctx, "acme", "slot-app", "slot-0", "node-1", cur+1, 60*time.Second); !errors.Is(err, ErrMeshStaleFencingToken) {
			t.Fatalf("RenewPlacementSlot(cur+1) err = %v, want ErrMeshStaleFencingToken", err)
		}
		// Exact current token still succeeds.
		renewed, err := auth.RenewPlacementSlot(ctx, "acme", "slot-app", "slot-0", "node-1", cur, 60*time.Second)
		if err != nil || renewed.Base != cur || renewed.Top != cur {
			t.Fatalf("RenewPlacementSlot(cur) failed: grant=%+v err=%v", renewed, err)
		}
	})

	t.Run("fence_top_bound_enforced_in_publish_and_reconcile", func(t *testing.T) {
		clk := newMeshClock(time.Date(2026, 12, 31, 5, 30, 0, 0, time.UTC))
		h := mountMeshChaosApp(t, t.TempDir(), clk, nil, nil)
		st := h.storeFor(t, "acme")
		ctx := context.Background()
		now := clk.Now()

		for _, n := range []struct{ id, dom string }{
			{"top-n1", "us-west-1"},
			{"top-n2", "us-east-1"},
			{"top-n3", "eu-west-1"},
			{"top-n4", "ap-south-1"},
		} {
			if _, err := st.UpsertNode(ctx, meshNodeRow{
				NodeID: n.id, Org: "acme", FailureDomain: n.dom,
				ExecutionClasses: []string{ExecClassServer}, StorageGB: 200, AvailableHoursPerDay: 24,
				TrustTier: TrustTierOrg, Status: NodeStatusOnline,
				LastHeartbeatAt: now, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("UpsertNode(%s): %v", n.id, err)
			}
		}

		manifest, digest, err := normalizeManifest(MeshApplicationManifest{
			App:     "top-bound-app",
			Version: "1.0.0",
			Policy: MeshPublishPolicy{
				Mode: PublishModePrivateMesh,
				Replication: MeshReplicationPolicy{
					Min:            2,
					FailureDomains: FailureDomainsIndependent,
				},
				Execution: MeshExecutionPolicy{
					Classes:        []string{ExecClassServer},
					Checkpointable: true,
					Migratable:     true,
				},
				Data: MeshDataPolicy{
					PublicArtifacts: PublicArtifactsPermitted,
					PrivateRecords:  PrivateRecordsAuthorizedNodesOnly,
					Credentials:     CredentialsNeverReplicate,
				},
			},
		})
		if err != nil {
			t.Fatalf("normalizeManifest: %v", err)
		}

		// Publish needs 2 tokens [1..2], but FenceTop is 1 -> must fail closed with ErrMeshPlacementConflict.
		if _, _, _, err := st.PublishAndPlaceFenced(ctx, "acme", manifest, digest, now, defaultHeartbeatTTL, MeshPlaceOptions{
			FenceBase: 1,
			FenceTop:  1,
		}); !errors.Is(err, ErrMeshPlacementConflict) {
			t.Fatalf("PublishAndPlaceFenced exceeding FenceTop err = %v, want ErrMeshPlacementConflict", err)
		}
		// Ensure no partial envelopes were persisted on failed PublishAndPlaceFenced.
		if envs, err := st.ListReceiptEnvelopes(ctx, "top-bound-app"); err != nil || len(envs) != 0 {
			t.Fatalf("failed PublishAndPlaceFenced persisted %d envelopes (err=%v), want 0", len(envs), err)
		}

		// Now publish cleanly with sufficient [1..2].
		mRow, active, _, err := st.PublishAndPlaceFenced(ctx, "acme", manifest, digest, now, defaultHeartbeatTTL, MeshPlaceOptions{
			FenceBase: 1,
			FenceTop:  2,
		})
		if err != nil || len(active) != 2 || mRow.FencingToken != 2 {
			t.Fatalf("PublishAndPlaceFenced [1..2] failed: mRow=%+v active=%d err=%v", mRow, len(active), err)
		}

		// Mark BOTH active replicas offline so ReconcileFenced needs 2 failover tokens [3..4].
		now2 := now.Add(10 * time.Second)
		for _, p := range active {
			if _, err := st.UpsertNode(ctx, meshNodeRow{
				NodeID: p.NodeID, Org: "acme", FailureDomain: p.FailureDomain,
				ExecutionClasses: []string{ExecClassServer}, StorageGB: 200, AvailableHoursPerDay: 24,
				TrustTier: TrustTierOrg, Status: NodeStatusOffline,
				LastHeartbeatAt: now2, UpdatedAt: now2,
			}); err != nil {
				t.Fatalf("mark %s offline: %v", p.NodeID, err)
			}
		}

		// ReconcileFenced with FenceBase=3, FenceTop=3 (needs 4 > 3) -> must fail closed with ErrMeshPlacementConflict.
		if _, _, _, err := st.ReconcileFenced(ctx, "acme", "top-bound-app", now2, defaultHeartbeatTTL, MeshReconcileOptions{
			FenceBase: 3,
			FenceTop:  3,
		}); !errors.Is(err, ErrMeshPlacementConflict) {
			t.Fatalf("ReconcileFenced exceeding FenceTop err = %v, want ErrMeshPlacementConflict", err)
		}
		// Ensure zero extra envelopes were persisted on failed ReconcileFenced.
		if envs, err := st.ListReceiptEnvelopes(ctx, "top-bound-app"); err != nil || len(envs) != 2 {
			t.Fatalf("failed ReconcileFenced persisted envelopes: got %d (err=%v), want 2", len(envs), err)
		}

		// ReconcileFenced with sufficient [3..4] succeeds cleanly.
		mRow2, _, recs, err := st.ReconcileFenced(ctx, "acme", "top-bound-app", now2, defaultHeartbeatTTL, MeshReconcileOptions{
			FenceBase: 3,
			FenceTop:  4,
		})
		if err != nil || len(recs) != 2 || mRow2.FencingToken != 4 {
			t.Fatalf("ReconcileFenced [3..4] failed: mRow=%+v recs=%d err=%v", mRow2, len(recs), err)
		}
	})
}
