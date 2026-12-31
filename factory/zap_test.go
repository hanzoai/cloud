// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package factory

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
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
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/readiness"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

type forgeTestPKI struct {
	dir        string
	caFile     string
	certFile   string
	keyFile    string
	srvCert    string
	srvKey     string
	serverTLS  *tls.Config
	caPool     *x509.CertPool
	clientCert tls.Certificate
}

func makeForgeMLDSA65PKI(t *testing.T) forgeTestPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "forge-zap-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", "git.hanzo.svc.cluster.local", "hanzo-pq-zap.internal"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, key.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey(%s): %v", cn, err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return cPEM, kPEM, pair
	}

	sCertPEM, sKeyPEM, sPair := signLeaf(2, "git-server", x509.ExtKeyUsageServerAuth)
	cCertPEM, cKeyPEM, cPair := signLeaf(3, "cloud-client", x509.ExtKeyUsageClientAuth)

	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	srvCert := filepath.Join(dir, "server.crt")
	srvKey := filepath.Join(dir, "server.key")
	if err := os.WriteFile(certFile, cCertPEM, 0o600); err != nil {
		t.Fatalf("write tls.crt: %v", err)
	}
	if err := os.WriteFile(keyFile, cKeyPEM, 0o600); err != nil {
		t.Fatalf("write tls.key: %v", err)
	}
	if err := os.WriteFile(srvCert, sCertPEM, 0o600); err != nil {
		t.Fatalf("write server.crt: %v", err)
	}
	if err := os.WriteFile(srvKey, sKeyPEM, 0o600); err != nil {
		t.Fatalf("write server.key: %v", err)
	}

	serverTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{sPair},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	})

	return forgeTestPKI{
		dir:        dir,
		caFile:     caFile,
		certFile:   certFile,
		keyFile:    keyFile,
		srvCert:    srvCert,
		srvKey:     srvKey,
		serverTLS:  serverTLS,
		caPool:     caPool,
		clientCert: cPair,
	}
}

func makeForgeP256Bundle(t *testing.T) (certFile, keyFile, caFile string, pair tls.Certificate) {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "classical-p256"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatalf("CreateCertificate(P256): %v", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey(P256): %v", err)
	}
	cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	caFile = filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(certFile, cPEM, 0o600)
	_ = os.WriteFile(keyFile, kPEM, 0o600)
	_ = os.WriteFile(caFile, cPEM, 0o600)
	pair, err = tls.X509KeyPair(cPEM, kPEM)
	if err != nil {
		t.Fatalf("X509KeyPair(P256): %v", err)
	}
	return certFile, keyFile, caFile, pair
}

type countingAcceptLn struct {
	net.Listener
	accepts atomic.Int64
	mu      sync.Mutex
	conns   []net.Conn
}

func (l *countingAcceptLn) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepts.Add(1)
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

func (l *countingAcceptLn) dropAll() {
	l.mu.Lock()
	conns := l.conns
	l.conns = nil
	l.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func opHeader(op cloudzt.OpRequest, key string) string {
	for _, kv := range op.Headers {
		if strings.EqualFold(kv.Key, key) {
			return kv.Value
		}
	}
	return ""
}

func opPath(op cloudzt.OpRequest) string {
	_, uri, ok := strings.Cut(op.OpID, " ")
	if !ok {
		uri = op.OpID
	}
	if i := strings.IndexByte(uri, '?'); i >= 0 {
		return uri[:i]
	}
	return uri
}

func startPureNativePQZAPForgeServer(t *testing.T, pki forgeTestPKI, handler func(op cloudzt.OpRequest, send func(raw []byte) error)) (string, *countingAcceptLn) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	cln := &countingAcceptLn{Listener: transport.WrapPurePQListener(rawLn, pki.serverTLS)}
	go func() {
		for {
			c, err := cln.Accept()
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
					rbuf, err = cloudzt.ReadZapFrameInto(br, rbuf, cloudzt.DefaultMaxZAPFrameSize)
					if err != nil {
						return
					}
					msg, err := zaplib.Parse(rbuf)
					if err != nil {
						return
					}
					op, err := cloudzt.ReadOpRequest(msg)
					if err != nil {
						return
					}
					send := func(raw []byte) error {
						var werr error
						wbuf, werr = cloudzt.WriteZapFrame(nc, wbuf, raw)
						return werr
					}
					handler(op, send)
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		cln.dropAll()
		_ = cln.Close()
	})
	return rawLn.Addr().String(), cln
}

func makeMiniTarGz(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: "repo/" + name,
		Mode: 0o644,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func setForgeZAPEnv(t *testing.T, cert, key, ca string) {
	t.Helper()
	t.Setenv("FORGE_ZAP_TLS_CERT", cert)
	t.Setenv("FORGE_ZAP_TLS_KEY", key)
	t.Setenv("FORGE_ZAP_TLS_CA", ca)
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("FORGE_ZAP_TLS_SERVER_NAME", "")
	t.Setenv("ZAP_TLS_SERVER_NAME", "")
}

func TestForgeClient_PurePQZAP_50ConcurrentAndReconnect(t *testing.T) {
	pki := makeForgeMLDSA65PKI(t)
	archiveBytes := makeMiniTarGz(t, "README.md", "pure-pq-forge-stream")

	addr, cln := startPureNativePQZAPForgeServer(t, pki, func(op cloudzt.OpRequest, send func(raw []byte) error) {
		if opHeader(op, "Authorization") != "Bearer machine-jwt" {
			_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{Status: http.StatusUnauthorized}))
			return
		}
		switch opPath(op) {
		case "/v1/repos/hanzoai/cloud":
			_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{
				Status: http.StatusOK,
				Headers: []cloudzt.HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
				},
				Payload: []byte(`{"name":"cloud","full_name":"hanzoai/cloud","default_branch":"main"}`),
			}))
		case "/v1/repos/hanzoai/cloud/archive/main.tar.gz":
			mid := len(archiveBytes) / 2
			_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{
				Status:    http.StatusOK,
				EdgeFlags: cloudzt.EdgeFlagStreaming,
				Headers: []cloudzt.HeaderPair{
					{Key: "Content-Type", Value: "application/gzip"},
				},
			}))
			_ = send(cloudzt.BuildStreamFrameBytes(cloudzt.StreamFrame{
				StreamID: op.StreamID,
				Seq:      1,
				Flags:    cloudzt.StreamFlagData,
				Data:     archiveBytes[:mid],
			}))
			_ = send(cloudzt.BuildStreamFrameBytes(cloudzt.StreamFrame{
				StreamID: op.StreamID,
				Seq:      2,
				Flags:    cloudzt.StreamFlagData | cloudzt.StreamFlagEnd,
				Data:     archiveBytes[mid:],
			}))
		default:
			_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{Status: http.StatusNotFound}))
		}
	})

	setForgeZAPEnv(t, pki.certFile, pki.keyFile, pki.caFile)
	t.Cleanup(func() { _ = defaultZAPTransport.Close() })

	_ = defaultZAPTransport.Close()
	beforeLoads := defaultZAPTransport.tlsLoads()

	client, err := New("zap+pq://"+addr, "machine-jwt")
	if err != nil {
		t.Fatalf("New(zap+pq://): %v", err)
	}

	const concurrency = 50
	var wg sync.WaitGroup
	errCh := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if idx%5 == 0 {
				resp, oerr := client.As("alice").open(ctx, "/repos/hanzoai/cloud/archive/main.tar.gz", nil, "application/gzip")
				if oerr != nil {
					errCh <- fmt.Errorf("req %d archive open: %w", idx, oerr)
					return
				}
				got, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if rerr != nil || !bytes.Equal(got, archiveBytes) {
					errCh <- fmt.Errorf("req %d archive body mismatch: len=%d err=%v", idx, len(got), rerr)
				}
				return
			}
			repo, rerr := client.As("alice").Repo(ctx, "hanzoai", "cloud")
			if rerr != nil {
				errCh <- fmt.Errorf("req %d Repo: %w", idx, rerr)
				return
			}
			if repo.FullName != "hanzoai/cloud" || repo.Branch != "main" {
				errCh <- fmt.Errorf("req %d unexpected repo: %+v", idx, repo)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if loads := defaultZAPTransport.tlsLoads() - beforeLoads; loads != 1 {
		t.Fatalf("cached TLS config loaded %d times across 50 concurrent calls, want 1", loads)
	}

	// Peer drop -> automatic transparent reconnect on next call.
	beforeDrop := cln.accepts.Load()
	cln.dropAll()
	time.Sleep(25 * time.Millisecond)

	repo, err := client.Machine().Repo(context.Background(), "hanzoai", "cloud")
	if err != nil {
		t.Fatalf("Repo after peer drop: %v", err)
	}
	if repo.FullName != "hanzoai/cloud" {
		t.Fatalf("unexpected repo after reconnect: %+v", repo)
	}
	if after := cln.accepts.Load(); after <= beforeDrop {
		t.Fatalf("expected reconnect handshakes > %d, got %d", beforeDrop, after)
	}
}

func TestForgeClient_PurePQZAP_StreamEndDrainReusesConn(t *testing.T) {
	pki := makeForgeMLDSA65PKI(t)

	addr, cln := startPureNativePQZAPForgeServer(t, pki, func(op cloudzt.OpRequest, send func(raw []byte) error) {
		_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{
			Status:    http.StatusOK,
			EdgeFlags: cloudzt.EdgeFlagStreaming,
			Headers: []cloudzt.HeaderPair{
				{Key: "Content-Type", Value: "application/json"},
			},
			Payload: []byte(`{"name":"cloud","full_name":"hanzoai/cloud"}`),
		}))
		_ = send(cloudzt.BuildStreamFrameBytes(cloudzt.StreamFrame{
			StreamID: op.StreamID,
			Seq:      1,
			Flags:    cloudzt.StreamFlagEnd,
		}))
	})

	setForgeZAPEnv(t, pki.certFile, pki.keyFile, pki.caFile)
	tr := NewPurePQZAPTransport()
	t.Cleanup(func() { _ = tr.Close() })

	client, err := New("zap+pq://"+addr, "machine-jwt")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client.http = &http.Client{Timeout: 10 * time.Second, Transport: tr}

	// json.NewDecoder stops reading at '}' without calling an extra Read() for
	// StreamFlagEnd; nativeZAPStreamBody.Close() MUST drain StreamFlagEnd so the
	// single Pure-PQ connection stays pooled across all 10 sequential requests.
	for i := 0; i < 10; i++ {
		repo, err := client.Machine().Repo(context.Background(), "hanzoai", "cloud")
		if err != nil {
			t.Fatalf("iter %d Repo: %v", i, err)
		}
		if repo.FullName != "hanzoai/cloud" {
			t.Fatalf("iter %d unexpected repo: %+v", i, repo)
		}
	}

	if accepts := cln.accepts.Load(); accepts != 1 {
		t.Fatalf("10 streamed native PQ ZAP calls used %d handshakes, want 1 (StreamFlagEnd drain must pool conn)", accepts)
	}
}

func TestForgeClient_PurePQZAP_RejectsClassicalPlaintextAndZapHTTP(t *testing.T) {
	pki := makeForgeMLDSA65PKI(t)
	p256Cert, p256Key, p256CA, p256Pair := makeForgeP256Bundle(t)

	// 1. Classical P-256 TLS server MUST be rejected on both zap+pq:// and zap://.
	classicalLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates:     []tls.Certificate{p256Pair},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
	})
	if err != nil {
		t.Fatalf("tls.Listen(P256): %v", err)
	}
	defer classicalLn.Close()
	go func() {
		for {
			c, err := classicalLn.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_ = nc.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	// 2. Hybrid X25519MLKEM768-only server MUST be rejected (Pure-PQ requires MLKEM1024).
	hybridTLS := pki.serverTLS.Clone()
	hybridTLS.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	hybridTLS.VerifyConnection = nil
	hybridLn, err := tls.Listen("tcp", "127.0.0.1:0", hybridTLS)
	if err != nil {
		t.Fatalf("tls.Listen(hybrid): %v", err)
	}
	defer hybridLn.Close()
	go func() {
		for {
			c, err := hybridLn.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_ = nc.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	// 3. Plaintext HTTP/TCP server MUST be rejected on both zap+pq:// and zap://.
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"name":"cloud"}`))
	}))
	defer plainSrv.Close()
	plainAddr := strings.TrimPrefix(plainSrv.URL, "http://")

	setForgeZAPEnv(t, pki.certFile, pki.keyFile, pki.caFile)

	for _, scheme := range []string{"zap+pq://", "zap://"} {
		for name, target := range map[string]string{
			"classical-P256":  classicalLn.Addr().String(),
			"hybrid-MLKEM768": hybridLn.Addr().String(),
			"plaintext-HTTP":  plainAddr,
		} {
			t.Run(scheme+name, func(t *testing.T) {
				tr := NewPurePQZAPTransport()
				defer func() { _ = tr.Close() }()
				c, err := New(scheme+target, "machine-jwt")
				if err != nil {
					t.Fatalf("New(%s%s): %v", scheme, target, err)
				}
				c.http = &http.Client{Timeout: 3 * time.Second, Transport: tr}
				if _, err := c.Machine().Repo(context.Background(), "hanzoai", "cloud"); err == nil {
					t.Fatalf("%s against %s MUST fail closed, got nil error", scheme, name)
				}
			})
		}
	}

	// 4. Classical P-256 client certificate MUST be rejected with ErrPurePQRequired.
	setForgeZAPEnv(t, p256Cert, p256Key, p256CA)
	trP256 := NewPurePQZAPTransport()
	defer func() { _ = trP256.Close() }()
	c, err := New("zap+pq://"+classicalLn.Addr().String(), "machine-jwt")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.http = &http.Client{Timeout: 3 * time.Second, Transport: trP256}
	if _, err := c.Machine().Repo(context.Background(), "hanzoai", "cloud"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("P-256 client cert err = %v, want ErrPurePQRequired", err)
	}

	// 5. Missing client TLS material MUST fail closed with ErrPurePQRequired.
	setForgeZAPEnv(t, "", "", "")
	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(filepath.Join(t.TempDir(), "missing")))
	trEmpty := NewPurePQZAPTransport()
	defer func() { _ = trEmpty.Close() }()
	c.http = &http.Client{Timeout: 3 * time.Second, Transport: trEmpty}
	if _, err := c.Machine().Repo(context.Background(), "hanzoai", "cloud"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("missing TLS material err = %v, want ErrPurePQRequired", err)
	}

	// 6. Legacy ZAP-HTTP/1.0 schemes MUST fail closed with ErrZapHTTPForbidden.
	for _, bad := range []string{"zap-http://127.0.0.1:9653", "zap+http://127.0.0.1:9653", "zaphttp://127.0.0.1:9653"} {
		if _, err := parseZAPEndpoint(bad); !errors.Is(err, cloudzt.ErrZapHTTPForbidden) {
			t.Fatalf("parseZAPEndpoint(%q) err = %v, want ErrZapHTTPForbidden", bad, err)
		}
	}
}

func TestForgeClient_DefaultPQTLSPathFallback(t *testing.T) {
	pki := makeForgeMLDSA65PKI(t)
	addr, cln := startPureNativePQZAPForgeServer(t, pki, func(op cloudzt.OpRequest, send func(raw []byte) error) {
		_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{
			Status: http.StatusOK,
			Headers: []cloudzt.HeaderPair{
				{Key: "Content-Type", Value: "application/json"},
			},
			Payload: []byte(`{"name":"cloud","full_name":"hanzoai/cloud","default_branch":"main"}`),
		}))
	})

	setForgeZAPEnv(t, "", "", "")
	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(pki.dir))

	tr := NewPurePQZAPTransport()
	defer func() { _ = tr.Close() }()
	c, err := New("zap+pq://"+addr, "machine-jwt")
	if err != nil {
		t.Fatalf("New(zap+pq://): %v", err)
	}
	c.http = &http.Client{Timeout: 5 * time.Second, Transport: tr}

	repo, err := c.Machine().Repo(context.Background(), "hanzoai", "cloud")
	if err != nil {
		t.Fatalf("Repo over zero-env DefaultPQTLSPath: %v", err)
	}
	if repo.FullName != "hanzoai/cloud" || repo.Branch != "main" {
		t.Fatalf("unexpected repo: %+v", repo)
	}
	if accepts := cln.accepts.Load(); accepts < 1 {
		t.Fatalf("expected >=1 Pure-PQ handshake, got %d", accepts)
	}
}

func TestSource_ZAPEndpoint_PreservesPublicOriginAndAudience(t *testing.T) {
	pki := makeForgeMLDSA65PKI(t)

	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("resource") != "https://factory.hanzo.test" {
			http.Error(w, "wrong audience: "+r.Form.Get("resource"), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": machineJWT,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        r.Form.Get("scope"),
		})
	}))
	defer iamSrv.Close()
	nativeWorkload(t, iamSrv.URL)

	var seenHosts sync.Map
	addr, cln := startPureNativePQZAPForgeServer(t, pki, func(op cloudzt.OpRequest, send func(raw []byte) error) {
		path := opPath(op)
		seenHosts.Store(path, opHeader(op, "Host"))
		switch path {
		case "/v1/identity-authority":
			body, _ := json.Marshal(map[string]any{
				"authority": "hanzo-iam",
				"issuer":    iamSrv.URL,
				"audience":  "https://factory.hanzo.test",
			})
			_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{
				Status: http.StatusOK,
				Headers: []cloudzt.HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
				},
				Payload: body,
			}))
		case "/v1/repos/hanzoai/cloud":
			_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{
				Status: http.StatusOK,
				Headers: []cloudzt.HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
				},
				Payload: []byte(`{"name":"cloud","full_name":"hanzoai/cloud"}`),
			}))
		default:
			_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{Status: http.StatusNotFound}))
		}
	})

	setForgeZAPEnv(t, pki.certFile, pki.keyFile, pki.caFile)
	t.Setenv(ZAPEndpointEnv, "zap+pq://"+addr)
	t.Cleanup(func() { _ = defaultZAPTransport.Close() })
	_ = defaultZAPTransport.Close()

	src := &Source{Host: "https://factory.hanzo.test"}
	c, err := src.Client(context.Background(), &pinOnly{}, "api.hanzo.ai")
	if err != nil {
		t.Fatalf("Source.Client over ZAPEndpoint: %v", err)
	}
	if c.Host() != "factory.hanzo.test" || c.Origin() != "https://factory.hanzo.test" {
		t.Fatalf("public origin drifted: host=%q origin=%q", c.Host(), c.Origin())
	}

	repo, err := c.Machine().Repo(context.Background(), "hanzoai", "cloud")
	if err != nil {
		t.Fatalf("Repo over ZAPEndpoint: %v", err)
	}
	if repo.FullName != "hanzoai/cloud" {
		t.Fatalf("unexpected repo: %+v", repo)
	}

	for _, path := range []string{"/v1/identity-authority", "/v1/repos/hanzoai/cloud"} {
		v, ok := seenHosts.Load(path)
		if !ok || v != "factory.hanzo.test" {
			t.Fatalf("path %s Host header = %v, want factory.hanzo.test", path, v)
		}
	}
	if accepts := cln.accepts.Load(); accepts != 1 {
		t.Fatalf("ZAPEndpoint handshakes = %d, want 1", accepts)
	}

	// Non-ZAP CLOUD_FORGE_ZAP_ENDPOINT (e.g. http://) MUST fail closed.
	t.Setenv(ZAPEndpointEnv, "http://git.hanzo.svc.cluster.local:3000")
	badSrc := &Source{Host: "https://factory.hanzo.test"}
	if _, err := badSrc.Client(context.Background(), &pinOnly{}, "api.hanzo.ai"); err == nil {
		t.Fatal("non-ZAP CLOUD_FORGE_ZAP_ENDPOINT=http:// MUST fail closed")
	}
}

func TestPurePQZAPTransport_RejectsInjectedInsecureSkipVerify(t *testing.T) {
	pki := makeForgeMLDSA65PKI(t)
	addr, cln := startPureNativePQZAPForgeServer(t, pki, func(op cloudzt.OpRequest, send func(raw []byte) error) {
		_ = send(cloudzt.BuildOpResponseBytes(cloudzt.OpResponse{
			Status:  http.StatusOK,
			Payload: []byte(`{"name":"cloud","full_name":"hanzoai/cloud"}`),
		}))
	})

	tr := newPurePQZAPTransportWithTLS(&tls.Config{
		Certificates:       []tls.Certificate{pki.clientCert},
		RootCAs:            pki.caPool,
		InsecureSkipVerify: true,
	})
	defer func() { _ = tr.Close() }()

	c, err := New("zap+pq://"+addr, "machine-jwt")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.http = &http.Client{Timeout: 3 * time.Second, Transport: tr}
	if _, err := c.Machine().Repo(context.Background(), "hanzoai", "cloud"); err == nil || !strings.Contains(err.Error(), "refusing InsecureSkipVerify on Pure-PQ ZAP transport") {
		t.Fatalf("Repo with InsecureSkipVerify=true err = %v, want fail-closed refusal", err)
	}
	if accepts := cln.accepts.Load(); accepts != 0 {
		t.Fatalf("server accepted %d handshakes despite InsecureSkipVerify refusal, want 0", accepts)
	}
}

func TestZAPProbeTransport(t *testing.T) {
	pki := makeForgeMLDSA65PKI(t)
	setForgeZAPEnv(t, "invalid", "invalid", "invalid")
	t.Setenv("FORGE_ZAP_TLS_SERVER_NAME", "wrong.invalid")
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.srvCert)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.srvKey)
	t.Setenv("HANZO_ZAP_TLS_CA", pki.caFile)

	// Start the real sdk/plane Pure Native Binary PQ ZAP (:9653) server to prove
	// bit-identical wire interoperability with cmd/cloud-ready's probe transport.
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probeLn.Addr().String()
	_ = probeLn.Close()

	srv := plane.Transport().Serve(addr, func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
		if string(ctx.Path()) != "/readyz" || string(ctx.Request.Header.Peek("Accept")) != readiness.VerdictMedia {
			ctx.SetStatusCode(fasthttp.StatusNotFound)
		}
		ctx.Response.Header.SetContentType(readiness.VerdictMedia)
		ctx.SetBody(readiness.Verdict(true))
	})
	go func() { _ = srv.ListenAndServe() }()
	t.Cleanup(func() { _ = srv.Close() })

	// Switch client env to client leaf cert while server already loaded srvCert.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, derr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if derr == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("plane Pure-PQ ZAP server failed to bind %s: %v", addr, derr)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Setenv("HANZO_ZAP_TLS_CERT", pki.certFile)
	t.Setenv("HANZO_ZAP_TLS_KEY", pki.keyFile)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "zap://"+addr+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", readiness.VerdictMedia)
	tr := NewZAPProbeTransport()
	defer tr.Close()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil || !bytes.Equal(body, readiness.Verdict(true)) || resp.Header.Get("Content-Type") != readiness.VerdictMedia {
		t.Errorf("missing native verdict: status=%d ct=%q body=%q err=%v", resp.StatusCode, resp.Header.Get("Content-Type"), body, readErr)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d, want 200", resp.StatusCode)
	}

	t.Setenv("ZAP_TLS_SERVER_NAME", "wrong.invalid")
	bad := NewZAPProbeTransport()
	defer bad.Close()
	if resp, err := bad.RoundTrip(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("accepted wrong server identity")
	}
}
