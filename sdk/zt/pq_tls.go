// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"hanzo.ai/fabric"
	"zap-proto.io/go/transport"
)

const (
	DefaultPQTLSPath       = fabric.DefaultPQTLSPath
	DefaultPQTLSServerName = fabric.DefaultPQTLSServerName

	// RequirePQEnv is the process-wide fail-closed post-quantum enforcement switch.
	RequirePQEnv = "HANZO_ZAP_REQUIRE_PQ"

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"
	envZAPTLSServerName      = "ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDir         = "HANZO_PQ_TLS_DIR"
)

// ErrPQRequired is returned fail-closed when post-quantum transport is required
// (HANZO_ZAP_REQUIRE_PQ=true) but a caller attempts a plaintext or classical hop.
var ErrPQRequired = transport.ErrPQRequired

// RequirePQ reports whether HANZO_ZAP_REQUIRE_PQ is enabled.
func RequirePQ() bool {
	v := strings.TrimSpace(os.Getenv(RequirePQEnv))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

// PQTLSFiles describes resolved Pure-PQ mTLS 1.3 bundle file paths.
type PQTLSFiles = fabric.PQTLSFiles

// SetDefaultPQTLSPathForTest overrides the canonical default PQ TLS directory
// for the duration of a test and returns a restore function.
func SetDefaultPQTLSPathForTest(dir string) func() {
	return fabric.SetDefaultPQTLSPathForTest(dir)
}

// ResolvePQTLSFiles resolves Pure-PQ mTLS 1.3 bundle paths.
func ResolvePQTLSFiles(opts PQTLSFiles) (PQTLSFiles, error) {
	if strings.TrimSpace(opts.ServerName) == "" {
		if v := strings.TrimSpace(os.Getenv(envHanzoZAPTLSServerName)); v != "" {
			opts.ServerName = v
		} else if v := strings.TrimSpace(os.Getenv(envZAPTLSServerName)); v != "" {
			opts.ServerName = v
		}
	}
	return fabric.ResolvePQTLSFiles(opts)
}

// SystemCertPool returns the dual-trust (public OS roots + Pure-PQ CA) pool.
func SystemCertPool() (*x509.CertPool, error) {
	return fabric.SystemCertPool()
}

// PQTLS aliases tls.Config so Pure-PQ Wire-port apps can configure Pure-PQ
// mTLS 1.3 through sdk/zt without importing crypto/tls directly.
type PQTLS = tls.Config

// Sentinel errors for Pure-PQ mTLS 1.3 verification (FIPS 203 ML-KEM-1024 + FIPS 204 ML-DSA).
var (
	ErrNonPQCurve       = errors.New("zt pq-tls: non-post-quantum TLS key exchange curve rejected")
	ErrNonPQCertificate = errors.New("zt pq-tls: non-FIPS-204 ML-DSA certificate rejected")
)

// IsMLDSASignatureAlgorithm reports whether alg is a FIPS 204 ML-DSA signature
// algorithm (ML-DSA-44, ML-DSA-65, or ML-DSA-87).
func IsMLDSASignatureAlgorithm(alg x509.SignatureAlgorithm) bool {
	switch alg {
	case x509.MLDSA44, x509.MLDSA65, x509.MLDSA87:
		return true
	default:
		return false
	}
}

// VerifyMLDSACert enforces that cert uses a FIPS 204 ML-DSA public key and
// ML-DSA signature algorithm (zero RSA, ECDSA, or Ed25519).
func VerifyMLDSACert(cert *x509.Certificate) error {
	if cert == nil {
		return fmt.Errorf("%w: nil certificate", ErrNonPQCertificate)
	}
	if cert.PublicKeyAlgorithm != x509.MLDSA {
		return fmt.Errorf("%w: subject %q public key algorithm %v, want ML-DSA",
			ErrNonPQCertificate, cert.Subject.CommonName, cert.PublicKeyAlgorithm)
	}
	if !IsMLDSASignatureAlgorithm(cert.SignatureAlgorithm) {
		return fmt.Errorf("%w: subject %q signature algorithm %v, want ML-DSA-44/65/87",
			ErrNonPQCertificate, cert.Subject.CommonName, cert.SignatureAlgorithm)
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	if !ok || pub == nil {
		return fmt.Errorf("%w: subject %q missing *mldsa.PublicKey", ErrNonPQCertificate, cert.Subject.CommonName)
	}
	return nil
}

// VerifyPurePQTLSState validates that an established TLS 1.3 connection
// negotiated ML-KEM-1024 and FIPS 204 ML-DSA peer certificates.
func VerifyPurePQTLSState(cs tls.ConnectionState) error {
	if cs.Version != tls.VersionTLS13 {
		return fmt.Errorf("%w: TLS version %#x is not TLS 1.3", ErrNonPQCurve, cs.Version)
	}
	if cs.CurveID != tls.MLKEM1024 {
		return fmt.Errorf("%w: curve %v, want MLKEM1024", ErrNonPQCurve, cs.CurveID)
	}
	if len(cs.PeerCertificates) == 0 {
		return fmt.Errorf("%w: missing peer certificate", ErrNonPQCertificate)
	}
	for _, cert := range cs.PeerCertificates {
		if err := VerifyMLDSACert(cert); err != nil {
			return err
		}
	}
	for _, chain := range cs.VerifiedChains {
		for _, cert := range chain {
			if err := VerifyMLDSACert(cert); err != nil {
				return err
			}
		}
	}
	return nil
}

// PurePQTLSConfig returns a cloned *tls.Config enforcing 100% Pure-PQ TLS 1.3:
// ML-KEM-1024 key exchange, FIPS 204 ML-DSA peer certificates, NextProtos: nil
// (raw PQ ZAP without HTTP/2 ALPN negotiation), and session tickets disabled.
func PurePQTLSConfig(base *tls.Config) *tls.Config {
	var cfg *tls.Config
	if base != nil {
		cfg = base.Clone()
	} else {
		cfg = &tls.Config{}
	}
	cfg.MinVersion = tls.VersionTLS13
	cfg.MaxVersion = tls.VersionTLS13
	cfg.CurvePreferences = []tls.CurveID{tls.MLKEM1024}
	cfg.NextProtos = nil
	cfg.SessionTicketsDisabled = true
	cfg.ClientSessionCache = nil

	prevVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := VerifyPurePQTLSState(cs); err != nil {
			return err
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	return cfg
}

func loadMLDSACAPool(caFile string) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("zt pq-tls: read CA %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	count := 0
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("zt pq-tls: parse CA %s: %w", caFile, err)
		}
		if err := VerifyMLDSACert(cert); err != nil {
			return nil, fmt.Errorf("zt pq-tls: CA %s: %w", caFile, err)
		}
		pool.AddCert(cert)
		count++
	}
	if count == 0 {
		return nil, fmt.Errorf("zt pq-tls: CA %s contains no PEM certificates", caFile)
	}
	return pool, nil
}

func loadMLDSAKeyPair(certFile, keyFile string) (tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("zt pq-tls: load keypair (%s, %s): %w", certFile, keyFile, err)
	}
	if len(cert.Certificate) == 0 {
		return tls.Certificate{}, fmt.Errorf("%w: empty certificate chain", ErrNonPQCertificate)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("zt pq-tls: parse cert[%d]: %w", i, err)
		}
		if err := VerifyMLDSACert(parsed); err != nil {
			return tls.Certificate{}, err
		}
		if i == 0 {
			cert.Leaf = parsed
		}
	}
	return cert, nil
}

// LoadPurePQClientTLS loads a fail-closed Pure-PQ mTLS 1.3 client configuration
// (ML-KEM-1024 + FIPS 204 ML-DSA, NextProtos: nil). Empty paths fall back to
// ResolvePQTLSFiles.
func LoadPurePQClientTLS(caFile, certFile, keyFile, serverName string) (*tls.Config, error) {
	files, err := ResolvePQTLSFiles(PQTLSFiles{
		CAFile:     strings.TrimSpace(caFile),
		CertFile:   strings.TrimSpace(certFile),
		KeyFile:    strings.TrimSpace(keyFile),
		ServerName: strings.TrimSpace(serverName),
	})
	if err != nil {
		return nil, fmt.Errorf("zt pq-tls: resolve client credentials: %w", err)
	}
	pool, err := loadMLDSACAPool(files.CAFile)
	if err != nil {
		return nil, err
	}
	cert, err := loadMLDSAKeyPair(files.CertFile, files.KeyFile)
	if err != nil {
		return nil, err
	}
	sn := strings.TrimSpace(files.ServerName)
	if sn == "" {
		sn = DefaultPQTLSServerName
	}
	return PurePQTLSConfig(&tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		ServerName:   sn,
	}), nil
}

// LoadPurePQServerTLS loads a fail-closed Pure-PQ TLS 1.3 server configuration.
func LoadPurePQServerTLS(caFile, certFile, keyFile string, requireClientCert bool) (*tls.Config, error) {
	cert, err := loadMLDSAKeyPair(strings.TrimSpace(certFile), strings.TrimSpace(keyFile))
	if err != nil {
		return nil, err
	}
	base := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.NoClientCert,
	}
	if strings.TrimSpace(caFile) != "" {
		pool, err := loadMLDSACAPool(strings.TrimSpace(caFile))
		if err != nil {
			return nil, err
		}
		base.ClientCAs = pool
		if requireClientCert {
			base.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			base.ClientAuth = tls.VerifyClientCertIfGiven
		}
	} else if requireClientCert {
		return nil, errors.New("zt pq-tls: client CA required when requireClientCert is true")
	}
	cfg := PurePQTLSConfig(base)
	if !requireClientCert {
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if cs.Version != tls.VersionTLS13 {
				return fmt.Errorf("%w: TLS version %#x is not TLS 1.3", ErrNonPQCurve, cs.Version)
			}
			if cs.CurveID != tls.MLKEM1024 {
				return fmt.Errorf("%w: curve %v, want MLKEM1024", ErrNonPQCurve, cs.CurveID)
			}
			for _, c := range cs.PeerCertificates {
				if err := VerifyMLDSACert(c); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return cfg, nil
}

// DialPurePQTLS dials addr (supporting both *.zt fabric targets and direct TCP)
// and completes a fail-closed Pure-PQ mTLS 1.3 handshake (ML-KEM-1024 + ML-DSA,
// NextProtos: nil).
func DialPurePQTLS(ctx context.Context, addr string, cfg *tls.Config) (net.Conn, error) {
	if cfg == nil {
		return nil, ErrPQRequired
	}
	rawConn, err := DialAddr(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	tlsCfg := PurePQTLSConfig(cfg)
	if tlsCfg.ServerName == "" {
		host, _, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			host = addr
		}
		if len(tlsCfg.Certificates) > 0 {
			tlsCfg.ServerName = MeshServerName(host, tlsCfg.Certificates[0])
		} else {
			tlsCfg.ServerName = host
		}
	}
	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// WrapTLSListener wraps ln with tlsCfg when tlsCfg is non-nil.
func WrapTLSListener(ln net.Listener, tlsCfg *tls.Config) net.Listener {
	if tlsCfg == nil {
		return ln
	}
	return tls.NewListener(ln, tlsCfg)
}

// PeerNamespace extracts a verified "<org>/<project>" tenant namespace from a
// Pure-PQ mTLS client certificate on conn (CN, OrganizationalUnit, or URI/DNS SAN).
func PeerNamespace(conn net.Conn) (string, bool) {
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return "", false
	}
	cs := tc.ConnectionState()
	if !cs.HandshakeComplete || len(cs.PeerCertificates) == 0 {
		return "", false
	}
	if err := VerifyPurePQTLSState(cs); err != nil {
		return "", false
	}
	leaf := cs.PeerCertificates[0]
	candidates := make([]string, 0, 2+len(leaf.Subject.OrganizationalUnit)+len(leaf.URIs))
	if cn := strings.TrimSpace(leaf.Subject.CommonName); cn != "" {
		candidates = append(candidates, cn)
	}
	for _, ou := range leaf.Subject.OrganizationalUnit {
		if ou = strings.TrimSpace(ou); ou != "" {
			candidates = append(candidates, ou)
		}
	}
	for _, u := range leaf.URIs {
		if u == nil {
			continue
		}
		if ns := strings.TrimPrefix(u.Path, "/"); ns != "" {
			candidates = append(candidates, ns)
		}
	}
	for _, cand := range candidates {
		if strings.Count(cand, "/") == 1 {
			org, proj, _ := strings.Cut(cand, "/")
			if org != "" && proj != "" {
				return cand, true
			}
		}
	}
	return "", false
}
