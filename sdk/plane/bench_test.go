// Copyright © 2026 Hanzo AI. Apache-2.0 License.

package plane

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	luxlog "lux.network/log"
	zaptransport "zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
	"zap-proto.io/zip"
)

func BenchmarkPlaneCallInProcess(b *testing.B) {
	dir, err := os.MkdirTemp("/tmp", "pb-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	b.Setenv("ZIP_RUNTIME_DIR", dir)
	Unbind()
	b.Cleanup(Unbind)

	unreg := RegisterActivityHook(func(in ActivityIn) ActivityAck {
		return ActivityAck{Known: true, Running: true}
	})
	defer unreg()

	const appName = "bench-inproc"
	srv := zip.New(zip.Config{
		AppName:               appName,
		Logger:                luxlog.NewNoOpLogger(),
		DisableStartupMessage: true,
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
		MCP:                   zip.MCPConfig{Disabled: true},
	})
	srv.Post("/ping", func(_ context.Context, in *StartIn) (*Started, error) {
		return &Started{Addr: in.App, Known: true}, nil
	}, zip.WithOperationID("bench_ping"))

	sock := zip.SocketPath(appName)
	done := make(chan struct{})
	go func() { _ = srv.Listen(sock); close(done) }()
	b.Cleanup(func() { _ = srv.Shutdown(); <-done })

	for range 200 {
		if zip.Serving(appName) != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if zip.Serving(appName) == nil {
		b.Fatal("expected zip.Serving(bench-inproc) != nil")
	}

	ctx := context.Background()
	in := &StartIn{App: "commerce"}
	if out, err := Call[StartIn, Started](ctx, appName, "bench_ping", in); err != nil || out == nil || !out.Known {
		b.Fatalf("warmup Call: out=%+v err=%v", out, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, err := Call[StartIn, Started](ctx, appName, "bench_ping", in)
		if err != nil || out == nil || !out.Known {
			b.Fatalf("Call: out=%+v err=%v", out, err)
		}
	}
}

func BenchmarkPlaneCallUnixSocket(b *testing.B) {
	dir, err := os.MkdirTemp("/tmp", "pu-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	b.Setenv("ZIP_RUNTIME_DIR", dir)
	Unbind()
	b.Cleanup(Unbind)

	unreg := RegisterActivityHook(func(in ActivityIn) ActivityAck {
		return ActivityAck{Known: true, Running: true}
	})
	defer unreg()

	const appName = "bench-unix"
	srv := zip.New(zip.Config{
		AppName:               appName,
		Logger:                luxlog.NewNoOpLogger(),
		DisableStartupMessage: true,
		OpenAPI:               zip.OpenAPIConfig{Disabled: true},
		MCP:                   zip.MCPConfig{Disabled: true},
	})
	srv.Post("/ping", func(_ context.Context, in *StartIn) (*Started, error) {
		return &Started{Addr: in.App, Known: true}, nil
	}, zip.WithOperationID("bench_ping"))
	if err := srv.Build(); err != nil {
		b.Fatal(err)
	}

	// Bind directly via zip.NewZAPServer so zip.Serving(appName) stays nil,
	// exercising the real cross-process Unix-socket ZAP plane path.
	sock := zip.SocketPath(appName)
	zsrv := zip.NewZAPServer(sock, srv.Fiber().Handler())
	done := make(chan struct{})
	go func() { _ = zsrv.ListenAndServe(); close(done) }()
	b.Cleanup(func() { _ = zsrv.Close(); <-done })

	for range 200 {
		if up, _ := Listening(sock); up {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if zip.Serving(appName) != nil {
		b.Fatal("expected zip.Serving(bench-unix) == nil for cross-process wire bench")
	}

	ctx := context.Background()
	in := &StartIn{App: "commerce"}
	if out, err := Call[StartIn, Started](ctx, appName, "bench_ping", in); err != nil || out == nil || !out.Known {
		b.Fatalf("warmup Call: out=%+v err=%v", out, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, err := Call[StartIn, Started](ctx, appName, "bench_ping", in)
		if err != nil || out == nil || !out.Known {
			b.Fatalf("Call: out=%+v err=%v", out, err)
		}
	}
}

func BenchmarkALPNZapStreamUnary(b *testing.B) {
	dir := b.TempDir()
	caFile, srvCertFile, srvKeyFile, caPool, cliPair := genPlaneMLDSA65PKIForBench(b, dir)

	handler := func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.Response.Header.Set("Content-Type", "application/octet-stream")
		ctx.SetBody(ctx.PostBody())
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	addr := rawLn.Addr().String()
	tlsCfg, err := loadPurePQServerTLSConfig(addr, srvCertFile, srvKeyFile, caFile)
	if err != nil {
		b.Fatal(err)
	}
	srv := &alpnZAPServer{addr: addr, handler: handler}
	go func() { _ = srv.serve(rawLn, tlsCfg) }()
	defer srv.Close()

	cliTLS := &tls.Config{
		Certificates: []tls.Certificate{cliPair},
		RootCAs:      caPool,
		NextProtos:   []string{ZapStreamALPN},
	}
	conn, err := zaptransport.DialStripedPurePQ("tcp", addr, cliTLS, 2)
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()

	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)
	freq.Header.SetMethod(fasthttp.MethodPost)
	freq.SetRequestURI("/v1/echo")
	freq.SetBodyString("hello-zap-stream-payload")
	frame, err := zaphttp.MarshalRequest(freq)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := conn.OpenStream(zapStreamMethodHTTP, frame)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := s.Recv(); err != nil {
			_ = s.CloseSend()
			b.Fatal(err)
		}
		_ = s.CloseSend()
	}
}

func BenchmarkALPNZapStreamSSE(b *testing.B) {
	dir := b.TempDir()
	caFile, srvCertFile, srvKeyFile, caPool, cliPair := genPlaneMLDSA65PKIForBench(b, dir)

	handler := func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.Response.Header.Set("Content-Type", "text/event-stream")
		ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
			for range 8 {
				_, _ = w.WriteString("data: token-chunk-payload-0123456789abcdef\n\n")
				_ = w.Flush()
			}
		})
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	addr := rawLn.Addr().String()
	tlsCfg, err := loadPurePQServerTLSConfig(addr, srvCertFile, srvKeyFile, caFile)
	if err != nil {
		b.Fatal(err)
	}
	srv := &alpnZAPServer{addr: addr, handler: handler}
	go func() { _ = srv.serve(rawLn, tlsCfg) }()
	defer srv.Close()

	cliTLS := &tls.Config{
		Certificates: []tls.Certificate{cliPair},
		RootCAs:      caPool,
		NextProtos:   []string{ZapStreamALPN},
	}
	conn, err := zaptransport.DialStripedPurePQ("tcp", addr, cliTLS, 2)
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()

	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)
	freq.Header.SetMethod(fasthttp.MethodGet)
	freq.SetRequestURI("/v1/sse")
	frame, err := zaphttp.MarshalRequest(freq)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := conn.OpenStream(zapStreamMethodHTTP, frame)
		if err != nil {
			b.Fatal(err)
		}
		for {
			f, err := s.Recv()
			if err != nil {
				_ = s.CloseSend()
				b.Fatal(err)
			}
			if ft, _ := zaphttp.FrameTypeOf(f); ft == zaphttp.FrameEnd {
				break
			}
		}
		_ = s.CloseSend()
	}
}

func genPlaneMLDSA65PKIForBench(b *testing.B, dir string) (caFile, srvCertFile, srvKeyFile string, caPool *x509.CertPool, cliPair tls.Certificate) {
	b.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		b.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "plane-bench-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		b.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		b.Fatal(err)
	}
	caFile = filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		b.Fatal(err)
	}
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)

	makeLeaf := func(name string) (string, string, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			b.Fatal(err)
		}
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, k.Public(), caKey)
		if err != nil {
			b.Fatal(err)
		}
		kb, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			b.Fatal(err)
		}
		cf := filepath.Join(dir, name+".crt")
		kf := filepath.Join(dir, name+".key")
		if err := os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			b.Fatal(err)
		}
		pair, err := tls.LoadX509KeyPair(cf, kf)
		if err != nil {
			b.Fatal(err)
		}
		return cf, kf, pair
	}

	srvCertFile, srvKeyFile, _ = makeLeaf("bench-server")
	_, _, cliPair = makeLeaf("bench-client")
	return
}
