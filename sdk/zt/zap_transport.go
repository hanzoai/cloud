// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

// Native zero-copy binary PQ ZAP wire message types (upper byte of ZAP Message
// Flags). Byte-identical to hanzo-ingress (pkg/server/service/zap_native_pq.go)
// and hanzoai/s3 (s3/zapserver/wire.go).
const (
	MsgTypeOpRequest   uint16 = 0x82
	MsgTypeOpResponse  uint16 = 0x83
	MsgTypeStreamFrame uint16 = 0x84
)

// Edge decision flags carried natively in OpRequest.EdgeFlags / OpResponse.EdgeFlags.
const (
	EdgeFlagRateLimitCharged uint32 = 1 << 0
	EdgeFlagBillingDecided   uint32 = 1 << 1
	EdgeFlagStreaming        uint32 = 1 << 2
)

// StreamFrame flags for incremental chunked/SSE binary ZAP streaming.
const (
	StreamFlagData   uint32 = 1 << 0
	StreamFlagEnd    uint32 = 1 << 1
	StreamFlagCancel uint32 = 1 << 2
	StreamFlagSSE    uint32 = 1 << 3
)

// Fixed aligned offsets for OpRequest / OpResponse / StreamFrame in lux.network/zap.
const (
	opReqIsAdmin     = 0  // bool   (1)
	opReqEdgeFlags   = 4  // uint32 (4)
	opReqPermissions = 8  // int64  (8)
	opReqOpID        = 16 // text   (8) -- "METHOD /path?query"
	opReqTenantID    = 24 // text   (8)
	opReqUserID      = 32 // text   (8)
	opReqStreamID    = 40 // text   (8)
	opReqHeaders     = 48 // bytes  (8) -- binary KV list
	opReqPayload     = 56 // bytes  (8) -- raw payload bytes
	opReqSlotSize    = 64

	opRespStatus    = 0  // uint32 (4)
	opRespEdgeFlags = 4  // uint32 (4)
	opRespHeaders   = 8  // bytes  (8) -- binary KV list
	opRespPayload   = 16 // bytes  (8) -- raw payload bytes
	opRespSlotSize  = 24

	sfSeq      = 0  // uint64 (8)
	sfFlags    = 8  // uint32 (4)
	sfStreamID = 16 // text   (8)
	sfData     = 24 // bytes  (8)
	sfSlotSize = 32
)

const (
	// DefaultMaxZAPFrameSize bounds a single native binary ZAP frame (64 MiB).
	DefaultMaxZAPFrameSize uint32 = 64 << 20

	defaultZAPDialTimeout  = 10 * time.Second
	defaultZAPMaxIdleConns = 64
	defaultZAPTLSCacheTTL  = 5 * time.Second
	zapConnReadBufSize     = 16 << 10
)

// ErrZapHTTPForbidden is returned fail-closed whenever legacy ZAP-HTTP/1.0
// schemes (zap-http://, zap+http://, zaphttp://) are requested.
var ErrZapHTTPForbidden = errors.New("zt zap: legacy ZAP-HTTP/1.0 transport is forbidden; use Pure Native Binary PQ ZAP (zap://)")

// ErrP256Banned is returned unconditionally whenever NIST P-256 (CurveP256 /
// SecP256r1MLKEM768 / elliptic.P256()) is encountered.
var ErrP256Banned = errors.New("zt zap: NIST P-256 (secp256r1) is strictly banned unconditionally")

// HeaderPair is a single binary-framed header key/value pair.
type HeaderPair struct {
	Key   string
	Value string
}

// OpRequest is the canonical zero-JSON typed binary ZAP operation request (0x82).
type OpRequest struct {
	OpID        string
	TenantID    string
	UserID      string
	IsAdmin     bool
	Permissions int64
	EdgeFlags   uint32
	StreamID    string
	Headers     []HeaderPair
	Payload     []byte
}

// OpResponse is the canonical zero-JSON typed binary ZAP operation response (0x83).
type OpResponse struct {
	Status    uint32
	EdgeFlags uint32
	Headers   []HeaderPair
	Payload   []byte
}

// StreamFrame is one incremental streaming chunk on a typed binary ZAP stream (0x84).
type StreamFrame struct {
	StreamID string
	Seq      uint64
	Flags    uint32
	Data     []byte
}

// EncodeHeadersBinary packs headers as [u16 count][u16 klen][key][u16 vlen][val]...
func EncodeHeadersBinary(dst []byte, pairs []HeaderPair) []byte {
	n := len(pairs)
	if n > 0xffff {
		n = 0xffff
	}
	dst = binary.LittleEndian.AppendUint16(dst, uint16(n))
	for i := 0; i < n; i++ {
		k, v := pairs[i].Key, pairs[i].Value
		if len(k) > 0xffff {
			k = k[:0xffff]
		}
		if len(v) > 0xffff {
			v = v[:0xffff]
		}
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(k)))
		dst = append(dst, k...)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(v)))
		dst = append(dst, v...)
	}
	return dst
}

// DecodeHeadersBinary unpacks a binary header buffer produced by EncodeHeadersBinary.
func DecodeHeadersBinary(src []byte) ([]HeaderPair, error) {
	if len(src) == 0 {
		return nil, nil
	}
	if len(src) < 2 {
		return nil, errors.New("zt zap: truncated binary headers count")
	}
	count := int(binary.LittleEndian.Uint16(src[:2]))
	off := 2
	out := make([]HeaderPair, 0, count)
	for i := 0; i < count; i++ {
		if off+2 > len(src) {
			return nil, errors.New("zt zap: truncated header key length")
		}
		kl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+kl+2 > len(src) {
			return nil, errors.New("zt zap: truncated header key")
		}
		k := string(src[off : off+kl])
		off += kl
		vl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+vl > len(src) {
			return nil, errors.New("zt zap: truncated header value")
		}
		v := string(src[off : off+vl])
		off += vl
		out = append(out, HeaderPair{Key: k, Value: v})
	}
	return out, nil
}

// BuildOpRequestBytes encodes req into raw lux.network/zap binary bytes (0x82).
func BuildOpRequestBytes(req OpRequest) []byte {
	hdrBytes := EncodeHeadersBinary(make([]byte, 0, len(req.Headers)*32+2), req.Headers)
	b := zaplib.NewBuilder(opReqSlotSize + len(req.OpID) + len(req.TenantID) + len(req.UserID) + len(req.StreamID) + len(hdrBytes) + len(req.Payload) + 64)
	ob := b.StartObject(opReqSlotSize)
	ob.SetBool(opReqIsAdmin, req.IsAdmin)
	ob.SetUint32(opReqEdgeFlags, req.EdgeFlags)
	ob.SetInt64(opReqPermissions, req.Permissions)
	ob.SetText(opReqOpID, req.OpID)
	ob.SetText(opReqTenantID, req.TenantID)
	ob.SetText(opReqUserID, req.UserID)
	ob.SetText(opReqStreamID, req.StreamID)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opReqHeaders, hdrBytes)
	}
	if len(req.Payload) > 0 {
		ob.SetBytes(opReqPayload, req.Payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeOpRequest << 8)
}

// ReadOpRequest decodes an OpRequest (0x82) from a parsed lux.network/zap Message.
func ReadOpRequest(msg *zaplib.Message) (OpRequest, error) {
	if msg == nil {
		return OpRequest{}, errors.New("zt zap: nil ZAP message")
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeOpRequest {
		return OpRequest{}, fmt.Errorf("zt zap: unexpected message type 0x%02x, want MsgTypeOpRequest (0x%02x)", mt, MsgTypeOpRequest)
	}
	root := msg.Root()
	hdrs, err := DecodeHeadersBinary(root.Bytes(opReqHeaders))
	if err != nil {
		return OpRequest{}, err
	}
	return OpRequest{
		IsAdmin:     root.Bool(opReqIsAdmin),
		EdgeFlags:   root.Uint32(opReqEdgeFlags),
		Permissions: root.Int64(opReqPermissions),
		OpID:        root.Text(opReqOpID),
		TenantID:    root.Text(opReqTenantID),
		UserID:      root.Text(opReqUserID),
		StreamID:    root.Text(opReqStreamID),
		Headers:     hdrs,
		Payload:     root.Bytes(opReqPayload),
	}, nil
}

// BuildOpResponseBytes encodes resp into raw lux.network/zap binary bytes (0x83).
func BuildOpResponseBytes(resp OpResponse) []byte {
	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}
	hdrBytes := EncodeHeadersBinary(make([]byte, 0, len(resp.Headers)*32+2), resp.Headers)
	b := zaplib.NewBuilder(opRespSlotSize + len(hdrBytes) + len(resp.Payload) + 64)
	ob := b.StartObject(opRespSlotSize)
	ob.SetUint32(opRespStatus, status)
	ob.SetUint32(opRespEdgeFlags, resp.EdgeFlags)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opRespHeaders, hdrBytes)
	}
	if len(resp.Payload) > 0 {
		ob.SetBytes(opRespPayload, resp.Payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeOpResponse << 8)
}

// ReadOpResponse decodes an OpResponse (0x83) from a parsed lux.network/zap Message.
func ReadOpResponse(msg *zaplib.Message) (OpResponse, error) {
	if msg == nil {
		return OpResponse{}, errors.New("zt zap: nil ZAP message")
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeOpResponse {
		return OpResponse{}, fmt.Errorf("zt zap: unexpected message type 0x%02x, want MsgTypeOpResponse (0x%02x)", mt, MsgTypeOpResponse)
	}
	root := msg.Root()
	hdrs, err := DecodeHeadersBinary(root.Bytes(opRespHeaders))
	if err != nil {
		return OpResponse{}, err
	}
	return OpResponse{
		Status:    root.Uint32(opRespStatus),
		EdgeFlags: root.Uint32(opRespEdgeFlags),
		Headers:   hdrs,
		Payload:   root.Bytes(opRespPayload),
	}, nil
}

// BuildStreamFrameBytes encodes f into raw lux.network/zap binary bytes (0x84).
func BuildStreamFrameBytes(f StreamFrame) []byte {
	b := zaplib.NewBuilder(sfSlotSize + len(f.StreamID) + len(f.Data) + 32)
	ob := b.StartObject(sfSlotSize)
	ob.SetUint64(sfSeq, f.Seq)
	ob.SetUint32(sfFlags, f.Flags)
	ob.SetText(sfStreamID, f.StreamID)
	if len(f.Data) > 0 {
		ob.SetBytes(sfData, f.Data)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeStreamFrame << 8)
}

// ReadStreamFrame decodes a StreamFrame (0x84) from a parsed lux.network/zap Message.
func ReadStreamFrame(msg *zaplib.Message) (StreamFrame, error) {
	if msg == nil {
		return StreamFrame{}, errors.New("zt zap: nil ZAP message")
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeStreamFrame {
		return StreamFrame{}, fmt.Errorf("zt zap: unexpected message type 0x%02x, want MsgTypeStreamFrame (0x%02x)", mt, MsgTypeStreamFrame)
	}
	root := msg.Root()
	return StreamFrame{
		Seq:      root.Uint64(sfSeq),
		Flags:    root.Uint32(sfFlags),
		StreamID: root.Text(sfStreamID),
		Data:     root.Bytes(sfData),
	}, nil
}

// ReadZapFrameInto reads one [4-byte big-endian uint32 len][lux.network/zap bytes]
// frame from r into buf, reusing buf when capacity permits.
func ReadZapFrameInto(r *bufio.Reader, buf []byte, maxFrame uint32) ([]byte, error) {
	if maxFrame == 0 {
		maxFrame = DefaultMaxZAPFrameSize
	}
	hdr, err := r.Peek(4)
	if err != nil {
		return buf, err
	}
	n := binary.BigEndian.Uint32(hdr)
	if _, err := r.Discard(4); err != nil {
		return buf, err
	}
	if n == 0 {
		return buf, errors.New("zt zap: zero-length frame")
	}
	if n > maxFrame {
		return buf, fmt.Errorf("zt zap: frame size %d exceeds max=%d", n, maxFrame)
	}
	if uint32(cap(buf)) < n {
		buf = make([]byte, n)
	} else {
		buf = buf[:n]
	}
	if _, err := io.ReadFull(r, buf); err != nil {
		return buf, err
	}
	return buf, nil
}

// WriteZapFrame writes [4-byte big-endian uint32 len][raw] to w in a single write.
func WriteZapFrame(w io.Writer, wbuf []byte, raw []byte) ([]byte, error) {
	if len(raw) == 0 || uint64(len(raw)) > uint64(DefaultMaxZAPFrameSize) {
		return wbuf, fmt.Errorf("zt zap: invalid outgoing frame size %d", len(raw))
	}
	wbuf = wbuf[:0]
	wbuf = binary.BigEndian.AppendUint32(wbuf, uint32(len(raw)))
	wbuf = append(wbuf, raw...)
	_, err := w.Write(wbuf)
	return wbuf, err
}

var nativeZAPSchemes = []string{
	"zap",
	"zaps",
	"zap+pq",
	"zap+purepq",
	"zap+native",
	"zap+native+pq",
	"zap+pq+zt",
	"zap+purepq+zt",
	"zap+native+pq+zt",
	"zap+zt",
}

var forbiddenZAPHTTPSchemes = []string{
	"zap-http",
	"zap+http",
	"zaphttp",
	"zap-http+pq",
	"zap+http+pq",
	"zaphttp+pq",
}

// IsZapHTTPScheme reports whether scheme names the deleted legacy ZAP-HTTP/1.0
// protocol, which is rejected fail-closed unconditionally.
func IsZapHTTPScheme(scheme string) bool {
	s := strings.ToLower(strings.TrimSpace(scheme))
	for _, f := range forbiddenZAPHTTPSchemes {
		if s == f {
			return true
		}
	}
	return false
}

// DefaultZAPAddr ensures addr carries a port, defaulting to DefaultZAPPort
// ("9999", HIP-0114) when none is specified while preserving any explicit
// :port verbatim.
func DefaultZAPAddr(addr string) string {
	s := strings.TrimSpace(addr)
	if s == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(s); err == nil {
		if port != "" {
			return s
		}
		return net.JoinHostPort(host, DefaultZAPPort)
	}
	host := strings.TrimPrefix(strings.TrimSuffix(s, "]"), "[")
	return net.JoinHostPort(host, DefaultZAPPort)
}

// ResolveZAPTarget resolves a zap:// (or fleet cutover zap+*://) URL or
// host[:port] into its host and port, defaulting port-less endpoints to
// DefaultZAPPort ("9999", HIP-0114) and preserving explicit :port verbatim.
func ResolveZAPTarget(raw string) (host, port string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("zt zap: empty target")
	}
	if strings.Contains(s, "://") {
		u, perr := neturl.Parse(s)
		if perr != nil {
			return "", "", fmt.Errorf("zt zap: parse %q: %w", s, perr)
		}
		if IsZapHTTPScheme(u.Scheme) {
			return "", "", fmt.Errorf("%w: scheme=%q", ErrZapHTTPForbidden, u.Scheme)
		}
		if !IsZAPScheme(u.Scheme) {
			return "", "", fmt.Errorf("zt zap: unsupported scheme %q", u.Scheme)
		}
		h := u.Hostname()
		if h == "" {
			return "", "", fmt.Errorf("zt zap: empty host in %q", s)
		}
		p := u.Port()
		if p == "" {
			p = DefaultZAPPort
		}
		return h, p, nil
	}
	addr := DefaultZAPAddr(s)
	h, p, serr := net.SplitHostPort(addr)
	if serr != nil || h == "" {
		return "", "", fmt.Errorf("zt zap: invalid target %q", s)
	}
	return h, p, nil
}

// IsZAPScheme reports whether scheme targets Pure Native Binary PQ ZAP
// (canonical zap://, plus fleet cutover aliases zaps://, zap+pq://,
// zap+purepq://, zap+native://, zap+native+pq://, zap+zt://, zap+pq+zt://,
// zap+purepq+zt://, zap+native+pq+zt://).
func IsZAPScheme(scheme string) bool {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "zap", "zaps", "zap+pq", "zap+purepq", "zap+native", "zap+native+pq",
		"zap+pq+zt", "zap+purepq+zt", "zap+native+pq+zt", "zap+zt":
		return true
	default:
		return false
	}
}

var defaultPurePQZAP = NewPurePQZAPTransport()

// PurePQZAPRoundTripper returns the process-shared pooled Pure Native Binary
// PQ ZAP RoundTripper used by HTTPTransport, HTTPClient, and WrapZAPTransport.
func PurePQZAPRoundTripper() *PurePQZAPTransport { return defaultPurePQZAP }

type rejectZapHTTPRoundTripper struct{}

func (rejectZapHTTPRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	scheme := ""
	if req != nil && req.URL != nil {
		scheme = req.URL.Scheme
	}
	return nil, fmt.Errorf("%w: scheme=%q", ErrZapHTTPForbidden, scheme)
}

func registerZAPProtocols(tr *http.Transport, zt http.RoundTripper) {
	if tr == nil || zt == nil {
		return
	}
	for _, s := range nativeZAPSchemes {
		tr.RegisterProtocol(s, zt)
	}
	rej := rejectZapHTTPRoundTripper{}
	for _, s := range forbiddenZAPHTTPSchemes {
		tr.RegisterProtocol(s, rej)
	}
}

// WrapZAPTransport wraps base so any native PQ ZAP scheme routes through the
// process-shared Pure Native Binary PQ ZAP RoundTripper, legacy zap-http*://
// schemes fail closed, and all other schemes delegate to base (or
// http.DefaultTransport dynamically when base is nil).
func WrapZAPTransport(base http.RoundTripper) http.RoundTripper {
	if _, ok := base.(*zapDispatchTransport); ok {
		return base
	}
	return &zapDispatchTransport{base: base, zap: defaultPurePQZAP}
}

type zapDispatchTransport struct {
	base http.RoundTripper
	zap  http.RoundTripper
}

func (t *zapDispatchTransport) Unwrap() http.RoundTripper {
	if t.base != nil {
		return t.base
	}
	return http.DefaultTransport
}

func (t *zapDispatchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil {
		if IsZapHTTPScheme(req.URL.Scheme) {
			return nil, fmt.Errorf("%w: scheme=%q", ErrZapHTTPForbidden, req.URL.Scheme)
		}
		if IsZAPScheme(req.URL.Scheme) {
			return t.zap.RoundTrip(req)
		}
	}
	next := t.base
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req)
}

type nativePQPooledConn struct {
	c    net.Conn
	br   *bufio.Reader
	wbuf []byte
	rbuf []byte
}

type nativeZAPPool struct {
	addr  string
	ztSvc string

	mu   sync.Mutex
	idle []*nativePQPooledConn
}

type cachedZAPPQTLS struct {
	certFile, keyFile, caFile, serverName string
	certMod, keyMod, caMod                time.Time
	certSize, keySize, caSize             int64
	checkedAt                             time.Time
	cfg                                   *tls.Config
}

// PurePQZAPOptions configures optional credential env-var precedence, default
// SNI, injected TLS config, or ZT circuit dialing on PurePQZAPTransport.
type PurePQZAPOptions struct {
	CertEnvs          []string
	KeyEnvs           []string
	CAEnvs            []string
	ServerNameEnvs    []string
	DefaultServerName string
	Getenv            func(string) string
	TLSConfig         *tls.Config
	DialZT            func(context.Context, string) (net.Conn, error)
	DialContext       func(context.Context, string, string) (net.Conn, error)
}

// PurePQZAPTransport is a pooled http.RoundTripper carrying zero-JSON Pure
// Native Binary PQ ZAP (MsgTypeOpRequest 0x82 / MsgTypeOpResponse 0x83 /
// MsgTypeStreamFrame 0x84) directly over Strict Pure-PQ mTLS 1.3
// (ML-KEM-1024 + FIPS 204 ML-DSA-65 leaf / ML-DSA-65/87 CA, NextProtos nil).
//
// Targets on *.zt or zap+*+zt:// dial over the Hanzo Zero Trust fabric via
// DialContext before performing the Pure-PQ mTLS 1.3 handshake. Unary and
// incremental streaming (EdgeFlagStreaming + StreamFrame chunks) are both
// supported with zero buffering-until-EOF and immediate context cancellation.
//
// Security is fail-closed: classical TLS, hybrid downgrade, NIST P-256,
// non-ML-DSA certificates, missing credentials, and legacy ZAP-HTTP/1.0 are
// rejected unconditionally.
type PurePQZAPTransport struct {
	mu           sync.RWMutex
	pools        map[string]*nativeZAPPool
	maxIdleConns int
	maxFrame     uint32
	dialTimeout  time.Duration
	streamSeq    atomic.Uint64

	certEnvs          []string
	keyEnvs           []string
	caEnvs            []string
	serverNameEnvs    []string
	defaultServerName string
	getenvFn          func(string) string
	tlsConfig         *tls.Config
	dialZTFn          func(context.Context, string) (net.Conn, error)
	dialTCPFn         func(context.Context, string, string) (net.Conn, error)

	tlsMu       sync.RWMutex
	tlsCache    map[string]*cachedZAPPQTLS
	tlsCacheTTL time.Duration
	tlsLoads    atomic.Int64
}

// NewPurePQZAPTransport returns a pooled Pure Native Binary PQ ZAP RoundTripper
// loading credentials via ResolvePQTLSFiles (HANZO_ZAP_TLS_{CERT,KEY,CA},
// HANZO_PQ_TLS_DIR, and canonical /etc/hanzo/pq-zap-tls).
func NewPurePQZAPTransport() *PurePQZAPTransport {
	return NewPurePQZAPTransportWithOptions(PurePQZAPOptions{})
}

// NewPurePQZAPTransportWithOptions returns a pooled Pure Native Binary PQ ZAP
// RoundTripper configured with opts.
func NewPurePQZAPTransportWithOptions(opts PurePQZAPOptions) *PurePQZAPTransport {
	certEnvs := opts.CertEnvs
	if len(certEnvs) == 0 {
		certEnvs = []string{envHanzoZAPTLSCert}
	}
	keyEnvs := opts.KeyEnvs
	if len(keyEnvs) == 0 {
		keyEnvs = []string{envHanzoZAPTLSKey}
	}
	caEnvs := opts.CAEnvs
	if len(caEnvs) == 0 {
		caEnvs = []string{envHanzoZAPTLSCA}
	}
	serverNameEnvs := opts.ServerNameEnvs
	if len(serverNameEnvs) == 0 {
		serverNameEnvs = []string{"HANZO_ZAP_TLS_SERVER_NAME", envZAPTLSServerName}
	}
	return &PurePQZAPTransport{
		pools:             make(map[string]*nativeZAPPool),
		maxIdleConns:      defaultZAPMaxIdleConns,
		maxFrame:          DefaultMaxZAPFrameSize,
		dialTimeout:       defaultZAPDialTimeout,
		certEnvs:          certEnvs,
		keyEnvs:           keyEnvs,
		caEnvs:            caEnvs,
		serverNameEnvs:    serverNameEnvs,
		defaultServerName: strings.TrimSpace(opts.DefaultServerName),
		getenvFn:          opts.Getenv,
		tlsConfig:         opts.TLSConfig,
		dialZTFn:          opts.DialZT,
		dialTCPFn:         opts.DialContext,
		tlsCache:          make(map[string]*cachedZAPPQTLS),
		tlsCacheTTL:       defaultZAPTLSCacheTTL,
	}
}

// TLSLoads returns the number of fresh Pure-PQ TLS configs constructed by z.
func (z *PurePQZAPTransport) TLSLoads() int64 { return z.tlsLoads.Load() }

// ForTarget returns an http.RoundTripper that dials targetAddr over Pure Native
// Binary PQ ZAP while preserving the caller's original request Host and URI.
func (z *PurePQZAPTransport) ForTarget(targetAddr string) http.RoundTripper {
	return &zapTargetRoundTripper{base: z, targetAddr: targetAddr}
}

type zapTargetRoundTripper struct {
	base       *PurePQZAPTransport
	targetAddr string
}

func (t *zapTargetRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTripTo(req, t.targetAddr)
}

// RoundTrip sends req as a zero-JSON typed binary OpRequest (0x82) over Strict
// Pure-PQ mTLS 1.3 and decodes either a unary OpResponse (0x83) or an
// incremental streaming OpResponse(EdgeFlagStreaming) + StreamFrame (0x84) body.
func (z *PurePQZAPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("zt zap: nil request or URL")
	}
	return z.roundTripTo(req, req.URL.Host, false)
}

// RoundTripTo executes req against targetAddr over Pure Native Binary PQ ZAP
// while keeping req.Host / req.URL.Host as the logical Host header.
func (z *PurePQZAPTransport) RoundTripTo(req *http.Request, targetAddr string) (*http.Response, error) {
	return z.roundTripTo(req, targetAddr, true)
}

func (z *PurePQZAPTransport) roundTripTo(req *http.Request, addr string, explicitTarget bool) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("zt zap: nil request or URL")
	}
	if IsZapHTTPScheme(req.URL.Scheme) {
		return nil, fmt.Errorf("%w: scheme=%q", ErrZapHTTPForbidden, req.URL.Scheme)
	}
	if addr == "" {
		return nil, fmt.Errorf("zt zap: empty host in %q", req.URL.String())
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}

	dialAddr := DefaultZAPAddr(addr)
	svcURL := req.URL.Scheme + "://" + dialAddr
	if explicitTarget {
		if strings.Contains(addr, "://") {
			h, p, err := ResolveZAPTarget(addr)
			if err != nil {
				return nil, err
			}
			dialAddr = net.JoinHostPort(h, p)
			svcURL = addr
		} else {
			svcURL = "zap://" + dialAddr
		}
	}

	opReq, err := z.httpRequestToOp(req, dialAddr)
	if err != nil {
		return nil, err
	}
	wireBytes := BuildOpRequestBytes(opReq)
	if len(wireBytes) == 0 || uint64(len(wireBytes)) > uint64(z.frameLimit()) {
		return nil, fmt.Errorf("zt zap: invalid request frame size %d", len(wireBytes))
	}

	ztSvc, _ := ServiceName(svcURL)
	pool := z.poolFor(dialAddr, ztSvc)

	for attempt := 0; attempt < 2; attempt++ {
		pc, reused, err := z.acquireConn(ctx, pool, attempt > 0)
		if err != nil {
			return nil, err
		}
		resp, stale, err := z.roundTripOnce(ctx, req, pool, pc, wireBytes)
		if err == nil {
			return resp, nil
		}
		if attempt == 0 && reused && stale && ctx.Err() == nil {
			z.flushPoolIdle(pool)
			continue
		}
		return nil, err
	}
	return nil, errors.New("zt zap: exhausted retries")
}

func (z *PurePQZAPTransport) roundTripOnce(
	ctx context.Context,
	req *http.Request,
	pool *nativeZAPPool,
	pc *nativePQPooledConn,
	wireBytes []byte,
) (*http.Response, bool, error) {
	stop := context.AfterFunc(ctx, func() { _ = pc.c.Close() })
	abort := func(err error) (*http.Response, bool, error) {
		stop()
		_ = pc.c.Close()
		if ctx.Err() != nil {
			return nil, false, context.Cause(ctx)
		}
		return nil, isStaleZAPConnErr(err), err
	}

	if d, ok := ctx.Deadline(); ok {
		_ = pc.c.SetWriteDeadline(d)
	} else {
		_ = pc.c.SetWriteDeadline(time.Time{})
	}
	var err error
	pc.wbuf, err = WriteZapFrame(pc.c, pc.wbuf, wireBytes)
	if err != nil {
		return abort(fmt.Errorf("zt zap: write op request: %w", err))
	}

	if d, ok := ctx.Deadline(); ok {
		_ = pc.c.SetReadDeadline(d)
	} else {
		_ = pc.c.SetReadDeadline(time.Time{})
	}
	pc.rbuf, err = ReadZapFrameInto(pc.br, pc.rbuf, z.frameLimit())
	if err != nil {
		return abort(fmt.Errorf("zt zap: read op response: %w", err))
	}
	respMsg, err := zaplib.Parse(pc.rbuf)
	if err != nil {
		return abort(fmt.Errorf("zt zap: parse op response: %w", err))
	}
	opResp, err := ReadOpResponse(respMsg)
	if err != nil {
		return abort(err)
	}

	status := int(opResp.Status)
	if status == 0 {
		status = http.StatusOK
	}
	hdr := make(http.Header, len(opResp.Headers))
	for _, kv := range opResp.Headers {
		k := textproto.CanonicalMIMEHeaderKey(kv.Key)
		hdr[k] = append(hdr[k], kv.Value)
	}

	if opResp.EdgeFlags&EdgeFlagStreaming != 0 {
		sb := &nativeZAPStreamBody{
			z:       z,
			pool:    pool,
			pc:      pc,
			ctx:     ctx,
			stop:    stop,
			pending: append([]byte(nil), opResp.Payload...),
		}
		return &http.Response{
			StatusCode:    status,
			Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Proto:         "ZAP/1.0",
			ProtoMajor:    1,
			ProtoMinor:    0,
			Header:        hdr,
			Body:          sb,
			ContentLength: -1,
			Request:       req,
		}, false, nil
	}

	var bodyReader io.ReadCloser = http.NoBody
	payloadLen := len(opResp.Payload)
	if payloadLen > 0 {
		payload := make([]byte, payloadLen)
		copy(payload, opResp.Payload)
		bodyReader = io.NopCloser(bytes.NewReader(payload))
	}
	if !stop() {
		_ = pc.c.Close()
		return nil, false, context.Cause(ctx)
	}
	_ = pc.c.SetDeadline(time.Time{})
	z.releaseConn(pool, pc)

	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Proto:         "ZAP/1.0",
		ProtoMajor:    1,
		ProtoMinor:    0,
		Header:        hdr,
		Body:          bodyReader,
		ContentLength: int64(payloadLen),
		Request:       req,
	}, false, nil
}

type nativeZAPStreamBody struct {
	z       *PurePQZAPTransport
	pool    *nativeZAPPool
	pc      *nativePQPooledConn
	ctx     context.Context
	stop    func() bool
	pending []byte
	eof     bool
	closed  bool
	mu      sync.Mutex
}

func (b *nativeZAPStreamBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.pending) > 0 {
		n := copy(p, b.pending)
		b.pending = b.pending[n:]
		return n, nil
	}
	if b.eof {
		return 0, io.EOF
	}
	if b.closed {
		return 0, io.ErrClosedPipe
	}
	if err := b.ctx.Err(); err != nil {
		b.abortLocked()
		return 0, context.Cause(b.ctx)
	}

	for {
		if d, ok := b.ctx.Deadline(); ok {
			_ = b.pc.c.SetReadDeadline(d)
		} else {
			_ = b.pc.c.SetReadDeadline(time.Time{})
		}
		var err error
		b.pc.rbuf, err = ReadZapFrameInto(b.pc.br, b.pc.rbuf, b.z.frameLimit())
		if err != nil {
			b.abortLocked()
			if b.ctx.Err() != nil {
				return 0, context.Cause(b.ctx)
			}
			return 0, err
		}
		msg, err := zaplib.Parse(b.pc.rbuf)
		if err != nil {
			b.abortLocked()
			return 0, err
		}
		frame, err := ReadStreamFrame(msg)
		if err != nil {
			b.abortLocked()
			return 0, err
		}
		if frame.Flags&StreamFlagCancel != 0 {
			b.abortLocked()
			return 0, context.Canceled
		}
		if len(frame.Data) > 0 {
			n := copy(p, frame.Data)
			if n < len(frame.Data) {
				b.pending = append(b.pending[:0], frame.Data[n:]...)
			}
			if frame.Flags&StreamFlagEnd != 0 {
				b.finishCleanLocked()
			}
			return n, nil
		}
		if frame.Flags&StreamFlagEnd != 0 {
			b.finishCleanLocked()
			return 0, io.EOF
		}
	}
}

func (b *nativeZAPStreamBody) finishCleanLocked() {
	if b.eof {
		return
	}
	b.eof = true
	if b.pc != nil {
		if b.stop != nil && !b.stop() {
			_ = b.pc.c.Close()
		} else {
			_ = b.pc.c.SetDeadline(time.Time{})
			b.z.releaseConn(b.pool, b.pc)
		}
		b.pc = nil
	}
}

func (b *nativeZAPStreamBody) abortLocked() {
	b.closed = true
	b.eof = true
	if b.stop != nil {
		b.stop()
	}
	if b.pc != nil {
		_ = b.pc.c.Close()
		b.pc = nil
	}
}

const streamCloseDrainLimit = 64 << 10

func (b *nativeZAPStreamBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	if b.eof {
		b.closed = true
		return nil
	}
	// Drain a small trailing StreamFlagEnd (e.g. when json.NewDecoder stops at
	// '}' before reading the terminal End frame) so the Pure-PQ mTLS connection
	// returns cleanly to the idle pool instead of forcing a new PQ handshake.
	if b.pc != nil && b.ctx.Err() == nil {
		_ = b.pc.c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		drained := 0
		for drained <= streamCloseDrainLimit {
			var err error
			b.pc.rbuf, err = ReadZapFrameInto(b.pc.br, b.pc.rbuf, b.z.frameLimit())
			if err != nil {
				break
			}
			msg, err := zaplib.Parse(b.pc.rbuf)
			if err != nil {
				break
			}
			frame, err := ReadStreamFrame(msg)
			if err != nil {
				break
			}
			drained += len(frame.Data)
			if frame.Flags&StreamFlagEnd != 0 {
				b.closed = true
				b.finishCleanLocked()
				return nil
			}
			if frame.Flags&StreamFlagCancel != 0 {
				break
			}
		}
	}
	b.abortLocked()
	return nil
}

func (z *PurePQZAPTransport) frameLimit() uint32 {
	if z.maxFrame > 0 {
		return z.maxFrame
	}
	return DefaultMaxZAPFrameSize
}

func (z *PurePQZAPTransport) httpRequestToOp(req *http.Request, targetAddr string) (OpRequest, error) {
	maxBody := int64(z.frameLimit())
	var payload []byte
	if req.Body != nil && req.Body != http.NoBody {
		b, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
		_ = req.Body.Close()
		if err != nil {
			return OpRequest{}, fmt.Errorf("zt zap: read request body: %w", err)
		}
		if int64(len(b)) > maxBody {
			return OpRequest{}, fmt.Errorf("zt zap: request body exceeds max=%d", maxBody)
		}
		payload = b
	}

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	opID := method + " " + req.URL.RequestURI()

	var edgeFlags uint32
	if strings.Contains(req.Header.Get("Accept"), "text/event-stream") ||
		strings.Contains(req.URL.RawQuery, "stream=true") {
		edgeFlags |= EdgeFlagStreaming
	}

	pairs := make([]HeaderPair, 0, len(req.Header)+1)
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	if host == "" {
		host = targetAddr
	}
	if host != "" {
		pairs = append(pairs, HeaderPair{Key: "Host", Value: host})
	}
	for k, vals := range req.Header {
		ck := textproto.CanonicalMIMEHeaderKey(k)
		if ck == "Host" && host != "" {
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, HeaderPair{Key: ck, Value: v})
		}
	}

	var streamID string
	if edgeFlags&EdgeFlagStreaming != 0 {
		streamID = "s-" + strconv.FormatUint(z.streamSeq.Add(1), 10)
	}

	return OpRequest{
		OpID:      opID,
		EdgeFlags: edgeFlags,
		StreamID:  streamID,
		Headers:   pairs,
		Payload:   payload,
	}, nil
}

func (z *PurePQZAPTransport) poolFor(addr, ztSvc string) *nativeZAPPool {
	key := addr
	if ztSvc != "" {
		key = "zt://" + ztSvc + "|" + addr
	}
	z.mu.RLock()
	if p, ok := z.pools[key]; ok {
		z.mu.RUnlock()
		return p
	}
	z.mu.RUnlock()

	z.mu.Lock()
	defer z.mu.Unlock()
	if p, ok := z.pools[key]; ok {
		return p
	}
	p := &nativeZAPPool{addr: addr, ztSvc: ztSvc}
	z.pools[key] = p
	return p
}

func (z *PurePQZAPTransport) acquireConn(ctx context.Context, pool *nativeZAPPool, forceFresh bool) (*nativePQPooledConn, bool, error) {
	if !forceFresh {
		pool.mu.Lock()
		if n := len(pool.idle); n > 0 {
			pc := pool.idle[n-1]
			pool.idle[n-1] = nil
			pool.idle = pool.idle[:n-1]
			pool.mu.Unlock()
			return pc, true, nil
		}
		pool.mu.Unlock()
	}

	conn, err := z.dialPurePQ(ctx, pool.addr, pool.ztSvc)
	if err != nil {
		return nil, false, err
	}
	return &nativePQPooledConn{
		c:  conn,
		br: bufio.NewReaderSize(conn, zapConnReadBufSize),
	}, false, nil
}

func (z *PurePQZAPTransport) flushPoolIdle(pool *nativeZAPPool) {
	pool.mu.Lock()
	conns := pool.idle
	pool.idle = nil
	pool.mu.Unlock()
	for _, pc := range conns {
		_ = pc.c.Close()
	}
}

func (z *PurePQZAPTransport) releaseConn(pool *nativeZAPPool, pc *nativePQPooledConn) {
	maxIdle := z.maxIdleConns
	if maxIdle <= 0 {
		maxIdle = defaultZAPMaxIdleConns
	}
	pool.mu.Lock()
	if len(pool.idle) >= maxIdle {
		pool.mu.Unlock()
		_ = pc.c.Close()
		return
	}
	pool.idle = append(pool.idle, pc)
	pool.mu.Unlock()
}

func (z *PurePQZAPTransport) firstEnv(names []string) string {
	get := z.getenvFn
	if get == nil {
		get = os.Getenv
	}
	for _, n := range names {
		if v := strings.TrimSpace(get(n)); v != "" {
			return v
		}
	}
	return ""
}

func (z *PurePQZAPTransport) hardenInjectedTLS(addr, ztSvc string) (*tls.Config, error) {
	cacheKey := "injected|" + addr + "|" + ztSvc
	z.tlsMu.RLock()
	if cached := z.tlsCache[cacheKey]; cached != nil {
		cfg := cached.cfg
		z.tlsMu.RUnlock()
		return cfg, nil
	}
	z.tlsMu.RUnlock()

	z.tlsMu.Lock()
	defer z.tlsMu.Unlock()
	if cached := z.tlsCache[cacheKey]; cached != nil {
		return cached.cfg, nil
	}
	if z.tlsConfig.InsecureSkipVerify {
		return nil, errors.New("refusing InsecureSkipVerify on Pure-PQ ZAP transport")
	}
	for i := range z.tlsConfig.Certificates {
		if err := verifyZAPPQClientCert(z.tlsConfig.Certificates[i]); err != nil {
			return nil, err
		}
	}
	base := z.tlsConfig.Clone()
	base.MinVersion = tls.VersionTLS13
	base.MaxVersion = tls.VersionTLS13
	base.SessionTicketsDisabled = true
	base.NextProtos = nil
	if base.ServerName == "" {
		var cert tls.Certificate
		if len(base.Certificates) > 0 {
			cert = base.Certificates[0]
		}
		dialHost := ztSvc
		if dialHost == "" {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			dialHost = host
		}
		base.ServerName = MeshServerName(dialHost, cert)
	}
	cfg := transport.PurePQTLSConfig(base)
	prevVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := checkZAPTLSStateNoP256(&cs); err != nil {
			return fmt.Errorf("%w: %w", transport.ErrPurePQRequired, err)
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	z.tlsLoads.Add(1)
	z.tlsCache[cacheKey] = &cachedZAPPQTLS{cfg: cfg, checkedAt: time.Now()}
	return cfg, nil
}

func (z *PurePQZAPTransport) loadClientTLS(addr, ztSvc string) (*tls.Config, error) {
	if z.tlsConfig != nil {
		return z.hardenInjectedTLS(addr, ztSvc)
	}
	serverNameHint := z.firstEnv(z.serverNameEnvs)
	if serverNameHint == "" {
		serverNameHint = z.defaultServerName
	}
	resolved, err := ResolvePQTLSFiles(PQTLSFiles{
		CertFile:   z.firstEnv(z.certEnvs),
		KeyFile:    z.firstEnv(z.keyEnvs),
		CAFile:     z.firstEnv(z.caEnvs),
		ServerName: serverNameHint,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: zt zap: %w", transport.ErrPurePQRequired, err)
	}
	certFile, keyFile, caFile := resolved.CertFile, resolved.KeyFile, resolved.CAFile
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, fmt.Errorf("%w: zt zap requires Pure-PQ mTLS cert, key, and CA (set %s, %s, %s, %s, or mount %s)",
			transport.ErrPurePQRequired,
			strings.Join(z.certEnvs, "/"),
			strings.Join(z.keyEnvs, "/"),
			strings.Join(z.caEnvs, "/"),
			envHanzoPQTLSDir,
			DefaultPQTLSPath)
	}

	envServerName := resolved.ServerName
	cacheKey := addr + "|" + ztSvc + "|" + envServerName

	now := time.Now()
	ttl := z.tlsCacheTTL
	if ttl <= 0 {
		ttl = defaultZAPTLSCacheTTL
	}

	z.tlsMu.RLock()
	cached := z.tlsCache[cacheKey]
	if cached != nil &&
		cached.certFile == certFile && cached.keyFile == keyFile && cached.caFile == caFile &&
		now.Sub(cached.checkedAt) < ttl {
		cfg := cached.cfg
		z.tlsMu.RUnlock()
		return cfg, nil
	}
	z.tlsMu.RUnlock()

	z.tlsMu.Lock()
	defer z.tlsMu.Unlock()
	cached = z.tlsCache[cacheKey]
	if cached != nil &&
		cached.certFile == certFile && cached.keyFile == keyFile && cached.caFile == caFile &&
		now.Sub(cached.checkedAt) < ttl {
		return cached.cfg, nil
	}

	certSt, err := os.Stat(certFile)
	if err != nil {
		return nil, fmt.Errorf("zt zap: stat client cert %q: %w", certFile, err)
	}
	keySt, err := os.Stat(keyFile)
	if err != nil {
		return nil, fmt.Errorf("zt zap: stat client key %q: %w", keyFile, err)
	}
	caSt, err := os.Stat(caFile)
	if err != nil {
		return nil, fmt.Errorf("zt zap: stat CA %q: %w", caFile, err)
	}

	if cached != nil &&
		cached.certFile == certFile && cached.keyFile == keyFile && cached.caFile == caFile &&
		cached.certMod.Equal(certSt.ModTime()) && cached.certSize == certSt.Size() &&
		cached.keyMod.Equal(keySt.ModTime()) && cached.keySize == keySt.Size() &&
		cached.caMod.Equal(caSt.ModTime()) && cached.caSize == caSt.Size() {
		cached.checkedAt = now
		return cached.cfg, nil
	}

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("zt zap: load client keypair: %w", err)
	}
	if err := verifyZAPPQClientCert(cert); err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("zt zap: read CA %q: %w", caFile, err)
	}
	pool, err := parseZAPPQCAPool(caPEM)
	if err != nil {
		return nil, err
	}

	serverName := envServerName
	if serverName == "" {
		dialHost := ztSvc
		if dialHost == "" {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			dialHost = host
		}
		serverName = MeshServerName(dialHost, cert)
	}
	base := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{cert},
		RootCAs:                pool,
		ServerName:             serverName,
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	}
	cfg := transport.PurePQTLSConfig(base)
	prevVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := checkZAPTLSStateNoP256(&cs); err != nil {
			return fmt.Errorf("%w: %w", transport.ErrPurePQRequired, err)
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	z.tlsLoads.Add(1)
	z.tlsCache[cacheKey] = &cachedZAPPQTLS{
		certFile:   certFile,
		keyFile:    keyFile,
		caFile:     caFile,
		serverName: serverName,
		certMod:    certSt.ModTime(),
		keyMod:     keySt.ModTime(),
		caMod:      caSt.ModTime(),
		certSize:   certSt.Size(),
		keySize:    keySt.Size(),
		caSize:     caSt.Size(),
		checkedAt:  now,
		cfg:        cfg,
	}
	return cfg, nil
}

func (z *PurePQZAPTransport) dialPurePQ(ctx context.Context, addr, ztSvc string) (net.Conn, error) {
	tlsCfg, err := z.loadClientTLS(addr, ztSvc)
	if err != nil {
		return nil, err
	}

	dialTimeout := z.dialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultZAPDialTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	var rawConn net.Conn
	if ztSvc != "" {
		dialZT := z.dialZTFn
		if dialZT == nil {
			dialZT = DialContext
		}
		rawConn, err = dialZT(dctx, ztSvc)
		if err != nil {
			return nil, fmt.Errorf("zt zap: dial %s: %w", ztSvc, err)
		}
	} else if z.dialTCPFn != nil {
		rawConn, err = z.dialTCPFn(dctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
	} else {
		nd := &net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}
		rawConn, err = nd.DialContext(dctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		if tcp, ok := rawConn.(*net.TCPConn); ok {
			_ = tcp.SetNoDelay(true)
			_ = tcp.SetKeepAlive(true)
			_ = tcp.SetKeepAlivePeriod(30 * time.Second)
		}
	}

	tc := tls.Client(rawConn, tlsCfg)
	if err := tc.HandshakeContext(dctx); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	cs := tc.ConnectionState()
	if err := checkZAPTLSStateNoP256(&cs); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("%w: %w", transport.ErrPurePQRequired, err)
	}
	if err := transport.VerifyPurePQTLSState(&cs); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("zt zap: pure-pq verification failed: %w", err)
	}
	return tc, nil
}

// CloseIdleConnections closes all idle pooled native PQ ZAP connections.
func (z *PurePQZAPTransport) CloseIdleConnections() {
	z.mu.RLock()
	pools := make([]*nativeZAPPool, 0, len(z.pools))
	for _, p := range z.pools {
		pools = append(pools, p)
	}
	z.mu.RUnlock()

	for _, p := range pools {
		p.mu.Lock()
		conns := p.idle
		p.idle = nil
		p.mu.Unlock()
		for _, pc := range conns {
			_ = pc.c.Close()
		}
	}
}

// Close releases all pooled connections and clears cached TLS configs.
func (z *PurePQZAPTransport) Close() error {
	z.CloseIdleConnections()
	z.tlsMu.Lock()
	clear(z.tlsCache)
	z.tlsMu.Unlock()
	return nil
}

func isBannedP256PubKey(pub any) bool {
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return k != nil && k.Curve == elliptic.P256()
	case *ecdh.PublicKey:
		return k != nil && k.Curve() == ecdh.P256()
	default:
		return false
	}
}

func checkZAPTLSStateNoP256(st *tls.ConnectionState) error {
	if st == nil {
		return nil
	}
	if st.CurveID == tls.CurveP256 || st.CurveID == tls.SecP256r1MLKEM768 {
		return fmt.Errorf("%w: negotiated curve %v", ErrP256Banned, st.CurveID)
	}
	for i, cert := range st.PeerCertificates {
		if cert != nil && isBannedP256PubKey(cert.PublicKey) {
			return fmt.Errorf("%w: peer certificate[%d] uses NIST P-256", ErrP256Banned, i)
		}
	}
	return nil
}

func verifyStrictZAPMLDSACert(cert *x509.Certificate, isCA bool, label string) error {
	if cert == nil {
		return fmt.Errorf("%w: zt zap nil %s", transport.ErrPurePQRequired, label)
	}
	if isBannedP256PubKey(cert.PublicKey) {
		return fmt.Errorf("%w: %w: %s uses NIST P-256", ErrP256Banned, transport.ErrPurePQRequired, label)
	}
	if cert.PublicKeyAlgorithm != x509.MLDSA || !transport.IsPQCert(cert) {
		return fmt.Errorf("%w: zt zap %s uses %v/%v, want FIPS 204 ML-DSA",
			transport.ErrPurePQRequired, label, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
	}
	if pub, ok := cert.PublicKey.(*mldsa.PublicKey); ok && pub != nil {
		if isCA {
			if pub.Parameters() != mldsa.MLDSA65() && pub.Parameters() != mldsa.MLDSA87() {
				return fmt.Errorf("%w: zt zap %s CA must use ML-DSA-65 or ML-DSA-87", transport.ErrPurePQRequired, label)
			}
		} else if pub.Parameters() != mldsa.MLDSA65() && pub.Parameters() != mldsa.MLDSA87() {
			return fmt.Errorf("%w: zt zap %s leaf must use ML-DSA-65 or ML-DSA-87", transport.ErrPurePQRequired, label)
		}
	}
	return nil
}

func verifyZAPPQClientCert(cert tls.Certificate) error {
	if len(cert.Certificate) == 0 {
		if cert.Leaf != nil {
			return verifyStrictZAPMLDSACert(cert.Leaf, false, "client leaf")
		}
		return fmt.Errorf("%w: zt zap empty client certificate", transport.ErrPurePQRequired)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: zt zap parse client cert[%d]: %v", transport.ErrPurePQRequired, i, err)
		}
		if err := verifyStrictZAPMLDSACert(parsed, i > 0, fmt.Sprintf("client cert[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

func parseZAPPQCAPool(caPEM []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	rest := caPEM
	found := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: zt zap parse CA cert[%d]: %v", transport.ErrPurePQRequired, found, err)
		}
		if err := verifyStrictZAPMLDSACert(parsed, true, fmt.Sprintf("CA cert[%d]", found)); err != nil {
			return nil, err
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: zt zap CA bundle contains no certificates", transport.ErrPurePQRequired)
	}
	return pool, nil
}

func isStaleZAPConnErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "EOF") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "use of closed network connection")
}
