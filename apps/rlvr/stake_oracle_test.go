// Copyright 2026 Hanzo AI, Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package rlvr_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/crypto/sha3"

	"hanzo.ai/cloud/apps/rlvr"
	cloud "hanzo.ai/cloud/sdk"
	_ "hanzo.ai/cloud/sdk/kit/master"
	"zap-proto.io/zip"
)

const (
	testStakeContract = "0xAbCdEf0123456789aBcDeF0123456789AbCdEf01"
	testStakeNorm     = "0xabcdef0123456789abcdef0123456789abcdef01"
	testRecipientA    = "0x1111111111111111111111111111111111111111"
	testRecipientB    = "0x2222222222222222222222222222222222222222"
	testRecipientC    = "0x333333333333333333333333333333333333cccc"
	testRecipientCMix = "0x333333333333333333333333333333333333CcCc"
	testRecipientD    = "0x4444444444444444444444444444444444444444"
	testRecipientE    = "0x5555555555555555555555555555555555555555"
	testZeroAddress   = "0x0000000000000000000000000000000000000000"
)

func uint256WordHex(v *big.Int) string {
	var buf [32]byte
	v.FillBytes(buf[:])
	return "0x" + hex.EncodeToString(buf[:])
}

func aiToWeiWordHex(ai int64, decimals int) string {
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	return uint256WordHex(new(big.Int).Mul(big.NewInt(ai), unit))
}

func makeAddr(i int) string {
	// Ensure non-zero 20-byte address starting at 1.
	return fmt.Sprintf("0x%040x", i+1)
}

func TestStakeOracleSelectorAndCalldataEncoding(t *testing.T) {
	// Exact ERC-20 balanceOf(address) selector MUST be 0x70a08231.
	balSel := rlvr.ComputeMethodSelector("balanceOf(address)")
	if got := "0x" + hex.EncodeToString(balSel[:]); got != "0x70a08231" {
		t.Fatalf("balanceOf(address) selector = %s, want 0x70a08231", got)
	}

	// Exact VeLocker lockedBalance(address) selector verified against independent legacy Keccak-256.
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte("lockedBalance(address)"))
	wantLocked := h.Sum(nil)[:4]
	gotLocked := rlvr.ComputeMethodSelector("lockedBalance(address)")
	if !bytes.Equal(gotLocked[:], wantLocked) {
		t.Fatalf("lockedBalance(address) selector = 0x%x, want 0x%x", gotLocked[:], wantLocked)
	}

	// 36-byte calldata = 4-byte selector + 12 zero bytes + 20-byte address.
	addrBytes, _, err := rlvr.ParseEVMAddress("0xAbCdEf0123456789aBcDeF0123456789AbCdEf01")
	if err != nil {
		t.Fatalf("ParseEVMAddress: %v", err)
	}
	calldata := rlvr.EncodeAddressCallData(balSel, addrBytes)
	wantCalldata := "0x70a08231000000000000000000000000abcdef0123456789abcdef0123456789abcdef01"
	if calldata != wantCalldata {
		t.Fatalf("calldata = %s, want %s", calldata, wantCalldata)
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(calldata, "0x"))
	if err != nil || len(raw) != 36 {
		t.Fatalf("decoded calldata len = %d (err=%v), want 36 bytes", len(raw), err)
	}
}

func TestStakeOracleConfigValidation(t *testing.T) {
	// URL validation: strict HTTPS in prod, loopback http://127.0.0.1 / [::1] allowed for tests.
	validURLs := []string{
		"https://api.hanzo.network/ext/bc/C/rpc",
		"http://127.0.0.1:8545",
		"http://[::1]:9630/v1/bc/C/rpc",
	}
	for _, u := range validURLs {
		if _, err := rlvr.ValidateStakeRPCURL(u); err != nil {
			t.Errorf("ValidateStakeRPCURL(%q) unexpectedly failed: %v", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"http://api.hanzo.network/rpc",
		"http://10.0.0.19:9630",
		"http://169.254.169.254/latest/meta-data",
		"http://localhost:8545",
		"http://user:pass@127.0.0.1:8545",
		"https://user:pass@api.hanzo.network/rpc",
		"https://api.hanzo.network/rpc#frag",
		"ws://127.0.0.1:8545",
		"file:///etc/passwd",
		"https://api.hanzo.network/rpc\nX-Injected: 1",
	}
	for _, u := range invalidURLs {
		if _, err := rlvr.ValidateStakeRPCURL(u); err == nil {
			t.Errorf("ValidateStakeRPCURL(%q) expected error, got nil", u)
		}
	}

	// Zero contract must be rejected.
	if _, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:   "https://api.hanzo.network/rpc",
		Contract: testZeroAddress,
	}); err == nil {
		t.Fatal("expected error for zero staking contract")
	}

	// Invalid method signatures must be rejected.
	for _, badMethod := range []string{"balanceOf()", "balanceOf(uint256)", "balanceOf( address )", "123bad(address)", "bad-name(address)"} {
		if _, err := rlvr.ValidateStakeMethod(badMethod); err == nil {
			t.Errorf("ValidateStakeMethod(%q) expected error, got nil", badMethod)
		}
	}

	// TTL clamping to [10s, 3600s].
	oLow, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:   "https://api.hanzo.network/rpc",
		Contract: testStakeContract,
		TTL:      2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle low TTL: %v", err)
	}
	if oLow.TTL() != rlvr.MinStakeCacheTTL {
		t.Fatalf("low TTL = %v, want %v", oLow.TTL(), rlvr.MinStakeCacheTTL)
	}
	oHigh, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:   "https://api.hanzo.network/rpc",
		Contract: testStakeContract,
		TTL:      24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle high TTL: %v", err)
	}
	if oHigh.TTL() != rlvr.MaxStakeCacheTTL {
		t.Fatalf("high TTL = %v, want %v", oHigh.TTL(), rlvr.MaxStakeCacheTTL)
	}
	if oHigh.MaxEntries() != rlvr.DefaultMaxStakeCacheEntries {
		t.Fatalf("default MaxEntries = %d, want %d", oHigh.MaxEntries(), rlvr.DefaultMaxStakeCacheEntries)
	}
}

func TestStakeOracleMockRPCRoundTripAndUint256Cap(t *testing.T) {
	maxUint256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	wordByRecipient := map[string]string{
		testRecipientA: aiToWeiWordHex(0, 18),
		testRecipientB: aiToWeiWordHex(100, 18),
		testRecipientC: aiToWeiWordHex(2500, 18),
		testRecipientD: aiToWeiWordHex(500_000, 18),
		testRecipientE: uint256WordHex(maxUint256),
	}

	lockedSel := rlvr.ComputeMethodSelector("lockedBalance(address)")
	expectedSel := "0x" + hex.EncodeToString(lockedSel[:])
	var reqCount atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("RPC method = %s, want POST", r.Method)
		}
		var req struct {
			JSONRPC string            `json:"jsonrpc"`
			ID      uint64            `json:"id"`
			Method  string            `json:"method"`
			Params  []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.JSONRPC != "2.0" || req.Method != "eth_call" || len(req.Params) != 2 {
			t.Errorf("unexpected JSON-RPC request: %+v", req)
		}
		var callObj struct {
			To   string `json:"to"`
			Data string `json:"data"`
		}
		if err := json.Unmarshal(req.Params[0], &callObj); err != nil {
			http.Error(w, "bad call obj", http.StatusBadRequest)
			return
		}
		if callObj.To != testStakeNorm {
			t.Errorf("eth_call to = %s, want %s", callObj.To, testStakeNorm)
		}
		if !strings.HasPrefix(callObj.Data, expectedSel+"000000000000000000000000") || len(callObj.Data) != 74 {
			t.Errorf("eth_call data malformed: %s", callObj.Data)
		}
		recipient := "0x" + callObj.Data[len(callObj.Data)-40:]
		word, ok := wordByRecipient[recipient]
		if !ok {
			word = aiToWeiWordHex(0, 18)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  word,
		})
	}))
	defer srv.Close()

	oracle, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:   srv.URL,
		Contract: testStakeContract,
		Method:   "lockedBalance(address)",
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle: %v", err)
	}

	cases := []struct {
		name string
		addr string
		want float64
	}{
		{"zero", testRecipientA, 0.0},
		{"100_AI", testRecipientB, 100.0},
		{"2500_AI", testRecipientC, 2500.0},
		{"500000_AI_capped", testRecipientD, rlvr.MaxStake},
		{"uint256_max_no_overflow", testRecipientE, rlvr.MaxStake},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := oracle.EffectiveStake(context.Background(), "u", "hanzo", tc.addr)
			if err != nil {
				t.Fatalf("EffectiveStake(%s) err = %v", tc.addr, err)
			}
			if math.IsNaN(got) || math.IsInf(got, 0) || got != tc.want {
				t.Fatalf("EffectiveStake(%s) = %v, want %v", tc.addr, got, tc.want)
			}
		})
	}

	// Mixed-case EIP-55 variant of testRecipientC must hit the existing cache entry (no extra RPC).
	before := reqCount.Load()
	gotMixed, err := oracle.EffectiveStake(context.Background(), "u", "hanzo", testRecipientCMix)
	if err != nil || gotMixed != 2500.0 {
		t.Fatalf("mixed/cached EffectiveStake = %v, %v", gotMixed, err)
	}
	if reqCount.Load() != before {
		t.Fatalf("expected cache hit with 0 new RPC calls, got %d -> %d", before, reqCount.Load())
	}

	// Also verify fractional + custom decimals parsing directly.
	fracWord := uint256WordHex(new(big.Int).Mul(big.NewInt(125), big.NewInt(100_000))) // 12.5 with 6 decimals
	gotFrac, err := rlvr.ParseStakeWord(fracWord, 6)
	if err != nil || math.Abs(gotFrac-12.5) > 1e-9 {
		t.Fatalf("ParseStakeWord(12.5 @ 6 dec) = %v, %v", gotFrac, err)
	}
	gotZeroDec, err := rlvr.ParseStakeWord(uint256WordHex(big.NewInt(4200)), 0)
	if err != nil || gotZeroDec != 4200.0 {
		t.Fatalf("ParseStakeWord(4200 @ 0 dec) = %v, %v", gotZeroDec, err)
	}
}

func TestStakeOracleTTLCacheHitExpiryAndBoundedEviction(t *testing.T) {
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var (
		rpcCalls    atomic.Int64
		currentWord atomic.Value
	)
	currentWord.Store(aiToWeiWordHex(100, 18))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rpcCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  currentWord.Load().(string),
		})
	}))
	defer srv.Close()

	oracle, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:     srv.URL,
		Contract:   testStakeContract,
		TTL:        60 * time.Second,
		MaxEntries: 64,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle: %v", err)
	}

	// First call misses cache and hits RPC once.
	got, err := oracle.EffectiveStake(context.Background(), "u", "hanzo", testRecipientB)
	if err != nil || got != 100.0 {
		t.Fatalf("first call = %v, %v, want 100", got, err)
	}
	if rpcCalls.Load() != 1 {
		t.Fatalf("rpcCalls = %d, want 1", rpcCalls.Load())
	}

	// Change upstream value; within TTL the cached value MUST be served with 0 extra RPC calls.
	currentWord.Store(aiToWeiWordHex(2500, 18))
	advance(59 * time.Second)
	for i := 0; i < 5; i++ {
		got, err = oracle.EffectiveStake(context.Background(), "u", "hanzo", testRecipientB)
		if err != nil || got != 100.0 {
			t.Fatalf("cached call %d = %v, %v, want 100", i, got, err)
		}
	}
	if rpcCalls.Load() != 1 {
		t.Fatalf("rpcCalls within TTL = %d, want 1", rpcCalls.Load())
	}

	// Advance past TTL -> cache expires and refreshes to 2500 AI.
	advance(2 * time.Second)
	got, err = oracle.EffectiveStake(context.Background(), "u", "hanzo", testRecipientB)
	if err != nil || got != 2500.0 {
		t.Fatalf("post-TTL call = %v, %v, want 2500", got, err)
	}
	if rpcCalls.Load() != 2 {
		t.Fatalf("rpcCalls after TTL expiry = %d, want 2", rpcCalls.Load())
	}

	// Bounded cache eviction under > maxEntries (64): insert 100 unique addresses.
	for i := 0; i < 100; i++ {
		got, err := oracle.EffectiveStake(context.Background(), "u", "hanzo", makeAddr(i))
		if err != nil || got != 2500.0 {
			t.Fatalf("insert %d = %v, %v", i, got, err)
		}
	}
	stats := oracle.Stats()
	if stats.CacheSize != 64 {
		t.Fatalf("CacheSize = %d, want 64 (strictly bounded)", stats.CacheSize)
	}
	if stats.CacheEvictions < 36 {
		t.Fatalf("CacheEvictions = %d, want >= 36", stats.CacheEvictions)
	}

	// Newest address (i=99) MUST still be cached (0 new RPC calls).
	callsBefore := rpcCalls.Load()
	_, _ = oracle.EffectiveStake(context.Background(), "u", "hanzo", makeAddr(99))
	if rpcCalls.Load() != callsBefore {
		t.Fatalf("newest entry was unexpectedly evicted")
	}

	// Oldest address (i=0) MUST have been evicted (1 new RPC call).
	_, _ = oracle.EffectiveStake(context.Background(), "u", "hanzo", makeAddr(0))
	if rpcCalls.Load() != callsBefore+1 {
		t.Fatalf("oldest entry was not evicted as expected")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStakeOracleDefaultMaxEntries16384Bound(t *testing.T) {
	word := aiToWeiWordHex(50, 18)
	respJSON := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":"%s"}`, word)

	// Verify default maxEntries is strictly 16384 (and values > 16384 are capped back to 16384).
	defaultOracle, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:     "https://rpc.hanzo.test",
		Contract:   testStakeContract,
		MaxEntries: 999999,
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle default cap: %v", err)
	}
	if defaultOracle.MaxEntries() != rlvr.DefaultMaxStakeCacheEntries || rlvr.DefaultMaxStakeCacheEntries != 16384 {
		t.Fatalf("MaxEntries = %d, DefaultMaxStakeCacheEntries = %d, want 16384", defaultOracle.MaxEntries(), rlvr.DefaultMaxStakeCacheEntries)
	}

	// Exercise strict LRU eviction over > maxEntries with an in-memory RoundTripper.
	const capEntries = 256
	const extra = 96
	oracle, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:     "https://rpc.hanzo.test",
		Contract:   testStakeContract,
		MaxEntries: capEntries,
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(respJSON)),
				}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle: %v", err)
	}

	for i := 0; i < capEntries+extra; i++ {
		got, err := oracle.EffectiveStake(context.Background(), "u", "hanzo", makeAddr(i))
		if err != nil || got != 50.0 {
			t.Fatalf("entry %d = %v, %v", i, got, err)
		}
	}
	stats := oracle.Stats()
	if stats.CacheSize != capEntries {
		t.Fatalf("CacheSize = %d, want %d", stats.CacheSize, capEntries)
	}
	if stats.CacheEvictions != extra {
		t.Fatalf("CacheEvictions = %d, want %d", stats.CacheEvictions, extra)
	}
}

func TestStakeOracleFailClosedModes(t *testing.T) {
	// Target server that would return 2500 AI if a 302 redirect were wrongly followed.
	var redirectTargetHits atomic.Int64
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  aiToWeiWordHex(2500, 18),
		})
	}))
	defer redirectTarget.Close()

	tests := []struct {
		name      string
		timeout   time.Duration
		recipient string
		handler   http.HandlerFunc
	}{
		{
			name:      "rpc_http_500",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "internal rpc failure", http.StatusInternalServerError)
			},
		},
		{
			name:      "rpc_timeout",
			timeout:   80 * time.Millisecond,
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(400 * time.Millisecond):
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusOK)
			},
		},
		{
			name:      "malformed_json",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":`))
			},
		},
		{
			name:      "jsonrpc_error_object",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"execution reverted"}}`))
			},
		},
		{
			name:      "empty_0x_result",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x"}`))
			},
		},
		{
			name:      "short_non_32byte_result",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x01"}`))
			},
		},
		{
			name:      "tuple_64byte_result",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				twoWords := aiToWeiWordHex(100, 18) + strings.Repeat("0", 64)
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"%s"}`, twoWords)
			},
		},
		{
			name:      "oversized_over_64KiB_body",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				pad := strings.Repeat(" ", rlvr.MaxStakeRPCResponseBytes+512)
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,%s"result":"%s"}`, pad, aiToWeiWordHex(2500, 18))
			},
		},
		{
			name:      "http_302_redirect_blocked",
			recipient: testRecipientA,
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
			},
		},
		{
			name:      "zero_recipient_address",
			recipient: testZeroAddress,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				t.Errorf("RPC must NOT be called for zero recipient address")
				w.WriteHeader(http.StatusOK)
			},
		},
		{
			name:      "malformed_recipient_address",
			recipient: "not-an-evm-address",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				t.Errorf("RPC must NOT be called for malformed recipient address")
				w.WriteHeader(http.StatusOK)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			oracle, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
				RPCURL:   srv.URL,
				Contract: testStakeContract,
				Timeout:  tc.timeout,
			})
			if err != nil {
				t.Fatalf("NewOnChainStakeOracle: %v", err)
			}

			got, err := oracle.EffectiveStake(context.Background(), "contrib", "hanzo", tc.recipient)
			if err != nil {
				t.Fatalf("EffectiveStake must fail closed without error, got err=%v", err)
			}
			if got != 0.0 {
				t.Fatalf("EffectiveStake = %v, want 0.0 (fail-closed)", got)
			}
			if stats := oracle.Stats(); stats.CacheSize != 0 {
				t.Fatalf("failed lookup must not pollute cache, got CacheSize=%d", stats.CacheSize)
			}
		})
	}

	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times, want 0 (redirects must be disabled)", redirectTargetHits.Load())
	}

	// End-to-end submission resilience: when RPC returns 500, SubmitRollout MUST
	// succeed with baseline 1.0x multiplier (stake_effective=0) instead of crashing.
	errRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer errRPC.Close()
	failingOracle, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:   errRPC.URL,
		Contract: testStakeContract,
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle: %v", err)
	}
	h := newTestHarness(t, rlvr.Options{StakeOracle: failingOracle})
	sk, nodeID := newNodeKey(t)
	code, raw := h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
		NodeID:        nodeID,
		Domain:        rlvr.DomainMath,
		WalletAddress: testRecipientB,
	}, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("lease = %d %s", code, raw)
	}
	var lease rlvr.LeaseTaskOut
	_ = json.Unmarshal(raw, &lease)
	tr, an, wi := answerForTask(lease.TaskID)
	sub := signedSubmission(t, sk, lease, nodeID, tr, an, wi, testRecipientB, 99999.0)
	code, raw = h.doJSON(t, http.MethodPost, "/v1/rlvr/tasks/submit", sub, contribHeaders("alice", "hanzo"))
	if code != http.StatusOK {
		t.Fatalf("submit under failing RPC = %d %s, want 200 fail-closed baseline", code, raw)
	}
	var subOut rlvr.SubmitRolloutOut
	_ = json.Unmarshal(raw, &subOut)
	if subOut.StakeEffective != 0.0 || subOut.StakeMultiplier != 1.0 {
		t.Fatalf("submit under failing RPC: stake=%v mult=%v, want 0.0 / 1.0", subOut.StakeEffective, subOut.StakeMultiplier)
	}
}

func TestStakeOracleConcurrentRaceStress(t *testing.T) {
	var rpcCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rpcCalls.Add(1)
		// Slight jitter encourages concurrent singleflight coalescing across goroutines.
		time.Sleep(2 * time.Millisecond)

		var req struct {
			ID     uint64            `json:"id"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var callObj struct {
			Data string `json:"data"`
		}
		_ = json.Unmarshal(req.Params[0], &callObj)
		addrHex := callObj.Data[len(callObj.Data)-8:]
		idxBig, _ := new(big.Int).SetString(addrHex, 16)
		stakeAI := (idxBig.Int64() % 10) * 100
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  aiToWeiWordHex(stakeAI, 18),
		})
	}))
	defer srv.Close()

	oracle, err := rlvr.NewOnChainStakeOracle(rlvr.OnChainStakeOracleConfig{
		RPCURL:     srv.URL,
		Contract:   testStakeContract,
		MaxEntries: 32,
	})
	if err != nil {
		t.Fatalf("NewOnChainStakeOracle: %v", err)
	}

	const goroutines = 32
	const iters = 16
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				var addr string
				var want float64
				switch i % 4 {
				case 0:
					// Shared hot address across all 32 goroutines (cached + singleflight).
					addr = makeAddr(4) // idx=5 -> 500 AI
					want = 500.0
				case 1:
					// Shared hot address #2.
					addr = makeAddr(6) // idx=7 -> 700 AI
					want = 700.0
				case 2:
					// Per-goroutine uncached address (also triggers LRU eviction at >32).
					idx := 10 + gid*iters + i
					addr = makeAddr(idx)
					want = float64(((idx + 1) % 10) * 100)
				default:
					// Zero address fail-closed path mixed into concurrent load.
					addr = testZeroAddress
					want = 0.0
				}
				got, err := oracle.EffectiveStake(context.Background(), "u", "hanzo", addr)
				if err != nil {
					t.Errorf("goroutine %d iter %d unexpected err: %v", gid, i, err)
					return
				}
				if got != want {
					t.Errorf("goroutine %d iter %d addr %s = %v, want %v", gid, i, addr, got, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	stats := oracle.Stats()
	if stats.CacheSize > 32 {
		t.Fatalf("CacheSize = %d exceeded maxEntries=32", stats.CacheSize)
	}
	if stats.CacheHits == 0 {
		t.Fatalf("expected concurrent cache hits > 0, got 0")
	}
	if stats.RPCCalls >= int64(goroutines*iters) {
		t.Fatalf("expected caching/singleflight to coalesce RPC calls: rpc=%d total=%d", stats.RPCCalls, goroutines*iters)
	}
}

func TestRLVRUseEnvWiringAndLiveStatusTelemetry(t *testing.T) {
	// Attach an in-memory OpenTelemetry ManualReader to verify live Prometheus/OTel counters emit.
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	prevMP := otel.GetMeterProvider()
	otel.SetMeterProvider(mp)
	defer func() {
		otel.SetMeterProvider(prevMP)
		_ = mp.Shutdown(context.Background())
	}()

	// Subtest 1: Unset RLVR_STAKE_RPC_URL / RLVR_STAKE_CONTRACT -> ZeroStakeOracle & placeholder settlement.
	t.Run("default_zero_fail_closed", func(t *testing.T) {
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		t.Setenv("RLVR_STAKE_RPC_URL", "")
		t.Setenv("RLVR_STAKE_CONTRACT", "")
		t.Setenv("RLVR_SETTLEMENT_CONTRACT", rlvr.DefaultSettlementContract)

		app := zip.New(zip.Config{AppName: "rlvr-env-zero", DisableStartupMessage: true})
		app.Use(cloud.Bridge())
		if err := rlvr.Use(app, cloud.Deps{}); err != nil {
			t.Fatalf("rlvr.Use (default zero): %v", err)
		}
		t.Cleanup(func() { _ = rlvr.Shutdown() })

		req := httptest.NewRequest(http.MethodGet, "/v1/rlvr/status", nil)
		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET /v1/rlvr/status: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d %s", resp.StatusCode, raw)
		}
		var st rlvr.StatusOut
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("unmarshal status: %v", err)
		}
		if st.StakeOracleMode != rlvr.StakeOracleModeZero {
			t.Fatalf("stake_oracle_mode = %q, want %q", st.StakeOracleMode, rlvr.StakeOracleModeZero)
		}
		if st.StakeContract != "" {
			t.Fatalf("stake_contract = %q, want empty", st.StakeContract)
		}
		if st.SettlementConfigured {
			t.Fatalf("settlement_configured = true for placeholder contract, want false")
		}
		if st.TotalCreditsWei != "0" {
			t.Fatalf("total_credits_wei = %q, want \"0\"", st.TotalCreditsWei)
		}
	})

	// Subtest 2: Configured on-chain VeLocker StakeOracle + real settlement contract + live total_credits_wei across epochs.
	t.Run("onchain_eth_call_and_aggregate_credits", func(t *testing.T) {
		rpcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  aiToWeiWordHex(2500, 18),
			})
		}))
		defer rpcSrv.Close()

		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		t.Setenv("RLVR_STAKE_RPC_URL", rpcSrv.URL)
		t.Setenv("RLVR_STAKE_CONTRACT", testStakeContract)
		t.Setenv("RLVR_STAKE_METHOD", "lockedBalance(address)")
		t.Setenv("RLVR_STAKE_TTL_SECONDS", "120")
		t.Setenv("RLVR_STAKE_DECIMALS", "18")
		t.Setenv("RLVR_SETTLEMENT_CONTRACT", testDeployedSettlementContract)

		app := zip.New(zip.Config{AppName: "rlvr-env-onchain", DisableStartupMessage: true})
		app.Use(cloud.Bridge())
		if err := rlvr.Use(app, cloud.Deps{}); err != nil {
			t.Fatalf("rlvr.Use (onchain): %v", err)
		}
		t.Cleanup(func() { _ = rlvr.Shutdown() })

		doReq := func(method, path string, body any, headers map[string]string) (int, []byte) {
			var r io.Reader
			if body != nil {
				b, _ := json.Marshal(body)
				r = bytes.NewReader(b)
			}
			req := httptest.NewRequest(method, path, r)
			if r != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			resp, err := app.Test(req, zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			defer resp.Body.Close()
			out, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, out
		}

		// Initial status reflects on-chain oracle & real settlement contract.
		code, raw := doReq(http.MethodGet, "/v1/rlvr/status", nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/rlvr/status = %d %s", code, raw)
		}
		var st rlvr.StatusOut
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if st.StakeOracleMode != rlvr.StakeOracleModeOnChain {
			t.Fatalf("stake_oracle_mode = %q, want %q", st.StakeOracleMode, rlvr.StakeOracleModeOnChain)
		}
		if st.StakeContract != testStakeNorm {
			t.Fatalf("stake_contract = %q, want %q", st.StakeContract, testStakeNorm)
		}
		if !st.SettlementConfigured {
			t.Fatalf("settlement_configured = false for real contract, want true")
		}
		if st.TotalCreditsWei != "0" {
			t.Fatalf("initial total_credits_wei = %q, want \"0\"", st.TotalCreditsWei)
		}

		// Lease + submit rollout in Epoch 1 with inflated self-reported stake_amount=999999;
		// reward MUST use on-chain 2500 AI stake from mock VeLocker, never client-reported stake.
		sk, nodeID := newNodeKey(t)
		submitOne := func() *big.Int {
			c, b := doReq(http.MethodPost, "/v1/rlvr/tasks/lease", rlvr.LeaseTaskIn{
				NodeID:        nodeID,
				Domain:        rlvr.DomainMath,
				WalletAddress: testRecipientC,
			}, contribHeaders("staker", "hanzo"))
			if c != http.StatusOK {
				t.Fatalf("lease = %d %s", c, b)
			}
			var lease rlvr.LeaseTaskOut
			_ = json.Unmarshal(b, &lease)
			tr, an, wi := answerForTask(lease.TaskID)
			sub := signedSubmission(t, sk, lease, nodeID, tr, an, wi, testRecipientC, 999999.0)
			c2, b2 := doReq(http.MethodPost, "/v1/rlvr/tasks/submit", sub, contribHeaders("staker", "hanzo"))
			if c2 != http.StatusOK {
				t.Fatalf("submit = %d %s", c2, b2)
			}
			var out rlvr.SubmitRolloutOut
			_ = json.Unmarshal(b2, &out)
			if out.StakeEffective != 2500.0 {
				t.Fatalf("StakeEffective = %v, want 2500.0 from on-chain oracle", out.StakeEffective)
			}
			wantMult := rlvr.StakeMultiplier(2500.0)
			if math.Abs(out.StakeMultiplier-wantMult) > 1e-12 {
				t.Fatalf("StakeMultiplier = %v, want %v", out.StakeMultiplier, wantMult)
			}
			wei, ok := new(big.Int).SetString(out.CreditAwardedWei, 10)
			if !ok || wei.Sign() <= 0 {
				t.Fatalf("invalid credit_awarded_wei %q", out.CreditAwardedWei)
			}
			return wei
		}

		epoch1Wei := submitOne()

		// Seal Epoch 1 (SuperAdmin).
		code, raw = doReq(http.MethodPost, "/v1/rlvr/epochs/seal", nil, superHeaders("admin", "hanzo"))
		if code != http.StatusOK {
			t.Fatalf("POST /v1/rlvr/epochs/seal = %d %s", code, raw)
		}

		// Submit a second rollout in pending Epoch 2.
		epoch2Wei := submitOne()
		wantTotal := new(big.Int).Add(epoch1Wei, epoch2Wei)

		// GET /v1/rlvr/status MUST report exact *big.Int sum of sealed Epoch 1 + pending Epoch 2.
		code, raw = doReq(http.MethodGet, "/v1/rlvr/status", nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/rlvr/status (after 2 epochs) = %d %s", code, raw)
		}
		var st2 rlvr.StatusOut
		_ = json.Unmarshal(raw, &st2)
		if st2.SealedEpochs != 1 || st2.ActiveEpochID != 2 || st2.VerifiedRollouts != 2 {
			t.Fatalf("unexpected epoch/rollout counts: %+v", st2)
		}
		if st2.TotalCreditsWei != wantTotal.String() {
			t.Fatalf("total_credits_wei = %s, want %s (sealed %s + pending %s)", st2.TotalCreditsWei, wantTotal.String(), epoch1Wei.String(), epoch2Wei.String())
		}

		// Collect OTel metrics snapshot and assert RLVR counters were recorded.
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatalf("otel reader.Collect: %v", err)
		}
		seenMetrics := map[string]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok && len(sum.DataPoints) > 0 {
					seenMetrics[m.Name] = sum.DataPoints[0].Value
				}
			}
		}
		for _, wantMetric := range []string{
			"hanzo_rlvr_stake_oracle_rpc_calls_total",
			"hanzo_rlvr_stake_oracle_cache_hits_total",
			"hanzo_rlvr_leases_issued_total",
			"hanzo_rlvr_rollouts_verified_total",
			"hanzo_rlvr_epochs_sealed_total",
		} {
			if seenMetrics[wantMetric] < 1 {
				t.Errorf("expected OTel metric %q >= 1, got %d (all=%v)", wantMetric, seenMetrics[wantMetric], seenMetrics)
			}
		}
	})
}
