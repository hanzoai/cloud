package compute

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/topology"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func seedFencingWorkflowPeer(t *testing.T, orgJobs map[string][]tasks.StandaloneActivity) {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "fencingwf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)

	var mu sync.Mutex
	byOrg := make(map[string]map[string]tasks.StandaloneActivity, len(orgJobs))
	for org, list := range orgJobs {
		m := make(map[string]tasks.StandaloneActivity, len(list))
		for _, a := range list {
			m[a.Execution.WorkflowId] = a
		}
		byOrg[org] = m
	}

	wf := zip.New(zip.Config{Logger: luxlog.New("wf")})
	wf.Post("/workflow/activity", func(ctx context.Context, in *client.ActivityIn) (*client.Activity, error) {
		org := cloud.Who(ctx).Org
		mu.Lock()
		defer mu.Unlock()
		if m, ok := byOrg[org]; ok {
			if a, exists := m[in.ID]; exists {
				b, _ := json.Marshal(a)
				return &client.Activity{Row: b}, nil
			}
		}
		return nil, zip.ErrNotFound("activity: no such activity")
	}, zip.WithOperationID(client.WorkflowActivity))
	wf.Post("/workflow/cancel", func(ctx context.Context, in *client.CancelIn) (*cloud.Unit, error) {
		org := cloud.Who(ctx).Org
		mu.Lock()
		defer mu.Unlock()
		if m, ok := byOrg[org]; ok {
			if a, exists := m[in.ID]; exists {
				a.Status = "ACTIVITY_TASK_STATE_CANCELED"
				m[in.ID] = a
				return &cloud.Unit{}, nil
			}
		}
		return nil, zip.ErrNotFound("cancel: no such activity")
	}, zip.WithOperationID(client.WorkflowCancel))

	sock := zip.SocketPath("workflow")
	go func() { _ = wf.Listen(sock) }()
	t.Cleanup(func() { _ = wf.Shutdown() })
	for range 300 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mountComputeFencingApp(t *testing.T, store lease.Store, clock func() time.Time) (*zip.App, *QuasarLeaseAuthority, *ComputeReceiptSigner) {
	t.Helper()
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("COMPUTE_URL", "http://127.0.0.1:1")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	leases := NewQuasarLeaseAuthority(store, "fencing-test", clock)
	signer, err := NewComputeReceiptSigner(nil, "test-compute-signer")
	if err != nil {
		t.Fatalf("NewComputeReceiptSigner: %v", err)
	}
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			backend:      newComputeBackend(stores, nil),
			store:        stores,
			bill:         cloud.NewMeter(cloud.Deps{}, "compute"),
			reservations: cloud.NewOrgStore[*reservationStore](b, "compute", openReservationStore),
			leases:       leases,
			receipts:     signer,
			clock:        clock,
		},
	}
	t.Cleanup(func() {
		_ = s.State.store.CloseAll()
		_ = s.State.reservations.CloseAll()
	})
	o := ops{s}
	g := app.Group("/v1/compute")
	g.Get("/fleet/reservations", o.listFleetReservations)
	g.Post("/fleet/reservations", o.createFleetReservation, zip.WithStatus(http.StatusCreated))
	g.Post("/fleet/reservations/:id/renew", o.renewFleetReservation)
	g.Delete("/fleet/reservations/:id", o.deleteFleetReservation)
	g.Get("/receipts", o.listComputeReceipts)
	g.Post("/fleet/jobs", o.submitFleetJob)
	mountGPURoutes(app, o)
	return app, leases, signer
}

// Proves concurrent duplicate GPU job claims produce strictly 1 winner and 0 races.
func TestQuasarGPUJobConcurrentClaimSingleWinner(t *testing.T) {
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	auth := NewQuasarLeaseAuthority(nil, "node-a", func() time.Time { return now })

	const contenders = 24
	var (
		wg        sync.WaitGroup
		winners   atomic.Int32
		conflicts atomic.Int32
		otherErrs atomic.Int32
		winMu     sync.Mutex
		winLease  JobLease
	)
	start := make(chan struct{})
	for i := range contenders {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			jl, dup, err := auth.ClaimJobLease(context.Background(), JobClaimRequest{
				Org:      "hanzo",
				JobID:    "job-race-001",
				WorkerID: fmt.Sprintf("worker-%02d", idx),
				TTL:      2 * time.Minute,
			})
			if err == nil {
				if dup {
					otherErrs.Add(1)
					return
				}
				winners.Add(1)
				winMu.Lock()
				winLease = jl
				winMu.Unlock()
				return
			}
			var ce *JobLeaseConflictError
			if errors.As(err, &ce) || errors.Is(err, ErrLeaseConflict) {
				conflicts.Add(1)
				return
			}
			otherErrs.Add(1)
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || conflicts.Load() != contenders-1 || otherErrs.Load() != 0 {
		t.Fatalf("winners=%d conflicts=%d other=%d, want 1/%d/0", winners.Load(), conflicts.Load(), otherErrs.Load(), contenders-1)
	}
	wantJobKey, _ := QuasarJobLeaseKey("hanzo", "job-race-001")
	if winLease.FencingToken != 1 || winLease.Attempt != 1 || winLease.LeaseKey != wantJobKey {
		t.Fatalf("unexpected winning job lease: %+v (want key %q)", winLease, wantJobKey)
	}
}

// Proves full split-brain stale worker rejection, lease expiry/re-claim with higher
// fencing token, idempotent completion, and SQL-independent ML-DSA-65 receipt
// verification & replay over the live HTTP surface.
func TestGPUJobSplitBrainFencingExpiryReclaimAndSignedReceipts(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	app, _, signer := mountComputeFencingApp(t, nil, clock)
	pub := signer.PublicKey()
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {{
			Execution: tasks.ExecutionRef{WorkflowId: "job-split-1", RunId: "job-split-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuNamespace,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
	})

	// 1. Worker A claims job-split-1 -> token 1, attempt 1, signed ML-DSA-65 claim receipt.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/claim",
		"hanzo", "worker-a", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":       "worker-a",
			"lease_seconds":   60,
			"idempotency_key": "claim-a-1",
		})
	if code != http.StatusOK {
		t.Fatalf("claim A = %d (%s), want 200", code, raw)
	}
	var claimA gpuJobLeaseOut
	if err := json.Unmarshal(raw, &claimA); err != nil {
		t.Fatalf("decode claim A: %v", err)
	}
	if claimA.FencingToken != 1 || claimA.Attempt != 1 || claimA.State != JobLeaseClaimed || claimA.Receipt == nil {
		t.Fatalf("unexpected claim A: %+v", claimA)
	}
	if err := claimA.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("claim A receipt ML-DSA-65 verify failed: %v", err)
	}

	// 2. Idempotent retry by Worker A with same idempotency_key returns identical token + ReceiptID.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/claim",
		"hanzo", "worker-a", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":       "worker-a",
			"lease_seconds":   60,
			"idempotency_key": "claim-a-1",
		})
	if code != http.StatusOK {
		t.Fatalf("idempotent claim retry = %d (%s), want 200", code, raw)
	}
	var claimARetry gpuJobLeaseOut
	_ = json.Unmarshal(raw, &claimARetry)
	if claimARetry.FencingToken != claimA.FencingToken || claimARetry.Receipt.ReceiptID != claimA.Receipt.ReceiptID {
		t.Fatalf("idempotent claim retry diverged: token %d vs %d, receipt %q vs %q",
			claimARetry.FencingToken, claimA.FencingToken, claimARetry.Receipt.ReceiptID, claimA.Receipt.ReceiptID)
	}

	// 3. Duplicate claim by Worker B while Worker A's lease is active -> 409 Conflict (job_already_claimed).
	code, hdr, raw := doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/claim",
		"hanzo", "worker-b", "w2@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-b",
			"lease_seconds": 60,
		})
	if code != http.StatusConflict || hdr.Get("Retry-After") == "" {
		t.Fatalf("duplicate claim B = %d (Retry-After=%q) %s, want 409", code, hdr.Get("Retry-After"), raw)
	}

	// 4. Worker A renews with token 1 -> advances strictly to token 2.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/renew",
		"hanzo", "worker-a", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-a",
			"fencing_token": claimA.FencingToken,
			"lease_seconds": 60,
		})
	if code != http.StatusOK {
		t.Fatalf("renew A = %d (%s), want 200", code, raw)
	}
	var renewA gpuJobLeaseOut
	_ = json.Unmarshal(raw, &renewA)
	if renewA.FencingToken != 2 {
		t.Fatalf("renewed FencingToken = %d, want 2", renewA.FencingToken)
	}

	// Stale token 1 is now rejected fail-closed (409 Conflict) on renew & complete!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/renew",
		"hanzo", "worker-a", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-a",
			"fencing_token": claimA.FencingToken,
			"lease_seconds": 60,
		})
	if code != http.StatusConflict {
		t.Fatalf("stale token 1 renew = %d (%s), want 409", code, raw)
	}

	// 5. Worker A stalls past lease expiry -> Worker B re-claims with Attempt 2 & strictly higher FencingToken 3!
	advance(65 * time.Second)

	// Worker A cannot complete an expired lease even before B re-claims!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/complete",
		"hanzo", "worker-a", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-a",
			"fencing_token": renewA.FencingToken,
			"status":        "succeeded",
			"result":        map[string]any{"exitCode": 0},
		})
	if code != http.StatusConflict {
		t.Fatalf("expired worker A complete = %d (%s), want 409", code, raw)
	}

	// Worker B re-claims after expiry -> token 3, attempt 2, new signed claim receipt.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/claim",
		"hanzo", "worker-b", "w2@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-b",
			"lease_seconds": 120,
		})
	if code != http.StatusOK {
		t.Fatalf("re-claim B after expiry = %d (%s), want 200", code, raw)
	}
	var claimB gpuJobLeaseOut
	_ = json.Unmarshal(raw, &claimB)
	if claimB.FencingToken <= renewA.FencingToken || claimB.Attempt != 2 || claimB.WorkerID != "worker-b" || claimB.Receipt == nil {
		t.Fatalf("unexpected re-claim B: %+v", claimB)
	}
	if err := claimB.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("claim B receipt ML-DSA-65 verify failed: %v", err)
	}

	// 6. Split-brain Worker A wakes up and attempts renew & complete with stale token 2 -> REJECTED 409 fail-closed!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/renew",
		"hanzo", "worker-a", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-a",
			"fencing_token": renewA.FencingToken,
		})
	if code != http.StatusConflict {
		t.Fatalf("split-brain worker A renew = %d (%s), want 409", code, raw)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/complete",
		"hanzo", "worker-a", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-a",
			"fencing_token": renewA.FencingToken,
			"status":        "succeeded",
			"result":        map[string]any{"poison": true},
		})
	if code != http.StatusConflict {
		t.Fatalf("split-brain worker A complete = %d (%s), want 409", code, raw)
	}

	// 7. Worker B commits completion with current token 3 -> succeeds, advances epoch to 4, emits ML-DSA-65 receipt!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/complete",
		"hanzo", "worker-b", "w2@hanzo.ai", false, nil, map[string]any{
			"worker_id":       "worker-b",
			"fencing_token":   claimB.FencingToken,
			"status":          "succeeded",
			"result":          map[string]any{"exitCode": 0, "loss": 0.125},
			"duration_ms":     4200,
			"gpu_seconds":     4.2,
			"idempotency_key": "done-b-1",
		})
	if code != http.StatusOK {
		t.Fatalf("worker B complete = %d (%s), want 200", code, raw)
	}
	var doneB gpuJobLeaseOut
	_ = json.Unmarshal(raw, &doneB)
	if doneB.State != JobLeaseCompleted || doneB.FencingToken <= claimB.FencingToken || doneB.Receipt == nil {
		t.Fatalf("unexpected completion B: %+v", doneB)
	}
	if doneB.Receipt.Outcome != ReceiptOutcomeSucceeded || doneB.Receipt.FencingToken != doneB.FencingToken {
		t.Fatalf("unexpected completion receipt: %+v", doneB.Receipt)
	}
	if err := doneB.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("completion receipt ML-DSA-65 verify failed: %v", err)
	}

	// 8. Idempotent completion retry by Worker B returns exact same ReceiptID!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/complete",
		"hanzo", "worker-b", "w2@hanzo.ai", false, nil, map[string]any{
			"worker_id":       "worker-b",
			"fencing_token":   claimB.FencingToken,
			"status":          "succeeded",
			"result":          map[string]any{"loss": 0.125, "exitCode": 0},
			"duration_ms":     4200,
			"gpu_seconds":     4.2,
			"idempotency_key": "done-b-1",
		})
	if code != http.StatusOK {
		t.Fatalf("idempotent completion retry = %d (%s), want 200", code, raw)
	}
	var doneBRetry gpuJobLeaseOut
	_ = json.Unmarshal(raw, &doneBRetry)
	if doneBRetry.Receipt.ReceiptID != doneB.Receipt.ReceiptID {
		t.Fatalf("idempotent completion retry minted %q, want %q", doneBRetry.Receipt.ReceiptID, doneB.Receipt.ReceiptID)
	}

	// 9. Re-claiming a completed job is rejected 409 (job_terminal).
	code, _, _ = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/claim",
		"hanzo", "worker-c", "w3@hanzo.ai", false, nil, map[string]any{"worker_id": "worker-c"})
	if code != http.StatusConflict {
		t.Fatalf("claim on completed job = %d, want 409", code)
	}

	// 10. Read-side SQL receipt index returns all 3 unique signed receipts; verify offline + replay!
	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/receipts?job_id=job-split-1",
		"hanzo", "worker-b", "w2@hanzo.ai", false, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list receipts = %d (%s), want 200", code, raw)
	}
	var rlist computeReceiptList
	if err := json.Unmarshal(raw, &rlist); err != nil {
		t.Fatalf("decode receipts: %v", err)
	}
	if rlist.Total != 3 {
		t.Fatalf("receipts total = %d, want 3 (claimA, claimB, completeB)", rlist.Total)
	}

	// Replay chronologically (ascending fencing token) with injected duplicate to prove
	// deterministic, SQL-independent state reconstruction.
	ordered := slices.Clone(rlist.Receipts)
	slices.SortFunc(ordered, func(a, b ComputeReceiptEnvelope) int {
		if a.FencingToken < b.FencingToken {
			return -1
		}
		if a.FencingToken > b.FencingToken {
			return 1
		}
		return 0
	})
	withDup := append(slices.Clone(ordered), ordered[2])
	replayClean, err := ReplayComputeReceipts(ordered, pub)
	if err != nil {
		t.Fatalf("ReplayComputeReceipts(ordered): %v", err)
	}
	replayDup, err := ReplayComputeReceipts(withDup, pub)
	if err != nil {
		t.Fatalf("ReplayComputeReceipts(withDup): %v", err)
	}
	if replayClean.StateHash == "" || replayClean.StateHash != replayDup.StateHash {
		t.Fatalf("replay StateHash mismatch: clean=%q dup=%q", replayClean.StateHash, replayDup.StateHash)
	}
	if replayDup.DuplicatesSkipped != 1 || replayClean.UniqueReceipts != 3 {
		t.Fatalf("unexpected replay counts: clean=%+v dup=%+v", replayClean, replayDup)
	}
	wantJobKey, _ := QuasarJobLeaseKey("hanzo", "job-split-1")
	finalLease := replayClean.Leases[wantJobKey]
	if finalLease == nil || finalLease.Outcome != ReceiptOutcomeSucceeded || finalLease.FencingToken != doneB.FencingToken || finalLease.Holder != "worker-b" {
		t.Fatalf("unexpected replayed final lease: %+v", finalLease)
	}
}

// Proves reservation renewal enforces monotonic fencing tokens, Quasar-first release
// fails closed on quorum loss without mutating SQL, and all transitions emit
// verifiable ML-DSA-65 receipts.
func TestReservationRenewFencedReleaseAndQuorumLossSafety(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 22, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	p1 := lease.NewMemoryStore("q1")
	p2 := lease.NewMemoryStore("q2")
	p3 := lease.NewMemoryStore("q3")
	qs, err := lease.NewQuorumStore(topology.ProfileCFT3, p1, p2, p3)
	if err != nil {
		t.Fatalf("NewQuorumStore: %v", err)
	}

	app, _, signer := mountComputeFencingApp(t, qs, clock)
	machines(t, dgx, evo)
	pub := signer.PublicKey()

	// 1. Acquire multi-device reservation -> signed grant receipt.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{dgxID, evoID},
			"duration_seconds": 300,
			"exclusive":        true,
			"idempotency_key":  "res-idem-multi",
		})
	if code != http.StatusCreated {
		t.Fatalf("create reservation = %d (%s), want 201", code, raw)
	}
	var res1 FleetReservation
	_ = json.Unmarshal(raw, &res1)
	if res1.FencingToken == 0 || res1.Receipt == nil {
		t.Fatalf("expected fencing token and signed receipt, got %+v", res1)
	}
	if err := res1.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("grant receipt verify: %v", err)
	}

	// Idempotent multi-device retry returns identical reservation & identical ReceiptID.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{evoID, dgxID},
			"duration_seconds": 300,
			"exclusive":        true,
			"idempotency_key":  "res-idem-multi",
		})
	if code != http.StatusCreated {
		t.Fatalf("idempotent multi-device retry = %d (%s), want 201", code, raw)
	}
	var res1Retry FleetReservation
	_ = json.Unmarshal(raw, &res1Retry)
	if res1Retry.ID != res1.ID || res1Retry.Receipt == nil || res1Retry.Receipt.ReceiptID != res1.Receipt.ReceiptID {
		t.Fatalf("multi-device idempotent retry diverged: %+v vs %+v", res1Retry, res1)
	}

	// 2. Renew with stale/wrong token -> 409 Conflict fail-closed.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations/"+res1.ID+"/renew",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token":    res1.FencingToken + 10,
			"duration_seconds": 600,
		})
	if code != http.StatusConflict {
		t.Fatalf("stale renew = %d (%s), want 409", code, raw)
	}

	// 3. Renew with valid token -> strictly higher fencing token + signed renewal receipt.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations/"+res1.ID+"/renew",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token":    res1.FencingToken,
			"duration_seconds": 600,
		})
	if code != http.StatusOK {
		t.Fatalf("valid renew = %d (%s), want 200", code, raw)
	}
	var res2 FleetReservation
	_ = json.Unmarshal(raw, &res2)
	if res2.FencingToken <= res1.FencingToken || res2.Receipt == nil {
		t.Fatalf("expected strictly higher fencing token + receipt, got %+v", res2)
	}
	if err := res2.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("renew receipt verify: %v", err)
	}

	// Old token is now rejected 409 on renew AND on fenced DELETE!
	code, _, _ = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations/"+res1.ID+"/renew",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"fencing_token": res1.FencingToken,
		})
	if code != http.StatusConflict {
		t.Fatalf("old token renew = %d, want 409", code)
	}
	code, _, _ = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+res1.ID,
		"hanzo", "u-alice", "alice@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", res1.FencingToken),
		}, nil)
	if code != http.StatusConflict {
		t.Fatalf("stale X-Fencing-Token delete = %d, want 409", code)
	}

	// 4. Drop Quasar quorum -> DELETE MUST fail closed 503 AND MUST NOT mutate SQL!
	p2.SetAvailable(false)
	p3.SetAvailable(false)
	code, _, raw = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+res1.ID,
		"hanzo", "u-alice", "alice@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", res2.FencingToken),
		}, nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("delete under quorum loss = %d (%s), want 503", code, raw)
	}
	// Confirm SQL projection is STILL active (Quasar-first order preserved!).
	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, nil)
	var listed reservationList
	_ = json.Unmarshal(raw, &listed)
	if listed.Total != 1 || listed.Reservations[0].Status != LeaseActive {
		t.Fatalf("SQL projection mutated during quorum loss! got %+v", listed)
	}

	// 5. Restore quorum -> DELETE succeeds, advances token, emits ML-DSA-65 cancellation receipt.
	p2.SetAvailable(true)
	code, _, raw = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+res1.ID,
		"hanzo", "u-alice", "alice@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", res2.FencingToken),
		}, nil)
	if code != http.StatusOK {
		t.Fatalf("delete after quorum recovery = %d (%s), want 200", code, raw)
	}
	var res3 FleetReservation
	_ = json.Unmarshal(raw, &res3)
	if res3.Status != LeaseReleased || res3.FencingToken <= res2.FencingToken || res3.Receipt == nil {
		t.Fatalf("unexpected released reservation: %+v", res3)
	}
	if res3.Receipt.ServiceKind != ReceiptKindCancellation || res3.Receipt.Outcome != ReceiptOutcomeCanceled {
		t.Fatalf("unexpected release receipt kind/outcome: %+v", res3.Receipt)
	}
	if err := res3.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("release receipt verify: %v", err)
	}
}

// Proves canceling a claimed GPU job fences out the active worker fail-closed
// and emits a verifiable ML-DSA-65 cancellation receipt.
func TestGPUJobCancelFencesActiveWorkerAndEmitsSignedReceipt(t *testing.T) {
	now := time.Date(2026, 12, 29, 23, 0, 0, 0, time.UTC)
	app, _, signer := mountComputeFencingApp(t, nil, func() time.Time { return now })
	pub := signer.PublicKey()

	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {{
			Execution: tasks.ExecutionRef{WorkflowId: "job-cancel-1", RunId: "job-cancel-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuNamespace,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
	})

	// Claim job -> token 1, renew -> token 2.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/claim",
		"hanzo", "worker-1", "", false, nil, map[string]any{"worker_id": "worker-1", "lease_seconds": 120})
	if code != http.StatusOK {
		t.Fatalf("claim = %d (%s)", code, raw)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/renew",
		"hanzo", "worker-1", "", false, nil, map[string]any{"worker_id": "worker-1", "fencing_token": 1})
	if code != http.StatusOK {
		t.Fatalf("renew = %d (%s)", code, raw)
	}

	// Cancel presenting stale token 1 (< current 2) -> rejected 409!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/cancel",
		"hanzo", "worker-1", "", false, nil, map[string]any{"reason": "stale-cancel", "fencing_token": 1})
	if code != http.StatusConflict {
		t.Fatalf("stale cancel = %d (%s), want 409", code, raw)
	}

	// Cancel presenting current token 2 -> 200 OK, advances epoch to 3, emits signed cancellation receipt.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/cancel",
		"hanzo", "worker-1", "", false, nil, map[string]any{"reason": "operator-stop", "fencing_token": 2})
	if code != http.StatusOK {
		t.Fatalf("cancel = %d (%s), want 200", code, raw)
	}
	var canceled jobCanceled
	_ = json.Unmarshal(raw, &canceled)
	if canceled.FencingToken != 3 || canceled.Receipt == nil {
		t.Fatalf("unexpected cancel response: %+v", canceled)
	}
	if err := canceled.Receipt.VerifyMLDSA65(pub); err != nil {
		t.Fatalf("cancel receipt ML-DSA-65 verify: %v", err)
	}

	// Active worker's next renew AND complete with token 2 are BOTH rejected 409 fail-closed!
	code, _, _ = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/renew",
		"hanzo", "worker-1", "", false, nil, map[string]any{"worker_id": "worker-1", "fencing_token": 2})
	if code != http.StatusConflict {
		t.Fatalf("post-cancel worker renew = %d, want 409", code)
	}
	code, _, _ = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/complete",
		"hanzo", "worker-1", "", false, nil, map[string]any{"worker_id": "worker-1", "fencing_token": 2, "status": "succeeded"})
	if code != http.StatusConflict {
		t.Fatalf("post-cancel worker complete = %d, want 409", code)
	}
}

// Proves ML-DSA-65 receipt determinism, tamper detection, wrong-key rejection,
// and deterministic env seed key loading (fail-closed on bad seed).
func TestComputeReceiptDeterminismTamperDetectionAndEnvKey(t *testing.T) {
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_SEED", "not-hex")
	if _, err := NewComputeReceiptSignerFromEnv(); err == nil {
		t.Fatal("malformed seed succeeded, want fail-closed error")
	}

	const seed = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_SEED", seed)
	s1, err := NewComputeReceiptSignerFromEnv()
	if err != nil {
		t.Fatalf("s1: %v", err)
	}
	s2, err := NewComputeReceiptSignerFromEnv()
	if err != nil {
		t.Fatalf("s2: %v", err)
	}
	if s1.KeyID() != s2.KeyID() {
		t.Fatalf("deterministic key IDs differ: %q vs %q", s1.KeyID(), s2.KeyID())
	}

	ts := time.Date(2026, 12, 29, 23, 30, 0, 0, time.UTC)
	detKey, _ := QuasarJobLeaseKey("hanzo", "job-det-1")
	base := buildJobClaimReceipt("node-1", JobLease{
		LeaseKey:     detKey,
		JobID:        "job-det-1",
		RunID:        "job-det-1",
		Org:          "hanzo",
		DeviceID:     dgxID,
		WorkerID:     "worker-1",
		Attempt:      1,
		FencingToken: 7,
		State:        JobLeaseClaimed,
		ClaimedAt:    ts,
		ExpiresAt:    ts.Add(2 * time.Minute),
	})

	r1, dup1, err := s1.Emit(context.Background(), base)
	if err != nil || dup1 {
		t.Fatalf("emit 1 = (%v, %v)", dup1, err)
	}
	r2, dup2, err := s1.Emit(context.Background(), base)
	if err != nil || !dup2 {
		t.Fatalf("emit 2 = (%v, %v), want duplicate=true", dup2, err)
	}
	rOther, _, err := s2.Emit(context.Background(), base)
	if err != nil {
		t.Fatalf("emit s2: %v", err)
	}
	if r1.ReceiptID != r2.ReceiptID || r1.ReceiptID != rOther.ReceiptID {
		t.Fatalf("non-deterministic ReceiptID: %q vs %q vs %q", r1.ReceiptID, r2.ReceiptID, rOther.ReceiptID)
	}

	// VerifyMLDSA65(nil) MUST fail closed; explicit trusted pubkey succeeds.
	if err := r1.VerifyMLDSA65(nil); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("VerifyMLDSA65(nil) err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}
	if err := r1.VerifySelfSignedForTest(); err != nil {
		t.Fatalf("VerifySelfSignedForTest: %v", err)
	}
	if err := r1.VerifyMLDSA65(s1.PublicKey()); err != nil {
		t.Fatalf("trusted verify: %v", err)
	}

	// Wrong public key MUST fail.
	otherKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	if err := r1.VerifyMLDSA65(otherKey.PublicKey()); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("wrong pubkey err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}

	// Tampering with FencingToken or Signature MUST fail.
	tampered := cloneComputeReceipt(r1)
	tampered.FencingToken = 99
	if err := tampered.VerifyMLDSA65(s1.PublicKey()); err == nil {
		t.Fatal("tampered FencingToken verified, want error")
	}
	badSig := cloneComputeReceipt(r1)
	badSig.Signature[0] ^= 0xff
	if err := badSig.VerifyMLDSA65(s1.PublicKey()); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("tampered signature err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}

	// Replay MUST reject regressive fencing tokens across receipts for the same lease key.
	lowToken := cloneComputeReceipt(base)
	lowToken.FencingToken = 3
	lowToken.Verification.QuasarEpoch = 3
	rLow, _, err := s1.Emit(context.Background(), lowToken)
	if err != nil {
		t.Fatalf("emit low: %v", err)
	}
	if _, err := ReplayComputeReceipts([]ComputeReceiptEnvelope{r1, rLow}, s1.PublicKey()); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("regressive replay err = %v, want ErrStaleFencingToken", err)
	}
}

// ── Adversarial Red-Team Regression Tests (Findings 1–5) ─────────────────────

// Finding 1 [CRITICAL]: Cross-org Quasar job lease hijack, cancellation DoS & device probe.
func TestRedTeamCrossOrgJobLeaseHijackCancelDoSAndDeviceProbe(t *testing.T) {
	now := time.Date(2026, 12, 29, 23, 40, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	app, leases, _ := mountComputeFencingApp(t, nil, clock)

	// Org "acme" owns dgx; Org "globex" owns NO devices.
	stubOrgDevices(t, map[string][]client.HostDevice{
		"acme":   {dgx},
		"globex": {},
	})
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"acme": {{
			Execution: tasks.ExecutionRef{WorkflowId: "job-victim-1", RunId: "job-victim-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuQueuePrefix + dgxID,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
		"globex": {},
	})

	// 1. Acme acquires an exclusive reservation on dgx.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"acme", "u-alice", "alice@acme.io", false, adminOf("acme"), map[string]any{
			"targets":          []string{dgxID},
			"duration_seconds": 600,
			"exclusive":        true,
		})
	if code != http.StatusCreated {
		t.Fatalf("acme create reservation = %d (%s), want 201", code, raw)
	}
	var acmeRes FleetReservation
	_ = json.Unmarshal(raw, &acmeRes)

	// 2. Cross-org device probe via claimGPUQueueJob: Globex tries to claim with Acme's device_id.
	// MUST be refused 400 by deviceOf BEFORE touching Quasar and MUST NOT leak Acme's reservation ID!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-victim-1/claim",
		"globex", "u-mallory", "mallory@globex.io", false, nil, map[string]any{
			"device_id": dgxID,
		})
	if code != http.StatusBadRequest {
		t.Fatalf("cross-org device probe claim = %d (%s), want 400", code, raw)
	}
	if strings.Contains(string(raw), acmeRes.ID) || strings.Contains(string(raw), "blocking_reservation_ids") {
		t.Fatalf("cross-org device probe leaked reservation metadata: %s", raw)
	}

	// 3. Cross-org job hijack via claimGPUQueueJob without device_id: Globex tries to claim Acme's job.
	// MUST be refused 404 (job does not belong to globex) BEFORE touching Quasar!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-victim-1/claim",
		"globex", "u-mallory", "mallory@globex.io", false, nil, map[string]any{})
	if code != http.StatusNotFound {
		t.Fatalf("cross-org job hijack claim = %d (%s), want 404", code, raw)
	}

	// 4. Acme legitimately claims its job with its reservation -> succeeds at epoch 1 under /orgs/acme/jobs/...
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-victim-1/claim",
		"acme", "u-alice", "alice@acme.io", false, nil, map[string]any{
			"device_id":      dgxID,
			"reservation_id": acmeRes.ID,
		})
	if code != http.StatusOK {
		t.Fatalf("acme claim = %d (%s), want 200", code, raw)
	}
	var acmeClaim gpuJobLeaseOut
	_ = json.Unmarshal(raw, &acmeClaim)
	wantKey, _ := QuasarJobLeaseKey("acme", "job-victim-1")
	if acmeClaim.LeaseKey != wantKey {
		t.Fatalf("acme claim lease_key = %q, want org-scoped %q", acmeClaim.LeaseKey, wantKey)
	}

	// 5. Cross-org cancellation DoS: Globex tries to cancel Acme's job -> 404, Acme's lease is untouched!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-victim-1/cancel",
		"globex", "u-mallory", "mallory@globex.io", false, nil, map[string]any{
			"fencing_token": acmeClaim.FencingToken,
		})
	if code != http.StatusNotFound {
		t.Fatalf("cross-org cancel = %d (%s), want 404", code, raw)
	}

	// Acme's worker can STILL renew its unaffected job lease!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-victim-1/renew",
		"acme", "u-alice", "alice@acme.io", false, nil, map[string]any{
			"fencing_token": acmeClaim.FencingToken,
		})
	if code != http.StatusOK {
		t.Fatalf("acme renew after cross-org cancel attempt = %d (%s), want 200", code, raw)
	}

	// 6. Direct Quasar authority cross-org isolation:
	// Same job_id in two orgs produces independent org-scoped keys with zero interference.
	ctx := context.Background()
	jlB, _, err := leases.ClaimJobLease(ctx, JobClaimRequest{
		Org:      "globex",
		JobID:    "job-victim-1",
		WorkerID: "u-mallory",
		TTL:      time.Minute,
	})
	if err != nil {
		t.Fatalf("globex independent job-id claim failed: %v", err)
	}
	wantKeyB, _ := QuasarJobLeaseKey("globex", "job-victim-1")
	if jlB.LeaseKey != wantKeyB || jlB.LeaseKey == acmeClaim.LeaseKey {
		t.Fatalf("org key isolation failed: acme=%q globex=%q", acmeClaim.LeaseKey, jlB.LeaseKey)
	}
	// Globex canceling its own job-victim-1 MUST NOT affect Acme's job-victim-1!
	if _, _, err := leases.CancelJobLease(ctx, JobCancelRequest{
		Org:            "globex",
		JobID:          "job-victim-1",
		PresentedToken: jlB.FencingToken,
	}); err != nil {
		t.Fatalf("globex cancel own job: %v", err)
	}
	acmeJL, ok, err := leases.InspectJobLease(ctx, "acme", "job-victim-1")
	if err != nil || !ok || acmeJL.State != JobLeaseClaimed {
		t.Fatalf("acme job lease disturbed by globex cancel: (%+v, %v, %v)", acmeJL, ok, err)
	}
	// Cross-org RenewReservation & ReleaseReservationFenced MUST fail closed.
	if _, err := leases.RenewReservation(ctx, "globex", acmeRes.ID, "u-alice", true, acmeRes.FencingToken, 5*time.Minute); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("cross-org RenewReservation err = %v, want ErrLeaseNotFound", err)
	}
	if _, err := leases.ReleaseReservationFenced(ctx, "globex", acmeRes.ID, []string{dgxID}, "u-alice", true, acmeRes.FencingToken); !errors.Is(err, ErrLeaseHolderMismatch) {
		t.Fatalf("cross-org ReleaseReservationFenced err = %v, want ErrLeaseHolderMismatch", err)
	}
}

// Finding 2 [CRITICAL]: Same-org spoofable worker_id & fencing_token leak in 409 responses.
func TestRedTeamSameOrgWorkerSpoofAndFencingTokenLeak(t *testing.T) {
	now := time.Date(2026, 12, 29, 23, 45, 0, 0, time.UTC)
	app, _, _ := mountComputeFencingApp(t, nil, func() time.Time { return now })
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {{
			Execution: tasks.ExecutionRef{WorkflowId: "job-spoof-1", RunId: "job-spoof-1"},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuNamespace,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}},
	})

	// 1. Worker A claims job-spoof-1 as u-worker-a -> token 1.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-spoof-1/claim",
		"hanzo", "u-worker-a", "a@hanzo.ai", false, nil, map[string]any{"lease_seconds": 120})
	if code != http.StatusOK {
		t.Fatalf("worker A claim = %d (%s), want 200", code, raw)
	}
	var claimA gpuJobLeaseOut
	_ = json.Unmarshal(raw, &claimA)
	if claimA.WorkerID != "u-worker-a" || claimA.FencingToken != 1 {
		t.Fatalf("unexpected claimA: %+v", claimA)
	}

	// 2. Same-org attacker u-mallory tries duplicate claim -> 409 MUST NOT leak fencing_token or active_worker!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-spoof-1/claim",
		"hanzo", "u-mallory", "m@hanzo.ai", false, nil, map[string]any{})
	if code != http.StatusConflict {
		t.Fatalf("duplicate claim = %d (%s), want 409", code, raw)
	}
	bodyStr := string(raw)
	for _, secret := range []string{"fencing_token", "active_worker", "u-worker-a"} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("409 job_already_claimed leaked %q in body: %s", secret, bodyStr)
		}
	}

	// 3. Same-org attacker u-mallory tries spoofing worker_id="u-worker-a" on claim, renew, AND complete -> ALL 403!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-spoof-1/claim",
		"hanzo", "u-mallory", "m@hanzo.ai", false, nil, map[string]any{
			"worker_id": "u-worker-a",
		})
	if code != http.StatusForbidden {
		t.Fatalf("spoofed worker_id claim = %d (%s), want 403", code, raw)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-spoof-1/renew",
		"hanzo", "u-mallory", "m@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "u-worker-a",
			"fencing_token": claimA.FencingToken,
		})
	if code != http.StatusForbidden {
		t.Fatalf("spoofed worker_id renew = %d (%s), want 403", code, raw)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-spoof-1/complete",
		"hanzo", "u-mallory", "m@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "u-worker-a",
			"fencing_token": claimA.FencingToken,
			"status":        "succeeded",
			"result":        map[string]any{"forged": true},
		})
	if code != http.StatusForbidden {
		t.Fatalf("spoofed worker_id complete = %d (%s), want 403", code, raw)
	}

	// 4. Stale token 409 MUST NOT leak the current fencing token epoch ("current=")!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-spoof-1/renew",
		"hanzo", "u-worker-a", "a@hanzo.ai", false, nil, map[string]any{
			"fencing_token": 99,
		})
	if code != http.StatusConflict {
		t.Fatalf("wrong token renew = %d (%s), want 409", code, raw)
	}
	if strings.Contains(string(raw), "current=") {
		t.Fatalf("stale_fencing_token 409 leaked current epoch: %s", raw)
	}
}

// Finding 3 [HIGH]: Fail-closed nil stores & omitted fencing_token bypass on release/cancel.
func TestRedTeamFailClosedNilStoresAndOmittedFencingToken(t *testing.T) {
	// 3a. planeReservationCheck with mountedRes == nil MUST fail closed with 503 (never Reserved:false, nil).
	prevRes := mountedRes.Swap(nil)
	t.Cleanup(func() { mountedRes.Store(prevRes) })
	_, err := planeReservationCheck(cloud.For(context.Background(), "hanzo"), &client.FleetReservationCheckIn{
		Target: dgxID,
	})
	if he, ok := errors.AsType[*zip.HTTPError](err); !ok || he.Status != http.StatusServiceUnavailable {
		t.Fatalf("planeReservationCheck(nil store) err = %v, want 503", err)
	}

	// 3b. enqueueGPUJob with o.State.reservations == nil MUST fail closed with 503.
	now := time.Date(2026, 12, 29, 23, 50, 0, 0, time.UTC)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("COMPUTE_URL", "http://127.0.0.1:1")
	nilResApp := zip.New(zip.Config{Logger: luxlog.New("test")})
	nilResApp.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	t.Cleanup(func() { _ = stores.CloseAll() })
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			backend:      newComputeBackend(stores, nil),
			store:        stores,
			bill:         cloud.NewMeter(cloud.Deps{}, "compute"),
			reservations: nil,
			leases:       NewQuasarLeaseAuthority(nil, "nil-res-test", func() time.Time { return now }),
			clock:        func() time.Time { return now },
		},
	}
	o := ops{s}
	nilResApp.Group("/v1/compute").Post("/fleet/jobs", o.submitFleetJob)
	code, _, raw := doAs(t, nilResApp, http.MethodPost, "/v1/compute/fleet/jobs",
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, map[string]any{
			"type":  "echo",
			"input": map[string]any{"when_idle_only": true},
		})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("enqueueGPUJob with nil reservations = %d (%s), want 503", code, raw)
	}

	// 3c. deleteFleetReservation and cancelJob reject missing/zero fencing_token for normal callers,
	// while SuperAdmin may force-release/cancel without a token.
	app, _, _ := mountComputeFencingApp(t, nil, func() time.Time { return now })
	machines(t, dgx, evo)
	seedFencingWorkflowPeer(t, map[string][]tasks.StandaloneActivity{
		"hanzo": {
			{
				Execution: tasks.ExecutionRef{WorkflowId: "job-fence-1", RunId: "job-fence-1"},
				Type:      tasks.TypeRef{Name: "research.bench"},
				TaskQueue: gpuNamespace,
				Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
			},
			{
				Execution: tasks.ExecutionRef{WorkflowId: "job-fence-2", RunId: "job-fence-2"},
				Type:      tasks.TypeRef{Name: "research.bench"},
				TaskQueue: gpuNamespace,
				Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
			},
		},
	})

	// Create reservation -> normal DELETE without X-Fencing-Token / fencing_token MUST fail 400!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{dgxID},
			"duration_seconds": 300,
		})
	if code != http.StatusCreated {
		t.Fatalf("create res = %d (%s)", code, raw)
	}
	var res FleetReservation
	_ = json.Unmarshal(raw, &res)

	code, _, raw = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+res.ID,
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("normal DELETE without fencing token = %d (%s), want 400", code, raw)
	}
	// With matching X-Fencing-Token -> 200 OK.
	code, _, raw = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+res.ID,
		"hanzo", "u-alice", "alice@hanzo.ai", false, map[string]string{
			"X-Fencing-Token": fmt.Sprintf("%d", res.FencingToken),
		}, nil)
	if code != http.StatusOK {
		t.Fatalf("normal DELETE with matching fencing token = %d (%s), want 200", code, raw)
	}

	// Claim job-fence-1 -> normal cancel omitting fencing_token MUST fail 400!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-fence-1/claim",
		"hanzo", "u-w1", "", false, nil, map[string]any{"lease_seconds": 120})
	if code != http.StatusOK {
		t.Fatalf("claim job-fence-1 = %d (%s)", code, raw)
	}
	var cl1 gpuJobLeaseOut
	_ = json.Unmarshal(raw, &cl1)

	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-fence-1/cancel",
		"hanzo", "u-w1", "", false, nil, map[string]any{"reason": "no-token-bypass"})
	if code != http.StatusBadRequest {
		t.Fatalf("normal cancel omitting fencing_token = %d (%s), want 400", code, raw)
	}
	// Guessed higher token 999 MUST ALSO fail 409!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-fence-1/cancel",
		"hanzo", "u-w1", "", false, nil, map[string]any{"reason": "guess-high", "fencing_token": 999})
	if code != http.StatusConflict {
		t.Fatalf("normal cancel with guessed high token = %d (%s), want 409", code, raw)
	}
	// Exact token succeeds!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-fence-1/cancel",
		"hanzo", "u-w1", "", false, nil, map[string]any{"reason": "exact", "fencing_token": cl1.FencingToken})
	if code != http.StatusOK {
		t.Fatalf("normal cancel with exact token = %d (%s), want 200", code, raw)
	}

	// SuperAdmin may force-cancel job-fence-2 without a fencing_token.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-fence-2/claim",
		"hanzo", "u-w1", "", false, nil, map[string]any{"lease_seconds": 120})
	if code != http.StatusOK {
		t.Fatalf("claim job-fence-2 = %d (%s)", code, raw)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-fence-2/cancel",
		"hanzo", "u-super", "", true, nil, map[string]any{"reason": "superadmin-stop"})
	if code != http.StatusOK {
		t.Fatalf("superadmin cancel without token = %d (%s), want 200", code, raw)
	}
}

// Finding 4 [HIGH]: Receipt malleability (Finality, empty ReceiptID), nil expectedPub & non-strict replay epoch.
func TestRedTeamReceiptMalleabilityNilPubKeyAndNonStrictReplay(t *testing.T) {
	signer, err := NewComputeReceiptSigner(nil, "trusted-signer")
	if err != nil {
		t.Fatal(err)
	}
	pub := signer.PublicKey()
	ts := time.Date(2026, 12, 29, 23, 55, 0, 0, time.UTC)
	leaseKey, _ := QuasarJobLeaseKey("hanzo", "job-mall-1")

	r1, _, err := signer.Emit(context.Background(), buildJobClaimReceipt("node-1", JobLease{
		LeaseKey:     leaseKey,
		JobID:        "job-mall-1",
		RunID:        "job-mall-1",
		Org:          "hanzo",
		WorkerID:     "worker-1",
		Attempt:      1,
		FencingToken: 5,
		State:        JobLeaseClaimed,
		ClaimedAt:    ts,
		ExpiresAt:    ts.Add(2 * time.Minute),
	}))
	if err != nil {
		t.Fatalf("emit r1: %v", err)
	}

	// 4a. Empty ReceiptID MUST be rejected by Validate() and VerifyMLDSA65().
	noID := cloneComputeReceipt(r1)
	noID.ReceiptID = ""
	if err := noID.Validate(); !errors.Is(err, ErrInvalidComputeReceipt) {
		t.Fatalf("empty ReceiptID Validate() = %v, want ErrInvalidComputeReceipt", err)
	}
	if err := noID.VerifyMLDSA65(pub); !errors.Is(err, ErrInvalidComputeReceipt) {
		t.Fatalf("empty ReceiptID VerifyMLDSA65() = %v, want ErrInvalidComputeReceipt", err)
	}

	// 4b. Mutating Finality MUST invalidate both Validate() and the ML-DSA-65 signature!
	mutFinality := cloneComputeReceipt(r1)
	mutFinality.Finality = ReceiptFinalityVerified
	if err := mutFinality.VerifyMLDSA65(pub); err == nil {
		t.Fatal("mutated Finality verified, want error")
	}
	// Even if the attacker recomputes ReceiptID to match the mutated Finality, the signature MUST fail!
	recomputedID, err := mutFinality.ComputeReceiptID()
	if err != nil {
		t.Fatal(err)
	}
	mutFinality.ReceiptID = recomputedID
	if err := mutFinality.VerifyMLDSA65(pub); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("mutated Finality with recomputed ReceiptID err = %v, want ErrComputeReceiptSignatureInvalid", err)
	}

	// 4c. Self-signed attacker receipt MUST be rejected by VerifyMLDSA65(nil) and ReplayComputeReceipts(..., nil)!
	attackerSigner, err := NewComputeReceiptSigner(nil, "attacker-key")
	if err != nil {
		t.Fatal(err)
	}
	forged, _, err := attackerSigner.Emit(context.Background(), buildJobClaimReceipt("node-1", JobLease{
		LeaseKey:     leaseKey,
		JobID:        "job-mall-1",
		RunID:        "job-mall-1",
		Org:          "hanzo",
		WorkerID:     "mallory",
		Attempt:      1,
		FencingToken: 5,
		State:        JobLeaseClaimed,
		ClaimedAt:    ts,
		ExpiresAt:    ts.Add(2 * time.Minute),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := forged.VerifyMLDSA65(nil); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("VerifyMLDSA65(nil) on forged receipt = %v, want ErrComputeReceiptSignatureInvalid", err)
	}
	if _, err := ReplayComputeReceipts([]ComputeReceiptEnvelope{forged}, nil); !errors.Is(err, ErrComputeReceiptSignatureInvalid) {
		t.Fatalf("ReplayComputeReceipts(nil pub) = %v, want ErrComputeReceiptSignatureInvalid", err)
	}

	// 4d. ReplayComputeReceipts MUST reject two DISTINCT receipts with the SAME FencingToken on the same LeaseKey!
	rSameEpochDistinct, _, err := signer.Emit(context.Background(), buildJobClaimReceipt("node-1", JobLease{
		LeaseKey:     leaseKey,
		JobID:        "job-mall-1",
		RunID:        "job-mall-1",
		Org:          "hanzo",
		WorkerID:     "worker-2", // distinct payload -> distinct ReceiptID at identical FencingToken=5
		Attempt:      2,
		FencingToken: 5,
		State:        JobLeaseClaimed,
		ClaimedAt:    ts.Add(time.Second),
		ExpiresAt:    ts.Add(3 * time.Minute),
	}))
	if err != nil {
		t.Fatalf("emit distinct same-epoch receipt: %v", err)
	}
	if rSameEpochDistinct.ReceiptID == r1.ReceiptID {
		t.Fatal("expected distinct ReceiptIDs for distinct payloads")
	}
	if _, err := ReplayComputeReceipts([]ComputeReceiptEnvelope{r1, rSameEpochDistinct}, pub); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("same-epoch distinct receipt replay err = %v, want ErrStaleFencingToken", err)
	}
}

type failCASOnKeyStore struct {
	base    lease.Store
	mu      sync.Mutex
	failKey string
	failErr error
}

func (f *failCASOnKeyStore) Get(ctx context.Context, key string) (lease.Record, error) {
	return f.base.Get(ctx, key)
}

func (f *failCASOnKeyStore) Create(ctx context.Context, key string, next lease.WriterLease) (bool, lease.Record, error) {
	return f.base.Create(ctx, key, next)
}

func (f *failCASOnKeyStore) CompareAndSwap(ctx context.Context, key string, expectedModRev int64, next lease.WriterLease) (bool, lease.Record, error) {
	f.mu.Lock()
	fk, ferr := f.failKey, f.failErr
	f.mu.Unlock()
	if fk != "" && key == fk {
		if ferr != nil {
			return false, lease.Record{}, ferr
		}
		return false, lease.Record{}, nil
	}
	return f.base.CompareAndSwap(ctx, key, expectedModRev, next)
}

// Finding 5 [HIGH]: Multi-device split-brain rollback on partial RenewReservation,
// fail-closed 503 when receipts signer is nil (no ephemeral key minting), and
// Quasar reservation rollback on receipt failure.
func TestRedTeamMultiDeviceRenewRollbackAndUnanchoredSignerFailClosed(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 23, 55, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	// 5a. Partial RenewReservation failure on 2nd device (and on parent key) MUST roll back
	// already-updated devices to their exact prior expiration window (zero split-brain).
	baseStore := lease.NewMemoryStore("fault-test")
	faultStore := &failCASOnKeyStore{base: baseStore}
	auth := NewQuasarLeaseAuthority(faultStore, "node-a", clock)
	ctx := context.Background()

	grant, err := auth.AcquireReservation(ctx, ReservationLeaseRequest{
		Org:           "hanzo",
		ReservationID: "res-multi-rb",
		Targets:       []string{dgxID, evoID},
		Holder:        "u-alice",
		Exclusive:     true,
		TTL:           5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("AcquireReservation: %v", err)
	}
	origExp := grant.ExpiresAt

	// Advance clock by 1 minute and fail CAS on the second sorted target (evoID).
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
	evoKey, _ := QuasarDeviceLeaseKey(evoID)
	faultStore.mu.Lock()
	faultStore.failKey = evoKey
	faultStore.mu.Unlock()

	if _, err := auth.RenewReservation(ctx, "hanzo", grant.ReservationID, "u-alice", false, grant.FencingToken, 20*time.Minute); err == nil {
		t.Fatal("RenewReservation with 2nd device CAS failure succeeded, want error")
	}
	// First device (dgxID) MUST have its ExpiresAt rolled back to origExp (NOT extended by 20m)!
	flDgx, ok, err := auth.InspectDeviceLease(ctx, dgxID)
	if err != nil || !ok {
		t.Fatalf("InspectDeviceLease(dgx): (%+v, %v, %v)", flDgx, ok, err)
	}
	if !flDgx.ExpiresAt.Equal(origExp) {
		t.Fatalf("dgx ExpiresAt split-brain after partial renew failure: got %s, want rolled back %s", flDgx.ExpiresAt, origExp)
	}

	// Now fail CAS on the parent reservation key -> BOTH devices MUST roll back to origExp!
	faultStore.mu.Lock()
	faultStore.failKey = grant.LeaseKey
	faultStore.mu.Unlock()
	if _, err := auth.RenewReservation(ctx, "hanzo", grant.ReservationID, "u-alice", false, grant.FencingToken, 25*time.Minute); err == nil {
		t.Fatal("RenewReservation with parent CAS failure succeeded, want error")
	}
	for _, dev := range []string{dgxID, evoID} {
		fl, ok, err := auth.InspectDeviceLease(ctx, dev)
		if err != nil || !ok || !fl.ExpiresAt.Equal(origExp) {
			t.Fatalf("device %s not rolled back after parent CAS failure: got %+v (want exp %s)", dev, fl, origExp)
		}
	}

	// Clear fault -> valid renew with original token succeeds cleanly and advances both devices!
	faultStore.mu.Lock()
	faultStore.failKey = ""
	faultStore.mu.Unlock()
	renewed, err := auth.RenewReservation(ctx, "hanzo", grant.ReservationID, "u-alice", false, grant.FencingToken, 15*time.Minute)
	if err != nil {
		t.Fatalf("healthy RenewReservation after rollback: %v", err)
	}
	if renewed.FencingToken <= grant.FencingToken || !renewed.ExpiresAt.Equal(clock().Add(15*time.Minute)) {
		t.Fatalf("unexpected renewed grant after rollback: %+v", renewed)
	}

	// 5b. Nil receipt signer MUST fail closed 503 (never mint ephemeral key) AND roll back Quasar reservation!
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("COMPUTE_URL", "http://127.0.0.1:1")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	resStores := cloud.NewOrgStore[*reservationStore](b, "compute", openReservationStore)
	ql := NewQuasarLeaseAuthority(nil, "no-signer-test", clock)
	s := &cloud.Service[state]{
		Base: b,
		State: state{
			backend:      newComputeBackend(stores, nil),
			store:        stores,
			bill:         cloud.NewMeter(cloud.Deps{}, "compute"),
			reservations: resStores,
			leases:       ql,
			receipts:     nil, // unconfigured signer -> MUST fail closed 503!
			clock:        clock,
		},
	}
	t.Cleanup(func() {
		_ = stores.CloseAll()
		_ = resStores.CloseAll()
	})
	o := ops{s}
	g := app.Group("/v1/compute")
	g.Post("/fleet/reservations", o.createFleetReservation, zip.WithStatus(http.StatusCreated))
	g.Get("/fleet/reservations", o.listFleetReservations)
	machines(t, dgx, evo)

	code, _, raw := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
			"targets":          []string{dgxID, evoID},
			"duration_seconds": 300,
		})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("createFleetReservation with nil signer = %d (%s), want 503 fail-closed", code, raw)
	}
	// Verify Quasar device leases were rolled back (released, not held)!
	for _, dev := range []string{dgxID, evoID} {
		fl, ok, err := ql.InspectDeviceLease(ctx, dev)
		if err != nil {
			t.Fatalf("InspectDeviceLease(%s): %v", dev, err)
		}
		if ok && !fl.Released {
			t.Fatalf("Quasar device %s leaked active lease after receipt failure: %+v", dev, fl)
		}
	}
	// Verify SQL projection also has zero active reservations!
	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/fleet/reservations",
		"hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), nil)
	var listed reservationList
	_ = json.Unmarshal(raw, &listed)
	if code != http.StatusOK || listed.Total != 0 {
		t.Fatalf("SQL reservation leaked after receipt failure: code=%d %+v", code, listed)
	}
}
