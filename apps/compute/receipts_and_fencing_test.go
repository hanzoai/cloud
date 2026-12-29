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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/topology"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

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
	if winLease.FencingToken != 1 || winLease.Attempt != 1 || winLease.LeaseKey != QuasarJobLeasePrefix+"job-race-001" {
		t.Fatalf("unexpected winning job lease: %+v", winLease)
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

	// 1. Worker A claims job-split-1 -> token 1, attempt 1, signed ML-DSA-65 claim receipt.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/claim",
		"hanzo", "u-w1", "w1@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w1", "w1@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w2", "w2@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-b",
			"lease_seconds": 60,
		})
	if code != http.StatusConflict || hdr.Get("Retry-After") == "" {
		t.Fatalf("duplicate claim B = %d (Retry-After=%q) %s, want 409", code, hdr.Get("Retry-After"), raw)
	}

	// 4. Worker A renews with token 1 -> advances strictly to token 2.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/renew",
		"hanzo", "u-w1", "w1@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w1", "w1@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w1", "w1@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w2", "w2@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w1", "w1@hanzo.ai", false, nil, map[string]any{
			"worker_id":     "worker-a",
			"fencing_token": renewA.FencingToken,
		})
	if code != http.StatusConflict {
		t.Fatalf("split-brain worker A renew = %d (%s), want 409", code, raw)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-split-1/complete",
		"hanzo", "u-w1", "w1@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w2", "w2@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w2", "w2@hanzo.ai", false, nil, map[string]any{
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
		"hanzo", "u-w3", "w3@hanzo.ai", false, nil, map[string]any{"worker_id": "worker-c"})
	if code != http.StatusConflict {
		t.Fatalf("claim on completed job = %d, want 409", code)
	}

	// 10. Read-side SQL receipt index returns all 3 unique signed receipts; verify offline + replay!
	code, _, raw = doAs(t, app, http.MethodGet, "/v1/compute/receipts?job_id=job-split-1",
		"hanzo", "u-w2", "w2@hanzo.ai", false, nil, nil)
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
	finalLease := replayClean.Leases[QuasarJobLeasePrefix+"job-split-1"]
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
		"hanzo", "u-alice", "alice@hanzo.ai", false, nil, nil)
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

	sockDir, err := os.MkdirTemp("/tmp", "cancelwf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)

	wf := zip.New(zip.Config{Logger: luxlog.New("wf")})
	wf.Post("/workflow/cancel", func(_ context.Context, in *client.CancelIn) (*cloud.Unit, error) {
		return &cloud.Unit{}, nil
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

	// Claim job -> token 1, renew -> token 2.
	code, _, raw := doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/claim",
		"hanzo", "u-w1", "", false, nil, map[string]any{"worker_id": "worker-1", "lease_seconds": 120})
	if code != http.StatusOK {
		t.Fatalf("claim = %d (%s)", code, raw)
	}
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/renew",
		"hanzo", "u-w1", "", false, nil, map[string]any{"worker_id": "worker-1", "fencing_token": 1})
	if code != http.StatusOK {
		t.Fatalf("renew = %d (%s)", code, raw)
	}

	// Cancel presenting stale token 1 (< current 2) -> rejected 409!
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/cancel",
		"hanzo", "u-w1", "", false, nil, map[string]any{"reason": "stale-cancel", "fencing_token": 1})
	if code != http.StatusConflict {
		t.Fatalf("stale cancel = %d (%s), want 409", code, raw)
	}

	// Cancel presenting current token 2 -> 200 OK, advances epoch to 3, emits signed cancellation receipt.
	code, _, raw = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/cancel",
		"hanzo", "u-w1", "", false, nil, map[string]any{"reason": "operator-stop", "fencing_token": 2})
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
		"hanzo", "u-w1", "", false, nil, map[string]any{"worker_id": "worker-1", "fencing_token": 2})
	if code != http.StatusConflict {
		t.Fatalf("post-cancel worker renew = %d, want 409", code)
	}
	code, _, _ = doAs(t, app, http.MethodPost, "/v1/gpus/queue/job-cancel-1/complete",
		"hanzo", "u-w1", "", false, nil, map[string]any{"worker_id": "worker-1", "fencing_token": 2, "status": "succeeded"})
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
	base := buildJobClaimReceipt("node-1", JobLease{
		LeaseKey:     QuasarJobLeasePrefix + "job-det-1",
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

	// Self-verifies offline without SQL or expectedPub, AND against s1.PublicKey().
	if err := r1.VerifyMLDSA65(nil); err != nil {
		t.Fatalf("self-verify: %v", err)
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
