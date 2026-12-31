package bus

import (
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
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func generateMLDSA65Bundle(t *testing.T, dnsNames []string) (dir, certPath, keyPath, caPath string) {
	t.Helper()
	dir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test PQ ML-DSA-65 CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "hanzo-pq-zap.internal"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, leafPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, certPath, keyPath, caPath
}

func TestTLSConfigPlaintextReturnsNil(t *testing.T) {
	t.Setenv(envZAPRequirePQ, "")
	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, "")
	t.Setenv(envPubSubTLSServerName, "")

	cfg, err := TLSConfig("nats://127.0.0.1:4222")
	if err != nil {
		t.Fatalf("TLSConfig plaintext error: %v", err)
	}
	if cfg != nil {
		t.Fatalf("expected nil TLSConfig for plaintext nats://, got %+v", cfg)
	}
}

func TestTLSConfigPartialCertFailsClosed(t *testing.T) {
	t.Setenv(envZAPTLSCert, "/nonexistent/tls.crt")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, "")
	t.Setenv(envPubSubTLSServerName, "")

	if _, err := TLSConfig("tls://pubsub.hanzo.svc:4222"); err == nil {
		t.Fatal("expected partial TLS config to fail closed")
	}
}

func TestTLSConfigPurePQMLKEMHandshakeAndRejectClassical(t *testing.T) {
	dir, certPath, keyPath, caPath := generateMLDSA65Bundle(t, []string{"localhost", "pubsub.hanzo.svc"})
	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, dir)
	t.Setenv(envPubSubTLSServerName, "")

	cliCfg, err := TLSConfig("tls://cloud:secret@pubsub.hanzo.svc:4222")
	if err != nil {
		t.Fatalf("TLSConfig from HANZO_PQ_TLS_DIR: %v", err)
	}
	if cliCfg == nil {
		t.Fatal("expected non-nil TLSConfig for tls:// URL")
	}
	if cliCfg.MinVersion != tls.VersionTLS13 || cliCfg.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 pin, got min=%x max=%x", cliCfg.MinVersion, cliCfg.MaxVersion)
	}

	srvCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	// 1. Pure-PQ MLKEM1024 + ML-DSA-65 mTLS server succeeds.
	srvCfg := &tls.Config{
		Certificates:     []tls.Certificate{srvCert},
		ClientCAs:        caPool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		done <- c.(*tls.Conn).Handshake()
	}()

	dialCfg := cliCfg.Clone()
	dialCfg.ServerName = "pubsub.hanzo.svc"
	conn, err := tls.Dial("tcp", ln.Addr().String(), dialCfg)
	if err != nil {
		t.Fatalf("PQ TLS 1.3 mTLS dial failed: %v", err)
	}
	st := conn.ConnectionState()
	conn.Close()
	if err := <-done; err != nil {
		t.Fatalf("server handshake error: %v", err)
	}
	if st.Version != tls.VersionTLS13 || !IsPQCurve(st.CurveID) {
		t.Fatalf("expected TLS 1.3 + PQ curve, got version=%x curve=%v", st.Version, st.CurveID)
	}

	// 2. Classical-only X25519 server is rejected fail-closed.
	classicalSrv := &tls.Config{
		Certificates:     []tls.Certificate{srvCert},
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	}
	ln2, err := tls.Listen("tcp", "127.0.0.1:0", classicalSrv)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	go func() {
		if c, err := ln2.Accept(); err == nil {
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()
	if c, err := tls.Dial("tcp", ln2.Addr().String(), dialCfg); err == nil {
		c.Close()
		t.Fatal("expected classical-only X25519 server to be rejected fail-closed")
	}

	// 3. Hybrid X25519MLKEM768-only server is also rejected fail-closed (Pure-PQ MLKEM1024 only).
	hybridSrv := &tls.Config{
		Certificates:     []tls.Certificate{srvCert},
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
	ln3, err := tls.Listen("tcp", "127.0.0.1:0", hybridSrv)
	if err != nil {
		t.Fatal(err)
	}
	defer ln3.Close()
	go func() {
		if c, err := ln3.Accept(); err == nil {
			_ = c.(*tls.Conn).Handshake()
			_ = c.Close()
		}
	}()
	if c, err := tls.Dial("tcp", ln3.Addr().String(), dialCfg); err == nil {
		c.Close()
		t.Fatal("expected hybrid X25519MLKEM768-only server to be rejected fail-closed")
	}
}

func TestTLSConfig_DefaultPQTLSPathFallback(t *testing.T) {
	dir, certPath, keyPath, caPath := generateMLDSA65Bundle(t, []string{"localhost", "pubsub.hanzo.svc"})
	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(dir))
	t.Setenv(envZAPRequirePQ, "")
	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, "")
	t.Setenv(envPubSubTLSServerName, "")

	cliCfg, err := TLSConfig("tls://pubsub.hanzo.svc:4222")
	if err != nil {
		t.Fatalf("TLSConfig zero-env DefaultPQTLSPath fallback: %v", err)
	}
	if cliCfg == nil || len(cliCfg.Certificates) != 1 || cliCfg.RootCAs == nil {
		t.Fatalf("expected full Pure-PQ mTLS config from DefaultPQTLSPath, got %+v", cliCfg)
	}

	// Prove full Pure-PQ MLKEM1024 mTLS handshake succeeds with zero TLS env vars.
	srvCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates:     []tls.Certificate{srvCert},
		ClientCAs:        caPool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		done <- c.(*tls.Conn).Handshake()
	}()

	dialCfg := cliCfg.Clone()
	dialCfg.ServerName = "pubsub.hanzo.svc"
	conn, err := tls.Dial("tcp", ln.Addr().String(), dialCfg)
	if err != nil {
		t.Fatalf("zero-env PQ TLS dial failed: %v", err)
	}
	st := conn.ConnectionState()
	conn.Close()
	if err := <-done; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	if st.Version != tls.VersionTLS13 || !IsPQCurve(st.CurveID) {
		t.Fatalf("expected TLS 1.3 + MLKEM1024, got version=%x curve=%v", st.Version, st.CurveID)
	}

	// Partial keypair in DefaultPQTLSPath MUST fail closed.
	partialDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(partialDir, "tls.crt"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(partialDir))
	if _, err := TLSConfig("tls://pubsub.hanzo.svc:4222"); err == nil {
		t.Fatal("expected partial keypair in DefaultPQTLSPath to fail closed")
	}
}

func generateMLDSA65BundleNoIP(t *testing.T, dnsNames []string) (dir, certPath, keyPath, caPath string) {
	t.Helper()
	dir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test PQ ML-DSA-65 CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "hanzo-pq-zap.internal"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, leafPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, certPath, keyPath, caPath
}

func TestTLSConfig_PubSubTLSServerName(t *testing.T) {
	// Server certificate ONLY has SAN hanzo-pq-zap.internal (no 127.0.0.1, no pubsub.hanzo.svc).
	dir, certPath, keyPath, caPath := generateMLDSA65BundleNoIP(t, []string{"hanzo-pq-zap.internal"})
	t.Setenv(envZAPRequirePQ, "")
	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, dir)
	t.Setenv(envPubSubTLSServerName, "")

	srvCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates:     []tls.Certificate{srvCert},
		ClientCAs:        caPool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	t.Run("succeeds_when_server_name_matches_cert_san", func(t *testing.T) {
		t.Setenv(envPubSubTLSServerName, "hanzo-pq-zap.internal")
		cliCfg, err := TLSConfig("tls://pubsub.hanzo.svc:4222")
		if err != nil {
			t.Fatalf("TLSConfig: %v", err)
		}
		if cliCfg.ServerName != "hanzo-pq-zap.internal" {
			t.Fatalf("ServerName = %q, want hanzo-pq-zap.internal", cliCfg.ServerName)
		}
		if cliCfg.InsecureSkipVerify {
			t.Fatal("InsecureSkipVerify must remain false")
		}
		conn, err := tls.Dial("tcp", ln.Addr().String(), cliCfg)
		if err != nil {
			t.Fatalf("tls.Dial with PUBSUB_TLS_SERVER_NAME failed: %v", err)
		}
		st := conn.ConnectionState()
		conn.Close()
		if st.Version != tls.VersionTLS13 || !IsPQCurve(st.CurveID) {
			t.Fatalf("expected TLS 1.3 + MLKEM1024, got version=%x curve=%v", st.Version, st.CurveID)
		}
	})

	t.Run("defaults_to_mesh_internal_sni_when_unset", func(t *testing.T) {
		t.Setenv(envPubSubTLSServerName, "")
		t.Setenv(envCloudPubSubTLSServerName, "")
		t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")
		t.Setenv("ZAP_TLS_SERVER_NAME", "")
		cliCfg, err := TLSConfig("tls://pubsub.hanzo.svc:4222")
		if err != nil {
			t.Fatalf("TLSConfig: %v", err)
		}
		if cliCfg.ServerName != cloudzt.DefaultPQTLSServerName {
			t.Fatalf("ServerName = %q, want %q", cliCfg.ServerName, cloudzt.DefaultPQTLSServerName)
		}
		if cliCfg.InsecureSkipVerify {
			t.Fatal("InsecureSkipVerify must remain false")
		}
		conn, err := tls.Dial("tcp", ln.Addr().String(), cliCfg)
		if err != nil {
			t.Fatalf("tls.Dial with default ServerName failed: %v", err)
		}
		st := conn.ConnectionState()
		conn.Close()
		if st.Version != tls.VersionTLS13 || !IsPQCurve(st.CurveID) {
			t.Fatalf("expected TLS 1.3 + MLKEM1024, got version=%x curve=%v", st.Version, st.CurveID)
		}
	})

	t.Run("honors_cloud_pubsub_tls_server_name_alias", func(t *testing.T) {
		t.Setenv(envPubSubTLSServerName, "")
		t.Setenv(envCloudPubSubTLSServerName, "hanzo-pq-zap.internal")
		cliCfg, err := TLSConfig("tls://pubsub.hanzo.svc:4222")
		if err != nil {
			t.Fatalf("TLSConfig: %v", err)
		}
		if cliCfg.ServerName != "hanzo-pq-zap.internal" {
			t.Fatalf("ServerName = %q, want hanzo-pq-zap.internal", cliCfg.ServerName)
		}
	})

	t.Run("fails_closed_when_mismatched", func(t *testing.T) {
		t.Setenv(envPubSubTLSServerName, "pubsub.hanzo.svc")
		cliCfg, err := TLSConfig("tls://pubsub.hanzo.svc:4222")
		if err != nil {
			t.Fatalf("TLSConfig: %v", err)
		}
		if cliCfg.ServerName != "pubsub.hanzo.svc" {
			t.Fatalf("ServerName = %q, want pubsub.hanzo.svc", cliCfg.ServerName)
		}
		if cliCfg.InsecureSkipVerify {
			t.Fatal("InsecureSkipVerify must remain false")
		}
		if conn, err := tls.Dial("tcp", ln.Addr().String(), cliCfg); err == nil {
			conn.Close()
			t.Fatal("expected dial with mismatched PUBSUB_TLS_SERVER_NAME to fail closed")
		}
	})
}

func TestPubSubAndZAPSchemesEnforcePurePQMLKEM1024(t *testing.T) {
	dir, certPath, keyPath, caPath := generateMLDSA65Bundle(t, []string{"localhost", "pubsub.hanzo.svc"})
	t.Setenv(envZAPRequirePQ, "")
	t.Setenv(env.CloudZAPOnlyEnv, "")
	t.Setenv(env.HanzoZAPOnlyEnv, "")
	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, dir)
	t.Setenv(envPubSubTLSServerName, "pubsub.hanzo.svc")

	srvCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates:     []tls.Certificate{srvCert},
		ClientCAs:        caPool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	addr := ln.Addr().String()
	for _, scheme := range []string{"zap", "pubsub+pq", "pubsub+tls", "zap+pq", "zap+native+pq", "zap+purepq"} {
		t.Run(scheme, func(t *testing.T) {
			rawURL := scheme + "://" + addr
			if !URLRequiresTLS(rawURL) {
				t.Fatalf("URLRequiresTLS(%q) = false, want true", rawURL)
			}
			if strings.HasPrefix(scheme, "zap") && !IsZAPNativeURL(rawURL) {
				t.Fatalf("IsZAPNativeURL(%q) = false, want true", rawURL)
			}
			if got := NormalizeDialURL(rawURL); got != "tls://"+addr {
				t.Fatalf("NormalizeDialURL(%q) = %q, want %q", rawURL, got, "tls://"+addr)
			}
			cfg, err := TLSConfig(rawURL)
			if err != nil {
				t.Fatalf("TLSConfig(%q): %v", rawURL, err)
			}
			if cfg == nil || cfg.MinVersion != tls.VersionTLS13 || cfg.MaxVersion != tls.VersionTLS13 {
				t.Fatalf("TLSConfig(%q) not pinned to TLS 1.3: %+v", rawURL, cfg)
			}
			if len(cfg.NextProtos) != 0 {
				t.Fatalf("TLSConfig(%q) NextProtos = %v, want nil", rawURL, cfg.NextProtos)
			}
			if len(cfg.CurvePreferences) != 1 || cfg.CurvePreferences[0] != tls.MLKEM1024 {
				t.Fatalf("TLSConfig(%q) CurvePreferences = %v, want [MLKEM1024]", rawURL, cfg.CurvePreferences)
			}
			conn, err := Dial(context.Background(), rawURL)
			if err != nil {
				t.Fatalf("Dial(%q): %v", rawURL, err)
			}
			tc, ok := conn.(*tls.Conn)
			if !ok {
				conn.Close()
				t.Fatalf("Dial(%q) did not return *tls.Conn", rawURL)
			}
			st := tc.ConnectionState()
			conn.Close()
			if st.Version != tls.VersionTLS13 || !IsPQCurve(st.CurveID) || st.NegotiatedProtocol != "" {
				t.Fatalf("Dial(%q) negotiated version=%x curve=%v alpn=%q, want TLS 1.3 + MLKEM1024 + empty ALPN", rawURL, st.Version, st.CurveID, st.NegotiatedProtocol)
			}
		})
	}
}

func generateP256Bundle(t *testing.T, dnsNames []string) (dir, certPath, keyPath, caPath string) {
	t.Helper()
	dir = t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-pq-zap.internal"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsNames,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create P-256 cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal P-256 key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, certPath, keyPath, caPath
}

func TestZAPSchemeFailClosedMissingAndP256Certs(t *testing.T) {
	t.Run("missing_certs_fail_closed_on_mtls_dial", func(t *testing.T) {
		srvDir, srvCertPath, srvKeyPath, srvCAPath := generateMLDSA65Bundle(t, []string{"localhost", "hanzo-pq-zap.internal"})
		_ = srvDir
		srvCert, err := tls.LoadX509KeyPair(srvCertPath, srvKeyPath)
		if err != nil {
			t.Fatal(err)
		}
		caPEM, err := os.ReadFile(srvCAPath)
		if err != nil {
			t.Fatal(err)
		}
		caPool := x509.NewCertPool()
		caPool.AppendCertsFromPEM(caPEM)
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			Certificates:     []tls.Certificate{srvCert},
			ClientCAs:        caPool,
			ClientAuth:       tls.RequireAndVerifyClientCert,
			MinVersion:       tls.VersionTLS13,
			MaxVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			if c, aerr := ln.Accept(); aerr == nil {
				_ = c.(*tls.Conn).Handshake()
				_ = c.Close()
			}
		}()

		t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(t.TempDir()))
		t.Setenv(envZAPTLSCert, "")
		t.Setenv(envZAPTLSKey, "")
		t.Setenv(envZAPTLSCA, "")
		t.Setenv(envPQTLSDIR, "")
		t.Setenv(envPubSubTLSServerName, "hanzo-pq-zap.internal")

		if c, err := Dial(context.Background(), "zap://"+ln.Addr().String()); err == nil {
			_ = c.Close()
			t.Fatal("Dial(zap://) succeeded without PQ mTLS credentials, want fail-closed error")
		}
	})

	t.Run("p256_client_and_ca_rejected_in_tls_config", func(t *testing.T) {
		p256Dir, p256Cert, p256Key, p256CA := generateP256Bundle(t, []string{"localhost", "hanzo-pq-zap.internal"})
		pqDir, _, _, pqCA := generateMLDSA65Bundle(t, []string{"localhost", "hanzo-pq-zap.internal"})
		_ = pqDir

		// P-256 CA + P-256 client cert rejected.
		t.Setenv(envPQTLSDIR, p256Dir)
		t.Setenv(envZAPTLSCert, "")
		t.Setenv(envZAPTLSKey, "")
		t.Setenv(envZAPTLSCA, "")
		if _, err := TLSConfig("zap://pubsub.hanzo.svc:4222"); err == nil || !errors.Is(err, cloudzt.ErrNonPQCertificate) {
			t.Fatalf("TLSConfig(zap://) with P-256 bundle = %v, want ErrNonPQCertificate", err)
		}

		// Valid ML-DSA CA + P-256 client cert rejected.
		t.Setenv(envPQTLSDIR, "")
		t.Setenv(envZAPTLSCA, pqCA)
		t.Setenv(envZAPTLSCert, p256Cert)
		t.Setenv(envZAPTLSKey, p256Key)
		if _, err := TLSConfig("zap://pubsub.hanzo.svc:4222"); err == nil || !errors.Is(err, cloudzt.ErrNonPQCertificate) {
			t.Fatalf("TLSConfig(zap://) with P-256 client cert = %v, want ErrNonPQCertificate", err)
		}

		// P-256 CA alone rejected.
		t.Setenv(envZAPTLSCA, p256CA)
		t.Setenv(envZAPTLSCert, "")
		t.Setenv(envZAPTLSKey, "")
		if _, err := TLSConfig("zap://pubsub.hanzo.svc:4222"); err == nil || !errors.Is(err, cloudzt.ErrNonPQCertificate) {
			t.Fatalf("TLSConfig(zap://) with P-256 CA = %v, want ErrNonPQCertificate", err)
		}
	})

	t.Run("p256_server_rejected_on_dial", func(t *testing.T) {
		pqDir, _, _, _ := generateMLDSA65Bundle(t, []string{"localhost", "hanzo-pq-zap.internal"})
		_, p256Cert, p256Key, _ := generateP256Bundle(t, []string{"localhost", "hanzo-pq-zap.internal"})
		srvPair, err := tls.LoadX509KeyPair(p256Cert, p256Key)
		if err != nil {
			t.Fatal(err)
		}
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			Certificates: []tls.Certificate{srvPair},
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			if c, aerr := ln.Accept(); aerr == nil {
				_ = c.(*tls.Conn).Handshake()
				_ = c.Close()
			}
		}()

		t.Setenv(envPQTLSDIR, pqDir)
		t.Setenv(envZAPTLSCert, "")
		t.Setenv(envZAPTLSKey, "")
		t.Setenv(envZAPTLSCA, "")
		t.Setenv(envPubSubTLSServerName, "hanzo-pq-zap.internal")
		if c, err := Dial(context.Background(), "zap://"+ln.Addr().String()); err == nil {
			_ = c.Close()
			t.Fatal("Dial(zap://) against P-256 server succeeded, want fail-closed error")
		}
	})

	t.Run("legacy_zap_http_rejected_fail_closed", func(t *testing.T) {
		if err := ValidateURL("zap-http://pubsub.hanzo.svc:9653"); !errors.Is(err, cloudzt.ErrZapHTTPForbidden) {
			t.Fatalf("ValidateURL(zap-http://) = %v, want ErrZapHTTPForbidden", err)
		}
	})
}

func TestPlaintextNonLoopbackFailsClosedUnderPQAndZAPOnly(t *testing.T) {
	for _, envKey := range []string{envZAPRequirePQ, env.CloudZAPOnlyEnv, env.HanzoZAPOnlyEnv} {
		t.Run(envKey+"=true", func(t *testing.T) {
			t.Setenv(envZAPRequirePQ, "")
			t.Setenv(env.CloudZAPOnlyEnv, "")
			t.Setenv(env.HanzoZAPOnlyEnv, "")
			t.Setenv(envKey, "true")

			for _, badURL := range []string{
				"nats://pubsub.hanzo.svc:4222",
				"pubsub://10.0.0.5:4222",
				"ws://pubsub.hanzo.svc:8080",
				"pubsub+pq://ok.hanzo.svc:4222,nats://bad.hanzo.svc:4222",
			} {
				if err := ValidateURL(badURL); err == nil || !errors.Is(err, cloudzt.ErrPQRequired) {
					t.Errorf("ValidateURL(%q) under %s=true = %v, want ErrPQRequired", badURL, envKey, err)
				}
				if _, err := TLSConfig(badURL); err == nil || !errors.Is(err, cloudzt.ErrPQRequired) {
					t.Errorf("TLSConfig(%q) under %s=true = %v, want ErrPQRequired", badURL, envKey, err)
				}
				if _, err := Dial(context.Background(), badURL); err == nil || !errors.Is(err, cloudzt.ErrPQRequired) {
					t.Errorf("Dial(%q) under %s=true = %v, want ErrPQRequired", badURL, envKey, err)
				}
			}
		})
	}
}

func TestDefaultURLNeverUsesNATSScheme(t *testing.T) {
	t.Setenv(urlEnv, "")
	t.Setenv(portEnv, "")
	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, "")
	t.Setenv(envPubSubPQTLS, "")
	t.Setenv(envCloudPubSubPQTLS, "")
	t.Setenv(envZAPRequirePQ, "")
	t.Setenv(env.CloudZAPOnlyEnv, "")
	t.Setenv(env.HanzoZAPOnlyEnv, "")

	t.Run("with_pq_certs_defaults_to_zap", func(t *testing.T) {
		dir, _, _, _ := generateMLDSA65Bundle(t, []string{"localhost"})
		t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(dir))
		if got := URL(); got != "zap://127.0.0.1:4222" {
			t.Fatalf("URL() = %q, want zap://127.0.0.1:4222", got)
		}
	})

	t.Run("with_pq_flags_defaults_to_zap", func(t *testing.T) {
		t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(t.TempDir()))
		t.Setenv(envZAPRequirePQ, "true")
		if got := URL(); got != "zap://127.0.0.1:4222" {
			t.Fatalf("URL() with %s=true = %q, want zap://127.0.0.1:4222", envZAPRequirePQ, got)
		}
	})

	t.Run("without_pq_certs_defaults_to_pubsub_loopback", func(t *testing.T) {
		t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(t.TempDir()))
		got := URL()
		if got != "pubsub://127.0.0.1:4222" {
			t.Fatalf("URL() = %q, want pubsub://127.0.0.1:4222", got)
		}
		if strings.HasPrefix(got, "nats://") {
			t.Fatalf("URL() returned legacy nats:// scheme: %q", got)
		}
	})
}

func TestZAPDefaultPort9999AndExplicitPortPreserved(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantPort string
		wantNorm string
		wantZT   bool
	}{
		{"zap://cloud.zt", "cloud.zt", "9999", "tls://cloud.zt:9999", true},
		{"zap://cloud.zt:9653", "cloud.zt", "9653", "tls://cloud.zt:9653", true},
		{"zap://s3.zt", "s3.zt", "9999", "tls://s3.zt:9999", true},
		{"zap://s3.zt:18901", "s3.zt", "18901", "tls://s3.zt:18901", true},
		{"zap://mpc.zt", "mpc.zt", "9999", "tls://mpc.zt:9999", true},
		{"zap://mpc.zt:9182", "mpc.zt", "9182", "tls://mpc.zt:9182", true},
		{"zap://pubsub.zt", "pubsub.zt", "9999", "tls://pubsub.zt:9999", true},
		{"zap+pq://cloud.zt", "cloud.zt", "9999", "tls://cloud.zt:9999", true},
		{"zap+native+pq://pubsub.zt", "pubsub.zt", "9999", "tls://pubsub.zt:9999", true},
		{"zap://pubsub.hanzo.svc", "pubsub.hanzo.svc", "9999", "tls://pubsub.hanzo.svc:9999", false},
		{"zap://pubsub.hanzo.svc:9653", "pubsub.hanzo.svc", "9653", "tls://pubsub.hanzo.svc:9653", false},
		{"pubsub+pq://pubsub.zt", "pubsub.zt", "4222", "tls://pubsub.zt", true},
	}
	for _, tc := range cases {
		if got := NormalizeDialURL(tc.raw); got != tc.wantNorm {
			t.Errorf("NormalizeDialURL(%q) = %q, want %q", tc.raw, got, tc.wantNorm)
		}
		host, port, ztDialer, err := resolveDialTarget(tc.raw, nil)
		if err != nil {
			t.Errorf("resolveDialTarget(%q) error: %v", tc.raw, err)
			continue
		}
		if host != tc.wantHost || port != tc.wantPort {
			t.Errorf("resolveDialTarget(%q) = (%q, %q), want (%q, %q)", tc.raw, host, port, tc.wantHost, tc.wantPort)
		}
		if (ztDialer != nil) != tc.wantZT {
			t.Errorf("resolveDialTarget(%q) ztDialer=%v, want %v", tc.raw, ztDialer != nil, tc.wantZT)
		}
	}

	// End-to-end Pure-PQ ML-KEM-1024 + ML-DSA-65 (NextProtos: nil) Dial on port-less zap://pubsub.zt.
	dir, certPath, keyPath, caPath := generateMLDSA65Bundle(t, []string{"localhost", "hanzo-pq-zap.internal"})
	t.Setenv(envZAPTLSCert, "")
	t.Setenv(envZAPTLSKey, "")
	t.Setenv(envZAPTLSCA, "")
	t.Setenv(envPQTLSDIR, dir)
	t.Setenv(envPubSubTLSServerName, "hanzo-pq-zap.internal")

	srvCert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates:     []tls.Certificate{srvCert},
		ClientCAs:        caPool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	var dialedSvc string
	restore := cloudzt.SetPubSubDialerForTest(func(ctx context.Context, svc string) (net.Conn, error) {
		dialedSvc = svc
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", ln.Addr().String())
	})
	defer restore()

	conn, err := Dial(context.Background(), "zap://pubsub.zt")
	if err != nil {
		t.Fatalf("Dial(zap://pubsub.zt): %v", err)
	}
	tc := conn.(*tls.Conn)
	st := tc.ConnectionState()
	_ = conn.Close()
	if dialedSvc != "pubsub.zt" {
		t.Fatalf("ZT dialed service = %q, want pubsub.zt", dialedSvc)
	}
	if st.Version != tls.VersionTLS13 || !IsPQCurve(st.CurveID) || st.NegotiatedProtocol != "" {
		t.Fatalf("Dial(zap://pubsub.zt) negotiated version=%x curve=%v alpn=%q, want TLS 1.3 + MLKEM1024 + nil ALPN",
			st.Version, st.CurveID, st.NegotiatedProtocol)
	}
	if len(st.PeerCertificates) == 0 || st.PeerCertificates[0].PublicKeyAlgorithm != x509.MLDSA {
		t.Fatalf("Dial(zap://pubsub.zt) peer cert not ML-DSA")
	}
}
