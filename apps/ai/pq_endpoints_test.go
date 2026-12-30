// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ai

import (
	"bufio"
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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aiupstream "hanzo.ai/ai/upstream"
	"hanzo.ai/cloud/internal/driver/pq"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

func TestValidatePQEndpoints_FailClosedAndAcceptsZapPQ(t *testing.T) {
	t.Run("noop when HANZO_ZAP_REQUIRE_PQ unset", func(t *testing.T) {
		t.Setenv(pq.RequirePQEnv, "")
		t.Setenv("ENSO_URL", "http://127.0.0.1:4110")
		t.Setenv("ZEN_URL", "zap://127.0.0.1:4110")
		t.Setenv("SPEECH_URL", "http://speech.hanzo.svc")
		if err := ValidatePQEndpoints(); err != nil {
			t.Fatalf("ValidatePQEndpoints() without RequirePQ = %v, want nil", err)
		}
	})

	t.Run("accepts zap+pq://, zap+native+pq://, and plugin:// when RequirePQ=true", func(t *testing.T) {
		t.Setenv(pq.RequirePQEnv, "true")
		t.Setenv("ENSO_URL", "zap+pq://ai-ha.hanzo.svc.cluster.local:4110")
		t.Setenv("ZEN_URL", "zap+native+pq://ai-ha.hanzo.svc.cluster.local:4110")
		t.Setenv("SPEECH_URL", "zap+pq://speech.hanzo.svc.cluster.local:4110")
		if err := ValidatePQEndpoints(); err != nil {
			t.Fatalf("ValidatePQEndpoints(zap+pq:// / zap+native+pq://) = %v, want nil", err)
		}
		t.Setenv("ZEN_URL", "plugin://zen")
		if err := ValidatePQEndpoints(); err != nil {
			t.Fatalf("ValidatePQEndpoints(plugin://zen) = %v, want nil", err)
		}
	})

	for _, envKey := range []string{"ENSO_URL", "ZEN_URL", "SPEECH_URL"} {
		for _, badURL := range []string{
			"http://ai-ha.hanzo.svc.cluster.local:4110",
			"zap://ai-ha.hanzo.svc.cluster.local:4110",
			"https://ai-ha.hanzo.svc.cluster.local:4110",
			"ws://speech.hanzo.svc:8080",
			"zap-http://ai-ha.hanzo.svc.cluster.local:4110",
			"zap+http://ai-ha.hanzo.svc.cluster.local:4110",
			"zaphttp://ai-ha.hanzo.svc.cluster.local:4110",
		} {
			t.Run("reject_"+envKey+"_"+badURL, func(t *testing.T) {
				t.Setenv(pq.RequirePQEnv, "true")
				t.Setenv("ENSO_URL", "")
				t.Setenv("ZEN_URL", "")
				t.Setenv("SPEECH_URL", "")
				t.Setenv(envKey, badURL)
				err := ValidatePQEndpoints()
				if err == nil {
					t.Fatalf("ValidatePQEndpoints(%s=%q) = nil, want ErrPurePQRequired", envKey, badURL)
				}
				if !errors.Is(err, transport.ErrPurePQRequired) || !errors.Is(err, pq.ErrPQRequired) {
					t.Fatalf("ValidatePQEndpoints(%s=%q) err = %v, want ErrPurePQRequired/ErrPQRequired", envKey, badURL, err)
				}
				if strings.HasPrefix(badURL, "zap-http://") || strings.HasPrefix(badURL, "zap+http://") || strings.HasPrefix(badURL, "zaphttp://") {
					if !errors.Is(err, aiupstream.ErrZapHTTPForbidden) {
						t.Fatalf("ValidatePQEndpoints(%s=%q) err = %v, want ErrZapHTTPForbidden", envKey, badURL, err)
					}
				}
			})
		}
	}
}

type nativePQZAPTestHandler func(
	req aiupstream.OpRequest,
	writeResp func(aiupstream.OpResponse) error,
	writeFrame func(aiupstream.StreamFrame) error,
) error

func startNativePQZAPTestServer(t *testing.T, tlsCfg *tls.Config, handler nativePQZAPTestHandler) string {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, tlsCfg)
	t.Cleanup(func() { _ = pqLn.Close() })

	go func() {
		for {
			c, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				if tc, ok := conn.(*tls.Conn); ok {
					if err := tc.Handshake(); err != nil {
						return
					}
				}
				br := bufio.NewReader(conn)
				var rbuf, wbuf []byte
				writeResp := func(r aiupstream.OpResponse) error {
					var werr error
					wbuf, werr = aiupstream.WriteZapFrame(conn, wbuf, aiupstream.BuildOpResponseBytes(r))
					return werr
				}
				writeFrame := func(f aiupstream.StreamFrame) error {
					var werr error
					wbuf, werr = aiupstream.WriteZapFrame(conn, wbuf, aiupstream.BuildStreamFrameBytes(f))
					return werr
				}
				for {
					var err error
					rbuf, err = aiupstream.ReadZapFrameInto(br, rbuf, aiupstream.DefaultMaxZAPFrameSize)
					if err != nil {
						return
					}
					msg, err := zaplib.Parse(rbuf)
					if err != nil {
						return
					}
					opReq, err := aiupstream.ReadOpRequest(msg)
					if err != nil {
						return
					}
					if err := handler(opReq, writeResp, writeFrame); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	return rawLn.Addr().String()
}

func makeTestMLDSA65PKI(t *testing.T) (srvPair tls.Certificate, caPool *x509.CertPool, caPath, cliCert, cliKey string) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ai-ha-pq-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)
	caPath = filepath.Join(dir, "ca.crt")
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

	srvPair, _, _ = makePair("hanzo-pq-zap.internal", 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	_, cliCert, cliKey = makePair("cloud-ai", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	return srvPair, caPool, caPath, cliCert, cliKey
}

func TestAIEngine_ZapPQ_PurePQmTLS_LoopbackRoundTrip(t *testing.T) {
	srvPair, caPool, caPath, cliCert, cliKey := makeTestMLDSA65PKI(t)

	srvTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{srvPair},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
		NextProtos:             nil,
	})
	srvTLS.SessionTicketsDisabled = true
	srvTLS.NextProtos = nil

	addr := startNativePQZAPTestServer(t, srvTLS, func(
		req aiupstream.OpRequest,
		writeResp func(aiupstream.OpResponse) error,
		writeFrame func(aiupstream.StreamFrame) error,
	) error {
		switch req.OpID {
		case "GET /v1/models":
			return writeResp(aiupstream.OpResponse{
				Status: http.StatusOK,
				Headers: []aiupstream.HeaderPair{
					{Key: "Content-Type", Value: "application/json"},
					{Key: "X-Transport", Value: "pure-pq-zap-native"},
				},
				Payload: []byte(`{"object":"list","data":[{"id":"enso-pq"}]}`),
			})
		case "POST /v1/chat/completions":
			if err := writeResp(aiupstream.OpResponse{
				Status:    http.StatusOK,
				EdgeFlags: aiupstream.EdgeFlagStreaming,
				Headers:   []aiupstream.HeaderPair{{Key: "Content-Type", Value: "application/octet-stream"}},
			}); err != nil {
				return err
			}
			if err := writeFrame(aiupstream.StreamFrame{
				StreamID: req.StreamID,
				Seq:      1,
				Flags:    aiupstream.StreamFlagData,
				Data:     []byte(`{"choices":[{"delta":{"content":"enso-pq"}}]}`),
			}); err != nil {
				return err
			}
			return writeFrame(aiupstream.StreamFrame{
				StreamID: req.StreamID,
				Seq:      2,
				Flags:    aiupstream.StreamFlagData | aiupstream.StreamFlagEnd,
				Data:     []byte(`{"done":true}`),
			})
		default:
			return writeResp(aiupstream.OpResponse{Status: http.StatusNotFound})
		}
	})

	t.Setenv(pq.RequirePQEnv, "true")
	t.Setenv("HANZO_ZAP_TLS_CERT", cliCert)
	t.Setenv("HANZO_ZAP_TLS_KEY", cliKey)
	t.Setenv("HANZO_ZAP_TLS_CA", caPath)
	t.Setenv("ZAP_TLS_SERVER_NAME", "hanzo-pq-zap.internal")
	t.Setenv("ENSO_URL", "zap+pq://"+addr)
	t.Setenv("ZEN_URL", "zap+native+pq://"+addr)

	if err := ValidatePQEndpoints(); err != nil {
		t.Fatalf("ValidatePQEndpoints: %v", err)
	}

	zt := aiupstream.NewPurePQZAPTransportWithEnv(
		[]string{"HANZO_ZAP_TLS_CERT"},
		[]string{"HANZO_ZAP_TLS_KEY"},
		[]string{"HANZO_ZAP_TLS_CA"},
	)
	t.Cleanup(func() { _ = zt.Close() })

	// 1. Unary native binary PQ ZAP (0x82 -> 0x83) over zap+pq:// and zap+native+pq://.
	for _, scheme := range []string{"zap+pq", "zap+native+pq"} {
		req, err := http.NewRequest(http.MethodGet, scheme+"://"+addr+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := zt.RoundTrip(req)
		if err != nil {
			t.Fatalf("PurePQZAPTransport.RoundTrip(%s://): %v", scheme, err)
		}
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if rerr != nil {
			t.Fatalf("read %s body: %v", scheme, rerr)
		}
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "enso-pq") {
			t.Fatalf("unexpected %s response: status=%d body=%s", scheme, resp.StatusCode, string(body))
		}
		if got := resp.Header.Get("X-Transport"); got != "pure-pq-zap-native" {
			t.Fatalf("%s X-Transport = %q, want pure-pq-zap-native", scheme, got)
		}
	}

	// 2. Incremental binary streaming (0x82 -> 0x83 EdgeFlagStreaming -> 0x84 StreamFrame).
	sreq, err := http.NewRequest(http.MethodPost, "zap+pq://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"enso-pq","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	sreq.Header.Set("Content-Type", "application/json")
	sresp, err := zt.RoundTrip(sreq)
	if err != nil {
		t.Fatalf("PurePQZAPTransport.RoundTrip(stream): %v", err)
	}
	sbody, serr := io.ReadAll(sresp.Body)
	_ = sresp.Body.Close()
	if serr != nil {
		t.Fatalf("read stream body: %v", serr)
	}
	if sresp.StatusCode != http.StatusOK || !strings.Contains(string(sbody), "enso-pq") || !strings.Contains(string(sbody), `"done":true`) {
		t.Fatalf("unexpected stream response: status=%d body=%s", sresp.StatusCode, string(sbody))
	}

	// 3. Legacy zap-http* schemes fail closed unconditionally with ErrZapHTTPForbidden.
	for _, legacy := range []string{"zap-http", "zap+http", "zaphttp"} {
		req, err := http.NewRequest(http.MethodGet, legacy+"://"+addr+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zt.RoundTrip(req); !errors.Is(err, aiupstream.ErrZapHTTPForbidden) {
			t.Fatalf("RoundTrip(%s://) err = %v, want aiupstream.ErrZapHTTPForbidden", legacy, err)
		}
	}
}

func TestAIEngine_ZapPQ_BansP256Unconditionally(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(77),
		Subject:               pkix.Name{CommonName: "p256-banned"},
		DNSNames:              []string{"hanzo-pq-zap.internal", "localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	p256DER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &p256Key.PublicKey, p256Key)
	if err != nil {
		t.Fatal(err)
	}
	p256KeyDER, err := x509.MarshalPKCS8PrivateKey(p256Key)
	if err != nil {
		t.Fatal(err)
	}
	p256CertPath := filepath.Join(dir, "p256.crt")
	p256KeyPath := filepath.Join(dir, "p256.key")
	if err := os.WriteFile(p256CertPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p256DER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p256KeyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p256KeyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. P-256 client credentials fail closed with ErrP256Banned before dialing.
	t.Run("rejects P-256 client cert with ErrP256Banned", func(t *testing.T) {
		t.Setenv("HANZO_ZAP_TLS_CERT", p256CertPath)
		t.Setenv("HANZO_ZAP_TLS_KEY", p256KeyPath)
		t.Setenv("HANZO_ZAP_TLS_CA", p256CertPath)
		t.Setenv("ZAP_TLS_SERVER_NAME", "hanzo-pq-zap.internal")

		zt := aiupstream.NewPurePQZAPTransportWithEnv(
			[]string{"HANZO_ZAP_TLS_CERT"},
			[]string{"HANZO_ZAP_TLS_KEY"},
			[]string{"HANZO_ZAP_TLS_CA"},
		)
		t.Cleanup(func() { _ = zt.Close() })

		req, err := http.NewRequest(http.MethodGet, "zap+native+pq://127.0.0.1:1/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zt.RoundTrip(req); !errors.Is(err, aiupstream.ErrP256Banned) {
			t.Fatalf("RoundTrip with P-256 client cert err = %v, want aiupstream.ErrP256Banned", err)
		}
	})

	// 2. End-to-end dial against a P-256 TLS 1.3 server fails closed.
	t.Run("rejects P-256 TLS server", func(t *testing.T) {
		_, _, caPath, cliCert, cliKey := makeTestMLDSA65PKI(t)
		t.Setenv("HANZO_ZAP_TLS_CERT", cliCert)
		t.Setenv("HANZO_ZAP_TLS_KEY", cliKey)
		t.Setenv("HANZO_ZAP_TLS_CA", caPath)
		t.Setenv("ZAP_TLS_SERVER_NAME", "hanzo-pq-zap.internal")

		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p256Ln := tls.NewListener(rawLn, &tls.Config{
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.CurveP256},
			Certificates:     []tls.Certificate{{Certificate: [][]byte{p256DER}, PrivateKey: p256Key}},
		})
		t.Cleanup(func() { _ = p256Ln.Close() })
		go func() {
			for {
				c, err := p256Ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					if tc, ok := conn.(*tls.Conn); ok {
						_ = tc.Handshake()
					}
				}(c)
			}
		}()

		zt := aiupstream.NewPurePQZAPTransportWithEnv(
			[]string{"HANZO_ZAP_TLS_CERT"},
			[]string{"HANZO_ZAP_TLS_KEY"},
			[]string{"HANZO_ZAP_TLS_CA"},
		)
		t.Cleanup(func() { _ = zt.Close() })

		req, err := http.NewRequest(http.MethodGet, "zap+native+pq://"+rawLn.Addr().String()+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zt.RoundTrip(req); err == nil {
			t.Fatal("PurePQZAPTransport unexpectedly accepted a NIST P-256 TLS server")
		}
	})
}
