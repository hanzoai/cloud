// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package plane

import (
	"bufio"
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
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"hanzo.ai/fabric"
	zaplib "lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
	"zap-proto.io/zip"
)

const (
	envZAPTLSCert = "HANZO_ZAP_TLS_CERT"
	envZAPTLSKey  = "HANZO_ZAP_TLS_KEY"
	envZAPTLSCA   = "HANZO_ZAP_TLS_CA"

	zapHandshakeTimeout = 10 * time.Second
	zapConnReadBufSize  = 16 << 10
	maxNativeZAPFrame   = uint32(64 << 20)

	// Pure Native Binary PQ ZAP wire message types (upper byte of ZAP flags),
	// bit-identical to hanzo.ai/cloud/sdk/zt, hanzo-ingress, and hanzoai/s3.
	msgTypeOpRequest   uint16 = 0x82
	msgTypeOpResponse  uint16 = 0x83
	msgTypeStreamFrame uint16 = 0x84

	edgeFlagStreaming uint32 = 1 << 2
	streamFlagData    uint32 = 1 << 0
	streamFlagEnd     uint32 = 1 << 1
	streamFlagSSE     uint32 = 1 << 3

	// Fixed aligned offsets for OpRequest / OpResponse / StreamFrame in lux.network/zap.
	opReqIsAdmin     = 0
	opReqEdgeFlags   = 4
	opReqPermissions = 8
	opReqOpID        = 16
	opReqTenantID    = 24
	opReqUserID      = 32
	opReqStreamID    = 40
	opReqHeaders     = 48
	opReqPayload     = 56
	opReqSlotSize    = 64

	opRespStatus    = 0
	opRespEdgeFlags = 4
	opRespHeaders   = 8
	opRespPayload   = 16
	opRespSlotSize  = 24

	sfSeq      = 0
	sfFlags    = 8
	sfStreamID = 16
	sfData     = 24
	sfSlotSize = 32
)

// newPlaneZAPServer constructs the ZAP server for addr.
//
//   - Unix sockets delegate to zip.NewZAPServer unchanged (preserving SocketMode).
//   - TCP without HANZO_ZAP_TLS_*, HANZO_PQ_TLS_DIR, or canonical
//     /etc/hanzo/pq-zap-tls delegates to zip.NewZAPServer (preserving loopback
//     local dev and fail-closed non-loopback plaintext refusal).
//   - TCP with resolved Pure-PQ credentials (HANZO_ZAP_TLS_{CERT,KEY,CA},
//     HANZO_PQ_TLS_DIR, or fabric.DefaultPQTLSPath) serves unconditional
//     Pure Native Binary PQ ZAP (0x82/0x83/0x84, NextProtos nil) directly over
//     Strict Pure-PQ mTLS 1.3 (ML-KEM-1024 + FIPS 204 ML-DSA-65/87).
func newPlaneZAPServer(addr string, h fasthttp.RequestHandler) zip.Server {
	if Network(addr) == "unix" {
		return zip.NewZAPServer(addr, h)
	}
	certVal := strings.TrimSpace(os.Getenv(envZAPTLSCert))
	keyVal := strings.TrimSpace(os.Getenv(envZAPTLSKey))
	caVal := strings.TrimSpace(os.Getenv(envZAPTLSCA))
	if certVal == "" && keyVal == "" && caVal == "" {
		resolved, err := fabric.ResolvePQTLSFiles(fabric.PQTLSFiles{})
		if err != nil {
			return &nativePQZAPServer{
				addr:       addr,
				handler:    h,
				resolveErr: fmt.Errorf("plane: resolve ZAP Pure-PQ mTLS bundle for %q: %w", addr, err),
			}
		}
		if resolved.CertFile == "" && resolved.KeyFile == "" && resolved.CAFile == "" {
			if peerCfg := defaultRegisteredPeerTLS(); peerCfg != nil {
				return &nativePQZAPServer{
					addr:        addr,
					handler:     h,
					fallbackTLS: peerCfg,
				}
			}
			return zip.NewZAPServer(addr, h)
		}
		certVal, keyVal, caVal = resolved.CertFile, resolved.KeyFile, resolved.CAFile
	}
	return &nativePQZAPServer{
		addr:    addr,
		handler: h,
		certVal: certVal,
		keyVal:  keyVal,
		caVal:   caVal,
	}
}

type nativePQZAPServer struct {
	addr        string
	handler     fasthttp.RequestHandler
	certVal     string
	keyVal      string
	caVal       string
	fallbackTLS *tls.Config
	resolveErr  error

	mu      sync.Mutex
	ln      net.Listener
	conns   map[net.Conn]struct{}
	muxSrvs map[*zaptransport.Server]struct{}
	closed  bool
}

func (s *nativePQZAPServer) ListenAndServe() error {
	if s.resolveErr != nil {
		return s.resolveErr
	}
	var (
		tlsCfg *tls.Config
		err    error
	)
	if s.fallbackTLS != nil {
		tlsCfg = wrapPlaneServerTLS(s.fallbackTLS)
	} else {
		tlsCfg, err = loadPurePQServerTLSConfig(s.addr, s.certVal, s.keyVal, s.caVal)
		if err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	return s.serve(ln, tlsCfg)
}

func (s *nativePQZAPServer) serve(ln net.Listener, tlsCfg *tls.Config) error {
	if tlsCfg != nil && len(tlsCfg.NextProtos) == 0 {
		c := tlsCfg.Clone()
		c.NextProtos = []string{ZapStreamALPN}
		tlsCfg = c
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.ln = ln
	s.conns = make(map[net.Conn]struct{})
	s.muxSrvs = make(map[*zaptransport.Server]struct{})
	s.mu.Unlock()

	for {
		raw, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}
			var nerr net.Error
			if errors.As(err, &nerr) && nerr.Timeout() {
				continue
			}
			return err
		}
		go s.handleConn(raw, tlsCfg)
	}
}

var nativeCtxPool = sync.Pool{
	New: func() any { return new(fasthttp.RequestCtx) },
}

func (s *nativePQZAPServer) handleConn(raw net.Conn, tlsCfg *tls.Config) {
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}
	tc := tls.Server(raw, tlsCfg)
	ctx, cancel := context.WithTimeout(context.Background(), zapHandshakeTimeout)
	err := tc.HandshakeContext(ctx)
	cancel()
	if err != nil {
		_ = tc.Close()
		return
	}
	st := tc.ConnectionState()
	if err := checkPlaneTLSStateNoP256(&st); err != nil {
		_ = tc.Close()
		return
	}
	if err := zaptransport.VerifyPurePQTLSState(&st); err != nil {
		_ = tc.Close()
		return
	}
	if st.NegotiatedProtocol == ZapStreamALPN {
		s.handleTransitionStreamConn(tc)
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = tc.Close()
		return
	}
	s.conns[tc] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, tc)
		s.mu.Unlock()
		_ = tc.Close()
	}()

	peer := &peerAddrConn{local: tc.LocalAddr(), remote: tc.RemoteAddr()}
	certPeerID := tc.RemoteAddr().String()
	if len(st.PeerCertificates) > 0 && st.PeerCertificates[0] != nil && st.PeerCertificates[0].Subject.CommonName != "" {
		certPeerID = st.PeerCertificates[0].Subject.CommonName
	}
	br := bufio.NewReaderSize(tc, zapConnReadBufSize)

	// Peek the first 4 length bytes to distinguish lux.network/zap Node peers
	// (LE NodeID handshake len=80 -> 0x50 0x00 0x00 0x00, whose BE reading
	// 0x50000000 exceeds maxNativeZAPFrame) from Pure Native Binary PQ ZAP
	// OpRequest streams (BE len <= maxNativeZAPFrame).
	if hdr, perr := br.Peek(4); perr == nil {
		beLen := binary.BigEndian.Uint32(hdr)
		leLen := binary.LittleEndian.Uint32(hdr)
		if beLen > maxNativeZAPFrame && leLen >= zaplib.HeaderSize && leLen <= 4096 {
			s.serveZAPNodeConn(tc, br)
			return
		}
	} else {
		return
	}

	firstFrame := true
	var rbuf, wbuf []byte

	for {
		rbuf, err = readNativeZAPFrameInto(br, rbuf, maxNativeZAPFrame)
		if err != nil {
			return
		}
		if firstFrame {
			firstFrame = false
			if isTransitionZapHTTPRequest(rbuf) {
				s.serveTransitionZapHTTPConn(tc, br, rbuf)
				return
			}
		}
		msg, err := zaplib.Parse(rbuf)
		if err != nil {
			wbuf, _ = writeNativeZAPFrame(tc, wbuf, buildNativeOpResponse(fasthttp.StatusBadRequest, 0,
				[]nativeHeaderPair{{Key: "Content-Type", Value: "text/plain; charset=utf-8"}},
				[]byte("malformed ZAP frame: "+err.Error())))
			return
		}
		if mt := msg.Flags() >> 8; mt != msgTypeOpRequest {
			if h := lookupZAPHandler(mt); h != nil {
				respMsg, herr := invokeZAPHandlerSafe(context.Background(), h, ZAPMsgContext{
					PeerID: certPeerID,
					PQMTLS: true,
				}, msg)
				if herr == nil && respMsg != nil {
					wbuf, err = writeNativeZAPFrame(tc, wbuf, respMsg.Bytes())
					if err != nil {
						return
					}
				}
				continue
			}
		}
		opReq, err := readNativeOpRequest(msg)
		if err != nil {
			wbuf, _ = writeNativeZAPFrame(tc, wbuf, buildNativeOpResponse(fasthttp.StatusBadRequest, 0,
				[]nativeHeaderPair{{Key: "Content-Type", Value: "text/plain; charset=utf-8"}},
				[]byte("malformed OpRequest: "+err.Error())))
			continue
		}
		var writeErr error
		wbuf, writeErr = s.serveOp(tc, peer, opReq, wbuf)
		if writeErr != nil {
			return
		}
	}
}

func (s *nativePQZAPServer) serveZAPNodeConn(tc *tls.Conn, br *bufio.Reader) {
	hsBuf, err := readLEZAPFrameInto(br, nil, 4096)
	if err != nil {
		return
	}
	peerID, ok := zaplib.DecodeNodeIDHandshake(hsBuf)
	if !ok {
		return
	}
	var wbuf []byte
	wbuf, err = writeLEZAPFrame(tc, wbuf, zaplib.EncodeNodeIDHandshake("cloud-zap"))
	if err != nil {
		return
	}

	var rbuf []byte
	for {
		rbuf, err = readLEZAPFrameInto(br, rbuf, maxNativeZAPFrame)
		if err != nil {
			return
		}
		if reqID, flag, body, isCall := zaplib.UnwrapCorrelated(rbuf); isCall {
			if flag != zaplib.ReqFlagReq {
				continue
			}
			msg, perr := zaplib.Parse(body)
			if perr != nil {
				continue
			}
			h := lookupZAPHandler(msg.Flags() >> 8)
			if h == nil {
				continue
			}
			respMsg, herr := invokeZAPHandlerSafe(context.Background(), h, ZAPMsgContext{
				PeerID: peerID,
				PQMTLS: true,
			}, msg)
			if herr == nil && respMsg != nil {
				wbuf, err = writeLEZAPFrame(tc, wbuf, zaplib.WrapCorrelated(reqID, zaplib.ReqFlagResp, respMsg.Bytes()))
				if err != nil {
					return
				}
			}
			continue
		}

		msg, perr := zaplib.Parse(rbuf)
		if perr != nil {
			continue
		}
		h := lookupZAPHandler(msg.Flags() >> 8)
		if h == nil {
			continue
		}
		respMsg, herr := invokeZAPHandlerSafe(context.Background(), h, ZAPMsgContext{
			PeerID: peerID,
			PQMTLS: true,
		}, msg)
		if herr == nil && respMsg != nil {
			wbuf, err = writeLEZAPFrame(tc, wbuf, respMsg.Bytes())
			if err != nil {
				return
			}
		}
	}
}

func readLEZAPFrameInto(r *bufio.Reader, buf []byte, maxFrame uint32) ([]byte, error) {
	if maxFrame == 0 {
		maxFrame = maxNativeZAPFrame
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return buf, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 {
		return buf, errors.New("plane zap: zero-length LE frame")
	}
	if n > maxFrame {
		return buf, fmt.Errorf("plane zap: LE frame size %d exceeds max=%d", n, maxFrame)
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

func writeLEZAPFrame(w io.Writer, wbuf []byte, raw []byte) ([]byte, error) {
	if len(raw) == 0 || uint64(len(raw)) > uint64(maxNativeZAPFrame) {
		return wbuf, fmt.Errorf("plane zap: invalid outgoing LE frame size %d", len(raw))
	}
	wbuf = wbuf[:0]
	wbuf = binary.LittleEndian.AppendUint32(wbuf, uint32(len(raw)))
	wbuf = append(wbuf, raw...)
	_, err := w.Write(wbuf)
	return wbuf, err
}

func (s *nativePQZAPServer) serveOp(w io.Writer, peer net.Conn, opReq nativeOpRequest, wbuf []byte) ([]byte, error) {
	ctx := nativeCtxPool.Get().(*fasthttp.RequestCtx)
	ctx.Init2(peer, nil, false)
	defer func() {
		_ = ctx.Response.CloseBodyStream()
		ctx.Request.Reset()
		ctx.Response.Reset()
		nativeCtxPool.Put(ctx)
	}()

	method, uri, ok := strings.Cut(opReq.OpID, " ")
	if !ok {
		method = fasthttp.MethodGet
		uri = opReq.OpID
	}
	if method == "" {
		method = fasthttp.MethodGet
	}
	if uri == "" {
		uri = "/"
	}
	ctx.Request.Header.SetMethod(method)
	ctx.Request.SetRequestURI(uri)

	if len(opReq.Headers) > 0 {
		seen := make(map[string]struct{}, len(opReq.Headers))
		for _, kv := range opReq.Headers {
			if strings.EqualFold(kv.Key, "Host") {
				ctx.Request.Header.SetHost(kv.Value)
				continue
			}
			lk := strings.ToLower(kv.Key)
			if _, dup := seen[lk]; !dup {
				seen[lk] = struct{}{}
				ctx.Request.Header.Set(kv.Key, kv.Value)
			} else {
				ctx.Request.Header.Add(kv.Key, kv.Value)
			}
		}
	}
	if len(opReq.Payload) > 0 {
		ctx.Request.SetBodyRaw(opReq.Payload)
	}

	func() {
		defer func() {
			if r := recover(); r != nil {
				ctx.Response.Reset()
				ctx.Response.SetStatusCode(fasthttp.StatusInternalServerError)
				log.Printf("plane native-pq-zap: handler panic on %s %s: %v", ctx.Method(), ctx.RequestURI(), r)
			}
		}()
		s.dispatchHTTP(ctx)
	}()

	hdrs := collectFastHTTPRespHeaders(&ctx.Response.Header)
	status := uint32(ctx.Response.StatusCode())
	if status == 0 {
		status = fasthttp.StatusOK
	}

	if ctx.Response.IsBodyStream() {
		head := buildNativeOpResponse(status, edgeFlagStreaming, hdrs, nil)
		var err error
		wbuf, err = writeNativeZAPFrame(w, wbuf, head)
		if err != nil {
			return wbuf, err
		}
		chunkFlags := streamFlagData
		if strings.HasPrefix(strings.ToLower(string(ctx.Response.Header.ContentType())), "text/event-stream") {
			chunkFlags |= streamFlagSSE
		}
		cw := &nativeZAPStreamWriter{
			w:        w,
			wbuf:     wbuf,
			streamID: opReq.StreamID,
			flags:    chunkFlags,
		}
		err = ctx.Response.BodyWriteTo(cw)
		wbuf = cw.wbuf
		if err != nil {
			return wbuf, err
		}
		if cw.err != nil {
			return wbuf, cw.err
		}
		cw.seq++
		endBytes := buildNativeStreamFrame(opReq.StreamID, cw.seq, streamFlagEnd, nil)
		return writeNativeZAPFrame(w, wbuf, endBytes)
	}

	respBytes := buildNativeOpResponse(status, 0, hdrs, ctx.Response.Body())
	return writeNativeZAPFrame(w, wbuf, respBytes)
}

func (s *nativePQZAPServer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.conns = nil
	muxSrvs := make([]*zaptransport.Server, 0, len(s.muxSrvs))
	for ms := range s.muxSrvs {
		muxSrvs = append(muxSrvs, ms)
	}
	s.muxSrvs = nil
	s.mu.Unlock()

	var firstErr error
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			firstErr = err
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}
	for _, ms := range muxSrvs {
		_ = ms.Close()
	}
	return firstErr
}

type nativeZAPStreamWriter struct {
	w        io.Writer
	wbuf     []byte
	streamID string
	flags    uint32
	seq      uint64
	err      error
}

func (w *nativeZAPStreamWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	w.seq++
	raw := buildNativeStreamFrame(w.streamID, w.seq, w.flags, p)
	var err error
	w.wbuf, err = writeNativeZAPFrame(w.w, w.wbuf, raw)
	if err != nil {
		w.err = err
		return 0, err
	}
	return len(p), nil
}

type nativeHeaderPair struct {
	Key   string
	Value string
}

type nativeOpRequest struct {
	OpID     string
	StreamID string
	Headers  []nativeHeaderPair
	Payload  []byte
}

func collectFastHTTPRespHeaders(h *fasthttp.ResponseHeader) []nativeHeaderPair {
	pairs := make([]nativeHeaderPair, 0, 8)
	h.VisitAll(func(k, v []byte) {
		pairs = append(pairs, nativeHeaderPair{Key: string(k), Value: string(v)})
	})
	return pairs
}

func encodeNativeHeadersBinary(dst []byte, pairs []nativeHeaderPair) []byte {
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

func decodeNativeHeadersBinary(src []byte) ([]nativeHeaderPair, error) {
	if len(src) == 0 {
		return nil, nil
	}
	if len(src) < 2 {
		return nil, errors.New("plane zap: truncated binary headers count")
	}
	count := int(binary.LittleEndian.Uint16(src[:2]))
	off := 2
	out := make([]nativeHeaderPair, 0, count)
	for i := 0; i < count; i++ {
		if off+2 > len(src) {
			return nil, errors.New("plane zap: truncated header key length")
		}
		kl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+kl+2 > len(src) {
			return nil, errors.New("plane zap: truncated header key")
		}
		k := string(src[off : off+kl])
		off += kl
		vl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+vl > len(src) {
			return nil, errors.New("plane zap: truncated header value")
		}
		v := string(src[off : off+vl])
		off += vl
		out = append(out, nativeHeaderPair{Key: k, Value: v})
	}
	return out, nil
}

func readNativeOpRequest(msg *zaplib.Message) (nativeOpRequest, error) {
	if msg == nil {
		return nativeOpRequest{}, errors.New("plane zap: nil ZAP message")
	}
	if mt := msg.Flags() >> 8; mt != msgTypeOpRequest {
		return nativeOpRequest{}, fmt.Errorf("plane zap: unexpected message type 0x%02x, want 0x%02x", mt, msgTypeOpRequest)
	}
	root := msg.Root()
	hdrs, err := decodeNativeHeadersBinary(root.Bytes(opReqHeaders))
	if err != nil {
		return nativeOpRequest{}, err
	}
	return nativeOpRequest{
		OpID:     root.Text(opReqOpID),
		StreamID: root.Text(opReqStreamID),
		Headers:  hdrs,
		Payload:  root.Bytes(opReqPayload),
	}, nil
}

func buildNativeOpResponse(status, edgeFlags uint32, hdrs []nativeHeaderPair, payload []byte) []byte {
	if status == 0 {
		status = fasthttp.StatusOK
	}
	hdrBytes := encodeNativeHeadersBinary(make([]byte, 0, len(hdrs)*32+2), hdrs)
	b := zaplib.NewBuilder(opRespSlotSize + len(hdrBytes) + len(payload) + 64)
	ob := b.StartObject(opRespSlotSize)
	ob.SetUint32(opRespStatus, status)
	ob.SetUint32(opRespEdgeFlags, edgeFlags)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opRespHeaders, hdrBytes)
	}
	if len(payload) > 0 {
		ob.SetBytes(opRespPayload, payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(msgTypeOpResponse << 8)
}

func buildNativeStreamFrame(streamID string, seq uint64, flags uint32, data []byte) []byte {
	b := zaplib.NewBuilder(sfSlotSize + len(streamID) + len(data) + 32)
	ob := b.StartObject(sfSlotSize)
	ob.SetUint64(sfSeq, seq)
	ob.SetUint32(sfFlags, flags)
	ob.SetText(sfStreamID, streamID)
	if len(data) > 0 {
		ob.SetBytes(sfData, data)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(msgTypeStreamFrame << 8)
}

func readNativeZAPFrameInto(r *bufio.Reader, buf []byte, maxFrame uint32) ([]byte, error) {
	if maxFrame == 0 {
		maxFrame = maxNativeZAPFrame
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
		return buf, errors.New("plane zap: zero-length frame")
	}
	if n > maxFrame {
		return buf, fmt.Errorf("plane zap: frame size %d exceeds max=%d", n, maxFrame)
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

func writeNativeZAPFrame(w io.Writer, wbuf []byte, raw []byte) ([]byte, error) {
	if len(raw) == 0 || uint64(len(raw)) > uint64(maxNativeZAPFrame) {
		return wbuf, fmt.Errorf("plane zap: invalid outgoing frame size %d", len(raw))
	}
	wbuf = wbuf[:0]
	wbuf = binary.BigEndian.AppendUint32(wbuf, uint32(len(raw)))
	wbuf = append(wbuf, raw...)
	_, err := w.Write(wbuf)
	return wbuf, err
}

func isPlaneBannedP256PubKey(pub any) bool {
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return k != nil && k.Curve == elliptic.P256()
	case *ecdh.PublicKey:
		return k != nil && k.Curve() == ecdh.P256()
	default:
		return false
	}
}

func checkPlaneTLSStateNoP256(st *tls.ConnectionState) error {
	if st == nil {
		return nil
	}
	if st.CurveID == tls.CurveP256 || st.CurveID == tls.SecP256r1MLKEM768 {
		return fmt.Errorf("%w: plane zap negotiated banned NIST P-256 curve %v", zaptransport.ErrPurePQRequired, st.CurveID)
	}
	for i, cert := range st.PeerCertificates {
		if cert != nil && isPlaneBannedP256PubKey(cert.PublicKey) {
			return fmt.Errorf("%w: plane zap peer cert[%d] uses banned NIST P-256", zaptransport.ErrPurePQRequired, i)
		}
	}
	return nil
}

func verifyPlaneStrictMLDSACert(cert *x509.Certificate, label string) error {
	if cert == nil {
		return fmt.Errorf("%w: plane: nil %s", zaptransport.ErrPurePQRequired, label)
	}
	if isPlaneBannedP256PubKey(cert.PublicKey) {
		return fmt.Errorf("%w: plane: %s uses banned NIST P-256", zaptransport.ErrPurePQRequired, label)
	}
	if cert.PublicKeyAlgorithm != x509.MLDSA || !zaptransport.IsPQCert(cert) {
		return fmt.Errorf("%w: plane: %s uses %v/%v, want FIPS 204 ML-DSA",
			zaptransport.ErrPurePQRequired, label, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
	}
	if pub, ok := cert.PublicKey.(*mldsa.PublicKey); ok && pub != nil {
		if pub.Parameters() != mldsa.MLDSA65() && pub.Parameters() != mldsa.MLDSA87() {
			return fmt.Errorf("%w: plane: %s must use ML-DSA-65 or ML-DSA-87", zaptransport.ErrPurePQRequired, label)
		}
	}
	return nil
}

func loadPurePQServerTLSConfig(addr, certVal, keyVal, caVal string) (*tls.Config, error) {
	if certVal == "" || keyVal == "" || caVal == "" {
		return nil, fmt.Errorf("plane: incomplete ZAP Pure-PQ mTLS config for %q: %s, %s, and %s must all be set",
			addr, envZAPTLSCert, envZAPTLSKey, envZAPTLSCA)
	}
	certPEM, err := readPEMOrFile(certVal, envZAPTLSCert)
	if err != nil {
		return nil, err
	}
	keyPEM, err := readPEMOrFile(keyVal, envZAPTLSKey)
	if err != nil {
		return nil, err
	}
	caPEM, err := readPEMOrFile(caVal, envZAPTLSCA)
	if err != nil {
		return nil, err
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("plane: load ZAP TLS keypair: %w", err)
	}
	if len(cert.Certificate) == 0 {
		return nil, fmt.Errorf("%w: plane: empty ZAP server certificate chain", zaptransport.ErrPurePQRequired)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("%w: plane: parse server certificate[%d]: %v", zaptransport.ErrPurePQRequired, i, err)
		}
		if err := verifyPlaneStrictMLDSACert(parsed, fmt.Sprintf("server certificate[%d]", i)); err != nil {
			return nil, err
		}
	}

	caPool, err := parsePurePQCAPool(caPEM)
	if err != nil {
		return nil, err
	}

	cfg := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{cert},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		NextProtos:             []string{ZapStreamALPN},
	})
	return wrapPlaneServerTLS(cfg), nil
}

func readPEMOrFile(val, envName string) ([]byte, error) {
	if strings.Contains(val, "-----BEGIN") {
		return []byte(val), nil
	}
	b, err := os.ReadFile(val)
	if err != nil {
		return nil, fmt.Errorf("plane: read %s (%s): %w", envName, val, err)
	}
	return b, nil
}

func parsePurePQCAPool(caPEM []byte) (*x509.CertPool, error) {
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
			return nil, fmt.Errorf("%w: plane: parse CA certificate[%d]: %v", zaptransport.ErrPurePQRequired, found, err)
		}
		if err := verifyPlaneStrictMLDSACert(parsed, fmt.Sprintf("CA certificate[%d]", found)); err != nil {
			return nil, err
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: plane: CA bundle contains no certificates", zaptransport.ErrPurePQRequired)
	}
	return pool, nil
}

// peerAddrConn supplies LocalAddr/RemoteAddr to fasthttp.RequestCtx.Init2
// without touching the underlying TLS connection.
type peerAddrConn struct {
	local  net.Addr
	remote net.Addr
}

func (c *peerAddrConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *peerAddrConn) Write([]byte) (int, error)        { return 0, io.ErrClosedPipe }
func (c *peerAddrConn) Close() error                     { return nil }
func (c *peerAddrConn) LocalAddr() net.Addr              { return c.local }
func (c *peerAddrConn) RemoteAddr() net.Addr             { return c.remote }
func (c *peerAddrConn) SetDeadline(time.Time) error      { return nil }
func (c *peerAddrConn) SetReadDeadline(time.Time) error  { return nil }
func (c *peerAddrConn) SetWriteDeadline(time.Time) error { return nil }
