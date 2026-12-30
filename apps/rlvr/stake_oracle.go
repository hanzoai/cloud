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

package rlvr

import (
	"bytes"
	"container/list"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/crypto/sha3"
	"golang.org/x/sync/singleflight"

	"hanzo.ai/cloud/sdk/env"
)

const (
	// StakeOracleModeZero identifies the fail-closed zero-stake default oracle.
	StakeOracleModeZero = "zero_fail_closed"
	// StakeOracleModeOnChain identifies the live EVM eth_call StakeOracle.
	StakeOracleModeOnChain = "onchain_eth_call"

	// DefaultStakeMethod is the default ERC-20 / staking view method called via eth_call.
	DefaultStakeMethod = "balanceOf(address)"

	// DefaultStakeCacheTTL is the default positive-result cache TTL (300 seconds).
	DefaultStakeCacheTTL = 300 * time.Second
	// MinStakeCacheTTL is the lower bound enforced on stake cache TTL (10 seconds).
	MinStakeCacheTTL = 10 * time.Second
	// MaxStakeCacheTTL is the upper bound enforced on stake cache TTL (3600 seconds).
	MaxStakeCacheTTL = 3600 * time.Second

	// DefaultStakeDecimals is the standard 18-decimal precision for AI tokens.
	DefaultStakeDecimals = 18
	// MaxStakeDecimals bounds 10^decimals exponentiation against DoS misconfiguration.
	MaxStakeDecimals = 36

	// DefaultStakeRPCTimeout bounds each upstream JSON-RPC eth_call request.
	DefaultStakeRPCTimeout = 3 * time.Second
	// MaxStakeRPCTimeout caps caller-supplied RPC timeouts.
	MaxStakeRPCTimeout = 10 * time.Second

	// MaxStakeRPCResponseBytes strictly caps upstream JSON-RPC response bodies to 64 KiB.
	MaxStakeRPCResponseBytes = 64 * 1024

	// DefaultMaxStakeCacheEntries strictly caps in-memory LRU cache entries to prevent OOM DoS.
	DefaultMaxStakeCacheEntries = 16384
)

// OnChainStakeOracleConfig configures an OnChainStakeOracle backed by pure-Go
// EVM JSON-RPC eth_call queries against Hanzo Mainnet (36963) staking/VeLocker contracts.
type OnChainStakeOracleConfig struct {
	RPCURL     string
	Contract   string
	Method     string
	TTL        time.Duration
	Decimals   *int
	MaxEntries int
	Timeout    time.Duration
	HTTPClient *http.Client
	Now        func() time.Time
}

// StakeOracleStats reports lock-free operational counters for OnChainStakeOracle.
type StakeOracleStats struct {
	CacheHits      int64
	CacheMisses    int64
	RPCCalls       int64
	RPCFailures    int64
	CacheEvictions int64
	CacheSize      int
}

type stakeCacheEntry struct {
	addr      string
	stake     float64
	expiresAt time.Time
}

type stakeOracleMeters struct {
	cacheHits      metric.Int64Counter
	cacheMisses    metric.Int64Counter
	rpcCalls       metric.Int64Counter
	rpcFailures    metric.Int64Counter
	cacheEvictions metric.Int64Counter
}

func newStakeOracleMeters() stakeOracleMeters {
	m := otel.Meter("hanzo.ai/cloud/apps/rlvr")
	hits, _ := m.Int64Counter("hanzo_rlvr_stake_oracle_cache_hits_total", metric.WithDescription("Total OnChainStakeOracle TTL cache hits"))
	misses, _ := m.Int64Counter("hanzo_rlvr_stake_oracle_cache_misses_total", metric.WithDescription("Total OnChainStakeOracle TTL cache misses"))
	calls, _ := m.Int64Counter("hanzo_rlvr_stake_oracle_rpc_calls_total", metric.WithDescription("Total OnChainStakeOracle eth_call JSON-RPC requests"))
	failures, _ := m.Int64Counter("hanzo_rlvr_stake_oracle_rpc_failures_total", metric.WithDescription("Total OnChainStakeOracle fail-closed lookup failures"))
	evictions, _ := m.Int64Counter("hanzo_rlvr_stake_oracle_cache_evictions_total", metric.WithDescription("Total OnChainStakeOracle LRU cache evictions"))
	return stakeOracleMeters{
		cacheHits:      hits,
		cacheMisses:    misses,
		rpcCalls:       calls,
		rpcFailures:    failures,
		cacheEvictions: evictions,
	}
}

// OnChainStakeOracle queries an EVM staking or VeLocker contract via JSON-RPC
// eth_call with bounded LRU/TTL caching, singleflight request coalescing,
// exact uint256 *big.Int capping before float64 conversion, and strict
// fail-closed 0.0 fallback on any transport, protocol, or parsing error.
type OnChainStakeOracle struct {
	rpcURL            string
	contract          string
	method            string
	selector          [4]byte
	ttl               time.Duration
	decimals          int
	unit              *big.Int
	maxStakeBaseUnits *big.Int
	maxEntries        int
	timeout           time.Duration
	client            *http.Client
	now               func() time.Time

	mu      sync.Mutex
	entries map[string]*list.Element
	lru     *list.List
	sf      singleflight.Group

	cacheHits      atomic.Int64
	cacheMisses    atomic.Int64
	rpcCalls       atomic.Int64
	rpcFailures    atomic.Int64
	cacheEvictions atomic.Int64
	meters         stakeOracleMeters
}

// ValidateStakeRPCURL enforces strict HTTPS in production while permitting
// loopback IP literals (http://127.0.0.1 and http://[::1]) for local tests.
func ValidateStakeRPCURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("stake RPC URL must not be empty")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("stake RPC URL contains control characters")
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid stake RPC URL: %w", err)
	}
	if u.User != nil {
		return "", errors.New("stake RPC URL must not embed userinfo credentials")
	}
	if u.Fragment != "" {
		return "", errors.New("stake RPC URL must not contain a fragment")
	}
	host := u.Hostname()
	if u.Host == "" || host == "" {
		return "", errors.New("stake RPC URL must include a host")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.String(), nil
	case "http":
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return "", fmt.Errorf("stake RPC URL scheme http:// is only allowed for loopback IP addresses, got %q", host)
		}
		return u.String(), nil
	default:
		return "", fmt.Errorf("stake RPC URL scheme %q is not allowed (require https://)", u.Scheme)
	}
}

// ValidateStakeMethod validates a canonical single-address Solidity view
// method signature such as "balanceOf(address)" or "lockedBalance(address)".
func ValidateStakeMethod(sig string) (string, error) {
	trimmed := strings.TrimSpace(sig)
	if trimmed == "" {
		return DefaultStakeMethod, nil
	}
	const suffix = "(address)"
	if !strings.HasSuffix(trimmed, suffix) {
		return "", fmt.Errorf("stake method %q must have single-address signature <name>(address)", trimmed)
	}
	name := strings.TrimSuffix(trimmed, suffix)
	if len(name) == 0 || len(name) > 128 {
		return "", fmt.Errorf("stake method name length %d out of bounds", len(name))
	}
	for i, r := range name {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isLetter {
			return "", fmt.Errorf("stake method %q must start with ASCII letter or underscore", trimmed)
		}
		if !isLetter && !isDigit {
			return "", fmt.Errorf("stake method %q contains invalid character %q", trimmed, r)
		}
	}
	return trimmed, nil
}

// ComputeMethodSelector computes the 4-byte EVM ABI function selector using
// legacy Keccak-256 (e.g. balanceOf(address) -> 0x70a08231).
func ComputeMethodSelector(signature string) [4]byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(signature))
	var sum [32]byte
	h.Sum(sum[:0])
	var sel [4]byte
	copy(sel[:], sum[:4])
	return sel
}

// EncodeAddressCallData encodes a 4-byte EVM selector plus a 32-byte
// left-padded 20-byte address into a 0x-prefixed 36-byte hex calldata payload.
func EncodeAddressCallData(selector [4]byte, addr [20]byte) string {
	var buf [36]byte
	copy(buf[0:4], selector[:])
	copy(buf[16:36], addr[:])
	return "0x" + hex.EncodeToString(buf[:])
}

// ParseStakeWord parses a strict 32-byte big-endian uint256 hex word from an
// eth_call result into exact AI token units capped at MaxStake BEFORE float64
// conversion so arbitrary uint256 values (including type(uint256).max) never overflow.
func ParseStakeWord(resultHex string, decimals int) (float64, error) {
	if decimals < 0 || decimals > MaxStakeDecimals {
		return 0, fmt.Errorf("decimals %d out of range [0,%d]", decimals, MaxStakeDecimals)
	}
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	maxBase := new(big.Int).Mul(big.NewInt(int64(MaxStake)), unit)
	return parseStakeWordWithUnit(resultHex, unit, maxBase)
}

func parseStakeWordWithUnit(resultHex string, unit, maxStakeBaseUnits *big.Int) (float64, error) {
	trimmed := strings.TrimSpace(resultHex)
	if !strings.HasPrefix(trimmed, "0x") && !strings.HasPrefix(trimmed, "0X") {
		return 0, errors.New("eth_call result must start with 0x")
	}
	hexPart := trimmed[2:]
	if len(hexPart) != 64 {
		return 0, fmt.Errorf("eth_call result must be a 32-byte uint256 word (64 hex chars), got %d", len(hexPart))
	}
	word, err := hex.DecodeString(hexPart)
	if err != nil || len(word) != 32 {
		return 0, errors.New("eth_call result is not valid 32-byte hex")
	}
	raw := new(big.Int).SetBytes(word)
	if raw.Sign() <= 0 {
		return 0, nil
	}
	// Strictly cap in exact *big.Int arithmetic BEFORE any float64 conversion.
	if raw.Cmp(maxStakeBaseUnits) >= 0 {
		return MaxStake, nil
	}
	f, _ := new(big.Rat).SetFrac(raw, unit).Float64()
	return EffectiveStake(f), nil
}

// NewOnChainStakeOracle constructs a hardened pure-Go EVM eth_call StakeOracle.
func NewOnChainStakeOracle(cfg OnChainStakeOracleConfig) (*OnChainStakeOracle, error) {
	rpcURL, err := ValidateStakeRPCURL(cfg.RPCURL)
	if err != nil {
		return nil, err
	}
	_, contractNorm, err := ParseEVMAddress(cfg.Contract)
	if err != nil {
		return nil, fmt.Errorf("invalid stake contract %q: %w", cfg.Contract, err)
	}
	method, err := ValidateStakeMethod(cfg.Method)
	if err != nil {
		return nil, err
	}

	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultStakeCacheTTL
	}
	if ttl < MinStakeCacheTTL {
		ttl = MinStakeCacheTTL
	}
	if ttl > MaxStakeCacheTTL {
		ttl = MaxStakeCacheTTL
	}

	decimals := DefaultStakeDecimals
	if cfg.Decimals != nil {
		if *cfg.Decimals < 0 || *cfg.Decimals > MaxStakeDecimals {
			return nil, fmt.Errorf("stake decimals %d out of range [0,%d]", *cfg.Decimals, MaxStakeDecimals)
		}
		decimals = *cfg.Decimals
	}

	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 || maxEntries > DefaultMaxStakeCacheEntries {
		maxEntries = DefaultMaxStakeCacheEntries
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultStakeRPCTimeout
	}
	if timeout > MaxStakeRPCTimeout {
		timeout = MaxStakeRPCTimeout
	}

	var transport http.RoundTripper
	if cfg.HTTPClient != nil && cfg.HTTPClient.Transport != nil {
		transport = cfg.HTTPClient.Transport
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   timeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
		}
	}
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	maxStakeBaseUnits := new(big.Int).Mul(big.NewInt(int64(MaxStake)), unit)

	return &OnChainStakeOracle{
		rpcURL:            rpcURL,
		contract:          contractNorm,
		method:            method,
		selector:          ComputeMethodSelector(method),
		ttl:               ttl,
		decimals:          decimals,
		unit:              unit,
		maxStakeBaseUnits: maxStakeBaseUnits,
		maxEntries:        maxEntries,
		timeout:           timeout,
		client:            httpClient,
		now:               nowFn,
		entries:           make(map[string]*list.Element),
		lru:               list.New(),
		meters:            newStakeOracleMeters(),
	}, nil
}

// StakeOracleFromEnv constructs an OnChainStakeOracle when both
// RLVR_STAKE_RPC_URL and RLVR_STAKE_CONTRACT are set, or cleanly defaults to
// ZeroStakeOracle{} when either is unset.
func StakeOracleFromEnv() (StakeOracle, error) {
	rpcURL := strings.TrimSpace(env.Or("RLVR_STAKE_RPC_URL", ""))
	contract := strings.TrimSpace(env.Or("RLVR_STAKE_CONTRACT", ""))
	if rpcURL == "" || contract == "" {
		return ZeroStakeOracle{}, nil
	}

	cfg := OnChainStakeOracleConfig{
		RPCURL:   rpcURL,
		Contract: contract,
		Method:   strings.TrimSpace(env.Or("RLVR_STAKE_METHOD", DefaultStakeMethod)),
	}
	if rawTTL := strings.TrimSpace(env.Or("RLVR_STAKE_TTL_SECONDS", "")); rawTTL != "" {
		secs, err := strconv.ParseInt(rawTTL, 10, 64)
		if err != nil || secs <= 0 {
			return nil, fmt.Errorf("invalid RLVR_STAKE_TTL_SECONDS %q", rawTTL)
		}
		cfg.TTL = time.Duration(secs) * time.Second
	}
	if rawDec := strings.TrimSpace(env.Or("RLVR_STAKE_DECIMALS", "")); rawDec != "" {
		dec, err := strconv.Atoi(rawDec)
		if err != nil || dec < 0 || dec > MaxStakeDecimals {
			return nil, fmt.Errorf("invalid RLVR_STAKE_DECIMALS %q (must be 0..%d)", rawDec, MaxStakeDecimals)
		}
		cfg.Decimals = &dec
	}
	return NewOnChainStakeOracle(cfg)
}

// Contract returns the normalized 0x-prefixed 20-byte staking contract address.
func (o *OnChainStakeOracle) Contract() string { return o.contract }

// Method returns the configured Solidity single-address method signature.
func (o *OnChainStakeOracle) Method() string { return o.method }

// Selector returns the 4-byte Keccak-256 ABI function selector.
func (o *OnChainStakeOracle) Selector() [4]byte { return o.selector }

// TTL returns the effective bounded cache TTL.
func (o *OnChainStakeOracle) TTL() time.Duration { return o.ttl }

// MaxEntries returns the bounded maximum LRU cache capacity.
func (o *OnChainStakeOracle) MaxEntries() int { return o.maxEntries }

// Stats returns a point-in-time snapshot of cache and RPC telemetry counters.
func (o *OnChainStakeOracle) Stats() StakeOracleStats {
	o.mu.Lock()
	size := len(o.entries)
	o.mu.Unlock()
	return StakeOracleStats{
		CacheHits:      o.cacheHits.Load(),
		CacheMisses:    o.cacheMisses.Load(),
		RPCCalls:       o.rpcCalls.Load(),
		RPCFailures:    o.rpcFailures.Load(),
		CacheEvictions: o.cacheEvictions.Load(),
		CacheSize:      size,
	}
}

func (o *OnChainStakeOracle) getCached(addr string, now time.Time) (float64, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	elem, ok := o.entries[addr]
	if !ok {
		return 0, false
	}
	entry := elem.Value.(*stakeCacheEntry)
	if !now.Before(entry.expiresAt) {
		o.lru.Remove(elem)
		delete(o.entries, addr)
		return 0, false
	}
	o.lru.MoveToFront(elem)
	return entry.stake, true
}

func (o *OnChainStakeOracle) putCached(addr string, stake float64, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()

	expiresAt := now.Add(o.ttl)
	if elem, ok := o.entries[addr]; ok {
		entry := elem.Value.(*stakeCacheEntry)
		entry.stake = stake
		entry.expiresAt = expiresAt
		o.lru.MoveToFront(elem)
		return
	}

	// Evict least-recently-used entries strictly before exceeding maxEntries.
	var evicted int64
	for len(o.entries) >= o.maxEntries {
		tail := o.lru.Back()
		if tail == nil {
			break
		}
		old := tail.Value.(*stakeCacheEntry)
		o.lru.Remove(tail)
		delete(o.entries, old.addr)
		evicted++
	}
	if evicted > 0 {
		o.cacheEvictions.Add(evicted)
		o.meters.cacheEvictions.Add(context.Background(), evicted)
	}

	elem := o.lru.PushFront(&stakeCacheEntry{
		addr:      addr,
		stake:     stake,
		expiresAt: expiresAt,
	})
	o.entries[addr] = elem
}

type ethCallObject struct {
	To   string `json:"to"`
	Data string `json:"data"`
}

type ethRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  [2]any `json:"params"`
}

type ethRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type ethRPCResponse struct {
	JSONRPC string       `json:"jsonrpc"`
	Result  *string      `json:"result"`
	Error   *ethRPCError `json:"error"`
}

func (o *OnChainStakeOracle) fetchOnChainStake(ctx context.Context, addrBytes [20]byte) (float64, error) {
	o.rpcCalls.Add(1)
	o.meters.rpcCalls.Add(ctx, 1)

	callData := EncodeAddressCallData(o.selector, addrBytes)
	payload, err := json.Marshal(ethRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "eth_call",
		Params: [2]any{
			ethCallObject{To: o.contract, Data: callData},
			"latest",
		},
	})
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.rpcURL, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := o.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxStakeRPCResponseBytes+1))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxStakeRPCResponseBytes+1))
	if err != nil {
		return 0, err
	}
	if len(body) == 0 || len(body) > MaxStakeRPCResponseBytes {
		return 0, fmt.Errorf("response body size %d out of bounds (1..%d)", len(body), MaxStakeRPCResponseBytes)
	}

	var rpcResp ethRPCResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return 0, err
	}
	if rpcResp.Error != nil {
		return 0, fmt.Errorf("json-rpc error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	if rpcResp.Result == nil {
		return 0, errors.New("missing json-rpc result field")
	}
	return parseStakeWordWithUnit(*rpcResp.Result, o.unit, o.maxStakeBaseUnits)
}

func (o *OnChainStakeOracle) recordFailure(ctx context.Context) {
	o.rpcFailures.Add(1)
	o.meters.rpcFailures.Add(ctx, 1)
}

// EffectiveStake returns the verified on-chain stake in AI units capped to
// [0, MaxStake]. On ANY invalid/zero recipient, RPC timeout, HTTP status error,
// redirect, oversized response, malformed JSON, or non-32-byte word, it fails
// closed by returning (0.0, nil) so rewards are never inflated and submissions
// never fail due to upstream RPC outages.
func (o *OnChainStakeOracle) EffectiveStake(ctx context.Context, _, _, recipientAddr string) (float64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	addrBytes, normAddr, err := ParseEVMAddress(recipientAddr)
	if err != nil {
		o.recordFailure(ctx)
		return 0, nil
	}

	now := o.now()
	if stake, hit := o.getCached(normAddr, now); hit {
		o.cacheHits.Add(1)
		o.meters.cacheHits.Add(ctx, 1)
		return stake, nil
	}
	o.cacheMisses.Add(1)
	o.meters.cacheMisses.Add(ctx, 1)

	if ctx.Err() != nil {
		o.recordFailure(ctx)
		return 0, nil
	}

	// Singleflight deduplicates concurrent lookups for the same recipient while
	// executing HTTP I/O completely outside o.mu. A decoupled bounded RPC
	// context prevents one canceled caller from poisoning sibling waiters.
	ch := o.sf.DoChan(normAddr, func() (any, error) {
		if stake, hit := o.getCached(normAddr, o.now()); hit {
			return stake, nil
		}
		rpcCtx, cancel := context.WithTimeout(context.Background(), o.timeout)
		defer cancel()

		stake, rpcErr := o.fetchOnChainStake(rpcCtx, addrBytes)
		if rpcErr != nil {
			o.recordFailure(rpcCtx)
			return float64(0), rpcErr
		}
		o.putCached(normAddr, stake, o.now())
		return stake, nil
	})

	select {
	case <-ctx.Done():
		o.recordFailure(ctx)
		return 0, nil
	case res := <-ch:
		if res.Err != nil {
			return 0, nil
		}
		stake, _ := res.Val.(float64)
		return EffectiveStake(stake), nil
	}
}
