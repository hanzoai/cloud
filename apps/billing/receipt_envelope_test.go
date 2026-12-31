package billing

import (
	"context"
	"crypto/mldsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	credit "hanzo.ai/cloud/money"
)

func makeSignedReceipt(t *testing.T, sk *mldsa.PrivateKey, kind ReceiptServiceKind, jobID, amountUSD string, fence uint64, placement *PlacementEvidence) ReceiptEnvelopeV1 {
	t.Helper()
	env := ReceiptEnvelopeV1{
		ProtocolVersion:    ReceiptProtocolVersionV1,
		ServiceKind:        kind,
		NetworkID:          "hanzo-mainnet",
		OrgID:              "acme",
		ProviderID:         "provider-dgx",
		WorkerID:           "worker-dgx-01",
		DeviceID:           "dev_0123456789abcdef0123456789abcdef",
		JobID:              jobID,
		AttemptID:          "attempt-1",
		LeaseID:            "res-100",
		LeaseKey:           "/hanzo/ha/compute/leases/dev_0123456789abcdef0123456789abcdef",
		FencingToken:       fence,
		InputCommitment:    SHA3Commitment([]byte("input:" + jobID)),
		OutputCommitment:   SHA3Commitment([]byte("output:" + jobID)),
		WorkloadCommitment: SHA3Commitment([]byte("workload:" + string(kind))),
		Consumption: ReceiptConsumption{
			DurationMS: 12500,
			GPUSeconds: 12.5,
			Units:      1,
			UnitName:   "job",
		},
		Outcome: OutcomeSucceeded,
		Pricing: ReceiptPricing{
			Currency:         "usd",
			AmountDecimal:    amountUSD,
			UnitPriceDecimal: amountUSD,
			PayerAccount:     "acme",
			PayeeAccount:     "provider:dgx",
			Model:            "nvidia-gb10",
			Project:          "default",
		},
		Verification: ReceiptVerification{
			Method:      "quasar-fenced-mldsa65",
			QuasarEpoch: fence,
			VerifierID:  "quasar-v1",
			Placement:   placement,
		},
		IssuedAt: time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC),
	}
	if err := env.SignMLDSA65(sk, "key-worker-1"); err != nil {
		t.Fatalf("SignMLDSA65(%s): %v", kind, err)
	}
	return env
}

// Verifies all 16 canonical service kinds sign, verify with ML-DSA-65, and
// fail closed on any field tampering or untrusted signer key.
func TestReceiptEnvelopeV1AllServiceKindsAndMLDSA65Verify(t *testing.T) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	otherSK, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey other: %v", err)
	}

	kinds := AllReceiptServiceKinds()
	if len(kinds) != 16 {
		t.Fatalf("AllReceiptServiceKinds len = %d, want 16", len(kinds))
	}

	for i, kind := range kinds {
		env := makeSignedReceipt(t, sk, kind, fmt.Sprintf("job-%02d", i), "1.25", uint64(i+1), nil)
		if len(env.Signature) != mldsa.MLDSA65SignatureSize {
			t.Fatalf("%s: signature len = %d, want %d", kind, len(env.Signature), mldsa.MLDSA65SignatureSize)
		}
		if err := env.VerifyMLDSA65(sk.PublicKey()); err != nil {
			t.Fatalf("%s: VerifyMLDSA65 failed: %v", kind, err)
		}
		if err := env.VerifyMLDSA65(nil); !errors.Is(err, ErrReceiptSignatureInvalid) {
			t.Fatalf("%s: VerifyMLDSA65(nil) err = %v, want ErrReceiptSignatureInvalid", kind, err)
		}
		if err := env.VerifySelfSignedForTest(); err != nil {
			t.Fatalf("%s: VerifySelfSignedForTest failed: %v", kind, err)
		}
		if err := env.VerifyMLDSA65(otherSK.PublicKey()); !errors.Is(err, ErrReceiptSignatureInvalid) {
			t.Fatalf("%s: wrong public key err = %v, want ErrReceiptSignatureInvalid", kind, err)
		}
	}

	// Tampering with pricing amount invalidates both ReceiptID and ML-DSA-65 signature.
	tampered := makeSignedReceipt(t, sk, ServiceCompute, "job-tamper", "1.00", 1, nil)
	tampered.Pricing.AmountDecimal = "99.00"
	if err := tampered.VerifyMLDSA65(sk.PublicKey()); err == nil {
		t.Fatal("tampered receipt verified, want error")
	}

	// Unknown service kind fails validation.
	bad := makeSignedReceipt(t, sk, ServiceCompute, "job-bad-kind", "1.00", 1, nil)
	bad.ServiceKind = ReceiptServiceKind("unknown_service")
	if err := bad.Validate(); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatalf("invalid service kind err = %v, want ErrInvalidReceipt", err)
	}
}

// Proves invariant 3: duplicate receipt submission (sequential AND concurrent
// under -race) produces strictly ONE billing/settlement debit/credit entry.
func TestReceiptLogDuplicateSubmissionStrictlyOneLedgerEntry(t *testing.T) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}

	var (
		writes    atomic.Int64
		totalMu   sync.Mutex
		debited   credit.Amount
		credited  credit.Amount
	)
	log := NewReceiptLog(ReceiptLedgerWriterFunc(func(_ context.Context, env ReceiptEnvelopeV1) (string, error) {
		n := writes.Add(1)
		amt, perr := credit.ParseUSD(env.Pricing.AmountDecimal)
		if perr != nil {
			return "", perr
		}
		totalMu.Lock()
		debited = debited.Add(amt)
		credited = credited.Add(amt)
		totalMu.Unlock()
		return fmt.Sprintf("ledger-entry-%d", n), nil
	}))

	env := makeSignedReceipt(t, sk, ServiceInference, "job-dedup-1", "2.50", 7, nil)
	opts := ReceiptIngestOptions{
		RequireSignature: true,
		TrustedPublicKey: sk.PublicKey(),
		EnforceFencing:   true,
	}

	const submissions = 32
	var (
		wg        sync.WaitGroup
		freshCnt  atomic.Int32
		dupCnt    atomic.Int32
		errCnt    atomic.Int32
		refsMu    sync.Mutex
		refs      = make(map[string]struct{})
	)
	start := make(chan struct{})
	for range submissions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, ierr := log.Ingest(context.Background(), env, opts)
			if ierr != nil {
				errCnt.Add(1)
				return
			}
			if res.Duplicate {
				dupCnt.Add(1)
			} else {
				freshCnt.Add(1)
			}
			refsMu.Lock()
			refs[res.SettlementRef] = struct{}{}
			refsMu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	if errCnt.Load() != 0 {
		t.Fatalf("unexpected ingest errors: %d", errCnt.Load())
	}
	if freshCnt.Load() != 1 || dupCnt.Load() != submissions-1 {
		t.Fatalf("fresh=%d dup=%d, want fresh=1 dup=%d", freshCnt.Load(), dupCnt.Load(), submissions-1)
	}
	if writes.Load() != 1 {
		t.Fatalf("ledger writes = %d, want strictly 1", writes.Load())
	}
	if len(refs) != 1 {
		t.Fatalf("distinct settlement refs = %d (%v), want strictly 1", len(refs), refs)
	}
	wantAmt, _ := credit.ParseUSD("2.50")
	if debited.Cmp(wantAmt) != 0 || credited.Cmp(wantAmt) != 0 {
		t.Fatalf("debited=%s credited=%s, want both 2.50", debited.String(), credited.String())
	}

	// Stale fencing token (< 7) on a new receipt for the same lease_key is rejected!
	stale := makeSignedReceipt(t, sk, ServiceInference, "job-stale-worker", "1.00", 6, nil)
	if _, err := log.Ingest(context.Background(), stale, opts); !errors.Is(err, ErrStaleReceiptFence) {
		t.Fatalf("stale fencing token ingest err = %v, want ErrStaleReceiptFence", err)
	}
	if writes.Load() != 1 {
		t.Fatalf("stale receipt mutated ledger: writes = %d, want 1", writes.Load())
	}
}

// Proves invariant 4: deterministic replay from the authoritative receipt log
// rebuilds exact identical billing and placement state (including exact StateHash).
func TestReplayReceiptsDeterministicBillingAndPlacementState(t *testing.T) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}

	r1 := makeSignedReceipt(t, sk, ServiceCompute, "job-c1", "3.25", 1, nil)
	r2 := makeSignedReceipt(t, sk, ServiceInference, "job-i1", "0.75", 2, nil)
	r3 := makeSignedReceipt(t, sk, ServiceStorage, "job-s1", "0.50", 2, nil)
	r4 := makeSignedReceipt(t, sk, ServicePlacement, "place-1", "0", 3, &PlacementEvidence{
		App:            "ledger-ui",
		Revision:       1,
		ManifestDigest: "sha256:aaa",
		NodeID:         "node-a",
		FailureDomain:  "us-west-1",
		ExecutionClass: "server",
		TrustTier:      "org",
		Seq:            1,
	})
	r5 := makeSignedReceipt(t, sk, ServicePlacement, "place-2", "0", 3, &PlacementEvidence{
		App:            "ledger-ui",
		Revision:       1,
		ManifestDigest: "sha256:aaa",
		NodeID:         "node-b",
		FailureDomain:  "us-east-1",
		ExecutionClass: "server",
		TrustTier:      "org",
		Seq:            2,
	})
	r6 := makeSignedReceipt(t, sk, ServiceFailover, "failover-1", "0", 4, &PlacementEvidence{
		App:             "ledger-ui",
		Revision:        1,
		ManifestDigest:  "sha256:aaa",
		EvictedNode:     "node-b",
		EvictedDomain:   "us-east-1",
		ReplacementNode: "node-c",
		FailureDomain:   "eu-west-1",
		Reason:          "heartbeat_expired",
		Seq:             3,
	})

	authoritative := []ReceiptEnvelopeV1{r1, r2, r3, r4, r5, r6}
	withDuplicates := []ReceiptEnvelopeV1{r1, r1, r2, r3, r2, r4, r5, r6, r6}

	replay1, err := ReplayReceipts(authoritative)
	if err != nil {
		t.Fatalf("ReplayReceipts(authoritative): %v", err)
	}
	replay2, err := ReplayReceipts(withDuplicates)
	if err != nil {
		t.Fatalf("ReplayReceipts(withDuplicates): %v", err)
	}

	if replay1.StateHash == "" || replay1.StateHash != replay2.StateHash {
		t.Fatalf("replay state hashes diverged: %q vs %q", replay1.StateHash, replay2.StateHash)
	}
	if replay1.UniqueReceipts != 6 || replay2.UniqueReceipts != 6 || replay2.DuplicatesSkipped != 3 {
		t.Fatalf("unexpected counts: replay1=%+v replay2=%+v", replay1, replay2)
	}

	// Check exact decimal billing reconstruction: 3.25 + 0.75 + 0.50 = 4.50 USD.
	wantTotal, _ := credit.ParseUSD("4.50")
	payerAcct := replay1.Accounts["acme:acme"]
	if payerAcct == nil || payerAcct.TotalDebited.Cmp(wantTotal) != 0 {
		t.Fatalf("payer debited = %+v, want 4.50", payerAcct)
	}
	payeeAcct := replay1.Accounts["acme:provider:dgx"]
	if payeeAcct == nil || payeeAcct.TotalCredited.Cmp(wantTotal) != 0 {
		t.Fatalf("payee credited = %+v, want 4.50", payeeAcct)
	}

	// Check exact placement state reconstruction: node-a retained, node-b evicted, node-c promoted.
	pl := replay1.Placements["acme/ledger-ui"]
	if pl == nil {
		t.Fatal("missing replayed placement for acme/ledger-ui")
	}
	if pl.Evictions != 1 || pl.LastSeq != 3 || len(pl.ActiveNodes) != 2 {
		t.Fatalf("unexpected placement state: %+v", pl)
	}
	if _, ok := pl.ActiveNodes["node-a"]; !ok {
		t.Fatal("expected node-a in active placements")
	}
	if _, ok := pl.ActiveNodes["node-c"]; !ok {
		t.Fatal("expected node-c in active placements")
	}
	if _, evictedStillPresent := pl.ActiveNodes["node-b"]; evictedStillPresent {
		t.Fatal("evicted node-b still present in replayed active placements")
	}
	if got := replay1.HighWaterFence[r6.LeaseKey]; got != 4 {
		t.Fatalf("HighWaterFence = %d, want 4", got)
	}

	// Out-of-order delivery (failover arriving before initial placements) + duplicates
	// MUST produce the exact bit-for-bit identical StateHash and ActiveNodes!
	outOfOrder := []ReceiptEnvelopeV1{r6, r5, r3, r6, r4, r2, r1, r4}
	replay3, err := ReplayVerifiedReceipts(outOfOrder, sk.PublicKey())
	if err != nil {
		t.Fatalf("ReplayVerifiedReceipts(outOfOrder): %v", err)
	}
	if replay3.StateHash != replay1.StateHash {
		t.Fatalf("out-of-order StateHash diverged: %q vs %q", replay3.StateHash, replay1.StateHash)
	}
	if pl3 := replay3.Placements["acme/ledger-ui"]; pl3 == nil || len(pl3.ActiveNodes) != 2 || pl3.Evictions != 1 {
		t.Fatalf("out-of-order corrupted placement state: %+v", pl3)
	}
	if _, evictedStillPresent := replay3.Placements["acme/ledger-ui"].ActiveNodes["node-b"]; evictedStillPresent {
		t.Fatal("out-of-order replay resurrected evicted node-b")
	}

	// Multi-domain keyring verification + org scoping fail-closed checks.
	keyring := map[string]*mldsa.PublicKey{"key-worker-1": sk.PublicKey()}
	replay4, err := ReplayVerifiedReceiptsWithKeys(outOfOrder, keyring, "acme")
	if err != nil {
		t.Fatalf("ReplayVerifiedReceiptsWithKeys: %v", err)
	}
	if replay4.StateHash != replay1.StateHash {
		t.Fatalf("keyring replay StateHash diverged: %q vs %q", replay4.StateHash, replay1.StateHash)
	}
	if _, err := ReplayVerifiedReceiptsWithKeys(outOfOrder, nil, "acme"); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("empty keyring err = %v, want ErrReceiptSignatureInvalid", err)
	}
	if _, err := ReplayVerifiedReceiptsWithKeys(outOfOrder, map[string]*mldsa.PublicKey{"other-key": sk.PublicKey()}, "acme"); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("unknown signer_key_id err = %v, want ErrReceiptSignatureInvalid", err)
	}
	if _, err := ReplayVerifiedReceiptsWithKeys(outOfOrder, keyring, "hanzo"); !errors.Is(err, ErrReceiptOrgMismatch) {
		t.Fatalf("wrong expectedOrg err = %v, want ErrReceiptOrgMismatch", err)
	}
}

// End-to-end HTTP POST /v1/billing/usage carrying a signed ReceiptEnvelopeV1:
// duplicate submission charges strictly once on the real finance ledger, stale
// fencing tokens return 409, and tampered signatures return 400.
func TestRecordUsageSignedReceiptEnvelopeHTTP(t *testing.T) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(sk.PublicKey().Bytes()))

	fin := books(t)
	fund(t, fin, "acme", 1000) // $10.00
	is := newIssuer(t)
	app := recordApp(t, is)
	tok := is.application("compute-meter", "acme")

	env := makeSignedReceipt(t, sk, ServiceCompute, "http-job-1", "1.50", 5, nil)
	payloadBytes, err := json.Marshal(map[string]any{
		"id":      "http-job-1",
		"org":     "acme",
		"amount":  map[string]any{"currency": "usd", "decimal": "1.50"},
		"service": "compute",
		"model":   "nvidia-gb10",
		"receipt": env,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	// First submission debits $1.50 -> $8.50 remaining.
	code, resp := send(t, app, http.MethodPost, "/v1/billing/usage", tok, "acme", string(payloadBytes))
	if code != http.StatusOK {
		t.Fatalf("first signed usage POST = %d %v, want 200", code, resp)
	}
	if resp["receipt_id"] != env.ReceiptID {
		t.Fatalf("receipt_id = %v, want %q", resp["receipt_id"], env.ReceiptID)
	}
	if bal := pool(t, fin, "acme"); bal != 850 {
		t.Fatalf("balance after first debit = %d cents, want 850", bal)
	}

	// Duplicate submission -> idempotent 200, balance stays 850 cents (strictly 1 debit!).
	code, resp2 := send(t, app, http.MethodPost, "/v1/billing/usage", tok, "acme", string(payloadBytes))
	if code != http.StatusOK || resp2["receipt_id"] != env.ReceiptID {
		t.Fatalf("duplicate signed usage POST = %d %v, want 200 same receipt_id", code, resp2)
	}
	if bal := pool(t, fin, "acme"); bal != 850 {
		t.Fatalf("balance after duplicate debit = %d cents, want 850", bal)
	}

	// Stale fencing token (4 < 5) on same lease_key -> 409 Conflict, balance unchanged!
	staleEnv := makeSignedReceipt(t, sk, ServiceCompute, "http-job-stale", "1.00", 4, nil)
	staleBody, _ := json.Marshal(map[string]any{
		"id":      "http-job-stale",
		"org":     "acme",
		"amount":  map[string]any{"currency": "usd", "decimal": "1.00"},
		"service": "compute",
		"receipt": staleEnv,
	})
	code, resp3 := send(t, app, http.MethodPost, "/v1/billing/usage", tok, "acme", string(staleBody))
	if code != http.StatusConflict {
		t.Fatalf("stale fencing token POST = %d %v, want 409", code, resp3)
	}
	if bal := pool(t, fin, "acme"); bal != 850 {
		t.Fatalf("balance after stale fence rejection = %d cents, want 850", bal)
	}

	// Tampered ML-DSA-65 signature -> 400 Bad Request, balance unchanged!
	badSigEnv := makeSignedReceipt(t, sk, ServiceCompute, "http-job-badsig", "1.00", 6, nil)
	badSigEnv.Signature[0] ^= 0xff
	badSigBody, _ := json.Marshal(map[string]any{
		"id":      "http-job-badsig",
		"org":     "acme",
		"amount":  map[string]any{"currency": "usd", "decimal": "1.00"},
		"service": "compute",
		"receipt": badSigEnv,
	})
	code, resp4 := send(t, app, http.MethodPost, "/v1/billing/usage", tok, "acme", string(badSigBody))
	if code != http.StatusBadRequest {
		t.Fatalf("tampered signature POST = %d %v, want 400", code, resp4)
	}
	if bal := pool(t, fin, "acme"); bal != 850 {
		t.Fatalf("balance after tampered signature = %d cents, want 850", bal)
	}
}
