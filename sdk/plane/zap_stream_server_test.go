// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package plane

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"hanzo.ai/fabric"
	zaplib "lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
)

func genPlaneMLDSA65PKI(t *testing.T, dir string) (caFile, srvCertFile, srvKeyFile, cliCertFile, cliKeyFile string, caPool *x509.CertPool, cliPair tls.Certificate) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "plane-purepq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	caFile = filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)

	makeLeaf := func(name string) (string, string, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", name, err)
		}
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			DNSNames:     []string{"peer.cloud.hanzo.internal"},
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf %s: %v", name, err)
		}
		kb, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatalf("marshal key %s: %v", name, err)
		}
		cf := filepath.Join(dir, name+".crt")
		kf := filepath.Join(dir, name+".key")
		if err := os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			t.Fatal(err)
		}
		pair, err := tls.LoadX509KeyPair(cf, kf)
		if err != nil {
			t.Fatal(err)
		}
		return cf, kf, pair
	}

	srvCertFile, srvKeyFile, _ = makeLeaf("cloud-server")
	cliCertFile, cliKeyFile, cliPair = makeLeaf("ingress-client")
	return
}

func buildTestOpRequest(opID, streamID string, hdrs []nativeHeaderPair, payload []byte) []byte {
	hdrBytes := encodeNativeHeadersBinary(make([]byte, 0, len(hdrs)*32+2), hdrs)
	b := zaplib.NewBuilder(opReqSlotSize + len(opID) + len(streamID) + len(hdrBytes) + len(payload) + 64)
	ob := b.StartObject(opReqSlotSize)
	ob.SetText(opReqOpID, opID)
	ob.SetText(opReqStreamID, streamID)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opReqHeaders, hdrBytes)
	}
	if len(payload) > 0 {
		ob.SetBytes(opReqPayload, payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(msgTypeOpRequest << 8)
}

func readTestOpResponse(msg *zaplib.Message) (status, edgeFlags uint32, hdrs []nativeHeaderPair, payload []byte, err error) {
	if msg == nil || (msg.Flags()>>8) != msgTypeOpResponse {
		return 0, 0, nil, nil, fmt.Errorf("unexpected response message type")
	}
	root := msg.Root()
	hdrs, err = decodeNativeHeadersBinary(root.Bytes(opRespHeaders))
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return root.Uint32(opRespStatus), root.Uint32(opRespEdgeFlags), hdrs, root.Bytes(opRespPayload), nil
}

func readTestStreamFrame(msg *zaplib.Message) (seq uint64, flags uint32, data []byte, err error) {
	if msg == nil || (msg.Flags()>>8) != msgTypeStreamFrame {
		return 0, 0, nil, fmt.Errorf("unexpected stream frame type")
	}
	root := msg.Root()
	return root.Uint64(sfSeq), root.Uint32(sfFlags), root.Bytes(sfData), nil
}

func TestNativePQZAPServer_UnarySSEAndStrictFailClosed(t *testing.T) {
	dir := t.TempDir()
	caFile, srvCertFile, srvKeyFile, _, _, caPool, cliPair := genPlaneMLDSA65PKI(t, dir)

	t.Setenv(envZAPTLSCert, srvCertFile)
	t.Setenv(envZAPTLSKey, srvKeyFile)
	t.Setenv(envZAPTLSCA, caFile)

	handler := func(ctx *fasthttp.RequestCtx) {
		switch string(ctx.Path()) {
		case "/v1/echo":
			ctx.SetStatusCode(fasthttp.StatusCreated)
			ctx.Response.Header.Set("Content-Type", "application/json")
			ctx.Response.Header.Set("X-Server", "cloud-9653")
			b, _ := json.Marshal(map[string]string{
				"method": string(ctx.Method()),
				"xff":    string(ctx.Request.Header.Peek("X-Forwarded-For")),
				"remote": ctx.RemoteAddr().String(),
				"body":   string(ctx.PostBody()),
			})
			ctx.SetBody(b)
		case "/v1/sse":
			id := string(ctx.QueryArgs().Peek("id"))
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.Response.Header.Set("Content-Type", "text/event-stream")
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = fmt.Fprintf(w, "data: %s-1\n\n", id)
				_ = w.Flush()
				_, _ = fmt.Fprintf(w, "data: %s-2\n\n", id)
				_ = w.Flush()
			})
		default:
			ctx.SetStatusCode(fasthttp.StatusNotFound)
		}
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := rawLn.Addr().String()

	tlsCfg, err := loadPurePQServerTLSConfig(addr, srvCertFile, srvKeyFile, caFile)
	if err != nil {
		t.Fatalf("loadPurePQServerTLSConfig: %v", err)
	}
	srv := &nativePQZAPServer{addr: addr, handler: handler}
	go func() { _ = srv.serve(rawLn, tlsCfg) }()
	defer srv.Close()

	// 1. 32 concurrent Pure-PQ mTLS 1.3 connections (NextProtos nil, ML-KEM-1024)
	// exercising persistent reuse across both unary and streaming SSE calls.
	cliTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{cliPair},
		RootCAs:                caPool,
		ServerName:             "127.0.0.1",
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	})

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tc, err := tls.Dial("tcp", addr, cliTLS)
			if err != nil {
				t.Errorf("conn %d dial: %v", idx, err)
				return
			}
			defer tc.Close()
			st := tc.ConnectionState()
			if st.CurveID != tls.MLKEM1024 || st.NegotiatedProtocol != "" {
				t.Errorf("conn %d unexpected TLS state: curve=%v alpn=%q", idx, st.CurveID, st.NegotiatedProtocol)
				return
			}
			br := bufio.NewReader(tc)
			var rbuf, wbuf []byte

			// Unary POST /v1/echo
			payload := "hello-" + strconv.Itoa(idx)
			reqBytes := buildTestOpRequest("POST /v1/echo", "", []nativeHeaderPair{
				{Key: "X-Forwarded-For", Value: "198.51.100.7"},
			}, []byte(payload))
			wbuf, err = writeNativeZAPFrame(tc, wbuf, reqBytes)
			if err != nil {
				t.Errorf("conn %d write unary: %v", idx, err)
				return
			}
			rbuf, err = readNativeZAPFrameInto(br, rbuf, maxNativeZAPFrame)
			if err != nil {
				t.Errorf("conn %d read unary: %v", idx, err)
				return
			}
			msg, err := zaplib.Parse(rbuf)
			if err != nil {
				t.Errorf("conn %d parse unary: %v", idx, err)
				return
			}
			status, edgeFlags, _, body, err := readTestOpResponse(msg)
			if err != nil || status != fasthttp.StatusCreated || edgeFlags != 0 {
				t.Errorf("conn %d unary resp status=%d flags=%d err=%v", idx, status, edgeFlags, err)
				return
			}
			var out map[string]string
			if err := json.Unmarshal(body, &out); err != nil {
				t.Errorf("conn %d json: %v", idx, err)
				return
			}
			if out["body"] != payload || out["xff"] != "198.51.100.7" || !strings.HasPrefix(out["remote"], "127.0.0.1:") {
				t.Errorf("conn %d echo = %+v", idx, out)
			}

			// Reused connection: streaming GET /v1/sse?id=<idx>
			sseReq := buildTestOpRequest("GET /v1/sse?id="+strconv.Itoa(idx), "s-"+strconv.Itoa(idx), nil, nil)
			wbuf, err = writeNativeZAPFrame(tc, wbuf, sseReq)
			if err != nil {
				t.Errorf("conn %d write sse: %v", idx, err)
				return
			}
			rbuf, err = readNativeZAPFrameInto(br, rbuf, maxNativeZAPFrame)
			if err != nil {
				t.Errorf("conn %d read sse head: %v", idx, err)
				return
			}
			hmsg, err := zaplib.Parse(rbuf)
			if err != nil {
				t.Errorf("conn %d parse sse head: %v", idx, err)
				return
			}
			status, edgeFlags, _, _, err = readTestOpResponse(hmsg)
			if err != nil || status != fasthttp.StatusOK || edgeFlags&edgeFlagStreaming == 0 {
				t.Errorf("conn %d sse head status=%d flags=%d err=%v", idx, status, edgeFlags, err)
				return
			}
			var got bytes.Buffer
			var sawEnd bool
			for {
				rbuf, err = readNativeZAPFrameInto(br, rbuf, maxNativeZAPFrame)
				if err != nil {
					t.Errorf("conn %d read sse chunk: %v", idx, err)
					return
				}
				fmsg, err := zaplib.Parse(rbuf)
				if err != nil {
					t.Errorf("conn %d parse sse chunk: %v", idx, err)
					return
				}
				_, flags, chunk, err := readTestStreamFrame(fmsg)
				if err != nil {
					t.Errorf("conn %d decode sse chunk: %v", idx, err)
					return
				}
				if len(chunk) > 0 {
					got.Write(chunk)
				}
				if flags&streamFlagEnd != 0 {
					sawEnd = true
					break
				}
			}
			want := fmt.Sprintf("data: %d-1\n\ndata: %d-2\n\n", idx, idx)
			if !sawEnd || got.String() != want {
				t.Errorf("conn %d sse got=%q sawEnd=%v want=%q", idx, got.String(), sawEnd, want)
			}
		}(i)
	}
	wg.Wait()

	// 2. Classical X25519 / hybrid X25519MLKEM768 / ECDSA P-256 client certs MUST be rejected!
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecTpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "ec-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	ecDER, _ := x509.CreateCertificate(rand.Reader, ecTpl, ecTpl, &ecKey.PublicKey, ecKey)
	ecPair := tls.Certificate{Certificate: [][]byte{ecDER}, PrivateKey: ecKey}

	badConfigs := map[string]*tls.Config{
		"classical-x25519": {
			Certificates:     []tls.Certificate{cliPair},
			RootCAs:          caPool,
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519},
		},
		"hybrid-x25519mlkem768": {
			Certificates:     []tls.Certificate{cliPair},
			RootCAs:          caPool,
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		},
		"ecdsa-client-cert": {
			Certificates:     []tls.Certificate{ecPair},
			RootCAs:          caPool,
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		},
	}
	for name, cfg := range badConfigs {
		c, err := tls.Dial("tcp", addr, cfg)
		if err == nil {
			_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			var one [1]byte
			_, rerr := c.Read(one[:])
			_ = c.Close()
			if rerr == nil {
				t.Fatalf("server MUST reject %s client", name)
			}
		}
	}
}

func TestNativePQZAPServer_DefaultPQTLSPathFallback(t *testing.T) {
	dir := t.TempDir()
	_, srvCertFile, srvKeyFile, _, _, caPool, cliPair := genPlaneMLDSA65PKI(t, dir)
	certBytes, err := os.ReadFile(srvCertFile)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := os.ReadFile(srvKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), certBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), keyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Cleanup(fabric.SetDefaultPQTLSPathForTest(dir))

	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probeLn.Addr().String()
	_ = probeLn.Close()

	srv := newPlaneZAPServer(addr, func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("zero-env-ok")
	})
	if _, ok := srv.(*nativePQZAPServer); !ok {
		t.Fatalf("expected *nativePQZAPServer from DefaultPQTLSPath, got %T", srv)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	t.Cleanup(func() { _ = srv.Close() })

	cliTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{cliPair},
		RootCAs:                caPool,
		ServerName:             "127.0.0.1",
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	})
	var conn *tls.Conn
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err = tls.Dial("tcp", addr, cliTLS)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial zero-env Pure-PQ ZAP server: %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	defer conn.Close()

	reqBytes := buildTestOpRequest("GET /ping", "", nil, nil)
	if _, err := writeNativeZAPFrame(conn, nil, reqBytes); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	respBuf, err := readNativeZAPFrameInto(bufio.NewReader(conn), nil, maxNativeZAPFrame)
	if err != nil {
		t.Fatalf("read ping: %v", err)
	}
	msg, err := zaplib.Parse(respBuf)
	if err != nil {
		t.Fatalf("parse ping: %v", err)
	}
	_, _, _, body, err := readTestOpResponse(msg)
	if err != nil {
		t.Fatalf("decode ping: %v", err)
	}
	if string(body) != "zero-env-ok" {
		t.Fatalf("body = %q, want zero-env-ok", body)
	}

	// Partial keypair in DefaultPQTLSPath MUST fail closed on ListenAndServe.
	partialDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(partialDir, "tls.crt"), certBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fabric.SetDefaultPQTLSPathForTest(partialDir))
	badSrv := newPlaneZAPServer("127.0.0.1:0", func(*fasthttp.RequestCtx) {})
	if err := badSrv.ListenAndServe(); err == nil {
		_ = badSrv.Close()
		t.Fatal("expected partial DefaultPQTLSPath to fail closed")
	}

	// Absent DefaultPQTLSPath delegates cleanly to zip.NewZAPServer.
	t.Cleanup(fabric.SetDefaultPQTLSPathForTest(filepath.Join(t.TempDir(), "missing")))
	plainSrv := newPlaneZAPServer("127.0.0.1:0", func(*fasthttp.RequestCtx) {})
	if _, isNative := plainSrv.(*nativePQZAPServer); isNative {
		t.Fatalf("expected zip.NewZAPServer when no TLS bundle exists, got *nativePQZAPServer")
	}
}

func TestNativePQZAPServer_MultiplexesO11yAndPeerRPCsOnSinglePort(t *testing.T) {
	dir := t.TempDir()
	caFile, srvCertFile, srvKeyFile, _, _, caPool, cliPair := genPlaneMLDSA65PKI(t, dir)

	// Separate deployment peer authority (simulating coord.ServerTLS / ClientTLS)
	// sharing the SAME :9653 listener via TLS SNI routing.
	peerDir := t.TempDir()
	peerCAFile, peerSrvCertFile, peerSrvKeyFile, _, _, peerCAPool, peerCliPair := genPlaneMLDSA65PKI(t, peerDir)
	const peerSNI = "peer.cloud.hanzo.internal"
	peerSrvCert, err := tls.LoadX509KeyPair(peerSrvCertFile, peerSrvKeyFile)
	if err != nil {
		t.Fatalf("load peer server cert: %v", err)
	}
	peerCAPEM, err := os.ReadFile(peerCAFile)
	if err != nil {
		t.Fatalf("read peer ca: %v", err)
	}
	peerClientPool, err := parsePurePQCAPool(peerCAPEM)
	if err != nil {
		t.Fatalf("parse peer ca: %v", err)
	}
	peerSrvTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{peerSrvCert},
		ClientCAs:              peerClientPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	})
	RegisterPeerTLS(peerSNI, peerSrvTLS)
	t.Cleanup(func() { RegisterPeerTLS(peerSNI, nil) })

	var (
		mu       sync.Mutex
		received = map[uint16]string{}
	)
	for _, mt := range []uint16{1, 2, 3, 0x81, 0x82, 0x83} {
		msgType := mt
		RegisterZAPHandler(msgType, func(_ context.Context, meta ZAPMsgContext, msg *zaplib.Message) (*zaplib.Message, error) {
			mu.Lock()
			received[msgType] = meta.PeerID + ":" + string(msg.Root().Bytes(0))
			mu.Unlock()
			return nil, nil
		})
		t.Cleanup(func() { RegisterZAPHandler(msgType, nil) })
	}

	RegisterZAPRoute(fasthttp.MethodGet, "/metrics", func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("cloud_up 1\n")
	})
	t.Cleanup(func() { RegisterZAPRoute(fasthttp.MethodGet, "/metrics", nil) })

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := rawLn.Addr().String()
	srvTLS, err := loadPurePQServerTLSConfig(addr, srvCertFile, srvKeyFile, caFile)
	if err != nil {
		t.Fatalf("loadPurePQServerTLSConfig: %v", err)
	}
	srv := &nativePQZAPServer{
		addr: addr,
		handler: func(ctx *fasthttp.RequestCtx) {
			switch string(ctx.Path()) {
			case "/v1/peer/echo":
				ctx.SetStatusCode(fasthttp.StatusOK)
				ctx.Response.Header.Set("X-Peer", "multiplexed-9653")
				ctx.SetBody(ctx.PostBody())
			case "/v1/peer/stream":
				ctx.SetStatusCode(fasthttp.StatusOK)
				ctx.Response.Header.Set("Content-Type", "text/event-stream")
				ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
					_, _ = fmt.Fprint(w, "data: chunk-1\n\n")
					_ = w.Flush()
					_, _ = fmt.Fprint(w, "data: chunk-2\n\n")
					_ = w.Flush()
				})
			default:
				ctx.SetStatusCode(fasthttp.StatusNotFound)
			}
		},
	}
	go func() { _ = srv.serve(rawLn, srvTLS) }()
	defer srv.Close()

	// 1. lux.network/zap Node delivers o11y spans (1, 0x81), metrics (2, 0x82),
	//    and logs (3, 0x83) directly to the single :9653 Pure-PQ ZAP server.
	cliTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{cliPair},
		RootCAs:                caPool,
		ServerName:             "127.0.0.1",
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	})
	node := zaplib.NewNode(zaplib.NodeConfig{
		NodeID:      "o11y-mux-sender",
		ServiceType: "_o11y._tcp",
		Port:        0,
		NoDiscovery: true,
		TLS:         cliTLS,
	})
	if err := node.Start(); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer node.Stop()

	peerID, err := node.ConnectDirectID(addr)
	if err != nil {
		t.Fatalf("node.ConnectDirectID(%s): %v", addr, err)
	}
	for _, mt := range []uint16{1, 2, 3, 0x81, 0x82, 0x83} {
		b := zaplib.NewBuilder(128)
		root := b.StartObject(16)
		root.SetBytes(0, []byte(fmt.Sprintf("payload-%x", mt)))
		root.FinishAsRoot()
		msg, err := zaplib.Parse(b.FinishWithFlags(mt << 8))
		if err != nil {
			t.Fatalf("zap.Parse: %v", err)
		}
		if err := node.Send(context.Background(), peerID, msg); err != nil {
			t.Fatalf("node.Send(0x%x): %v", mt, err)
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(received)
		mu.Unlock()
		if n == 6 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	for _, mt := range []uint16{1, 2, 3, 0x81, 0x82, 0x83} {
		want := fmt.Sprintf("o11y-mux-sender:payload-%x", mt)
		if got := received[mt]; got != want {
			t.Errorf("msgType 0x%x got %q, want %q", mt, got, want)
		}
	}
	mu.Unlock()

	// 2. Registered ZAP route GET /metrics answers on the same :9653 listener.
	metricsReq, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/metrics", nil)
	metricsResp, err := DoPeerHTTP(context.Background(), addr, cliTLS, metricsReq)
	if err != nil {
		t.Fatalf("DoPeerHTTP(/metrics): %v", err)
	}
	metricsBody, _ := io.ReadAll(metricsResp.Body)
	_ = metricsResp.Body.Close()
	if metricsResp.StatusCode != http.StatusOK || !strings.Contains(string(metricsBody), "cloud_up 1") {
		t.Fatalf("GET /metrics over ZAP = (%d, %q), want (200, cloud_up 1)", metricsResp.StatusCode, string(metricsBody))
	}

	// 3. Pod-to-pod peer RPC using the separate deployment peer CA (SNI routed)
	//    works over the exact same :9653 listener for both unary and streaming.
	peerCliTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{peerCliPair},
		RootCAs:                peerCAPool,
		ServerName:             peerSNI,
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	})

	echoReq, _ := http.NewRequest(http.MethodPost, "https://"+addr+"/v1/peer/echo", bytes.NewReader([]byte("peer-rpc-ok")))
	echoResp, err := DoPeerHTTP(context.Background(), addr, peerCliTLS, echoReq)
	if err != nil {
		t.Fatalf("DoPeerHTTP(/v1/peer/echo): %v", err)
	}
	echoBody, _ := io.ReadAll(echoResp.Body)
	_ = echoResp.Body.Close()
	if echoResp.StatusCode != http.StatusOK || string(echoBody) != "peer-rpc-ok" || echoResp.Header.Get("X-Peer") != "multiplexed-9653" {
		t.Fatalf("peer unary = (%d, %q, X-Peer=%q)", echoResp.StatusCode, string(echoBody), echoResp.Header.Get("X-Peer"))
	}

	streamReq, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/v1/peer/stream", nil)
	streamResp, err := DoPeerHTTP(context.Background(), addr, peerCliTLS, streamReq)
	if err != nil {
		t.Fatalf("DoPeerHTTP(/v1/peer/stream): %v", err)
	}
	streamBody, _ := io.ReadAll(streamResp.Body)
	_ = streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK || string(streamBody) != "data: chunk-1\n\ndata: chunk-2\n\n" {
		t.Fatalf("peer stream = (%d, %q)", streamResp.StatusCode, string(streamBody))
	}

	// 4. NormalizePeerAddr appends :9653 by default for bare peer hostnames,
	//    and :9999 (DefaultZAPPort, HIP-0114) for port-less zap:// URLs.
	t.Setenv("CLOUD_ZAP_LISTEN", "")
	if DefaultZAPPort != "9999" {
		t.Fatalf("DefaultZAPPort = %q, want 9999", DefaultZAPPort)
	}
	if got := NormalizePeerAddr("cloud-1.cloud.hanzo.svc"); got != "cloud-1.cloud.hanzo.svc:9653" {
		t.Fatalf("NormalizePeerAddr = %q, want cloud-1.cloud.hanzo.svc:9653", got)
	}
	if got := NormalizePeerAddr("cloud-1.cloud.hanzo.svc:19653"); got != "cloud-1.cloud.hanzo.svc:19653" {
		t.Fatalf("NormalizePeerAddr with port = %q, want cloud-1.cloud.hanzo.svc:19653", got)
	}
	if got := NormalizePeerAddr("zap://cloud.zt"); got != "cloud.zt:9999" {
		t.Fatalf("NormalizePeerAddr(zap://cloud.zt) = %q, want cloud.zt:9999", got)
	}
	if got := NormalizePeerAddr("zap://cloud.zt:9653"); got != "cloud.zt:9653" {
		t.Fatalf("NormalizePeerAddr(zap://cloud.zt:9653) = %q, want cloud.zt:9653", got)
	}
	if got := NormalizePeerAddr("zap+pq://cloud-1.cloud.hanzo.svc"); got != "cloud-1.cloud.hanzo.svc:9999" {
		t.Fatalf("NormalizePeerAddr(zap+pq://...) = %q, want cloud-1.cloud.hanzo.svc:9999", got)
	}
}
