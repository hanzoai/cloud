// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

type testPQBundle struct {
	dir        string
	caPath     string
	cliCert    string
	cliKey     string
	srvPair    tls.Certificate
	caPool     *x509.CertPool
	serverName string
}

func makeTestPQBundle(t *testing.T, serverName string) testPQBundle {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-zt-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	makePair := func(cn string, serial int64, ext []x509.ExtKeyUsage) (tls.Certificate, string, string) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{cn, "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ext,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.PublicKey(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		kDER, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		cp := filepath.Join(dir, cn+".crt")
		kp := filepath.Join(dir, cn+".key")
		if err := os.WriteFile(cp, cPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kp, kPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatal(err)
		}
		return pair, cp, kp
	}

	srvPair, _, _ := makePair(serverName, 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	_, cliCert, cliKey := makePair(serverName, 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	return testPQBundle{
		dir:        dir,
		caPath:     caPath,
		cliCert:    cliCert,
		cliKey:     cliKey,
		srvPair:    srvPair,
		caPool:     caPool,
		serverName: serverName,
	}
}

func (b testPQBundle) setEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envHanzoZAPTLSCert, b.cliCert)
	t.Setenv(envHanzoZAPTLSKey, b.cliKey)
	t.Setenv(envHanzoZAPTLSCA, b.caPath)
	t.Setenv(envZAPTLSServerName, b.serverName)
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")
	t.Cleanup(func() { _ = defaultPurePQZAP.Close() })
}

func startPureNativePQZAPServer(t *testing.T, b testPQBundle, fn func(op OpRequest, send func(raw []byte) error)) string {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{b.srvPair},
		ClientCAs:              b.caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
	})
	pqLn := transport.WrapPurePQListener(rawLn, srvTLS)
	t.Cleanup(func() { _ = pqLn.Close() })

	go func() {
		for {
			c, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				if tc, ok := nc.(*tls.Conn); ok {
					if err := tc.Handshake(); err != nil {
						return
					}
				}
				br := bufio.NewReader(nc)
				var rbuf, wbuf []byte
				for {
					var err error
					rbuf, err = ReadZapFrameInto(br, rbuf, DefaultMaxZAPFrameSize)
					if err != nil {
						return
					}
					msg, err := zaplib.Parse(rbuf)
					if err != nil {
						return
					}
					op, err := ReadOpRequest(msg)
					if err != nil {
						return
					}
					send := func(raw []byte) error {
						var werr error
						wbuf, werr = WriteZapFrame(nc, wbuf, raw)
						return werr
					}
					fn(op, send)
				}
			}(c)
		}
	}()
	return rawLn.Addr().String()
}

func TestHTTPClient_PureNativePQZAP_UnaryAndStreaming(t *testing.T) {
	b := makeTestPQBundle(t, MeshInternalSNI)
	b.setEnv(t)

	addr := startPureNativePQZAPServer(t, b, func(op OpRequest, send func(raw []byte) error) {
		switch op.OpID {
		case "GET /v1/models":
			_ = send(BuildOpResponseBytes(OpResponse{
				Status: http.StatusOK,
				Headers: []HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
				},
				Payload: []byte(`{"object":"list","data":[{"id":"zen7-35b-a3b"}]}`),
			}))
		case "POST /v1/chat/completions":
			_ = send(BuildOpResponseBytes(OpResponse{
				Status:    http.StatusOK,
				EdgeFlags: EdgeFlagStreaming,
				Headers: []HeaderPair{
					{Key: "Content-Type", Value: "text/event-stream"},
				},
				Payload: []byte("data: {\"delta\":\"hello \"}\n\n"),
			}))
			_ = send(BuildStreamFrameBytes(StreamFrame{
				StreamID: op.StreamID,
				Seq:      1,
				Flags:    StreamFlagData | StreamFlagSSE,
				Data:     []byte("data: {\"delta\":\"native-pq\"}\n\n"),
			}))
			_ = send(BuildStreamFrameBytes(StreamFrame{
				StreamID: op.StreamID,
				Seq:      2,
				Flags:    StreamFlagEnd,
			}))
		}
	})

	cli := HTTPClient(5 * time.Second)

	resp, err := cli.Get("zap+native+pq://" + addr + "/v1/models")
	if err != nil {
		t.Fatalf("HTTPClient.Get(zap+native+pq://): %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "zen7-35b-a3b") {
		t.Fatalf("unary zap+native+pq response = %d %s", resp.StatusCode, string(body))
	}

	// Second request over zap+pq:// exercises pooled Pure-PQ connection + incremental streaming.
	sReq, _ := http.NewRequest(http.MethodPost, "zap+pq://"+addr+"/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	sReq.Header.Set("Accept", "text/event-stream")
	sReq.Header.Set("Content-Type", "application/json")
	sResp, err := cli.Do(sReq)
	if err != nil {
		t.Fatalf("HTTPClient.Do(zap+pq:// stream): %v", err)
	}
	sBody, _ := io.ReadAll(sResp.Body)
	_ = sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK || !strings.Contains(string(sBody), "hello ") || !strings.Contains(string(sBody), "native-pq") {
		t.Fatalf("streamed zap+pq response = %d %s", sResp.StatusCode, string(sBody))
	}
}

type dialingFakeZTX struct {
	sdkzt.Context
	targetAddr string
	dialed     atomic.Value
}

func (f *dialingFakeZTX) Authenticate() error { return nil }
func (f *dialingFakeZTX) Close()              {}
func (f *dialingFakeZTX) Dial(serviceName string) (edge.Conn, error) {
	f.dialed.Store(serviceName)
	c, err := net.DialTimeout("tcp", f.targetAddr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	return fakeEdgeConn{nc: c}, nil
}
func (f *dialingFakeZTX) DialWithOptions(serviceName string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	return f.Dial(serviceName)
}

func (f fakeEdgeConn) Read(b []byte) (int, error)         { return f.nc.Read(b) }
func (f fakeEdgeConn) Write(b []byte) (int, error)        { return f.nc.Write(b) }
func (f fakeEdgeConn) LocalAddr() net.Addr                { return f.nc.LocalAddr() }
func (f fakeEdgeConn) RemoteAddr() net.Addr               { return f.nc.RemoteAddr() }
func (f fakeEdgeConn) SetDeadline(t time.Time) error      { return f.nc.SetDeadline(t) }
func (f fakeEdgeConn) SetReadDeadline(t time.Time) error  { return f.nc.SetReadDeadline(t) }
func (f fakeEdgeConn) SetWriteDeadline(t time.Time) error { return f.nc.SetWriteDeadline(t) }

func TestHTTPClient_PureNativePQZAP_RoutesDotZTOverFabric(t *testing.T) {
	b := makeTestPQBundle(t, MeshInternalSNI)
	b.setEnv(t)
	t.Setenv(envZAPTLSServerName, "")

	addr := startPureNativePQZAPServer(t, b, func(op OpRequest, send func(raw []byte) error) {
		_ = send(BuildOpResponseBytes(OpResponse{
			Status:  http.StatusOK,
			Payload: []byte("zt-native-pq-ok:" + op.OpID),
		}))
	})

	ztx := &dialingFakeZTX{targetAddr: addr}
	installFakeFabric(t, func() (sdkzt.Context, error) { return ztx, nil })

	resp, err := HTTPClient(5 * time.Second).Get("zap+native+pq://dgx.zt:36901/v1/models")
	if err != nil {
		t.Fatalf("HTTPClient.Get(zap+native+pq://dgx.zt:36901/v1/models): %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if got, _ := ztx.dialed.Load().(string); got != "dgx" {
		t.Fatalf("ZT dialed service = %q, want %q", got, "dgx")
	}
	if resp.StatusCode != http.StatusOK || string(body) != "zt-native-pq-ok:GET /v1/models" {
		t.Fatalf("zt zap+native+pq response = %d %q", resp.StatusCode, string(body))
	}
}

func TestPurePQZAPTransport_FailClosedChecks(t *testing.T) {
	t.Run("rejects legacy zap-http scheme fail-closed", func(t *testing.T) {
		cli := HTTPClient(5 * time.Second)
		for _, bad := range []string{"zap-http://127.0.0.1:9653/v1/models", "zap+http://127.0.0.1:9653/v1/models", "zaphttp://127.0.0.1:9653/v1/models"} {
			_, err := cli.Get(bad)
			if err == nil || !errors.Is(err, ErrZapHTTPForbidden) {
				t.Fatalf("Get(%q) = %v, want ErrZapHTTPForbidden", bad, err)
			}
		}
	})

	t.Run("missing credentials fails closed", func(t *testing.T) {
		t.Cleanup(SetDefaultPQTLSPathForTest(t.TempDir()))
		t.Setenv(envHanzoZAPTLSCert, "")
		t.Setenv(envHanzoZAPTLSKey, "")
		t.Setenv(envHanzoZAPTLSCA, "")
		t.Setenv(envHanzoPQTLSDir, "")

		tr := NewPurePQZAPTransport()
		req, _ := http.NewRequest(http.MethodGet, "zap+native+pq://127.0.0.1:9653/health", nil)
		_, err := tr.RoundTrip(req)
		if err == nil || !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("RoundTrip without PQ certs = %v, want ErrPurePQRequired", err)
		}
	})

	t.Run("rejects classical ECDSA P-256 server", func(t *testing.T) {
		b := makeTestPQBundle(t, MeshInternalSNI)
		b.setEnv(t)

		eck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(9),
			Subject:      pkix.Name{CommonName: MeshInternalSNI},
			DNSNames:     []string{MeshInternalSNI, "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &eck.PublicKey, eck)
		if err != nil {
			t.Fatal(err)
		}
		kDER, _ := x509.MarshalPKCS8PrivateKey(eck)
		ecPair, err := tls.X509KeyPair(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER}),
		)
		if err != nil {
			t.Fatal(err)
		}
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			Certificates: []tls.Certificate{ecPair},
			MinVersion:   tls.VersionTLS13,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_ = nc.(*tls.Conn).Handshake()
				}(c)
			}
		}()

		tr := NewPurePQZAPTransport()
		req, _ := http.NewRequest(http.MethodGet, "zap+native+pq://"+ln.Addr().String()+"/health", nil)
		if _, err := tr.RoundTrip(req); err == nil {
			t.Fatal("RoundTrip against classical ECDSA P-256 server succeeded, want fail-closed error")
		}
	})
}

func TestWrapZAPTransport_DelegatesHTTPAndRoutesNativePQ(t *testing.T) {
	b := makeTestPQBundle(t, MeshInternalSNI)
	b.setEnv(t)

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("http-ok"))
	}))
	defer httpSrv.Close()

	zapAddr := startPureNativePQZAPServer(t, b, func(op OpRequest, send func(raw []byte) error) {
		_ = send(BuildOpResponseBytes(OpResponse{
			Status:  http.StatusOK,
			Payload: []byte("native-zap-ok"),
		}))
	})

	cli := &http.Client{Transport: WrapZAPTransport(nil), Timeout: 5 * time.Second}

	r1, err := cli.Get(httpSrv.URL)
	if err != nil {
		t.Fatalf("WrapZAPTransport HTTP: %v", err)
	}
	b1, _ := io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	if string(b1) != "http-ok" {
		t.Fatalf("HTTP body = %q, want http-ok", string(b1))
	}

	r2, err := cli.Get("zap+native+pq://" + zapAddr + "/v1/models")
	if err != nil {
		t.Fatalf("WrapZAPTransport zap+native+pq: %v", err)
	}
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if string(b2) != "native-zap-ok" {
		t.Fatalf("zap+native+pq body = %q, want native-zap-ok", string(b2))
	}

	r3, err := cli.Get("zap://" + zapAddr + "/v1/models")
	if err != nil {
		t.Fatalf("WrapZAPTransport zap://: %v", err)
	}
	b3, _ := io.ReadAll(r3.Body)
	_ = r3.Body.Close()
	if string(b3) != "native-zap-ok" {
		t.Fatalf("zap:// body = %q, want native-zap-ok", string(b3))
	}
}

func TestCanonicalZAPScheme_UnconditionalPurePQFailClosed(t *testing.T) {
	if !strings.Contains(ErrZapHTTPForbidden.Error(), "zap://") {
		t.Fatalf("ErrZapHTTPForbidden = %q, want canonical zap:// mention", ErrZapHTTPForbidden.Error())
	}

	t.Run("enforces_mlkem1024_mldsa65_nextprotos_nil_and_for_target", func(t *testing.T) {
		b := makeTestPQBundle(t, MeshInternalSNI)
		b.setEnv(t)

		var sawState atomic.Value
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srvTLS := transport.PurePQTLSConfig(&tls.Config{
			Certificates:           []tls.Certificate{b.srvPair},
			ClientCAs:              b.caPool,
			ClientAuth:             tls.RequireAndVerifyClientCert,
			SessionTicketsDisabled: true,
		})
		pqLn := transport.WrapPurePQListener(rawLn, srvTLS)
		t.Cleanup(func() { _ = pqLn.Close() })

		go func() {
			for {
				c, aerr := pqLn.Accept()
				if aerr != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					if tc, ok := nc.(*tls.Conn); ok {
						if err := tc.Handshake(); err != nil {
							return
						}
						sawState.Store(tc.ConnectionState())
					}
					br := bufio.NewReader(nc)
					var rbuf, wbuf []byte
					for {
						var err error
						rbuf, err = ReadZapFrameInto(br, rbuf, DefaultMaxZAPFrameSize)
						if err != nil {
							return
						}
						msg, err := zaplib.Parse(rbuf)
						if err != nil {
							return
						}
						op, err := ReadOpRequest(msg)
						if err != nil {
							return
						}
						wbuf, err = WriteZapFrame(nc, wbuf, BuildOpResponseBytes(OpResponse{
							Status:  http.StatusOK,
							Payload: []byte("canon-zap:" + op.OpID),
						}))
						if err != nil {
							return
						}
					}
				}(c)
			}
		}()
		addr := rawLn.Addr().String()

		// Direct zap:// request via HTTPClient.
		cli := HTTPClient(5 * time.Second)
		resp, err := cli.Get("zap://" + addr + "/v1/health")
		if err != nil {
			t.Fatalf("HTTPClient.Get(zap://): %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "canon-zap:GET /v1/health" {
			t.Fatalf("zap:// response = %d %q", resp.StatusCode, string(body))
		}
		st, ok := sawState.Load().(tls.ConnectionState)
		if !ok {
			t.Fatal("server did not observe TLS connection state")
		}
		if st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 || st.NegotiatedProtocol != "" {
			t.Fatalf("zap:// negotiated version=%x curve=%v alpn=%q, want TLS 1.3 + MLKEM1024 + empty ALPN",
				st.Version, st.CurveID, st.NegotiatedProtocol)
		}
		if len(st.PeerCertificates) == 0 || st.PeerCertificates[0].PublicKeyAlgorithm != x509.MLDSA {
			t.Fatalf("zap:// peer cert not ML-DSA: %v", st.PeerCertificates)
		}

		// ForTarget over ZT fabric (zap://dgx.zt:9653).
		ztx := &dialingFakeZTX{targetAddr: addr}
		installFakeFabric(t, func() (sdkzt.Context, error) { return ztx, nil })
		tr := NewPurePQZAPTransport()
		t.Cleanup(func() { _ = tr.Close() })
		req, _ := http.NewRequest(http.MethodGet, "https://api.hanzo.ai/v1/models", nil)
		ftResp, err := tr.ForTarget("dgx.zt:9653").RoundTrip(req)
		if err != nil {
			t.Fatalf("ForTarget(dgx.zt:9653): %v", err)
		}
		ftBody, _ := io.ReadAll(ftResp.Body)
		_ = ftResp.Body.Close()
		if got, _ := ztx.dialed.Load().(string); got != "dgx" {
			t.Fatalf("ForTarget ZT dialed service = %q, want dgx", got)
		}
		if string(ftBody) != "canon-zap:GET /v1/models" {
			t.Fatalf("ForTarget response = %q, want canon-zap:GET /v1/models", string(ftBody))
		}
	})

	t.Run("missing_certs_fails_closed_for_zap_scheme", func(t *testing.T) {
		t.Cleanup(SetDefaultPQTLSPathForTest(t.TempDir()))
		t.Setenv(envHanzoZAPTLSCert, "")
		t.Setenv(envHanzoZAPTLSKey, "")
		t.Setenv(envHanzoZAPTLSCA, "")
		t.Setenv(envHanzoPQTLSDir, "")

		tr := NewPurePQZAPTransport()
		req, _ := http.NewRequest(http.MethodGet, "zap://127.0.0.1:9653/health", nil)
		if _, err := tr.RoundTrip(req); err == nil || !errors.Is(err, transport.ErrPurePQRequired) {
			t.Fatalf("RoundTrip(zap://) without PQ certs = %v, want ErrPurePQRequired", err)
		}
	})

	t.Run("p256_client_cert_rejected_fail_closed_for_zap_scheme", func(t *testing.T) {
		dir := t.TempDir()
		eck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(10),
			Subject:               pkix.Name{CommonName: MeshInternalSNI},
			DNSNames:              []string{MeshInternalSNI, "localhost"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &eck.PublicKey, eck)
		if err != nil {
			t.Fatal(err)
		}
		kDER, _ := x509.MarshalPKCS8PrivateKey(eck)
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		cp := filepath.Join(dir, "tls.crt")
		kp := filepath.Join(dir, "tls.key")
		capath := filepath.Join(dir, "ca.crt")
		_ = os.WriteFile(cp, cPEM, 0o600)
		_ = os.WriteFile(kp, kPEM, 0o600)
		_ = os.WriteFile(capath, cPEM, 0o600)

		t.Setenv(envHanzoZAPTLSCert, cp)
		t.Setenv(envHanzoZAPTLSKey, kp)
		t.Setenv(envHanzoZAPTLSCA, capath)
		t.Setenv(envHanzoPQTLSDir, "")

		tr := NewPurePQZAPTransport()
		req, _ := http.NewRequest(http.MethodGet, "zap://127.0.0.1:9653/health", nil)
		_, err = tr.RoundTrip(req)
		if err == nil || !errors.Is(err, ErrP256Banned) {
			t.Fatalf("RoundTrip(zap://) with P-256 client cert = %v, want ErrP256Banned", err)
		}
	})

	t.Run("p256_server_rejected_fail_closed_for_zap_scheme", func(t *testing.T) {
		b := makeTestPQBundle(t, MeshInternalSNI)
		b.setEnv(t)

		eck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(11),
			Subject:      pkix.Name{CommonName: MeshInternalSNI},
			DNSNames:     []string{MeshInternalSNI, "localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &eck.PublicKey, eck)
		if err != nil {
			t.Fatal(err)
		}
		kDER, _ := x509.MarshalPKCS8PrivateKey(eck)
		ecPair, err := tls.X509KeyPair(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER}),
		)
		if err != nil {
			t.Fatal(err)
		}
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			Certificates: []tls.Certificate{ecPair},
			MinVersion:   tls.VersionTLS13,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					_ = nc.(*tls.Conn).Handshake()
				}(c)
			}
		}()

		tr := NewPurePQZAPTransport()
		req, _ := http.NewRequest(http.MethodGet, "zap://"+ln.Addr().String()+"/health", nil)
		if _, err := tr.RoundTrip(req); err == nil {
			t.Fatal("RoundTrip(zap://) against P-256 server succeeded, want fail-closed error")
		}
	})
}

func TestZAPDefaultPort9999AndExplicitPortPreserved(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantPort string
	}{
		{"zap://cloud.zt", "cloud.zt", "9999"},
		{"zap://cloud.zt:9653", "cloud.zt", "9653"},
		{"zap://s3.zt", "s3.zt", "9999"},
		{"zap://s3.zt:18901", "s3.zt", "18901"},
		{"zap://mpc.zt", "mpc.zt", "9999"},
		{"zap://mpc.zt:9182", "mpc.zt", "9182"},
		{"zap://pubsub.zt", "pubsub.zt", "9999"},
		{"zap+pq://cloud.zt", "cloud.zt", "9999"},
		{"zap+native+pq://cloud.zt", "cloud.zt", "9999"},
		{"zap+native+pq://cloud.zt:9653", "cloud.zt", "9653"},
		{"zap://[::1]", "::1", "9999"},
		{"zap://[::1]:9653", "::1", "9653"},
		{"cloud.zt", "cloud.zt", "9999"},
		{"cloud.zt:9653", "cloud.zt", "9653"},
	}
	for _, tc := range cases {
		h, p, err := ResolveZAPTarget(tc.raw)
		if err != nil {
			t.Errorf("ResolveZAPTarget(%q) error: %v", tc.raw, err)
			continue
		}
		if h != tc.wantHost || p != tc.wantPort {
			t.Errorf("ResolveZAPTarget(%q) = (%q, %q), want (%q, %q)", tc.raw, h, p, tc.wantHost, tc.wantPort)
		}
	}
	if _, _, err := ResolveZAPTarget("zap-http://cloud.zt"); !errors.Is(err, ErrZapHTTPForbidden) {
		t.Fatalf("ResolveZAPTarget(zap-http://cloud.zt) = %v, want ErrZapHTTPForbidden", err)
	}

	b := makeTestPQBundle(t, MeshInternalSNI)
	b.setEnv(t)

	var sawState atomic.Value
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{b.srvPair},
		ClientCAs:              b.caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
	})
	pqLn := transport.WrapPurePQListener(rawLn, srvTLS)
	t.Cleanup(func() { _ = pqLn.Close() })
	go func() {
		for {
			c, aerr := pqLn.Accept()
			if aerr != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				if tc, ok := nc.(*tls.Conn); ok {
					if err := tc.Handshake(); err != nil {
						return
					}
					sawState.Store(tc.ConnectionState())
				}
				br := bufio.NewReader(nc)
				var rbuf, wbuf []byte
				for {
					var err error
					rbuf, err = ReadZapFrameInto(br, rbuf, DefaultMaxZAPFrameSize)
					if err != nil {
						return
					}
					msg, err := zaplib.Parse(rbuf)
					if err != nil {
						return
					}
					op, err := ReadOpRequest(msg)
					if err != nil {
						return
					}
					wbuf, err = WriteZapFrame(nc, wbuf, BuildOpResponseBytes(OpResponse{
						Status:  http.StatusOK,
						Payload: []byte("ok:" + op.OpID),
					}))
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	srvAddr := rawLn.Addr().String()

	// Verify TCP dial target defaults to :9999 when omitted and preserves explicit :port,
	// while still negotiating Pure-PQ ML-KEM-1024 + ML-DSA-65 (NextProtos: nil).
	var dialedTCP atomic.Value
	tr := NewPurePQZAPTransportWithOptions(PurePQZAPOptions{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialedTCP.Store(addr)
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, srvAddr)
		},
		DialZT: func(ctx context.Context, svc string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", srvAddr)
		},
	})
	t.Cleanup(func() { _ = tr.Close() })

	tcpCases := []struct {
		url      string
		wantAddr string
	}{
		{"zap://cloud.hanzo.svc/v1/health", "cloud.hanzo.svc:9999"},
		{"zap://cloud.hanzo.svc:9653/v1/health", "cloud.hanzo.svc:9653"},
		{"zap+pq://s3.hanzo.svc/v1/health", "s3.hanzo.svc:9999"},
		{"zap+pq://s3.hanzo.svc:18901/v1/health", "s3.hanzo.svc:18901"},
	}
	for _, tc := range tcpCases {
		req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip(%q): %v", tc.url, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if got, _ := dialedTCP.Load().(string); got != tc.wantAddr {
			t.Fatalf("RoundTrip(%q) dialed TCP %q, want %q", tc.url, got, tc.wantAddr)
		}
		st, ok := sawState.Load().(tls.ConnectionState)
		if !ok || st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 || st.NegotiatedProtocol != "" {
			t.Fatalf("RoundTrip(%q) negotiated version=%x curve=%v alpn=%q, want TLS 1.3 + MLKEM1024 + nil ALPN",
				tc.url, st.Version, st.CurveID, st.NegotiatedProtocol)
		}
		if len(st.PeerCertificates) == 0 || st.PeerCertificates[0].PublicKeyAlgorithm != x509.MLDSA {
			t.Fatalf("RoundTrip(%q) peer cert not ML-DSA", tc.url)
		}
	}

	// Verify port-less *.zt targets resolve to :9999 pools while explicit :9653 stays separate.
	for _, u := range []string{
		"zap://cloud.zt/v1/health",
		"zap://cloud.zt:9653/v1/health",
		"zap://s3.zt/v1/health",
		"zap://mpc.zt/v1/health",
		"zap://pubsub.zt/v1/health",
	} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip(%q): %v", u, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	tr.mu.RLock()
	for _, wantKey := range []string{
		"zt://cloud|cloud.zt:9999",
		"zt://cloud|cloud.zt:9653",
		"zt://s3|s3.zt:9999",
		"zt://mpc|mpc.zt:9999",
		"zt://pubsub|pubsub.zt:9999",
	} {
		if _, ok := tr.pools[wantKey]; !ok {
			t.Errorf("expected ZAP connection pool %q to exist (pools=%v)", wantKey, tr.pools)
		}
	}
	tr.mu.RUnlock()
}
