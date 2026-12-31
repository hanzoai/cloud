package billing

import (
	"context"
	"crypto/mldsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	credit "hanzo.ai/cloud/money"
)

func makeOrgSignedReceipt(
	t *testing.T,
	sk *mldsa.PrivateKey,
	org string,
	kind ReceiptServiceKind,
	jobID string,
	amountUSD string,
	leaseKey string,
	fence uint64,
	finality ReceiptFinality,
) ReceiptEnvelopeV1 {
	t.Helper()
	env := ReceiptEnvelopeV1{
		ProtocolVersion:    ReceiptProtocolVersionV1,
		ServiceKind:        kind,
		NetworkID:          "hanzo-compute",
		OrgID:              org,
		ProviderID:         "hanzo-cloud-compute",
		WorkerID:           "worker-dgx-01",
		DeviceID:           "dev_0123456789abcdef0123456789abcdef",
		JobID:              jobID,
		AttemptID:          "attempt-1",
		LeaseID:            "lease-" + jobID,
		LeaseKey:           leaseKey,
		FencingToken:       fence,
		InputCommitment:    SHA3Commitment([]byte("input:" + org + ":" + jobID)),
		OutputCommitment:   SHA3Commitment([]byte("output:" + org + ":" + jobID)),
		WorkloadCommitment: SHA3Commitment([]byte("workload:" + org + ":" + jobID)),
		Consumption: ReceiptConsumption{
			DurationMS: 8400,
			GPUSeconds: 8.4,
			Units:      1,
			UnitName:   "job_attempt",
		},
		Outcome: OutcomeSucceeded,
		Pricing: ReceiptPricing{
			Currency:         "usd",
			AmountDecimal:    amountUSD,
			UnitPriceDecimal: amountUSD,
			PayerAccount:     org,
			PayeeAccount:     "provider:dgx",
			Model:            "nvidia-gb10",
			Project:          "default",
		},
		Verification: ReceiptVerification{
			Method:      "quasar-fenced-mldsa65",
			QuasarEpoch: fence,
			VerifierID:  "compute-authority-1",
		},
		Finality: finality,
		IssuedAt: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
	}
	if err := env.SignMLDSA65(sk, "compute-key-1"); err != nil {
		t.Fatalf("SignMLDSA65(%s/%s): %v", org, jobID, err)
	}
	return env
}

// TestReceiptSettlementExactOnceDeduplication proves that submitting the exact
// same ML-DSA-65 verified ReceiptID sequentially AND concurrently across N=16
// goroutines under -race settles STRICTLY ONCE at both the ReceiptLog layer
// and the persistent SQLite finance ledger (including across a cold restart and
// across multiple reporting applications).
func TestReceiptSettlementExactOnceDeduplication(t *testing.T) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	pub := sk.PublicKey()

	// 1. ReceiptLog.SettleVerifiedReceipt: sequential + concurrent (N=16) under -race.
	var (
		writes  atomic.Int64
		totalMu sync.Mutex
		debited credit.Amount
	)
	log := NewReceiptLog(nil)
	writer := ReceiptLedgerWriterFunc(func(_ context.Context, env ReceiptEnvelopeV1) (string, error) {
		n := writes.Add(1)
		amt, perr := credit.ParseUSD(env.Pricing.AmountDecimal)
		if perr != nil {
			return "", perr
		}
		totalMu.Lock()
		debited = debited.Add(amt)
		totalMu.Unlock()
		return fmt.Sprintf("settlement-ref-%d", n), nil
	})

	env := makeOrgSignedReceipt(
		t, sk, "acme", ServiceCompute, "job-once-1", "2.75",
		"/hanzo/ha/compute/orgs/acme/jobs/job-once-1", 11, FinalityRecorded,
	)

	const goroutines = 16
	var (
		wg       sync.WaitGroup
		freshCnt atomic.Int32
		dupCnt   atomic.Int32
		errCnt   atomic.Int32
		refsMu   sync.Mutex
		refs     = make(map[string]struct{})
	)
	start := make(chan struct{})
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, serr := log.SettleVerifiedReceipt(context.Background(), "acme", env, pub, writer)
			if serr != nil {
				errCnt.Add(1)
				return
			}
			if res.ReceiptID != env.ReceiptID {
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
		t.Fatalf("unexpected concurrent settle errors: %d", errCnt.Load())
	}
	if freshCnt.Load() != 1 || dupCnt.Load() != goroutines-1 {
		t.Fatalf("fresh=%d dup=%d, want fresh=1 dup=%d", freshCnt.Load(), dupCnt.Load(), goroutines-1)
	}
	if writes.Load() != 1 {
		t.Fatalf("ledger writes = %d, want strictly 1", writes.Load())
	}
	if len(refs) != 1 {
		t.Fatalf("distinct settlement refs = %d (%v), want strictly 1", len(refs), refs)
	}

	// Sequential duplicate retry also returns Duplicate=true with zero extra writes.
	seqRes, err := log.SettleVerifiedReceipt(context.Background(), "acme", env, pub, writer)
	if err != nil {
		t.Fatalf("sequential duplicate settle err = %v, want nil", err)
	}
	if !seqRes.Duplicate || seqRes.SettlementRef != "settlement-ref-1" {
		t.Fatalf("sequential duplicate result = %+v, want Duplicate=true ref=settlement-ref-1", seqRes)
	}
	if writes.Load() != 1 {
		t.Fatalf("ledger writes after sequential duplicate = %d, want strictly 1", writes.Load())
	}
	wantAmt, _ := credit.ParseUSD("2.75")
	if debited.Cmp(wantAmt) != 0 {
		t.Fatalf("total debited = %s, want 2.75", debited.String())
	}

	// Stored receipts preserve original signed Finality and pass offline ML-DSA-65 replay.
	stored := log.Receipts()
	if len(stored) != 1 {
		t.Fatalf("stored receipts = %d, want 1", len(stored))
	}
	if err := stored[0].VerifyMLDSA65(pub); err != nil {
		t.Fatalf("stored receipt failed offline VerifyMLDSA65: %v", err)
	}
	replayed, err := ReplayVerifiedReceipts(stored, pub)
	if err != nil {
		t.Fatalf("ReplayVerifiedReceipts(stored): %v", err)
	}
	if replayed.UniqueReceipts != 1 || replayed.Accounts["acme:acme"].TotalDebited.Cmp(wantAmt) != 0 {
		t.Fatalf("unexpected replayed state: %+v", replayed)
	}

	// 2. End-to-end HTTP POST /v1/billing/usage: concurrent N=16 under -race +
	//    cold-restart replay + second reporting app replay -> strictly ONE debit!
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(pub.Bytes()))
	fin := books(t)
	fund(t, fin, "acme", 1000) // $10.00
	is := newIssuer(t)
	app1 := recordApp(t, is)
	tok1 := is.application("compute-scheduler-1", "acme")
	tok2 := is.application("compute-scheduler-2", "acme")

	httpEnv := makeOrgSignedReceipt(
		t, sk, "acme", ServiceCompute, "http-once-16", "1.75",
		"/hanzo/ha/compute/orgs/acme/jobs/http-once-16", 20, FinalityRecorded,
	)
	rawBody, err := json.Marshal(map[string]any{
		"id":      "http-once-16",
		"org":     "acme",
		"amount":  map[string]any{"currency": "usd", "decimal": "1.75"},
		"service": "compute",
		"model":   "nvidia-gb10",
		"receipt": httpEnv,
	})
	if err != nil {
		t.Fatalf("marshal http body: %v", err)
	}

	var (
		httpWG   sync.WaitGroup
		httpFail atomic.Int32
	)
	httpStart := make(chan struct{})
	for range goroutines {
		httpWG.Add(1)
		go func() {
			defer httpWG.Done()
			<-httpStart
			code, resp := send(t, app1, http.MethodPost, "/v1/billing/usage", tok1, "acme", string(rawBody))
			if code != http.StatusOK || resp["receipt_id"] != httpEnv.ReceiptID {
				httpFail.Add(1)
			}
		}()
	}
	close(httpStart)
	httpWG.Wait()

	if httpFail.Load() != 0 {
		t.Fatalf("concurrent HTTP settlement failures: %d", httpFail.Load())
	}
	if bal := pool(t, fin, "acme"); bal != 825 {
		t.Fatalf("balance after 16 concurrent HTTP submissions = %d cents, want 825", bal)
	}

	// Simulate billing process restart (fresh cold ReceiptLog) AND a second reporting
	// app submitting the SAME signed receipt with a different local `id` field:
	// persistent SQLite ledger keyed on "receipt:<ReceiptID>" settles ZERO extra cents!
	app2 := recordApp(t, is)
	otherIDBody, _ := json.Marshal(map[string]any{
		"id":      "scheduler-2-retry-attempt",
		"org":     "acme",
		"amount":  map[string]any{"currency": "usd", "decimal": "1.75"},
		"service": "compute",
		"receipt": httpEnv,
	})
	code, resp2 := send(t, app2, http.MethodPost, "/v1/billing/usage", tok2, "acme", string(otherIDBody))
	if code != http.StatusOK || resp2["receipt_id"] != httpEnv.ReceiptID {
		t.Fatalf("post-restart duplicate HTTP settlement = %d %v, want 200 same receipt_id", code, resp2)
	}
	if bal := pool(t, fin, "acme"); bal != 825 {
		t.Fatalf("balance after cold-restart + second-app duplicate = %d cents, want 825 (double-billed!)", bal)
	}
}

// TestReceiptSettlementFailClosedTamperingAndMissingKey proves that tampered
// signatures, tampered Finality (with or without recomputed ReceiptID), missing
// expectedPub (nil), wrong expectedPub, empty/forged ReceiptID, and unsigned
// receipts are all rejected fail-closed with ZERO ledger mutation.
func TestReceiptSettlementFailClosedTamperingAndMissingKey(t *testing.T) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	otherSK, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey other: %v", err)
	}
	pub := sk.PublicKey()

	base := makeOrgSignedReceipt(
		t, sk, "acme", ServiceCompute, "job-security-1", "3.00",
		"/hanzo/ha/compute/orgs/acme/jobs/job-security-1", 5, FinalityRecorded,
	)

	var writes atomic.Int64
	writer := ReceiptLedgerWriterFunc(func(_ context.Context, _ ReceiptEnvelopeV1) (string, error) {
		writes.Add(1)
		return "should-never-happen", nil
	})
	log := NewReceiptLog(writer)

	// 1. Missing expectedPub (nil) MUST fail closed!
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", base, nil, writer); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("nil expectedPub err = %v, want ErrReceiptSignatureInvalid", err)
	}
	if _, err := ReplayVerifiedReceipts([]ReceiptEnvelopeV1{base}, nil); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("ReplayVerifiedReceipts(nil) err = %v, want ErrReceiptSignatureInvalid", err)
	}

	// 2. Wrong expectedPub MUST fail closed!
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", base, otherSK.PublicKey(), writer); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("wrong expectedPub err = %v, want ErrReceiptSignatureInvalid", err)
	}

	// 3. Tampered signature byte MUST fail closed!
	badSig := cloneReceipt(base)
	badSig.Signature[0] ^= 0xff
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", badSig, pub, writer); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("tampered signature err = %v, want ErrReceiptSignatureInvalid", err)
	}

	// 4a. Tampered Finality (keeping original ReceiptID) MUST fail closed!
	badFinality := cloneReceipt(base)
	badFinality.Finality = FinalitySettled
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", badFinality, pub, writer); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatalf("tampered Finality (orig ID) err = %v, want ErrInvalidReceipt", err)
	}

	// 4b. Tampered Finality EVEN WITH attacker-recomputed ReceiptID MUST fail ML-DSA-65 verification!
	recomputedID, err := badFinality.ComputeReceiptID()
	if err != nil {
		t.Fatalf("ComputeReceiptID(tampered finality): %v", err)
	}
	badFinality.ReceiptID = recomputedID
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", badFinality, pub, writer); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("tampered Finality (recomputed ID) err = %v, want ErrReceiptSignatureInvalid", err)
	}
	if _, err := ReplayVerifiedReceipts([]ReceiptEnvelopeV1{badFinality}, pub); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("ReplayVerifiedReceipts(tampered Finality) err = %v, want ErrReceiptSignatureInvalid", err)
	}

	// 5. Empty ReceiptID MUST fail closed!
	emptyID := cloneReceipt(base)
	emptyID.ReceiptID = ""
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", emptyID, pub, writer); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatalf("empty ReceiptID err = %v, want ErrInvalidReceipt", err)
	}
	if err := emptyID.Validate(); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatalf("empty ReceiptID Validate() = %v, want ErrInvalidReceipt", err)
	}

	// 6. Forged/mismatched ReceiptID MUST fail closed!
	forgedID := cloneReceipt(base)
	forgedID.ReceiptID = "rcpt-00000000000000000000000000000000"
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", forgedID, pub, writer); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatalf("forged ReceiptID err = %v, want ErrInvalidReceipt", err)
	}

	// 7. Unsigned receipt (empty Signature) MUST fail closed!
	unsigned := cloneReceipt(base)
	unsigned.Signature = nil
	if _, err := log.SettleVerifiedReceipt(context.Background(), "acme", unsigned, pub, writer); !errors.Is(err, ErrReceiptSignatureInvalid) {
		t.Fatalf("unsigned receipt err = %v, want ErrReceiptSignatureInvalid", err)
	}

	if writes.Load() != 0 {
		t.Fatalf("rejected receipts mutated ledger: writes = %d, want 0", writes.Load())
	}
	if len(log.Receipts()) != 0 {
		t.Fatalf("rejected receipts stored in log: len = %d, want 0", len(log.Receipts()))
	}

	// 8. HTTP POST /v1/billing/usage with NO trusted key configured MUST fail closed on signed receipt!
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", "")
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_SEED", "")
	fin := books(t)
	fund(t, fin, "acme", 1000)
	is := newIssuer(t)
	unconfiguredApp := recordApp(t, is)
	tok := is.application("compute-meter", "acme")

	bodyNoKey, _ := json.Marshal(map[string]any{
		"id":      "job-security-1",
		"org":     "acme",
		"amount":  map[string]any{"currency": "usd", "decimal": "3.00"},
		"service": "compute",
		"receipt": base,
	})
	code, resp := send(t, unconfiguredApp, http.MethodPost, "/v1/billing/usage", tok, "acme", string(bodyNoKey))
	if code != http.StatusBadRequest {
		t.Fatalf("POST signed receipt without trusted key = %d %v, want 400", code, resp)
	}
	if bal := pool(t, fin, "acme"); bal != 1000 {
		t.Fatalf("balance mutated without trusted key: %d, want 1000", bal)
	}

	// 9. HTTP POST /v1/billing/usage WITH trusted key rejects unsigned receipt,
	//    empty ReceiptID, and tampered Finality with ZERO ledger mutation!
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(pub.Bytes()))
	configuredApp := recordApp(t, is)
	for _, tc := range []struct {
		name string
		env  ReceiptEnvelopeV1
	}{
		{"unsigned receipt", unsigned},
		{"empty ReceiptID", emptyID},
		{"tampered Finality with recomputed ID", badFinality},
		{"tampered signature", badSig},
	} {
		t.Run("http_"+tc.name, func(t *testing.T) {
			b, _ := json.Marshal(map[string]any{
				"id":      "job-security-1",
				"org":     "acme",
				"amount":  map[string]any{"currency": "usd", "decimal": "3.00"},
				"service": "compute",
				"receipt": tc.env,
			})
			c, r := send(t, configuredApp, http.MethodPost, "/v1/billing/usage", tok, "acme", string(b))
			if c != http.StatusBadRequest {
				t.Fatalf("%s: status = %d %v, want 400", tc.name, c, r)
			}
		})
	}
	if bal := pool(t, fin, "acme"); bal != 1000 {
		t.Fatalf("balance after all rejected HTTP receipts = %d, want 1000", bal)
	}
}

// TestReceiptSettlementCrossTenantOrgIsolation proves that org A cannot inject
// or settle a receipt into org B's ledger — neither directly via ReceiptLog nor
// over HTTP POST /v1/billing/usage, nor by rewriting OrgID or leaving OrgID empty.
func TestReceiptSettlementCrossTenantOrgIsolation(t *testing.T) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	pub := sk.PublicKey()

	orgAReceipt := makeOrgSignedReceipt(
		t, sk, "org-a", ServiceCompute, "job-tenant-a", "4.00",
		"/hanzo/ha/compute/orgs/org-a/jobs/job-tenant-a", 10, FinalityRecorded,
	)

	// 1. ReceiptLog layer: settling org-a's valid signed receipt into org-b fails closed!
	var writes atomic.Int64
	writer := ReceiptLedgerWriterFunc(func(_ context.Context, _ ReceiptEnvelopeV1) (string, error) {
		writes.Add(1)
		return "ref", nil
	})
	log := NewReceiptLog(writer)

	if _, err := log.SettleVerifiedReceipt(context.Background(), "org-b", orgAReceipt, pub, writer); !errors.Is(err, ErrReceiptOrgMismatch) {
		t.Fatalf("cross-tenant SettleVerifiedReceipt err = %v, want ErrReceiptOrgMismatch", err)
	}
	if _, err := log.SettleVerifiedReceipt(context.Background(), "", orgAReceipt, pub, writer); !errors.Is(err, ErrReceiptOrgMismatch) {
		t.Fatalf("empty expectedOrg SettleVerifiedReceipt err = %v, want ErrReceiptOrgMismatch", err)
	}
	if writes.Load() != 0 {
		t.Fatalf("cross-tenant attempt mutated ledger: writes = %d, want 0", writes.Load())
	}

	// 2. Per-org fencing isolation: org-a at fence=10 does NOT block org-b at fence=1
	//    even if they share an identical lease_key string.
	sharedLease := "/hanzo/ha/compute/shared-lease"
	rA := makeOrgSignedReceipt(t, sk, "org-a", ServiceCompute, "job-fence-a", "1.00", sharedLease, 10, FinalityRecorded)
	rB := makeOrgSignedReceipt(t, sk, "org-b", ServiceCompute, "job-fence-b", "1.00", sharedLease, 1, FinalityRecorded)
	if _, err := log.SettleVerifiedReceipt(context.Background(), "org-a", rA, pub, writer); err != nil {
		t.Fatalf("settle org-a receipt: %v", err)
	}
	if _, err := log.SettleVerifiedReceipt(context.Background(), "org-b", rB, pub, writer); err != nil {
		t.Fatalf("settle org-b independent receipt failed: %v", err)
	}
	if writes.Load() != 2 {
		t.Fatalf("writes = %d, want 2 (1 per org)", writes.Load())
	}

	// 3. End-to-end HTTP POST /v1/billing/usage cross-tenant rejection!
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(pub.Bytes()))
	fin := books(t)
	fund(t, fin, "org-a", 1000)
	fund(t, fin, "org-b", 1000)
	is := newIssuer(t)
	app := recordApp(t, is)
	tokOrgB := is.application("compute-meter", "org-b")

	// 3a. org-b token submits org-a's valid signed receipt -> 403 Forbidden!
	crossBody, _ := json.Marshal(map[string]any{
		"id":      "job-tenant-a",
		"org":     "org-b",
		"amount":  map[string]any{"currency": "usd", "decimal": "4.00"},
		"service": "compute",
		"receipt": orgAReceipt,
	})
	code, resp := send(t, app, http.MethodPost, "/v1/billing/usage", tokOrgB, "org-b", string(crossBody))
	if code != http.StatusForbidden {
		t.Fatalf("cross-tenant HTTP receipt = %d %v, want 403", code, resp)
	}

	// 3b. org-b token submits receipt with empty OrgID -> 403 Forbidden (no silent fill-in)!
	emptyOrgEnv := cloneReceipt(orgAReceipt)
	emptyOrgEnv.OrgID = ""
	emptyOrgBody, _ := json.Marshal(map[string]any{
		"id":      "job-tenant-a",
		"org":     "org-b",
		"amount":  map[string]any{"currency": "usd", "decimal": "4.00"},
		"service": "compute",
		"receipt": emptyOrgEnv,
	})
	code, resp = send(t, app, http.MethodPost, "/v1/billing/usage", tokOrgB, "org-b", string(emptyOrgBody))
	if code != http.StatusForbidden {
		t.Fatalf("empty receipt org_id HTTP = %d %v, want 403", code, resp)
	}

	// 3c. org-b rewrites receipt.OrgID = "org-b" AND recomputes ReceiptID -> 400 (ML-DSA-65 fails)!
	rewritten := cloneReceipt(orgAReceipt)
	rewritten.OrgID = "org-b"
	rewritten.ReceiptID, _ = rewritten.ComputeReceiptID()
	rewrittenBody, _ := json.Marshal(map[string]any{
		"id":      "job-tenant-a",
		"org":     "org-b",
		"amount":  map[string]any{"currency": "usd", "decimal": "4.00"},
		"service": "compute",
		"receipt": rewritten,
	})
	code, resp = send(t, app, http.MethodPost, "/v1/billing/usage", tokOrgB, "org-b", string(rewrittenBody))
	if code != http.StatusBadRequest {
		t.Fatalf("rewritten OrgID HTTP = %d %v, want 400", code, resp)
	}

	// Neither org-a nor org-b balance moved!
	if balA := pool(t, fin, "org-a"); balA != 1000 {
		t.Fatalf("org-a balance = %d, want 1000", balA)
	}
	if balB := pool(t, fin, "org-b"); balB != 1000 {
		t.Fatalf("org-b balance = %d, want 1000", balB)
	}
}

// TestReceiptTrustedKeyEnvDerivationAndWireParity verifies deterministic key
// derivation from HANZO_COMPUTE_RECEIPT_KEY_SEED (matching apps/compute/receipts.go
// without importing apps/compute) and fail-closed startup on malformed key env vars.
func TestReceiptTrustedKeyEnvDerivationAndWireParity(t *testing.T) {
	seedHex := strings.Repeat("ab", 32) // 64 hex chars = 32 bytes
	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatalf("decode seed: %v", err)
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		t.Fatalf("NewPrivateKey: %v", err)
	}

	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", "")
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_SEED", seedHex)
	loadedPub, err := LoadTrustedReceiptPublicKeyFromEnv()
	if err != nil {
		t.Fatalf("LoadTrustedReceiptPublicKeyFromEnv(seed): %v", err)
	}
	if loadedPub == nil {
		t.Fatal("loadedPub = nil, want derived ML-DSA-65 public key")
	}

	// Round-trip via JSON (simulating cross-service wire transfer from apps/compute
	// ComputeReceiptEnvelope -> apps/billing ReceiptEnvelopeV1).
	env := makeOrgSignedReceipt(
		t, sk, "acme", ServiceCompute, "wire-parity-1", "0.50",
		"/hanzo/ha/compute/orgs/acme/jobs/wire-parity-1", 3, FinalityRecorded,
	)
	wireJSON, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal wire receipt: %v", err)
	}
	var decoded ReceiptEnvelopeV1
	if err := json.Unmarshal(wireJSON, &decoded); err != nil {
		t.Fatalf("unmarshal wire receipt: %v", err)
	}
	if err := decoded.VerifyMLDSA65(loadedPub); err != nil {
		t.Fatalf("wire-decoded receipt VerifyMLDSA65 failed: %v", err)
	}

	// Malformed env vars MUST fail closed!
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", "not-valid-hex")
	if _, err := LoadTrustedReceiptPublicKeyFromEnv(); err == nil {
		t.Fatal("malformed HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY succeeded, want error")
	}
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", "")
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_SEED", "deadbeef")
	if _, err := LoadTrustedReceiptPublicKeyFromEnv(); err == nil {
		t.Fatal("short HANZO_COMPUTE_RECEIPT_KEY_SEED succeeded, want error")
	}
}
