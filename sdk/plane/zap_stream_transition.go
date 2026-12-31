// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package plane

import (
	"crypto/tls"
	"encoding/binary"
	"log"
	"net"
	"sync"

	"github.com/valyala/fasthttp"
	zaplib "lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

const (
	// ZapStreamALPN is a TEMPORARY transition ALPN accepted alongside empty-ALPN
	// Pure Native Binary PQ ZAP (0x82/0x83/0x84) during the zero-downtime
	// edge:v1.1.25 -> edge:v1.3.0 rollout. Remove right after ds/edge converges
	// on edge:v1.3.0 (0% ZAP-HTTP/1.0).
	ZapStreamALPN = "zap-stream/1"

	zapStreamMethodHTTP uint32 = 1
	streamBufMaxPool           = 64 * 1024
)

var (
	streamCtxPool = sync.Pool{
		New: func() any { return new(fasthttp.RequestCtx) },
	}
	streamBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 4096)
			return &b
		},
	}
	streamChunkWriterPool = sync.Pool{
		New: func() any {
			return &zapStreamChunkWriter{buf: make([]byte, 0, 4096)}
		},
	}
	zapStreamEndFrame = zaphttp.MarshalEnd(nil)
)

// handleTransitionStreamConn serves a Strict Pure-PQ mTLS 1.3 connection that
// negotiated ALPN "zap-stream/1" (legacy edge:v1.1.25 during zero-downtime
// cutover to edge:v1.3.0). Pure-PQ ML-KEM-1024 + ML-DSA-65/87 verification has
// already succeeded before this method is invoked.
func (s *nativePQZAPServer) handleTransitionStreamConn(tc *tls.Conn) {
	peer := &peerAddrConn{local: tc.LocalAddr(), remote: tc.RemoteAddr()}
	var muxSrv *zaptransport.Server
	var rmOnce sync.Once
	onClose := func() {
		rmOnce.Do(func() {
			s.mu.Lock()
			delete(s.muxSrvs, muxSrv)
			s.mu.Unlock()
		})
	}
	wrapped := &closeHookConn{Conn: tc, onClose: onClose}
	oneLn := newOneConnListener(wrapped)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = tc.Close()
		return
	}
	if s.muxSrvs == nil {
		s.muxSrvs = make(map[*zaptransport.Server]struct{})
	}
	muxSrv = zaptransport.ServeStream(oneLn, nil, func(method uint32, init []byte, stream zaptransport.Stream) {
		s.serveTransitionStream(peer, method, init, stream)
	})
	s.muxSrvs[muxSrv] = struct{}{}
	s.mu.Unlock()
}

func (s *nativePQZAPServer) serveTransitionStream(peer net.Conn, method uint32, init []byte, stream zaptransport.Stream) {
	if method != zapStreamMethodHTTP {
		return
	}
	ctx := streamCtxPool.Get().(*fasthttp.RequestCtx)
	ctx.Init2(peer, nil, false)
	defer func() {
		_ = ctx.Response.CloseBodyStream()
		ctx.Request.Reset()
		ctx.Response.Reset()
		streamCtxPool.Put(ctx)
	}()

	if err := zaphttp.UnmarshalRequest(init, &ctx.Request); err != nil {
		ctx.Response.SetStatusCode(fasthttp.StatusBadRequest)
		ctx.Response.Header.SetContentType("text/plain; charset=utf-8")
		ctx.Response.SetBodyString("malformed request frame: " + err.Error())
		bp := streamBufPool.Get().(*[]byte)
		if frame, merr := zaphttp.AppendResponse((*bp)[:0], &ctx.Response); merr == nil {
			_ = stream.Send(frame)
			if cap(frame) <= streamBufMaxPool {
				*bp = frame[:0]
				streamBufPool.Put(bp)
			}
		} else {
			streamBufPool.Put(bp)
		}
		return
	}

	func() {
		defer func() {
			if r := recover(); r != nil {
				ctx.Response.Reset()
				ctx.Response.SetStatusCode(fasthttp.StatusInternalServerError)
				log.Printf("plane zap-stream transition: handler panic on %s %s: %v", ctx.Method(), ctx.RequestURI(), r)
			}
		}()
		s.handler(ctx)
	}()

	if ctx.Response.IsBodyStream() {
		head, err := zaphttp.MarshalResponseHead(&ctx.Response)
		if err != nil {
			return
		}
		if err := stream.Send(head); err != nil {
			return
		}
		cw := streamChunkWriterPool.Get().(*zapStreamChunkWriter)
		cw.stream = stream
		cw.err = nil
		err = ctx.Response.BodyWriteTo(cw)
		cwErr := cw.err
		cw.stream = nil
		cw.err = nil
		if cap(cw.buf) > streamBufMaxPool {
			cw.buf = nil
		} else {
			cw.buf = cw.buf[:0]
		}
		streamChunkWriterPool.Put(cw)
		if err != nil || cwErr != nil {
			return
		}
		_ = stream.Send(zapStreamEndFrame)
		return
	}

	bp := streamBufPool.Get().(*[]byte)
	frame, err := zaphttp.AppendResponse((*bp)[:0], &ctx.Response)
	if err != nil {
		streamBufPool.Put(bp)
		return
	}
	_ = stream.Send(frame)
	if cap(frame) <= streamBufMaxPool {
		*bp = frame[:0]
		streamBufPool.Put(bp)
	}
}

type zapStreamChunkWriter struct {
	stream zaptransport.Stream
	buf    []byte
	err    error
}

func appendZAPDataFrame(dst, chunk []byte) []byte {
	const fixedLen = zaplib.HeaderSize + 8
	total := fixedLen + len(chunk)
	start := len(dst)
	dst = append(dst,
		'Z', 'A', 'P', 0,
		byte(zaplib.Version), byte(zaplib.Version>>8),
		0, byte(zaphttp.FrameData),
		byte(zaplib.HeaderSize), 0, 0, 0,
		0, 0, 0, 0,
		0, 0, 0, 0,
		0, 0, 0, 0,
	)
	binary.LittleEndian.PutUint32(dst[start+12:], uint32(total))
	if len(chunk) > 0 {
		binary.LittleEndian.PutUint32(dst[start+16:], 8)
		binary.LittleEndian.PutUint32(dst[start+20:], uint32(len(chunk)))
		dst = append(dst, chunk...)
	}
	return dst
}

func (w *zapStreamChunkWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if err := w.stream.Context().Err(); err != nil {
		w.err = err
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	w.buf = appendZAPDataFrame(w.buf[:0], p)
	if err := w.stream.Send(w.buf); err != nil {
		w.err = err
		return 0, err
	}
	return len(p), nil
}

type oneConnListener struct {
	addr net.Addr
	mu   sync.Mutex
	conn net.Conn
}

func newOneConnListener(c net.Conn) *oneConnListener {
	return &oneConnListener{addr: c.LocalAddr(), conn: c}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c == nil {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (l *oneConnListener) Close() error {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c != nil {
		return c.Close()
	}
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return l.addr }

type closeHookConn struct {
	net.Conn
	onClose func()
}

func (c *closeHookConn) Close() error {
	err := c.Conn.Close()
	if c.onClose != nil {
		c.onClose()
	}
	return err
}
