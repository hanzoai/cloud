// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/o11y/pkg/poaireceipt"
	"zap-proto.io/zip"
)

type memPoAISink struct {
	mu          sync.Mutex
	receipts    []poaireceipt.ComputeReceiptRow
	commitments []poaireceipt.EpochCommitmentRow
	settlements []poaireceipt.SettlementRow
	err         error
	written     chan poaireceipt.ComputeReceiptRow
	attempted   chan error
}

func (m *memPoAISink) WriteReceipt(_ context.Context, row poaireceipt.ComputeReceiptRow) error {
	m.mu.Lock()
	if m.err != nil {
		err := m.err
		att := m.attempted
		m.mu.Unlock()
		if att != nil {
			select {
			case att <- err:
			default:
			}
		}
		return err
	}
	m.receipts = append(m.receipts, row)
	ch := m.written
	att := m.attempted
	m.mu.Unlock()
	if ch != nil {
		select {
		case ch <- row:
		default:
		}
	}
	if att != nil {
		select {
		case att <- nil:
		default:
		}
	}
	return nil
}

func (m *memPoAISink) WriteCommitment(_ context.Context, row poaireceipt.EpochCommitmentRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.commitments = append(m.commitments, row)
	return nil
}

func (m *memPoAISink) WriteSettlement(_ context.Context, row poaireceipt.SettlementRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.settlements = append(m.settlements, row)
	return nil
}

func (m *memPoAISink) counts() (receipts, commitments, settlements int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.receipts), len(m.commitments), len(m.settlements)
}

func swapPoAISink(t *testing.T, s poaireceipt.Sink) {
	t.Helper()
	poaiIngestMu.Lock()
	prev := poaiSink
	poaiSink = s
	poaiIngestMu.Unlock()
	prevSDK := cloud.CurrentPoAIReceiptSink()
	t.Cleanup(func() {
		poaiIngestMu.Lock()
		poaiSink = prev
		poaiIngestMu.Unlock()
		cloud.SetPoAIReceiptSink(prevSDK)
	})
}

func testSignedComputeReceipt(t *testing.T, network, model string) (poaireceipt.ComputeReceiptRow, *mldsa65.PublicKey, string) {
	t.Helper()
	pk, sk, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("mldsa65.GenerateKey: %v", err)
	}
	mh := sha256.Sum256([]byte("weights:" + model))
	modelHash := hex.EncodeToString(mh[:])

	rcpt := poaireceipt.ComputeReceipt{
		Network:      network,
		WorkloadID:   "wk-test-001",
		Model:        model,
		ModelHash:    modelHash,
		InputTokens:  512,
		OutputTokens: 256,
		ComputeMs:    840,
		Epoch:        7,
		IssuedAtUnix: time.Now().Unix(),
		Nonce:        "nonce-001",
	}
	if err := poaireceipt.Sign(sk, pk, &rcpt); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	row := poaireceipt.ComputeReceiptRow{
		IngestedAtUnix: time.Now().Unix(),
		Network:        network,
		Epoch:          7,
		ClaimID:        "claim-001",
		ReceiptLeaf:    "0xabc123",
		Verified:       true,
		User:           "0x1111111111111111111111111111111111111111",
		Provider:       "0x2222222222222222222222222222222222222222",
		Requests:       1,
		PaidMicroUSD:   4200,
		Receipt:        rcpt,
	}
	return row, pk, modelHash
}

func postPoAI(t *testing.T, app *zip.App, body []byte, headers map[string]string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, poaiIngestPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("app.Test POST %s: %v", poaiIngestPath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func poaiFrame(t *testing.T, table string, row any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"table": table, "row": row})
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	return b
}

func TestPoAIIngestAuthAndFailClosed(t *testing.T) {
	app := surfaceApp(t)
	row, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
	frame := poaiFrame(t, "event.compute_receipt", row)

	t.Run("unauthenticated caller rejected with 401", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		code, _ := postPoAI(t, app, frame, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", code)
		}
		if r, _, _ := sink.counts(); r != 0 {
			t.Fatalf("wrote %d receipts for unauthenticated request, want 0", r)
		}
	})

	t.Run("org-less non-admin caller rejected with 403", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		code, _ := postPoAI(t, app, frame, map[string]string{
			"X-User-Id": "u_noorg",
		})
		if code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
		if r, _, _ := sink.counts(); r != 0 {
			t.Fatalf("wrote %d receipts for org-less caller, want 0", r)
		}
	})

	t.Run("uninitialized sink fails closed with 503", func(t *testing.T) {
		swapPoAISink(t, nil)

		code, body := postPoAI(t, app, frame, map[string]string{
			"X-User-Id": "u_attestor",
			"X-Org-Id":  "hanzo",
		})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d (%s), want 503", code, body)
		}
	})

	t.Run("malformed allowlist env fails closed with 503", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)
		t.Setenv("O11Y_POAI_ALLOWED_NODES", "{not-json")

		code, body := postPoAI(t, app, frame, map[string]string{
			"X-User-Id": "u_attestor",
			"X-Org-Id":  "hanzo",
		})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d (%s), want 503", code, body)
		}
		if r, _, _ := sink.counts(); r != 0 {
			t.Fatalf("wrote %d receipts despite misconfigured allowlist, want 0", r)
		}
	})

	t.Run("malformed approved models env fails closed with 503", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)
		t.Setenv("O11Y_POAI_APPROVED_MODELS", "[bad")

		code, body := postPoAI(t, app, frame, map[string]string{
			"X-User-Id": "u_attestor",
			"X-Org-Id":  "hanzo",
		})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d (%s), want 503", code, body)
		}
		if r, _, _ := sink.counts(); r != 0 {
			t.Fatalf("wrote %d receipts despite misconfigured models list, want 0", r)
		}
	})
}

func TestPoAIIngestMLDSAVerificationAndTables(t *testing.T) {
	app := surfaceApp(t)
	orgHeaders := map[string]string{
		"X-User-Id": "u_attestor",
		"X-Org-Id":  "hanzo",
	}

	t.Run("accepts valid ML-DSA-65 signed receipt from org principal", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		row, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
		code, body := postPoAI(t, app, poaiFrame(t, "event.compute_receipt", row), orgHeaders)
		if code != http.StatusAccepted {
			t.Fatalf("status = %d (%s), want 202", code, body)
		}
		if r, _, _ := sink.counts(); r != 1 {
			t.Fatalf("stored receipts = %d, want 1", r)
		}
	})

	t.Run("accepts valid ML-DSA-65 signed receipt from SuperAdmin without org", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		row, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
		code, body := postPoAI(t, app, poaiFrame(t, "event.compute_receipt", row), map[string]string{
			"X-User-Id":      "admin_root",
			"X-User-IsAdmin": "true",
		})
		if code != http.StatusAccepted {
			t.Fatalf("status = %d (%s), want 202", code, body)
		}
		if r, _, _ := sink.counts(); r != 1 {
			t.Fatalf("stored receipts = %d, want 1", r)
		}
	})

	t.Run("rejects tampered ML-DSA-65 payload with 422", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		row, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
		row.Receipt.OutputTokens += 9999 // tamper after signing
		code, body := postPoAI(t, app, poaiFrame(t, "event.compute_receipt", row), orgHeaders)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d (%s), want 422", code, body)
		}
		if r, _, _ := sink.counts(); r != 0 {
			t.Fatalf("stored receipts = %d after tamper, want 0", r)
		}
	})

	t.Run("rejects corrupted ML-DSA-65 signature with 422", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		row, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
		sig, err := base64.StdEncoding.DecodeString(row.Receipt.SignatureB64)
		if err != nil {
			t.Fatalf("decode sig: %v", err)
		}
		sig[0] ^= 0xff
		row.Receipt.SignatureB64 = base64.StdEncoding.EncodeToString(sig)

		code, body := postPoAI(t, app, poaiFrame(t, "event.compute_receipt", row), orgHeaders)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d (%s), want 422", code, body)
		}
		if r, _, _ := sink.counts(); r != 0 {
			t.Fatalf("stored receipts = %d after bad signature, want 0", r)
		}
	})

	t.Run("enforces network, node allowlist, and approved models fail-closed", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		row, _, modelHash := testSignedComputeReceipt(t, "testnet", "zen-7b")
		nodesJSON, _ := json.Marshal(map[string]string{row.Receipt.NodeID: row.Receipt.PublicKeyB64})
		modelsJSON, _ := json.Marshal(map[string]string{"zen-7b": modelHash})

		t.Setenv("O11Y_POAI_NETWORK", "testnet")
		t.Setenv("O11Y_POAI_ALLOWED_NODES", string(nodesJSON))
		t.Setenv("O11Y_POAI_APPROVED_MODELS", string(modelsJSON))

		// Authorized receipt passes.
		code, body := postPoAI(t, app, poaiFrame(t, "event.compute_receipt", row), orgHeaders)
		if code != http.StatusAccepted {
			t.Fatalf("authorized status = %d (%s), want 202", code, body)
		}

		// Unknown node rejected with 422.
		otherRow, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
		code, body = postPoAI(t, app, poaiFrame(t, "event.compute_receipt", otherRow), orgHeaders)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("unknown node status = %d (%s), want 422", code, body)
		}

		// Wrong network rejected with 422.
		wrongNetRow, _, _ := testSignedComputeReceipt(t, "devnet", "zen-7b")
		code, body = postPoAI(t, app, poaiFrame(t, "event.compute_receipt", wrongNetRow), orgHeaders)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("wrong network status = %d (%s), want 422", code, body)
		}

		// Unapproved model rejected with 422.
		badModelRow, _, _ := testSignedComputeReceipt(t, "testnet", "unapproved-model")
		nodesBoth, _ := json.Marshal(map[string]string{
			row.Receipt.NodeID:         row.Receipt.PublicKeyB64,
			badModelRow.Receipt.NodeID: badModelRow.Receipt.PublicKeyB64,
		})
		t.Setenv("O11Y_POAI_ALLOWED_NODES", string(nodesBoth))
		code, body = postPoAI(t, app, poaiFrame(t, "event.compute_receipt", badModelRow), orgHeaders)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("unapproved model status = %d (%s), want 422", code, body)
		}

		if r, _, _ := sink.counts(); r != 1 {
			t.Fatalf("stored receipts = %d, want exactly 1", r)
		}
	})

	t.Run("accepts epoch commitment and settlement; rejects invalid rows and unknown table", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		commitRow := poaireceipt.EpochCommitmentRow{
			Network:           "testnet",
			Era:               0,
			Epoch:             7,
			DestChain:         36962,
			MerkleRoot:        "0x" + strings.Repeat("aa", 32),
			RecordsRoot:       "0x" + strings.Repeat("bb", 32),
			ReceiptCount:      3,
			TotalRequests:     3,
			TotalWork:         1000,
			TotalInputTokens:  1500,
			TotalOutputTokens: 750,
			TotalComputeMs:    2400,
			TotalGrossWei:     "1000000000000000000",
			TotalFeeWei:       "50000000000000000",
			EpochBudgetWei:    "10000000000000000000",
			ClosedAtUnix:      uint64(time.Now().Unix()),
		}
		if code, body := postPoAI(t, app, poaiFrame(t, "event.poai_epoch_commitment", commitRow), orgHeaders); code != http.StatusAccepted {
			t.Fatalf("commitment status = %d (%s), want 202", code, body)
		}

		badCommit := commitRow
		badCommit.MerkleRoot = ""
		if code, body := postPoAI(t, app, poaiFrame(t, "event.poai_epoch_commitment", badCommit), orgHeaders); code != http.StatusUnprocessableEntity {
			t.Fatalf("bad commitment status = %d (%s), want 422", code, body)
		}

		settleRow := poaireceipt.SettlementRow{
			Network:  "testnet",
			Epoch:    7,
			Seq:      1,
			ClaimID:  "claim-001",
			User:     "0x1111111111111111111111111111111111111111",
			Provider: "0x2222222222222222222222222222222222222222",
			Gross:    "1000000000000000000",
			Fee:      "50000000000000000",
			Tx:       "0x" + strings.Repeat("cc", 32),
			Block:    1042,
		}
		if code, body := postPoAI(t, app, poaiFrame(t, "event.poai_settlement", settleRow), orgHeaders); code != http.StatusAccepted {
			t.Fatalf("settlement status = %d (%s), want 202", code, body)
		}

		badSettle := settleRow
		badSettle.Tx = ""
		if code, body := postPoAI(t, app, poaiFrame(t, "event.poai_settlement", badSettle), orgHeaders); code != http.StatusUnprocessableEntity {
			t.Fatalf("bad settlement status = %d (%s), want 422", code, body)
		}

		if code, body := postPoAI(t, app, poaiFrame(t, "event.unknown_table", map[string]any{}), orgHeaders); code != http.StatusBadRequest {
			t.Fatalf("unknown table status = %d (%s), want 400", code, body)
		}
		if code, body := postPoAI(t, app, []byte("{bad-json"), orgHeaders); code != http.StatusBadRequest {
			t.Fatalf("malformed json status = %d (%s), want 400", code, body)
		}

		r, c, s := sink.counts()
		if r != 0 || c != 1 || s != 1 {
			t.Fatalf("counts = (receipts=%d, commitments=%d, settlements=%d), want (0, 1, 1)", r, c, s)
		}
	})

	t.Run("propagates sink error as 500", func(t *testing.T) {
		sink := &memPoAISink{err: errors.New("datastore write failed")}
		swapPoAISink(t, sink)

		row, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
		code, body := postPoAI(t, app, poaiFrame(t, "event.compute_receipt", row), orgHeaders)
		if code != http.StatusInternalServerError {
			t.Fatalf("status = %d (%s), want 500", code, body)
		}
	})

	t.Run("concurrent ingestion is race-free", func(t *testing.T) {
		sink := &memPoAISink{}
		swapPoAISink(t, sink)

		row, _, _ := testSignedComputeReceipt(t, "testnet", "zen-7b")
		frame := poaiFrame(t, "event.compute_receipt", row)

		var wg sync.WaitGroup
		errs := make(chan string, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodPost, poaiIngestPath, bytes.NewReader(frame))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-User-Id", "u_attestor")
				req.Header.Set("X-Org-Id", "hanzo")
				resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
				if err != nil {
					errs <- err.Error()
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusAccepted {
					errs <- resp.Status
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatalf("concurrent ingest error: %s", e)
		}
		if r, _, _ := sink.counts(); r != 8 {
			t.Fatalf("stored receipts = %d, want 8", r)
		}
	})
}

func TestPoAIOpReceiptSinkEndToEnd(t *testing.T) {
	t.Setenv("CLOUD_ENV", "test")
	t.Setenv("O11Y_POAI_NETWORK", "testnet")

	prevSink := currentPoAISink()
	prevSDK := cloud.CurrentPoAIReceiptSink()
	t.Cleanup(func() {
		poaiIngestMu.Lock()
		poaiSink = prevSink
		poaiIngestMu.Unlock()
		cloud.SetPoAIReceiptSink(prevSDK)
	})

	sink := &memPoAISink{written: make(chan poaireceipt.ComputeReceiptRow, 16)}
	bindPoAISink(sink, nil)
	if cloud.CurrentPoAIReceiptSink() == nil {
		t.Fatal("bindPoAISink did not register cloud.SetPoAIReceiptSink")
	}

	app := cloud.App("o11y-poai-wire-test", &cloud.Config{Brand: "hanzo", Domain: "hanzo.app"}, cloud.Deps{}, nil)
	app.Use(cloud.Bridge())
	type probeIn struct{}
	type probeOut struct {
		OK bool `json:"ok"`
	}
	app.Post("/v1/compute/poai-wire-probe", func(_ context.Context, _ *probeIn) (*probeOut, error) {
		return &probeOut{OK: true}, nil
	}, zip.WithOperationID("compute_poai_wire_probe"))
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}

	// 1. Succeeded billable/compute zip op flows automatically into event.compute_receipt.
	req := httptest.NewRequest(http.MethodPost, "http://api.hanzo.app/v1/compute/poai-wire-probe", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-Id", "u_e2e_actor")
	req.Header.Set("X-Org-Id", "hanzo")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var gotOp poaireceipt.ComputeReceiptRow
	select {
	case gotOp = <-sink.written:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ComputeOpReceipt to land in poaiSink")
	}

	wantSchema := cloud.ComputeOpSchemaHash(zip.Op{
		Method:      http.MethodPost,
		Path:        "/v1/compute/poai-wire-probe",
		OperationID: "compute_poai_wire_probe",
	})
	if !strings.HasPrefix(gotOp.ClaimID, "claim-") || len(gotOp.ClaimID) != len("claim-")+32 {
		t.Fatalf("unexpected ClaimID: %q", gotOp.ClaimID)
	}
	if !strings.HasPrefix(gotOp.Receipt.ReceiptID, "rcpt-") || len(gotOp.Receipt.ReceiptID) != len("rcpt-")+16 {
		t.Fatalf("unexpected ReceiptID: %q", gotOp.Receipt.ReceiptID)
	}
	if gotOp.Network != "testnet" || gotOp.Receipt.Network != "testnet" {
		t.Fatalf("network = (%q, %q), want testnet", gotOp.Network, gotOp.Receipt.Network)
	}
	if gotOp.Receipt.WorkloadID != "compute_poai_wire_probe" || gotOp.Receipt.Model != "/v1/compute/poai-wire-probe" {
		t.Fatalf("unexpected workload/model: %+v", gotOp.Receipt)
	}
	if gotOp.Receipt.ModelHash != hex.EncodeToString(wantSchema[:]) {
		t.Fatalf("model_hash = %q, want %q", gotOp.Receipt.ModelHash, hex.EncodeToString(wantSchema[:]))
	}
	if gotOp.Receipt.SigAlg != "zip-op-v1" || gotOp.Verified {
		t.Fatalf("unsigned zip op must land with sig_alg=zip-op-v1 verified=false, got sig_alg=%q verified=%v", gotOp.Receipt.SigAlg, gotOp.Verified)
	}
	if gotOp.Requests != 1 || gotOp.Epoch == 0 {
		t.Fatalf("unexpected requests/epoch: requests=%d epoch=%d", gotOp.Requests, gotOp.Epoch)
	}

	// 2. Deterministic ClaimID derived from op receipt fields.
	fixed := cloud.ComputeOpReceipt{
		OperationID: "compute_poai_wire_probe",
		Method:      http.MethodPost,
		Path:        "/v1/compute/poai-wire-probe",
		SchemaHash:  wantSchema,
		Org:         "hanzo",
		Actor:       "u_e2e_actor",
		DurationMs:  42,
		Status:      "ok",
		EmittedAt:   time.Date(2026, 12, 27, 6, 30, 0, 123456789, time.UTC),
	}
	rowA := computeOpReceiptToRow(fixed, "testnet")
	rowB := computeOpReceiptToRow(fixed, "testnet")
	if rowA.ClaimID != rowB.ClaimID || rowA.Receipt.ReceiptID != rowB.Receipt.ReceiptID || rowA.ReceiptLeaf != rowB.ReceiptLeaf {
		t.Fatalf("non-deterministic mapping: A=%+v B=%+v", rowA, rowB)
	}
	mutated := fixed
	mutated.Actor = "u_other_actor"
	rowC := computeOpReceiptToRow(mutated, "testnet")
	if rowC.ClaimID == rowA.ClaimID {
		t.Fatalf("mutated receipt produced identical ClaimID %q", rowC.ClaimID)
	}

	// 3. Verified ML-DSA-65 community receipt forwarded via DispatchPoAIReceipt preserves full attestation.
	modelHash := strings.Repeat("ab", 32)
	payloadSHA := strings.Repeat("cd", 32)
	cloud.DispatchPoAIReceipt(context.Background(), cloud.ComputeOpReceipt{
		OperationID:   "community_task_submit",
		Method:        http.MethodPost,
		Path:          "/v1/network/tasks/submit",
		SchemaHash:    wantSchema,
		Org:           "acme",
		Actor:         "bob",
		DurationMs:    120,
		Status:        "ok",
		EmittedAt:     time.Date(2026, 12, 27, 6, 31, 0, 0, time.UTC),
		ReceiptID:     "rcpt-0123456789abcdef",
		NodeID:        "node-0011223344556677",
		Network:       "hanzo-community",
		WorkloadID:    "clse_test_01",
		Model:         "lora_step:t-community-1",
		ModelHash:     modelHash,
		InputTokens:   1,
		OutputTokens:  1,
		Epoch:         20261227,
		Nonce:         "nonce-community-1",
		PayloadSHA256: payloadSHA,
		SigAlg:        poaireceipt.SigAlgMLDSA65,
		Verified:      true,
	})

	var gotComm poaireceipt.ComputeReceiptRow
	select {
	case gotComm = <-sink.written:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for dispatched community receipt to land in poaiSink")
	}
	if !gotComm.Verified || gotComm.Receipt.SigAlg != poaireceipt.SigAlgMLDSA65 {
		t.Fatalf("expected verified ml-dsa-65 row, got verified=%v sig_alg=%q", gotComm.Verified, gotComm.Receipt.SigAlg)
	}
	if gotComm.Network != "hanzo-community" || gotComm.Receipt.ReceiptID != "rcpt-0123456789abcdef" ||
		gotComm.Receipt.NodeID != "node-0011223344556677" || gotComm.Provider != "node-0011223344556677" ||
		gotComm.User != "bob" || gotComm.Receipt.PayloadSHA256 != payloadSHA || gotComm.Epoch != 20261227 {
		t.Fatalf("unexpected community row: %+v", gotComm)
	}

	// 4. Failing sink never panics and does not break the worker.
	errSink := &memPoAISink{
		err:       errors.New("datastore transiently unavailable"),
		attempted: make(chan error, 4),
	}
	bindPoAISink(errSink, nil)
	cloud.DispatchPoAIReceipt(context.Background(), fixed)
	select {
	case err := <-errSink.attempted:
		if err == nil {
			t.Fatal("expected transient sink error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for failing sink write attempt")
	}
	bindPoAISink(sink, nil)
	cloud.DispatchPoAIReceipt(context.Background(), mutated)
	select {
	case rec := <-sink.written:
		if rec.User != "u_other_actor" {
			t.Fatalf("unexpected recovery row user = %q, want u_other_actor", rec.User)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker failed to recover after transient sink error")
	}

	// 5. Clean teardown detaches both poaiSink and sdk.SetPoAIReceiptSink.
	clearPoAISink()
	if currentPoAISink() != nil || cloud.CurrentPoAIReceiptSink() != nil {
		t.Fatalf("clearPoAISink did not detach both sinks: o11y=%v sdk=%v", currentPoAISink() != nil, cloud.CurrentPoAIReceiptSink() != nil)
	}
	beforeCount, _, _ := sink.counts()
	req2 := httptest.NewRequest(http.MethodPost, "http://api.hanzo.app/v1/compute/poai-wire-probe", bytes.NewBufferString(`{}`))
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := app.Test(req2, zip.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("app.Test after clear: %v", err)
	}
	_ = resp2.Body.Close()
	select {
	case extra := <-sink.written:
		t.Fatalf("received unexpected receipt after clearPoAISink: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}
	if afterCount, _, _ := sink.counts(); afterCount != beforeCount {
		t.Fatalf("sink count changed after clearPoAISink: %d -> %d", beforeCount, afterCount)
	}
}
