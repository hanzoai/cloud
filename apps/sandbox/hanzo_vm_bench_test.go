// Copyright © 2026 Hanzo AI. Apache-2.0 License.

package sandbox

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	encpem "encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	zaptransport "zap-proto.io/go/transport"
)

func startMockHanzoVMForBench(b *testing.B, ln net.Listener, transport string) *mockHanzoVMServer {
	b.Helper()
	s := &mockHanzoVMServer{
		transport: transport,
		ln:        ln,
		vms:       map[string]*mockVMState{},
		nextPID:   1000,
	}
	b.Cleanup(s.close)
	go s.serve()
	return s
}

func BenchmarkHanzoVMUnixCapabilities(b *testing.B) {
	sockDir, err := os.MkdirTemp("/tmp", "hvm-b-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "vm.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		b.Fatal(err)
	}
	_ = startMockHanzoVMForBench(b, ln, zapUnixTransport)

	cli := NewHanzoVMUnixClient(sock, b.TempDir())
	b.Cleanup(func() { _ = cli.Close() })
	ctx := context.Background()
	if _, err := cli.Capabilities(ctx); err != nil {
		b.Fatalf("warmup Capabilities: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		caps, err := cli.Capabilities(ctx)
		if err != nil || caps == nil {
			b.Fatalf("Capabilities: %v", err)
		}
	}
}

func BenchmarkHanzoVMPQTCPCapabilities(b *testing.B) {
	dir := b.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		b.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-vm-bench-ca"},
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
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		b.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	makeLeaf := func(name string) (string, string, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			b.Fatal(err)
		}
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: name},
			DNSNames:     []string{name},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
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
		if err := os.WriteFile(cf, encpem.EncodeToMemory(&encpem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(kf, encpem.EncodeToMemory(&encpem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			b.Fatal(err)
		}
		pair, err := tls.LoadX509KeyPair(cf, kf)
		if err != nil {
			b.Fatal(err)
		}
		return cf, kf, pair
	}

	_, _, srvCert := makeLeaf("127.0.0.1")
	cliCertFile, cliKeyFile, _ := makeLeaf("client")

	srvTLS := zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{srvCert},
		ClientCAs:              caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	})
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srvTLS)
	_ = startMockHanzoVMForBench(b, tlsLn, zapTCPTransport)

	b.Setenv("HANZO_ZAP_TLS_CERT", cliCertFile)
	b.Setenv("HANZO_ZAP_TLS_KEY", cliKeyFile)
	b.Setenv("HANZO_ZAP_TLS_CA", caFile)

	cli := NewHanzoVMTCPClient(rawLn.Addr().String(), b.TempDir())
	b.Cleanup(func() { _ = cli.Close() })
	ctx := context.Background()
	if _, err := cli.Capabilities(ctx); err != nil {
		b.Fatalf("warmup PQ TCP Capabilities: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		caps, err := cli.Capabilities(ctx)
		if err != nil || caps == nil {
			b.Fatalf("PQ TCP Capabilities: %v", err)
		}
	}
}
