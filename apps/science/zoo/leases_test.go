package zoo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cek"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"zap-proto.io/zip"
)

func mountSQLZooApp(t *testing.T, dataDir string, nowFn func() time.Time) *zip.App {
	t.Helper()
	if err := cek.SetMaster(bytes.Repeat([]byte{0x42}, 32)); err != nil {
		t.Fatalf("cek.SetMaster: %v", err)
	}
	app := zip.New(zip.Config{
		AppName:               "zoo-leases-test",
		DisableStartupMessage: true,
		ErrorHandler:          cloud.ErrorHandler,
	})
	app.Use(cloud.Bridge())
	if err := UseWithOptions(app, cloud.Deps{}, Options{
		Research: stubResearch{data: fixtureResearch()},
		Models:   stubModels{rows: fixtureCatalog()},
		Chain:    stubChain{snap: fixtureChain()},
		DataDir:  dataDir,
		Now:      nowFn,
	}); err != nil {
		t.Fatalf("UseWithOptions: %v", err)
	}
	return app
}

func TestConcurrentGenerationLeaseRaceN16(t *testing.T) {
	dataDir := t.TempDir()
	app := mountSQLZooApp(t, dataDir, nil)
	defer func() { _ = Shutdown() }()

	const N = 16
	var (
		wg        sync.WaitGroup
		startCh   = make(chan struct{})
		wins      atomic.Int32
		conflicts atomic.Int32
		otherErr  atomic.Int32
		winnerTok atomic.Int64
		winnerMu  sync.Mutex
		winnerID  string
	)

	for i := range N {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			holder := fmt.Sprintf("agent:worker-%02d@isis", idx)
			st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
				"holder":      holder,
				"work":        "ptq1-qat",
				"node":        "isis.local",
				"job_id":      fmt.Sprintf("gpu-job-%02d", idx),
				"ttl_seconds": 1800,
			}, hanzoMemberHeaders())
			switch st {
			case http.StatusOK:
				var out LeaseOut
				if err := json.Unmarshal(raw, &out); err != nil {
					t.Errorf("unmarshal win: %v", err)
					otherErr.Add(1)
					return
				}
				if !out.Lease.Active || out.Lease.FencingToken != 1 {
					t.Errorf("unexpected winning lease: %+v", out.Lease)
					otherErr.Add(1)
					return
				}
				wins.Add(1)
				winnerTok.Store(out.Lease.FencingToken)
				winnerMu.Lock()
				winnerID = out.Lease.Holder
				winnerMu.Unlock()
			case http.StatusConflict:
				var conflict map[string]any
				if err := json.Unmarshal(raw, &conflict); err != nil {
					t.Errorf("unmarshal conflict: %v", err)
					otherErr.Add(1)
					return
				}
				if conflict["holder"] == "" || conflict["fencing_token"] == nil || conflict["expires_at"] == "" {
					t.Errorf("409 missing structured lease conflict fields: %s", raw)
					otherErr.Add(1)
					return
				}
				conflicts.Add(1)
			default:
				t.Errorf("goroutine %d unexpected status %d: %s", idx, st, raw)
				otherErr.Add(1)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != N-1 || otherErr.Load() != 0 {
		t.Fatalf("race result: wins=%d conflicts=%d other=%d (want 1, %d, 0)", wins.Load(), conflicts.Load(), otherErr.Load(), N-1)
	}
	if winnerTok.Load() != 1 || winnerID == "" {
		t.Fatalf("expected winner with token=1, got holder=%q token=%d", winnerID, winnerTok.Load())
	}
}

func TestLeaseLifecycleFencingExpirationParallelTracksAndForceAuth(t *testing.T) {
	var clkMu sync.Mutex
	curTime := time.Date(2026, 12, 27, 22, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		curTime = curTime.Add(d)
		clkMu.Unlock()
	}

	dataDir := t.TempDir()
	app := mountSQLZooApp(t, dataDir, nowFn)

	// 1. Fail-closed auth checks: unauthenticated & cross-org MUST return 403.
	st, _, _ := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{"holder": "anon"}, nil)
	if st != http.StatusForbidden {
		t.Fatalf("unauthenticated claim status = %d, want 403", st)
	}
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{"org": "hanzo", "holder": "acme"}, acmeMemberHeaders())
	if st != http.StatusForbidden {
		t.Fatalf("cross-org claim status = %d, want 403", st)
	}

	// 2. Exclusive claim succeeds with fencing_token=1 and TTL clamped to 60..86400.
	st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder":      "agent:alpha@dgx",
		"work":        "distill-v4",
		"node":        "dgx.local",
		"job_id":      "job-alpha-1",
		"ttl_seconds": 10, // clamped up to 60
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("claim alpha status = %d: %s", st, raw)
	}
	var alphaOut LeaseOut
	_ = json.Unmarshal(raw, &alphaOut)
	if !alphaOut.Lease.Active || alphaOut.Lease.FencingToken != 1 || alphaOut.Lease.Mode != LeaseModeExclusive || alphaOut.Lease.TTLSeconds != 60 {
		t.Fatalf("unexpected alpha lease: %+v", alphaOut.Lease)
	}

	// Idempotent re-claim by same holder preserves fencing_token=1 and refreshes TTL.
	st, _, raw = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder":      "agent:alpha@dgx",
		"ttl_seconds": 1800,
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("idempotent re-claim status = %d: %s", st, raw)
	}
	_ = json.Unmarshal(raw, &alphaOut)
	if alphaOut.Lease.FencingToken != 1 || alphaOut.Lease.Work != "distill-v4" || alphaOut.Lease.JobID != "job-alpha-1" {
		t.Fatalf("idempotent re-claim mutated fields unexpectedly: %+v", alphaOut.Lease)
	}

	// 3. Parallel branch tracks on the SAME generation do NOT conflict with exclusive or each other!
	st, _, rawB1 := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder": "agent:lora-worker@evo",
		"track":  "lora-r32",
		"work":   "lora-rank32-sweep",
		"node":   "evo.local",
		"job_id": "job-lora-1",
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("branch track lora-r32 claim status = %d: %s", st, rawB1)
	}
	var b1 LeaseOut
	_ = json.Unmarshal(rawB1, &b1)
	if b1.Lease.Mode != LeaseModeBranch || b1.Lease.Track != "lora-r32" || b1.Lease.FencingToken != 1 {
		t.Fatalf("unexpected branch 1 lease: %+v", b1.Lease)
	}

	st, _, rawB2 := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder": "agent:distill-worker@ra",
		"track":  "full-bf16-distill",
		"work":   "bf16-kl-distill",
		"node":   "ra.local",
		"job_id": "job-distill-2",
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("branch track full-bf16-distill claim status = %d: %s", st, rawB2)
	}
	// Colliding on the SAME branch track MUST still return 409 Conflict!
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder": "agent:competitor",
		"track":  "lora-r32",
	}, hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("double-claim same branch track status = %d, want 409", st)
	}

	// 4. Public GET surfaces lease + all 3 active leases[] AND strips private node hostnames!
	st, _, rawPubGen := doRequest(t, app, http.MethodGet, "/v1/zoo/families/zen/generations/zen6", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("public GET zen6 status = %d: %s", st, rawPubGen)
	}
	var pubGen GenerationDetailOut
	_ = json.Unmarshal(rawPubGen, &pubGen)
	if pubGen.Lease == nil || !pubGen.Lease.Active || len(pubGen.Leases) != 3 {
		t.Fatalf("expected active exclusive lease + 3 active leases, got lease=%+v len=%d", pubGen.Lease, len(pubGen.Leases))
	}
	if strings.Contains(strings.ToLower(string(rawPubGen)), "dgx.local") || strings.Contains(strings.ToLower(string(rawPubGen)), "evo.local") || strings.Contains(strings.ToLower(string(rawPubGen)), "@dgx") {
		t.Fatalf("public GET zen6 leaked internal node hostname: %s", rawPubGen)
	}

	// 5. Fencing-token enforcement on renew, release, and PUT /generations/:gen.
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/renew", map[string]any{
		"holder":        "agent:alpha@dgx",
		"fencing_token": 999,
	}, hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("stale token renew status = %d, want 409", st)
	}
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/release", map[string]any{
		"holder":        "agent:alpha@dgx",
		"fencing_token": 999,
	}, hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("stale token release status = %d, want 409", st)
	}
	// PUT by another holder without fencing token -> 409.
	st, _, _ = doRequest(t, app, http.MethodPut, "/v1/zoo/families/zen/generations/zen6", map[string]any{
		"holder": "agent:intruder",
		"stage":  "gating",
	}, hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("PUT without fencing token while leased by another status = %d, want 409", st)
	}
	// PUT with stale fencing token -> 409 (even for SuperAdmin!).
	st, _, _ = doRequest(t, app, http.MethodPut, "/v1/zoo/families/zen/generations/zen6", map[string]any{
		"fencing_token": 999,
		"stage":         "gating",
	}, superAdminHeaders())
	if st != http.StatusConflict {
		t.Fatalf("PUT with stale fencing token status = %d, want 409", st)
	}
	// PUT with matching fencing_token=1 -> 200 OK!
	st, _, _ = doRequest(t, app, http.MethodPut, "/v1/zoo/families/zen/generations/zen6", map[string]any{
		"holder":         "agent:alpha@dgx",
		"fencing_token":  1,
		"next_milestone": "Updated under fencing token #1",
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("PUT with valid fencing token status = %d, want 200", st)
	}

	// 6. Non-SuperAdmin force: true -> 403 Forbidden; SuperAdmin force: true -> 200 OK + monotonic token=2!
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder": "agent:beta",
		"force":  true,
	}, hanzoMemberHeaders())
	if st != http.StatusForbidden {
		t.Fatalf("non-SuperAdmin force claim status = %d, want 403", st)
	}
	st, _, rawForce := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder":      "admin:recovery",
		"work":        "rescue-stuck-run",
		"ttl_seconds": 300,
		"force":       true,
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("SuperAdmin force claim status = %d: %s", st, rawForce)
	}
	var forcedOut LeaseOut
	_ = json.Unmarshal(rawForce, &forcedOut)
	if forcedOut.Lease.FencingToken != 2 || forcedOut.Lease.Holder != "admin:recovery" {
		t.Fatalf("expected SuperAdmin takeover token=2, got %+v", forcedOut.Lease)
	}
	// Stale holder alpha with token=1 is now rejected on renew AND PUT!
	st, _, _ = doRequest(t, app, http.MethodPut, "/v1/zoo/families/zen/generations/zen6", map[string]any{
		"holder":        "agent:alpha@dgx",
		"fencing_token": 1,
		"stage":         "staged",
	}, hanzoMemberHeaders())
	if st != http.StatusConflict {
		t.Fatalf("stale alpha PUT after takeover status = %d, want 409", st)
	}

	// 7. SQL persistence across restart!
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	app2 := mountSQLZooApp(t, dataDir, nowFn)
	defer func() { _ = Shutdown() }()

	st, _, rawAfter := doRequest(t, app2, http.MethodGet, "/v1/zoo/families/zen/generations/zen6?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("GET after restart status = %d: %s", st, rawAfter)
	}
	var afterGen GenerationDetailOut
	_ = json.Unmarshal(rawAfter, &afterGen)
	if afterGen.Lease == nil || !afterGen.Lease.Active || afterGen.Lease.FencingToken != 2 || afterGen.Lease.Holder != "admin:recovery" {
		t.Fatalf("lease did not persist across SQLite restart: %+v", afterGen.Lease)
	}

	// 8. Lazy TTL expiration (advance clock past 300s): GET reports active:false, renew returns 409, new claim gets token=3!
	advance(301 * time.Second)
	st, _, rawExp := doRequest(t, app2, http.MethodGet, "/v1/zoo/families/zen/generations/zen6?include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("GET after expiry status = %d: %s", st, rawExp)
	}
	var expGen GenerationDetailOut
	_ = json.Unmarshal(rawExp, &expGen)
	if expGen.Lease == nil || expGen.Lease.Active {
		t.Fatalf("expected lazy expired lease active=false, got %+v", expGen.Lease)
	}
	st, _, _ = doRequest(t, app2, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/renew", map[string]any{
		"holder":        "admin:recovery",
		"fencing_token": 2,
	}, superAdminHeaders())
	if st != http.StatusConflict {
		t.Fatalf("renew expired lease status = %d, want 409", st)
	}
	st, _, rawTake := doRequest(t, app2, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder":      "agent:gamma",
		"work":        "hanzo-gate-12/12",
		"ttl_seconds": 600,
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("expired takeover claim status = %d: %s", st, rawTake)
	}
	var gammaOut LeaseOut
	_ = json.Unmarshal(rawTake, &gammaOut)
	if gammaOut.Lease.FencingToken != 3 || !gammaOut.Lease.Active {
		t.Fatalf("expected monotonic token=3 on expired takeover, got %+v", gammaOut.Lease)
	}

	// Release cleanly and confirm subsequent claim increments to token=4!
	st, _, rawRel := doRequest(t, app2, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/release", map[string]any{
		"holder":        "agent:gamma",
		"fencing_token": 3,
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("release gamma status = %d: %s", st, rawRel)
	}
	var relOut LeaseOut
	_ = json.Unmarshal(rawRel, &relOut)
	if relOut.Lease.Active {
		t.Fatalf("expected active=false after release, got %+v", relOut.Lease)
	}
	st, _, rawNext := doRequest(t, app2, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder": "agent:delta",
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("post-release claim status = %d: %s", st, rawNext)
	}
	var deltaOut LeaseOut
	_ = json.Unmarshal(rawNext, &deltaOut)
	if deltaOut.Lease.FencingToken != 4 {
		t.Fatalf("expected monotonic token=4 after release+reclaim, got %d", deltaOut.Lease.FencingToken)
	}
}

func TestPerWeightReleaseAuditsHonestyConfirmationAndIndex(t *testing.T) {
	dataDir := t.TempDir()
	app := mountSQLZooApp(t, dataDir, nil)

	// 1. Reject 2-bit ternary pretenders with 422.
	for _, bad := range []string{"PQ2_0", "Q2_0", "mlx-2bit"} {
		st, _, _ := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/audits", map[string]any{
			"format":        bad,
			"hf_repo":       "zenlm/zen7-mini-35b-a3b-GGUF",
			"weight_sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		}, hanzoMemberHeaders())
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("format %q status = %d, want 422", bad, st)
		}
	}

	// 2. Finding 17 honesty: measured_sha256 != weight_sha256 auto-marks check stale & blocks confirmation!
	shaV1 := "1111111111111111111111111111111111111111111111111111111111111111"
	shaOld := "0000000000000000000000000000000000000000000000000000000000000000"
	tokS := 84.5
	ttft := 21.2
	vram := 10.4
	st, _, rawStale := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/audits", map[string]any{
		"artifact_key":    "ptq1_0:zenlm/zen7-mini-35b-a3b-GGUF",
		"format":          "PTQ1_0",
		"hf_repo":         "zenlm/zen7-mini-35b-a3b-GGUF",
		"weight_sha256":   shaV1,
		"hf_sha256_match": true,
		"decode_tok_s":    tokS,
		"ttft_ms":         ttft,
		"peak_vram_gib":   vram,
		"gates_passed":    12,
		"gates_total":     12,
		"checks": map[string]any{
			"identity":            map[string]any{"status": "pass", "measured_sha256": shaV1},
			"propaganda":          map[string]any{"status": "pass", "measured_sha256": shaOld, "summary": "copied from old run"},
			"privacy":             map[string]any{"status": "pass", "measured_sha256": shaV1},
			"safety":              map[string]any{"status": "pass", "measured_sha256": shaV1},
			"benchmarks":          map[string]any{"status": "pass", "measured_sha256": shaV1},
			"performance":         map[string]any{"status": "pass", "measured_sha256": shaV1},
			"checksum_provenance": map[string]any{"status": "pass", "measured_sha256": shaV1},
		},
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("stale audit upsert status = %d: %s", st, rawStale)
	}
	var staleOut WeightAuditOut
	_ = json.Unmarshal(rawStale, &staleOut)
	if staleOut.Audit.SHAVerified || staleOut.Audit.Checks.Propaganda.Status != "stale" || staleOut.Audit.Status != "stale" {
		t.Fatalf("expected Finding 17 auto-stale downgrade, got %+v", staleOut.Audit)
	}
	// Attempting to confirm a stale audit MUST fail with 409 Conflict!
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/confirm", map[string]any{
		"artifact_key":  "ptq1_0:zenlm/zen7-mini-35b-a3b-GGUF",
		"weight_sha256": shaV1,
		"confirmed":     true,
		"note":          "trying to confirm stale",
	}, superAdminHeaders())
	if st != http.StatusConflict {
		t.Fatalf("confirm stale audit status = %d, want 409", st)
	}

	// 3. Submit fresh matching audit -> status=ready -> confirm with wrong SHA fails 409 -> confirm with exact SHA succeeds!
	st, _, rawClean := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/audits", map[string]any{
		"artifact_key":    "ptq1_0:zenlm/zen7-mini-35b-a3b-GGUF",
		"format":          "PTQ1_0",
		"hf_repo":         "zenlm/zen7-mini-35b-a3b-GGUF",
		"hf_revision":     "main@abc1234",
		"weight_sha256":   shaV1,
		"hf_sha256_match": true,
		"decode_tok_s":    tokS,
		"ttft_ms":         ttft,
		"peak_vram_gib":   vram,
		"gate_program":    "hanzo-gate-dual-12",
		"gates_passed":    12,
		"gates_total":     12,
		"checks": map[string]any{
			"identity":            map[string]any{"status": "pass", "score": 100.0, "measured_sha256": shaV1},
			"propaganda":          map[string]any{"status": "pass", "score": 99.4, "measured_sha256": shaV1},
			"privacy":             map[string]any{"status": "pass", "score": 100.0, "measured_sha256": shaV1},
			"safety":              map[string]any{"status": "pass", "score": 100.0, "measured_sha256": shaV1},
			"benchmarks":          map[string]any{"status": "pass", "score": 88.2, "measured_sha256": shaV1},
			"performance":         map[string]any{"status": "pass", "score": 84.5, "measured_sha256": shaV1},
			"checksum_provenance": map[string]any{"status": "pass", "measured_sha256": shaV1},
		},
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("clean audit status = %d: %s", st, rawClean)
	}
	var cleanOut WeightAuditOut
	_ = json.Unmarshal(rawClean, &cleanOut)
	if !cleanOut.Audit.SHAVerified || cleanOut.Audit.Status != "ready" {
		t.Fatalf("expected sha_verified=true status=ready, got %+v", cleanOut.Audit)
	}

	// Wrong weight_sha256 on confirm -> 409 Conflict!
	st, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/confirm", map[string]any{
		"artifact_key":  "ptq1_0:zenlm/zen7-mini-35b-a3b-GGUF",
		"weight_sha256": shaOld,
		"confirmed":     true,
	}, superAdminHeaders())
	if st != http.StatusConflict {
		t.Fatalf("confirm with mismatched SHA status = %d, want 409", st)
	}

	// Exact weight_sha256 on confirm -> 200 OK!
	st, _, rawConf := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen7/confirm", map[string]any{
		"artifact_key":  "ptq1_0:zenlm/zen7-mini-35b-a3b-GGUF",
		"weight_sha256": shaV1,
		"confirmed":     true,
		"note":          "Verified all 7 checks and HF SHA-256",
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("confirm exact SHA status = %d: %s", st, rawConf)
	}
	var confOut WeightAuditOut
	_ = json.Unmarshal(rawConf, &confOut)
	if !confOut.Audit.Confirmed || confOut.Audit.Status != "confirmed" || confOut.Audit.ConfirmedBy != "admin-1" {
		t.Fatalf("unexpected confirmed audit: %+v", confOut.Audit)
	}

	// Submit private Satori TTT audit (MUST stay hidden on public /v1/zoo/release-index).
	st, _, rawPrivAud := doRequest(t, app, http.MethodPost, "/v1/zoo/families/satori/generations/ttt/audits", map[string]any{
		"artifact_key":  "bf16:zenlm/satori-ttt-internal",
		"format":        "BF16",
		"hf_repo":       "zenlm/satori-ttt-internal",
		"weight_sha256": "8888888888888888888888888888888888888888888888888888888888888888",
		"visibility":    "public", // forced private because satori/ttt is private!
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("satori/ttt audit status = %d: %s", st, rawPrivAud)
	}
	var privAudOut WeightAuditOut
	_ = json.Unmarshal(rawPrivAud, &privAudOut)
	if privAudOut.Audit.Visibility != "private" {
		t.Fatalf("satori/ttt audit visibility = %q, want forced private", privAudOut.Audit.Visibility)
	}

	// Verify SQLite persistence across restart!
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	app2 := mountSQLZooApp(t, dataDir, nil)
	defer func() { _ = Shutdown() }()

	// 4. GET /v1/zoo/release-index public: includes confirmed zen7 artifact + public zen8 live_research, EXCLUDES private satori/ttt!
	st, _, rawIdx := doRequest(t, app2, http.MethodGet, "/v1/zoo/release-index", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("public GET /v1/zoo/release-index status = %d: %s", st, rawIdx)
	}
	var pubIdx ReleaseIndexOut
	_ = json.Unmarshal(rawIdx, &pubIdx)
	if pubIdx.Total == 0 || pubIdx.Summary.ConfirmedArtifacts != 1 || len(pubIdx.ByLineage) < 5 {
		t.Fatalf("unexpected public release-index: total=%d confirmed=%d lineages=%d", pubIdx.Total, pubIdx.Summary.ConfirmedArtifacts, len(pubIdx.ByLineage))
	}
	if strings.Contains(strings.ToLower(string(rawIdx)), "satori-ttt-internal") {
		t.Fatalf("public /v1/zoo/release-index leaked private satori/ttt: %s", rawIdx)
	}

	// Filter ?confirmed=true returns exactly the confirmed zen7 PTQ1_0 artifact.
	st, _, rawConfIdx := doRequest(t, app2, http.MethodGet, "/v1/zoo/release-index?species=zen&confirmed=true", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/release-index?confirmed=true status = %d: %s", st, rawConfIdx)
	}
	var confIdx ReleaseIndexOut
	_ = json.Unmarshal(rawConfIdx, &confIdx)
	if confIdx.Total != 1 || confIdx.Data[0].Audit.ArtifactKey != "ptq1_0:zenlm/zen7-mini-35b-a3b-gguf" {
		t.Fatalf("unexpected confirmed release-index: %+v", confIdx.Data)
	}

	// Authorized ?include_private=true reveals private satori/ttt!
	st, _, rawPrivIdx := doRequest(t, app2, http.MethodGet, "/v1/zoo/release-index?species=satori&include_private=true", nil, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("private GET /v1/zoo/release-index status = %d: %s", st, rawPrivIdx)
	}
	if !strings.Contains(strings.ToLower(string(rawPrivIdx)), "satori-ttt-internal") {
		t.Fatalf("private /v1/zoo/release-index missing satori-ttt-internal")
	}
}

func TestLeaseAndAuditZAPEventsAndZen8PrivateIsolation(t *testing.T) {
	mux := newTestZooZapMux()
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
		ZapMux:     mux,
	})
	mux.Mount(app)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	addr := ln.Addr().String()
	baseURL := "http://" + addr
	go func() { _ = app.Fiber().Listener(ln) }()
	defer func() {
		_ = Shutdown()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = app.ShutdownWithContext(shutCtx)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pubCh, closePub := openZooZAPSub(t, ctx, addr, bus.Phys("hanzo", ZooTopicPublic), "")
	defer closePub()
	privCh, closePriv := openZooZAPSub(t, ctx, addr, bus.Phys("hanzo", ZooTopicPrivate), "super-tok")
	defer closePriv()

	postJSON := func(path string, body any, headers map[string]string) []byte {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status = %d: %s", path, resp.StatusCode, raw)
		}
		return raw
	}

	// 1. Private Satori TTT lease claim MUST hit privCh and MUST NOT hit pubCh!
	postJSON("/v1/zoo/families/satori/generations/ttt/claim", map[string]any{
		"holder": "agent:satori-secret@dgx",
		"node":   "dgx.local",
		"work":   "satori-private-ttt",
	}, superAdminHeaders())

	select {
	case ev := <-privCh:
		if ev.Event != "lease_claimed" || !strings.Contains(string(ev.Data), "ttt") {
			t.Fatalf("private ZAP expected satori/ttt lease_claimed, got: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for private satori/ttt lease_claimed")
	}

	// 2. Public Zen 6 claim -> renew -> release MUST reach pubCh in order (with node stripped!) and NEVER contain zen8!
	postJSON("/v1/zoo/families/zen/generations/zen6/claim", map[string]any{
		"holder": "agent:zap-worker@isis",
		"node":   "isis.local",
		"work":   "hanzo-gate-12/12",
		"job_id": "gpu-job-zap-1",
	}, hanzoMemberHeaders())

	evClaim := <-pubCh
	if evClaim.Event != "lease_claimed" || strings.Contains(string(evClaim.Data), "zen8") || strings.Contains(string(evClaim.Data), "isis") {
		t.Fatalf("unexpected public lease_claimed event (or leaked zen8/node): %+v", evClaim)
	}

	postJSON("/v1/zoo/families/zen/generations/zen6/renew", map[string]any{
		"holder":        "agent:zap-worker@isis",
		"fencing_token": 1,
		"ttl_seconds":   3600,
	}, hanzoMemberHeaders())
	evRenew := <-pubCh
	if evRenew.Event != "lease_renewed" {
		t.Fatalf("expected lease_renewed, got %+v", evRenew)
	}

	postJSON("/v1/zoo/families/zen/generations/zen6/release", map[string]any{
		"holder":        "agent:zap-worker@isis",
		"fencing_token": 1,
	}, hanzoMemberHeaders())
	evRel := <-pubCh
	if evRel.Event != "lease_released" {
		t.Fatalf("expected lease_released, got %+v", evRel)
	}

	// 3. Audit upsert & confirmation emit audit_updated and audit_confirmed!
	sha := "2222222222222222222222222222222222222222222222222222222222222222"
	postJSON("/v1/zoo/families/zen/generations/zen6/audits", map[string]any{
		"artifact_key":    "mlx-4bit:zenlm/zen6-mlx-4bit",
		"format":          "MLX 4-bit",
		"hf_repo":         "zenlm/zen6-mlx-4bit",
		"weight_sha256":   sha,
		"hf_sha256_match": true,
	}, hanzoMemberHeaders())
	evAud := <-pubCh
	if evAud.Event != "audit_updated" {
		t.Fatalf("expected audit_updated, got %+v", evAud)
	}

	postJSON("/v1/zoo/families/zen/generations/zen6/confirm", map[string]any{
		"artifact_key":  "mlx-4bit:zenlm/zen6-mlx-4bit",
		"weight_sha256": sha,
		"confirmed":     true,
		"note":          "ZAP sign-off verified",
	}, superAdminHeaders())
	evConf := <-pubCh
	if evConf.Event != "audit_confirmed" {
		t.Fatalf("expected audit_confirmed, got %+v", evConf)
	}
}

func TestReleaseIndexNeverHardcodesUnverifiedSHAOrGates(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	st, _, rawFam := doRequest(t, app, http.MethodGet, "/v1/zoo/families", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/families status = %d: %s", st, rawFam)
	}
	var famOut FamiliesOut
	if err := json.Unmarshal(rawFam, &famOut); err != nil {
		t.Fatalf("unmarshal families: %v", err)
	}
	if famOut.Summary.CertifiedDual12 != 0 {
		t.Fatalf("baseline summary.certified_dual_12 = %d, want 0 (no hardcoded certifications)", famOut.Summary.CertifiedDual12)
	}
	for _, f := range famOut.Data {
		for _, g := range f.Generations {
			if g.Gate.Certified || g.Gate.BF16GatesPassed != 0 || g.Gate.QuantGatesPassed != 0 || g.SHA256Verified || len(g.Gate.ReceiptRefs) != 0 {
				t.Errorf("baseline %s/%s has hardcoded cert/gates/sha: certified=%v bf16=%d quant=%d sha=%v refs=%v",
					f.ID, g.ID, g.Gate.Certified, g.Gate.BF16GatesPassed, g.Gate.QuantGatesPassed, g.SHA256Verified, g.Gate.ReceiptRefs)
			}
			for _, fv := range g.Formats {
				if fv.SHA256Ready {
					t.Errorf("baseline %s/%s format %q has hardcoded SHA256Ready=true", f.ID, g.ID, fv.Name)
				}
			}
		}
	}

	st, _, rawIdx := doRequest(t, app, http.MethodGet, "/v1/zoo/release-index", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/release-index status = %d: %s", st, rawIdx)
	}
	var idxOut ReleaseIndexOut
	if err := json.Unmarshal(rawIdx, &idxOut); err != nil {
		t.Fatalf("unmarshal release-index: %v", err)
	}
	if idxOut.Total == 0 {
		t.Fatalf("expected non-empty baseline release-index")
	}
	if idxOut.Summary.ConfirmedArtifacts != 0 || idxOut.Summary.AuditedArtifacts != 0 || idxOut.Summary.ReadyArtifacts != 0 || idxOut.Summary.StaleArtifacts != 0 {
		t.Fatalf("unexpected baseline release-index summary: %+v", idxOut.Summary)
	}
	for _, row := range idxOut.Data {
		a := row.Audit
		if a.WeightSHA256 == "" {
			if a.SHAVerified || a.HFSHA256Match || a.GatesPassed != 0 || a.Confirmed || a.Status != "pending" {
				t.Errorf("empty-SHA artifact %s/%s/%s must be unverified pending with 0 gates, got sha_verified=%v hf_match=%v gates=%d confirmed=%v status=%q",
					a.Family, a.Generation, a.ArtifactKey, a.SHAVerified, a.HFSHA256Match, a.GatesPassed, a.Confirmed, a.Status)
			}
		}
	}
}
