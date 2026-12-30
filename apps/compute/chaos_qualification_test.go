// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package compute

import (
	"bytes"
	"context"
	"crypto/mldsa"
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

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/topology"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// chaosClock is a thread-safe deterministic clock for chaos & partition tests.
type chaosClock struct {
	mu  sync.Mutex
	now time.Time
}

func newChaosClock(start time.Time) *chaosClock {
	return &chaosClock{now: start.UTC()}
}

func (c *chaosClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *chaosClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// chaosFaultStore wraps any hanzo.ai/ha/lease.Store with deterministic,
// thread-safe fault injection for quorum loss, context deadlines, and targeted
// per-key/per-op mid-flight failures.
type chaosFaultStore struct {
	base lease.Store

	mu          sync.Mutex
	globalErr   error
	opErr       map[string]error
	keyOpErr    map[string]error
	keyOpCancel map[string]context.CancelFunc

	gets    atomic.Int64
	creates atomic.Int64
	casOps  atomic.Int64
}

func newChaosFaultStore(base lease.Store) *chaosFaultStore {
	if base == nil {
		base = lease.NewMemoryStore("chaos-base")
	}
	return &chaosFaultStore{
		base:        base,
		opErr:       make(map[string]error),
		keyOpErr:    make(map[string]error),
		keyOpCancel: make(map[string]context.CancelFunc),
	}
}

func (s *chaosFaultStore) SetGlobalFault(err error) {
	s.mu.Lock()
	s.globalErr = err
	s.mu.Unlock()
}

func (s *chaosFaultStore) SetOpFault(op string, err error) {
	s.mu.Lock()
	if err == nil {
		delete(s.opErr, op)
	} else {
		s.opErr[op] = err
	}
	s.mu.Unlock()
}

func (s *chaosFaultStore) SetKeyOpFault(op, key string, err error) {
	s.mu.Lock()
	k := op + ":" + key
	if err == nil {
		delete(s.keyOpErr, k)
	} else {
		s.keyOpErr[k] = err
	}
	s.mu.Unlock()
}

func (s *chaosFaultStore) SetKeyOpCancel(op, key string, cancel context.CancelFunc, err error) {
	s.mu.Lock()
	k := op + ":" + key
	if cancel == nil {
		delete(s.keyOpCancel, k)
	} else {
		s.keyOpCancel[k] = cancel
	}
	if err == nil {
		delete(s.keyOpErr, k)
	} else {
		s.keyOpErr[k] = err
	}
	s.mu.Unlock()
}

func (s *chaosFaultStore) ClearAll() {
	s.mu.Lock()
	s.globalErr = nil
	clear(s.opErr)
	clear(s.keyOpErr)
	clear(s.keyOpCancel)
	s.mu.Unlock()
}

func (s *chaosFaultStore) checkFault(ctx context.Context, op, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	cancelFn := s.keyOpCancel[op+":"+key]
	keyErr := s.keyOpErr[op+":"+key]
	opErr := s.opErr[op]
	globErr := s.globalErr
	s.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	if keyErr != nil {
		return keyErr
	}
	if opErr != nil {
		return opErr
	}
	if globErr != nil {
		return globErr
	}
	return nil
}

func (s *chaosFaultStore) Get(ctx context.Context, key string) (lease.Record, error) {
	s.gets.Add(1)
	if err := s.checkFault(ctx, "get", key); err != nil {
		return lease.Record{}, err
	}
	return s.base.Get(ctx, key)
}

func (s *chaosFaultStore) Create(ctx context.Context, key string, next lease.WriterLease) (bool, lease.Record, error) {
	s.creates.Add(1)
	if err := s.checkFault(ctx, "create", key); err != nil {
		return false, lease.Record{}, err
	}
	return s.base.Create(ctx, key, next)
}

func (s *chaosFaultStore) CompareAndSwap(ctx context.Context, key string, expectedModRev int64, next lease.WriterLease) (bool, lease.Record, error) {
	s.casOps.Add(1)
	if err := s.checkFault(ctx, "cas", key); err != nil {
		return false, lease.Record{}, err
	}
	return s.base.CompareAndSwap(ctx, key, expectedModRev, next)
}

type chaosAppHandle struct {
	app          *zip.App
	leases       *QuasarLeaseAuthority
	signer       *ComputeReceiptSigner
	stores       *cloud.OrgStore[*computeStore]
	reservations *cloud.OrgStore[*reservationStore]
}

func (h *chaosAppHandle) Close() {
	if h.stores != nil {
		_ = h.stores.CloseAll()
	}
	if h.reservations != nil {
		_ = h.reservations.CloseAll()
	}
}

func mountChaosApp(t *testing.T, dataDir string, store lease.Store, signer *ComputeReceiptSigner, clock func() time.Time) *chaosAppHandle {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	t.Setenv("COMPUTE_URL", "http://127.0.0.1:1")
	app := zip.New(zip.Config{Logger: luxlog.New("chaos-test")})
	app.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	resStores := cloud.NewOrgStore[*reservationStore](b, "compute", openReservationStore)
	leases := NewQuasarLeaseAuthority(store, "chaos-node", clock)
	if signer == nil {
		var err error
		signer, err = NewComputeReceiptSigner(nil, "chaos-signer")
		if err != nil {
			t.Fatalf("NewComputeReceiptSigner: %v", err)
		}
	}
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			backend:      newComputeBackend(stores, nil),
			store:        stores,
			bill:         cloud.NewMeter(cloud.Deps{}, "compute"),
			reservations: resStores,
			leases:       leases,
			receipts:     signer,
			clock:        clock,
		},
	}
	h := &chaosAppHandle{
		app:          app,
		leases:       leases,
		signer:       signer,
		stores:       stores,
		reservations: resStores,
	}
	t.Cleanup(h.Close)

	o := ops{s}
	g := app.Group("/v1/compute")
	g.Get("/fleet/reservations", o.listFleetReservations)
	g.Post("/fleet/reservations", o.createFleetReservation, zip.WithStatus(http.StatusCreated))
	g.Post("/fleet/reservations/:id/renew", o.renewFleetReservation)
	g.Delete("/fleet/reservations/:id", o.deleteFleetReservation)
	g.Get("/receipts", o.listComputeReceipts)
	g.Post("/fleet/jobs", o.submitFleetJob)
	mountGPURoutes(app, o)
	return h
}

func listReceiptsHTTP(t *testing.T, app *zip.App, org, user, query string) computeReceiptList {
	t.Helper()
	path := "/v1/compute/receipts"
	if query != "" {
		path += "?" + query
	}
	code, _, raw := doAs(t, app, http.MethodGet, path, org, user, "", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d (%s), want 200", path, code, raw)
	}
	var out computeReceiptList
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode receipts: %v", err)
	}
	return out
}

// 1. Quorum Loss Fail-Closed Qualification:
// Proves that both lease.ErrQuorumLost and context.DeadlineExceeded injected on
// claim, renew, release, and completion fail closed (HTTP 503 / ErrLeaseQuorumLost),
// grant ZERO conflicting leases, emit/persist ZERO receipts, preserve prior state,
// and cleanly resume with strictly monotonic fencing tokens once quorum recovers.
func TestChaosQuorumLossFailsClosed(t *testing.T) {
	clk := newChaosClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))

	p1 := lease.NewMemoryStore("quasar-p1")
	p2 := lease.NewMemoryStore("quasar-p2")
	p3 := lease.NewMemoryStore("quasar-p3")
	qs, err := lease.NewQuorumStore(topology.ProfileCFT3, p1, p2, p3)
	if err != nil {
		t.Fatalf("NewQuorumStore: %v", err)
	}
	faultStore := newChaosFaultStore(qs)

	h := mountChaosApp(t, t.TempDir(), faultStore, nil, clk.Now)
	pub := h.signer.PublicKey()
	machines(t, dgx, evo)
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {
			{
				Execution: tasks.ExecutionRef{WorkflowId: "job-quorum-1", RunId: "job-quorum-1"},
				Type:      tasks.TypeRef{Name: "research.bench"},
				TaskQueue: gpuQueuePrefix + dgxID,
				Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
			},
			{
				Execution: tasks.ExecutionRef{WorkflowId: "job-quorum-2", RunId: "job-quorum-2"},
				Type:      tasks.TypeRef{Name: "research.bench"},
				TaskQueue: gpuNamespace,
				Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
			},
		},
	})

	// Establish baseline healthy state: exclusive reservation on dgx + claimed job-quorum-1.
	code, _, raw := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{dgxID},
			"duration_seconds": 600,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("baseline reservation = %d (%s), want 201", code, raw)
	}
	var baseRes FleetReservation
	_ = json.Unmarshal(raw, &baseRes)
	if baseRes.FencingToken != 1 || baseRes.Receipt == nil {
		t.Fatalf("unexpected baseline reservation: %+v", baseRes)
	}

	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-1/claim",
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
			"device_id":            dgxID,
			"reservation_id":       baseRes.ID,
			"device_fencing_token": baseRes.FencingToken,
			"lease_seconds":        300,
		})
	if code != http.StatusOK {
		t.Fatalf("baseline job claim = %d (%s), want 200", code, raw)
	}
	var baseJob gpuJobLeaseOut
	_ = json.Unmarshal(raw, &baseJob)
	if baseJob.FencingToken != 1 || baseJob.Receipt == nil {
		t.Fatalf("unexpected baseline job claim: %+v", baseJob)
	}

	baselineReceiptCount := len(h.signer.Receipts())
	if baselineReceiptCount != 2 {
		t.Fatalf("baseline receipt count = %d, want 2", baselineReceiptCount)
	}

	assertAllOpsFailClosed503 := func(phase string, injectedErr error, useWriteOnly bool) {
		t.Helper()
		faultStore.ClearAll()
		if useWriteOnly {
			faultStore.SetOpFault("create", injectedErr)
			faultStore.SetOpFault("cas", injectedErr)
		} else {
			faultStore.SetGlobalFault(injectedErr)
		}

		// 1. Conflicting reservation on dgx AND fresh reservation on evo -> 503.
		if code, _, body := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
			"hanzo", "u-bob", "bob@hanzo.ai", false, adminOf("hanzo"), map[string]any{
				"targets":          []string{dgxID},
				"duration_seconds": 300,
			}); code != http.StatusServiceUnavailable && (!useWriteOnly || code != http.StatusConflict) {
			t.Fatalf("[%s] conflicting reservation = %d (%s), want 503", phase, code, body)
		}
		if code, _, body := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
			"hanzo", "u-bob", "bob@hanzo.ai", false, adminOf("hanzo"), map[string]any{
				"targets":          []string{evoID},
				"duration_seconds": 300,
			}); code != http.StatusServiceUnavailable {
			t.Fatalf("[%s] fresh reservation on evo = %d (%s), want 503", phase, code, body)
		}

		// 2. Claim on job-quorum-2 -> 503.
		if code, _, body := doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-2/claim",
			"hanzo", "u-bob", "bob@hanzo.ai", false, nil, map[string]any{
				"lease_seconds": 120,
			}); code != http.StatusServiceUnavailable {
			t.Fatalf("[%s] claim job-quorum-2 = %d (%s), want 503", phase, code, body)
		}

		// 3. Reservation renew & job renew -> 503.
		if code, _, body := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations/"+baseRes.ID+"/renew",
			"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
				"fencing_token":    baseRes.FencingToken,
				"duration_seconds": 600,
			}); code != http.StatusServiceUnavailable {
			t.Fatalf("[%s] renew reservation = %d (%s), want 503", phase, code, body)
		}
		if code, _, body := doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-1/renew",
			"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
				"fencing_token": baseJob.FencingToken,
				"lease_seconds": 300,
			}); code != http.StatusServiceUnavailable {
			t.Fatalf("[%s] renew job = %d (%s), want 503", phase, code, body)
		}

		// 4. Reservation release -> 503.
		if code, _, body := doAs(t, h.app, http.MethodDelete, "/v1/compute/fleet/reservations/"+baseRes.ID,
			"hanzo", "u-alice", "alice@hanzo.ai", false, map[string]string{
				"X-Fencing-Token": fmt.Sprintf("%d", baseRes.FencingToken),
			}, nil); code != http.StatusServiceUnavailable {
			t.Fatalf("[%s] release reservation = %d (%s), want 503", phase, code, body)
		}

		// 5. Job completion -> 503.
		if code, _, body := doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-1/complete",
			"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
				"fencing_token": baseJob.FencingToken,
				"status":        "succeeded",
				"result":        map[string]any{"ok": true},
			}); code != http.StatusServiceUnavailable {
			t.Fatalf("[%s] complete job = %d (%s), want 503", phase, code, body)
		}

		// 6. Direct QuasarLeaseAuthority calls fail closed with ErrLeaseQuorumLost (and preserve cause).
		ctx := context.Background()
		if _, _, err := h.leases.ClaimJobLease(ctx, JobClaimRequest{
			Org: "hanzo", JobID: "job-quorum-2", WorkerID: "u-bob", TTL: time.Minute,
		}); !errors.Is(err, ErrLeaseQuorumLost) || !errors.Is(err, injectedErr) {
			t.Fatalf("[%s] direct ClaimJobLease err = %v, want ErrLeaseQuorumLost wrapping %v", phase, err, injectedErr)
		}
		if _, err := h.leases.RenewJobLease(ctx, JobRenewRequest{
			Org: "hanzo", JobID: "job-quorum-1", WorkerID: "u-alice", PresentedToken: baseJob.FencingToken, TTL: time.Minute,
		}); !errors.Is(err, ErrLeaseQuorumLost) || !errors.Is(err, injectedErr) {
			t.Fatalf("[%s] direct RenewJobLease err = %v, want ErrLeaseQuorumLost wrapping %v", phase, err, injectedErr)
		}
		if _, _, err := h.leases.CompleteJobLease(ctx, JobCompleteRequest{
			Org: "hanzo", JobID: "job-quorum-1", WorkerID: "u-alice", PresentedToken: baseJob.FencingToken,
		}); !errors.Is(err, ErrLeaseQuorumLost) || !errors.Is(err, injectedErr) {
			t.Fatalf("[%s] direct CompleteJobLease err = %v, want ErrLeaseQuorumLost wrapping %v", phase, err, injectedErr)
		}
		if _, err := h.leases.ReleaseReservationFenced(ctx, "hanzo", baseRes.ID, []string{dgxID}, "u-alice", false, baseRes.FencingToken); !errors.Is(err, ErrLeaseQuorumLost) || !errors.Is(err, injectedErr) {
			t.Fatalf("[%s] direct ReleaseReservationFenced err = %v, want ErrLeaseQuorumLost wrapping %v", phase, err, injectedErr)
		}

		// 7. ZERO receipts emitted in memory and ZERO persisted in SQL; prior SQL reservation intact!
		if got := len(h.signer.Receipts()); got != baselineReceiptCount {
			t.Fatalf("[%s] signer emitted receipts during fault: got %d, want %d", phase, got, baselineReceiptCount)
		}
		persisted := listReceiptsHTTP(t, h.app, "hanzo", "u-alice", "")
		if persisted.Total != baselineReceiptCount {
			t.Fatalf("[%s] persisted receipts mutated during fault: got %d, want %d", phase, persisted.Total, baselineReceiptCount)
		}
		code, _, body := doAs(t, h.app, http.MethodGet, "/v1/compute/fleet/reservations",
			"hanzo", "u-alice", "", false, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("[%s] list reservations = %d", phase, code)
		}
		var rl reservationList
		_ = json.Unmarshal(body, &rl)
		if rl.Total != 1 || rl.Reservations[0].ID != baseRes.ID || rl.Reservations[0].Status != LeaseActive || rl.Reservations[0].FencingToken != baseRes.FencingToken {
			t.Fatalf("[%s] prior reservation corrupted during fault: %+v", phase, rl)
		}
	}

	// Phase A: Global ErrQuorumLost fault injection.
	assertAllOpsFailClosed503("global-ErrQuorumLost", lease.ErrQuorumLost, false)
	// Phase B: Global context.DeadlineExceeded fault injection.
	assertAllOpsFailClosed503("global-DeadlineExceeded", context.DeadlineExceeded, false)
	// Phase C: Write-phase (Create/CAS) context.DeadlineExceeded (Get succeeds, write hits deadline).
	assertAllOpsFailClosed503("write-DeadlineExceeded", context.DeadlineExceeded, true)

	// Phase D: Real QuorumStore minority partition (2/3 peers down -> 1/3 < quorum 2).
	faultStore.ClearAll()
	p2.SetAvailable(false)
	p3.SetAvailable(false)
	if code, _, body := doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-2/claim",
		"hanzo", "u-bob", "", false, nil, map[string]any{"lease_seconds": 60}); code != http.StatusServiceUnavailable {
		t.Fatalf("[quorum-store-partition] claim = %d (%s), want 503", code, body)
	}
	if len(h.signer.Receipts()) != baselineReceiptCount {
		t.Fatalf("[quorum-store-partition] unexpected receipt minted")
	}

	// Phase E: Quorum recovers (2/3 peers healthy) -> prior lease intact & clean acquisition resumes monotonically.
	p2.SetAvailable(true)
	// Prior reservation still blocks contender cleanly (409).
	if code, _, _ := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-bob", "bob@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets": []string{dgxID}, "duration_seconds": 300,
		}); code != http.StatusConflict {
		t.Fatalf("post-recovery conflicting reservation = %d, want 409", code)
	}

	// Renew reservation advances fencing token monotonically (1 -> 2).
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations/"+baseRes.ID+"/renew",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token": baseRes.FencingToken, "duration_seconds": 600,
		})
	if code != http.StatusOK {
		t.Fatalf("post-recovery reservation renew = %d (%s), want 200", code, raw)
	}
	var renewedRes FleetReservation
	_ = json.Unmarshal(raw, &renewedRes)
	if renewedRes.FencingToken <= baseRes.FencingToken || renewedRes.Receipt == nil {
		t.Fatalf("expected strictly higher fencing token + receipt after recovery, got %+v", renewedRes)
	}
	if err := renewedRes.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("post-recovery renew receipt invalid: %v", err)
	}

	// Renew & complete job-quorum-1 advances fencing token monotonically (1 -> 2 -> 3).
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-1/renew",
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
			"fencing_token": baseJob.FencingToken, "lease_seconds": 300,
		})
	if code != http.StatusOK {
		t.Fatalf("post-recovery job renew = %d (%s), want 200", code, raw)
	}
	var renewedJob gpuJobLeaseOut
	_ = json.Unmarshal(raw, &renewedJob)
	if renewedJob.FencingToken <= baseJob.FencingToken {
		t.Fatalf("post-recovery job renew token %d <= %d", renewedJob.FencingToken, baseJob.FencingToken)
	}

	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-1/complete",
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
			"fencing_token": renewedJob.FencingToken,
			"status":        "succeeded",
			"result":        map[string]any{"recovered": true},
		})
	if code != http.StatusOK {
		t.Fatalf("post-recovery job complete = %d (%s), want 200", code, raw)
	}
	var completedJob gpuJobLeaseOut
	_ = json.Unmarshal(raw, &completedJob)
	if completedJob.FencingToken <= renewedJob.FencingToken || completedJob.Receipt == nil {
		t.Fatalf("post-recovery job complete invalid: %+v", completedJob)
	}
	if err := completedJob.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("post-recovery completion receipt invalid: %v", err)
	}

	// Fresh acquisition on job-quorum-2 and evoID now succeeds cleanly!
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-quorum-2/claim",
		"hanzo", "u-bob", "bob@hanzo.ai", false, nil, map[string]any{"lease_seconds": 120})
	if code != http.StatusOK {
		t.Fatalf("post-recovery fresh claim job-quorum-2 = %d (%s), want 200", code, raw)
	}
	var job2 gpuJobLeaseOut
	_ = json.Unmarshal(raw, &job2)
	if job2.FencingToken == 0 || job2.Receipt == nil || job2.Receipt.VerifyMLDSA65(pub) != nil {
		t.Fatalf("post-recovery fresh claim invalid: %+v", job2)
	}
}

// 2. Network Partition & Stale Worker Fencing Qualification:
// Worker A acquires reservation + GPU job lease (T1), gets partitioned past TTL,
// Worker B legitimately takes over device + job with T2 > T1. Partitioned Worker A
// wakes up and attempts (a) lease renew, (b) job heartbeat/progress renew, (c) job
// completion/receipt submission, and (d) reservation release — ALL FOUR are rejected
// fail-closed with ZERO duplicate receipts or billing records, while Worker B's
// completion with T2 succeeds with a verified hanzo.receipt/v1 ML-DSA-65 receipt.
func TestChaosPartitionStaleWorkerFenced(t *testing.T) {
	clk := newChaosClock(time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC))
	h := mountChaosApp(t, t.TempDir(), nil, nil, clk.Now)
	pub := h.signer.PublicKey()

	// Capture every PoAI billing receipt dispatched asynchronously.
	prevSink := cloud.CurrentPoAIReceiptSink()
	var (
		sinkMu      sync.Mutex
		sinkRecords []cloud.ComputeOpReceipt
	)
	cloud.SetPoAIReceiptSink(func(_ context.Context, rec cloud.ComputeOpReceipt) {
		sinkMu.Lock()
		sinkRecords = append(sinkRecords, rec)
		sinkMu.Unlock()
	})
	t.Cleanup(func() { cloud.SetPoAIReceiptSink(prevSink) })

	machines(t, dgx)
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {{
			Execution: tasks.ExecutionRef{WorkflowId: "job-partition-1", RunId: "job-partition-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuQueuePrefix + dgxID,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
	})

	// 1. Worker A acquires exclusive device reservation (T1_res=1) and claims job (T1_job=1).
	code, _, raw := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-worker-a", "wa@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{dgxID},
			"duration_seconds": 60,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("worker A reservation = %d (%s), want 201", code, raw)
	}
	var resA FleetReservation
	_ = json.Unmarshal(raw, &resA)
	t1Res := resA.FencingToken

	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-partition-1/claim",
		"hanzo", "u-worker-a", "wa@hanzo.ai", false, nil, map[string]any{
			"worker_id":            "u-worker-a",
			"device_id":            dgxID,
			"reservation_id":       resA.ID,
			"device_fencing_token": t1Res,
			"lease_seconds":        60,
		})
	if code != http.StatusOK {
		t.Fatalf("worker A claim = %d (%s), want 200", code, raw)
	}
	var jobA gpuJobLeaseOut
	_ = json.Unmarshal(raw, &jobA)
	t1Job := jobA.FencingToken
	if t1Res != 1 || t1Job != 1 {
		t.Fatalf("expected initial tokens T1=(1,1), got res=%d job=%d", t1Res, t1Job)
	}

	// 2. Network partition: Worker A is isolated past its 60s lease TTL.
	clk.Advance(90 * time.Second)

	// 3. Worker B legitimately acquires dgx (T2_res > T1_res) and claims job-partition-1 (T2_job > T1_job).
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-worker-b", "wb@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{dgxID},
			"duration_seconds": 300,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("worker B takeover reservation = %d (%s), want 201", code, raw)
	}
	var resB FleetReservation
	_ = json.Unmarshal(raw, &resB)
	t2Res := resB.FencingToken
	if t2Res <= t1Res {
		t.Fatalf("worker B reservation token %d did not exceed T1=%d", t2Res, t1Res)
	}

	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-partition-1/claim",
		"hanzo", "u-worker-b", "wb@hanzo.ai", false, nil, map[string]any{
			"worker_id":            "u-worker-b",
			"device_id":            dgxID,
			"reservation_id":       resB.ID,
			"device_fencing_token": t2Res,
			"lease_seconds":        300,
		})
	if code != http.StatusOK {
		t.Fatalf("worker B takeover claim = %d (%s), want 200", code, raw)
	}
	var jobB gpuJobLeaseOut
	_ = json.Unmarshal(raw, &jobB)
	t2Job := jobB.FencingToken
	if t2Job <= t1Job || jobB.Attempt != 2 {
		t.Fatalf("worker B claim token=%d attempt=%d, want >%d and attempt 2", t2Job, jobB.Attempt, t1Job)
	}

	receiptsBeforeStale := len(h.signer.Receipts())
	persistedBeforeStale := listReceiptsHTTP(t, h.app, "hanzo", "u-worker-b", "").Total
	if receiptsBeforeStale != 4 || persistedBeforeStale != 4 {
		t.Fatalf("pre-stale receipt counts = (%d, %d), want (4, 4)", receiptsBeforeStale, persistedBeforeStale)
	}

	// 4. Partitioned Worker A wakes up and attempts ALL FOUR stale operations with T1:
	// (a) Reservation lease renew with T1 -> REJECTED 409 fail-closed!
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations/"+resA.ID+"/renew",
		"hanzo", "u-worker-a", "wa@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token":    t1Res,
			"duration_seconds": 300,
		})
	if code != http.StatusConflict {
		t.Fatalf("(a) stale worker A reservation renew = %d (%s), want 409", code, raw)
	}
	if _, err := h.leases.RenewDeviceLease(context.Background(), dgxID, "u-worker-a", resA.ID, t1Res, 5*time.Minute); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("(a) direct stale RenewDeviceLease err = %v, want ErrStaleFencingToken", err)
	}

	// (b) Job heartbeat/progress lease renew with T1 -> REJECTED 409 fail-closed!
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-partition-1/renew",
		"hanzo", "u-worker-a", "wa@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "u-worker-a",
			"fencing_token": t1Job,
			"lease_seconds": 120,
		})
	if code != http.StatusConflict {
		t.Fatalf("(b) stale worker A job heartbeat/renew = %d (%s), want 409", code, raw)
	}
	if _, err := h.leases.ValidateFencingToken(context.Background(), dgxID, resA.ID, t1Res); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("(b) direct stale ValidateFencingToken err = %v, want ErrStaleFencingToken", err)
	}

	// (c) Job completion / receipt submission with T1 -> REJECTED 409 fail-closed!
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-partition-1/complete",
		"hanzo", "u-worker-a", "wa@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "u-worker-a",
			"fencing_token": t1Job,
			"status":        "succeeded",
			"result":        map[string]any{"poison": "stale-worker-a"},
			"duration_ms":   9999,
			"gpu_seconds":   9.99,
		})
	if code != http.StatusConflict {
		t.Fatalf("(c) stale worker A completion = %d (%s), want 409", code, raw)
	}

	// (d) Reservation release with T1 -> REJECTED 409 fail-closed (both own expired resA and Worker B's resB)!
	code, _, raw = doAs(t, h.app, http.MethodDelete, "/v1/compute/fleet/reservations/"+resA.ID,
		"hanzo", "u-worker-a", "wa@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", t1Res),
		}, nil)
	if code != http.StatusConflict {
		t.Fatalf("(d) stale worker A release of expired/superseded resA = %d (%s), want 409", code, raw)
	}
	code, _, raw = doAs(t, h.app, http.MethodDelete, "/v1/compute/fleet/reservations/"+resB.ID,
		"hanzo", "u-worker-a", "wa@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", t1Res),
		}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("(d) stale worker A release of worker B's resB = %d (%s), want 403", code, raw)
	}

	// Verify ZERO duplicate receipts or billing records produced by stale Worker A!
	if got := len(h.signer.Receipts()); got != receiptsBeforeStale {
		t.Fatalf("stale worker A produced receipts: got %d, want %d", got, receiptsBeforeStale)
	}
	if got := listReceiptsHTTP(t, h.app, "hanzo", "u-worker-b", "").Total; got != persistedBeforeStale {
		t.Fatalf("stale worker A persisted receipts: got %d, want %d", got, persistedBeforeStale)
	}
	// Verify Worker B's device lease and job lease are completely undisturbed.
	flDev, ok, err := h.leases.InspectDeviceLease(context.Background(), dgxID)
	if err != nil || !ok || flDev.Released || flDev.ReservationID != resB.ID || flDev.FencingToken != t2Res {
		t.Fatalf("worker B device lease disturbed by stale worker A: (%+v, %v, %v)", flDev, ok, err)
	}

	// 5. Worker B completes job-partition-1 with T2 -> succeeds with verified hanzo.receipt/v1 ML-DSA-65 receipt!
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-partition-1/complete",
		"hanzo", "u-worker-b", "wb@hanzo.ai", false, nil, map[string]any{
			"worker_id":       "u-worker-b",
			"fencing_token":   t2Job,
			"status":          "succeeded",
			"result":          map[string]any{"verified": true, "tokens": 4096},
			"duration_ms":     5100,
			"gpu_seconds":     5.1,
			"idempotency_key": "complete-b-1",
		})
	if code != http.StatusOK {
		t.Fatalf("worker B complete = %d (%s), want 200", code, raw)
	}
	var doneB gpuJobLeaseOut
	_ = json.Unmarshal(raw, &doneB)
	if doneB.State != JobLeaseCompleted || doneB.FencingToken <= t2Job || doneB.Receipt == nil {
		t.Fatalf("unexpected worker B completion: %+v", doneB)
	}
	rcpt := doneB.Receipt
	if rcpt.ProtocolVersion != ComputeReceiptProtocolVersionV1 || rcpt.SignatureAlg != ComputeReceiptSignatureAlgMLDSA65 {
		t.Fatalf("unexpected receipt protocol/alg: %+v", rcpt)
	}
	if rcpt.Outcome != ReceiptOutcomeSucceeded || rcpt.WorkerID != "u-worker-b" || rcpt.FencingToken != doneB.FencingToken {
		t.Fatalf("unexpected completion receipt fields: %+v", rcpt)
	}
	if err := rcpt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("worker B completion receipt ML-DSA-65 verify failed: %v", err)
	}

	// Confirm strictly ONE completion receipt exists for job-partition-1 (zero double-settlement).
	jobReceipts := listReceiptsHTTP(t, h.app, "hanzo", "u-worker-b", "job_id=job-partition-1")
	completedCount := 0
	for _, r := range jobReceipts.Receipts {
		if r.Outcome == ReceiptOutcomeSucceeded || r.Outcome == ReceiptOutcomeFailed {
			completedCount++
			if r.WorkerID != "u-worker-b" || r.ReceiptID != rcpt.ReceiptID {
				t.Fatalf("unexpected terminal receipt: %+v", r)
			}
		}
	}
	if completedCount != 1 {
		t.Fatalf("terminal completion receipt count = %d, want strictly 1", completedCount)
	}

	// Verify PoAI billing sink never saw a completion record from stale Worker A.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sinkMu.Lock()
		n := len(sinkRecords)
		sinkMu.Unlock()
		if n >= 5 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sinkMu.Lock()
	for _, rec := range sinkRecords {
		if rec.OperationID == "compute.compute.succeeded" && rec.Actor != "u-worker-b" {
			t.Fatalf("stale worker billing record leaked to PoAI sink: %+v", rec)
		}
	}
	sinkMu.Unlock()
}

// 3. Concurrent Contention Storm & Mutual Exclusion Qualification:
// Spawns N=16 concurrent worker goroutines racing simultaneously under -race to
// claim the same exclusive GPU job (fresh + post-expiry re-claim) and the same
// exclusive device reservation. Proves strictly 1 winner with positive fencing token,
// N-1 clean 409 rejections with ZERO fencing_token / active_worker leakage, and 0 races.
func TestChaosConcurrentClaimContentionStorm(t *testing.T) {
	clk := newChaosClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	h := mountChaosApp(t, t.TempDir(), nil, nil, clk.Now)
	pub := h.signer.PublicKey()

	machines(t, dgx)
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {{
			Execution: tasks.ExecutionRef{WorkflowId: "job-storm-1", RunId: "job-storm-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuNamespace,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
	})

	const N = 16

	runJobStorm := func(phase string, wantAttempt int, minPrevToken uint64) gpuJobLeaseOut {
		t.Helper()
		var (
			wg        sync.WaitGroup
			winners   atomic.Int32
			conflicts atomic.Int32
			badErrs   atomic.Int32
			mu        sync.Mutex
			winner    gpuJobLeaseOut
			losers    []string
			errMsgs   []string
		)
		start := make(chan struct{})
		for i := range N {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				worker := fmt.Sprintf("u-storm-w%02d", idx)
				<-start
				code, hdr, raw := doAs(t, h.app, http.MethodPost, "/v1/gpus/queue/job-storm-1/claim",
					"hanzo", worker, worker+"@hanzo.ai", false, nil, map[string]any{
						"worker_id":     worker,
						"lease_seconds": 60,
					})
				switch code {
				case http.StatusOK:
					var out gpuJobLeaseOut
					if err := json.Unmarshal(raw, &out); err != nil {
						badErrs.Add(1)
						mu.Lock()
						errMsgs = append(errMsgs, fmt.Sprintf("decode winner: %v", err))
						mu.Unlock()
						return
					}
					winners.Add(1)
					mu.Lock()
					winner = out
					mu.Unlock()
				case http.StatusConflict:
					if hdr.Get("Retry-After") == "" {
						badErrs.Add(1)
						mu.Lock()
						errMsgs = append(errMsgs, fmt.Sprintf("409 missing Retry-After: %s", raw))
						mu.Unlock()
						return
					}
					conflicts.Add(1)
					mu.Lock()
					losers = append(losers, string(raw))
					mu.Unlock()
				default:
					badErrs.Add(1)
					mu.Lock()
					errMsgs = append(errMsgs, fmt.Sprintf("unexpected status %d: %s", code, raw))
					mu.Unlock()
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if badErrs.Load() != 0 {
			t.Fatalf("[%s] unexpected errors: %v", phase, errMsgs)
		}
		if winners.Load() != 1 || conflicts.Load() != N-1 {
			t.Fatalf("[%s] winners=%d conflicts=%d, want 1 and %d", phase, winners.Load(), conflicts.Load(), N-1)
		}
		if winner.FencingToken == 0 || winner.FencingToken <= minPrevToken || winner.Attempt != wantAttempt {
			t.Fatalf("[%s] invalid winner lease: %+v (want token > %d, attempt %d)", phase, winner, minPrevToken, wantAttempt)
		}
		if winner.Receipt == nil || winner.Receipt.VerifyMLDSA65(pub) != nil {
			t.Fatalf("[%s] winner receipt missing or invalid: %+v", phase, winner.Receipt)
		}
		for _, body := range losers {
			for _, forbidden := range []string{"fencing_token", "active_worker", winner.WorkerID} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("[%s] 409 response leaked %q: %s", phase, forbidden, body)
				}
			}
		}
		return winner
	}

	// Sub-storm 1: Fresh N=16 claim race on job-storm-1.
	w1 := runJobStorm("fresh-claim-storm", 1, 0)
	if r := listReceiptsHTTP(t, h.app, "hanzo", w1.WorkerID, "job_id=job-storm-1"); r.Total != 1 {
		t.Fatalf("after fresh storm, persisted receipts = %d, want 1", r.Total)
	}

	// Sub-storm 2: Post-expiry N=16 re-claim race on job-storm-1 (CAS path).
	clk.Advance(75 * time.Second)
	w2 := runJobStorm("post-expiry-reclaim-storm", 2, w1.FencingToken)
	if r := listReceiptsHTTP(t, h.app, "hanzo", w2.WorkerID, "job_id=job-storm-1"); r.Total != 2 {
		t.Fatalf("after post-expiry storm, persisted receipts = %d, want 2", r.Total)
	}

	// Sub-storm 3: Exclusive device reservation N=16 contention storm over HTTP.
	var (
		wg        sync.WaitGroup
		created   atomic.Int32
		conflicts atomic.Int32
		badErrs   atomic.Int32
		mu        sync.Mutex
		winRes    FleetReservation
		loseBody  []string
	)
	start := make(chan struct{})
	for i := range N {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			user := fmt.Sprintf("u-dev-w%02d", idx)
			<-start
			code, hdr, raw := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
				"hanzo", user, user+"@hanzo.ai", false, adminOf("hanzo"), map[string]any{
					"targets":          []string{dgxID},
					"duration_seconds": 300,
					"exclusive":        true,
				})
			switch code {
			case http.StatusCreated:
				var res FleetReservation
				if err := json.Unmarshal(raw, &res); err != nil {
					badErrs.Add(1)
					return
				}
				created.Add(1)
				mu.Lock()
				winRes = res
				mu.Unlock()
			case http.StatusConflict:
				if hdr.Get("Retry-After") == "" {
					badErrs.Add(1)
					return
				}
				conflicts.Add(1)
				mu.Lock()
				loseBody = append(loseBody, string(raw))
				mu.Unlock()
			default:
				badErrs.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if badErrs.Load() != 0 || created.Load() != 1 || conflicts.Load() != N-1 {
		t.Fatalf("device storm: created=%d conflicts=%d bad=%d, want 1/%d/0", created.Load(), conflicts.Load(), badErrs.Load(), N-1)
	}
	if winRes.FencingToken == 0 || winRes.Receipt == nil || winRes.Receipt.VerifyMLDSA65(pub) != nil {
		t.Fatalf("device storm winner invalid: %+v", winRes)
	}
	for _, body := range loseBody {
		for _, forbidden := range []string{"fencing_token", "active_worker"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("device storm 409 leaked %q: %s", forbidden, body)
			}
		}
	}
}

// 4. Atomic Multi-Device / Gang Reservation Rollback Qualification:
// Requests a 4-device gang reservation where device #3 is already leased (or fails
// mid-acquire due to context deadline, or fails mid-renew due to fault injection).
// Proves devices #1 and #2 are atomically rolled back with ZERO leaked locks so
// another tenant/job can immediately reserve devices #1 and #2.
func TestChaosGangReservationAtomicRollback(t *testing.T) {
	const (
		gangDev1ID = "dev_11111111111111111111111111111111"
		gangDev2ID = "dev_22222222222222222222222222222222"
		gangDev3ID = "dev_33333333333333333333333333333333"
		gangDev4ID = "dev_44444444444444444444444444444444"
	)
	gangDevices := []client.HostDevice{
		{ID: gangDev1ID, Name: "gang-1", Owner: "u-gang", Fleet: true},
		{ID: gangDev2ID, Name: "gang-2", Owner: "u-gang", Fleet: true},
		{ID: gangDev3ID, Name: "gang-3", Owner: "u-gang", Fleet: true},
		{ID: gangDev4ID, Name: "gang-4", Owner: "u-gang", Fleet: true},
	}

	clk := newChaosClock(time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC))
	faultStore := newChaosFaultStore(nil)
	h := mountChaosApp(t, t.TempDir(), faultStore, nil, clk.Now)
	pub := h.signer.PublicKey()

	stubOrgDevices(t, map[string][]client.HostDevice{
		"hanzo":  gangDevices,
		"globex": gangDevices,
	})

	// Sub-scenario A: Device #3 is already leased -> gang request across all 4 devices
	// fails 409 and atomically rolls back devices #1 and #2 with ZERO leaked locks.
	code, _, raw := doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-blocker", "blocker@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{gangDev3ID},
			"duration_seconds": 600,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("blocker reserve dev3 = %d (%s), want 201", code, raw)
	}
	var blockerRes FleetReservation
	_ = json.Unmarshal(raw, &blockerRes)
	receiptsAfterBlocker := len(h.signer.Receipts())

	// Request gang reservation in unsorted order to verify canonical sorted lock acquisition.
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-gang", "gang@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{gangDev4ID, gangDev2ID, gangDev1ID, gangDev3ID},
			"duration_seconds": 600,
			"exclusive":        true,
		})
	if code != http.StatusConflict {
		t.Fatalf("gang reservation with dev3 busy = %d (%s), want 409", code, raw)
	}
	if len(h.signer.Receipts()) != receiptsAfterBlocker {
		t.Fatalf("failed gang reservation emitted receipt: got %d, want %d", len(h.signer.Receipts()), receiptsAfterBlocker)
	}

	// Verify dev1 & dev2 have ZERO active locks in Quasar; dev3 still held by blocker; dev4 untouched.
	for _, dev := range []string{gangDev1ID, gangDev2ID} {
		fl, ok, err := h.leases.InspectDeviceLease(context.Background(), dev)
		if err != nil {
			t.Fatalf("InspectDeviceLease(%s): %v", dev, err)
		}
		if ok && !fl.Released {
			t.Fatalf("device %s leaked active lock after gang rollback: %+v", dev, fl)
		}
	}
	if fl3, ok, err := h.leases.InspectDeviceLease(context.Background(), gangDev3ID); err != nil || !ok || fl3.Released || fl3.ReservationID != blockerRes.ID {
		t.Fatalf("dev3 blocker lease disturbed: (%+v, %v, %v)", fl3, ok, err)
	}
	if fl4, ok, err := h.leases.InspectDeviceLease(context.Background(), gangDev4ID); err != nil || ok {
		t.Fatalf("dev4 should never have been touched: (%+v, %v, %v)", fl4, ok, err)
	}

	// Another tenant ("globex") immediately reserves dev1 & dev2 -> MUST succeed 201!
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"globex", "u-tenant2", "t2@globex.io", false, adminOf("globex"), map[string]any{
			"targets":          []string{gangDev1ID, gangDev2ID},
			"duration_seconds": 300,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("other tenant immediate reserve of dev1+dev2 = %d (%s), want 201", code, raw)
	}
	var tenant2Res FleetReservation
	_ = json.Unmarshal(raw, &tenant2Res)

	// Release blocker (dev3) and tenant2 (dev1+dev2) so all 4 devices are free for Sub-scenario B.
	if code, _, raw := doAs(t, h.app, http.MethodDelete, "/v1/compute/fleet/reservations/"+blockerRes.ID,
		"hanzo", "u-blocker", "blocker@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", blockerRes.FencingToken),
		}, nil); code != http.StatusOK {
		t.Fatalf("release blocker = %d (%s)", code, raw)
	}
	if code, _, raw := doAs(t, h.app, http.MethodDelete, "/v1/compute/fleet/reservations/"+tenant2Res.ID,
		"globex", "u-tenant2", "t2@globex.io", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", tenant2Res.FencingToken),
		}, nil); code != http.StatusOK {
		t.Fatalf("release tenant2 = %d (%s)", code, raw)
	}

	// Sub-scenario B: Mid-acquire context cancellation/deadline on device #3 ->
	// rollback MUST still release devices #1 and #2 via context.WithoutCancel!
	dev3Key, _ := QuasarDeviceLeaseKey(gangDev3ID)
	reqCtx, cancelReq := context.WithCancel(context.Background())
	faultStore.SetKeyOpCancel("cas", dev3Key, cancelReq, context.DeadlineExceeded)

	_, err := h.leases.AcquireReservation(reqCtx, ReservationLeaseRequest{
		Org:           "hanzo",
		ReservationID: "res-gang-ctx-cancel",
		Targets:       []string{gangDev1ID, gangDev2ID, gangDev3ID, gangDev4ID},
		Holder:        "u-gang",
		Exclusive:     true,
		TTL:           5 * time.Minute,
	})
	if !errors.Is(err, ErrLeaseQuorumLost) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mid-acquire deadline err = %v, want ErrLeaseQuorumLost wrapping context.DeadlineExceeded", err)
	}
	faultStore.ClearAll()

	// Verify dev1 & dev2 were rolled back even though reqCtx was canceled!
	for _, dev := range []string{gangDev1ID, gangDev2ID} {
		fl, ok, ierr := h.leases.InspectDeviceLease(context.Background(), dev)
		if ierr != nil {
			t.Fatalf("InspectDeviceLease(%s): %v", dev, ierr)
		}
		if ok && !fl.Released {
			t.Fatalf("device %s leaked active lock after ctx-deadline gang rollback: %+v", dev, fl)
		}
	}

	// Another tenant immediately acquires dev1 & dev2 cleanly, then releases.
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"globex", "u-tenant2", "t2@globex.io", false, adminOf("globex"), map[string]any{
			"targets":          []string{gangDev1ID, gangDev2ID},
			"duration_seconds": 300,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("other tenant reserve after ctx-cancel rollback = %d (%s), want 201", code, raw)
	}
	var tenant2ResB FleetReservation
	_ = json.Unmarshal(raw, &tenant2ResB)
	if code, _, raw := doAs(t, h.app, http.MethodDelete, "/v1/compute/fleet/reservations/"+tenant2ResB.ID,
		"globex", "u-tenant2", "t2@globex.io", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", tenant2ResB.FencingToken),
		}, nil); code != http.StatusOK {
		t.Fatalf("release tenant2ResB = %d (%s)", code, raw)
	}

	// Sub-scenario C: 4-device gang reservation mid-renew fault injection on device #3 ->
	// devices #1 and #2 roll back to original expiration window with ZERO split-brain!
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-gang", "gang@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{gangDev1ID, gangDev2ID, gangDev3ID, gangDev4ID},
			"duration_seconds": 300,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("healthy 4-device gang acquire = %d (%s), want 201", code, raw)
	}
	var gangRes FleetReservation
	_ = json.Unmarshal(raw, &gangRes)
	origExp, err := time.Parse(time.RFC3339, gangRes.ExpiresAt)
	if err != nil {
		t.Fatalf("parse origExp: %v", err)
	}
	receiptsBeforeRenew := len(h.signer.Receipts())

	clk.Advance(time.Minute)
	faultStore.SetKeyOpFault("cas", dev3Key, lease.ErrQuorumLost)

	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations/"+gangRes.ID+"/renew",
		"hanzo", "u-gang", "gang@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token":    gangRes.FencingToken,
			"duration_seconds": 1200,
		})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("mid-renew dev3 fault = %d (%s), want 503", code, raw)
	}
	if len(h.signer.Receipts()) != receiptsBeforeRenew {
		t.Fatalf("failed mid-renew emitted receipt")
	}
	faultStore.ClearAll()

	// ALL 4 devices must match origExp (devices #1 and #2 rolled back cleanly!).
	for _, dev := range []string{gangDev1ID, gangDev2ID, gangDev3ID, gangDev4ID} {
		fl, ok, ierr := h.leases.InspectDeviceLease(context.Background(), dev)
		if ierr != nil || !ok || fl.Released || !fl.ExpiresAt.Equal(origExp) {
			t.Fatalf("device %s expiration split-brain after mid-renew rollback: (%+v, %v, %v), want exp=%s", dev, fl, ok, ierr, origExp)
		}
	}

	// Once fault clears, renewing with the original token succeeds uniformly across all 4 devices.
	code, _, raw = doAs(t, h.app, http.MethodPost, "/v1/compute/fleet/reservations/"+gangRes.ID+"/renew",
		"hanzo", "u-gang", "gang@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token":    gangRes.FencingToken,
			"duration_seconds": 1200,
		})
	if code != http.StatusOK {
		t.Fatalf("healthy gang renew after rollback = %d (%s), want 200", code, raw)
	}
	var renewedGang FleetReservation
	_ = json.Unmarshal(raw, &renewedGang)
	if renewedGang.FencingToken <= gangRes.FencingToken || renewedGang.Receipt == nil || renewedGang.Receipt.VerifyMLDSA65(pub) != nil {
		t.Fatalf("unexpected renewed gang reservation: %+v", renewedGang)
	}
	wantNewExp := clk.Now().Add(1200 * time.Second)
	for _, dev := range []string{gangDev1ID, gangDev2ID, gangDev3ID, gangDev4ID} {
		fl, ok, ierr := h.leases.InspectDeviceLease(context.Background(), dev)
		if ierr != nil || !ok || !fl.ExpiresAt.Equal(wantNewExp) {
			t.Fatalf("device %s post-recovery expiry = (%+v, %v, %v), want %s", dev, fl, ok, ierr, wantNewExp)
		}
	}
}

// 5. Crash-Restart Deterministic Replay & Receipt Verification Qualification:
// Simulates a full process crash and cold restart (fresh store, controller, and
// receipt signer reloaded from the same deterministic seed + SQLite data dir),
// then replays persisted ML-DSA-65 receipts via ReplayComputeReceipts.
// Proves: (a) valid receipts verify offline with exact expectedPub & signed Finality
// yielding identical StateHash, (b) tampered Finality/ReceiptID or missing/wrong
// expectedPub fails closed, and (c) replaying same or lower fencing token (<=) is
// strictly rejected with ErrStaleFencingToken (zero double-settlement).
func TestChaosCrashRestartDeterministicReplay(t *testing.T) {
	const deterministicSeed = "fedcba98765432100123456789abcdeffedcba98765432100123456789abcdef"
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_SEED", deterministicSeed)
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_ID", "chaos-restart-key-1")

	dataDir := t.TempDir()
	clk := newChaosClock(time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC))

	machines(t, dgx)
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {{
			Execution: tasks.ExecutionRef{WorkflowId: "job-replay-1", RunId: "job-replay-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuQueuePrefix + dgxID,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
	})

	// ── Process 1 (pre-crash) ────────────────────────────────────────────────
	signer1, err := NewComputeReceiptSignerFromEnv()
	if err != nil {
		t.Fatalf("signer1: %v", err)
	}
	pub1 := signer1.PublicKey()
	proc1 := mountChaosApp(t, dataDir, nil, signer1, clk.Now)

	// Run full reservation + job lifecycle to emit & persist 5 signed ML-DSA-65 receipts.
	code, _, raw := doAs(t, proc1.app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets": []string{dgxID}, "duration_seconds": 600, "exclusive": true,
		})
	if code != http.StatusCreated {
		t.Fatalf("proc1 reserve = %d (%s)", code, raw)
	}
	var res1 FleetReservation
	_ = json.Unmarshal(raw, &res1)

	clk.Advance(10 * time.Second)
	code, _, raw = doAs(t, proc1.app, http.MethodPost, "/v1/compute/fleet/reservations/"+res1.ID+"/renew",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token": res1.FencingToken, "duration_seconds": 900,
		})
	if code != http.StatusOK {
		t.Fatalf("proc1 renew res = %d (%s)", code, raw)
	}
	var res2 FleetReservation
	_ = json.Unmarshal(raw, &res2)

	clk.Advance(10 * time.Second)
	code, _, raw = doAs(t, proc1.app, http.MethodPost, "/v1/gpus/queue/job-replay-1/claim",
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
			"device_id":            dgxID,
			"reservation_id":       res2.ID,
			"device_fencing_token": res2.FencingToken,
			"lease_seconds":        300,
		})
	if code != http.StatusOK {
		t.Fatalf("proc1 claim job = %d (%s)", code, raw)
	}
	var jobClaim gpuJobLeaseOut
	_ = json.Unmarshal(raw, &jobClaim)

	clk.Advance(10 * time.Second)
	code, _, raw = doAs(t, proc1.app, http.MethodPost, "/v1/gpus/queue/job-replay-1/complete",
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
			"fencing_token": jobClaim.FencingToken,
			"status":        "succeeded",
			"result":        map[string]any{"score": 0.99},
			"duration_ms":   10000,
			"gpu_seconds":   10.0,
		})
	if code != http.StatusOK {
		t.Fatalf("proc1 complete job = %d (%s)", code, raw)
	}
	var jobDone gpuJobLeaseOut
	_ = json.Unmarshal(raw, &jobDone)

	clk.Advance(10 * time.Second)
	code, _, raw = doAs(t, proc1.app, http.MethodDelete, "/v1/compute/fleet/reservations/"+res2.ID,
		"hanzo", "u-alice", "alice@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", res2.FencingToken),
		}, nil)
	if code != http.StatusOK {
		t.Fatalf("proc1 release res = %d (%s)", code, raw)
	}
	var resRel FleetReservation
	_ = json.Unmarshal(raw, &resRel)

	preCrashLog := signer1.Receipts()
	if len(preCrashLog) != 5 {
		t.Fatalf("preCrashLog len = %d, want 5", len(preCrashLog))
	}
	preReplay, err := ReplayComputeReceipts(preCrashLog, pub1)
	if err != nil {
		t.Fatalf("pre-crash ReplayComputeReceipts: %v", err)
	}

	// Simulate abrupt process crash: close all handles and discard Process 1 in-memory state.
	proc1.Close()

	// ── Process 2 (fresh restart from disk + deterministic key seed) ─────────
	signer2, err := NewComputeReceiptSignerFromEnv()
	if err != nil {
		t.Fatalf("signer2: %v", err)
	}
	expectedPub := signer2.PublicKey()
	if !bytes.Equal(pub1.Bytes(), expectedPub.Bytes()) {
		t.Fatal("restarted signer public key did not match pre-crash public key")
	}
	proc2 := mountChaosApp(t, dataDir, nil, signer2, clk.Now)
	if len(signer2.Receipts()) != 0 {
		t.Fatalf("fresh restarted signer should start with 0 in-memory receipts, got %d", len(signer2.Receipts()))
	}

	// Reload persisted receipts from SQLite via Process 2 and sort chronologically for replay.
	persisted := listReceiptsHTTP(t, proc2.app, "hanzo", "u-alice", "")
	if persisted.Total != 5 {
		t.Fatalf("restarted persisted receipts total = %d, want 5", persisted.Total)
	}
	chrono := slices.Clone(persisted.Receipts)
	slices.SortFunc(chrono, func(a, b ComputeReceiptEnvelope) int {
		if a.IssuedAt.Before(b.IssuedAt) {
			return -1
		}
		if a.IssuedAt.After(b.IssuedAt) {
			return 1
		}
		if a.FencingToken < b.FencingToken {
			return -1
		}
		if a.FencingToken > b.FencingToken {
			return 1
		}
		return strings.Compare(a.ReceiptID, b.ReceiptID)
	})

	// (a) Valid receipts verify offline with exact expectedPub and signed Finality,
	// reproducing the exact pre-crash StateHash & high-water fencing tokens!
	for i, r := range chrono {
		if r.ProtocolVersion != ComputeReceiptProtocolVersionV1 {
			t.Fatalf("receipt[%d] protocol = %q, want %q", i, r.ProtocolVersion, ComputeReceiptProtocolVersionV1)
		}
		if r.Finality != ReceiptFinalityRecorded {
			t.Fatalf("receipt[%d] finality = %q, want %q", i, r.Finality, ReceiptFinalityRecorded)
		}
		if err := r.VerifyMLDSA65(expectedPub); err != nil {
			t.Fatalf("receipt[%d] offline VerifyMLDSA65 failed: %v", i, err)
		}
	}
	postReplay, err := ReplayComputeReceipts(chrono, expectedPub)
	if err != nil {
		t.Fatalf("post-restart ReplayComputeReceipts: %v", err)
	}
	if postReplay.StateHash == "" || postReplay.StateHash != preReplay.StateHash {
		t.Fatalf("deterministic replay StateHash diverged: pre=%q post=%q", preReplay.StateHash, postReplay.StateHash)
	}
	if postReplay.HighWaterFence[resRel.LeaseKey] != resRel.FencingToken {
		t.Fatalf("replayed res high-water = %d, want %d", postReplay.HighWaterFence[resRel.LeaseKey], resRel.FencingToken)
	}
	if postReplay.HighWaterFence[jobDone.LeaseKey] != jobDone.FencingToken {
		t.Fatalf("replayed job high-water = %d, want %d", postReplay.HighWaterFence[jobDone.LeaseKey], jobDone.FencingToken)
	}
	// Exact duplicate receipt in replay log is deduplicated idempotently with identical StateHash.
	withExactDup := append(slices.Clone(chrono), chrono[len(chrono)-1])
	dupReplay, err := ReplayComputeReceipts(withExactDup, expectedPub)
	if err != nil || dupReplay.StateHash != postReplay.StateHash || dupReplay.DuplicatesSkipped != 1 {
		t.Fatalf("idempotent duplicate replay failed: (%+v, %v)", dupReplay, err)
	}

	// (b) Tampered Finality, tampered ReceiptID, or missing/wrong expectedPub MUST fail closed!
	// b1. Tampered Finality (with original ReceiptID) -> rejected.
	tamperedFinality := cloneComputeReceipt(chrono[3])
	tamperedFinality.Finality = ReceiptFinalityVerified
	if err := tamperedFinality.VerifyMLDSA65(expectedPub); err == nil {
		t.Fatal("tampered Finality verified, want error")
	}
	badLog := slices.Clone(chrono)
	badLog[3] = tamperedFinality
	if _, err := ReplayComputeReceipts(badLog, expectedPub); err == nil {
		t.Fatal("ReplayComputeReceipts accepted tampered Finality, want error")
	}
	// b2. Tampered Finality even with attacker-recomputed ReceiptID -> ML-DSA-65 signature fails!
	recomputedID, err := tamperedFinality.ComputeReceiptID()
	if err != nil {
		t.Fatal(err)
	}
	tamperedFinality.ReceiptID = recomputedID
	if err := tamperedFinality.VerifyMLDSA65(expectedPub); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("tampered Finality w/ recomputed ID err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}
	badLog[3] = tamperedFinality
	if _, err := ReplayComputeReceipts(badLog, expectedPub); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("ReplayComputeReceipts tampered Finality w/ recomputed ID err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}

	// b3. Tampered ReceiptID (mutated or empty) -> fails closed with ErrInvalidComputeReceipt.
	tamperedID := cloneComputeReceipt(chrono[3])
	tamperedID.ReceiptID = "rcpt-00000000000000000000000000000000"
	if err := tamperedID.VerifyMLDSA65(expectedPub); !errors.Is(err, ErrInvalidComputeReceipt) {
		t.Fatalf("tampered ReceiptID err = %v, want ErrInvalidComputeReceipt", err)
	}
	emptyID := cloneComputeReceipt(chrono[3])
	emptyID.ReceiptID = ""
	if err := emptyID.VerifyMLDSA65(expectedPub); !errors.Is(err, ErrInvalidComputeReceipt) {
		t.Fatalf("empty ReceiptID err = %v, want ErrInvalidComputeReceipt", err)
	}
	badIDLog := slices.Clone(chrono)
	badIDLog[3] = tamperedID
	if _, err := ReplayComputeReceipts(badIDLog, expectedPub); !errors.Is(err, ErrInvalidComputeReceipt) {
		t.Fatalf("ReplayComputeReceipts tampered ReceiptID err = %v, want ErrInvalidComputeReceipt", err)
	}

	// b4. Missing expectedPub (nil) & wrong expectedPub -> fail closed!
	if err := chrono[0].VerifyMLDSA65(nil); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("VerifyMLDSA65(nil) err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}
	if _, err := ReplayComputeReceipts(chrono, nil); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("ReplayComputeReceipts(nil pub) err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}
	wrongKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplayComputeReceipts(chrono, wrongKey.PublicKey()); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("ReplayComputeReceipts(wrong pub) err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}

	// (c) Replaying a distinct receipt with the SAME (==) or LOWER (<) fencing token
	// on the same LeaseKey is strictly rejected with ErrStaleFencingToken (zero double-settlement)!
	sameTokenReceipt, _, err := signer2.Emit(context.Background(), buildJobCompleteReceipt(
		"chaos-node",
		JobLease{
			LeaseKey:       jobDone.LeaseKey,
			JobID:          "job-replay-1",
			RunID:          "job-replay-1",
			Org:            "hanzo",
			DeviceID:       dgxID,
			WorkerID:       "u-alice",
			Attempt:        1,
			FencingToken:   jobDone.FencingToken, // == high-water!
			CommittedToken: jobClaim.FencingToken,
			State:          JobLeaseCompleted,
			ClaimedAt:      clk.Now(),
			CompletedAt:    clk.Now().Add(time.Second),
		},
		12000, 12.0, []byte(`{"double_settle":"same_token"}`),
	))
	if err != nil {
		t.Fatalf("emit sameTokenReceipt: %v", err)
	}
	if _, err := ReplayComputeReceipts(append(slices.Clone(chrono), sameTokenReceipt), expectedPub); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("replay same fencing token (==) err = %v, want ErrStaleFencingToken", err)
	}

	lowerTokenReceipt, _, err := signer2.Emit(context.Background(), buildJobCompleteReceipt(
		"chaos-node",
		JobLease{
			LeaseKey:       jobDone.LeaseKey,
			JobID:          "job-replay-1",
			RunID:          "job-replay-1",
			Org:            "hanzo",
			DeviceID:       dgxID,
			WorkerID:       "u-alice",
			Attempt:        1,
			FencingToken:   jobDone.FencingToken - 1, // < high-water!
			CommittedToken: jobClaim.FencingToken,
			State:          JobLeaseCompleted,
			ClaimedAt:      clk.Now(),
			CompletedAt:    clk.Now().Add(2 * time.Second),
		},
		9000, 9.0, []byte(`{"double_settle":"lower_token"}`),
	))
	if err != nil {
		t.Fatalf("emit lowerTokenReceipt: %v", err)
	}
	if _, err := ReplayComputeReceipts(append(slices.Clone(chrono), lowerTokenReceipt), expectedPub); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("replay lower fencing token (<) err = %v, want ErrStaleFencingToken", err)
	}
}
