package host_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

func TestPoAIOnResult_FiresAcrossRESTZAPMCP_SkipsFailed_NonBlocking(t *testing.T) {
	t.Setenv("CLOUD_ENV", "test")

	var (
		mu       sync.Mutex
		receipts []cloud.ComputeOpReceipt
		gotCh    = make(chan cloud.ComputeOpReceipt, 16)
	)
	cloud.SetPoAIReceiptSink(func(_ context.Context, r cloud.ComputeOpReceipt) {
		mu.Lock()
		receipts = append(receipts, r)
		mu.Unlock()
		gotCh <- r
	})
	t.Cleanup(func() { cloud.SetPoAIReceiptSink(nil) })

	app := cloud.App("poai-test", &cloud.Config{Brand: "hanzo", Domain: "hanzo.app"}, cloud.Deps{}, nil)
	app.Use(cloud.Bridge())

	type runIn struct {
		Fail bool `json:"fail,omitempty"`
	}
	type runOut struct {
		OK bool `json:"ok"`
	}
	app.Post("/v1/compute/poai-probe", func(_ context.Context, in *runIn) (*runOut, error) {
		if in != nil && in.Fail {
			return nil, errors.New("boom")
		}
		return &runOut{OK: true}, nil
	}, zip.WithOperationID("compute_poai_probe"))

	if err := app.Build(); err != nil {
		t.Fatalf("Build: %v", err)
	}

	waitOne := func(seam string) cloud.ComputeOpReceipt {
		t.Helper()
		select {
		case r := <-gotCh:
			return r
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: timed out waiting for PoAI receipt", seam)
			return cloud.ComputeOpReceipt{}
		}
	}

	wantHash := cloud.ComputeOpSchemaHash(zip.Op{
		Method:      http.MethodPost,
		Path:        "/v1/compute/poai-probe",
		OperationID: "compute_poai_probe",
	})

	// 1. REST succeeded op
	restReq := httptest.NewRequest(http.MethodPost, "/v1/compute/poai-probe", bytes.NewBufferString(`{}`))
	restReq.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(restReq)
	if err != nil {
		t.Fatalf("REST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("REST status = %d", resp.StatusCode)
	}
	r1 := waitOne("REST")
	if r1.OperationID != "compute_poai_probe" || r1.Method != http.MethodPost || r1.Path != "/v1/compute/poai-probe" || r1.Status != "ok" || r1.SchemaHash != wantHash {
		t.Fatalf("REST unexpected receipt: %+v", r1)
	}

	// 2. Binary ZAP call plane succeeded op
	zapReq := httptest.NewRequest(http.MethodPost, zip.CallPath+"compute_poai_probe", nil)
	zapReq.Header.Set("Content-Type", zip.CallContentType)
	zresp, err := app.Test(zapReq)
	if err != nil {
		t.Fatalf("ZAP: %v", err)
	}
	_ = zresp.Body.Close()
	if zresp.StatusCode != http.StatusOK {
		t.Fatalf("ZAP status = %d", zresp.StatusCode)
	}
	r2 := waitOne("ZAP")
	if r2.OperationID != "compute_poai_probe" || r2.Status != "ok" || r2.SchemaHash != wantHash {
		t.Fatalf("ZAP unexpected receipt: %+v", r2)
	}

	// 3. MCP tools/call succeeded op
	mcpBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "compute_poai_probe",
			"arguments": map[string]any{},
		},
	})
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(mcpBody))
	mcpReq.Header.Set("Content-Type", "application/json")
	mresp, err := app.Test(mcpReq)
	if err != nil {
		t.Fatalf("MCP: %v", err)
	}
	_ = mresp.Body.Close()
	if mresp.StatusCode != http.StatusOK {
		t.Fatalf("MCP status = %d", mresp.StatusCode)
	}
	r3 := waitOne("MCP")
	if r3.OperationID != "compute_poai_probe" || r3.Status != "ok" || r3.SchemaHash != wantHash {
		t.Fatalf("MCP unexpected receipt: %+v", r3)
	}

	// 4. Failed op must NOT emit a receipt.
	failReq := httptest.NewRequest(http.MethodPost, "/v1/compute/poai-probe", bytes.NewBufferString(`{"fail":true}`))
	failReq.Header.Set("Content-Type", "application/json")
	fresp, err := app.Test(failReq)
	if err != nil {
		t.Fatalf("failed op request: %v", err)
	}
	_ = fresp.Body.Close()
	if fresp.StatusCode == http.StatusOK {
		t.Fatalf("expected error status for failed op, got 200")
	}
	select {
	case unexpected := <-gotCh:
		t.Fatalf("failed op must not emit receipt, got %+v", unexpected)
	case <-time.After(150 * time.Millisecond):
	}

	// 5. Non-blocking guarantee: a stalled sink must never stall the caller.
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	cloud.SetPoAIReceiptSink(func(_ context.Context, _ cloud.ComputeOpReceipt) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-block
	})
	defer close(block)

	t0 := time.Now()
	nbReq := httptest.NewRequest(http.MethodPost, "/v1/compute/poai-probe", bytes.NewBufferString(`{}`))
	nbReq.Header.Set("Content-Type", "application/json")
	nbResp, err := app.Test(nbReq)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("non-blocking request: %v", err)
	}
	_ = nbResp.Body.Close()
	if elapsed > time.Second {
		t.Fatalf("OnResult blocked caller for %v while sink was stalled", elapsed)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled sink was never invoked asynchronously")
	}
}
