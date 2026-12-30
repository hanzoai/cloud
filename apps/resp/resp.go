// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package resp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	luxlog "lux.network/log"
	zaplib "lux.network/zap"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/sdk/zt"
)

// DefaultPort is the canonical RESP2/RESP3 Wire port registered in manifest.Apps.
const DefaultPort = 6379

// DefaultEndpoints are the canonical hanzod ZapDB Pure-PQ ZAP (:9182) endpoints.
var DefaultEndpoints = []string{
	"dgx.zt:9182",
	"evo.zt:9182",
	"van.zt:9182",
}

// Canonical ZapDB binary ZAP opcodes (0x60-0x6C) matching hanzod :9182.
const (
	OpKVGet       uint16 = 0x60
	OpKVSet       uint16 = 0x61
	OpKVDel       uint16 = 0x62
	OpKVIncrBy    uint16 = 0x63
	OpKVExpireTTL uint16 = 0x64
	OpKVMGetMSet  uint16 = 0x65
	OpKVScan      uint16 = 0x66
	OpKVCAS       uint16 = 0x67
	OpKVHash      uint16 = 0x68
	OpKVList      uint16 = 0x69
	OpKVSetOps    uint16 = 0x6A
	OpKVZSet      uint16 = 0x6B
	OpKVPubSub    uint16 = 0x6C
)

// Common response status byte values for opcodes 0x60-0x6C.
const (
	StatusOK              uint8 = 0
	StatusNotFound        uint8 = 1
	StatusConditionNotMet uint8 = 1
	StatusMismatch        uint8 = 1
	StatusErr             uint8 = 2
)

// Set bitflags for KV_SET (0x61).
const (
	SetFlagNX uint8 = 1 << 0
	SetFlagXX uint8 = 1 << 1
)

// Sub-opcodes for multi-operation ZapDB opcodes.
const (
	SubExpirePExpire uint8 = 0
	SubExpirePTTL    uint8 = 1
	SubExpireExists  uint8 = 2

	SubMGet uint8 = 0
	SubMSet uint8 = 1

	SubHashGet    uint8 = 0
	SubHashSet    uint8 = 1
	SubHashDel    uint8 = 2
	SubHashGetAll uint8 = 3

	SubListLPush  uint8 = 0
	SubListRPush  uint8 = 1
	SubListLPop   uint8 = 2
	SubListRPop   uint8 = 3
	SubListLRange uint8 = 4
	SubListLLen   uint8 = 5

	SubSetAdd      uint8 = 0
	SubSetRem      uint8 = 1
	SubSetMembers  uint8 = 2
	SubSetIsMember uint8 = 3

	SubZSetAdd          uint8 = 0
	SubZSetRem          uint8 = 1
	SubZSetRangeByScore uint8 = 2
	SubZSetCard         uint8 = 3

	SubPubSubPublish     uint8 = 0
	SubPubSubSubscribe   uint8 = 1
	SubPubSubUnsubscribe uint8 = 2
)

const (
	// MaxFrameBytes matches hanzod ZAP_MAX_FRAME_SIZE (64 MiB).
	MaxFrameBytes = 64 * 1024 * 1024

	zapPayloadField = 0
	zapObjectSize   = 8

	defaultPoolSize    = 4
	defaultDialTimeout = 3 * time.Second
	defaultRPCTimeout  = 5 * time.Second
	defaultMaxConns    = 4096
	maxBulkBytes       = 64 * 1024 * 1024
	maxArrayLen        = 1024 * 1024
	maxLineBytes       = 64 * 1024
	maxNestDepth       = 64
)

// Sentinel errors returned by the RESP adapter and ZapDB wire client.
var (
	ErrPurePQRequired   = errors.New("resp: pure post-quantum mTLS 1.3 required (fail-closed)")
	ErrClosed           = errors.New("resp: client closed")
	ErrTruncated        = errors.New("resp: truncated ZAP wire frame")
	ErrTooLarge         = errors.New("resp: wire frame or field exceeds limit")
	ErrBackend          = errors.New("resp: backend error")
	ErrNotInteger       = errors.New("resp: value is not an integer or out of range")
	ErrAuthFailed       = errors.New("WRONGPASS invalid username-password pair or user is disabled")
	ErrInvalidNamespace = errors.New("ERR namespace must be formatted as <org>/<project>")
)

// running holds the active server and backend so Shutdown can stop them cleanly.
var (
	runMu      sync.Mutex
	runningSrv *Server
	runningKV  Backend
	runningEnd context.CancelFunc
)

// Use connects the stateless RESP2/RESP3 adapter to hanzod ZapDB (:9182) over
// Pure-PQ mTLS 1.3 and serves the Wire listener (zip socket + ".wire" under the
// host, or TCP :6379 standalone).
func Use(_ cloud.Router, _ cloud.Deps) error {
	log := luxlog.Default().New("subsystem", "resp")

	endpoints := splitCSV(env.Or("CLOUD_RESP_ZAP_ENDPOINTS", strings.Join(DefaultEndpoints, ",")))
	if len(endpoints) == 0 {
		endpoints = append([]string(nil), DefaultEndpoints...)
	}

	zapTLS, err := zt.LoadPurePQClientTLS(
		env.Or("CLOUD_RESP_ZAP_CA", ""),
		env.Or("CLOUD_RESP_ZAP_CERT", ""),
		env.Or("CLOUD_RESP_ZAP_KEY", ""),
		env.Or("CLOUD_RESP_ZAP_SERVER_NAME", ""),
	)
	if err != nil {
		return fmt.Errorf("resp.Use: load Pure-PQ ZAP TLS (fail-closed): %w", err)
	}

	hostName, _ := os.Hostname()
	if hostName == "" {
		hostName = "cloud"
	}
	clientID := env.Or("CLOUD_RESP_CLIENT_ID", "cloud-resp-"+hostName)
	poolSize := env.Int("CLOUD_RESP_ZAP_POOL_SIZE", defaultPoolSize)

	backend, err := NewZAPKVClient(ZAPKVConfig{
		Endpoints:   endpoints,
		ClientID:    clientID,
		TLSConfig:   zapTLS,
		PoolSize:    poolSize,
		DialTimeout: defaultDialTimeout,
		RPCTimeout:  defaultRPCTimeout,
		Logger:      log,
	})
	if err != nil {
		return fmt.Errorf("resp.Use: init zapkv client: %w", err)
	}

	var clientTLS *zt.PQTLS
	tlsCert := env.Or("CLOUD_RESP_TLS_CERT", "")
	tlsKey := env.Or("CLOUD_RESP_TLS_KEY", "")
	if tlsCert != "" || tlsKey != "" {
		requireCert := strings.EqualFold(env.Or("CLOUD_RESP_TLS_REQUIRE_CLIENT", "false"), "true")
		clientTLS, err = zt.LoadPurePQServerTLS(env.Or("CLOUD_RESP_TLS_CA", ""), tlsCert, tlsKey, requireCert)
		if err != nil {
			_ = backend.Close()
			return fmt.Errorf("resp.Use: load client Pure-PQ TLS: %w", err)
		}
	}

	var authChain ChainedAuthenticator
	if rawStatic := env.Or("CLOUD_RESP_STATIC_TOKENS", ""); rawStatic != "" {
		creds, err := parseStaticTokens(rawStatic)
		if err != nil {
			_ = backend.Close()
			return fmt.Errorf("resp.Use: CLOUD_RESP_STATIC_TOKENS: %w", err)
		}
		sa, err := NewStaticAuthenticator(creds)
		if err != nil {
			_ = backend.Close()
			return fmt.Errorf("resp.Use: static auth: %w", err)
		}
		authChain = append(authChain, sa)
	}
	if iamURL := env.Or("CLOUD_RESP_IAM_URL", "https://hanzo.id"); iamURL != "" {
		authChain = append(authChain, NewIAMAuthenticator(iamURL, 3*time.Second, 30*time.Second))
	}

	srv, err := NewServer(ServerConfig{
		TLSConfig:    clientTLS,
		Backend:      backend,
		Auth:         authChain,
		ReadTimeout:  5 * time.Minute,
		WriteTimeout: 30 * time.Second,
		MaxConns:     env.Int("CLOUD_RESP_MAX_CONNS", defaultMaxConns),
		Logger:       log,
	})
	if err != nil {
		_ = backend.Close()
		return fmt.Errorf("resp.Use: init server: %w", err)
	}

	ln, where, err := plane.ListenWire("resp", DefaultPort)
	if err != nil {
		_ = backend.Close()
		return fmt.Errorf("resp.Use: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runMu.Lock()
	runningSrv = srv
	runningKV = backend
	runningEnd = cancel
	runMu.Unlock()

	go func() {
		if err := srv.Serve(ctx, ln); err != nil {
			readiness.Degraded("resp", err)
			log.Error("resp server accept loop exited", "err", err)
		}
	}()

	log.Info("resp adaptor serving",
		"listen", where,
		"port", plane.WirePort("resp", DefaultPort),
		"zap_endpoints", strings.Join(endpoints, ","),
	)
	return nil
}

// Shutdown stops the embedded RESP server and closes pooled Pure-PQ ZAP
// connections cleanly. Idempotent.
func Shutdown(_ context.Context) error {
	runMu.Lock()
	srv := runningSrv
	kv := runningKV
	cancel := runningEnd
	runningSrv = nil
	runningKV = nil
	runningEnd = nil
	runMu.Unlock()

	if cancel != nil {
		cancel()
	}
	var errs []error
	if srv != nil {
		if err := srv.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if kv != nil {
		if err := kv.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func splitCSV(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseStaticTokens(raw string) (map[string]string, error) {
	creds := make(map[string]string)
	for _, entry := range splitCSV(raw) {
		ns, tok, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, errors.New("invalid entry (want <org>/<project>=<token>)")
		}
		creds[strings.TrimSpace(ns)] = strings.TrimSpace(tok)
	}
	return creds, nil
}

// ---- Backend Contract (ZapDB 0x60-0x6C) ----

// KVItem represents one key/value entry for MSET.
type KVItem struct {
	Key   string
	Value []byte
}

// MGetItem represents one result slot in an MGET reply.
type MGetItem struct {
	Found bool
	Value []byte
}

// HashField represents one field/value pair in a hash.
type HashField struct {
	Field string
	Value []byte
}

// ZMember represents one scored member in a sorted set.
type ZMember struct {
	Score  float64
	Member []byte
}

// ZRangeOpts specifies bounds and pagination for ZRANGEBYSCORE.
type ZRangeOpts struct {
	Min     float64
	Max     float64
	MinExcl bool
	MaxExcl bool
	Offset  uint32
	Limit   uint32
}

// PubSubMessage represents one message published or pushed on a channel.
type PubSubMessage struct {
	Namespace string
	Channel   string
	Payload   []byte
}

// Subscription receives Pub/Sub messages for one (namespace, channel) pair.
type Subscription struct {
	Namespace string
	Channel   string
	Messages  <-chan PubSubMessage
	cancel    func()
}

// Close cancels the subscription and releases associated resources.
func (s *Subscription) Close() {
	if s != nil && s.cancel != nil {
		s.cancel()
	}
}

// Backend defines the canonical multi-tenant ZapDB KV surface (opcodes 0x60-0x6C).
// Every call carries an explicit tenant namespace ("<org>/<project>").
type Backend interface {
	Get(ctx context.Context, ns, key string) ([]byte, bool, error)
	Set(ctx context.Context, ns, key string, val []byte, ttlMs uint64, flags uint8) (bool, error)
	Del(ctx context.Context, ns string, keys []string) (uint32, error)
	IncrBy(ctx context.Context, ns, key string, delta int64) (int64, error)
	PExpire(ctx context.Context, ns, key string, ttlMs uint64) (bool, error)
	PTTL(ctx context.Context, ns, key string) (int64, error)
	Exists(ctx context.Context, ns, key string) (bool, error)
	MGet(ctx context.Context, ns string, keys []string) ([]MGetItem, error)
	MSet(ctx context.Context, ns string, items []KVItem) error
	Scan(ctx context.Context, ns, prefix, cursor string, limit uint32) (string, []string, error)
	CAS(ctx context.Context, ns, key string, hasExpected bool, expected, newVal []byte, ttlMs uint64) (bool, error)
	HGet(ctx context.Context, ns, key, field string) ([]byte, bool, error)
	HSet(ctx context.Context, ns, key string, fields []HashField) (uint32, error)
	HDel(ctx context.Context, ns, key string, fields []string) (uint32, error)
	HGetAll(ctx context.Context, ns, key string) ([]HashField, error)
	LPush(ctx context.Context, ns, key string, elems [][]byte) (uint32, error)
	RPush(ctx context.Context, ns, key string, elems [][]byte) (uint32, error)
	LPop(ctx context.Context, ns, key string, count uint32) ([][]byte, error)
	RPop(ctx context.Context, ns, key string, count uint32) ([][]byte, error)
	LRange(ctx context.Context, ns, key string, start, stop int64) ([][]byte, error)
	LLen(ctx context.Context, ns, key string) (uint64, error)
	SAdd(ctx context.Context, ns, key string, members [][]byte) (uint32, error)
	SRem(ctx context.Context, ns, key string, members [][]byte) (uint32, error)
	SMembers(ctx context.Context, ns, key string) ([][]byte, error)
	SIsMember(ctx context.Context, ns, key string, member []byte) (bool, error)
	ZAdd(ctx context.Context, ns, key string, members []ZMember) (uint32, error)
	ZRem(ctx context.Context, ns, key string, members [][]byte) (uint32, error)
	ZRangeByScore(ctx context.Context, ns, key string, opts ZRangeOpts) ([]ZMember, error)
	ZCard(ctx context.Context, ns, key string) (uint64, error)
	Publish(ctx context.Context, ns, channel string, msg []byte) (uint32, error)
	Subscribe(ctx context.Context, ns, channel string) (*Subscription, error)
	Close() error
}

// ---- Canonical ZapDB Binary Codecs & lux.network/zap v2 Framing ----

// EncodeZAPFrame wraps payload bytes in a canonical lux.network/zap Version2
// frame with opcode in flags (op << 8) and root object field 0 = payload.
func EncodeZAPFrame(op uint16, payload []byte) ([]byte, error) {
	if len(payload) > MaxFrameBytes {
		return nil, fmt.Errorf("%w: payload %d > %d", ErrTooLarge, len(payload), MaxFrameBytes)
	}
	b := zaplib.GetBuilder()
	ob := b.StartObject(zapObjectSize)
	if len(payload) > 0 {
		ob.SetBytes(zapPayloadField, payload)
	}
	ob.FinishAsRoot()
	frame := b.FinishWithFlags(op << 8)
	owned := make([]byte, len(frame))
	copy(owned, frame)
	zaplib.PutBuilder(b)
	return owned, nil
}

// DecodeZAPFrame validates a lux.network/zap Version2 frame and returns its
// opcode (flags >> 8) and a caller-owned copy of the payload bytes.
func DecodeZAPFrame(raw []byte) (uint16, []byte, error) {
	msg, err := zaplib.Parse(raw)
	if err != nil {
		return 0, nil, err
	}
	if msg.Version() != zaplib.Version2 {
		return 0, nil, fmt.Errorf("resp: unsupported ZAP wire version %d", msg.Version())
	}
	op := msg.Flags() >> 8
	payload := msg.Root().Bytes(zapPayloadField)
	if len(payload) == 0 {
		return op, nil, nil
	}
	out := make([]byte, len(payload))
	copy(out, payload)
	return op, out, nil
}

// WriteZAPFrame writes a 4-byte LE length-prefixed frame matching hanzod :9182.
func WriteZAPFrame(w io.Writer, data []byte) error {
	if len(data) > MaxFrameBytes {
		return fmt.Errorf("%w: frame %d > %d", ErrTooLarge, len(data), MaxFrameBytes)
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(data)))
	if len(data) <= 64*1024 {
		buf := make([]byte, 4+len(data))
		copy(buf[0:4], hdr[:])
		copy(buf[4:], data)
		_, err := w.Write(buf)
		return err
	}
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

// ReadZAPFrame reads a 4-byte LE length-prefixed frame from r.
func ReadZAPFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n > MaxFrameBytes {
		return nil, fmt.Errorf("%w: frame length %d > %d", ErrTooLarge, n, MaxFrameBytes)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

type binWriter struct{ b []byte }

func newBinWriter(capHint int) binWriter { return binWriter{b: make([]byte, 0, capHint)} }
func (w *binWriter) u8(v uint8)          { w.b = append(w.b, v) }
func (w *binWriter) u16(v uint16)        { w.b = binary.LittleEndian.AppendUint16(w.b, v) }
func (w *binWriter) u32(v uint32)        { w.b = binary.LittleEndian.AppendUint32(w.b, v) }
func (w *binWriter) u64(v uint64)        { w.b = binary.LittleEndian.AppendUint64(w.b, v) }
func (w *binWriter) i64(v int64)         { w.u64(uint64(v)) }
func (w *binWriter) f64(v float64)       { w.u64(math.Float64bits(v)) }

func (w *binWriter) str16(s string) error {
	if len(s) > math.MaxUint16 {
		return fmt.Errorf("%w: u16 string length %d", ErrTooLarge, len(s))
	}
	w.u16(uint16(len(s)))
	w.b = append(w.b, s...)
	return nil
}

func (w *binWriter) bytes32(p []byte) error {
	if len(p) > MaxFrameBytes {
		return fmt.Errorf("%w: u32 bytes length %d", ErrTooLarge, len(p))
	}
	w.u32(uint32(len(p)))
	w.b = append(w.b, p...)
	return nil
}

type binReader struct {
	b   []byte
	off int
}

func (r *binReader) rem() int { return len(r.b) - r.off }

func (r *binReader) u8() (uint8, error) {
	if r.rem() < 1 {
		return 0, ErrTruncated
	}
	v := r.b[r.off]
	r.off++
	return v, nil
}

func (r *binReader) u16() (uint16, error) {
	if r.rem() < 2 {
		return 0, ErrTruncated
	}
	v := binary.LittleEndian.Uint16(r.b[r.off : r.off+2])
	r.off += 2
	return v, nil
}

func (r *binReader) u32() (uint32, error) {
	if r.rem() < 4 {
		return 0, ErrTruncated
	}
	v := binary.LittleEndian.Uint32(r.b[r.off : r.off+4])
	r.off += 4
	return v, nil
}

func (r *binReader) u64() (uint64, error) {
	if r.rem() < 8 {
		return 0, ErrTruncated
	}
	v := binary.LittleEndian.Uint64(r.b[r.off : r.off+8])
	r.off += 8
	return v, nil
}

func (r *binReader) i64() (int64, error) {
	v, err := r.u64()
	return int64(v), err
}

func (r *binReader) f64() (float64, error) {
	v, err := r.u64()
	return math.Float64frombits(v), err
}

func (r *binReader) str16() (string, error) {
	n, err := r.u16()
	if err != nil {
		return "", err
	}
	if r.rem() < int(n) {
		return "", ErrTruncated
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	return s, nil
}

func (r *binReader) bytes32() ([]byte, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	if n > MaxFrameBytes || r.rem() < int(n) {
		return nil, ErrTruncated
	}
	out := make([]byte, n)
	copy(out, r.b[r.off:r.off+int(n)])
	r.off += int(n)
	return out, nil
}

func checkStatus(st uint8) error {
	if st == StatusOK {
		return nil
	}
	return fmt.Errorf("%w: status=%d", ErrBackend, st)
}

// EncodeKVGetReq encodes 0x60 KV_GET: [ns:str16][key:str16].
func EncodeKVGetReq(ns, key string) ([]byte, error) {
	w := newBinWriter(4 + len(ns) + len(key))
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	return w.b, nil
}

// DecodeKVGetResp decodes 0x60 KV_GET reply: [status:u8][val:bytes32?].
func DecodeKVGetResp(b []byte) ([]byte, bool, error) {
	r := binReader{b: b}
	st, err := r.u8()
	if err != nil {
		return nil, false, err
	}
	if st == StatusNotFound {
		return nil, false, nil
	}
	if err := checkStatus(st); err != nil {
		return nil, false, err
	}
	val, err := r.bytes32()
	if err != nil {
		return nil, false, err
	}
	return val, true, nil
}

// EncodeKVSetReq encodes 0x61 KV_SET: [ns][key][ttl_ms:u64][flags:u8][val:bytes32].
func EncodeKVSetReq(ns, key string, val []byte, ttlMs uint64, flags uint8) ([]byte, error) {
	w := newBinWriter(17 + len(ns) + len(key) + len(val))
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	w.u64(ttlMs)
	w.u8(flags)
	if err := w.bytes32(val); err != nil {
		return nil, err
	}
	return w.b, nil
}

// DecodeKVSetResp decodes 0x61 KV_SET reply: [status:u8].
func DecodeKVSetResp(b []byte) (bool, error) {
	r := binReader{b: b}
	st, err := r.u8()
	if err != nil {
		return false, err
	}
	if st == StatusConditionNotMet {
		return false, nil
	}
	if err := checkStatus(st); err != nil {
		return false, err
	}
	return true, nil
}

// EncodeKVDelReq encodes 0x62 KV_DEL: [ns][count:u16][key]...
func EncodeKVDelReq(ns string, keys []string) ([]byte, error) {
	if len(keys) > math.MaxUint16 {
		return nil, fmt.Errorf("%w: too many keys %d", ErrTooLarge, len(keys))
	}
	w := newBinWriter(4 + len(ns) + len(keys)*16)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	w.u16(uint16(len(keys)))
	for _, k := range keys {
		if err := w.str16(k); err != nil {
			return nil, err
		}
	}
	return w.b, nil
}

// DecodeKVDelResp decodes 0x62 KV_DEL reply: [status:u8][deleted:u32].
func DecodeKVDelResp(b []byte) (uint32, error) {
	r := binReader{b: b}
	st, err := r.u8()
	if err != nil {
		return 0, err
	}
	if err := checkStatus(st); err != nil {
		return 0, err
	}
	return r.u32()
}

// EncodeKVIncrByReq encodes 0x63 KV_INCRBY: [ns][key][delta:i64].
func EncodeKVIncrByReq(ns, key string, delta int64) ([]byte, error) {
	w := newBinWriter(12 + len(ns) + len(key))
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	w.i64(delta)
	return w.b, nil
}

// DecodeKVIncrByResp decodes 0x63 KV_INCRBY reply: [status:u8][new_val:i64].
func DecodeKVIncrByResp(b []byte) (int64, error) {
	r := binReader{b: b}
	st, err := r.u8()
	if err != nil {
		return 0, err
	}
	if err := checkStatus(st); err != nil {
		return 0, err
	}
	return r.i64()
}

// EncodeKVExpireTTLReq encodes 0x64 KV_EXPIRE_TTL: [subop:u8][ns][key][ttl_ms:u64].
func EncodeKVExpireTTLReq(subop uint8, ns, key string, ttlMs uint64) ([]byte, error) {
	w := newBinWriter(13 + len(ns) + len(key))
	w.u8(subop)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	w.u64(ttlMs)
	return w.b, nil
}

// DecodeKVExpireTTLResp decodes 0x64 KV_EXPIRE_TTL reply: [status:u8][result:i64].
func DecodeKVExpireTTLResp(b []byte) (int64, error) {
	r := binReader{b: b}
	st, err := r.u8()
	if err != nil {
		return 0, err
	}
	if err := checkStatus(st); err != nil {
		return 0, err
	}
	return r.i64()
}

// EncodeKVMGetReq encodes 0x65 MGET: [SubMGet][ns][count:u16][key]...
func EncodeKVMGetReq(ns string, keys []string) ([]byte, error) {
	if len(keys) > math.MaxUint16 {
		return nil, fmt.Errorf("%w: too many keys %d", ErrTooLarge, len(keys))
	}
	w := newBinWriter(5 + len(ns) + len(keys)*16)
	w.u8(SubMGet)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	w.u16(uint16(len(keys)))
	for _, k := range keys {
		if err := w.str16(k); err != nil {
			return nil, err
		}
	}
	return w.b, nil
}

// DecodeKVMGetResp decodes 0x65 MGET reply: [status:u8][count:u16]([found:u8][val:bytes32?])...
func DecodeKVMGetResp(b []byte) ([]MGetItem, error) {
	r := binReader{b: b}
	st, err := r.u8()
	if err != nil {
		return nil, err
	}
	if err := checkStatus(st); err != nil {
		return nil, err
	}
	count, err := r.u16()
	if err != nil {
		return nil, err
	}
	items := make([]MGetItem, count)
	for i := range int(count) {
		found, err := r.u8()
		if err != nil {
			return nil, err
		}
		if found != 0 {
			val, err := r.bytes32()
			if err != nil {
				return nil, err
			}
			items[i] = MGetItem{Found: true, Value: val}
		}
	}
	return items, nil
}

// EncodeKVMSetReq encodes 0x65 MSET: [SubMSet][ns][count:u16]([key][val])...
func EncodeKVMSetReq(ns string, items []KVItem) ([]byte, error) {
	if len(items) > math.MaxUint16 {
		return nil, fmt.Errorf("%w: too many items %d", ErrTooLarge, len(items))
	}
	w := newBinWriter(5 + len(ns) + len(items)*32)
	w.u8(SubMSet)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	w.u16(uint16(len(items)))
	for _, it := range items {
		if err := w.str16(it.Key); err != nil {
			return nil, err
		}
		if err := w.bytes32(it.Value); err != nil {
			return nil, err
		}
	}
	return w.b, nil
}

// EncodeKVScanReq encodes 0x66 KV_SCAN: [ns][prefix][cursor][limit:u32].
func EncodeKVScanReq(ns, prefix, cursor string, limit uint32) ([]byte, error) {
	w := newBinWriter(10 + len(ns) + len(prefix) + len(cursor))
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(prefix); err != nil {
		return nil, err
	}
	if err := w.str16(cursor); err != nil {
		return nil, err
	}
	w.u32(limit)
	return w.b, nil
}

// DecodeKVScanResp decodes 0x66 KV_SCAN reply: [status:u8][next_cursor][count:u32][key]...
func DecodeKVScanResp(b []byte) (string, []string, error) {
	r := binReader{b: b}
	st, err := r.u8()
	if err != nil {
		return "", nil, err
	}
	if err := checkStatus(st); err != nil {
		return "", nil, err
	}
	nextCursor, err := r.str16()
	if err != nil {
		return "", nil, err
	}
	count, err := r.u32()
	if err != nil {
		return "", nil, err
	}
	if count > maxArrayLen {
		return "", nil, ErrTooLarge
	}
	keys := make([]string, count)
	for i := range int(count) {
		k, err := r.str16()
		if err != nil {
			return "", nil, err
		}
		keys[i] = k
	}
	return nextCursor, keys, nil
}

// EncodeKVCASReq encodes 0x67 KV_CAS: [ns][key][has_exp:u8][exp][new][ttl_ms:u64].
func EncodeKVCASReq(ns, key string, hasExpected bool, expected, newVal []byte, ttlMs uint64) ([]byte, error) {
	w := newBinWriter(21 + len(ns) + len(key) + len(expected) + len(newVal))
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	if hasExpected {
		w.u8(1)
		if err := w.bytes32(expected); err != nil {
			return nil, err
		}
	} else {
		w.u8(0)
	}
	if err := w.bytes32(newVal); err != nil {
		return nil, err
	}
	w.u64(ttlMs)
	return w.b, nil
}

// DecodePubSubPush decodes an unsolicited 0x6C push payload.
func DecodePubSubPush(b []byte) (uint8, PubSubMessage, error) {
	r := binReader{b: b}
	subop, err := r.u8()
	if err != nil {
		return 0, PubSubMessage{}, err
	}
	ns, err := r.str16()
	if err != nil {
		return 0, PubSubMessage{}, err
	}
	ch, err := r.str16()
	if err != nil {
		return 0, PubSubMessage{}, err
	}
	msg, err := r.bytes32()
	if err != nil {
		return 0, PubSubMessage{}, err
	}
	return subop, PubSubMessage{Namespace: ns, Channel: ch, Payload: msg}, nil
}

// ---- Pooled Pure-PQ ZAP Client (:9182, 0x60-0x6C) ----

// ZAPKVConfig configures a pooled Pure-PQ mTLS 1.3 ZAP client to hanzod :9182.
type ZAPKVConfig struct {
	Endpoints   []string
	ClientID    string
	TLSConfig   *zt.PQTLS
	PoolSize    int
	DialTimeout time.Duration
	RPCTimeout  time.Duration
	Logger      luxlog.Logger
}

type subKey struct {
	ns string
	ch string
}

var _ Backend = (*ZAPKVClient)(nil)

// ZAPKVClient is a pooled, round-robin failover Pure-PQ mTLS 1.3 ZAP client
// speaking canonical ZapDB opcodes 0x60-0x6C to hanzod :9182.
type ZAPKVClient struct {
	endpoints   []string
	clientID    string
	tlsCfg      *zt.PQTLS
	poolSize    int
	dialTimeout time.Duration
	rpcTimeout  time.Duration
	log         luxlog.Logger

	mu      sync.Mutex
	pools   [][]*peerConn
	rr      atomic.Uint64
	closed  atomic.Bool
	subsMu  sync.RWMutex
	subs    map[subKey]map[uint64]chan PubSubMessage
	nextSub atomic.Uint64
}

// NewZAPKVClient constructs a fail-closed Pure-PQ mTLS 1.3 ZAP client.
func NewZAPKVClient(cfg ZAPKVConfig) (*ZAPKVClient, error) {
	if cfg.TLSConfig == nil {
		return nil, ErrPurePQRequired
	}
	endpoints := cfg.Endpoints
	if len(endpoints) == 0 {
		endpoints = append([]string(nil), DefaultEndpoints...)
	}
	poolSize := cfg.PoolSize
	if poolSize <= 0 {
		poolSize = defaultPoolSize
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	rpcTimeout := cfg.RPCTimeout
	if rpcTimeout <= 0 {
		rpcTimeout = defaultRPCTimeout
	}
	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		clientID = fmt.Sprintf("cloud-resp-%d", time.Now().UnixNano())
	}
	log := cfg.Logger
	if log == nil {
		log = luxlog.Default().New("subsystem", "resp")
	}

	pools := make([][]*peerConn, len(endpoints))
	for i := range pools {
		pools[i] = make([]*peerConn, poolSize)
	}
	return &ZAPKVClient{
		endpoints:   append([]string(nil), endpoints...),
		clientID:    clientID,
		tlsCfg:      zt.PurePQTLSConfig(cfg.TLSConfig),
		poolSize:    poolSize,
		dialTimeout: dialTimeout,
		rpcTimeout:  rpcTimeout,
		log:         log,
		pools:       pools,
		subs:        make(map[subKey]map[uint64]chan PubSubMessage),
	}, nil
}

// Close closes all pooled Pure-PQ ZAP connections and subscriptions.
func (c *ZAPKVClient) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	c.mu.Lock()
	for i := range c.pools {
		for j, pc := range c.pools[i] {
			if pc != nil {
				pc.close()
				c.pools[i][j] = nil
			}
		}
	}
	c.mu.Unlock()

	c.subsMu.Lock()
	for k, group := range c.subs {
		for id, ch := range group {
			close(ch)
			delete(group, id)
		}
		delete(c.subs, k)
	}
	c.subsMu.Unlock()
	return nil
}

type peerConn struct {
	addr    string
	conn    net.Conn
	peerID  string
	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[uint32]chan rpcReply
	nextReq atomic.Uint32
	closed  atomic.Bool
	done    chan struct{}
	onPush  func(PubSubMessage)
}

type rpcReply struct {
	op      uint16
	payload []byte
	err     error
}

func (c *ZAPKVClient) dialPeer(ctx context.Context, addr string) (*peerConn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, c.dialTimeout)
	defer cancel()

	conn, err := zt.DialPurePQTLS(dialCtx, addr, c.tlsCfg)
	if err != nil {
		return nil, fmt.Errorf("resp zapkv: dial %s: %w", addr, err)
	}

	_ = conn.SetDeadline(time.Now().Add(c.dialTimeout))
	if err := WriteZAPFrame(conn, zaplib.EncodeNodeIDHandshake(c.clientID)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("resp zapkv: write handshake to %s: %w", addr, err)
	}
	hsRaw, err := ReadZAPFrame(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("resp zapkv: read handshake from %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Time{})
	peerID, ok := zaplib.DecodeNodeIDHandshake(hsRaw)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("resp zapkv: invalid NodeID handshake from %s", addr)
	}

	pc := &peerConn{
		addr:    addr,
		conn:    conn,
		peerID:  peerID,
		pending: make(map[uint32]chan rpcReply, 64),
		done:    make(chan struct{}),
		onPush:  c.dispatchPush,
	}
	go pc.readLoop()
	return pc, nil
}

func (p *peerConn) isClosed() bool { return p.closed.Load() }

func (p *peerConn) close() {
	if !p.closed.CompareAndSwap(false, true) {
		return
	}
	_ = p.conn.Close()
	close(p.done)
	p.failPending(ErrClosed)
}

func (p *peerConn) failPending(err error) {
	p.pendMu.Lock()
	for id, ch := range p.pending {
		select {
		case ch <- rpcReply{err: err}:
		default:
		}
		delete(p.pending, id)
	}
	p.pendMu.Unlock()
}

func (p *peerConn) readLoop() {
	defer p.close()
	for {
		raw, err := ReadZAPFrame(p.conn)
		if err != nil {
			if !p.isClosed() && !errors.Is(err, io.EOF) {
				p.failPending(err)
			}
			return
		}
		if reqID, flag, body, ok := zaplib.UnwrapCorrelated(raw); ok && flag == zaplib.ReqFlagResp {
			op, payload, decErr := DecodeZAPFrame(body)
			p.pendMu.Lock()
			ch, found := p.pending[reqID]
			if found {
				delete(p.pending, reqID)
			}
			p.pendMu.Unlock()
			if found {
				ch <- rpcReply{op: op, payload: payload, err: decErr}
			}
			continue
		}
		op, payload, err := DecodeZAPFrame(raw)
		if err != nil {
			continue
		}
		if op == OpKVPubSub && p.onPush != nil {
			if subop, msg, err := DecodePubSubPush(payload); err == nil && subop == SubPubSubPublish {
				p.onPush(msg)
			}
		}
	}
}

func (p *peerConn) call(ctx context.Context, op uint16, reqPayload []byte) ([]byte, error) {
	if p.isClosed() {
		return nil, ErrClosed
	}
	zapFrame, err := EncodeZAPFrame(op, reqPayload)
	if err != nil {
		return nil, err
	}
	reqID := p.nextReq.Add(1)
	wire := zaplib.WrapCorrelated(reqID, zaplib.ReqFlagReq, zapFrame)

	ch := make(chan rpcReply, 1)
	p.pendMu.Lock()
	if p.isClosed() {
		p.pendMu.Unlock()
		return nil, ErrClosed
	}
	p.pending[reqID] = ch
	p.pendMu.Unlock()

	p.writeMu.Lock()
	writeErr := WriteZAPFrame(p.conn, wire)
	p.writeMu.Unlock()
	if writeErr != nil {
		p.pendMu.Lock()
		delete(p.pending, reqID)
		p.pendMu.Unlock()
		p.close()
		return nil, writeErr
	}

	select {
	case rep := <-ch:
		if rep.err != nil {
			return nil, rep.err
		}
		return rep.payload, nil
	case <-p.done:
		return nil, ErrClosed
	case <-ctx.Done():
		p.pendMu.Lock()
		delete(p.pending, reqID)
		p.pendMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *ZAPKVClient) getConn(ctx context.Context, epIdx, slot int) (*peerConn, error) {
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	pc := c.pools[epIdx][slot]
	c.mu.Unlock()
	if pc != nil && !pc.isClosed() {
		return pc, nil
	}
	dialed, err := c.dialPeer(ctx, c.endpoints[epIdx])
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		dialed.close()
		return nil, ErrClosed
	}
	if prev := c.pools[epIdx][slot]; prev != nil && !prev.isClosed() {
		c.mu.Unlock()
		dialed.close()
		return prev, nil
	}
	c.pools[epIdx][slot] = dialed
	c.mu.Unlock()
	return dialed, nil
}

func (c *ZAPKVClient) dropConn(epIdx, slot int, pc *peerConn) {
	c.mu.Lock()
	if c.pools[epIdx][slot] == pc {
		c.pools[epIdx][slot] = nil
	}
	c.mu.Unlock()
	if pc != nil {
		pc.close()
	}
}

func (c *ZAPKVClient) call(ctx context.Context, op uint16, payload []byte) ([]byte, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && c.rpcTimeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, c.rpcTimeout)
		defer cancel()
	}
	n := len(c.endpoints)
	start := int(c.rr.Add(1)-1) % n
	slot := int(c.rr.Load()) % c.poolSize
	var lastErr error
	for attempt := range n {
		epIdx := (start + attempt) % n
		pc, err := c.getConn(callCtx, epIdx, slot)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := pc.call(callCtx, op, payload)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		c.dropConn(epIdx, slot, pc)
		if callCtx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func (c *ZAPKVClient) dispatchPush(msg PubSubMessage) {
	c.subsMu.RLock()
	group := c.subs[subKey{ns: msg.Namespace, ch: msg.Channel}]
	for _, ch := range group {
		select {
		case ch <- msg:
		default:
		}
	}
	c.subsMu.RUnlock()
}

func (c *ZAPKVClient) Get(ctx context.Context, ns, key string) ([]byte, bool, error) {
	req, err := EncodeKVGetReq(ns, key)
	if err != nil {
		return nil, false, err
	}
	rep, err := c.call(ctx, OpKVGet, req)
	if err != nil {
		return nil, false, err
	}
	return DecodeKVGetResp(rep)
}

func (c *ZAPKVClient) Set(ctx context.Context, ns, key string, val []byte, ttlMs uint64, flags uint8) (bool, error) {
	req, err := EncodeKVSetReq(ns, key, val, ttlMs, flags)
	if err != nil {
		return false, err
	}
	rep, err := c.call(ctx, OpKVSet, req)
	if err != nil {
		return false, err
	}
	return DecodeKVSetResp(rep)
}

func (c *ZAPKVClient) Del(ctx context.Context, ns string, keys []string) (uint32, error) {
	req, err := EncodeKVDelReq(ns, keys)
	if err != nil {
		return 0, err
	}
	rep, err := c.call(ctx, OpKVDel, req)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) IncrBy(ctx context.Context, ns, key string, delta int64) (int64, error) {
	req, err := EncodeKVIncrByReq(ns, key, delta)
	if err != nil {
		return 0, err
	}
	rep, err := c.call(ctx, OpKVIncrBy, req)
	if err != nil {
		return 0, err
	}
	return DecodeKVIncrByResp(rep)
}

func (c *ZAPKVClient) PExpire(ctx context.Context, ns, key string, ttlMs uint64) (bool, error) {
	req, err := EncodeKVExpireTTLReq(SubExpirePExpire, ns, key, ttlMs)
	if err != nil {
		return false, err
	}
	rep, err := c.call(ctx, OpKVExpireTTL, req)
	if err != nil {
		return false, err
	}
	v, err := DecodeKVExpireTTLResp(rep)
	return v > 0, err
}

func (c *ZAPKVClient) PTTL(ctx context.Context, ns, key string) (int64, error) {
	req, err := EncodeKVExpireTTLReq(SubExpirePTTL, ns, key, 0)
	if err != nil {
		return 0, err
	}
	rep, err := c.call(ctx, OpKVExpireTTL, req)
	if err != nil {
		return 0, err
	}
	return DecodeKVExpireTTLResp(rep)
}

func (c *ZAPKVClient) Exists(ctx context.Context, ns, key string) (bool, error) {
	req, err := EncodeKVExpireTTLReq(SubExpireExists, ns, key, 0)
	if err != nil {
		return false, err
	}
	rep, err := c.call(ctx, OpKVExpireTTL, req)
	if err != nil {
		return false, err
	}
	v, err := DecodeKVExpireTTLResp(rep)
	return v > 0, err
}

func (c *ZAPKVClient) MGet(ctx context.Context, ns string, keys []string) ([]MGetItem, error) {
	req, err := EncodeKVMGetReq(ns, keys)
	if err != nil {
		return nil, err
	}
	rep, err := c.call(ctx, OpKVMGetMSet, req)
	if err != nil {
		return nil, err
	}
	return DecodeKVMGetResp(rep)
}

func (c *ZAPKVClient) MSet(ctx context.Context, ns string, items []KVItem) error {
	req, err := EncodeKVMSetReq(ns, items)
	if err != nil {
		return err
	}
	rep, err := c.call(ctx, OpKVMGetMSet, req)
	if err != nil {
		return err
	}
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return err
	}
	return checkStatus(st)
}

func (c *ZAPKVClient) Scan(ctx context.Context, ns, prefix, cursor string, limit uint32) (string, []string, error) {
	req, err := EncodeKVScanReq(ns, prefix, cursor, limit)
	if err != nil {
		return "", nil, err
	}
	rep, err := c.call(ctx, OpKVScan, req)
	if err != nil {
		return "", nil, err
	}
	return DecodeKVScanResp(rep)
}

func (c *ZAPKVClient) CAS(ctx context.Context, ns, key string, hasExpected bool, expected, newVal []byte, ttlMs uint64) (bool, error) {
	req, err := EncodeKVCASReq(ns, key, hasExpected, expected, newVal, ttlMs)
	if err != nil {
		return false, err
	}
	rep, err := c.call(ctx, OpKVCAS, req)
	if err != nil {
		return false, err
	}
	return DecodeKVSetResp(rep)
}

func (c *ZAPKVClient) HGet(ctx context.Context, ns, key, field string) ([]byte, bool, error) {
	w := newBinWriter(7 + len(ns) + len(key) + len(field))
	w.u8(SubHashGet)
	if err := w.str16(ns); err != nil {
		return nil, false, err
	}
	if err := w.str16(key); err != nil {
		return nil, false, err
	}
	if err := w.str16(field); err != nil {
		return nil, false, err
	}
	rep, err := c.call(ctx, OpKVHash, w.b)
	if err != nil {
		return nil, false, err
	}
	return DecodeKVGetResp(rep)
}

func (c *ZAPKVClient) HSet(ctx context.Context, ns, key string, fields []HashField) (uint32, error) {
	if len(fields) > math.MaxUint16 {
		return 0, ErrTooLarge
	}
	w := newBinWriter(7 + len(ns) + len(key) + len(fields)*24)
	w.u8(SubHashSet)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	w.u16(uint16(len(fields)))
	for _, f := range fields {
		if err := w.str16(f.Field); err != nil {
			return 0, err
		}
		if err := w.bytes32(f.Value); err != nil {
			return 0, err
		}
	}
	rep, err := c.call(ctx, OpKVHash, w.b)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) HDel(ctx context.Context, ns, key string, fields []string) (uint32, error) {
	if len(fields) > math.MaxUint16 {
		return 0, ErrTooLarge
	}
	w := newBinWriter(7 + len(ns) + len(key) + len(fields)*16)
	w.u8(SubHashDel)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	w.u16(uint16(len(fields)))
	for _, f := range fields {
		if err := w.str16(f); err != nil {
			return 0, err
		}
	}
	rep, err := c.call(ctx, OpKVHash, w.b)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) HGetAll(ctx context.Context, ns, key string) ([]HashField, error) {
	w := newBinWriter(5 + len(ns) + len(key))
	w.u8(SubHashGetAll)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	rep, err := c.call(ctx, OpKVHash, w.b)
	if err != nil {
		return nil, err
	}
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return nil, err
	}
	if err := checkStatus(st); err != nil {
		return nil, err
	}
	count, err := r.u32()
	if err != nil {
		return nil, err
	}
	if count > maxArrayLen {
		return nil, ErrTooLarge
	}
	out := make([]HashField, count)
	for i := range int(count) {
		f, err := r.str16()
		if err != nil {
			return nil, err
		}
		v, err := r.bytes32()
		if err != nil {
			return nil, err
		}
		out[i] = HashField{Field: f, Value: v}
	}
	return out, nil
}

func (c *ZAPKVClient) listPush(ctx context.Context, subop uint8, ns, key string, elems [][]byte) (uint32, error) {
	if len(elems) > math.MaxUint16 {
		return 0, ErrTooLarge
	}
	w := newBinWriter(7 + len(ns) + len(key) + len(elems)*16)
	w.u8(subop)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	w.u16(uint16(len(elems)))
	for _, e := range elems {
		if err := w.bytes32(e); err != nil {
			return 0, err
		}
	}
	rep, err := c.call(ctx, OpKVList, w.b)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) LPush(ctx context.Context, ns, key string, elems [][]byte) (uint32, error) {
	return c.listPush(ctx, SubListLPush, ns, key, elems)
}

func (c *ZAPKVClient) RPush(ctx context.Context, ns, key string, elems [][]byte) (uint32, error) {
	return c.listPush(ctx, SubListRPush, ns, key, elems)
}

func (c *ZAPKVClient) decodeBytesList(rep []byte) ([][]byte, error) {
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return nil, err
	}
	if err := checkStatus(st); err != nil {
		return nil, err
	}
	count, err := r.u32()
	if err != nil {
		return nil, err
	}
	if count > maxArrayLen {
		return nil, ErrTooLarge
	}
	out := make([][]byte, count)
	for i := range int(count) {
		el, err := r.bytes32()
		if err != nil {
			return nil, err
		}
		out[i] = el
	}
	return out, nil
}

func (c *ZAPKVClient) listPop(ctx context.Context, subop uint8, ns, key string, count uint32) ([][]byte, error) {
	w := newBinWriter(9 + len(ns) + len(key))
	w.u8(subop)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	w.u32(count)
	rep, err := c.call(ctx, OpKVList, w.b)
	if err != nil {
		return nil, err
	}
	return c.decodeBytesList(rep)
}

func (c *ZAPKVClient) LPop(ctx context.Context, ns, key string, count uint32) ([][]byte, error) {
	return c.listPop(ctx, SubListLPop, ns, key, count)
}

func (c *ZAPKVClient) RPop(ctx context.Context, ns, key string, count uint32) ([][]byte, error) {
	return c.listPop(ctx, SubListRPop, ns, key, count)
}

func (c *ZAPKVClient) LRange(ctx context.Context, ns, key string, start, stop int64) ([][]byte, error) {
	w := newBinWriter(21 + len(ns) + len(key))
	w.u8(SubListLRange)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	w.i64(start)
	w.i64(stop)
	rep, err := c.call(ctx, OpKVList, w.b)
	if err != nil {
		return nil, err
	}
	return c.decodeBytesList(rep)
}

func (c *ZAPKVClient) LLen(ctx context.Context, ns, key string) (uint64, error) {
	w := newBinWriter(5 + len(ns) + len(key))
	w.u8(SubListLLen)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	rep, err := c.call(ctx, OpKVList, w.b)
	if err != nil {
		return 0, err
	}
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return 0, err
	}
	if err := checkStatus(st); err != nil {
		return 0, err
	}
	return r.u64()
}

func (c *ZAPKVClient) setMut(ctx context.Context, subop uint8, ns, key string, members [][]byte) (uint32, error) {
	if len(members) > math.MaxUint16 {
		return 0, ErrTooLarge
	}
	w := newBinWriter(7 + len(ns) + len(key) + len(members)*16)
	w.u8(subop)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	w.u16(uint16(len(members)))
	for _, m := range members {
		if err := w.bytes32(m); err != nil {
			return 0, err
		}
	}
	rep, err := c.call(ctx, OpKVSetOps, w.b)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) SAdd(ctx context.Context, ns, key string, members [][]byte) (uint32, error) {
	return c.setMut(ctx, SubSetAdd, ns, key, members)
}

func (c *ZAPKVClient) SRem(ctx context.Context, ns, key string, members [][]byte) (uint32, error) {
	return c.setMut(ctx, SubSetRem, ns, key, members)
}

func (c *ZAPKVClient) SMembers(ctx context.Context, ns, key string) ([][]byte, error) {
	w := newBinWriter(5 + len(ns) + len(key))
	w.u8(SubSetMembers)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	rep, err := c.call(ctx, OpKVSetOps, w.b)
	if err != nil {
		return nil, err
	}
	return c.decodeBytesList(rep)
}

func (c *ZAPKVClient) SIsMember(ctx context.Context, ns, key string, member []byte) (bool, error) {
	w := newBinWriter(9 + len(ns) + len(key) + len(member))
	w.u8(SubSetIsMember)
	if err := w.str16(ns); err != nil {
		return false, err
	}
	if err := w.str16(key); err != nil {
		return false, err
	}
	if err := w.bytes32(member); err != nil {
		return false, err
	}
	rep, err := c.call(ctx, OpKVSetOps, w.b)
	if err != nil {
		return false, err
	}
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return false, err
	}
	if err := checkStatus(st); err != nil {
		return false, err
	}
	v, err := r.u8()
	return v != 0, err
}

func (c *ZAPKVClient) ZAdd(ctx context.Context, ns, key string, members []ZMember) (uint32, error) {
	if len(members) > math.MaxUint16 {
		return 0, ErrTooLarge
	}
	w := newBinWriter(7 + len(ns) + len(key) + len(members)*24)
	w.u8(SubZSetAdd)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	w.u16(uint16(len(members)))
	for _, m := range members {
		w.f64(m.Score)
		if err := w.bytes32(m.Member); err != nil {
			return 0, err
		}
	}
	rep, err := c.call(ctx, OpKVZSet, w.b)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) ZRem(ctx context.Context, ns, key string, members [][]byte) (uint32, error) {
	if len(members) > math.MaxUint16 {
		return 0, ErrTooLarge
	}
	w := newBinWriter(7 + len(ns) + len(key) + len(members)*16)
	w.u8(SubZSetRem)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	w.u16(uint16(len(members)))
	for _, m := range members {
		if err := w.bytes32(m); err != nil {
			return 0, err
		}
	}
	rep, err := c.call(ctx, OpKVZSet, w.b)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) ZRangeByScore(ctx context.Context, ns, key string, opts ZRangeOpts) ([]ZMember, error) {
	w := newBinWriter(31 + len(ns) + len(key))
	w.u8(SubZSetRangeByScore)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(key); err != nil {
		return nil, err
	}
	w.f64(opts.Min)
	w.f64(opts.Max)
	var flags uint8
	if opts.MinExcl {
		flags |= 1 << 0
	}
	if opts.MaxExcl {
		flags |= 1 << 1
	}
	w.u8(flags)
	w.u32(opts.Offset)
	w.u32(opts.Limit)
	rep, err := c.call(ctx, OpKVZSet, w.b)
	if err != nil {
		return nil, err
	}
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return nil, err
	}
	if err := checkStatus(st); err != nil {
		return nil, err
	}
	count, err := r.u32()
	if err != nil {
		return nil, err
	}
	if count > maxArrayLen {
		return nil, ErrTooLarge
	}
	out := make([]ZMember, count)
	for i := range int(count) {
		sc, err := r.f64()
		if err != nil {
			return nil, err
		}
		mem, err := r.bytes32()
		if err != nil {
			return nil, err
		}
		out[i] = ZMember{Score: sc, Member: mem}
	}
	return out, nil
}

func (c *ZAPKVClient) ZCard(ctx context.Context, ns, key string) (uint64, error) {
	w := newBinWriter(5 + len(ns) + len(key))
	w.u8(SubZSetCard)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(key); err != nil {
		return 0, err
	}
	rep, err := c.call(ctx, OpKVZSet, w.b)
	if err != nil {
		return 0, err
	}
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return 0, err
	}
	if err := checkStatus(st); err != nil {
		return 0, err
	}
	return r.u64()
}

func (c *ZAPKVClient) Publish(ctx context.Context, ns, channel string, msg []byte) (uint32, error) {
	w := newBinWriter(9 + len(ns) + len(channel) + len(msg))
	w.u8(SubPubSubPublish)
	if err := w.str16(ns); err != nil {
		return 0, err
	}
	if err := w.str16(channel); err != nil {
		return 0, err
	}
	if err := w.bytes32(msg); err != nil {
		return 0, err
	}
	rep, err := c.call(ctx, OpKVPubSub, w.b)
	if err != nil {
		return 0, err
	}
	return DecodeKVDelResp(rep)
}

func (c *ZAPKVClient) Subscribe(ctx context.Context, ns, channel string) (*Subscription, error) {
	w := newBinWriter(5 + len(ns) + len(channel))
	w.u8(SubPubSubSubscribe)
	if err := w.str16(ns); err != nil {
		return nil, err
	}
	if err := w.str16(channel); err != nil {
		return nil, err
	}
	rep, err := c.call(ctx, OpKVPubSub, w.b)
	if err != nil {
		return nil, err
	}
	r := binReader{b: rep}
	st, err := r.u8()
	if err != nil {
		return nil, err
	}
	if err := checkStatus(st); err != nil {
		return nil, err
	}

	k := subKey{ns: ns, ch: channel}
	id := c.nextSub.Add(1)
	ch := make(chan PubSubMessage, 64)
	c.subsMu.Lock()
	if c.subs[k] == nil {
		c.subs[k] = make(map[uint64]chan PubSubMessage)
	}
	c.subs[k][id] = ch
	c.subsMu.Unlock()

	var once sync.Once
	return &Subscription{
		Namespace: ns,
		Channel:   channel,
		Messages:  ch,
		cancel: func() {
			once.Do(func() {
				c.subsMu.Lock()
				if group := c.subs[k]; group != nil {
					delete(group, id)
					if len(group) == 0 {
						delete(c.subs, k)
					}
				}
				c.subsMu.Unlock()
				close(ch)
				uw := newBinWriter(5 + len(ns) + len(channel))
				uw.u8(SubPubSubUnsubscribe)
				_ = uw.str16(ns)
				_ = uw.str16(channel)
				uCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = c.call(uCtx, OpKVPubSub, uw.b)
				cancel()
			})
		},
	}, nil
}

// ---- Multi-Tenant Fail-Closed Authentication ----

// Authenticator validates a multi-tenant credential ("<org>/<project>", token).
type Authenticator interface {
	Authenticate(ctx context.Context, namespace, token string) (string, error)
}

// ValidateNamespace verifies the canonical "<org>/<project>" namespace format
// with safe ASCII identifier characters and zero path-traversal tokens.
func ValidateNamespace(ns string) error {
	if len(ns) < 3 || len(ns) > 128 {
		return ErrInvalidNamespace
	}
	org, proj, ok := strings.Cut(ns, "/")
	if !ok || org == "" || proj == "" || strings.Contains(proj, "/") {
		return ErrInvalidNamespace
	}
	if !validSegment(org) || !validSegment(proj) {
		return ErrInvalidNamespace
	}
	return nil
}

func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// StaticAuthenticator verifies "<org>/<project>" credentials using constant-time
// SHA-256 comparison.
type StaticAuthenticator struct {
	mu     sync.RWMutex
	tokens map[string][32]byte
}

// NewStaticAuthenticator builds a StaticAuthenticator from "<org>/<project>" -> token.
func NewStaticAuthenticator(creds map[string]string) (*StaticAuthenticator, error) {
	m := make(map[string][32]byte, len(creds))
	for ns, tok := range creds {
		if err := ValidateNamespace(ns); err != nil {
			return nil, fmt.Errorf("resp auth %q: %w", ns, err)
		}
		if tok == "" {
			return nil, fmt.Errorf("resp auth %q: empty token", ns)
		}
		m[ns] = sha256.Sum256([]byte(tok))
	}
	return &StaticAuthenticator{tokens: m}, nil
}

func (a *StaticAuthenticator) Authenticate(_ context.Context, namespace, token string) (string, error) {
	if err := ValidateNamespace(namespace); err != nil || token == "" {
		return "", ErrAuthFailed
	}
	a.mu.RLock()
	want, ok := a.tokens[namespace]
	a.mu.RUnlock()
	if !ok {
		return "", ErrAuthFailed
	}
	got := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		return "", ErrAuthFailed
	}
	return namespace, nil
}

// IAMAuthenticator verifies bearer tokens against Hanzo IAM and binds the caller
// strictly to "<org>/<project>" (or allows SuperAdmin with owner == "admin").
type IAMAuthenticator struct {
	baseURL  string
	client   *http.Client
	cacheTTL time.Duration

	mu    sync.Mutex
	cache map[[32]byte]cachedIAMEntry
}

type cachedIAMEntry struct {
	owner     string
	expiresAt time.Time
}

// NewIAMAuthenticator creates an Authenticator backed by Hanzo IAM via sdk/zt.
func NewIAMAuthenticator(baseURL string, timeout, cacheTTL time.Duration) *IAMAuthenticator {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "https://hanzo.id"
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	if cacheTTL <= 0 {
		cacheTTL = 30 * time.Second
	}
	return &IAMAuthenticator{
		baseURL:  baseURL,
		client:   zt.HTTPClient(timeout),
		cacheTTL: cacheTTL,
		cache:    make(map[[32]byte]cachedIAMEntry),
	}
}

type iamUserInfo struct {
	Owner string `json:"owner"`
	Org   string `json:"org"`
	Sub   string `json:"sub"`
}

func (a *IAMAuthenticator) Authenticate(ctx context.Context, namespace, token string) (string, error) {
	if err := ValidateNamespace(namespace); err != nil || token == "" {
		return "", ErrAuthFailed
	}
	reqOrg, _, _ := strings.Cut(namespace, "/")
	key := sha256.Sum256([]byte(token))
	now := time.Now()

	a.mu.Lock()
	if ent, ok := a.cache[key]; ok && now.Before(ent.expiresAt) {
		a.mu.Unlock()
		if ent.owner == reqOrg || ent.owner == "admin" {
			return namespace, nil
		}
		return "", ErrAuthFailed
	}
	a.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.baseURL+"/api/userinfo", nil)
	if err != nil {
		return "", ErrAuthFailed
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return "", ErrAuthFailed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", ErrAuthFailed
	}
	var info iamUserInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&info); err != nil {
		return "", ErrAuthFailed
	}
	owner := strings.TrimSpace(info.Owner)
	if owner == "" {
		owner = strings.TrimSpace(info.Org)
	}
	if owner == "" {
		return "", ErrAuthFailed
	}
	a.mu.Lock()
	if len(a.cache) > 4096 {
		for k, v := range a.cache {
			if !now.Before(v.expiresAt) {
				delete(a.cache, k)
			}
		}
	}
	a.cache[key] = cachedIAMEntry{owner: owner, expiresAt: now.Add(a.cacheTTL)}
	a.mu.Unlock()

	if owner != reqOrg && owner != "admin" {
		return "", ErrAuthFailed
	}
	return namespace, nil
}

// ChainedAuthenticator tries authenticators in order and fails closed if none match.
type ChainedAuthenticator []Authenticator

func (c ChainedAuthenticator) Authenticate(ctx context.Context, namespace, token string) (string, error) {
	for _, a := range c {
		if a == nil {
			continue
		}
		if ns, err := a.Authenticate(ctx, namespace, token); err == nil {
			return ns, nil
		}
	}
	return "", ErrAuthFailed
}

// ---- Streaming RESP2 / RESP3 Wire Protocol ----

// Kind identifies a RESP2/RESP3 value type.
type Kind byte

const (
	KindSimpleString Kind = '+'
	KindError        Kind = '-'
	KindInteger      Kind = ':'
	KindBulkString   Kind = '$'
	KindArray        Kind = '*'
	KindNull         Kind = '_'
	KindBoolean      Kind = '#'
	KindDouble       Kind = ','
	KindMap          Kind = '%'
	KindSet          Kind = '~'
	KindPush         Kind = '>'
)

// Value represents one RESP2/RESP3 wire value.
type Value struct {
	Kind  Kind
	Str   string
	Bytes []byte
	Int   int64
	Float float64
	Bool  bool
	Array []Value
	Map   []MapEntry
}

// MapEntry is one key/value pair inside a RESP3 map.
type MapEntry struct {
	Key   Value
	Value Value
}

func simpleStr(s string) Value { return Value{Kind: KindSimpleString, Str: s} }
func errVal(s string) Value    { return Value{Kind: KindError, Str: s} }
func intVal(n int64) Value     { return Value{Kind: KindInteger, Int: n} }
func bulkVal(b []byte) Value   { return Value{Kind: KindBulkString, Bytes: b} }
func bulkStr(s string) Value   { return Value{Kind: KindBulkString, Bytes: []byte(s)} }
func nullVal() Value           { return Value{Kind: KindNull} }
func arrayVal(v ...Value) Value {
	return Value{Kind: KindArray, Array: v}
}

// Reader reads RESP2/RESP3 values and inline commands from a buffered stream.
type Reader struct {
	br *bufio.Reader
}

// NewReader wraps r in a RESP2/RESP3 reader.
func NewReader(r io.Reader) *Reader {
	if br, ok := r.(*bufio.Reader); ok {
		return &Reader{br: br}
	}
	return &Reader{br: bufio.NewReaderSize(r, 16*1024)}
}

func (r *Reader) readLine() ([]byte, error) {
	var line []byte
	for {
		frag, isPrefix, err := r.br.ReadLine()
		if err != nil {
			return nil, err
		}
		line = append(line, frag...)
		if len(line) > maxLineBytes {
			return nil, ErrTooLarge
		}
		if !isPrefix {
			return line, nil
		}
	}
}

// ReadCommand reads one Redis command as an array of byte slices (RESP array or inline).
func (r *Reader) ReadCommand() ([][]byte, error) {
	b, err := r.br.Peek(1)
	if err != nil {
		return nil, err
	}
	if b[0] == '*' {
		v, err := r.ReadValue()
		if err != nil {
			return nil, err
		}
		if v.Kind != KindArray || len(v.Array) == 0 {
			return nil, errors.New("ERR protocol error: expected non-empty array")
		}
		args := make([][]byte, len(v.Array))
		for i, el := range v.Array {
			switch el.Kind {
			case KindBulkString:
				args[i] = el.Bytes
			case KindSimpleString:
				args[i] = []byte(el.Str)
			case KindInteger:
				args[i] = []byte(strconv.FormatInt(el.Int, 10))
			default:
				return nil, errors.New("ERR protocol error: invalid command argument")
			}
		}
		return args, nil
	}
	line, err := r.readLine()
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(line))
	if len(fields) == 0 {
		return nil, nil
	}
	args := make([][]byte, len(fields))
	for i, f := range fields {
		args[i] = []byte(f)
	}
	return args, nil
}

// ReadValue reads one RESP2/RESP3 value.
func (r *Reader) ReadValue() (Value, error) {
	return r.readValue(0)
}

func (r *Reader) readValue(depth int) (Value, error) {
	if depth > maxNestDepth {
		return Value{}, errors.New("ERR protocol error: max nesting depth exceeded")
	}
	line, err := r.readLine()
	if err != nil {
		return Value{}, err
	}
	if len(line) == 0 {
		return Value{}, errors.New("ERR protocol error: empty frame")
	}
	prefix := Kind(line[0])
	body := string(line[1:])
	switch prefix {
	case KindSimpleString:
		return simpleStr(body), nil
	case KindError:
		return errVal(body), nil
	case KindInteger:
		n, err := strconv.ParseInt(body, 10, 64)
		if err != nil {
			return Value{}, fmt.Errorf("ERR protocol error: bad integer %q", body)
		}
		return intVal(n), nil
	case KindNull:
		return nullVal(), nil
	case KindBoolean:
		if body == "t" {
			return Value{Kind: KindBoolean, Bool: true}, nil
		}
		if body == "f" {
			return Value{Kind: KindBoolean, Bool: false}, nil
		}
		return Value{}, errors.New("ERR protocol error: invalid boolean")
	case KindDouble:
		f, err := strconv.ParseFloat(body, 64)
		if err != nil {
			return Value{}, errors.New("ERR protocol error: invalid double")
		}
		return Value{Kind: KindDouble, Float: f}, nil
	case KindBulkString:
		n, err := strconv.Atoi(body)
		if err != nil {
			return Value{}, errors.New("ERR protocol error: invalid bulk length")
		}
		if n < 0 {
			return nullVal(), nil
		}
		if n > maxBulkBytes {
			return Value{}, ErrTooLarge
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r.br, buf); err != nil {
			return Value{}, err
		}
		if buf[n] != '\r' || buf[n+1] != '\n' {
			return Value{}, errors.New("ERR protocol error: missing CRLF after bulk string")
		}
		return bulkVal(buf[:n]), nil
	case KindArray, KindSet, KindPush:
		n, err := strconv.Atoi(body)
		if err != nil {
			return Value{}, errors.New("ERR protocol error: invalid array length")
		}
		if n < 0 {
			return nullVal(), nil
		}
		if n > maxArrayLen {
			return Value{}, ErrTooLarge
		}
		elems := make([]Value, n)
		for i := range n {
			el, err := r.readValue(depth + 1)
			if err != nil {
				return Value{}, err
			}
			elems[i] = el
		}
		return Value{Kind: prefix, Array: elems}, nil
	case KindMap:
		n, err := strconv.Atoi(body)
		if err != nil || n < 0 || n > maxArrayLen {
			return Value{}, errors.New("ERR protocol error: invalid map length")
		}
		entries := make([]MapEntry, n)
		for i := range n {
			k, err := r.readValue(depth + 1)
			if err != nil {
				return Value{}, err
			}
			v, err := r.readValue(depth + 1)
			if err != nil {
				return Value{}, err
			}
			entries[i] = MapEntry{Key: k, Value: v}
		}
		return Value{Kind: KindMap, Map: entries}, nil
	default:
		return Value{}, fmt.Errorf("ERR protocol error: unknown prefix %q", line[0])
	}
}

// Writer encodes RESP2 or RESP3 values (automatically downgrading RESP3 types
// when Proto == 2).
type Writer struct {
	bw    *bufio.Writer
	Proto int
}

// NewWriter wraps w in a RESP2/RESP3 writer defaulting to RESP2.
func NewWriter(w io.Writer) *Writer {
	return &Writer{bw: bufio.NewWriterSize(w, 16*1024), Proto: 2}
}

// Flush flushes the buffered writer.
func (w *Writer) Flush() error { return w.bw.Flush() }

// WriteValue encodes v according to w.Proto (2 or 3).
func (w *Writer) WriteValue(v Value) error {
	switch v.Kind {
	case KindSimpleString:
		_, err := fmt.Fprintf(w.bw, "+%s\r\n", sanitizeLine(v.Str))
		return err
	case KindError:
		_, err := fmt.Fprintf(w.bw, "-%s\r\n", sanitizeLine(v.Str))
		return err
	case KindInteger:
		_, err := fmt.Fprintf(w.bw, ":%d\r\n", v.Int)
		return err
	case KindNull:
		if w.Proto >= 3 {
			_, err := w.bw.WriteString("_\r\n")
			return err
		}
		_, err := w.bw.WriteString("$-1\r\n")
		return err
	case KindBulkString:
		if _, err := fmt.Fprintf(w.bw, "$%d\r\n", len(v.Bytes)); err != nil {
			return err
		}
		if _, err := w.bw.Write(v.Bytes); err != nil {
			return err
		}
		_, err := w.bw.WriteString("\r\n")
		return err
	case KindBoolean:
		if w.Proto >= 3 {
			if v.Bool {
				_, err := w.bw.WriteString("#t\r\n")
				return err
			}
			_, err := w.bw.WriteString("#f\r\n")
			return err
		}
		if v.Bool {
			_, err := w.bw.WriteString(":1\r\n")
			return err
		}
		_, err := w.bw.WriteString(":0\r\n")
		return err
	case KindDouble:
		s := strconv.FormatFloat(v.Float, 'g', -1, 64)
		if w.Proto >= 3 {
			_, err := fmt.Fprintf(w.bw, ",%s\r\n", s)
			return err
		}
		return w.WriteValue(bulkStr(s))
	case KindArray, KindSet, KindPush:
		sig := '*'
		if w.Proto >= 3 {
			sig = rune(v.Kind)
		}
		if _, err := fmt.Fprintf(w.bw, "%c%d\r\n", sig, len(v.Array)); err != nil {
			return err
		}
		for _, el := range v.Array {
			if err := w.WriteValue(el); err != nil {
				return err
			}
		}
		return nil
	case KindMap:
		if w.Proto >= 3 {
			if _, err := fmt.Fprintf(w.bw, "%%%d\r\n", len(v.Map)); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(w.bw, "*%d\r\n", len(v.Map)*2); err != nil {
				return err
			}
		}
		for _, ent := range v.Map {
			if err := w.WriteValue(ent.Key); err != nil {
				return err
			}
			if err := w.WriteValue(ent.Value); err != nil {
				return err
			}
		}
		return nil
	default:
		return errors.New("resp: unsupported value kind")
	}
}

func sanitizeLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// ---- Stateless Multi-Tenant RESP2/RESP3 Server ----

// ServerConfig configures Server.
type ServerConfig struct {
	TLSConfig    *zt.PQTLS
	Backend      Backend
	Auth         Authenticator
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	MaxConns     int
	Logger       luxlog.Logger
}

// Server accepts RESP2/RESP3 connections on a listener and dispatches every
// authenticated command scoped strictly to "<org>/<project>".
type Server struct {
	cfg        ServerConfig
	log        luxlog.Logger
	mu         sync.Mutex
	ln         net.Listener
	closed     atomic.Bool
	nextConnID atomic.Uint64
	active     atomic.Int64
	wg         sync.WaitGroup
}

// NewServer constructs a fail-closed RESP2/RESP3 server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Backend == nil {
		return nil, errors.New("resp: Backend is required")
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = defaultMaxConns
	}
	log := cfg.Logger
	if log == nil {
		log = luxlog.Default().New("subsystem", "resp")
	}
	return &Server{cfg: cfg, log: log}, nil
}

// Serve accepts connections on ln until ctx is canceled or Close is called.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if s.cfg.TLSConfig != nil {
		ln = zt.WrapTLSListener(ln, s.cfg.TLSConfig)
	}
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		_ = ln.Close()
		return net.ErrClosed
	}
	s.ln = ln
	s.mu.Unlock()

	srvCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-srvCtx.Done()
		_ = s.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.closed.Load() || errors.Is(err, net.ErrClosed) || srvCtx.Err() != nil {
				s.wg.Wait()
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			s.wg.Wait()
			return err
		}
		if s.active.Add(1) > int64(s.cfg.MaxConns) {
			s.active.Add(-1)
			_ = conn.Close()
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer s.active.Add(-1)
			s.handleConn(srvCtx, c)
		}(conn)
	}
}

// Close stops accepting new connections and waits for active sessions to finish.
func (s *Server) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	var err error
	if ln != nil {
		err = ln.Close()
	}
	s.wg.Wait()
	return err
}

type session struct {
	srv     *Server
	id      uint64
	conn    net.Conn
	reader  *Reader
	writer  *Writer
	writeMu sync.Mutex

	authed bool
	baseNS string
	db     int
	name   string

	subsMu sync.Mutex
	subs   map[string]*Subscription
}

func (sess *session) namespace() string {
	if sess.db == 0 {
		return sess.baseNS
	}
	return fmt.Sprintf("%s:db%d", sess.baseNS, sess.db)
}

func (sess *session) writeReply(v Value) error {
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()
	if sess.srv.cfg.WriteTimeout > 0 {
		_ = sess.conn.SetWriteDeadline(time.Now().Add(sess.srv.cfg.WriteTimeout))
	}
	if err := sess.writer.WriteValue(v); err != nil {
		return err
	}
	return sess.writer.Flush()
}

func (sess *session) setProto(ver int) {
	sess.writeMu.Lock()
	sess.writer.Proto = ver
	sess.writeMu.Unlock()
}

func (sess *session) proto() int {
	sess.writeMu.Lock()
	p := sess.writer.Proto
	sess.writeMu.Unlock()
	return p
}

func (sess *session) closeSubs() {
	sess.subsMu.Lock()
	for ch, sub := range sess.subs {
		sub.Close()
		delete(sess.subs, ch)
	}
	sess.subsMu.Unlock()
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	sess := &session{
		srv:    s,
		id:     s.nextConnID.Add(1),
		conn:   conn,
		reader: NewReader(conn),
		writer: NewWriter(conn),
		subs:   make(map[string]*Subscription),
	}
	defer sess.closeSubs()

	// Pure-PQ mTLS client certificate auto-authentication (<org>/<project>).
	if ns, ok := zt.PeerNamespace(conn); ok && ValidateNamespace(ns) == nil {
		sess.authed = true
		sess.baseNS = ns
	}

	for {
		if s.cfg.ReadTimeout > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(s.cfg.ReadTimeout))
		}
		args, err := sess.reader.ReadCommand()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				_ = sess.writeReply(errVal(err.Error()))
			}
			return
		}
		if len(args) == 0 {
			continue
		}
		quit := sess.dispatch(ctx, args)
		if quit {
			return
		}
	}
}

func (sess *session) dispatch(ctx context.Context, args [][]byte) bool {
	cmd := strings.ToUpper(string(args[0]))

	// Pre-auth control commands.
	switch cmd {
	case "PING":
		if len(args) >= 2 {
			_ = sess.writeReply(bulkVal(args[1]))
		} else {
			_ = sess.writeReply(simpleStr("PONG"))
		}
		return false
	case "ECHO":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'echo' command"))
			return false
		}
		_ = sess.writeReply(bulkVal(args[1]))
		return false
	case "QUIT":
		_ = sess.writeReply(simpleStr("OK"))
		return true
	case "RESET":
		sess.closeSubs()
		sess.authed = false
		sess.baseNS = ""
		sess.db = 0
		sess.setProto(2)
		_ = sess.writeReply(simpleStr("RESET"))
		return false
	case "AUTH":
		_ = sess.writeReply(sess.handleAuth(ctx, args[1:]))
		return false
	case "HELLO":
		_ = sess.writeReply(sess.handleHello(ctx, args[1:]))
		return false
	}

	// Fail closed on every data command before authentication.
	if !sess.authed {
		_ = sess.writeReply(errVal("NOAUTH Authentication required."))
		return false
	}

	ns := sess.namespace()
	kv := sess.srv.cfg.Backend

	switch cmd {
	case "SELECT":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'select' command"))
			return false
		}
		idx, err := strconv.Atoi(string(args[1]))
		if err != nil || idx < 0 || idx > 15 {
			_ = sess.writeReply(errVal("ERR DB index is out of range"))
			return false
		}
		sess.db = idx
		_ = sess.writeReply(simpleStr("OK"))
	case "CLIENT":
		if len(args) >= 2 && strings.EqualFold(string(args[1]), "SETNAME") && len(args) == 3 {
			sess.name = string(args[2])
			_ = sess.writeReply(simpleStr("OK"))
		} else if len(args) >= 2 && strings.EqualFold(string(args[1]), "GETNAME") {
			if sess.name == "" {
				_ = sess.writeReply(nullVal())
			} else {
				_ = sess.writeReply(bulkStr(sess.name))
			}
		} else if len(args) >= 2 && strings.EqualFold(string(args[1]), "ID") {
			_ = sess.writeReply(intVal(int64(sess.id)))
		} else {
			_ = sess.writeReply(simpleStr("OK"))
		}
	case "COMMAND":
		_ = sess.writeReply(arrayVal())
	case "INFO":
		info := "# Server\r\nredis_version:7.2.0\r\nhanzo_resp:1.0.0\r\n"
		_ = sess.writeReply(bulkStr(info))
	case "GET":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'get' command"))
			return false
		}
		v, ok, err := kv.Get(ctx, ns, string(args[1]))
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else if !ok {
			_ = sess.writeReply(nullVal())
		} else {
			_ = sess.writeReply(bulkVal(v))
		}
	case "SET":
		_ = sess.writeReply(sess.handleSet(ctx, ns, args[1:]))
	case "DEL", "UNLINK":
		if len(args) < 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'del' command"))
			return false
		}
		keys := make([]string, len(args)-1)
		for i, a := range args[1:] {
			keys[i] = string(a)
		}
		n, err := kv.Del(ctx, ns, keys)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "EXISTS":
		if len(args) < 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'exists' command"))
			return false
		}
		var count int64
		for _, a := range args[1:] {
			ok, err := kv.Exists(ctx, ns, string(a))
			if err != nil {
				_ = sess.writeReply(errVal("ERR " + err.Error()))
				return false
			}
			if ok {
				count++
			}
		}
		_ = sess.writeReply(intVal(count))
	case "EXPIRE", "PEXPIRE":
		if len(args) != 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for '" + strings.ToLower(cmd) + "' command"))
			return false
		}
		n, err := strconv.ParseInt(string(args[2]), 10, 64)
		if err != nil {
			_ = sess.writeReply(errVal("ERR value is not an integer or out of range"))
			return false
		}
		ttlMs := uint64(0)
		if n > 0 {
			if cmd == "EXPIRE" {
				ttlMs = uint64(n) * 1000
			} else {
				ttlMs = uint64(n)
			}
		}
		ok, err := kv.PExpire(ctx, ns, string(args[1]), ttlMs)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else if ok {
			_ = sess.writeReply(intVal(1))
		} else {
			_ = sess.writeReply(intVal(0))
		}
	case "TTL", "PTTL":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for '" + strings.ToLower(cmd) + "' command"))
			return false
		}
		pttl, err := kv.PTTL(ctx, ns, string(args[1]))
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			if cmd == "TTL" && pttl > 0 {
				pttl = (pttl + 500) / 1000
			}
			_ = sess.writeReply(intVal(pttl))
		}
	case "INCR", "DECR", "INCRBY", "DECRBY":
		delta := int64(1)
		switch cmd {
		case "INCR":
			if len(args) != 2 {
				_ = sess.writeReply(errVal("ERR wrong number of arguments for 'incr' command"))
				return false
			}
		case "DECR":
			if len(args) != 2 {
				_ = sess.writeReply(errVal("ERR wrong number of arguments for 'decr' command"))
				return false
			}
			delta = -1
		case "INCRBY", "DECRBY":
			if len(args) != 3 {
				_ = sess.writeReply(errVal("ERR wrong number of arguments for '" + strings.ToLower(cmd) + "' command"))
				return false
			}
			d, err := strconv.ParseInt(string(args[2]), 10, 64)
			if err != nil {
				_ = sess.writeReply(errVal("ERR value is not an integer or out of range"))
				return false
			}
			if cmd == "DECRBY" {
				d = -d
			}
			delta = d
		}
		v, err := kv.IncrBy(ctx, ns, string(args[1]), delta)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(v))
		}
	case "MGET":
		if len(args) < 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'mget' command"))
			return false
		}
		keys := make([]string, len(args)-1)
		for i, a := range args[1:] {
			keys[i] = string(a)
		}
		items, err := kv.MGet(ctx, ns, keys)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			out := make([]Value, len(items))
			for i, it := range items {
				if it.Found {
					out[i] = bulkVal(it.Value)
				} else {
					out[i] = nullVal()
				}
			}
			_ = sess.writeReply(Value{Kind: KindArray, Array: out})
		}
	case "MSET":
		if len(args) < 3 || (len(args)-1)%2 != 0 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'mset' command"))
			return false
		}
		items := make([]KVItem, 0, (len(args)-1)/2)
		for i := 1; i < len(args); i += 2 {
			items = append(items, KVItem{Key: string(args[i]), Value: args[i+1]})
		}
		if err := kv.MSet(ctx, ns, items); err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(simpleStr("OK"))
		}
	case "SCAN":
		if len(args) < 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'scan' command"))
			return false
		}
		cursor := string(args[1])
		if cursor == "0" {
			cursor = ""
		}
		prefix := ""
		limit := uint32(100)
		for i := 2; i+1 < len(args); i += 2 {
			opt := strings.ToUpper(string(args[i]))
			switch opt {
			case "MATCH":
				prefix = strings.TrimSuffix(string(args[i+1]), "*")
			case "COUNT":
				if n, err := strconv.ParseUint(string(args[i+1]), 10, 32); err == nil && n > 0 {
					limit = uint32(n)
				}
			}
		}
		next, keys, err := kv.Scan(ctx, ns, prefix, cursor, limit)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			if next == "" {
				next = "0"
			}
			kvals := make([]Value, len(keys))
			for i, k := range keys {
				kvals[i] = bulkStr(k)
			}
			_ = sess.writeReply(arrayVal(bulkStr(next), Value{Kind: KindArray, Array: kvals}))
		}
	case "HGET":
		if len(args) != 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'hget' command"))
			return false
		}
		v, ok, err := kv.HGet(ctx, ns, string(args[1]), string(args[2]))
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else if !ok {
			_ = sess.writeReply(nullVal())
		} else {
			_ = sess.writeReply(bulkVal(v))
		}
	case "HSET":
		if len(args) < 4 || (len(args)-2)%2 != 0 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'hset' command"))
			return false
		}
		fields := make([]HashField, 0, (len(args)-2)/2)
		for i := 2; i < len(args); i += 2 {
			fields = append(fields, HashField{Field: string(args[i]), Value: args[i+1]})
		}
		n, err := kv.HSet(ctx, ns, string(args[1]), fields)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "HDEL":
		if len(args) < 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'hdel' command"))
			return false
		}
		fields := make([]string, len(args)-2)
		for i, a := range args[2:] {
			fields[i] = string(a)
		}
		n, err := kv.HDel(ctx, ns, string(args[1]), fields)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "HGETALL":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'hgetall' command"))
			return false
		}
		fields, err := kv.HGetAll(ctx, ns, string(args[1]))
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			entries := make([]MapEntry, len(fields))
			for i, f := range fields {
				entries[i] = MapEntry{Key: bulkStr(f.Field), Value: bulkVal(f.Value)}
			}
			_ = sess.writeReply(Value{Kind: KindMap, Map: entries})
		}
	case "LPUSH", "RPUSH":
		if len(args) < 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for '" + strings.ToLower(cmd) + "' command"))
			return false
		}
		var (
			n   uint32
			err error
		)
		if cmd == "LPUSH" {
			n, err = kv.LPush(ctx, ns, string(args[1]), args[2:])
		} else {
			n, err = kv.RPush(ctx, ns, string(args[1]), args[2:])
		}
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "LPOP", "RPOP":
		if len(args) < 2 || len(args) > 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for '" + strings.ToLower(cmd) + "' command"))
			return false
		}
		count := uint32(1)
		multi := false
		if len(args) == 3 {
			n, err := strconv.ParseUint(string(args[2]), 10, 32)
			if err != nil {
				_ = sess.writeReply(errVal("ERR value is not an integer or out of range"))
				return false
			}
			count = uint32(n)
			multi = true
		}
		var (
			elems [][]byte
			err   error
		)
		if cmd == "LPOP" {
			elems, err = kv.LPop(ctx, ns, string(args[1]), count)
		} else {
			elems, err = kv.RPop(ctx, ns, string(args[1]), count)
		}
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else if len(elems) == 0 {
			_ = sess.writeReply(nullVal())
		} else if !multi {
			_ = sess.writeReply(bulkVal(elems[0]))
		} else {
			out := make([]Value, len(elems))
			for i, e := range elems {
				out[i] = bulkVal(e)
			}
			_ = sess.writeReply(Value{Kind: KindArray, Array: out})
		}
	case "LRANGE":
		if len(args) != 4 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'lrange' command"))
			return false
		}
		start, err1 := strconv.ParseInt(string(args[2]), 10, 64)
		stop, err2 := strconv.ParseInt(string(args[3]), 10, 64)
		if err1 != nil || err2 != nil {
			_ = sess.writeReply(errVal("ERR value is not an integer or out of range"))
			return false
		}
		elems, err := kv.LRange(ctx, ns, string(args[1]), start, stop)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			out := make([]Value, len(elems))
			for i, e := range elems {
				out[i] = bulkVal(e)
			}
			_ = sess.writeReply(Value{Kind: KindArray, Array: out})
		}
	case "LLEN":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'llen' command"))
			return false
		}
		n, err := kv.LLen(ctx, ns, string(args[1]))
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "SADD", "SREM":
		if len(args) < 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for '" + strings.ToLower(cmd) + "' command"))
			return false
		}
		var (
			n   uint32
			err error
		)
		if cmd == "SADD" {
			n, err = kv.SAdd(ctx, ns, string(args[1]), args[2:])
		} else {
			n, err = kv.SRem(ctx, ns, string(args[1]), args[2:])
		}
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "SMEMBERS":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'smembers' command"))
			return false
		}
		members, err := kv.SMembers(ctx, ns, string(args[1]))
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			out := make([]Value, len(members))
			for i, m := range members {
				out[i] = bulkVal(m)
			}
			_ = sess.writeReply(Value{Kind: KindSet, Array: out})
		}
	case "SISMEMBER":
		if len(args) != 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'sismember' command"))
			return false
		}
		ok, err := kv.SIsMember(ctx, ns, string(args[1]), args[2])
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else if ok {
			_ = sess.writeReply(intVal(1))
		} else {
			_ = sess.writeReply(intVal(0))
		}
	case "ZADD":
		if len(args) < 4 || (len(args)-2)%2 != 0 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'zadd' command"))
			return false
		}
		members := make([]ZMember, 0, (len(args)-2)/2)
		for i := 2; i < len(args); i += 2 {
			sc, err := strconv.ParseFloat(string(args[i]), 64)
			if err != nil {
				_ = sess.writeReply(errVal("ERR value is not a valid float"))
				return false
			}
			members = append(members, ZMember{Score: sc, Member: args[i+1]})
		}
		n, err := kv.ZAdd(ctx, ns, string(args[1]), members)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "ZREM":
		if len(args) < 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'zrem' command"))
			return false
		}
		n, err := kv.ZRem(ctx, ns, string(args[1]), args[2:])
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "ZRANGEBYSCORE":
		if len(args) < 4 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'zrangebyscore' command"))
			return false
		}
		minV, minExcl, err1 := parseScoreBound(string(args[2]))
		maxV, maxExcl, err2 := parseScoreBound(string(args[3]))
		if err1 != nil || err2 != nil {
			_ = sess.writeReply(errVal("ERR min or max is not a float"))
			return false
		}
		opts := ZRangeOpts{Min: minV, Max: maxV, MinExcl: minExcl, MaxExcl: maxExcl}
		withScores := false
		for i := 4; i < len(args); i++ {
			opt := strings.ToUpper(string(args[i]))
			switch opt {
			case "WITHSCORES":
				withScores = true
			case "LIMIT":
				if i+2 >= len(args) {
					_ = sess.writeReply(errVal("ERR syntax error"))
					return false
				}
				off, errA := strconv.ParseUint(string(args[i+1]), 10, 32)
				lim, errB := strconv.ParseUint(string(args[i+2]), 10, 32)
				if errA != nil || errB != nil {
					_ = sess.writeReply(errVal("ERR value is not an integer or out of range"))
					return false
				}
				opts.Offset = uint32(off)
				opts.Limit = uint32(lim)
				i += 2
			}
		}
		members, err := kv.ZRangeByScore(ctx, ns, string(args[1]), opts)
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			var out []Value
			for _, m := range members {
				out = append(out, bulkVal(m.Member))
				if withScores {
					out = append(out, bulkStr(strconv.FormatFloat(m.Score, 'g', -1, 64)))
				}
			}
			_ = sess.writeReply(Value{Kind: KindArray, Array: out})
		}
	case "ZCARD":
		if len(args) != 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'zcard' command"))
			return false
		}
		n, err := kv.ZCard(ctx, ns, string(args[1]))
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "PUBLISH":
		if len(args) != 3 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'publish' command"))
			return false
		}
		n, err := kv.Publish(ctx, ns, string(args[1]), args[2])
		if err != nil {
			_ = sess.writeReply(errVal("ERR " + err.Error()))
		} else {
			_ = sess.writeReply(intVal(int64(n)))
		}
	case "SUBSCRIBE":
		if len(args) < 2 {
			_ = sess.writeReply(errVal("ERR wrong number of arguments for 'subscribe' command"))
			return false
		}
		for _, rawCh := range args[1:] {
			chName := string(rawCh)
			sub, err := kv.Subscribe(ctx, ns, chName)
			if err != nil {
				_ = sess.writeReply(errVal("ERR " + err.Error()))
				return false
			}
			sess.subsMu.Lock()
			if old, ok := sess.subs[chName]; ok {
				old.Close()
			}
			sess.subs[chName] = sub
			count := len(sess.subs)
			sess.subsMu.Unlock()

			pushKind := KindArray
			if sess.proto() >= 3 {
				pushKind = KindPush
			}
			_ = sess.writeReply(Value{
				Kind:  pushKind,
				Array: []Value{bulkStr("subscribe"), bulkStr(chName), intVal(int64(count))},
			})
			go func(channel string, sub *Subscription) {
				for msg := range sub.Messages {
					pk := KindArray
					if sess.proto() >= 3 {
						pk = KindPush
					}
					if err := sess.writeReply(Value{
						Kind:  pk,
						Array: []Value{bulkStr("message"), bulkStr(channel), bulkVal(msg.Payload)},
					}); err != nil {
						return
					}
				}
			}(chName, sub)
		}
	case "UNSUBSCRIBE":
		sess.subsMu.Lock()
		var targets []string
		if len(args) == 1 {
			for ch := range sess.subs {
				targets = append(targets, ch)
			}
			sort.Strings(targets)
		} else {
			for _, a := range args[1:] {
				targets = append(targets, string(a))
			}
		}
		sess.subsMu.Unlock()
		for _, chName := range targets {
			sess.subsMu.Lock()
			if sub, ok := sess.subs[chName]; ok {
				sub.Close()
				delete(sess.subs, chName)
			}
			rem := len(sess.subs)
			sess.subsMu.Unlock()
			pk := KindArray
			if sess.proto() >= 3 {
				pk = KindPush
			}
			_ = sess.writeReply(Value{
				Kind:  pk,
				Array: []Value{bulkStr("unsubscribe"), bulkStr(chName), intVal(int64(rem))},
			})
		}
	default:
		_ = sess.writeReply(errVal("ERR unknown command '" + strings.ToLower(cmd) + "'"))
	}
	return false
}

func (sess *session) handleAuth(ctx context.Context, args [][]byte) Value {
	if len(args) != 2 {
		return errVal("ERR AUTH requires <org>/<project> <token>")
	}
	if sess.srv.cfg.Auth == nil {
		return errVal(ErrAuthFailed.Error())
	}
	ns, err := sess.srv.cfg.Auth.Authenticate(ctx, string(args[0]), string(args[1]))
	if err != nil {
		return errVal(ErrAuthFailed.Error())
	}
	sess.authed = true
	sess.baseNS = ns
	return simpleStr("OK")
}

func (sess *session) handleHello(ctx context.Context, args [][]byte) Value {
	ver := sess.proto()
	i := 0
	if len(args) > 0 {
		v, err := strconv.Atoi(string(args[0]))
		if err != nil || (v != 2 && v != 3) {
			return errVal("NOPROTO unsupported protocol version")
		}
		ver = v
		i = 1
	}
	for i < len(args) {
		opt := strings.ToUpper(string(args[i]))
		switch opt {
		case "AUTH":
			if i+2 >= len(args) {
				return errVal("ERR syntax error in HELLO AUTH")
			}
			if sess.srv.cfg.Auth == nil {
				return errVal(ErrAuthFailed.Error())
			}
			ns, err := sess.srv.cfg.Auth.Authenticate(ctx, string(args[i+1]), string(args[i+2]))
			if err != nil {
				return errVal(ErrAuthFailed.Error())
			}
			sess.authed = true
			sess.baseNS = ns
			i += 3
		case "SETNAME":
			if i+1 >= len(args) {
				return errVal("ERR syntax error in HELLO SETNAME")
			}
			sess.name = string(args[i+1])
			i += 2
		default:
			return errVal("ERR syntax error in HELLO")
		}
	}
	sess.setProto(ver)
	return Value{
		Kind: KindMap,
		Map: []MapEntry{
			{Key: bulkStr("server"), Value: bulkStr("hanzo-resp")},
			{Key: bulkStr("version"), Value: bulkStr("1.0.0")},
			{Key: bulkStr("proto"), Value: intVal(int64(ver))},
			{Key: bulkStr("id"), Value: intVal(int64(sess.id))},
			{Key: bulkStr("mode"), Value: bulkStr("standalone")},
			{Key: bulkStr("role"), Value: bulkStr("master")},
		},
	}
}

func (sess *session) handleSet(ctx context.Context, ns string, args [][]byte) Value {
	if len(args) < 2 {
		return errVal("ERR wrong number of arguments for 'set' command")
	}
	key := string(args[0])
	val := args[1]
	var ttlMs uint64
	var flags uint8
	for i := 2; i < len(args); i++ {
		opt := strings.ToUpper(string(args[i]))
		switch opt {
		case "NX":
			flags |= SetFlagNX
		case "XX":
			flags |= SetFlagXX
		case "EX", "PX":
			if i+1 >= len(args) {
				return errVal("ERR syntax error")
			}
			n, err := strconv.ParseInt(string(args[i+1]), 10, 64)
			if err != nil || n <= 0 {
				return errVal("ERR invalid expire time in 'set' command")
			}
			if opt == "EX" {
				ttlMs = uint64(n) * 1000
			} else {
				ttlMs = uint64(n)
			}
			i++
		default:
			return errVal("ERR syntax error")
		}
	}
	if flags&(SetFlagNX|SetFlagXX) == (SetFlagNX | SetFlagXX) {
		return errVal("ERR XX and NX options at the same time are not compatible")
	}
	ok, err := sess.srv.cfg.Backend.Set(ctx, ns, key, val, ttlMs, flags)
	if err != nil {
		return errVal("ERR " + err.Error())
	}
	if !ok {
		return nullVal()
	}
	return simpleStr("OK")
}

func parseScoreBound(raw string) (float64, bool, error) {
	excl := false
	if strings.HasPrefix(raw, "(") {
		excl = true
		raw = raw[1:]
	}
	switch strings.ToLower(raw) {
	case "-inf":
		return math.Inf(-1), excl, nil
	case "+inf", "inf":
		return math.Inf(1), excl, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	return v, excl, err
}

// ---- Thread-Safe In-Memory Backend (Unit Tests) ----

type memEntry struct {
	val       []byte
	hash      map[string][]byte
	list      [][]byte
	set       map[string]struct{}
	zset      map[string]float64
	expiresAt time.Time
}

// MemoryBackend implements Backend in memory with strict per-namespace isolation.
type MemoryBackend struct {
	mu      sync.RWMutex
	data    map[string]map[string]*memEntry
	subs    map[subKey]map[uint64]chan PubSubMessage
	nextSub atomic.Uint64
}

var _ Backend = (*MemoryBackend)(nil)

// NewMemoryBackend creates an empty in-memory Backend for tests.
func NewMemoryBackend() *MemoryBackend {
	return &MemoryBackend{
		data: make(map[string]map[string]*memEntry),
		subs: make(map[subKey]map[uint64]chan PubSubMessage),
	}
}

func (m *MemoryBackend) Close() error { return nil }

func (m *MemoryBackend) nsMapLocked(ns string, create bool) map[string]*memEntry {
	mp := m.data[ns]
	if mp == nil && create {
		mp = make(map[string]*memEntry)
		m.data[ns] = mp
	}
	return mp
}

func (m *MemoryBackend) getLiveLocked(ns, key string) *memEntry {
	mp := m.data[ns]
	if mp == nil {
		return nil
	}
	e := mp[key]
	if e == nil {
		return nil
	}
	if !e.expiresAt.IsZero() && time.Now().After(e.expiresAt) {
		delete(mp, key)
		return nil
	}
	return e
}

func (m *MemoryBackend) Get(_ context.Context, ns, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.val == nil {
		return nil, false, nil
	}
	out := make([]byte, len(e.val))
	copy(out, e.val)
	return out, true, nil
}

func (m *MemoryBackend) Set(_ context.Context, ns, key string, val []byte, ttlMs uint64, flags uint8) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing := m.getLiveLocked(ns, key)
	if flags&SetFlagNX != 0 && existing != nil {
		return false, nil
	}
	if flags&SetFlagXX != 0 && existing == nil {
		return false, nil
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	e := &memEntry{val: cp}
	if ttlMs > 0 {
		e.expiresAt = time.Now().Add(time.Duration(ttlMs) * time.Millisecond)
	}
	m.nsMapLocked(ns, true)[key] = e
	return true, nil
}

func (m *MemoryBackend) Del(_ context.Context, ns string, keys []string) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n uint32
	for _, k := range keys {
		if m.getLiveLocked(ns, k) != nil {
			delete(m.data[ns], k)
			n++
		}
	}
	return n, nil
}

func (m *MemoryBackend) IncrBy(_ context.Context, ns, key string, delta int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur int64
	if e := m.getLiveLocked(ns, key); e != nil && e.val != nil {
		v, err := strconv.ParseInt(string(e.val), 10, 64)
		if err != nil {
			return 0, ErrNotInteger
		}
		cur = v
	}
	next := cur + delta
	m.nsMapLocked(ns, true)[key] = &memEntry{val: []byte(strconv.FormatInt(next, 10))}
	return next, nil
}

func (m *MemoryBackend) PExpire(_ context.Context, ns, key string, ttlMs uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		return false, nil
	}
	if ttlMs == 0 {
		delete(m.data[ns], key)
		return true, nil
	}
	e.expiresAt = time.Now().Add(time.Duration(ttlMs) * time.Millisecond)
	return true, nil
}

func (m *MemoryBackend) PTTL(_ context.Context, ns, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		return -2, nil
	}
	if e.expiresAt.IsZero() {
		return -1, nil
	}
	rem := time.Until(e.expiresAt).Milliseconds()
	if rem < 0 {
		return -2, nil
	}
	return rem, nil
}

func (m *MemoryBackend) Exists(_ context.Context, ns, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getLiveLocked(ns, key) != nil, nil
}

func (m *MemoryBackend) MGet(ctx context.Context, ns string, keys []string) ([]MGetItem, error) {
	out := make([]MGetItem, len(keys))
	for i, k := range keys {
		v, ok, err := m.Get(ctx, ns, k)
		if err != nil {
			return nil, err
		}
		out[i] = MGetItem{Found: ok, Value: v}
	}
	return out, nil
}

func (m *MemoryBackend) MSet(ctx context.Context, ns string, items []KVItem) error {
	for _, it := range items {
		if _, err := m.Set(ctx, ns, it.Key, it.Value, 0, 0); err != nil {
			return err
		}
	}
	return nil
}

func (m *MemoryBackend) Scan(_ context.Context, ns, prefix, cursor string, limit uint32) (string, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mp := m.data[ns]
	var keys []string
	for k := range mp {
		if m.getLiveLocked(ns, k) == nil {
			continue
		}
		if prefix != "" && !strings.HasPrefix(k, prefix) {
			continue
		}
		if cursor != "" && k <= cursor {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if limit > 0 && uint32(len(keys)) > limit {
		next := keys[limit-1]
		return next, keys[:limit], nil
	}
	return "", keys, nil
}

func (m *MemoryBackend) CAS(_ context.Context, ns, key string, hasExpected bool, expected, newVal []byte, ttlMs uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if hasExpected {
		if e == nil || subtle.ConstantTimeCompare(e.val, expected) != 1 {
			return false, nil
		}
	} else if e != nil {
		return false, nil
	}
	cp := make([]byte, len(newVal))
	copy(cp, newVal)
	ne := &memEntry{val: cp}
	if ttlMs > 0 {
		ne.expiresAt = time.Now().Add(time.Duration(ttlMs) * time.Millisecond)
	}
	m.nsMapLocked(ns, true)[key] = ne
	return true, nil
}

func (m *MemoryBackend) HGet(_ context.Context, ns, key, field string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.hash == nil {
		return nil, false, nil
	}
	v, ok := e.hash[field]
	if !ok {
		return nil, false, nil
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, true, nil
}

func (m *MemoryBackend) HSet(_ context.Context, ns, key string, fields []HashField) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		e = &memEntry{hash: make(map[string][]byte)}
		m.nsMapLocked(ns, true)[key] = e
	}
	if e.hash == nil {
		e.hash = make(map[string][]byte)
	}
	var added uint32
	for _, f := range fields {
		if _, exists := e.hash[f.Field]; !exists {
			added++
		}
		cp := make([]byte, len(f.Value))
		copy(cp, f.Value)
		e.hash[f.Field] = cp
	}
	return added, nil
}

func (m *MemoryBackend) HDel(_ context.Context, ns, key string, fields []string) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.hash == nil {
		return 0, nil
	}
	var n uint32
	for _, f := range fields {
		if _, ok := e.hash[f]; ok {
			delete(e.hash, f)
			n++
		}
	}
	return n, nil
}

func (m *MemoryBackend) HGetAll(_ context.Context, ns, key string) ([]HashField, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.hash == nil {
		return nil, nil
	}
	keys := make([]string, 0, len(e.hash))
	for k := range e.hash {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]HashField, 0, len(keys))
	for _, k := range keys {
		cp := make([]byte, len(e.hash[k]))
		copy(cp, e.hash[k])
		out = append(out, HashField{Field: k, Value: cp})
	}
	return out, nil
}

func (m *MemoryBackend) LPush(_ context.Context, ns, key string, elems [][]byte) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		e = &memEntry{}
		m.nsMapLocked(ns, true)[key] = e
	}
	for _, el := range elems {
		cp := make([]byte, len(el))
		copy(cp, el)
		e.list = append([][]byte{cp}, e.list...)
	}
	return uint32(len(e.list)), nil
}

func (m *MemoryBackend) RPush(_ context.Context, ns, key string, elems [][]byte) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		e = &memEntry{}
		m.nsMapLocked(ns, true)[key] = e
	}
	for _, el := range elems {
		cp := make([]byte, len(el))
		copy(cp, el)
		e.list = append(e.list, cp)
	}
	return uint32(len(e.list)), nil
}

func (m *MemoryBackend) LPop(_ context.Context, ns, key string, count uint32) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || len(e.list) == 0 || count == 0 {
		return nil, nil
	}
	n := min(int(count), len(e.list))
	out := append([][]byte(nil), e.list[:n]...)
	e.list = e.list[n:]
	return out, nil
}

func (m *MemoryBackend) RPop(_ context.Context, ns, key string, count uint32) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || len(e.list) == 0 || count == 0 {
		return nil, nil
	}
	n := min(int(count), len(e.list))
	out := make([][]byte, n)
	for i := range n {
		out[i] = e.list[len(e.list)-1-i]
	}
	e.list = e.list[:len(e.list)-n]
	return out, nil
}

func (m *MemoryBackend) LRange(_ context.Context, ns, key string, start, stop int64) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || len(e.list) == 0 {
		return nil, nil
	}
	n := int64(len(e.list))
	if start < 0 {
		start = n + start
	}
	if stop < 0 {
		stop = n + stop
	}
	if start < 0 {
		start = 0
	}
	if stop >= n {
		stop = n - 1
	}
	if start > stop || start >= n {
		return nil, nil
	}
	out := make([][]byte, 0, stop-start+1)
	for i := start; i <= stop; i++ {
		cp := make([]byte, len(e.list[i]))
		copy(cp, e.list[i])
		out = append(out, cp)
	}
	return out, nil
}

func (m *MemoryBackend) LLen(_ context.Context, ns, key string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		return 0, nil
	}
	return uint64(len(e.list)), nil
}

func (m *MemoryBackend) SAdd(_ context.Context, ns, key string, members [][]byte) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		e = &memEntry{set: make(map[string]struct{})}
		m.nsMapLocked(ns, true)[key] = e
	}
	if e.set == nil {
		e.set = make(map[string]struct{})
	}
	var added uint32
	for _, mem := range members {
		k := string(mem)
		if _, ok := e.set[k]; !ok {
			e.set[k] = struct{}{}
			added++
		}
	}
	return added, nil
}

func (m *MemoryBackend) SRem(_ context.Context, ns, key string, members [][]byte) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.set == nil {
		return 0, nil
	}
	var n uint32
	for _, mem := range members {
		k := string(mem)
		if _, ok := e.set[k]; ok {
			delete(e.set, k)
			n++
		}
	}
	return n, nil
}

func (m *MemoryBackend) SMembers(_ context.Context, ns, key string) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.set == nil {
		return nil, nil
	}
	keys := make([]string, 0, len(e.set))
	for k := range e.set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][]byte, len(keys))
	for i, k := range keys {
		out[i] = []byte(k)
	}
	return out, nil
}

func (m *MemoryBackend) SIsMember(_ context.Context, ns, key string, member []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.set == nil {
		return false, nil
	}
	_, ok := e.set[string(member)]
	return ok, nil
}

func (m *MemoryBackend) ZAdd(_ context.Context, ns, key string, members []ZMember) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil {
		e = &memEntry{zset: make(map[string]float64)}
		m.nsMapLocked(ns, true)[key] = e
	}
	if e.zset == nil {
		e.zset = make(map[string]float64)
	}
	var added uint32
	for _, mem := range members {
		k := string(mem.Member)
		if _, ok := e.zset[k]; !ok {
			added++
		}
		e.zset[k] = mem.Score
	}
	return added, nil
}

func (m *MemoryBackend) ZRem(_ context.Context, ns, key string, members [][]byte) (uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.zset == nil {
		return 0, nil
	}
	var n uint32
	for _, mem := range members {
		k := string(mem)
		if _, ok := e.zset[k]; ok {
			delete(e.zset, k)
			n++
		}
	}
	return n, nil
}

func (m *MemoryBackend) ZRangeByScore(_ context.Context, ns, key string, opts ZRangeOpts) ([]ZMember, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.zset == nil {
		return nil, nil
	}
	var items []ZMember
	for k, sc := range e.zset {
		if opts.MinExcl {
			if sc <= opts.Min {
				continue
			}
		} else if sc < opts.Min {
			continue
		}
		if opts.MaxExcl {
			if sc >= opts.Max {
				continue
			}
		} else if sc > opts.Max {
			continue
		}
		items = append(items, ZMember{Score: sc, Member: []byte(k)})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Score != items[j].Score {
			return items[i].Score < items[j].Score
		}
		return string(items[i].Member) < string(items[j].Member)
	})
	if int(opts.Offset) >= len(items) {
		return nil, nil
	}
	items = items[opts.Offset:]
	if opts.Limit > 0 && uint32(len(items)) > opts.Limit {
		items = items[:opts.Limit]
	}
	return items, nil
}

func (m *MemoryBackend) ZCard(_ context.Context, ns, key string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.getLiveLocked(ns, key)
	if e == nil || e.zset == nil {
		return 0, nil
	}
	return uint64(len(e.zset)), nil
}

func (m *MemoryBackend) Publish(_ context.Context, ns, channel string, msg []byte) (uint32, error) {
	m.mu.RLock()
	group := m.subs[subKey{ns: ns, ch: channel}]
	var sent uint32
	for _, ch := range group {
		cp := make([]byte, len(msg))
		copy(cp, msg)
		select {
		case ch <- PubSubMessage{Namespace: ns, Channel: channel, Payload: cp}:
			sent++
		default:
		}
	}
	m.mu.RUnlock()
	return sent, nil
}

func (m *MemoryBackend) Subscribe(_ context.Context, ns, channel string) (*Subscription, error) {
	k := subKey{ns: ns, ch: channel}
	id := m.nextSub.Add(1)
	ch := make(chan PubSubMessage, 64)
	m.mu.Lock()
	if m.subs[k] == nil {
		m.subs[k] = make(map[uint64]chan PubSubMessage)
	}
	m.subs[k][id] = ch
	m.mu.Unlock()
	var once sync.Once
	return &Subscription{
		Namespace: ns,
		Channel:   channel,
		Messages:  ch,
		cancel: func() {
			once.Do(func() {
				m.mu.Lock()
				if group := m.subs[k]; group != nil {
					delete(group, id)
					if len(group) == 0 {
						delete(m.subs, k)
					}
				}
				m.mu.Unlock()
				close(ch)
			})
		},
	}, nil
}
