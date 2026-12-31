// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package plane

import (
	"bufio"
	"crypto/tls"
	"net"
	"testing"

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
}
