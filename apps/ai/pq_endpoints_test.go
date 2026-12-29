// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ai

import (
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

	"github.com/valyala/fasthttp"
	aiupstream "hanzo.ai/ai/upstream"
	"hanzo.ai/cloud/internal/driver/pq"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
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

	t.Run("accepts zap+pq://ai-ha.hanzo.svc.cluster.local:4110 and plugin:// when RequirePQ=true", func(t *testing.T) {
		t.Setenv(pq.RequirePQEnv, "true")
		t.Setenv("ENSO_URL", "zap+pq://ai-ha.hanzo.svc.cluster.local:4110")
		t.Setenv("ZEN_URL", "zap+pq://ai-ha.hanzo.svc.cluster.local:4110")
		t.Setenv("SPEECH_URL", "zap+pq://speech.hanzo.svc.cluster.local:4110")
		if err := ValidatePQEndpoints(); err != nil {
			t.Fatalf("ValidatePQEndpoints(zap+pq://) = %v, want nil", err)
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
			})
		}
	}
}

func TestAIEngine_ZapPQ_PurePQmTLS_LoopbackRoundTrip(t *testing.T) {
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
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)
	caPath := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)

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
		_ = os.WriteFile(cp, cPEM, 0o600)
		_ = os.WriteFile(kp, kPEM, 0o600)
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatal(err)
		}
		return pair, cp, kp
	}

	srvPair, _, _ := makePair("hanzo-pq-zap.internal", 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	_, cliCert, cliKey := makePair("cloud-ai", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}))
	srv := &zaphttp.Server{
		Handler: func(ctx *fasthttp.RequestCtx) {
			ctx.SetStatusCode(http.StatusOK)
			ctx.SetContentType("application/json")
			_, _ = ctx.WriteString(`{"object":"list","data":[{"id":"enso-pq"}]}`)
		},
	}
	go func() { _ = srv.Serve(pqLn) }()
	t.Cleanup(func() { _ = pqLn.Close() })

	t.Setenv(pq.RequirePQEnv, "true")
	t.Setenv("HANZO_ZAP_TLS_CERT", cliCert)
	t.Setenv("HANZO_ZAP_TLS_KEY", cliKey)
	t.Setenv("HANZO_ZAP_TLS_CA", caPath)
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "hanzo-pq-zap.internal")
	t.Setenv("ENSO_URL", "zap+pq://"+rawLn.Addr().String())
	t.Setenv("ZEN_URL", "zap+pq://"+rawLn.Addr().String())

	if err := ValidatePQEndpoints(); err != nil {
		t.Fatalf("ValidatePQEndpoints: %v", err)
	}

	zt := aiupstream.NewPurePQZAPTransportWithEnv(
		[]string{"HANZO_ZAP_TLS_CERT"},
		[]string{"HANZO_ZAP_TLS_KEY"},
		[]string{"HANZO_ZAP_TLS_CA"},
	)
	req, err := http.NewRequest(http.MethodGet, "zap+pq://"+rawLn.Addr().String()+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := zt.RoundTrip(req)
	if err != nil {
		t.Fatalf("PurePQZAPTransport.RoundTrip(zap+pq://): %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "enso-pq") {
		t.Fatalf("unexpected zap+pq response: status=%d body=%s", resp.StatusCode, string(body))
	}
}
