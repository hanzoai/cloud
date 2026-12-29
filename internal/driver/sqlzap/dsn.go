// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlzap

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"zap-proto.io/go/transport"
)

const (
	// DefaultPort is the sql-ha Pure-PQ mTLS 1.3 binary ZAP proxy port.
	DefaultPort = "9655"

	defaultDialTimeout = 5 * time.Second
	defaultOpTimeout   = 30 * time.Second

	envSQLZAPTLSCert       = "SQL_ZAP_TLS_CERT"
	envSQLZAPTLSKey        = "SQL_ZAP_TLS_KEY"
	envSQLZAPTLSCA         = "SQL_ZAP_TLS_CA"
	envSQLZAPTLSServerName = "SQL_ZAP_TLS_SERVER_NAME"
)

// IsZAPDSN reports whether raw names a Pure-PQ binary SQL ZAP endpoint:
// sql+pq://, sql+purepq://, sql+pq+zt://, sql+purepq+zt://,
// zap+pq://, zap+purepq://, zap+pq+zt://, or zap+purepq+zt://.
func IsZAPDSN(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "sql+pq://") ||
		strings.HasPrefix(s, "sql+purepq://") ||
		strings.HasPrefix(s, "sql+pq+zt://") ||
		strings.HasPrefix(s, "sql+purepq+zt://") ||
		strings.HasPrefix(s, "zap+pq://") ||
		strings.HasPrefix(s, "zap+purepq://") ||
		strings.HasPrefix(s, "zap+pq+zt://") ||
		strings.HasPrefix(s, "zap+purepq+zt://")
}

// Options configures a Pure-PQ mTLS 1.3 binary SQL ZAP database/sql connector.
// Pure-PQ mTLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA) is unconditional — zero
// plaintext, hybrid, or classical TLS fallback.
type Options struct {
	Addr        string
	User        string // Expected PostgreSQL session and current user, verified on dial.
	Password    string // DSN compatibility only. mTLS authenticates ZAP clients.
	Database    string // Expected PostgreSQL database, verified on dial.
	SearchPath  string
	ZTService   string
	TLSConfig   *tls.Config
	CertFile    string
	KeyFile     string
	CAFile      string
	ServerName  string
	DialTimeout time.Duration
	OpTimeout   time.Duration
}

// Redacted returns a log-safe endpoint description with credentials stripped.
func (o Options) Redacted() string {
	db := ""
	if o.Database != "" {
		db = "/" + o.Database
	}
	if o.User != "" {
		return fmt.Sprintf("sql+pq://%s:xxxxx@%s%s", o.User, o.Addr, db)
	}
	return fmt.Sprintf("sql+pq://%s%s", o.Addr, db)
}

// ParseDSN parses a sql+pq:// (or sql+purepq://, sql+pq+zt://, zap+pq://)
// DSN into Options.
func ParseDSN(raw string) (Options, error) {
	s := strings.TrimSpace(raw)
	if !IsZAPDSN(s) {
		return Options{}, fmt.Errorf("sql zap: unsupported DSN scheme in %q (want sql+pq:// or zap+pq://)", redactDSN(raw))
	}
	u, err := url.Parse(s)
	if err != nil {
		return Options{}, fmt.Errorf("sql zap: parse DSN: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return Options{}, fmt.Errorf("sql zap: DSN missing host")
	}
	var ztSvc string
	lowerScheme := strings.ToLower(u.Scheme)
	if svc, ok := cloudzt.ServiceName(s); ok {
		ztSvc = svc
		if !cloudzt.IsHost(host) {
			host = svc + cloudzt.Suffix
		}
	} else if strings.HasSuffix(lowerScheme, "+zt") {
		ztSvc = strings.TrimSuffix(strings.ToLower(host), cloudzt.Suffix)
		if !cloudzt.IsHost(host) {
			host = ztSvc + cloudzt.Suffix
		}
	}
	port := u.Port()
	if port == "" {
		port = DefaultPort
	}
	opts := Options{
		Addr:        net.JoinHostPort(host, port),
		ZTService:   ztSvc,
		DialTimeout: defaultDialTimeout,
		OpTimeout:   defaultOpTimeout,
	}
	if u.User != nil {
		opts.User = u.User.Username()
		opts.Password, _ = u.User.Password()
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		opts.Database = db
	}
	q := u.Query()
	if sn := strings.TrimSpace(q.Get("server_name")); sn != "" {
		opts.ServerName = sn
	}
	if sp := strings.TrimSpace(q.Get("search_path")); sp != "" {
		opts.SearchPath = sp
	}
	if v := strings.TrimSpace(q.Get("tls_cert")); v != "" {
		opts.CertFile = v
	}
	if v := strings.TrimSpace(q.Get("tls_key")); v != "" {
		opts.KeyFile = v
	}
	if v := strings.TrimSpace(q.Get("tls_ca")); v != "" {
		opts.CAFile = v
	}
	if v := strings.TrimSpace(q.Get("dial_timeout")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Options{}, fmt.Errorf("sql zap: invalid dial_timeout %q", v)
		}
		opts.DialTimeout = d
	}
	if v := strings.TrimSpace(q.Get("op_timeout")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Options{}, fmt.Errorf("sql zap: invalid op_timeout %q", v)
		}
		opts.OpTimeout = d
	}
	return opts, nil
}

func redactDSN(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "<invalid-dsn>"
	}
	return u.Redacted()
}

func resolveTLSEnv(opts *Options) error {
	cert := opts.CertFile
	if cert == "" {
		cert = env.First(envSQLZAPTLSCert)
	}
	key := opts.KeyFile
	if key == "" {
		key = env.First(envSQLZAPTLSKey)
	}
	ca := opts.CAFile
	if ca == "" {
		ca = env.First(envSQLZAPTLSCA)
	}
	sn := opts.ServerName
	if sn == "" {
		sn = env.First(envSQLZAPTLSServerName)
	}
	resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{
		CertFile:   cert,
		KeyFile:    key,
		CAFile:     ca,
		ServerName: sn,
	})
	if err != nil {
		return fmt.Errorf("sql zap: %w", err)
	}
	opts.CertFile = resolved.CertFile
	opts.KeyFile = resolved.KeyFile
	opts.CAFile = resolved.CAFile
	opts.ServerName = resolved.ServerName
	return nil
}

// BuildPurePQTLS constructs a fail-closed Pure-PQ mTLS 1.3 *tls.Config
// (MLKEM1024 + FIPS 204 ML-DSA client cert & CA verification).
func BuildPurePQTLS(opts Options) (*tls.Config, error) {
	if err := resolveTLSEnv(&opts); err != nil {
		return nil, fmt.Errorf("%w: %v", transport.ErrPurePQRequired, err)
	}
	base := opts.TLSConfig.Clone()
	if base == nil {
		base = &tls.Config{}
	}
	if opts.CAFile != "" && base.RootCAs == nil {
		pemBytes, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("%w: sql zap read CA %s: %v", transport.ErrPurePQRequired, opts.CAFile, err)
		}
		pool, err := parsePurePQCAPool(pemBytes)
		if err != nil {
			return nil, fmt.Errorf("%w: sql zap CA %s: %v", transport.ErrPurePQRequired, opts.CAFile, err)
		}
		base.RootCAs = pool
	}
	if opts.CertFile != "" && len(base.Certificates) == 0 {
		if opts.KeyFile == "" {
			return nil, fmt.Errorf("%w: sql zap requires both client cert and key", transport.ErrPurePQRequired)
		}
		pair, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("%w: sql zap load client keypair: %v", transport.ErrPurePQRequired, err)
		}
		base.Certificates = []tls.Certificate{pair}
	}
	if len(base.Certificates) == 0 || base.RootCAs == nil {
		return nil, fmt.Errorf("%w: sql zap requires Pure-PQ ML-DSA client certificate and RootCAs (set SQL_ZAP_TLS_* / HANZO_ZAP_TLS_* / HANZO_PQ_TLS_DIR)", transport.ErrPurePQRequired)
	}
	for i := range base.Certificates {
		if err := verifyClientCertPQ(&base.Certificates[i], i); err != nil {
			return nil, err
		}
	}
	if base.ServerName == "" {
		if opts.ServerName != "" {
			base.ServerName = opts.ServerName
		} else if host, _, err := net.SplitHostPort(opts.Addr); err == nil && host != "" {
			if cloudzt.IsHost(host) && len(base.Certificates) > 0 {
				base.ServerName = cloudzt.MeshServerName(host, base.Certificates[0])
			} else {
				base.ServerName = host
			}
		}
	}
	base.SessionTicketsDisabled = true
	pqCfg := transport.PurePQTLSConfig(base)
	prevVerify := pqCfg.VerifyConnection
	pqCfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if cs.DidResume || len(cs.VerifiedChains) == 0 {
			return fmt.Errorf("%w: sql zap requires fresh verified ML-DSA TLS 1.3 handshake", transport.ErrPurePQRequired)
		}
		if err := transport.VerifyPurePQTLSState(&cs); err != nil {
			return err
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	return pqCfg, nil
}

func verifyClientCertPQ(cert *tls.Certificate, idx int) error {
	if len(cert.Certificate) > 0 {
		for j, der := range cert.Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil {
				return fmt.Errorf("%w: sql zap parse client cert[%d][%d]: %v", transport.ErrPurePQRequired, idx, j, err)
			}
			if !transport.IsPQCert(parsed) {
				return fmt.Errorf("%w: sql zap client cert[%d][%d] uses %v/%v, want FIPS 204 ML-DSA",
					transport.ErrPurePQRequired, idx, j, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
			}
		}
		return nil
	}
	if cert.Leaf != nil {
		if !transport.IsPQCert(cert.Leaf) {
			return fmt.Errorf("%w: sql zap client cert[%d] uses %v/%v, want FIPS 204 ML-DSA",
				transport.ErrPurePQRequired, idx, cert.Leaf.PublicKeyAlgorithm, cert.Leaf.SignatureAlgorithm)
		}
		return nil
	}
	return fmt.Errorf("%w: sql zap empty client cert[%d]", transport.ErrPurePQRequired, idx)
}

func parsePurePQCAPool(pemBytes []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("no valid PEM certificates in CA bundle")
	}
	return pool, nil
}
