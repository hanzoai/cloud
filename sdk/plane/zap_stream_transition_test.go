// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package plane

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	zaplib "lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

func TestNativePQZAPServer_TransitionALPNAndNative0x82Coexist(t *testing.T) {
	caFile, srvCertFile, srvKeyFile, _, _, caPool, cliPair := genPlaneMLDSA65PKI(t, t.TempDir())
	t.Setenv(envZAPTLSCert, srvCertFile)
	t.Setenv(envZAPTLSKey, srvKeyFile)
	t.Setenv(envZAPTLSCA, caFile)

	handler := func(ctx *fasthttp.RequestCtx) {
		if string(ctx.Path()) == "/v1/stream" {
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.SetContentType("text/event-stream")
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = fmt.Fprint(w, "data: ok\n\n")
				_ = w.Flush()
			})
			return
		}
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetContentType("application/json")
		_, _ = ctx.WriteString(`{"ok":true,"path":"` + string(ctx.Path()) + `"}`)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newPlaneZAPServer(ln.Addr().String(), handler).(*nativePQZAPServer)
	tlsCfg, err := loadPurePQServerTLSConfig(ln.Addr().String(), srvCertFile, srvKeyFile, caFile)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.serve(ln, tlsCfg) }()
	t.Cleanup(func() { _ = srv.Close() })

	// 1. Empty-ALPN client speaking Pure Native Binary PQ ZAP (0x82 -> 0x83).
	nativeTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cliPair},
		RootCAs:      caPool,
		ServerName:   "127.0.0.1",
		MinVersion:   tls.VersionTLS13,
		NextProtos:   nil,
	})
	nc, err := tls.Dial("tcp", ln.Addr().String(), nativeTLS)
	if err != nil {
		t.Fatalf("native 0x82 dial: %v", err)
	}
	defer nc.Close()
	if got := nc.ConnectionState().NegotiatedProtocol; got != "" {
		t.Fatalf("native 0x82 negotiated ALPN %q, want empty", got)
	}
	reqBytes := buildTestOpRequest("GET /v1/health", "", []nativeHeaderPair{
		{Key: "Host", Value: "api.hanzo.ai"},
	}, nil)
	if _, err := writeNativeZAPFrame(nc, nil, reqBytes); err != nil {
		t.Fatalf("native 0x82 write: %v", err)
	}
	respBytes, err := readNativeZAPFrameInto(bufio.NewReader(nc), nil, maxNativeZAPFrame)
	if err != nil {
		t.Fatalf("native 0x82 read: %v", err)
	}
	msg, err := zaplib.Parse(respBytes)
	if err != nil {
		t.Fatalf("native 0x82 parse: %v", err)
	}
	status, _, _, body, err := readTestOpResponse(msg)
	if err != nil {
		t.Fatalf("native 0x82 decode: %v", err)
	}
	if status != 200 || string(body) != `{"ok":true,"path":"/v1/health"}` {
		t.Fatalf("native 0x82 got status=%d body=%q", status, string(body))
	}

	// 2. ALPN "zap-stream/1" client (edge:v1.1.25 during zero-downtime transition).
	streamTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cliPair},
		RootCAs:      caPool,
		ServerName:   "127.0.0.1",
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ZapStreamALPN},
	})
	conn, err := zaptransport.DialStripedPurePQ("tcp", ln.Addr().String(), streamTLS, 2)
	if err != nil {
		t.Fatalf("zap-stream/1 dial: %v", err)
	}
	defer conn.Close()

	var fReq fasthttp.Request
	fReq.Header.SetMethod("GET")
	fReq.SetRequestURI("http://api.hanzo.ai/v1/health")
	wireReq, err := zaphttp.MarshalRequest(&fReq)
	if err != nil {
		t.Fatalf("marshal zap-http req: %v", err)
	}
	stream, err := conn.OpenStream(zapStreamMethodHTTP, wireReq)
	if err != nil {
		t.Fatalf("open zap-stream/1: %v", err)
	}
	frame, err := stream.Recv()
	if err != nil {
		t.Fatalf("recv zap-stream/1: %v", err)
	}
	var fResp fasthttp.Response
	if err := zaphttp.UnmarshalResponse(frame, &fResp); err != nil {
		t.Fatalf("unmarshal zap-http resp: %v", err)
	}
	if fResp.StatusCode() != 200 || string(fResp.Body()) != `{"ok":true,"path":"/v1/health"}` {
		t.Fatalf("zap-stream/1 got status=%d body=%q", fResp.StatusCode(), string(fResp.Body()))
	}

	// 3. Empty-ALPN legacy zaphttp.Transport client (edge egress kms/iam/jwks).
	// Also keep an o11y SpanBatch handler registered on msgType=1 to prove
	// HTTP FrameRequest (0x01) is distinguished accurately from SpanBatch (1).
	var spanHandlerCalled atomic.Bool
	RegisterZAPHandler(1, func(_ context.Context, _ ZAPMsgContext, _ *zaplib.Message) (*zaplib.Message, error) {
		spanHandlerCalled.Store(true)
		return nil, nil
	})
	t.Cleanup(func() { RegisterZAPHandler(1, nil) })

	legacyTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cliPair},
		RootCAs:      caPool,
		ServerName:   "127.0.0.1",
		MinVersion:   tls.VersionTLS13,
		NextProtos:   nil,
	})
	tr := zaphttp.Dial("tcp", ln.Addr().String())
	tr.SetDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&tls.Dialer{Config: legacyTLS}).DialContext(ctx, network, address)
	})

	for _, path := range []string{"/v1/iam/.well-known/jwks", "/v1/kms/secrets/hanzo/prod"} {
		lReq := fasthttp.AcquireRequest()
		lResp := fasthttp.AcquireResponse()
		lReq.Header.SetMethod(fasthttp.MethodGet)
		lReq.SetRequestURI("http://cloud.zt:9653" + path)
		if err := tr.Do(lReq, lResp); err != nil {
			fasthttp.ReleaseRequest(lReq)
			fasthttp.ReleaseResponse(lResp)
			t.Fatalf("legacy zaphttp Do(%s): %v", path, err)
		}
		gotStatus := lResp.StatusCode()
		gotBody := string(lResp.Body())
		fasthttp.ReleaseRequest(lReq)
		fasthttp.ReleaseResponse(lResp)
		wantBody := `{"ok":true,"path":"` + path + `"}`
		if gotStatus != 200 || gotBody != wantBody {
			t.Fatalf("legacy zaphttp(%s) = (%d, %q), want (200, %q)", path, gotStatus, gotBody, wantBody)
		}
	}

	// Verify streaming response over empty-ALPN legacy zaphttp.Transport.
	sReq := fasthttp.AcquireRequest()
	sResp := fasthttp.AcquireResponse()
	sReq.Header.SetMethod(fasthttp.MethodGet)
	sReq.SetRequestURI("http://cloud.zt:9653/v1/stream")
	if err := tr.Do(sReq, sResp); err != nil {
		fasthttp.ReleaseRequest(sReq)
		fasthttp.ReleaseResponse(sResp)
		t.Fatalf("legacy zaphttp Do(/v1/stream): %v", err)
	}
	streamBytes, err := io.ReadAll(sResp.BodyStream())
	fasthttp.ReleaseRequest(sReq)
	fasthttp.ReleaseResponse(sResp)
	if err != nil || string(streamBytes) != "data: ok\n\n" {
		t.Fatalf("legacy zaphttp stream = (%q, %v), want %q", string(streamBytes), err, "data: ok\n\n")
	}

	// Verify registered ZAP handler on msgType=1 still works via lux.network/zap Node.
	node := zaplib.NewNode(zaplib.NodeConfig{
		NodeID:      "transition-o11y-span",
		ServiceType: "_o11y._tcp",
		Port:        0,
		NoDiscovery: true,
		TLS:         legacyTLS,
	})
	if err := node.Start(); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer node.Stop()
	peerID, err := node.ConnectDirectID(ln.Addr().String())
	if err != nil {
		t.Fatalf("node.ConnectDirectID: %v", err)
	}
	b := zaplib.NewBuilder(64)
	ob := b.StartObject(16)
	ob.SetBytes(0, []byte(`{"spans":[]}`))
	ob.FinishAsRoot()
	spanMsg, err := zaplib.Parse(b.FinishWithFlags(1 << 8))
	if err != nil {
		t.Fatalf("zap.Parse: %v", err)
	}
	if err := node.Send(context.Background(), peerID, spanMsg); err != nil {
		t.Fatalf("node.Send(1): %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !spanHandlerCalled.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !spanHandlerCalled.Load() {
		t.Fatalf("msgType=1 ZAP handler was not invoked for o11y SpanBatch")
	}
}
