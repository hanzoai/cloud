package x402

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	protocol "hanzo.ai/commerce/payment/x402"
)

func TestERC1271_PQSafeSignatureFallback(t *testing.T) {
	// Mock Hanzo L1 (eip155:36963) JSON-RPC server answering eth_call for
	// isValidSignature(bytes32,bytes) on a PQ Safe (SafeMLDSASigner).
	var (
		magicResp   = "0x1626ba7e00000000000000000000000000000000000000000000000000000000"
		lastTo      string
		lastDataHex string
	)
	rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Method != "eth_call" || len(req.Params) < 1 {
			http.Error(w, "unexpected rpc method", http.StatusBadRequest)
			return
		}
		var callObj struct {
			To   string `json:"to"`
			Data string `json:"data"`
		}
		_ = json.Unmarshal(req.Params[0], &callObj)
		lastTo = callObj.To
		lastDataHex = callObj.Data

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  magicResp,
		})
	}))
	defer rpcSrv.Close()

	safeAddr := "0x1111111111111111111111111111111111111111"
	payeeAddr := "0x2222222222222222222222222222222222222222"
	assetAddr := "0x3333333333333333333333333333333333333333"
	nonceHex := "0x" + strings.Repeat("ab", 32)
	// Non-65-byte PQ Safe signature (ML-DSA-65 shaped payload, 128 bytes here).
	pqSig := "0x" + strings.Repeat("5a", 128)

	cfg := Config{
		Asset:         assetAddr,
		AssetName:     DefaultAssetName,
		AssetVersion:  DefaultAssetVersion,
		AssetDecimals: DefaultAssetDecimals,
		Network:       DefaultNetwork, // eip155:36963
		MaxTimeout:    DefaultMaxTimeoutSeconds,
		RPCURL:        rpcSrv.URL,
	}
	req := protocol.Asset{
		Network:           DefaultNetwork,
		Address:           assetAddr,
		Name:              DefaultAssetName,
		Version:           DefaultAssetVersion,
		MaxTimeoutSeconds: DefaultMaxTimeoutSeconds,
	}.Requirements("1000000", payeeAddr)

	now := time.Now().UTC().Unix()
	pay := protocol.PaymentPayload{
		X402Version: protocol.Version,
		Accepted:    req,
		Payload: protocol.ExactPayload{
			Signature: pqSig,
			Authorization: protocol.Authorization{
				From:        safeAddr,
				To:          payeeAddr,
				Value:       "1000000",
				ValidAfter:  "0",
				ValidBefore: "9999999999",
				Nonce:       nonceHex,
			},
		},
	}
	_ = now

	// 1. Valid ERC-1271 magic (0x1626ba7e) accepts PQ Safe signature.
	if err := verifyPayment(context.Background(), cfg, req, pay); err != nil {
		t.Fatalf("expected ERC-1271 0x1626ba7e acceptance, got error: %v", err)
	}
	if !strings.EqualFold(lastTo, safeAddr) {
		t.Fatalf("eth_call to = %q, want %q", lastTo, safeAddr)
	}
	if !strings.HasPrefix(strings.ToLower(lastDataHex), "0x1626ba7e") {
		t.Fatalf("eth_call data missing 0x1626ba7e selector: %q", lastDataHex)
	}

	// Verify ABI encoding carried the exact EIP-712 digest + signature bytes.
	auth, err := pay.Payload.Authorization.Parse()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.Domain{
		Name:              DefaultAssetName,
		Version:           DefaultAssetVersion,
		ChainID:           36963,
		VerifyingContract: assetAddr,
	}.Digest(auth)
	if err != nil {
		t.Fatal(err)
	}
	rawCall, err := hex.DecodeString(strings.TrimPrefix(lastDataHex, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rawCall) < 100+128 || !bytes.Equal(rawCall[4:36], digest[:]) {
		t.Fatalf("eth_call calldata digest mismatch")
	}

	// 2. Invalid ERC-1271 magic (0xffffffff, 0x00000000, non-zero trailing bytes) MUST be rejected.
	for _, bad := range []string{
		"0xffffffff00000000000000000000000000000000000000000000000000000000",
		"0x0000000000000000000000000000000000000000000000000000000000000000",
		"0x1626ba7e00000000000000000000000000000000000000000000000000000001",
		"0x",
	} {
		magicResp = bad
		if err := verifyPayment(context.Background(), cfg, req, pay); err == nil {
			t.Fatalf("expected rejection for bad ERC-1271 return %q, got nil", bad)
		}
	}

	// 3. Even when mock RPC returns 0x1626ba7e, a mismatched amount MUST still fail closed.
	magicResp = "0x1626ba7e00000000000000000000000000000000000000000000000000000000"
	badPay := pay
	badPay.Payload.Authorization.Value = "999999"
	if err := verifyPayment(context.Background(), cfg, req, badPay); err == nil {
		t.Fatal("expected rejection for mismatched authorization value even with valid ERC-1271 magic")
	}

	// 4. Without any ERC-1271 verifier/RPC configured, non-EOA signature remains fail-closed.
	noRPCCfg := cfg
	noRPCCfg.RPCURL = ""
	if err := verifyPayment(context.Background(), noRPCCfg, req, pay); err == nil {
		t.Fatal("expected rejection when no ERC-1271 verifier is configured")
	}
	_ = base64.StdEncoding
}
