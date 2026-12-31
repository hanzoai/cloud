// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zapclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"zap-proto.io/go/transport"
)

// Exact wire constants matching hanzoai/kv/modules/zap/zap_protocol.h.
// Pure binary ZAP v1 KV protocol — zero HTTP, zero JSON anywhere on the wire.
const (
	zapKVMagic        = "ZAP\x00"
	zapKVVersion      = uint16(1)
	zapKVHeaderSize   = 16
	zapKVRootFixed    = 20 // request root: [0..3] db, [4..11] op ptr, [12..19] args ptr
	zapKVMsgTypeBin   = uint16(302)
	zapKVReqDB        = 0
	zapKVReqOp        = 4
	zapKVReqArgs      = 12
	zapKVRespStatus   = 0
	zapKVRespBody     = 4
	zapKVDefaultPort  = "9653"
	zapKVEmbeddedPort = "9182"
	zapKVMaxFrame     = 16 << 20 // 16 MiB bound on a single KV ZAP frame

	// Binary TLV tags matching ZAP_VAL_* in zap_protocol.h.
	ZAPValNull   byte = 0x00
	ZAPValString byte = 0x01
	ZAPValInt64  byte = 0x02
	ZAPValError  byte = 0x03
	ZAPValArray  byte = 0x04
	ZAPValBool   byte = 0x05
	ZAPValDouble byte = 0x06

	envKVZAPTLSCert       = "KV_ZAP_TLS_CERT"
	envKVZAPTLSKey        = "KV_ZAP_TLS_KEY"
	envKVZAPTLSCA         = "KV_ZAP_TLS_CA"
	envKVZAPTLSServerName = "KV_ZAP_TLS_SERVER_NAME"

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDIR         = "HANZO_PQ_TLS_DIR"
	envHAQuasarTLSDir        = "HA_QUASAR_TLS_DIR"
)

// ErrNotFound is returned by ZAPClient.Get / HGet when the key or field does
// not exist on the Hanzo KV server (ZAP_VAL_NULL reply).
var ErrNotFound = errors.New("kv zap: not found")

// ZAPServerError is a structured application-level error returned by Hanzo KV's
// ZAP module (status != 200 or ZAP_VAL_ERROR). Because the server answered,
// circuit breakers keep closed on this error.
type ZAPServerError struct {
	Status  uint32
	Message string
}

func (e *ZAPServerError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("kv zap: status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("kv zap: status %d", e.Status)
}

// ZAPValue is a decoded binary TLV value returned by hanzoai/kv's ZAP module.
type ZAPValue struct {
	Kind   byte
	Bytes  []byte
	Int    int64
	Bool   bool
	Double float64
	Array  []ZAPValue
}

// IsZAPURL reports whether raw names a Hanzo KV Pure-PQ ZAP endpoint
// (zap://, zap+pq://, zap+purepq://, zap+zt://, zap+pq+zt://, or
// zap+purepq+zt://). Non-ZAP URLs (redis://, rediss://, kv://, kvs://) return
// false and stay on the RESP driver for safe rollout.
func IsZAPURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "zap://") ||
		strings.HasPrefix(s, "zap+pq://") ||
		strings.HasPrefix(s, "zap+purepq://") ||
		strings.HasPrefix(s, "zap+zt://") ||
		strings.HasPrefix(s, "zap+pq+zt://") ||
		strings.HasPrefix(s, "zap+purepq+zt://")
}

// ZAPOptions configures a Pure-PQ mTLS 1.3 Hanzo KV ZAP client.
// TLS is unconditionally pinned to Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
type ZAPOptions struct {
	Addr       string
	Username   string
	Password   string
	DB         int
	TLSConfig  *tls.Config
	CertFile   string
	KeyFile    string
	CAFile     string
	ServerName string
	Timeout    time.Duration
	MaxIdle    int
}

// ParseZAPURL parses a zap://, zap+pq://, or zap+purepq:// URL into ZAPOptions.
func ParseZAPURL(rawURL string) (ZAPOptions, error) {
	s := strings.TrimSpace(rawURL)
	if !IsZAPURL(s) {
		return ZAPOptions{}, fmt.Errorf("kv zap: unsupported scheme in %q", rawURL)
	}
	u, err := url.Parse(s)
	if err != nil {
		return ZAPOptions{}, fmt.Errorf("kv zap: parse url: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return ZAPOptions{}, fmt.Errorf("kv zap: missing host in %q", rawURL)
	}
	if svc, ok := cloudzt.ServiceName(s); ok && !cloudzt.IsHost(host) {
		host = svc + ".zt"
	}
	port := u.Port()
	if port == "" {
		if isEmbeddedHanzodHost(host) {
			port = zapKVEmbeddedPort
		} else {
			port = zapKVDefaultPort
		}
	}
	opts := ZAPOptions{
		Addr:    net.JoinHostPort(host, port),
		Timeout: 1500 * time.Millisecond,
	}
	if u.User != nil {
		opts.Username = u.User.Username()
		opts.Password, _ = u.User.Password()
	}
	if p := strings.TrimPrefix(u.Path, "/"); p != "" {
		db, err := strconv.Atoi(p)
		if err != nil || db < 0 {
			return ZAPOptions{}, fmt.Errorf("kv zap: invalid db %q", p)
		}
		opts.DB = db
	}
	if sn := strings.TrimSpace(u.Query().Get("server_name")); sn != "" {
		opts.ServerName = sn
	}
	return opts, nil
}

func resolveKVZAPTLSEnv(opts *ZAPOptions) error {
	cert := opts.CertFile
	if cert == "" {
		cert = env.First(envKVZAPTLSCert)
	}
	key := opts.KeyFile
	if key == "" {
		key = env.First(envKVZAPTLSKey)
	}
	ca := opts.CAFile
	if ca == "" {
		ca = env.First(envKVZAPTLSCA)
	}
	sn := opts.ServerName
	if sn == "" {
		sn = env.First(envKVZAPTLSServerName)
	}
	if cert == "" && key == "" && ca == "" &&
		env.First(envHanzoZAPTLSCert, envHanzoZAPTLSKey, envHanzoZAPTLSCA, envHanzoPQTLSDIR) == "" {
		if qdir := strings.TrimSpace(os.Getenv(envHAQuasarTLSDir)); qdir != "" {
			if p := filepath.Join(qdir, "ca.crt"); fileExists(p) {
				ca = p
			}
			c, k := filepath.Join(qdir, "tls.crt"), filepath.Join(qdir, "tls.key")
			if fileExists(c) && fileExists(k) {
				cert, key = c, k
			}
		}
	}
	resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{
		CertFile:   cert,
		KeyFile:    key,
		CAFile:     ca,
		ServerName: sn,
	})
	if err != nil {
		return fmt.Errorf("kv zap: %w", err)
	}
	opts.CertFile = resolved.CertFile
	opts.KeyFile = resolved.KeyFile
	opts.CAFile = resolved.CAFile
	opts.ServerName = resolved.ServerName
	return nil
}

func buildPurePQClientTLS(opts ZAPOptions) (*tls.Config, error) {
	if err := resolveKVZAPTLSEnv(&opts); err != nil {
		return nil, err
	}
	base := opts.TLSConfig.Clone()
	if base == nil {
		base = &tls.Config{}
	}
	if opts.CAFile != "" && base.RootCAs == nil {
		pemBytes, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("kv zap: read CA %s: %w", opts.CAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("kv zap: no valid certificates in CA %s", opts.CAFile)
		}
		base.RootCAs = pool
	}
	if opts.CertFile != "" && len(base.Certificates) == 0 {
		pair, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("kv zap: load client keypair (%s, %s): %w", opts.CertFile, opts.KeyFile, err)
		}
		base.Certificates = []tls.Certificate{pair}
	}
	// Fail-closed: validate every configured client certificate is FIPS 204 ML-DSA.
	for i := range base.Certificates {
		cert := &base.Certificates[i]
		if len(cert.Certificate) > 0 {
			for j, der := range cert.Certificate {
				parsed, err := x509.ParseCertificate(der)
				if err != nil {
					return nil, fmt.Errorf("%w: kv zap parse client cert[%d][%d]: %v", transport.ErrPurePQRequired, i, j, err)
				}
				if !transport.IsPQCert(parsed) {
					return nil, fmt.Errorf("%w: kv zap client cert[%d][%d] uses %v/%v, want FIPS 204 ML-DSA",
						transport.ErrPurePQRequired, i, j, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
				}
			}
		} else if cert.Leaf != nil && !transport.IsPQCert(cert.Leaf) {
			return nil, fmt.Errorf("%w: kv zap client cert[%d] uses %v/%v, want FIPS 204 ML-DSA",
				transport.ErrPurePQRequired, i, cert.Leaf.PublicKeyAlgorithm, cert.Leaf.SignatureAlgorithm)
		}
	}
	if base.ServerName == "" {
		if opts.ServerName != "" {
			base.ServerName = opts.ServerName
		} else if host, _, err := net.SplitHostPort(opts.Addr); err == nil && host != "" {
			if cloudzt.IsHost(host) && len(base.Certificates) > 0 {
				base.ServerName = cloudzt.MeshServerName(host, base.Certificates[0])
			} else {
				base.ServerName = host
			}
		}
	}
	// Unconditional Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
	return transport.PurePQTLSConfig(base), nil
}

// ZAPClient speaks Hanzo KV's native pure-binary ZAP protocol (:9653,
// ZAP_MSG_KV_BIN = 302, matching hanzoai/kv/modules/zap/zap_protocol.h &
// zap_module.c) unconditionally over Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA).
//
// Zero plaintext, zero HTTP, zero JSON anywhere on the wire.
// Connections are pooled across concurrent callers with keep-alive reuse.
type ZAPClient struct {
	addr    string
	db      uint32
	tlsCfg  *tls.Config
	timeout time.Duration
	maxIdle int

	mu        sync.Mutex
	idle      []*tls.Conn
	lastState *tls.ConnectionState
	closed    atomic.Bool
}

// OpenZAP parses a zap:// / zap+pq:// / zap+purepq:// URL and returns a
// Pure-PQ mTLS 1.3 Hanzo KV client.
func OpenZAP(rawURL string) (*ZAPClient, error) {
	opts, err := ParseZAPURL(rawURL)
	if err != nil {
		return nil, err
	}
	return NewZAPClient(opts)
}

// NewZAPClient constructs a Pure-PQ mTLS 1.3 Hanzo KV ZAP client.
func NewZAPClient(opts ZAPOptions) (*ZAPClient, error) {
	if strings.TrimSpace(opts.Addr) == "" {
		return nil, errors.New("kv zap: empty addr")
	}
	if opts.DB < 0 {
		return nil, fmt.Errorf("kv zap: invalid db %d", opts.DB)
	}
	tlsCfg, err := buildPurePQClientTLS(opts)
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	maxIdle := opts.MaxIdle
	if maxIdle <= 0 {
		maxIdle = max(4, transport.DefaultLanes()*2)
	}
	return &ZAPClient{
		addr:    opts.Addr,
		db:      uint32(opts.DB),
		tlsCfg:  tlsCfg,
		timeout: timeout,
		maxIdle: maxIdle,
	}, nil
}

// Close closes all idle Pure-PQ TLS connections and prevents future dials.
func (c *ZAPClient) Close() error {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	c.mu.Lock()
	conns := c.idle
	c.idle = nil
	c.mu.Unlock()
	var firstErr error
	for _, conn := range conns {
		if err := conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// TLSState returns the most recent verified Pure-PQ TLS 1.3 connection state.
func (c *ZAPClient) TLSState() *tls.ConnectionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastState == nil {
		return nil
	}
	cp := *c.lastState
	return &cp
}

func (c *ZAPClient) dialPurePQ(ctx context.Context) (*tls.Conn, error) {
	if c.closed.Load() {
		return nil, transport.ErrClosed
	}
	var (
		raw net.Conn
		err error
	)
	host, _, splitErr := net.SplitHostPort(c.addr)
	if splitErr == nil && cloudzt.IsHost(host) {
		dialCtx, cancel := context.WithTimeout(ctx, c.timeout)
		raw, err = cloudzt.DialContext(dialCtx, host)
		cancel()
	} else {
		dialer := &net.Dialer{Timeout: c.timeout}
		raw, err = dialer.DialContext(ctx, "tcp", c.addr)
	}
	if err != nil {
		return nil, fmt.Errorf("kv zap dial %s: %w", c.addr, err)
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	tc := tls.Client(raw, c.tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("kv zap pure-pq handshake %s: %w", c.addr, err)
	}
	st := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("kv zap pure-pq verify %s: %w", c.addr, err)
	}
	c.mu.Lock()
	c.lastState = &st
	c.mu.Unlock()
	return tc, nil
}

func (c *ZAPClient) getConn(ctx context.Context) (conn *tls.Conn, reused bool, err error) {
	if c.closed.Load() {
		return nil, false, transport.ErrClosed
	}
	c.mu.Lock()
	if n := len(c.idle); n > 0 {
		conn = c.idle[n-1]
		c.idle = c.idle[:n-1]
		c.mu.Unlock()
		return conn, true, nil
	}
	c.mu.Unlock()
	conn, err = c.dialPurePQ(ctx)
	return conn, false, err
}

func (c *ZAPClient) putConn(conn *tls.Conn) {
	if conn == nil {
		return
	}
	if c.closed.Load() {
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})
	c.mu.Lock()
	if len(c.idle) < c.maxIdle {
		c.idle = append(c.idle, conn)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	_ = conn.Close()
}

// EncodeZAPKVBinaryArgs encodes binary KV command arguments as:
// uint32 argc LE + argc * (uint32 len LE + raw bytes).
func EncodeZAPKVBinaryArgs(args [][]byte) []byte {
	if len(args) == 0 {
		return nil
	}
	size := 4
	for _, a := range args {
		size += 4 + len(a)
	}
	buf := make([]byte, size)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(args)))
	off := 4
	for _, a := range args {
		binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(a)))
		off += 4
		copy(buf[off:off+len(a)], a)
		off += len(a)
	}
	return buf
}

// encodeZAPKVRequest builds a pure binary ZAP v1 KV message (ZAP_MSG_KV_BIN = 302)
// matching hanzoai/kv/modules/zap/zap_protocol.h.
func encodeZAPKVRequest(db uint32, op string, argsBlob []byte) []byte {
	const rootOff = zapKVHeaderSize
	opOff := rootOff + zapKVRootFixed
	argsOff := opOff + len(op)
	total := (argsOff + len(argsBlob) + 7) &^ 7

	buf := make([]byte, total)
	copy(buf[0:4], zapKVMagic)
	binary.LittleEndian.PutUint16(buf[4:6], zapKVVersion)
	binary.LittleEndian.PutUint16(buf[6:8], zapKVMsgTypeBin)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(rootOff))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))

	binary.LittleEndian.PutUint32(buf[rootOff+zapKVReqDB:rootOff+zapKVReqDB+4], db)
	if len(op) > 0 {
		pos := rootOff + zapKVReqOp
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(opOff-pos)))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(len(op)))
		copy(buf[opOff:], op)
	}
	if len(argsBlob) > 0 {
		pos := rootOff + zapKVReqArgs
		binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(argsOff-pos)))
		binary.LittleEndian.PutUint32(buf[pos+4:pos+8], uint32(len(argsBlob)))
		copy(buf[argsOff:], argsBlob)
	}
	return buf
}

// decodeZAPKVResponse parses a pure binary ZAP v1 KV response matching zap_build_response.
func decodeZAPKVResponse(frame []byte) (status uint32, body []byte, err error) {
	if len(frame) < zapKVHeaderSize {
		return 0, nil, errors.New("kv zap: truncated header")
	}
	if string(frame[0:4]) != zapKVMagic {
		return 0, nil, fmt.Errorf("kv zap: invalid magic %q", frame[0:4])
	}
	if ver := binary.LittleEndian.Uint16(frame[4:6]); ver != zapKVVersion {
		return 0, nil, fmt.Errorf("kv zap: unsupported version %d", ver)
	}
	if mt := binary.LittleEndian.Uint16(frame[6:8]); mt != zapKVMsgTypeBin {
		return 0, nil, fmt.Errorf("kv zap: unsupported response msg_type %d (want %d)", mt, zapKVMsgTypeBin)
	}
	rootOff := binary.LittleEndian.Uint32(frame[8:12])
	total := binary.LittleEndian.Uint32(frame[12:16])
	if int(total) > len(frame) || rootOff+12 > total {
		return 0, nil, fmt.Errorf("kv zap: malformed frame (root=%d size=%d len=%d)", rootOff, total, len(frame))
	}
	status = binary.LittleEndian.Uint32(frame[rootOff+zapKVRespStatus : rootOff+zapKVRespStatus+4])
	pos := rootOff + zapKVRespBody
	rel := int32(binary.LittleEndian.Uint32(frame[pos : pos+4]))
	blen := binary.LittleEndian.Uint32(frame[pos+4 : pos+8])
	if rel == 0 || blen == 0 {
		return status, nil, nil
	}
	abs := int64(pos) + int64(rel)
	if abs < 0 || abs+int64(blen) > int64(total) {
		return 0, nil, fmt.Errorf("kv zap: body slice out of bounds (abs=%d len=%d total=%d)", abs, blen, total)
	}
	return status, frame[abs : abs+int64(blen)], nil
}

// EncodeZAPKVValue serializes a ZAPValue into binary TLV bytes (zero JSON).
func EncodeZAPKVValue(v ZAPValue) []byte {
	var out []byte
	return appendZAPKVValue(out, v)
}

func appendZAPKVValue(dst []byte, v ZAPValue) []byte {
	dst = append(dst, v.Kind)
	switch v.Kind {
	case ZAPValNull:
		return dst
	case ZAPValString, ZAPValError:
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(v.Bytes)))
		return append(dst, v.Bytes...)
	case ZAPValInt64:
		return binary.LittleEndian.AppendUint64(dst, uint64(v.Int))
	case ZAPValBool:
		if v.Bool {
			return append(dst, 1)
		}
		return append(dst, 0)
	case ZAPValDouble:
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(v.Double))
	case ZAPValArray:
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(v.Array)))
		for _, elem := range v.Array {
			dst = appendZAPKVValue(dst, elem)
		}
		return dst
	default:
		return dst
	}
}

// DecodeZAPKVValue parses a binary TLV value emitted by zap_module.c.
func DecodeZAPKVValue(b []byte) (ZAPValue, error) {
	if len(b) == 0 {
		return ZAPValue{Kind: ZAPValNull}, nil
	}
	v, rem, err := decodeZAPKVValueDepth(b, 0)
	if err != nil {
		return ZAPValue{}, err
	}
	if len(rem) != 0 {
		return ZAPValue{}, fmt.Errorf("kv zap: trailing %d bytes in TLV reply", len(rem))
	}
	return v, nil
}

func decodeZAPKVValueDepth(b []byte, depth int) (ZAPValue, []byte, error) {
	if depth > 32 {
		return ZAPValue{}, nil, errors.New("kv zap: TLV nesting depth exceeded")
	}
	if len(b) < 1 {
		return ZAPValue{}, nil, errors.New("kv zap: truncated TLV tag")
	}
	tag := b[0]
	b = b[1:]
	switch tag {
	case ZAPValNull:
		return ZAPValue{Kind: ZAPValNull}, b, nil
	case ZAPValString, ZAPValError:
		if len(b) < 4 {
			return ZAPValue{}, nil, errors.New("kv zap: truncated TLV string length")
		}
		n := binary.LittleEndian.Uint32(b[:4])
		b = b[4:]
		if uint64(n) > uint64(len(b)) {
			return ZAPValue{}, nil, fmt.Errorf("kv zap: truncated TLV string payload (%d > %d)", n, len(b))
		}
		cp := make([]byte, n)
		copy(cp, b[:n])
		return ZAPValue{Kind: tag, Bytes: cp}, b[n:], nil
	case ZAPValInt64:
		if len(b) < 8 {
			return ZAPValue{}, nil, errors.New("kv zap: truncated TLV int64")
		}
		v := int64(binary.LittleEndian.Uint64(b[:8]))
		return ZAPValue{Kind: ZAPValInt64, Int: v}, b[8:], nil
	case ZAPValBool:
		if len(b) < 1 {
			return ZAPValue{}, nil, errors.New("kv zap: truncated TLV bool")
		}
		return ZAPValue{Kind: ZAPValBool, Bool: b[0] != 0}, b[1:], nil
	case ZAPValDouble:
		if len(b) < 8 {
			return ZAPValue{}, nil, errors.New("kv zap: truncated TLV double")
		}
		d := math.Float64frombits(binary.LittleEndian.Uint64(b[:8]))
		return ZAPValue{Kind: ZAPValDouble, Double: d}, b[8:], nil
	case ZAPValArray:
		if len(b) < 4 {
			return ZAPValue{}, nil, errors.New("kv zap: truncated TLV array length")
		}
		count := binary.LittleEndian.Uint32(b[:4])
		b = b[4:]
		if int(count) > len(b) {
			return ZAPValue{}, nil, fmt.Errorf("kv zap: invalid TLV array count %d", count)
		}
		arr := make([]ZAPValue, count)
		for i := range count {
			var err error
			arr[i], b, err = decodeZAPKVValueDepth(b, depth+1)
			if err != nil {
				return ZAPValue{}, nil, err
			}
		}
		return ZAPValue{Kind: ZAPValArray, Array: arr}, b, nil
	default:
		return ZAPValue{}, nil, fmt.Errorf("kv zap: unknown TLV tag 0x%02x", tag)
	}
}

func readZAPKVFrame(r io.Reader) ([]byte, error) {
	var hdr [zapKVHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if string(hdr[0:4]) != zapKVMagic {
		return nil, fmt.Errorf("kv zap: invalid response magic %q", hdr[0:4])
	}
	if ver := binary.LittleEndian.Uint16(hdr[4:6]); ver != zapKVVersion {
		return nil, fmt.Errorf("kv zap: unsupported response version %d", ver)
	}
	total := binary.LittleEndian.Uint32(hdr[12:16])
	if total < zapKVHeaderSize+zapKVRootFixed || total > zapKVMaxFrame {
		return nil, fmt.Errorf("kv zap: invalid response size %d", total)
	}
	frame := make([]byte, total)
	copy(frame[:zapKVHeaderSize], hdr[:])
	if total > zapKVHeaderSize {
		if _, err := io.ReadFull(r, frame[zapKVHeaderSize:]); err != nil {
			return nil, err
		}
	}
	return frame, nil
}

func (c *ZAPClient) roundTrip(ctx context.Context, op string, args [][]byte) (uint32, ZAPValue, error) {
	if err := ctx.Err(); err != nil {
		return 0, ZAPValue{}, err
	}
	frame := encodeZAPKVRequest(c.db, op, EncodeZAPKVBinaryArgs(args))

	for attempt := 0; attempt < 2; attempt++ {
		conn, reused, err := c.getConn(ctx)
		if err != nil {
			return 0, ZAPValue{}, err
		}
		deadline, hasDeadline := ctx.Deadline()
		if !hasDeadline {
			deadline = time.Now().Add(c.timeout)
		}
		_ = conn.SetDeadline(deadline)

		if _, err := conn.Write(frame); err != nil {
			_ = conn.Close()
			if reused && attempt == 0 && ctx.Err() == nil {
				continue
			}
			return 0, ZAPValue{}, fmt.Errorf("kv zap write %s: %w", op, err)
		}
		respFrame, err := readZAPKVFrame(conn)
		if err != nil {
			_ = conn.Close()
			if reused && attempt == 0 && ctx.Err() == nil {
				continue
			}
			return 0, ZAPValue{}, fmt.Errorf("kv zap read %s: %w", op, err)
		}
		status, body, decErr := decodeZAPKVResponse(respFrame)
		if decErr != nil {
			_ = conn.Close()
			return 0, ZAPValue{}, decErr
		}
		val, tlvErr := DecodeZAPKVValue(body)
		if tlvErr != nil {
			_ = conn.Close()
			return 0, ZAPValue{}, tlvErr
		}
		c.putConn(conn)
		return status, val, nil
	}
	return 0, ZAPValue{}, errors.New("kv zap: exhausted retries")
}

// ZAPCmdReply holds the decoded binary TLV reply returned by hanzoai/kv.
type ZAPCmdReply struct {
	Value ZAPValue
}

// IsNull reports whether the reply is a KV null / nil value.
func (r ZAPCmdReply) IsNull() bool {
	return r.Value.Kind == ZAPValNull
}

// Bytes returns the raw bytes of a string/bulk reply without copying or escaping.
func (r ZAPCmdReply) Bytes() ([]byte, bool) {
	if r.Value.Kind != ZAPValString {
		return nil, false
	}
	return r.Value.Bytes, true
}

// String decodes a string or integer reply as a string.
func (r ZAPCmdReply) String() (string, error) {
	switch r.Value.Kind {
	case ZAPValString:
		return string(r.Value.Bytes), nil
	case ZAPValInt64:
		return strconv.FormatInt(r.Value.Int, 10), nil
	case ZAPValBool:
		return strconv.FormatBool(r.Value.Bool), nil
	case ZAPValNull:
		return "", ErrNotFound
	default:
		return "", fmt.Errorf("kv zap: unexpected TLV tag 0x%02x for string", r.Value.Kind)
	}
}

// Int64 decodes an integer reply (or decimal string reply).
func (r ZAPCmdReply) Int64() (int64, error) {
	switch r.Value.Kind {
	case ZAPValInt64:
		return r.Value.Int, nil
	case ZAPValString:
		return strconv.ParseInt(string(r.Value.Bytes), 10, 64)
	case ZAPValBool:
		if r.Value.Bool {
			return 1, nil
		}
		return 0, nil
	default:
		return 0, fmt.Errorf("kv zap: expected integer reply, got TLV tag 0x%02x", r.Value.Kind)
	}
}

// Int64Slice decodes an array of integers (e.g. Lua Spend/Quota results).
func (r ZAPCmdReply) Int64Slice() ([]int64, error) {
	if r.Value.Kind != ZAPValArray {
		return nil, fmt.Errorf("kv zap: expected array reply, got TLV tag 0x%02x", r.Value.Kind)
	}
	out := make([]int64, len(r.Value.Array))
	for i, elem := range r.Value.Array {
		n, err := (ZAPCmdReply{Value: elem}).Int64()
		if err != nil {
			return nil, err
		}
		out[i] = n
	}
	return out, nil
}

// StringSlice decodes an array of string/integer elements (e.g. Lua Join/Member/Members).
func (r ZAPCmdReply) StringSlice() ([]string, bool) {
	if r.Value.Kind != ZAPValArray {
		return nil, false
	}
	out := make([]string, len(r.Value.Array))
	for i, elem := range r.Value.Array {
		switch elem.Kind {
		case ZAPValString:
			out[i] = string(elem.Bytes)
		case ZAPValInt64:
			out[i] = strconv.FormatInt(elem.Int, 10)
		case ZAPValNull:
			out[i] = ""
		default:
			return nil, false
		}
	}
	return out, true
}

// NullableByteSlices decodes an array of nullable binary strings (e.g. MGET).
func (r ZAPCmdReply) NullableByteSlices() ([][]byte, bool) {
	if r.Value.Kind != ZAPValArray {
		return nil, false
	}
	out := make([][]byte, len(r.Value.Array))
	for i, elem := range r.Value.Array {
		switch elem.Kind {
		case ZAPValNull:
			out[i] = nil
		case ZAPValString:
			out[i] = elem.Bytes
		case ZAPValInt64:
			out[i] = []byte(strconv.FormatInt(elem.Int, 10))
		default:
			return nil, false
		}
	}
	return out, true
}

// DoBytes executes a generic Hanzo KV command over pure binary ZAP with
// binary-safe byte slice arguments.
func (c *ZAPClient) DoBytes(ctx context.Context, cmd string, args ...[]byte) (ZAPCmdReply, error) {
	status, val, err := c.roundTrip(ctx, cmd, args)
	if err != nil {
		return ZAPCmdReply{}, err
	}
	if val.Kind == ZAPValError {
		return ZAPCmdReply{}, &ZAPServerError{Status: status, Message: string(val.Bytes)}
	}
	if status != 200 {
		return ZAPCmdReply{}, &ZAPServerError{Status: status, Message: fmt.Sprintf("command %s failed", cmd)}
	}
	return ZAPCmdReply{Value: val}, nil
}

// Do executes a generic Hanzo KV command over pure binary ZAP.
func (c *ZAPClient) Do(ctx context.Context, cmd string, args ...string) (ZAPCmdReply, error) {
	bargs := make([][]byte, len(args))
	for i, a := range args {
		bargs[i] = []byte(a)
	}
	return c.DoBytes(ctx, cmd, bargs...)
}

// Ping verifies Hanzo KV reachability over Pure-PQ mTLS 1.3 binary ZAP.
func (c *ZAPClient) Ping(ctx context.Context) error {
	_, err := c.Do(ctx, "PING")
	return err
}

// Get fetches the binary value for key. Returns ErrNotFound when absent.
func (c *ZAPClient) Get(ctx context.Context, key string) ([]byte, error) {
	rep, err := c.Do(ctx, "GET", key)
	if err != nil {
		return nil, err
	}
	if rep.IsNull() {
		return nil, ErrNotFound
	}
	if b, ok := rep.Bytes(); ok {
		return b, nil
	}
	s, err := rep.String()
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}

// Set stores binary val under key, applying an atomic millisecond PX TTL when ttl > 0.
func (c *ZAPClient) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if ttl > 0 {
		ms := max(ttl.Milliseconds(), 1)
		_, err := c.DoBytes(ctx, "SET", []byte(key), val, []byte("PX"), []byte(strconv.FormatInt(ms, 10)))
		return err
	}
	_, err := c.DoBytes(ctx, "SET", []byte(key), val)
	return err
}

// SetNX sets key to val only if key does not already exist, applying ttl when > 0.
func (c *ZAPClient) SetNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	if ttl > 0 {
		ms := max(ttl.Milliseconds(), 1)
		rep, err := c.DoBytes(ctx, "SET", []byte(key), val, []byte("NX"), []byte("PX"), []byte(strconv.FormatInt(ms, 10)))
		if err != nil {
			return false, err
		}
		if rep.IsNull() {
			return false, nil
		}
		return true, nil
	}
	rep, err := c.DoBytes(ctx, "SETNX", []byte(key), val)
	if err != nil {
		return false, err
	}
	n, err := rep.Int64()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Del removes one or more keys and returns the number of deleted keys.
func (c *ZAPClient) Del(ctx context.Context, keys ...string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	rep, err := c.Do(ctx, "DEL", keys...)
	if err != nil {
		return 0, err
	}
	return rep.Int64()
}

// Expire sets a TTL on key (EXPIRE for whole seconds >= 1s, else PEXPIRE in ms).
func (c *ZAPClient) Expire(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	var (
		rep ZAPCmdReply
		err error
	)
	if ttl >= time.Second && ttl%time.Second == 0 {
		rep, err = c.Do(ctx, "EXPIRE", key, strconv.FormatInt(int64(ttl/time.Second), 10))
	} else {
		ms := max(ttl.Milliseconds(), 1)
		rep, err = c.Do(ctx, "PEXPIRE", key, strconv.FormatInt(ms, 10))
	}
	if err != nil {
		return false, err
	}
	n, err := rep.Int64()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Incr atomically increments key by 1 and returns the new value.
func (c *ZAPClient) Incr(ctx context.Context, key string) (int64, error) {
	rep, err := c.Do(ctx, "INCR", key)
	if err != nil {
		return 0, err
	}
	return rep.Int64()
}

// MGet returns values for keys in positional order (nil entry for missing keys).
func (c *ZAPClient) MGet(ctx context.Context, keys ...string) ([][]byte, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	rep, err := c.Do(ctx, "MGET", keys...)
	if err != nil {
		return nil, err
	}
	vals, ok := rep.NullableByteSlices()
	if !ok || len(vals) != len(keys) {
		return nil, fmt.Errorf("kv zap: unexpected MGET reply shape")
	}
	return vals, nil
}

// HSet sets field to val in hash key and returns the number of new fields added.
func (c *ZAPClient) HSet(ctx context.Context, key, field string, val []byte) (int64, error) {
	rep, err := c.DoBytes(ctx, "HSET", []byte(key), []byte(field), val)
	if err != nil {
		return 0, err
	}
	return rep.Int64()
}

// HGet returns the value of field in hash key, or ErrNotFound if absent.
func (c *ZAPClient) HGet(ctx context.Context, key, field string) ([]byte, error) {
	rep, err := c.Do(ctx, "HGET", key, field)
	if err != nil {
		return nil, err
	}
	if rep.IsNull() {
		return nil, ErrNotFound
	}
	if b, ok := rep.Bytes(); ok {
		return b, nil
	}
	s, err := rep.String()
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}

// HDel removes fields from hash key and returns the number of removed fields.
func (c *ZAPClient) HDel(ctx context.Context, key string, fields ...string) (int64, error) {
	if len(fields) == 0 {
		return 0, nil
	}
	args := make([]string, 0, 1+len(fields))
	args = append(args, key)
	args = append(args, fields...)
	rep, err := c.Do(ctx, "HDEL", args...)
	if err != nil {
		return 0, err
	}
	return rep.Int64()
}

// Eval runs a Lua script over pure binary ZAP via EVAL (binary-safe, unlimited args).
func (c *ZAPClient) Eval(ctx context.Context, script string, keys []string, args ...string) (ZAPCmdReply, error) {
	cmdArgs := make([]string, 0, 2+len(keys)+len(args))
	cmdArgs = append(cmdArgs, script, strconv.Itoa(len(keys)))
	cmdArgs = append(cmdArgs, keys...)
	cmdArgs = append(cmdArgs, args...)
	return c.Do(ctx, "EVAL", cmdArgs...)
}

const EnvHanzoPQTLSDIR = envHanzoPQTLSDIR

func ReadZAPKVFrame(r io.Reader) ([]byte, error) { return readZAPKVFrame(r) }
func EncodeZAPKVRequest(db uint32, op string, args [][]byte) []byte {
	return encodeZAPKVRequest(db, op, EncodeZAPKVBinaryArgs(args))
}
func DecodeZAPKVResponse(frame []byte) (uint32, []byte, error) { return decodeZAPKVResponse(frame) }
