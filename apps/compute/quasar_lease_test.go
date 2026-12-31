package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/topology"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestQuasarLeaseCanonicalKeys(t *testing.T) {
	devKey, err := QuasarDeviceLeaseKey("  DEV_0123456789abcdef0123456789abcdef ")
	if err != nil {
		t.Fatalf("QuasarDeviceLeaseKey: %v", err)
	}
	if devKey != "/hanzo/ha/compute/leases/dev_0123456789abcdef0123456789abcdef" {
		t.Fatalf("devKey = %q", devKey)
	}

	resKey, err := QuasarReservationLeaseKey("hanzo", "res-abc123")
	if err != nil {
		t.Fatalf("QuasarReservationLeaseKey: %v", err)
	}
	if resKey != "/hanzo/ha/compute/orgs/hanzo/reservations/res-abc123" {
		t.Fatalf("resKey = %q", resKey)
	}

	jobKey, err := QuasarJobLeaseKey("hanzo", "job-xyz789")
	if err != nil {
		t.Fatalf("QuasarJobLeaseKey: %v", err)
	}
	if jobKey != "/hanzo/ha/compute/orgs/hanzo/jobs/job-xyz789" {
		t.Fatalf("jobKey = %q", jobKey)
	}

	for _, bad := range []string{"", " ", "../escape", "a/b", "a\\b", "dev id"} {
		if _, err := QuasarDeviceLeaseKey(bad); err == nil {
			t.Errorf("QuasarDeviceLeaseKey(%q) succeeded, want error", bad)
		}
		if _, err := QuasarReservationLeaseKey("hanzo", bad); err == nil {
			t.Errorf("QuasarReservationLeaseKey(hanzo, %q) succeeded, want error", bad)
		}
		if _, err := QuasarReservationLeaseKey(bad, "res-1"); err == nil {
			t.Errorf("QuasarReservationLeaseKey(%q, res-1) succeeded, want error", bad)
		}
		if _, err := QuasarJobLeaseKey("hanzo", bad); err == nil {
			t.Errorf("QuasarJobLeaseKey(hanzo, %q) succeeded, want error", bad)
		}
		if _, err := QuasarJobLeaseKey(bad, "job-1"); err == nil {
			t.Errorf("QuasarJobLeaseKey(%q, job-1) succeeded, want error", bad)
		}
	}
}

// Proves invariant 1: concurrent conflicting exclusive reservations on the same
// device produce strictly 1 winner and 0 oversell, with zero data races.
func TestQuasarLeaseConcurrentExclusiveConflictSingleWinner(t *testing.T) {
	now := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	auth := NewQuasarLeaseAuthority(nil, "node-a", func() time.Time { return now })

	const contenders = 24
	var (
		wg        sync.WaitGroup
		winners   atomic.Int32
		conflicts atomic.Int32
		otherErrs atomic.Int32
		winMu     sync.Mutex
		winGrant  ReservationGrant
	)

	start := make(chan struct{})
	for i := range contenders {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			// Alternate target ordering across goroutines to prove deadlock freedom.
			targets := []string{dgxID, evoID}
			if idx%2 == 1 {
				targets = []string{evoID, dgxID}
			}
			grant, err := auth.AcquireReservation(context.Background(), ReservationLeaseRequest{
				Org:           "hanzo",
				ReservationID: fmt.Sprintf("res-race-%02d", idx),
				Targets:       targets,
				Holder:        fmt.Sprintf("user-%02d", idx),
				Exclusive:     true,
				TTL:           10 * time.Minute,
			})
			if err == nil {
				winners.Add(1)
				winMu.Lock()
				winGrant = grant
				winMu.Unlock()
				return
			}
			var ce *LeaseConflictError
			if errors.As(err, &ce) || errors.Is(err, ErrLeaseConflict) {
				conflicts.Add(1)
				return
			}
			otherErrs.Add(1)
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 {
		t.Fatalf("winners = %d, want strictly 1 (conflicts=%d other=%d)", winners.Load(), conflicts.Load(), otherErrs.Load())
	}
	if conflicts.Load() != contenders-1 || otherErrs.Load() != 0 {
		t.Fatalf("conflicts = %d (want %d), otherErrs = %d (want 0)", conflicts.Load(), contenders-1, otherErrs.Load())
	}
	if winGrant.FencingToken == 0 {
		t.Fatalf("winning grant has zero fencing token: %+v", winGrant)
	}
	wantResKey, _ := QuasarReservationLeaseKey("hanzo", winGrant.ReservationID)
	if winGrant.LeaseKey != wantResKey {
		t.Fatalf("unexpected reservation lease key: %q, want %q", winGrant.LeaseKey, wantResKey)
	}

	// Verify both devices are held by the exact single winner with positive tokens.
	for _, dev := range []string{dgxID, evoID} {
		fl, ok, err := auth.InspectDeviceLease(context.Background(), dev)
		if err != nil || !ok {
			t.Fatalf("InspectDeviceLease(%s) = (%+v, %v, %v)", dev, fl, ok, err)
		}
		if fl.ReservationID != winGrant.ReservationID {
			t.Fatalf("device %s held by %q, want single winner %q", dev, fl.ReservationID, winGrant.ReservationID)
		}
		if fl.FencingToken != winGrant.DeviceTokens[dev] || fl.FencingToken == 0 {
			t.Fatalf("device %s token = %d, want %d", dev, fl.FencingToken, winGrant.DeviceTokens[dev])
		}
	}
}

// Proves invariant 2: monotonic fencing epochs on acquire/renew/release, and
// deterministic rejection of expired leases and stale fencing tokens.
func TestQuasarLeaseMonotonicFencingAndExpiryRejection(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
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

	auth := NewQuasarLeaseAuthority(nil, "node-a", clock)
	ctx := context.Background()

	// 1. Acquire initial exclusive lease -> fencing token 1.
	fl1, err := auth.AcquireDeviceLease(ctx, DeviceLeaseRequest{
		Org:           "hanzo",
		DeviceID:      dgxID,
		ReservationID: "res-1",
		Holder:        "alice",
		Exclusive:     true,
		TTL:           2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("AcquireDeviceLease #1: %v", err)
	}
	if fl1.FencingToken != 1 {
		t.Fatalf("initial FencingToken = %d, want 1", fl1.FencingToken)
	}

	// Validating current token succeeds.
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-1", fl1.FencingToken); err != nil {
		t.Fatalf("ValidateFencingToken(1) failed: %v", err)
	}
	// Wrong reservation or zero token rejected.
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-other", fl1.FencingToken); !errors.Is(err, ErrLeaseHolderMismatch) {
		t.Fatalf("wrong reservation err = %v, want ErrLeaseHolderMismatch", err)
	}
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-1", 0); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("zero token err = %v, want ErrStaleFencingToken", err)
	}

	// 2. Renew advances fencing token strictly monotonically (1 -> 2).
	fl2, err := auth.RenewDeviceLease(ctx, dgxID, "alice", "res-1", fl1.FencingToken, 3*time.Minute)
	if err != nil {
		t.Fatalf("RenewDeviceLease: %v", err)
	}
	if fl2.FencingToken <= fl1.FencingToken {
		t.Fatalf("renew token %d did not strictly exceed %d", fl2.FencingToken, fl1.FencingToken)
	}

	// Stale token 1 is now deterministically rejected for validation, renewal, and job admission!
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-1", fl1.FencingToken); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("stale token validation err = %v, want ErrStaleFencingToken", err)
	}
	if _, err := auth.RenewDeviceLease(ctx, dgxID, "alice", "res-1", fl1.FencingToken, time.Minute); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("stale token renew err = %v, want ErrStaleFencingToken", err)
	}
	if _, err := auth.CheckDeviceAdmission(ctx, "hanzo", dgxID, "res-1", "alice", false, fl1.FencingToken); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("stale token admission err = %v, want ErrStaleFencingToken", err)
	}
	// Fresh token 2 is admitted.
	if tok, err := auth.CheckDeviceAdmission(ctx, "hanzo", dgxID, "res-1", "alice", false, fl2.FencingToken); err != nil || tok != fl2.FencingToken {
		t.Fatalf("fresh token admission = (%d, %v), want (%d, nil)", tok, err, fl2.FencingToken)
	}

	// 3. Advance clock past lease expiry -> expired lease deterministically rejected.
	advance(4 * time.Minute)
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-1", fl2.FencingToken); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired lease validation err = %v, want ErrLeaseExpired", err)
	}
	if _, err := auth.RenewDeviceLease(ctx, dgxID, "alice", "res-1", fl2.FencingToken, time.Minute); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired lease renew err = %v, want ErrLeaseExpired", err)
	}
	if _, err := auth.CheckDeviceAdmission(ctx, "hanzo", dgxID, "res-1", "alice", false, fl2.FencingToken); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired lease admission err = %v, want ErrLeaseExpired", err)
	}

	// 4. New holder acquires after expiry -> fencing token strictly advances (2 -> 3).
	fl3, err := auth.AcquireDeviceLease(ctx, DeviceLeaseRequest{
		Org:           "hanzo",
		DeviceID:      dgxID,
		ReservationID: "res-2",
		Holder:        "bob",
		Exclusive:     true,
		TTL:           5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("AcquireDeviceLease after expiry: %v", err)
	}
	if fl3.FencingToken <= fl2.FencingToken {
		t.Fatalf("post-expiry token %d did not strictly exceed %d", fl3.FencingToken, fl2.FencingToken)
	}
	// Previous holder's token 2 is now rejected as stale.
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-1", fl2.FencingToken); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("pre-takeover token err = %v, want ErrStaleFencingToken", err)
	}

	// 5. Explicit release advances epoch (3 -> 4) so bob's token 3 can never be reused.
	if err := auth.ReleaseDeviceLease(ctx, "hanzo", dgxID, "bob", "res-2", false); err != nil {
		t.Fatalf("ReleaseDeviceLease: %v", err)
	}
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-2", fl3.FencingToken); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("post-release token err = %v, want ErrStaleFencingToken", err)
	}
}

// Proves invariant 5: quorum loss fails closed — zero conflicting grants, zero
// renewals, zero validations admitted while below quorum.
func TestQuasarLeaseQuorumLossFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 27, 20, 30, 0, 0, time.UTC)
	p1 := lease.NewMemoryStore("quasar-1")
	p2 := lease.NewMemoryStore("quasar-2")
	p3 := lease.NewMemoryStore("quasar-3")

	qs, err := lease.NewQuorumStore(topology.ProfileCFT3, p1, p2, p3)
	if err != nil {
		t.Fatalf("NewQuorumStore: %v", err)
	}
	auth := NewQuasarLeaseAuthority(qs, "cloud-1", func() time.Time { return now })
	ctx := context.Background()

	// With 3/3 quorum healthy, acquire succeeds.
	fl, err := auth.AcquireDeviceLease(ctx, DeviceLeaseRequest{
		Org:           "hanzo",
		DeviceID:      dgxID,
		ReservationID: "res-quorum-1",
		Holder:        "alice",
		Exclusive:     true,
		TTL:           10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("AcquireDeviceLease with 3/3 quorum: %v", err)
	}
	if fl.FencingToken != 1 {
		t.Fatalf("FencingToken = %d, want 1", fl.FencingToken)
	}

	// Drop 2 of 3 peers -> 1/3 left < quorum 2 (quorum lost!).
	p2.SetAvailable(false)
	p3.SetAvailable(false)

	// Every mutating and verifying operation MUST fail closed with ErrLeaseQuorumLost.
	if _, err := auth.AcquireDeviceLease(ctx, DeviceLeaseRequest{
		Org:           "hanzo",
		DeviceID:      dgxID,
		ReservationID: "res-split-brain",
		Holder:        "mallory",
		Exclusive:     true,
		TTL:           5 * time.Minute,
	}); !errors.Is(err, ErrLeaseQuorumLost) {
		t.Fatalf("conflicting acquire under quorum loss err = %v, want ErrLeaseQuorumLost", err)
	}

	if _, err := auth.AcquireReservation(ctx, ReservationLeaseRequest{
		Org:           "hanzo",
		ReservationID: "res-fresh-under-partition",
		Targets:       []string{evoID},
		Holder:        "bob",
		Exclusive:     true,
		TTL:           5 * time.Minute,
	}); !errors.Is(err, ErrLeaseQuorumLost) {
		t.Fatalf("fresh acquire under quorum loss err = %v, want ErrLeaseQuorumLost", err)
	}

	if _, err := auth.RenewDeviceLease(ctx, dgxID, "alice", "res-quorum-1", fl.FencingToken, 10*time.Minute); !errors.Is(err, ErrLeaseQuorumLost) {
		t.Fatalf("renew under quorum loss err = %v, want ErrLeaseQuorumLost", err)
	}

	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-quorum-1", fl.FencingToken); !errors.Is(err, ErrLeaseQuorumLost) {
		t.Fatalf("validate under quorum loss err = %v, want ErrLeaseQuorumLost", err)
	}

	if _, err := auth.CheckDeviceAdmission(ctx, "hanzo", dgxID, "res-quorum-1", "alice", false, fl.FencingToken); !errors.Is(err, ErrLeaseQuorumLost) {
		t.Fatalf("admission under quorum loss err = %v, want ErrLeaseQuorumLost", err)
	}

	// Restore 1 peer (2/3 quorum restored): original lease is intact and protected.
	p2.SetAvailable(true)
	if _, err := auth.ValidateFencingToken(ctx, dgxID, "res-quorum-1", fl.FencingToken); err != nil {
		t.Fatalf("validate after quorum recovery: %v", err)
	}
	if _, err := auth.AcquireDeviceLease(ctx, DeviceLeaseRequest{
		Org:           "hanzo",
		DeviceID:      dgxID,
		ReservationID: "res-conflict-after-recovery",
		Holder:        "mallory",
		Exclusive:     true,
		TTL:           5 * time.Minute,
	}); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("conflicting acquire after quorum recovery err = %v, want ErrLeaseConflict", err)
	}
}

// Verifies NewQuasarLeaseAuthorityFromEnv fails closed when Pure-PQ ZAP endpoints
// are configured without PQ TLS or with forbidden http:// scheme.
func TestQuasarLeaseAuthorityFromEnvFailClosed(t *testing.T) {
	t.Setenv("QUASAR_ZAP_ENDPOINTS", "http://127.0.0.1:9182")
	if _, err := NewQuasarLeaseAuthorityFromEnv("node-1", nil); err == nil {
		t.Fatal("http:// endpoint succeeded, want fail-closed error")
	}

	t.Cleanup(zt.SetDefaultPQTLSPathForTest(t.TempDir()))
	t.Setenv("QUASAR_ZAP_ENDPOINTS", "zap+pq://127.0.0.1:9182")
	t.Setenv("QUASAR_CA_FILE", "")
	t.Setenv("QUASAR_CERT_FILE", "")
	t.Setenv("QUASAR_KEY_FILE", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	if _, err := NewQuasarLeaseAuthorityFromEnv("node-1", nil); err == nil {
		t.Fatal("zap+pq:// without PQ TLS succeeded, want fail-closed ErrPQConfigRequired")
	}
}

// End-to-end HTTP wiring test: reservation acquires Quasar fencing token, job
// submission stamps token into worker input, and stale token is rejected 409.
func TestQuasarLeaseHTTPReservationAndJobFencing(t *testing.T) {
	now := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("COMPUTE_URL", "http://127.0.0.1:1")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	b := cloud.NewBase(cloud.Deps{}, "visor")
	stores := cloud.NewOrgStore[*computeStore](b, "compute", openComputeStore)
	leases := NewQuasarLeaseAuthority(nil, "http-test", clock)
	signer, err := NewComputeReceiptSigner(nil, "http-test-signer")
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
	g.Post("/fleet/reservations", o.createFleetReservation, zip.WithStatus(http.StatusCreated))
	g.Delete("/fleet/reservations/:id", o.deleteFleetReservation)
	mountGPURoutes(app, o)

	machines(t, dgx)

	sockDir, err := os.MkdirTemp("/tmp", "quasarwf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)

	var (
		inputMu   sync.Mutex
		lastInput map[string]any
	)
	wf := zip.New(zip.Config{Logger: luxlog.New("wf")})
	wf.Post("/workflow/enqueue", func(_ context.Context, in *client.EnqueueIn) (*client.Activity, error) {
		var m map[string]any
		_ = json.Unmarshal(in.Input, &m)
		inputMu.Lock()
		lastInput = m
		inputMu.Unlock()
		row, _ := json.Marshal(tasks.StandaloneActivity{
			Execution: tasks.ExecutionRef{WorkflowId: in.ID, RunId: in.ID},
			Type:      tasks.TypeRef{Name: in.Type},
			TaskQueue: in.Queue,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		})
		return &client.Activity{Row: row}, nil
	}, zip.WithOperationID(client.WorkflowEnqueue))
	sock := zip.SocketPath("flow")
	go func() { _ = wf.Listen(sock) }()
	t.Cleanup(func() { _ = wf.Shutdown() })
	for range 300 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Acquire exclusive reservation via HTTP -> returns monotonic fencing token & lease key.
	code, _, body := doAs(t, app, http.MethodPost, "/v1/compute/fleet/reservations", "hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
		"targets":          []string{dgxID},
		"duration_seconds": 600,
		"exclusive":        true,
	})
	if code != http.StatusCreated {
		t.Fatalf("create reservation = %d: %s", code, body)
	}
	var res FleetReservation
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode reservation: %v", err)
	}
	wantResKey, _ := QuasarReservationLeaseKey("hanzo", res.ID)
	if res.FencingToken == 0 || res.LeaseKey != wantResKey {
		t.Fatalf("expected fencing token and lease key %q, got %+v", wantResKey, res)
	}

	// Submit job with stale/wrong fencing token -> 409 Conflict.
	code, _, body = doAs(t, app, http.MethodPost, "/v1/gpus/runs", "hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
		"gpu":            dgxID,
		"type":           "echo",
		"reservation_id": res.ID,
		"fencing_token":  res.FencingToken + 99,
	})
	if code != http.StatusConflict {
		t.Fatalf("stale fencing token job submit = %d (%s), want 409", code, body)
	}

	// Submit job with matching reservation & fencing token -> 200 and input carries fencing_token + lease_key.
	code, _, body = doAs(t, app, http.MethodPost, "/v1/gpus/runs", "hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
		"gpu":            dgxID,
		"type":           "echo",
		"reservation_id": res.ID,
		"fencing_token":  res.FencingToken,
	})
	if code != http.StatusOK {
		t.Fatalf("valid fencing token job submit = %d: %s", code, body)
	}
	inputMu.Lock()
	gotTok, _ := lastInput["fencing_token"].(float64)
	gotKey, _ := lastInput["lease_key"].(string)
	inputMu.Unlock()
	if uint64(gotTok) != res.FencingToken {
		t.Fatalf("enqueued input fencing_token = %v, want %d", gotTok, res.FencingToken)
	}
	if gotKey != QuasarDeviceLeasePrefix+dgxID {
		t.Fatalf("enqueued input lease_key = %q, want %q", gotKey, QuasarDeviceLeasePrefix+dgxID)
	}

	// Release reservation with matching fencing token -> subsequent submit with old fencing token is rejected 409!
	delHdr := adminOf("hanzo")
	delHdr["X-Fencing-Token"] = fmt.Sprintf("%d", res.FencingToken)
	code, _, body = doAs(t, app, http.MethodDelete, "/v1/compute/fleet/reservations/"+res.ID, "hanzo", "u-alice", "alice@hanzo.ai", false, delHdr, nil)
	if code != http.StatusOK {
		t.Fatalf("release reservation = %d: %s", code, body)
	}
	code, _, body = doAs(t, app, http.MethodPost, "/v1/gpus/runs", "hanzo", "u-alice", "alice@hanzo.ai", false, adminOf("hanzo"), map[string]any{
		"gpu":            dgxID,
		"type":           "echo",
		"reservation_id": res.ID,
		"fencing_token":  res.FencingToken,
	})
	if code != http.StatusConflict {
		t.Fatalf("post-release stale fencing token submit = %d (%s), want 409", code, body)
	}
}
